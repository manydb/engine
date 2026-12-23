package libsql

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

var ctx = context.Background()

// server speaks the pipeline protocol over a real SQLite database, so the catalog queries and the batch conditions are
// tested against the engine itself.
type server struct {
	*httptest.Server
	pool   *sql.DB
	token  string
	mu     sync.Mutex
	bodies []string
}

func newServer(t *testing.T, token string, setup ...string) *server {
	t.Helper()
	pool, err := sql.Open("sqlite", "file::memory:")
	if err != nil {
		t.Fatal(err)
	}
	pool.SetMaxOpenConns(1)
	for _, s := range setup {
		if _, err := pool.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
	s := &server{pool: pool, token: token}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(func() { s.Close(); pool.Close() })
	return s
}

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	if s.token != "" && r.Header.Get("Authorization") != "Bearer "+s.token {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte(`{"error":"Unauthorized: The JWT is invalid ` + s.token + `"}`))
		return
	}
	if r.Method != http.MethodPost || r.URL.Path != "/v2/pipeline" {
		http.NotFound(w, r)
		return
	}
	raw, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.bodies = append(s.bodies, string(raw))
	s.mu.Unlock()
	var req struct {
		Requests []struct {
			Type  string
			Stmt  wireStmt
			Batch struct {
				Steps []struct {
					Condition *wireCond
					Stmt      wireStmt
				}
			}
		}
	}
	d := json.NewDecoder(strings.NewReader(string(raw)))
	d.UseNumber()
	if err := d.Decode(&req); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	conn, err := s.pool.Conn(r.Context())
	if err != nil {
		return
	}
	defer conn.Close()
	var results []any
	for _, q := range req.Requests {
		switch q.Type {
		case "close":
			results = append(results, map[string]any{"type": "ok", "response": map[string]any{"type": "close"}})
		case "execute":
			res, err := run(r.Context(), conn, q.Stmt)
			if err != nil {
				results = append(results, map[string]any{"type": "error", "error": errOf(err)})
				continue
			}
			results = append(results, map[string]any{"type": "ok", "response": map[string]any{"type": "execute", "result": res}})
		case "batch":
			n := len(q.Batch.Steps)
			rs, es, ran := make([]any, n), make([]any, n), make([]bool, n)
			for i, st := range q.Batch.Steps {
				if !st.Condition.holds(ran) {
					continue
				}
				if res, err := run(r.Context(), conn, st.Stmt); err != nil {
					es[i] = errOf(err)
				} else {
					rs[i], ran[i] = res, true
				}
			}
			results = append(results, map[string]any{"type": "ok", "response": map[string]any{"type": "batch", "result": map[string]any{"step_results": rs, "step_errors": es}}})
		}
	}
	json.NewEncoder(w).Encode(map[string]any{"baton": nil, "base_url": nil, "results": results})
}

type wireCond struct {
	Type string
	Step int
	Cond *wireCond
}

func (c *wireCond) holds(ran []bool) bool {
	switch {
	case c == nil:
		return true
	case c.Type == "ok":
		return ran[c.Step]
	case c.Type == "not":
		return !c.Cond.holds(ran)
	}
	return false
}

type wireStmt struct {
	SQL  string
	Args []struct {
		Type   string
		Value  any
		Base64 *string
	}
}

func errOf(err error) any {
	return map[string]any{"message": "SQLite error: " + err.Error(), "code": "SQLITE_ERROR"}
}

