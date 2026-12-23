package cassandra

import (
	"context"
	"strings"
	"testing"

	"manydb/internal/db"
)

func qaTables(t *testing.T, s *session, tables []string, stmts ...string) {
	t.Helper()
	drop := func() {
		for _, n := range tables {
			s.Exec(context.Background(), "DROP TABLE IF EXISTS "+n, 0)
		}
		s.Exec(context.Background(), "DROP TYPE IF EXISTS qa_case", 0)
	}
	drop()
	t.Cleanup(drop)
	for _, st := range stmts {
		exec(t, s, st)
	}
}

func save(t *testing.T, s *session, cs ...db.Change) error {
	t.Helper()
	st, err := s.Plan(cs)
	if err != nil {
		t.Fatal(err)
	}
	return s.Apply(context.Background(), st)
}

// The text of a user type goes back as the grid shows it, also with a field name that needs quotes, and an empty blob is a
// key like any other.
func TestIntegrationCaseSensitiveTypeAndEmptyBlobKey(t *testing.T) {
	s := open(t)
	qaTables(t, s, []string{"qa_exact"}, `CREATE TYPE qa_case (street text, "Zip Code" int)`, "CREATE TABLE qa_exact (k blob, u frozen<qa_case>, a qa_case, v text, PRIMARY KEY (k, u))",
		`INSERT INTO qa_exact (k, u, a, v) VALUES (0x00, {street: 's', "Zip Code": 9}, {"Zip Code": 5}, 'one')`, `INSERT INTO qa_exact (k, u, v) VALUES (0x01, {street: null}, 'two')`)
	read := func() *db.Result {
		r, err := s.Rows(context.Background(), db.RowQuery{ObjRef: ref("qa_exact"), Filters: db.FilterSet{Filters: []db.Filter{{Column: "k", Op: "=", Value: "0x00", Enabled: true}}}})
		if err != nil || len(r.Rows) != 1 {
			t.Fatalf("%v %v", r, err)
		}
		return r
	}
	row := read().Rows[0]
	if err := save(t, s, db.Change{Kind: db.Update, ObjRef: ref("qa_exact"), Key: []db.KeyVal{{Col: "k", Val: row[0]}, {Col: "u", Val: row[1]}}, Set: []db.KeyVal{{Col: "a", Val: strings.Replace(row[2].(string), "5", "6", 1)}}}); err != nil {
		t.Fatal(err)
	}
	if got := read().Rows[0][2]; got != `{"\"Zip Code\"":6,"street":null}` {
		t.Errorf("after the edit: %v", got)
	}

	qaTables(t, s, []string{"qa_blob"}, "CREATE TABLE qa_blob (p int, k blob, v text, PRIMARY KEY (p, k))", "INSERT INTO qa_blob (p, k, v) VALUES (1, 0x, 'old')")
	r, err := s.Rows(context.Background(), db.RowQuery{ObjRef: ref("qa_blob")})
	if err != nil {
		t.Fatal(err)
	}
	key := []db.KeyVal{{Col: "p", Val: r.Rows[0][0]}, {Col: "k", Val: r.Rows[0][1]}}
	if err := save(t, s, db.Change{Kind: db.Update, ObjRef: ref("qa_blob"), Key: key, Set: []db.KeyVal{{Col: "v", Val: "new"}}}); err != nil {
		t.Error(err)
	}
	if err := save(t, s, db.Change{Kind: db.Delete, ObjRef: ref("qa_blob"), Key: key}); err != nil {
		t.Error(err)
	}
	if n := len(exec(t, s, "SELECT * FROM qa_blob").Rows); n != 0 {
		t.Errorf("%d rows left", n)
	}
}

func TestIntegrationFiltersOnFrozenValues(t *testing.T) {
	s := open(t)
	qaTables(t, s, []string{"qa_frozenf"}, `CREATE TYPE qa_case (street text, "Zip Code" int)`,
		"CREATE TABLE qa_frozenf (k frozen<list<text>>, c frozen<map<text, int>>, u frozen<qa_case>, tp tuple<int, text>, du duration, n int, PRIMARY KEY (k, c))",
		`INSERT INTO qa_frozenf (k, c, u, tp, du, n) VALUES (['a', 'it''s?'], {'x': 1}, {street: 's', "Zip Code": 9}, (1, 'b'), 1mo2d, 7)`, "INSERT INTO qa_frozenf (k, c) VALUES (['z'], {})")
	for col, v := range map[string]string{"k": `["a","it's?"]`, "c": `{"x":1}`, "u": `{"street":"s","\"Zip Code\"":9}`, "tp": `[1,"b"]`, "du": "1mo2d"} {
		q := db.RowQuery{ObjRef: ref("qa_frozenf"), Filters: db.FilterSet{Filters: []db.Filter{{Column: col, Op: "=", Value: v, Enabled: true}, {Column: "n", Op: "=", Value: "7", Enabled: true}}}}
		r, err := s.Rows(context.Background(), q)
		if err != nil || len(r.Rows) != 1 {
			t.Errorf("%s = %s: %v %v", col, v, r, err)
		}
		if n, err := s.Count(context.Background(), q, false); err != nil || n.N != 1 {
			t.Errorf("count %s = %s: %v %v", col, v, n, err)
		}
	}
	for col, v := range map[string]string{"k": "a", "tp": "[1]", "du": "soon'"} {
		_, err := s.Rows(context.Background(), db.RowQuery{ObjRef: ref("qa_frozenf"), Filters: db.FilterSet{Filters: []db.Filter{{Column: col, Op: "=", Value: v, Enabled: true}}}})
		if err == nil || !strings.Contains(err.Error(), "filter on "+col) {
			t.Errorf("%s = %s: %v", col, v, err)
		}
	}
}

// batch_size_fail_threshold is 50 KiB: a few long texts in one commit, or the last rows of an import, were refused.
func TestIntegrationLargeRowsInOneCommit(t *testing.T) {
	s := open(t)
	qaTables(t, s, []string{"qa_large"}, "CREATE TABLE qa_large (id int PRIMARY KEY, v text)")
	var cs []db.Change
	for i := range 4 {
		cs = append(cs, db.Change{Kind: db.Insert, ObjRef: ref("qa_large"), Set: []db.KeyVal{{Col: "id", Val: int64(i)}, {Col: "v", Val: strings.Repeat("x", 30<<10)}}})
	}
	if err := save(t, s, cs...); err != nil {
		t.Fatal(err)
	}
	if n := len(exec(t, s, "SELECT id FROM qa_large").Rows); n != 4 {
		t.Errorf("%d of 4 rows", n)
	}
}
