// Package libsql is the driver for libSQL servers (sqld) and Turso, which is libSQL as a hosted service. Both speak
// the "Hrana over HTTP" pipeline protocol: JSON requests to /v2/pipeline, integers as text and blobs as base64, so
// every SQLite value arrives exactly. The dialect and the catalog are SQLite's.
//
// Each request opens and closes its own stream. A set of grid edits goes out as one batch that begins, runs and
// commits (or rolls back) on the server, so it is atomic. A transaction is not held open between requests: the server
// drops an idle stream after a few seconds and rolls it back, which would lose a user's work without a word.
// shortcut: so BEGIN is refused in the editor; upgrade: keep the stream open with a heartbeat and offer db.Pinner.
package libsql

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/httpapi"
	"manydb/internal/db/sqlbase"
	"manydb/internal/db/sqlite"
)

func init() {
	db.Register(drv{name: config.LibSQL, label: "libSQL", scheme: "http", engine: engineFor("libSQL")})
	db.Register(drv{name: config.Turso, label: "Turso", scheme: "https", engine: engineFor("Turso")})
}

type drv struct {
	name, label, scheme string
	engine              *sqlbase.Engine
}

func (d drv) Name() string { return d.name }

func engineFor(label string) *sqlbase.Engine {
	e := sqlite.Engine(label)
	e.AsStored = nil // the values come as they are stored: nothing here parses a date
	objects := e.Objects
	e.Objects = func(ctx context.Context, s *sqlbase.Session, schema string) ([]db.Object, error) {
		all, err := objects(ctx, s, schema)
		var out []db.Object
		for _, o := range all {
			if !strings.HasPrefix(o.Name, "libsql_") && !strings.HasPrefix(o.Name, "_litestream_") { // the server's own tables
				out = append(out, o)
			}
		}
		return out, err
	}
	return e
}

func (d drv) Open(ctx context.Context, c config.Connection, dial db.DialFunc) (db.Session, error) {
	base, err := httpapi.Endpoint(c, d.scheme)
	if err != nil {
		return nil, err
	}
	if d.name == config.Turso && c.Password == "" {
		return nil, fmt.Errorf("connection %q: Turso needs a database token as the password (turso db tokens create)", c.Name)
	}
	api, err := httpapi.New(d.label, base, c, dial)
	if err != nil {
		return nil, err
	}
	if c.Password != "" {
		api.Auth = func(r *http.Request, _ []byte) error {
			r.Header.Set("Authorization", "Bearer "+c.Password)
			return nil
		}
	}
	cl := &client{api: api}
	octx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := cl.Query(octx, "SELECT sqlite_version()", nil, 1)
	if err != nil {
		api.Close()
		return nil, fmt.Errorf("connect to %s: %w", d.label, err)
	}
	info := d.label
	if len(res.Rows) == 1 {
		info += " (SQLite " + sqlbase.Str(res.Rows[0][0]) + ")"
	}
	for _, st := range c.Bootstrap {
		if _, err := cl.Query(octx, st, nil, 1); err != nil {
			api.Close()
			return nil, fmt.Errorf("bootstrap (%s): %w", st, err)
		}
	}
	name := c.Database
	if name == "" { // the server has one database per address; its host names it (shop-acme.turso.io)
		if _, h, _, err := config.SplitEndpointHost(c.Host); err == nil && d.name == config.Turso {
			name, _, _ = strings.Cut(h, ".")
		} else {
			name = "main"
		}
	}
	return sqlbase.Open(d.engine, c, cl, info, name, ""), nil
}

// client is a sqlbase.Backend over the pipeline endpoint.
type client struct{ api *httpapi.Client }

type value struct {
	Type   string  `json:"type"`
	Value  any     `json:"value,omitempty"`
	Base64 *string `json:"base64,omitempty"`
}

type stmt struct {
	SQL      string  `json:"sql"`
	Args     []value `json:"args,omitempty"`
	WantRows bool    `json:"want_rows"`
}

type stmtResult struct {
	Cols []struct {
		Name string `json:"name"`
		Decl string `json:"decltype"`
	} `json:"cols"`
	Rows     [][]value `json:"rows"`
	Affected int64     `json:"affected_row_count"`
}

type apiError struct {
	Message string `json:"message"`
	Code    string `json:"code"`
}

func (e *apiError) Error() string { return strings.TrimPrefix(e.Message, "SQLite error: ") }