func run(ctx context.Context, c *sql.Conn, st wireStmt) (any, error) {
	var args []any
	for _, a := range st.Args {
		switch a.Type {
		case "null":
			args = append(args, nil)
		case "integer":
			n, err := strconv.ParseInt(a.Value.(string), 10, 64) // a number here would be a protocol error
			if err != nil {
				return nil, err
			}
			args = append(args, n)
		case "float":
			f, _ := a.Value.(json.Number).Float64()
			args = append(args, f)
		case "blob":
			b, err := base64.StdEncoding.DecodeString(*a.Base64)
			if err != nil {
				return nil, err
			}
			args = append(args, b)
		default:
			args = append(args, a.Value.(string))
		}
	}
	w := strings.ToUpper(strings.Fields(st.SQL)[0])
	if w != "SELECT" && w != "WITH" && w != "EXPLAIN" && w != "PRAGMA" {
		res, err := c.ExecContext(ctx, st.SQL, args...)
		if err != nil {
			return nil, err
		}
		n, _ := res.RowsAffected()
		return map[string]any{"cols": []any{}, "rows": []any{}, "affected_row_count": n, "last_insert_rowid": nil}, nil
	}
	rows, err := c.QueryContext(ctx, st.SQL, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names, _ := rows.Columns()
	types, _ := rows.ColumnTypes()
	cols, out := []any{}, []any{}
	for i, n := range names {
		cols = append(cols, map[string]any{"name": n, "decltype": types[i].DatabaseTypeName()})
	}
	for rows.Next() {
		vals, ptr := make([]any, len(names)), make([]any, len(names))
		for i := range vals {
			ptr[i] = &vals[i]
		}
		if err := rows.Scan(ptr...); err != nil {
			return nil, err
		}
		row := []any{}
		for _, v := range vals {
			switch x := v.(type) {
			case nil:
				row = append(row, map[string]any{"type": "null"})
			case int64:
				row = append(row, map[string]any{"type": "integer", "value": strconv.FormatInt(x, 10)})
			case float64:
				row = append(row, map[string]any{"type": "float", "value": x})
			case []byte:
				row = append(row, map[string]any{"type": "blob", "base64": base64.RawStdEncoding.EncodeToString(x)})
			case time.Time:
				row = append(row, map[string]any{"type": "text", "value": x.Format("2006-01-02")})
			default:
				row = append(row, map[string]any{"type": "text", "value": x})
			}
		}
		out = append(out, row)
	}
	return map[string]any{"cols": cols, "rows": out, "affected_row_count": 0}, rows.Err()
}

func open(t *testing.T, s *server, mutate func(*config.Connection)) db.Session {
	t.Helper()
	c := config.Connection{Name: "l", Driver: config.LibSQL, Host: s.URL, Password: s.token}
	if mutate != nil {
		mutate(&c)
	}
	d, err := db.Lookup(c.Driver)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := d.Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

const token = "eyJhbGciOiJFZERTQSJ9.secret"

func TestCatalogAndCaps(t *testing.T) {
	s := newServer(t, token, "CREATE TABLE a (id INTEGER PRIMARY KEY AUTOINCREMENT, name TEXT NOT NULL DEFAULT 'x', b BLOB)", "CREATE INDEX a_name ON a (name)",
		"CREATE TABLE c (id INTEGER PRIMARY KEY, a_id INTEGER REFERENCES a(id))", "CREATE VIEW v AS SELECT id FROM a", "CREATE TABLE libsql_wasm_func_table (x)",
		"CREATE TRIGGER tr AFTER INSERT ON a BEGIN UPDATE a SET name = 'y'; END")
	sess := open(t, s, nil)
	if c := sess.Caps(); !c.Transactions || !c.NoDatabases || c.NoEdit || c.NoDesign || c.Dialect != "sqlite" || c.ProcessList {
		t.Errorf("caps %+v", c)
	}
	if _, ok := sess.(db.Pinner); ok {
		t.Error("a stream that times out must not be offered as an open transaction")
	}
	if !strings.HasPrefix(sess.ServerInfo(), "libSQL (SQLite 3.") || sess.CurrentDatabase() != "main" {
		t.Errorf("%q %q", sess.ServerInfo(), sess.CurrentDatabase())
	}
	objs, err := sess.Objects(ctx, "")
	if err != nil || len(objs) != 3 || objs[2].Kind != db.KindView {
		t.Fatalf("%v %v", objs, err)
	}
	ref := db.ObjRef{Name: "a", Kind: db.KindTable}
	cols, err := sess.Columns(ctx, ref)
	if err != nil || len(cols) != 3 || !cols[0].PK || cols[0].Extra != "AUTOINCREMENT" || cols[1].Default != "'x'" || cols[1].Nullable {
		t.Fatalf("%+v %v", cols, err)
	}
	if ix, err := sess.Indexes(ctx, ref); err != nil || len(ix) != 1 || !reflect.DeepEqual(ix[0].Columns, []string{"name"}) {
		t.Errorf("%+v %v", ix, err)
	}
	if fk, err := sess.ForeignKeys(ctx, db.ObjRef{Name: "c"}); err != nil || len(fk) != 1 || fk[0].RefTable != "a" {
		t.Errorf("%+v %v", fk, err)
	}
	if ddl, err := sess.DDL(ctx, ref); err != nil || !strings.Contains(ddl, "CREATE INDEX a_name") || !strings.Contains(ddl, "CREATE TRIGGER tr") {
		t.Errorf("%s %v", ddl, err)
	}
	if _, err := sess.PlanAdmin(db.OpCreateDatabase, db.ObjRef{Name: "x"}, nil); err == nil {
		t.Error("a database cannot be created over the pipeline")
	}
}

func TestValuesAreExact(t *testing.T) {
	s := newServer(t, "", "CREATE TABLE t (id INTEGER PRIMARY KEY, i INTEGER, r REAL, s TEXT, b BLOB)")
	sess := open(t, s, nil)
	ref := db.ObjRef{Name: "t", Kind: db.KindTable}
	want := [][]any{{int64(1), int64(math.MaxInt64), 0.1, "it's; -- \"é\"", []byte{0, 0xff}}, {int64(2), int64(math.MinInt64), 5.0, "", []byte{}}, {int64(3), nil, nil, nil, nil}}
	var ch []db.Change
	for _, r := range want {
		c := db.Change{Kind: db.Insert, ObjRef: ref}
		for i, n := range []string{"id", "i", "r", "s", "b"} {
			v := r[i]
			if v == nil {
				v = db.Null
			}
			c.Set = append(c.Set, db.KeyVal{Col: n, Val: v})
		}
		ch = append(ch, c)
	}
	st, err := sess.Plan(ch)
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	res, err := sess.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 10})
	if err != nil || !reflect.DeepEqual(res.Rows, want) {
		t.Fatalf("%#v %v", res, err)
	}
	if res.Columns[1].Type != "INTEGER" {
		t.Errorf("declared type %+v", res.Columns)
	}
	n, err := sess.Count(ctx, db.RowQuery{ObjRef: ref, Filters: db.FilterSet{Filters: []db.Filter{{Column: "i", Op: "=", Value: "9223372036854775807", Enabled: true}}}}, false)
	if err != nil || n.N != 1 {
		t.Errorf("%v %v", n, err)
	}
	if _, err := sess.Exec(ctx, "SELECT 1", 0); err != nil {
		t.Error(err)
	}
	if err := sess.Apply(ctx, []db.Statement{{Text: "INSERT INTO t (s) VALUES (?)", Args: []any{"\xff"}}}); err == nil || !strings.Contains(err.Error(), "UTF-8") {
		t.Errorf("text that JSON would change must be refused: %v", err)
	}
}

