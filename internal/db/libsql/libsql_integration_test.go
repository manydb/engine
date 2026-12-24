package libsql

import (
	"context"
	"errors"
	"math"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

// TestRealServer runs the driver against the libsql service of docker-compose.yml.
func TestRealServer(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the docker databases")
	}
	url := os.Getenv("MANYDB_TEST_URL_LIBSQL")
	if url == "" {
		url = "libsql://127.0.0.1:58080"
	}
	c, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	d, _ := db.Lookup(config.LibSQL)
	s, err := d.Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	exec := func(q string) *db.Result {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}
	exec("DROP VIEW IF EXISTS it_v")
	exec("DROP TABLE IF EXISTS it_t")
	exec("CREATE TABLE it_t (id INTEGER PRIMARY KEY, i INTEGER, r REAL, s TEXT, b BLOB)")
	exec("CREATE INDEX it_s ON it_t (s)")
	exec("CREATE VIEW it_v AS SELECT id FROM it_t")
	defer exec("DROP TABLE it_t")
	defer exec("DROP VIEW it_v")

	ref := db.ObjRef{Name: "it_t", Kind: db.KindTable}
	want := [][]any{{int64(1), int64(math.MaxInt64), 0.1, "it's; -- \"é\"", []byte{0, 0xff}}, {int64(2), int64(math.MinInt64), 1e300, "", []byte{}}, {int64(3), nil, nil, nil, nil}}
	var ch []db.Change
	for _, r := range want {
		x := db.Change{Kind: db.Insert, ObjRef: ref}
		for i, n := range []string{"id", "i", "r", "s", "b"} {
			v := r[i]
			if v == nil {
				v = db.Null
			}
			x.Set = append(x.Set, db.KeyVal{Col: n, Val: v})
		}
		ch = append(ch, x)
	}
	apply := func(ch ...db.Change) error {
		t.Helper()
		st, err := s.Plan(ch)
		if err != nil {
			t.Fatal(err)
		}
		return s.Apply(ctx, st)
	}
	if err := apply(ch...); err != nil {
		t.Fatal(err)
	}
	r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 10})
	if err != nil || !reflect.DeepEqual(r.Rows, want) {
		t.Errorf("%#v %v", r, err)
	}
	bytes := db.FilterSet{Filters: []db.Filter{{Column: "b", Op: "=", Value: `\x00ff`, Enabled: true}}}
	if r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Filters: bytes}); err != nil || len(r.Rows) != 1 || r.Rows[0][0] != int64(1) {
		t.Errorf("a blob by the text its cell shows: %+v %v", r, err)
	}
	exec("DROP VIEW IF EXISTS it_n")
	exec("CREATE VIEW it_n AS SELECT id * 2 AS n FROM it_t")
	defer exec("DROP VIEW it_n")
	for _, f := range []db.Filter{{Column: "n", Op: "=", Value: "4"}, {Column: "n", Op: ">", Value: "4"}, {Column: "n", Op: "<", Value: "2.5"}} {
		f.Enabled = true
		if r, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "it_n"}, Filters: db.FilterSet{Filters: []db.Filter{f}}}); err != nil || len(r.Rows) != 1 {
			t.Errorf("computed column %s %s: %+v %v", f.Op, f.Value, r, err)
		}
	}
	key := []db.KeyVal{{Col: "id", Val: int64(1)}}
	err = apply(db.Change{Kind: db.Update, ObjRef: ref, Key: key, Set: []db.KeyVal{{Col: "s", Val: "lost"}}}, db.Change{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "id", Val: "2"}}})
	if err == nil || !strings.Contains(err.Error(), "UNIQUE") {
		t.Errorf("%v", err)
	}
	if r = exec("SELECT s FROM it_t WHERE id = 1"); r.Rows[0][0] != want[0][3] {
		t.Errorf("a failed save must leave nothing behind: %v", r.Rows)
	}
	if err := apply(db.Change{Kind: db.Delete, ObjRef: ref, Key: key}); err != nil {
		t.Error(err)
	}
	if err := apply(db.Change{Kind: db.Delete, ObjRef: ref, Key: key}); !errors.Is(err, db.ErrRowGone) {
		t.Errorf("a row that is gone: %v", err)
	}
	if n, err := s.Count(ctx, db.RowQuery{ObjRef: ref}, false); err != nil || n.N != 2 {
		t.Errorf("%v %v", n, err)
	}
	objs, err := s.Objects(ctx, "")
	got := map[string]db.Kind{}
	for _, o := range objs {
		got[o.Name] = o.Kind
	}
	if err != nil || got["it_t"] != db.KindTable || got["it_v"] != db.KindView {
		t.Errorf("%v %v", got, err)
	}
	if cols, err := s.Columns(ctx, ref); err != nil || len(cols) != 5 || !cols[0].PK {
		t.Errorf("%v %v", cols, err)
	}
	if ix, err := s.Indexes(ctx, ref); err != nil || len(ix) == 0 {
		t.Errorf("%v %v", ix, err)
	}
	long := "WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n LIMIT 1000000000) SELECT count(*) FROM n"
	cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := s.Exec(cctx, long, 0); err == nil || time.Since(start) > 5*time.Second {
		t.Errorf("cancel: %v after %s", err, time.Since(start))
	}
	c.ReadOnly = true
	ro, err := d.Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if _, err := ro.Exec(ctx, "DELETE FROM it_t", 0); err == nil {
		t.Error("read_only let a DELETE through")
	}
}

