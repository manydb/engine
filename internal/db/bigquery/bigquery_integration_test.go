package bigquery

import (
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// The integration test runs against goccy/bigquery-emulator (started with --project=manydb --dataset=main).
func openEmulator(t *testing.T) (db.Session, string) {
	t.Helper()
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
	}
	url := os.Getenv("MANYDB_TEST_URL_BIGQUERY")
	if url == "" {
		url = "bigquery://127.0.0.1:59050/manydb?dataset=main"
	}
	c, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	t.Setenv("HOME", t.TempDir()) // the emulator takes no credentials: do not send the developer's own
	s, err := (drv{}).Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	name := fmt.Sprintf("it_%x", rand.Uint32())
	t.Cleanup(func() {
		s.Exec(ctx, "DROP TABLE IF EXISTS main."+name, 0)
		s.Exec(ctx, "DROP TABLE IF EXISTS main."+name+"_copy", 0)
		s.Close()
	})
	return s, name
}

func TestIntegrationEmulator(t *testing.T) {
	s, name := openEmulator(t)
	if s.CurrentDatabase() != "manydb" || s.CurrentSchema() != "main" {
		t.Fatalf("db %q schema %q", s.CurrentDatabase(), s.CurrentSchema())
	}
	def := &db.TableDef{Name: name, Columns: []db.Column{{Name: "id", Type: "INT64"}, {Name: "name", Type: "STRING", Nullable: true}, {Name: "amount", Type: "NUMERIC", Nullable: true},
		{Name: "day", Type: "DATE", Nullable: true}, {Name: "ok", Type: "BOOL", Nullable: true}, {Name: "raw", Type: "BYTES", Nullable: true}, {Name: "f", Type: "FLOAT64", Nullable: true}}}
	st, err := s.PlanTable(nil, def)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatalf("create: %v\n%s", err, st[0].Text)
	}
	objs, err := s.Objects(ctx, "main")
	found := false
	for _, o := range objs {
		found = found || o.Name == name && o.Kind == db.KindTable
	}
	if err != nil || !found {
		t.Fatalf("the new table is not listed: %v %v", objs, err)
	}
	cols, err := s.Columns(ctx, db.ObjRef{Name: name})
	if err != nil || len(cols) != 7 || cols[0].Type != "INT64" || cols[2].Type != "NUMERIC" {
		t.Fatalf("columns %+v %v", cols, err)
	}
	ref := db.ObjRef{Name: name}
	odd := "it's \"x\" \\ 漢 %_ ?"
	ins, err := s.Plan([]db.Change{
		{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "id", Val: "1"}, {Col: "name", Val: odd}, {Col: "amount", Val: "1.50"}, {Col: "day", Val: "2020-01-02"}, {Col: "ok", Val: "true"}, {Col: "raw", Val: []byte{0, 255}}, {Col: "f", Val: "2.5"}}},
		{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "id", Val: int64(2)}, {Col: "name", Val: db.Null}}},
		{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "id", Val: int64(3)}, {Col: "name", Val: "100% _real_"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, ins); err != nil {
		t.Fatalf("insert: %v (%s)", err, ins[0].Shown())
	}
	r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Sort: []db.Sort{{Column: "id"}}, Limit: 2})
	if err != nil || len(r.Rows) != 2 {
		t.Fatalf("%+v %v", r, err)
	}
	row := r.Rows[0]
	if row[0] != int64(1) || row[1] != odd || row[3] != "2020-01-02" || row[4] != true || row[6] != 2.5 {
		t.Errorf("row %#v", row)
	}
	// The emulator stores a BYTES parameter as sent instead of decoding its base64 (BigQuery decodes it), so only
	// the type is checked here; TestParamTypes pins the encoding.
	if _, ok := row[5].([]byte); !ok {
		t.Errorf("bytes %#v", row[5])
	}
	if r.Rows[1][1] != nil {
		t.Errorf("NULL %#v", r.Rows[1])
	}
	p2, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Sort: []db.Sort{{Column: "id"}}, Limit: 2, Offset: 2})
	if err != nil || len(p2.Rows) != 1 || p2.Rows[0][0] != int64(3) {
		t.Errorf("page 2 %v %v", p2, err)
	}
	for _, c := range []struct {
		col, op, val string
		want         int
	}{{"id", "=", "1", 1}, {"name", "IS NULL", "", 1}, {"name", "Contains", "%", 1}, {"name", "Contains", "real", 1}, {"name", "=", "x' OR '1'='1", 0}, {"id", "IN", "1, 3", 2}} {
		r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Filters: db.FilterSet{Filters: []db.Filter{{Column: c.col, Op: c.op, Value: c.val, Enabled: true}}}})
		if err != nil {
			t.Errorf("filter %s %s %q: %v", c.col, c.op, c.val, err)
			continue
		}
		if len(r.Rows) != c.want {
			t.Errorf("filter %s %s %q: %d rows, want %d", c.col, c.op, c.val, len(r.Rows), c.want)
		}
	}
	upd, _ := s.Plan([]db.Change{
		{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: "2"}}, Set: []db.KeyVal{{Col: "name", Val: "two"}, {Col: "ok", Val: "false"}}},
		{Kind: db.Delete, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: "3"}}},
	})
	if err := s.Apply(ctx, upd); err != nil {
		t.Fatalf("update: %v", err)
	}
	if n, err := s.Count(ctx, db.RowQuery{ObjRef: ref}, false); err != nil || n.N != 2 || !n.Exact {
		t.Errorf("count %+v %v", n, err)
	}
	if r, _ := s.Exec(ctx, "SELECT name, ok FROM "+name+" WHERE id = 2", 0); len(r.Rows) != 1 || r.Rows[0][0] != "two" || r.Rows[0][1] != false {
		t.Errorf("after update: %v", r)
	}
	if _, err := s.Exec(ctx, "SELEC 1", 0); err == nil {
		t.Error("syntax error accepted")
	}
	if _, err := s.Exec(ctx, "SELECT * FROM main.no_such_table_here", 0); err == nil {
		t.Error("missing table accepted")
	}
	if d, err := s.DDL(ctx, db.ObjRef{Name: name, Kind: db.KindTable}); err != nil || !strings.Contains(d, "`amount` NUMERIC") {
		t.Errorf("ddl %q %v", d, err)
	}
	drop, _ := s.PlanAdmin(db.OpDropObject, db.ObjRef{Schema: "main", Name: name, Kind: db.KindTable}, nil)
	if err := s.Apply(ctx, drop); err != nil {
		t.Errorf("drop: %v", err)
	}
}