// arg encodes one bound value. Text that is not UTF-8 has no JSON form.
func arg(v any) (value, error) {
	switch x := v.(type) {
	case nil:
		return value{Type: "null"}, nil
	case int64:
		return value{Type: "integer", Value: strconv.FormatInt(x, 10)}, nil
	case int:
		return value{Type: "integer", Value: strconv.Itoa(x)}, nil
	case bool:
		if x {
			return value{Type: "integer", Value: "1"}, nil
		}
		return value{Type: "integer", Value: "0"}, nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return value{}, fmt.Errorf("%v cannot be sent as a number", x)
		}
		return value{Type: "float", Value: x}, nil
	case []byte:
		b := base64.StdEncoding.EncodeToString(x)
		return value{Type: "blob", Base64: &b}, nil
	case time.Time:
		return value{Type: "text", Value: x.Format("2006-01-02 15:04:05.999999999")}, nil
	}
	s := fmt.Sprint(v)
	if !utf8.ValidString(s) {
		return value{}, errors.New("the text is not valid UTF-8: save it as a blob")
	}
	return value{Type: "text", Value: s}, nil
}

func (v value) decode() any {
	switch v.Type {
	case "null":
		return nil
	case "integer":
		s := fmt.Sprint(v.Value)
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
		return s
	case "float":
		if n, ok := v.Value.(json.Number); ok {
			if f, err := n.Float64(); err == nil {
				return f
			}
		}
		return sqlbase.Str(v.Value)
	case "blob":
		if v.Base64 == nil {
			return []byte{}
		}
		b, err := base64.RawStdEncoding.DecodeString(strings.TrimRight(*v.Base64, "=")) // servers leave the padding out
		if err == nil {
			return b
		}
		return *v.Base64
	}
	return sqlbase.Str(v.Value)
}

func newStmt(text string, args []any, rows bool) (stmt, error) {
	st := stmt{SQL: text, WantRows: rows}
	for _, a := range args {
		v, err := arg(a)
		if err != nil {
			return st, err
		}
		st.Args = append(st.Args, v)
	}
	return st, nil
}

// noTx answers BEGIN and its kin: each request is its own session, so the statements after it would commit one by one.
func (c *client) noTx(text string) error {
	if !sqlite.TxControl(text) {
		return nil
	}
	return fmt.Errorf("%s: a transaction cannot stay open between statements over HTTP; the edits you commit in the grid run in one transaction", c.api.Label)
}

// pipeline sends one request on a stream of its own and decodes its result into out.
// noAnswer is an error after which the server may have run the request.
type noAnswer struct{ error }

func (e noAnswer) Unwrap() error { return e.error }

func (c *client) pipeline(ctx context.Context, request map[string]any, out any) error {
	body, err := json.Marshal(map[string]any{"baton": nil, "requests": []any{request, map[string]string{"type": "close"}}})
	if err != nil {
		return err
	}
	status, _, raw, err := c.api.Do(ctx, http.MethodPost, "/v2/pipeline", nil, body)
	if err != nil {
		if httpapi.NotSent(err) {
			return err
		}
		return noAnswer{err}
	}
	if status >= 500 {
		return noAnswer{c.refused(status, raw)}
	}
	if status >= 300 {
		return c.refused(status, raw)
	}
	var ans struct {
		Results []struct {
			Type     string    `json:"type"`
			Error    *apiError `json:"error"`
			Response struct {
				Result json.RawMessage `json:"result"`
			} `json:"response"`
		} `json:"results"`
	}
	if err := json.Unmarshal(raw, &ans); err != nil || len(ans.Results) == 0 {
		return noAnswer{fmt.Errorf("%s: the answer is not a pipeline result: is this a libSQL server?", c.api.Label)}
	}
	if e := ans.Results[0].Error; e != nil {
		e.Message = c.api.Text(e.Message)
		return e
	}
	return httpapi.Decode(ans.Results[0].Response.Result, out)
}

