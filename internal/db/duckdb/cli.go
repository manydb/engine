// Package duckdb is the DuckDB driver. DuckDB has no pure-Go client and the release binaries are built without
// cgo, so the driver runs the duckdb command-line tool once per call (-json output). The file is opened and
// closed by each call: nothing stays locked while manydb is idle, and session state (temporary tables, SET)
// does not carry from one statement to the next.
// shortcut: one process per call; link libduckdb through cgo for a long-lived connection if start-up time matters.
package duckdb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// cli is a sqlbase.Backend over the duckdb command-line tool.
type cli struct {
	bin, path string
	readOnly  bool
	quiet     bool      // the tool logs warnings, to stdout and so in front of the JSON: every script turns that off (an older tool has no such setting)
	triggers  bool      // the engine has them
	file      *fileLock // shared by every session on the file
}

const stepCol = "manydb_step"

func lit(v any) string {
	return sqlbase.Lit(v, false, func(b []byte) string { return fmt.Sprintf("from_hex('%x')", b) })
}

// run feeds script to the tool on stdin and returns what it printed. A non-zero exit is an error carrying the
// tool's message; out still holds what was printed before it. It waits for the other calls on the file, and a moment for
// another program that has it open.
func (c *cli) run(ctx context.Context, script string) (out []byte, err error) {
	if err := c.file.lock(ctx, c.readOnly); err != nil {
		return nil, err
	}
	defer c.file.unlock()
	for end, wait := time.Now().Add(lockWait), 20*time.Millisecond; ; wait = min(2*wait, 200*time.Millisecond) {
		out, err = c.tool(ctx, script)
		var used errInUse
		if !errors.As(err, &used) || time.Now().After(end) {
			return out, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w (%w)", used, ctx.Err())
		case <-time.After(wait):
		}
	}
}

func (c *cli) tool(ctx context.Context, script string) (out []byte, err error) {
	if c.quiet {
		script = "SET enable_logging = false;\n" + script
	}
	args := []string{"-json", "-bail", "-no-init", "-batch"}
	if c.readOnly {
		args = append(args, "-readonly")
	}
	cmd := exec.CommandContext(ctx, c.bin, append(args, c.path)...)
	cmd.Env = append(os.Environ(), "TZ=UTC", "DUCKDB_AGENT_MODE=0") // timestamps with time zone print in UTC, whatever the machine's zone
	cmd.Stdin = strings.NewReader(script)
	stdout, stderr := answer{most: sqlbase.AnswerLimit(ctx)}, bytes.Buffer{}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return stdout.buf.Bytes(), ctx.Err()
	}
	if stdout.over {
		return nil, sqlbase.ErrLongAnswer
	}
	if runErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = runErr.Error()
		}
		if used, ok := c.inUse(msg); ok {
			return nil, used
		}
		return stdout.buf.Bytes(), errors.New(msg)
	}
	return stdout.buf.Bytes(), nil
}

// answer keeps what the tool prints, up to most bytes (0 = all). More than that ends the tool.
type answer struct {
	buf  bytes.Buffer // not embedded: its ReadFrom would pass Write by
	most int
	over bool
}

func (a *answer) Write(p []byte) (int, error) {
	if a.over = a.over || a.most > 0 && a.buf.Len()+len(p) > a.most; a.over {
		return 0, sqlbase.ErrLongAnswer
	}
	return a.buf.Write(p)
}

// one terminates a statement for the script: a trailing ; is dropped and the new one goes on its own line, so a
// statement ending in a -- comment is still terminated.
func one(stmt string) string {
	return strings.TrimRight(strings.TrimSpace(stmt), "; \t\r\n") + "\n;\n"
}

var describable = map[string]bool{"SELECT": true, "WITH": true, "FROM": true, "VALUES": true, "TABLE": true,
	"PIVOT": true, "PIVOT_WIDER": true, "PIVOT_LONGER": true, "UNPIVOT": true}

