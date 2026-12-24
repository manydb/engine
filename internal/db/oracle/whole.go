package oracle

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf16"

	goora "github.com/sijms/go-ora/v2"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// go-ora reads the first 32 KB of a JSON value, and of a CLOB or BLOB that is checked to be JSON, and throws away the
// locator that the rest is read with. These are the types it leaves such a column with; it fetches any other LOB whole
// and names it LongVarChar or LongRaw.
const (
	jsonBlob = "OCIBlobLocator"
	jsonClob = "OCIClobLocator"
	cutAfter = 0x8000
)

// describeQuery lists the columns of a query without running it, one row each: type, whether shownAs can write the values
// of its user type (of a BLOB: whether a table or view that the query names has one of this name that is checked to be
// JSON), that type's owner and name, and the column's name. There is no row when go-ora reads all of them right. It is a
// query itself, because go-ora commits with every block.
var describeQuery = `WITH FUNCTION manydb_columns(q CLOB) RETURN SYS.ODCIVARCHAR2LIST IS
  c INTEGER; n INTEGER; t DBMS_SQL.DESC_TAB3; l SYS.ODCIVARCHAR2LIST := SYS.ODCIVARCHAR2LIST(); plain VARCHAR2(1); converts BOOLEAN := FALSE;
BEGIN
  c := DBMS_SQL.OPEN_CURSOR;
  DBMS_SQL.PARSE(c, q, DBMS_SQL.NATIVE);
  DBMS_SQL.DESCRIBE_COLUMNS3(c, n, t);
  DBMS_SQL.CLOSE_CURSOR(c);
  FOR i IN 1 .. n LOOP
    plain := NULL;
    converts := converts OR t(i).col_type IN (58, 108, 109, 111, 112, 113, 119, 127, 183);
    IF t(i).col_type = 109 AND DBMS_DB_VERSION.VERSION >= 19 THEN
      FOR x IN (` + plainType + `) LOOP plain := 'y'; END LOOP;
    ELSIF t(i).col_type = 113 THEN
      FOR x IN (SELECT 1 FROM all_json_columns j WHERE j.column_name = t(i).col_name AND j.data_type = 'BLOB' AND INSTR(UPPER(q), UPPER(j.table_name)) > 0) LOOP plain := 'y'; END LOOP;
    END IF;
    l.EXTEND;
    l(i) := SUBSTRB(t(i).col_type || '"' || plain || '"' || t(i).col_schema_name || '"' || t(i).col_type_name || '"' || t(i).col_name, 1, 4000);
  END LOOP;
  IF NOT converts THEN l.DELETE; END IF;
  RETURN l;
EXCEPTION WHEN OTHERS THEN
  IF DBMS_SQL.IS_OPEN(c) THEN DBMS_SQL.CLOSE_CURSOR(c); END IF;
  RAISE;
END;
SELECT column_value FROM TABLE(manydb_columns(:1))`

// column is one that a query answers.
type column struct {
	name       string
	typ        int    // its number in DBMS_SQL
	as         string // go-ora's name for the type, or the name of a user's type; "" when go-ora reads the column right
	owner, mod string // of a user's type, see shownAs
	plain      bool   // the same
	needs      bool   // go-ora fails on it, or shows something else, without the expression of read
	hint       string // what the user can write instead, with %s for the column
}

// parseColumn reads a row of describeQuery.
func parseColumn(line string) column {
	f := strings.SplitN(line, `"`, 5)
	if len(f) < 5 {
		return column{}
	}
	c := column{name: f[4]}
	c.typ, _ = strconv.Atoi(f[0])
	switch c.typ {
	case 112:
		c.as = "LongVarChar"
	case 113:
		if c.as = "LongRaw"; f[1] != "" { // shown as text, unlike the bytes of another BLOB
			c.as = jsonBlob
		}
	case 119:
		c.as = jsonBlob
	case 127:
		c.as, c.needs, c.hint = "VECTOR", true, "JSON_SERIALIZE(FROM_VECTOR(%s RETURNING CLOB) RETURNING CLOB)"
	case 183:
		c.as = "IntervalDS_DTY"
	case 58, 108, 109, 111:
		c.owner, c.as, c.needs, c.plain = f[2], f[3], true, f[1] != ""
		switch {
		case c.as == "XMLTYPE": // go-ora reads one that is not NULL
			c.as, c.needs, c.hint = "XMLType", false, "XMLSERIALIZE(CONTENT %s AS CLOB)"
		case c.as == "ANYDATA":
			c.hint = "SYS.ANYDATA.GETTYPENAME(%s)"
		case c.typ == 111:
			c.mod = "REF"
		case c.plain:
			c.hint = "JSON_OBJECT('v' VALUE %s RETURNING CLOB)"
		}
	}
	return c
}