func (c *client) refused(status int, raw []byte) error {
	if h := httpapi.Hint(status, "the token"); h != "" {
		return fmt.Errorf("%s: %s", c.api.Label, h)
	}
	var e struct {
		Error   any    `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &e) == nil {
		if t, ok := e.Error.(string); ok && t != "" {
			return errors.New(c.api.Text(t))
		}
		if e.Message != "" {
			return errors.New(c.api.Text(e.Message))
		}
	}
	return fmt.Errorf("%s: %d %s", c.api.Label, status, http.StatusText(status))
}

func (c *client) Query(ctx context.Context, text string, args []any, limit int) (*db.Result, error) {
	if err := c.noTx(text); err != nil {
		return nil, err
	}
	if limit > 0 { // the answer holds every row at once
		text, _ = db.LimitStatement("sqlite", text, limit+1)
	}
	st, err := newStmt(text, args, true)
	if err != nil {
		return nil, err
	}
	var r stmtResult
	if err := c.pipeline(ctx, map[string]any{"type": "execute", "stmt": st}, &r); err != nil {
		var na noAnswer
		if errors.As(err, &na) {
			err = na.error
		}
		return nil, err
	}
	res := &db.Result{Affected: r.Affected, HasRows: len(r.Cols) > 0}
	for _, col := range r.Cols {
		res.Columns = append(res.Columns, db.ResultColumn{Name: col.Name, Type: col.Decl})
	}
	for _, row := range r.Rows {
		if limit > 0 && len(res.Rows) == limit {
			res.Truncated = true
			break
		}
		vals := make([]any, len(row))
		for i, v := range row {
			vals[i] = v.decode()
		}
		res.Rows = append(res.Rows, vals)
	}
	return res, nil
}

type condition struct {
	Type string     `json:"type"`
	Step *int       `json:"step,omitempty"`
	Cond *condition `json:"cond,omitempty"`
}

func ok(step int) *condition { return &condition{Type: "ok", Step: &step} }

// Run sends the statements as one batch between BEGIN and COMMIT: each step runs only when the one before it worked,
// and the last rolls back unless the COMMIT did. A row that is gone has to stop the batch from inside, so the step that
// looks for it fails on purpose: json() of a text that is no JSON is an error.
func (c *client) Run(ctx context.Context, stmts []db.Statement, atomic bool) (int, error) {
	if !atomic {
		for i, st := range stmts {
			res, err := c.Query(ctx, st.Text, st.Args, 0)
			if err == nil {
				err = sqlbase.RowStillThere(ctx, c, stmts, i, res.Affected)
			}
			if err != nil {
				return i, err
			}
		}
		return len(stmts), nil
	}
	type step struct {
		Condition *condition `json:"condition,omitempty"`
		Stmt      stmt       `json:"stmt"`
	}
	steps := []step{{Stmt: stmt{SQL: "BEGIN IMMEDIATE"}}}
	of, looks := []int{0}, map[int]*db.RowCheck{} // the statement behind each step, and the steps that look for its row
	for i, st := range stmts {
		if err := c.noTx(st.Text); err != nil {
			return i, err
		}
		s, err := newStmt(st.Text, st.Args, false)
		if err != nil {
			return i, err
		}
		steps, of = append(steps, step{ok(len(steps) - 1), s}), append(of, i)
		if ck := db.CheckAfter(stmts, i, 0); ck != nil {
			if s, err = newStmt("SELECT CASE WHEN changes() = 0 AND (SELECT "+ck.Bad()+" FROM ("+ck.Text+")) THEN json('gone' || changes()) END", ck.Args, false); err != nil {
				return i, err
			}
			looks[len(steps)] = ck
			steps, of = append(steps, step{ok(len(steps) - 1), s}), append(of, i)
		}
	}
	commit := len(steps)
	steps = append(steps, step{ok(commit - 1), stmt{SQL: "COMMIT"}}, step{&condition{Type: "not", Cond: ok(commit)}, stmt{SQL: "ROLLBACK"}})
	var r struct {
		Results []json.RawMessage `json:"step_results"`
		Errors  []*apiError       `json:"step_errors"`
	}
	if err := c.pipeline(ctx, map[string]any{"type": "batch", "batch": map[string]any{"steps": steps}}, &r); err != nil {
		if errors.As(err, &noAnswer{}) {
			err = db.Unconfirmed(err)
		}
		return 0, err
	}
	for i, e := range r.Errors {
		if e == nil || i > commit {
			continue
		}
		at := len(stmts) - 1
		if i < commit {
			at = of[i]
		}
		if ck := looks[i]; ck != nil && strings.Contains(e.Message, "malformed JSON") {
			if len(ck.Seen) > 0 { // which of the values it was: the batch is rolled back, and the row is as the others left it
				if res, err := c.Query(ctx, ck.Text, ck.Args, 0); err == nil && len(res.Rows) == 1 {
					if err := sqlbase.Judge(ck, res.Rows[0]); err != nil {
						return at, err
					}
				}
			}
			return at, db.ErrRowGone
		}
		e.Message = c.api.Text(e.Message)
		return at, e
	}
	if len(r.Results) <= commit || len(r.Results[commit]) == 0 || string(r.Results[commit]) == "null" {
		return 0, db.Unconfirmed(errors.New("libsql: the answer has no result for the commit"))
	}
	return len(stmts), nil
}

func (c *client) Ping(ctx context.Context) error {
	_, err := c.Query(ctx, "SELECT 1", nil, 1)
	return err
}

func (c *client) Close() error { return c.api.Close() }

var _ sqlbase.Backend = (*client)(nil)