func (c *cli) Query(ctx context.Context, text string, args []any, limit int) (*db.Result, error) {
	text, err := sqlbase.Inline(text, args, dialect.Param, lit)
	if err != nil {
		return nil, err
	}
	if text, err = db.DuckDBScript(text); err != nil {
		return nil, err
	}
	if !sqlbase.RowStatement("duckdb", text) {
		if _, err := c.run(ctx, one(text)); err != nil {
			return nil, err
		}
		// shortcut: the tool does not print how many rows a statement changed.
		return &db.Result{Message: "OK"}, nil
	}
	run, trim := text, 0
	if w, ok := db.PageStatement("duckdb", text, limit+1, 0); ok && limit > 0 {
		run, trim = w, limit // let the engine stop instead of printing a huge result
	}
	script := one(run)
	typed := describable[sqlbase.FirstWord(text)] && db.IsReadOnly("duckdb", text)
	if typed {
		script += "DESCRIBE " + one(text) // after the statement, so an error is reported for the statement itself
	}
	out, runErr := c.run(ctx, script)
	sets, perr := parseSets(out)
	if runErr != nil && (len(sets) == 0 || !typed) {
		return nil, runErr
	}
	if perr != nil || len(sets) == 0 { // not JSON: a plain-text answer such as EXPLAIN's plan
		res := &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "result", Type: "VARCHAR"}}}
		for _, l := range strings.Split(strings.TrimRight(string(out), "\n"), "\n") {
			res.Rows = append(res.Rows, []any{l})
		}
		return res, nil
	}
	res := &db.Result{HasRows: true}
	data := sets[0]
	if typed && len(sets) > 1 {
		for _, r := range sets[1].cells(nil) {
			if len(r) >= 2 {
				res.Columns = append(res.Columns, db.ResultColumn{Name: sqlbase.Str(r[0]), Type: sqlbase.Str(r[1])})
			}
		}
	}
	if len(res.Columns) == 0 || len(data.names) > 0 && len(data.names) != len(res.Columns) {
		res.Columns = nil
		for _, n := range data.names {
			res.Columns = append(res.Columns, db.ResultColumn{Name: n})
		}
	}
	res.Rows = data.cells(res.Columns)
	for i, r := range res.Rows { // every row has the same keys in the same order, but be safe against a short one
		for len(r) < len(res.Columns) {
			r = append(r, nil)
		}
		res.Rows[i] = r
	}
	cut := limit
	if trim > 0 {
		cut = trim
	}
	if cut > 0 && len(res.Rows) > cut {
		res.Rows, res.Truncated = res.Rows[:cut], true
	}
	return res, nil
}

// rowMissed is what a script stops with when the row of an edit is gone or has other values.
const rowMissed = "manydb: the row is not as it was"

func (c *cli) Run(ctx context.Context, stmts []db.Statement, atomic bool) (int, error) {
	if len(stmts) == 0 {
		return 0, nil
	}
	if atomic {
		if ran, done, err := c.runBulk(ctx, stmts); done {
			return ran, err
		}
	}
	var b strings.Builder
	if atomic {
		b.WriteString("BEGIN TRANSACTION;\n")
	}
	for i, st := range stmts {
		text, err := sqlbase.Inline(st.Text, st.Args, dialect.Param, lit)
		if err == nil {
			text, err = db.DuckDBScript(text)
		}
		if err != nil {
			return i, err
		}
		if ck := db.CheckAfter(stmts, i, 0); ck != nil && atomic { // before the statement: the tool prints no count after it
			look, err := sqlbase.Inline("SELECT CASE WHEN "+ck.Bad()+" THEN error('"+rowMissed+"') END FROM ("+ck.Text+")", ck.Args, dialect.Param, lit)
			if err == nil {
				look, err = db.DuckDBScript(look)
			}
			if err != nil {
				return i, err
			}
			b.WriteString(one(look))
		}
		b.WriteString(one(text))
		fmt.Fprintf(&b, "SELECT %d AS %s;\n", i+1, stepCol) // a marker per finished statement: how far the script got
	}
	if atomic {
		b.WriteString("COMMIT;\n")
	}
	out, err := c.run(ctx, b.String())
	if err == nil {
		return len(stmts), nil
	}
	ran := c.finished(out)
	if ran < len(stmts) && strings.Contains(err.Error(), rowMissed) { // rolled back: the row is as the others left it
		ck := db.CheckAfter(stmts, ran, 0)
		if res, qerr := c.Query(ctx, ck.Text, ck.Args, 0); qerr == nil && len(res.Rows) == 1 {
			if err := sqlbase.Judge(ck, res.Rows[0]); err != nil {
				return ran, err
			}
		}
		return ran, db.ErrRowGone
	}
	if ran >= len(stmts) { // every statement ran and the COMMIT failed
		ran = len(stmts) - 1
		if atomic && ctx.Err() != nil { // the tool was stopped somewhere in the COMMIT
			err = db.Unconfirmed(err)
		}
	}
	return ran, err
}

// finished is the last marker in what a script printed.
func (c *cli) finished(out []byte) (ran int) {
	sets, _ := parseSets(out)
	for _, s := range sets {
		if len(s.names) == 1 && s.names[0] == stepCol && len(s.rows) == 1 {
			ran = int(sqlbase.Int(s.cells(nil)[0][0]))
		}
	}
	return ran
}

// Ping only looks whether the file and the tool are still there: no connection is kept, and opening the file would hold up others.
func (c *cli) Ping(context.Context) error {
	for _, p := range []string{c.path, c.bin} {
		if _, err := os.Stat(p); err != nil {
			return err
		}
	}
	return nil
}

func (c *cli) Close() error { return nil }

type set struct {
	names []string
	rows  [][]any // the raw JSON of each value until cells converts it
}