// read is the expression that go-ora reads the column right with, from what wrapped calls it.
func (c column) read(from string) string {
	typ := ""
	switch {
	case c.typ == 119:
		typ = "JSON"
	case c.typ == 183: // go-ora loses the digits of a second after the sixth
		return "TO_CHAR(" + q(from) + ")"
	case c.as == "VECTOR", c.as == "ANYDATA":
		typ = c.as
	case c.as == "XMLType":
		typ = "XMLTYPE"
	case c.needs:
		return shownAs(from, c.owner, c.as, c.mod, c.plain)
	default:
		return q(from)
	}
	return readAs(db.Column{Name: from, Type: typ}) // as in the grid
}

// describe gives the columns of a query without running it, none when go-ora reads all of them right.
func (c *conn) describe(ctx context.Context, query string) (cols []column, err error) {
	defer c.panicked(&err)
	arg, st := driver.Value(query), c.describer
	// go-ora commits when it runs a statement again, and with that the locks of an open one would go
	keep := c.inTx.Load() || !c.open
	if len(query) > 4000 { // more than a text bound in a query holds
		arg, keep = goora.Clob{String: query, Valid: true}, false
	}
	if st == nil || !keep {
		st = goora.NewStmt(describeQuery, c.Connection)
	}
	if c.describer == nil && keep { // it stays open, as reader does
		c.describer = st
	}
	r, err := st.QueryContext(ctx, []driver.NamedValue{{Ordinal: 1, Value: arg}})
	defer func() {
		if err != nil && st == c.describer {
			c.describer = nil
		}
		if st != c.describer && !c.closed.Load() {
			st.Close() // else its cursor counts until the session ends
		}
	}()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	for line := make([]driver.Value, 1); ; {
		if err := r.Next(line); errors.Is(err, io.EOF) {
			return cols, nil
		} else if err != nil {
			return nil, err
		}
		cols = append(cols, parseColumn(sqlbase.Str(line[0])))
	}
}

// wrapped is query as a subquery whose columns are read with their expressions. NO_MERGE has it answer each value once,
// however often an expression names it (a function may stand behind it), and a CLOB or BLOB that comes out of it is no
// longer one that go-ora cuts. renamed gives the columns names of their own, for a query that has a name twice.
func wrapped(query string, cols []column, renamed bool) string {
	names, list := make([]string, len(cols)), make([]string, len(cols))
	for i, c := range cols {
		if names[i] = c.name; renamed {
			names[i] = "C" + strconv.Itoa(i+1)
		}
		list[i], names[i] = c.read(names[i]), q(names[i])
	}
	pick := "SELECT /*+ NO_MERGE(manydb_q) */ " + strings.Join(list, ", ") + " FROM "
	if renamed {
		return "WITH manydb_q (" + strings.Join(names, ", ") + ") AS (\n" + query + "\n) " + pick + "manydb_q"
	}
	return pick + "(\n" + query + "\n) manydb_q"
}

var withRe = regexp.MustCompile(`(?i)\bWITH\b`)

// sending is how a query of the user's is sent.
type sending struct {
	text string
	cols []column // of the query, none when go-ora reads all of them right
	own  bool     // text is the user's own: Oracle takes it as no subquery (FOR UPDATE, NEXTVAL, a LONG)
}

