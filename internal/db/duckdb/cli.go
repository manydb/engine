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
	"sync"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// cli is a sqlbase.Backend over the duckdb command-line tool.
type cli struct {
	bin, path string
	readOnly  bool
	quiet     bool       // the tool logs warnings, to stdout and so in front of the JSON: every script turns that off (an older tool has no such setting)
	mu        sync.Mutex // DuckDB lets one process write a file: calls run one at a time
}

const stepCol = "manydb_step"

func lit(v any) string {
	return sqlbase.Lit(v, false, func(b []byte) string { return fmt.Sprintf("from_hex('%x')", b) })
}

// run feeds script to the tool on stdin and returns what it printed. A non-zero exit is an error carrying the
// tool's message; out still holds what was printed before it.
func (c *cli) run(ctx context.Context, script string) (out []byte, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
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
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	if ctx.Err() != nil {
		return stdout.Bytes(), ctx.Err()
	}
	if runErr != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = runErr.Error()
		}
		return stdout.Bytes(), errors.New(msg)
	}
	return stdout.Bytes(), nil
}

// one terminates a statement for the script: a trailing ; is dropped and the new one goes on its own line, so a
// statement ending in a -- comment is still terminated.
func one(stmt string) string {
	return strings.TrimRight(strings.TrimSpace(stmt), "; \t\r\n") + "\n;\n"
}

var describable = map[string]bool{"SELECT": true, "WITH": true, "FROM": true, "VALUES": true, "TABLE": true}

func (c *cli) Query(ctx context.Context, text string, args []any, limit int) (*db.Result, error) {
	text, err := sqlbase.Inline(text, args, dialect.Param, lit)
	if err != nil {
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
		for _, r := range sets[1].rows {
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
	res.Rows = data.rows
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

func (c *cli) Run(ctx context.Context, stmts []db.Statement, atomic bool) (int, error) {
	if len(stmts) == 0 {
		return 0, nil
	}
	var b strings.Builder
	if atomic {
		b.WriteString("BEGIN TRANSACTION;\n")
	}
	for i, st := range stmts {
		text, err := sqlbase.Inline(st.Text, st.Args, dialect.Param, lit)
		if err != nil {
			return i, err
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
	ran := 0
	if sets, _ := parseSets(out); sets != nil {
		for _, s := range sets {
			if len(s.names) == 1 && s.names[0] == stepCol && len(s.rows) == 1 {
				ran = int(sqlbase.Int(s.rows[0][0]))
			}
		}
	}
	if ran >= len(stmts) { // every statement ran and the COMMIT failed
		ran = len(stmts) - 1
		if atomic && ctx.Err() != nil { // the tool was stopped somewhere in the COMMIT
			err = db.Unconfirmed(err)
		}
	}
	return ran, err
}

func (c *cli) Ping(ctx context.Context) error {
	_, err := c.run(ctx, "SELECT 1;\n")
	return err
}

func (c *cli) Close() error { return nil }

type set struct {
	names []string
	rows  [][]any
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
				row = append(row, value(raw))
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
// structs to their JSON text.
func value(raw json.RawMessage) any {
	t := bytes.TrimSpace(raw)
	if len(t) == 0 {
		return nil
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
			return s
		}
		return string(t)
	case '[', '{':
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
		return f
	}
	return string(t)
}

// fixNumbers quotes the bare NaN, Infinity and -Infinity the tool prints for such doubles: they are not JSON.
func fixNumbers(out []byte) []byte {
	if !bytes.Contains(out, []byte("NaN")) && !bytes.Contains(out, []byte("Infinity")) {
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
