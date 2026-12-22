package d1

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

var ctx = context.Background()

const (
	account = "0123456789abcdef0123456789abcdef"
	id1     = "11111111-2222-3333-4444-555555555555"
	id2     = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	token   = "cf-token-0123456789"
)

// server answers like the REST API over a real SQLite database, numbers rounded the way JavaScript rounds them.
type server struct {
	*httptest.Server
	pool *sql.DB
	mu   sync.Mutex
	raws []map[string]any
}

func newServer(t *testing.T, setup ...string) *server {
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
	s := &server{pool: pool}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(func() { s.Close(); pool.Close() })
	return s
}

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	fail := func(status, code int, msg string) {
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"result":null,"success":false,"errors":[{"code":%d,"message":%q}],"messages":[]}`, code, msg)
	}
	reply := func(v any, info string) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, `{"result":%s,"success":true,"errors":[],"messages":[]%s}`, b, info)
	}
	if r.Header.Get("Authorization") != "Bearer "+token {
		fail(401, 10000, "Authentication error")
		return
	}
	root := "/client/v4/accounts/" + account + "/d1/database"
	switch path := strings.TrimPrefix(r.URL.Path, root); {
	case r.Method == "GET" && path == "":
		all := []map[string]any{{"uuid": id1, "name": "shop"}, {"uuid": id2, "name": "other"}}
		if r.URL.Query().Get("page") == "2" {
			reply(all[1:], `,"result_info":{"page":2,"total_count":2}`)
			return
		}
		reply(all[:1], `,"result_info":{"page":1,"total_count":2}`) // two pages of one
	case r.Method == "GET" && path == "/"+id1:
		reply(map[string]any{"uuid": id1, "name": "shop"}, "")
	case r.Method == "POST" && (path == "/"+id1+"/raw" || path == "/"+id2+"/raw"):
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		s.mu.Lock()
		s.raws = append(s.raws, body)
		s.mu.Unlock()
		out, err := s.run(body)
		if err != nil {
			fail(400, 7500, err.Error()+": SQLITE_ERROR")
			return
		}
		reply([]any{out}, "")
	default:
		fail(404, 7404, "not found")
	}
}

func (s *server) run(body map[string]any) (any, error) {
	text := body["sql"].(string)
	args, _ := body["params"].([]any)
	w := strings.ToUpper(strings.Fields(text)[0])
	if w != "SELECT" && w != "WITH" && w != "EXPLAIN" {
		res, err := s.pool.Exec(text, args...)
		if err != nil {
			return nil, err
		}
		n, _ := res.RowsAffected()
		return map[string]any{"meta": map[string]any{"changes": n}, "results": map[string]any{"columns": []any{}, "rows": []any{}}, "success": true}, nil
	}
	rows, err := s.pool.Query(text, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names, _ := rows.Columns()
	out := []any{}
	for rows.Next() {
		vals, ptr := make([]any, len(names)), make([]any, len(names))
		for i := range vals {
			ptr[i] = &vals[i]
		}
		if err := rows.Scan(ptr...); err != nil {
			return nil, err
		}
		for i, v := range vals {
			switch x := v.(type) {
			case int64:
				vals[i] = float64(x)
			case []byte:
				list := []int{}
				for _, b := range x {
					list = append(list, int(b))
				}
				vals[i] = list
			}
		}
		out = append(out, vals)
	}
	if len(out) == 0 {
		names = []string{} // an empty result may come without its columns
	}
	return map[string]any{"meta": map[string]any{"changes": 0}, "results": map[string]any{"columns": names, "rows": out}, "success": true}, rows.Err()
}

func open(t *testing.T, s *server, mutate func(*config.Connection)) db.Session {
	t.Helper()
	c := conn(s)
	if mutate != nil {
		mutate(&c)
	}
	sess, err := (drv{}).Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	return sess
}

func conn(s *server) config.Connection {
	return config.Connection{Name: "d", Driver: config.D1, Host: account, Password: token, Database: "shop", Options: map[string]string{"endpoint": s.URL + "/client/v4"}}
}

func TestOpenCatalogAndDatabases(t *testing.T) {
	s := newServer(t, "CREATE TABLE a (id INTEGER PRIMARY KEY, name TEXT)", "CREATE TABLE _cf_KV (k)", "CREATE INDEX n ON a(name)")
	sess := open(t, s, nil)
	if c := sess.Caps(); c.Transactions || !c.NoDatabases || c.NoEdit || c.Dialect != "sqlite" {
		t.Errorf("caps %+v", c)
	}
	if objs, err := sess.Objects(ctx, ""); err != nil || len(objs) != 1 || objs[0].Name != "a" {
		t.Errorf("%v %v", objs, err)
	}
	ref := db.ObjRef{Name: "a", Kind: db.KindTable}
	if ddl, err := sess.DDL(ctx, ref); err != nil || !strings.Contains(ddl, "CREATE INDEX n") {
		t.Errorf("%q %v", ddl, err)
	}
	res, err := sess.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 5})
	if err != nil || len(res.Columns) != 2 || res.Columns[1].Name != "name" || len(res.Rows) != 0 {
		t.Errorf("an empty table still shows its columns: %+v %v", res, err)
	}
	if dbs, err := sess.Databases(ctx); err != nil || !reflect.DeepEqual(dbs, []string{"shop", "other"}) {
		t.Errorf("both pages of databases: %v %v", dbs, err)
	}
	if err := sess.UseDatabase(ctx, "other"); err != nil || sess.CurrentDatabase() != "other" {
		t.Errorf("%v %q", err, sess.CurrentDatabase())
	}
	if err := sess.UseDatabase(ctx, "nope"); err == nil {
		t.Error("unknown database accepted")
	}
	if byID := open(t, s, func(c *config.Connection) { c.Database = id1 }); byID.CurrentDatabase() != "shop" {
		t.Errorf("%q", byID.CurrentDatabase())
	}
	for name, mutate := range map[string]func(*config.Connection){
		"account id": func(c *config.Connection) { c.Host = "127.0.0.1" },
		"API token":  func(c *config.Connection) { c.Password = "" },
		"expired":    func(c *config.Connection) { c.Password = "another-token-1" },
		"no D1":      func(c *config.Connection) { c.Database = "zzz" },
		"endpoint":   func(c *config.Connection) { c.Options = map[string]string{"endpoint": "ftp://x"} },
	} {
		c := conn(s)
		mutate(&c)
		if _, err := (drv{}).Open(ctx, c, nil); err == nil || !strings.Contains(err.Error(), name) || c.Password != "" && strings.Contains(err.Error(), c.Password) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestValuesAreExact(t *testing.T) {
	s := newServer(t, "CREATE TABLE t (id INTEGER PRIMARY KEY, i INTEGER, r REAL, s TEXT, b BLOB)")
	sess := open(t, s, nil)
	want := [][]any{{int64(1), int64(math.MaxInt64), 0.25, "it's ? \"é\"", []byte{0, 0xff}}, {int64(2), int64(-1<<53 - 1), nil, "9007199254740993", nil}, {int64(3), int64(1), 1e300, nil, []byte{}}}
	ref := db.ObjRef{Name: "t", Kind: db.KindTable}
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
		t.Fatalf("%#v %v", res.Rows, err)
	}
	res, err = sess.Exec(ctx, "WITH x AS (SELECT i, i AS i FROM t) SELECT * FROM x ORDER BY i DESC; -- big", 2)
	if err != nil || !res.Truncated || res.Rows[0][0] != int64(math.MaxInt64) || res.Rows[0][1] != int64(math.MaxInt64) {
		t.Errorf("%+v %v", res, err)
	}
	// the second read disagrees (the row changed in between, or random()): the value says that it is not exact
	res, err = sess.Exec(ctx, "SELECT 9007199254740993 + abs(random() % 1000000) * 1000000", 0)
	if err != nil || !strings.HasSuffix(fmt.Sprint(res.Rows[0][0]), "(rounded by D1)") {
		t.Errorf("%v %v", res.Rows, err)
	}
}

func TestStatementsRunOneByOne(t *testing.T) {
	s := newServer(t, "CREATE TABLE t (id INTEGER PRIMARY KEY)")
	sess := open(t, s, nil)
	err := sess.Apply(ctx, []db.Statement{{Text: "INSERT INTO t VALUES (1)"}, {Text: "INSERT INTO t VALUES (1)"}, {Text: "INSERT INTO t VALUES (2)"}})
	if err == nil || !strings.Contains(err.Error(), "1 of 3 statements were already applied") || strings.Contains(err.Error(), "SQLITE_ERROR") {
		t.Errorf("%v", err)
	}
	if n, err := sess.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "t"}}, false); err != nil || n.N != 1 {
		t.Errorf("%v %v", n, err)
	}
	st, err := sess.Plan([]db.Change{{Kind: db.Delete, ObjRef: db.ObjRef{Name: "t"}, Key: []db.KeyVal{{Col: "id", Val: int64(9)}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Apply(ctx, st); !errors.Is(err, db.ErrRowGone) {
		t.Errorf("a row that is gone: %v", err)
	}
	if _, err := sess.Exec(ctx, "BEGIN TRANSACTION", 0); err == nil {
		t.Error("BEGIN would promise a rollback that cannot happen")
	}
	if res, err := sess.Exec(ctx, "DELETE FROM t", 0); err != nil || res.HasRows || res.Affected != 1 {
		t.Errorf("%+v %v", res, err)
	}
	ro := open(t, s, func(c *config.Connection) { c.ReadOnly = true })
	if _, err := ro.Exec(ctx, "DROP TABLE t", 0); err == nil {
		t.Error("read_only")
	}
}

func TestBootstrap(t *testing.T) {
	s := newServer(t, "CREATE TABLE log (n INTEGER)")
	sess := open(t, s, func(c *config.Connection) {
		c.Bootstrap = []string{"INSERT INTO log VALUES (1)", "INSERT INTO log VALUES (2)"}
	})
	defer sess.Close()
	if r, err := sess.Exec(ctx, "SELECT count(*), sum(n) FROM log", 5); err != nil || r.Rows[0][0] != int64(2) || r.Rows[0][1] != int64(3) {
		t.Errorf("each statement runs once: %+v %v", r, err)
	}
	c := conn(s)
	c.Bootstrap = []string{"SELECT x FROM nowhere"}
	if _, err := (drv{}).Open(ctx, c, nil); err == nil || !strings.Contains(err.Error(), "bootstrap (SELECT x FROM nowhere)") {
		t.Errorf("%v", err)
	}
}

// The second read can come back in another order: a number is only taken from the row that has the same texts.
func TestExactNeedsTheSameRow(t *testing.T) {
	n := func(s string) json.Number { return json.Number(s) }
	row := []any{n("9007199254740992"), "Ann", nil, n("1.5"), []any{n("1"), n("255")}}
	for i, c := range []struct {
		typed []any
		want  bool
	}{
		{[]any{"i9007199254740993", "tAnn", nil, n("1.5"), "b01FF"}, true},
		{[]any{"i9007199254740993", "tBob", nil, n("1.5"), "b01FF"}, false},
		{[]any{"i9007199254740993", "tAnn", "t", n("1.5"), "b01FF"}, false},
		{[]any{"i9007199254740993", "tAnn", nil, n("2.5"), "b01FF"}, false},
		{[]any{"i9007199254740993", "tAnn", nil, n("1.5"), "b01FE"}, false},
		{[]any{"i9007199254750000", "tAnn", nil, n("1.5"), "b01FF"}, false},
	} {
		if got := sameRow(row, c.typed); got != c.want {
			t.Errorf("%d: %v", i, got)
		}
	}
}