// #410: lists, records and JSON go in from their JSON text and a whole table with them can be read.
func TestIntegrationNested(t *testing.T) {
	s, name := openEmulator(t)
	if _, err := s.Exec(ctx, "CREATE TABLE main."+name+" (id INT64, a ARRAY<INT64>, n ARRAY<STRUCT<k STRING, v ARRAY<INT64>, r STRUCT<b BOOL, j JSON>>>, j JSON)", 0); err != nil {
		t.Fatal(err)
	}
	ref := db.ObjRef{Schema: "main", Name: name}
	want := []any{int64(1), "[1,9007199254740993]", `[{"k":"it's \"x\"","v":[7],"r":{"b":true,"j":{"q":[1.5,null]}}},{"k":null,"v":[],"r":null}]`, `{"a":"b"}`}
	var set []db.KeyVal
	for i, c := range []string{"id", "a", "n", "j"} {
		set = append(set, db.KeyVal{Col: c, Val: want[i]})
	}
	st, err := s.Plan([]db.Change{{Kind: db.Insert, ObjRef: ref, Set: set}, {Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "id", Val: int64(1)}, {Col: "a", Val: "[]"}, {Col: "n", Val: db.Null}, {Col: "j", Val: db.Null}}}})
	if err == nil {
		err = s.Apply(ctx, st)
	}
	if err != nil {
		t.Fatal(err)
	}
	var rows [][]any
	err = db.StreamRows(ctx, s, db.RowQuery{ObjRef: ref}, func(r *db.Result) error { rows = append(rows, r.Rows...); return nil })
	if err != nil || len(rows) != 2 {
		t.Fatalf("%v %v", rows, err)
	}
	if rows[0][1] == "[]" {
		rows[0], rows[1] = rows[1], rows[0]
	}
	if fmt.Sprint(rows[0]) != fmt.Sprint(want) || fmt.Sprint(rows[1]) != "[1 [] [] <nil>]" {
		t.Errorf("got  %v\nwant %v", rows, want)
	}
}

// A block goes to the server whole, so that nothing in it runs when its condition is false (#583).
func TestIntegrationBlocks(t *testing.T) {
	s, name := openEmulator(t)
	run := func(text string) (last *db.Result) {
		t.Helper()
		for _, st := range db.Split("bigquery", text) {
			var err error
			if last, err = s.Exec(ctx, st.Text, 0); err != nil {
				t.Fatalf("%s: %v", st.Text, err)
			}
		}
		return last
	}
	run("CREATE TABLE main." + name + " (id INT64); INSERT INTO main." + name + " VALUES (1), (2)")
	run("IF FALSE THEN SELECT 1; DELETE FROM main." + name + " WHERE TRUE; END IF; WHILE FALSE DO SELECT 1; DELETE FROM main." + name + " WHERE TRUE; END WHILE")
	run("BEGIN SELECT 1; DELETE FROM main." + name + " WHERE id = 1; END;")
	if res := run("SELECT id FROM main." + name); len(res.Rows) != 1 || res.Rows[0][0] != int64(2) {
		t.Errorf("rows left: %v", res.Rows)
	}
}
