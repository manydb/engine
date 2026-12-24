package postgres

import (
	"context"
	"testing"

	"manydb/internal/db"
)

// Values for columns of a domain or a composite type need nothing special here, unlike on CockroachDB (#797).
func TestIntegrationDomainAndCompositeValues(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	const sc = "manydb_test_domains"
	run := func(q string) {
		t.Helper()
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	run("DROP SCHEMA IF EXISTS " + sc + " CASCADE")
	t.Cleanup(func() { s.Exec(ctx, "DROP SCHEMA IF EXISTS "+sc+" CASCADE", 0) })
	for _, q := range []string{"CREATE SCHEMA " + sc, "CREATE DOMAIN " + sc + ".email AS text CHECK (VALUE LIKE '%@%')", "CREATE TYPE " + sc + ".pt AS (x int, y text)",
		"CREATE TABLE " + sc + ".t (mail " + sc + ".email PRIMARY KEY, pt " + sc + ".pt, a int[])"} {
		run(q)
	}
	ref := db.ObjRef{Schema: sc, Name: "t", Kind: db.KindTable}
	apply := func(c db.Change) error {
		c.ObjRef = ref
		st, err := s.Plan([]db.Change{c})
		if err != nil {
			t.Fatal(err)
		}
		return s.Apply(ctx, st)
	}
	key := []db.KeyVal{{Col: "mail", Val: "a@b"}}
	if err := apply(db.Change{Kind: db.Insert, Set: []db.KeyVal{{Col: "mail", Val: "a@b"}, {Col: "pt", Val: "(1,a)"}, {Col: "a", Val: "{1,2}"}}}); err != nil {
		t.Fatal(err)
	}
	if err := apply(db.Change{Kind: db.Update, Key: key, Set: []db.KeyVal{{Col: "pt", Val: "(2,b)"}}}); err != nil {
		t.Error(err)
	}
	if err := apply(db.Change{Kind: db.Update, Key: key, Set: []db.KeyVal{{Col: "mail", Val: "nomail"}}}); err == nil {
		t.Error("the domain did not check the value")
	}
	for _, f := range []db.Filter{{Column: "mail", Op: "=", Value: "a@b"}, {Column: "pt", Op: "=", Value: "(2,b)"}, {Column: "a", Op: "IN", Value: "'{3}', '{1,2}'"}} {
		f.Enabled = true
		if n, err := s.Count(ctx, db.RowQuery{ObjRef: ref, Filters: db.FilterSet{Filters: []db.Filter{f}}}, false); err != nil || n.N != 1 {
			t.Errorf("%+v: %d %v", f, n.N, err)
		}
	}
}