// sent finds the text that go-ora reads right, before anything runs: the statement must reach the server once.
func (c *conn) sent(ctx context.Context, p *printed, query string) (sending, error) {
	own := sending{text: query, own: true}
	// a browsed table is read by its quoted name, a catalog query names none so
	if c.blind || !returnsRows(query) || p == nil && (!strings.Contains(query, ` FROM "`) || strings.HasPrefix(query, "SELECT COUNT(")) {
		return own, nil
	}
	inner := strings.TrimRight(strings.TrimSpace(query), "; \t\r\n")
	var err error
	if own.cols, err = c.describe(ctx, inner); err != nil { // mostly a mistake in the query, which its own run reports better
		c.unable(err)
		return own, c.lost(ctx, err)
	}
	if len(own.cols) == 0 {
		return own, nil
	}
	for _, renamed := range []bool{false, true} {
		if renamed && withRe.MatchString(query) { // Oracle reads a WITH inside a WITH again for each time it is named
			break
		}
		w := sending{text: wrapped(inner, own.cols, renamed), cols: own.cols}
		if _, err = c.describe(ctx, w.text); err == nil {
			return w, nil
		}
		if lost := c.lost(ctx, err); lost != nil {
			return own, lost
		}
	}
	for _, x := range own.cols {
		if x.needs {
			why, _, _ := strings.Cut(err.Error(), "\n")
			how := "leave it out"
			if x.hint != "" {
				how += ", or select it as " + fmt.Sprintf(x.hint, x.name)
			}
			return own, fmt.Errorf("the driver cannot read column %s of type %s in this statement: %s (manydb converts it in a subquery, and Oracle does not take the statement as one: %s)", x.name, x.as, how, why)
		}
	}
	return own, nil
}

// unable remembers that this account cannot run describeQuery itself: it has no right to DBMS_SQL. The same error with a
// line of describeQuery behind it (ORA-06512) comes from the user's query, which calls a function wrongly.
func (c *conn) unable(err error) {
	text := err.Error()
	c.blind = (strings.Contains(text, "ORA-06553") || strings.Contains(text, "ORA-06552")) && !strings.Contains(text, "ORA-06512")
}

// lost is err when the connection or the statement's time ended with it.
func (c *conn) lost(ctx context.Context, err error) error {
	if c.closed.Load() || ctx.Err() != nil || errors.Is(err, driver.ErrBadConn) {
		return err
	}
	return nil
}

// unread adds to an error of go-ora's what can be done about it.
func (s sending) unread(err error) error {
	if err == nil || !strings.HasPrefix(err.Error(), "TTC error") && !strings.Contains(err.Error(), "invalid size for GetInt64") {
		return err
	}
	for _, c := range s.cols {
		if s.own && c.as == "XMLType" {
			return fmt.Errorf("%w (the driver cannot read a NULL in column %s, an XMLTYPE: select it as %s)", err, c.name, fmt.Sprintf(c.hint, c.name))
		}
	}
	return fmt.Errorf("%w (the driver cannot read this result: leave out or convert the columns of unusual types, an XMLTYPE as XMLSERIALIZE(CONTENT col AS CLOB), a VECTOR as FROM_VECTOR(col RETURNING CLOB))", err)
}

// rows are those of d for the user: under the names and the types of the user's own query.
func (s sending) rows(c *conn, p *printed, d *goora.DataSet) *rows {
	r := &rows{DataSet: d, c: c, p: p, names: d.Columns()}
	if !s.own {
		r.names = make([]string, len(s.cols))
	}
	r.types, r.cut = make([]string, len(r.names)), make([]bool, len(r.names))
	for i := range r.names {
		r.types[i] = d.ColumnTypeDatabaseTypeName(i)
		r.cut[i] = r.types[i] == jsonBlob || r.types[i] == jsonClob // the text of a VECTOR stays cut whatever is done to it
		if !s.own {
			if r.names[i] = s.cols[i].name; s.cols[i].as != "" {
				r.types[i] = s.cols[i].as
			}
		}
	}
	return r
}

// cutValue says whether v, from a column that go-ora cuts, lacks its end.
func cutValue(v driver.Value) bool {
	switch x := v.(type) {
	case []byte:
		return len(x) == cutAfter && !json.Valid(x)
	case string:
		return (len(x) == cutAfter || len(utf16.Encode([]rune(x))) == cutAfter) && !json.Valid([]byte(x))
	}
	return false
}

func (r *rows) Columns() []string { return r.names }

func (r *rows) ColumnTypeDatabaseTypeName(i int) string { return r.types[i] }

func (r *rows) Next(dest []driver.Value) (err error) {
	defer r.c.panicked(&err)
	if err := r.DataSet.Next(dest); err != nil {
		return err
	}
	for i, v := range dest {
		if r.cut[i] && cutValue(v) {
			return fmt.Errorf("the driver reads only the first 32 KB of the value in column %s of this statement: select it as JSON_SERIALIZE(%[1]s RETURNING CLOB)", r.names[i])
		}
	}
	return nil
}