// TestRealServerSchemaDiff plans and sends a change that needs the table made again, over the pipeline endpoint.
func TestRealServerSchemaDiff(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the docker databases")
	}
	url := os.Getenv("MANYDB_TEST_URL_LIBSQL")
	if url == "" {
		url = "libsql://127.0.0.1:58080"
	}
	c, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	d, _ := db.Lookup(config.LibSQL)
	s, err := d.Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	exec := func(q string) *db.Result {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}
	ref := db.ObjRef{Name: "it_diff", Kind: db.KindTable}
	def := func(create ...string) *db.TableDef {
		t.Helper()
		exec("DROP TABLE IF EXISTS it_diff")
		for _, q := range create {
			exec(q)
		}
		out := &db.TableDef{Name: ref.Name}
		var err error
		if out.Columns, err = s.Columns(ctx, ref); err != nil {
			t.Fatal(err)
		}
		if out.Indexes, err = s.Indexes(ctx, ref); err != nil {
			t.Fatal(err)
		}
		if out.Source, err = s.(db.TableSourcer).TableSource(ctx, ref); err != nil {
			t.Fatal(err)
		}
		return out
	}
	defer exec("DROP TABLE IF EXISTS it_diff")
	want := def("CREATE TABLE it_diff (id INTEGER PRIMARY KEY, a TEXT DEFAULT (lower('Q')), b INT AS (id * 2), c TEXT UNIQUE)", "CREATE INDEX it_diff_a ON it_diff (lower(a))")
	have := def("CREATE TABLE it_diff (id INTEGER PRIMARY KEY, a INT)", "INSERT INTO it_diff VALUES (1, 10), (2, 20)")
	st, err := s.PlanTable(have, want)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatalf("%v\n%v", err, st)
	}
	if got := exec("SELECT id, a, b FROM it_diff ORDER BY id").Rows; !reflect.DeepEqual(got, [][]any{{int64(1), "10", int64(2)}, {int64(2), "20", int64(4)}}) {
		t.Error(got)
	}
	now := &db.TableDef{Name: ref.Name}
	now.Columns, _ = s.Columns(ctx, ref)
	now.Indexes, _ = s.Indexes(ctx, ref)
	now.Source, _ = s.(db.TableSourcer).TableSource(ctx, ref)
	if st, err := s.PlanTable(now, want); err != nil || len(st) > 0 {
		t.Errorf("a second diff: %v %v", st, err)
	}
}