func TestApplyIsAtomic(t *testing.T) {
	s := newServer(t, "", "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)", "INSERT INTO t VALUES (1,'a')")
	sess := open(t, s, nil)
	err := sess.Apply(ctx, []db.Statement{{Text: "UPDATE t SET v = 'b'"}, {Text: "INSERT INTO t VALUES (1,'dup')"}, {Text: "DELETE FROM t"}})
	if err == nil || !strings.Contains(err.Error(), "statement 2") || !strings.Contains(err.Error(), "UNIQUE") {
		t.Fatalf("%v", err)
	}
	res, _ := sess.Exec(ctx, "SELECT v FROM t", 0)
	if len(res.Rows) != 1 || res.Rows[0][0] != "a" {
		t.Errorf("a failed batch must leave nothing behind: %v", res.Rows)
	}
	if err := sess.Apply(ctx, []db.Statement{{Text: "UPDATE t SET v = 'b'"}, {Text: "INSERT INTO t VALUES (2,'c')"}}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"BEGIN", "begin immediate", "COMMIT;", "-- x\nROLLBACK", "SAVEPOINT a", "RELEASE a", "END"} {
		if _, err := sess.Exec(ctx, q, 0); err == nil || !strings.Contains(err.Error(), "transaction") {
			t.Errorf("%s: %v", q, err)
		}
	}
}