// cells converts the values, in place, by the types of cols (nil: not known).
func (s set) cells(cols []db.ResultColumn) [][]any {
	for _, r := range s.rows {
		for i, v := range r {
			typ := ""
			if i < len(cols) {
				typ = cols[i].Type
			}
			if raw, ok := v.(json.RawMessage); ok {
				r[i] = value(raw, typ)
			}
		}
	}
	return s.rows
}

// parseSets reads the tool's output: one JSON array of objects per row-returning statement. Keys keep their
// order (and may repeat: SELECT 1 AS a, 2 AS a), which encoding/json's maps would lose.
func parseSets(out []byte) ([]set, error) {
	dec := json.NewDecoder(bytes.NewReader(fixNumbers(out)))
	dec.UseNumber()
	var sets []set
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return sets, nil
		}
		if err != nil {
			return sets, err
		}
		if d, ok := tok.(json.Delim); !ok || d != '[' {
			return sets, fmt.Errorf("unexpected output")
		}
		var s set
		for dec.More() {
			tok, err := dec.Token()
			if err != nil {
				return sets, err
			}
			if d, ok := tok.(json.Delim); !ok || d != '{' {
				return sets, fmt.Errorf("unexpected output")
			}
			var row []any
			first := s.names == nil
			for dec.More() {
				k, err := dec.Token()
				if err != nil {
					return sets, err
				}
				var raw json.RawMessage
				if err := dec.Decode(&raw); err != nil {
					return sets, err
				}
				if first {
					s.names = append(s.names, fmt.Sprint(k))
				}
				row = append(row, raw)
			}
			if _, err := dec.Token(); err != nil { // }
				return sets, err
			}
			if first && s.names == nil {
				s.names = []string{}
			}
			s.rows = append(s.rows, row)
		}
		if _, err := dec.Token(); err != nil { // ]
			return sets, err
		}
		sets = append(sets, s)
	}
}

// value converts one JSON value: numbers to int64 / float64 (or text when they fit neither), nested lists and
// structs to their JSON text. typ is the column's type: a JSON column keeps its text ("5" is not 5), a BLOB becomes bytes.
func value(raw json.RawMessage, typ string) any {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 {
		return nil
	}
	if typ == "JSON" && t[0] != 'n' { // shortcut: null is both a JSON null and no value here; a table browse tells them apart (readAs)
		return string(t)
	}
	switch t[0] {
	case 'n':
		return nil
	case 't':
		return true
	case 'f':
		return false
	case '"':
		var s string
		if json.Unmarshal(t, &s) == nil {
			if typ == "BLOB" {
				return blob(s)
			}
			return s
		}
		return string(t)
	case '[', '{':
		if floatRe.MatchString(typ) {
			t = shortFloats(t, typ)
		}
		var buf bytes.Buffer
		if json.Compact(&buf, t) == nil {
			return buf.String()
		}
		return string(t)
	}
	if n, err := strconv.ParseInt(string(t), 10, 64); err == nil {
		return n
	}
	if !bytes.ContainsAny(t, ".eE") { // an integer past int64 (UBIGINT, HUGEINT printed bare): keep every digit
		return string(t)
	}
	if f, err := strconv.ParseFloat(string(t), 64); err == nil {
		if typ == "FLOAT" {
			return sqlbase.Short(float32(f))
		}
		return f
	}
	return string(t)
}

// blob reads DuckDB's text of a BLOB: \xNN for a byte that is not plain ASCII (or is a backslash or a quote), else the character.
func blob(s string) []byte {
	b := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && s[i+1] == 'x' {
			if n, err := strconv.ParseUint(s[i+2:i+4], 16, 8); err == nil {
				b = append(b, byte(n))
				i += 3
				continue
			}
		}
		b = append(b, s[i])
	}
	return b
}

// fixNumbers quotes the bare NaN, Infinity and -Infinity the tool prints for such doubles, and writes the NULL
// of a JSON[] in lower case: they are not JSON.
func fixNumbers(out []byte) []byte {
	if !bytes.Contains(out, []byte("NaN")) && !bytes.Contains(out, []byte("Infinity")) && !bytes.Contains(out, []byte("NULL")) {
		return out
	}
	var b bytes.Buffer
	in := false
	for i := 0; i < len(out); i++ {
		c := out[i]
		if in {
			b.WriteByte(c)
			if c == '\\' && i+1 < len(out) {
				i++
				b.WriteByte(out[i])
			} else if c == '"' {
				in = false
			}
			continue
		}
		if c == '"' {
			in = true
			b.WriteByte(c)
			continue
		}
		if bytes.HasPrefix(out[i:], []byte("NULL")) {
			b.WriteString("null")
			i += len("NULL") - 1
			continue
		}
		done := false
		for _, w := range []string{"-Infinity", "Infinity", "NaN"} {
			if bytes.HasPrefix(out[i:], []byte(w)) {
				b.WriteString(`"` + w + `"`)
				i += len(w) - 1
				done = true
				break
			}
		}
		if !done {
			b.WriteByte(c)
		}
	}
	return b.Bytes()
}
