package oracle

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strings"

	goora "github.com/sijms/go-ora/v2"

	"manydb/internal/db/sqlbase"
)

// printed takes what one statement of the user's writes with DBMS_OUTPUT.
type printed struct {
	ctx  context.Context // the statement's own: the one the driver sees also ends when a result was cut
	text string
}

type printedKey struct{}

// collectOutput makes the connection that runs a statement with this context read its output afterwards. Catalog
// queries and saved edits run without it, so they cost no more than before.
func collectOutput(ctx context.Context) (context.Context, func() string) {
	p := &printed{ctx: ctx}
	return context.WithValue(ctx, printedKey{}, p), func() string { return p.text }
}

func printedOf(ctx context.Context) *printed {
	p, _ := ctx.Value(printedKey{}).(*printed)
	return p
}

var enableOutput = "BEGIN DBMS_OUTPUT.ENABLE(NULL); END;"

const (
	outChunks = 16   // so many texts of outChunk characters come back in the one round trip
	outChunk  = 8191 // go-ora makes room for four bytes a character, and a bound text ends at 32767 bytes
)

// readOutput empties the buffer into outChunks texts that follow each other. The last bind is how many lines found no
// room there.
var readOutput = func() string {
	var binds strings.Builder
	for i := 1; i <= outChunks; i++ {
		fmt.Fprintf(&binds, "  :%d := t(%d);\n", i, i)
	}
	return fmt.Sprintf(`DECLARE
  TYPE texts IS TABLE OF VARCHAR2(32767) INDEX BY PLS_INTEGER;
  t texts; l VARCHAR2(32767); s INTEGER; k PLS_INTEGER := 1; used PLS_INTEGER := 0; shown PLS_INTEGER := 0; n PLS_INTEGER := 0;
  PROCEDURE put(x VARCHAR2) IS
    p PLS_INTEGER := 1; room PLS_INTEGER;
  BEGIN
    WHILE p <= LENGTH(x) LOOP
      room := %[2]d - NVL(LENGTH(t(k)), 0);
      IF room = 0 THEN k := k + 1; room := %[2]d; END IF;
      t(k) := t(k) || SUBSTR(x, p, room);
      p := p + room;
    END LOOP;
    used := used + NVL(LENGTH(x), 0);
  END;
BEGIN
  FOR i IN 1 .. %[1]d LOOP t(i) := NULL; END LOOP;
  LOOP
    DBMS_OUTPUT.GET_LINE(l, s);
    EXIT WHEN s <> 0;
    IF n > 0 OR used + NVL(LENGTH(l), 0) + 1 > %[1]d * %[2]d THEN n := n + 1;
    ELSE
      IF shown > 0 THEN put(CHR(10)); END IF;
      put(l);
      shown := shown + 1;
    END IF;
  END LOOP;
%[3]s  :%[4]d := n;
END;`, outChunks, outChunk, binds.String(), outChunks+1)
}()

// takeOutput reads and empties the connection's buffer. What cannot be read now is cleared before the next statement.
func (c *conn) takeOutput(ctx context.Context) string {
	if !c.prints || c.closed.Load() {
		return ""
	}
	c.stale = true
	if c.open && !c.inTx.Load() || ctx.Err() != nil { // open: the lines wait for the statement that commits
		return ""
	}
	var texts [outChunks]string
	var left int64
	args := make([]driver.NamedValue, 0, outChunks+1)
	for i := range texts {
		args = append(args, driver.NamedValue{Ordinal: i + 1, Value: goora.Out{Dest: &texts[i], Size: outChunk}})
	}
	args = append(args, driver.NamedValue{Ordinal: outChunks + 1, Value: goora.Out{Dest: &left}})
	if err := c.runReader(ctx, args); err != nil {
		return ""
	}
	c.stale = false
	out := strings.Join(texts[:], "")
	if left > 0 {
		out += fmt.Sprintf("\n(%d more lines of DBMS_OUTPUT are not shown)", left)
	}
	return out
}

// runReader keeps the statement open: go-ora closes a cursor with a round trip of its own.
func (c *conn) runReader(ctx context.Context, args []driver.NamedValue) (err error) {
	defer c.panicked(&err)
	if c.reader == nil {
		c.reader = goora.NewStmt(readOutput, c.Connection)
	}
	if _, err = c.reader.ExecContext(ctx, args); err != nil {
		c.reader = nil
	}
	return err
}

// before clears what an earlier statement that nobody asked about (a trigger behind a saved edit) left in the buffer.
func (c *conn) before(p *printed) {
	if p != nil && c.stale && !c.open { // open: they are lines that wait
		c.takeOutput(p.ctx)
	}
}

// track keeps c.open. Outside a transaction of the user's go-ora commits with every block, and so with readOutput: that
// must not end what a statement left open, such as the row locks of a SELECT ... FOR UPDATE on a pinned connection.
// DML, blocks and a CALL (commitCall) were committed when they ended.
func (c *conn) track(query string, err error) {
	if c.inTx.Load() { // every write is, and reading commits nothing there: what waited is read now
		c.open = false
		return
	}
	switch w := sqlbase.FirstWord(query); w {
	case "SELECT", "WITH":
		c.open = c.open || forUpdateRe.MatchString(query)
	case "INSERT", "UPDATE", "DELETE", "MERGE", "BEGIN", "DECLARE", "CALL", "COMMIT", "ROLLBACK":
		c.open = c.open && err != nil
	case "ALTER":
	default:
		c.open = !sqlbase.IsDDL(w)
	}
}

// after reads the output of the statement that ended.
func (c *conn) after(p *printed, query string, err error) {
	c.track(query, err)
	if p != nil {
		p.text = c.takeOutput(p.ctx)
		return
	}
	switch sqlbase.FirstWord(query) {
	case "ALTER", "COMMIT", "ROLLBACK", "SAVEPOINT": // the session's own statements, which print nothing
	case "SELECT", "WITH": // reading a view may run a function that prints; the catalog queries do not, and quote no name
		c.stale = c.stale || strings.Contains(query, ` FROM "`)
	default:
		c.stale = true
	}
}