// A save of a row that someone else deleted is an error and takes the rest of the batch back with it.
func TestRowGone(t *testing.T) {
	s := newServer(t, "", "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)", "INSERT INTO t VALUES (1,'a'),(2,'b')")
	sess := open(t, s, nil)
	ch := func(kind db.ChangeKind, id int64, v string) db.Change {
		c := db.Change{Kind: kind, ObjRef: db.ObjRef{Name: "t", Kind: db.KindTable}, Key: []db.KeyVal{{Col: "id", Val: id}}}
		if kind == db.Update {
			c.Set = []db.KeyVal{{Col: "v", Val: v}}
		}
		return c
	}
	apply := func(c ...db.Change) error {
		t.Helper()
		st, err := sess.Plan(c)
		if err != nil {
			t.Fatal(err)
		}
		return sess.Apply(ctx, st)
	}
	for _, gone := range []db.Change{ch(db.Update, 9, "x"), ch(db.Delete, 9, "")} {
		if err := apply(ch(db.Update, 1, "lost"), gone); !errors.Is(err, db.ErrRowGone) || !strings.Contains(err.Error(), "statement 2") {
			t.Errorf("%v", err)
		}
	}
	if res, _ := sess.Exec(ctx, "SELECT v FROM t WHERE id = 1", 0); res.Rows[0][0] != "a" {
		t.Errorf("the batch was not rolled back: %v", res.Rows)
	}
	if err := apply(ch(db.Update, 1, "a"), ch(db.Delete, 2, "")); err != nil {
		t.Errorf("the same value again is no missing row: %v", err)
	}
}

func TestLimitReadOnlyErrors(t *testing.T) {
	s := newServer(t, token, "CREATE TABLE t (id INTEGER PRIMARY KEY)", "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<50) INSERT INTO t SELECT i FROM n")
	sess := open(t, s, func(c *config.Connection) { c.ReadOnly = true })
	res, err := sess.Exec(ctx, "SELECT id FROM t ORDER BY id DESC -- last", 5)
	if err != nil || len(res.Rows) != 5 || !res.Truncated || res.Rows[0][0] != int64(50) {
		t.Fatalf("%+v %v", res, err)
	}
	if b := s.bodies[len(s.bodies)-1]; !strings.Contains(b, `LIMIT 6`) || !strings.Contains(b, `"close"`) {
		t.Errorf("the row limit belongs in the statement: %s", b)
	}
	if res, _ = sess.Exec(ctx, "SELECT id FROM t LIMIT 5", 5); res.Truncated {
		t.Error("five of five rows is not cut")
	}
	for _, q := range []string{"DELETE FROM t", "PRAGMA user_version = 3", "WITH x AS (SELECT 1) DELETE FROM t"} {
		if _, err := sess.Exec(ctx, q, 0); err == nil {
			t.Errorf("read_only let %s through", q)
		}
	}
	if _, err := sess.Exec(ctx, "SELECT nope FROM t", 0); err == nil || !strings.Contains(err.Error(), "no such column") || strings.Contains(err.Error(), "SQLite error: ") {
		t.Errorf("%v", err)
	}
	d, _ := db.Lookup(config.LibSQL)
	_, err = d.Open(ctx, config.Connection{Name: "l", Driver: config.LibSQL, Host: s.URL, Password: "expired-token-value"}, nil)
	if err == nil || strings.Contains(err.Error(), "eyJ") || strings.Contains(err.Error(), "expired-token-value") || !strings.Contains(err.Error(), "token") {
		t.Errorf("%v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := sess.Exec(cctx, "SELECT 1", 0); err != context.Canceled {
		t.Errorf("cancel: %v", err)
	}
}

func TestOpenRefusals(t *testing.T) {
	tu, _ := db.Lookup(config.Turso)
	if _, err := tu.Open(ctx, config.Connection{Name: "t", Driver: config.Turso, Host: "x.turso.io"}, nil); err == nil || !strings.Contains(err.Error(), "token") {
		t.Errorf("%v", err)
	}
	if _, err := tu.Open(ctx, config.Connection{Name: "t", Driver: config.Turso, Password: "x"}, nil); err == nil {
		t.Error("no host")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("<html>")) }))
	defer srv.Close()
	l, _ := db.Lookup(config.LibSQL)
	if _, err := l.Open(ctx, config.Connection{Name: "t", Driver: config.LibSQL, Host: srv.URL}, nil); err == nil || !strings.Contains(err.Error(), "libSQL server") {
		t.Errorf("%v", err)
	}
	if _, err := l.Open(ctx, config.Connection{Name: "t", Driver: config.LibSQL, Host: "http://127.0.0.1:1", Password: "a-secret-token"}, nil); err == nil || strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "pipeline") {
		t.Errorf("%v", err)
	}
	turso := newServer(t, token, "CREATE TABLE t (id INTEGER)")
	sess := open(t, turso, func(c *config.Connection) { c.Driver = config.Turso })
	if sess.CurrentDatabase() != "127" || !strings.HasPrefix(sess.ServerInfo(), "Turso") {
		t.Errorf("%q %q", sess.CurrentDatabase(), sess.ServerInfo())
	}
}

func TestBootstrap(t *testing.T) {
	s := newServer(t, token, "CREATE TABLE log (n INTEGER)")
	sess := open(t, s, func(c *config.Connection) {
		c.Bootstrap = []string{"INSERT INTO log VALUES (1)", "INSERT INTO log VALUES (2)"}
	})
	defer sess.Close()
	if r, err := sess.Exec(ctx, "SELECT count(*), sum(n) FROM log", 5); err != nil || r.Rows[0][0] != int64(2) || r.Rows[0][1] != int64(3) {
		t.Errorf("each statement runs once: %+v %v", r, err)
	}
	d, _ := db.Lookup(config.LibSQL)
	if _, err := d.Open(ctx, config.Connection{Name: "l", Driver: config.LibSQL, Host: s.URL, Password: token, Bootstrap: []string{"SELECT x FROM nowhere"}}, nil); err == nil || !strings.Contains(err.Error(), "bootstrap (SELECT x FROM nowhere)") {
		t.Errorf("%v", err)
	}
}

// The batch and its COMMIT are one request: without a whole answer nobody knows what became of it.
func TestCommitUnanswered(t *testing.T) {
	s := newServer(t, token, "CREATE TABLE t (id INTEGER PRIMARY KEY, p INTEGER REFERENCES t(id) DEFERRABLE INITIALLY DEFERRED)", "PRAGMA foreign_keys = ON")
	var now atomic.Value // what answers: a running server's own handler must not be changed
	now.Store(http.HandlerFunc(s.Config.Handler.ServeHTTP))
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { now.Load().(http.HandlerFunc)(w, r) }))
	defer front.Close()
	sess := open(t, &server{Server: front, token: token}, nil)
	stmts := []db.Statement{{Text: "INSERT INTO t VALUES (1, NULL)"}, {Text: "INSERT INTO t VALUES (2, 99)"}}
	if err := sess.Apply(ctx, stmts); err == nil || db.OutcomeUnknown(err) {
		t.Errorf("a deferred constraint is an answer: %v", err)
	}
	for name, h := range map[string]http.HandlerFunc{
		"cut off": func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		"gateway": func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "timeout", http.StatusGatewayTimeout) },
		"no reply": func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte(`{"results":[{"type":"ok","response":{"result":{}}}]}`))
		},
	} {
		now.Store(h)
		if err := sess.Apply(ctx, stmts[:1]); !db.OutcomeUnknown(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	front.Close()
	sess.Apply(ctx, stmts[:1]) // finds out that the open connection is closed
	if err := sess.Apply(ctx, stmts[:1]); err == nil || db.OutcomeUnknown(err) {
		t.Errorf("nothing was sent: %v", err)
	}
}
