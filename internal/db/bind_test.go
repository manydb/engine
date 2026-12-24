package db

import (
	"fmt"
	"testing"
)

// CockroachDB reads no parameter of a domain or a composite type: the value is cast on the way.
func TestBoundWithCasts(t *testing.T) {
	d := PG.WithColumns([]Column{{Name: "m", Type: "email", Bind: []string{"text"}, BindKey: []string{"text"}}, {Name: "e", Type: "warm", Bind: []string{"color"}, BindKey: []string{"color", "warm"}},
		{Name: "p", Type: "pt", Composite: true, Bind: []string{"text", "pt"}, BindKey: []string{"text", "pt"}}, {Name: "a", Type: "bigint[]", NoList: true}, {Name: "n", Type: "bigint"}})
	ref := ObjRef{Name: "t"}
	st, err := PlanSQL(d, []Change{
		{Kind: Update, ObjRef: ref, Set: []KeyVal{{"m", "a@b"}, {"p", "(1,a)"}, {"e", Null}, {"n", "1"}}, Key: []KeyVal{{"e", "red"}, {"n", "2"}, {"m", nil}, {"p", "(1,a)"}}},
		{Kind: Insert, ObjRef: ref, Set: []KeyVal{{"m", Empty}, {"p", Default}, {"e", Expr("f()")}}},
		{Kind: Insert, ObjRef: ref, Set: []KeyVal{{"m", "c"}, {"p", Default}, {"e", Expr("g()")}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := `UPDATE "t" SET "m" = CAST($1 AS text), "p" = CAST(CAST($2 AS text) AS pt), "e" = NULL, "n" = $3 WHERE "e" = CAST(CAST($4 AS color) AS warm) AND "n" = $5 AND "m" IS NULL AND CAST("p" AS TEXT) = $6`; st[0].Text != want {
		t.Errorf("%s\nwant %s", st[0].Text, want)
	}
	if want := `SELECT COUNT(*) AS manydb_n FROM "t" WHERE "e" = CAST(CAST($1 AS color) AS warm) AND "n" = $2 AND "m" IS NULL AND CAST("p" AS TEXT) = $3`; st[0].Check.Text != want {
		t.Errorf("check %s", st[0].Check.Text)
	}
	if one := JoinRows(PG, st[1:]); one.Text != `INSERT INTO "t" ("m", "p", "e") VALUES (CAST($1 AS text), DEFAULT, f()), (CAST($2 AS text), DEFAULT, g())` || fmt.Sprint(one.Args) != "[ c]" {
		t.Errorf("%s %q", one.Text, one.Args)
	}
	for _, c := range []struct{ col, op, value, want string }{
		{"m", "BETWEEN", "a AND b", `"m" BETWEEN CAST($1 AS text) AND CAST($2 AS text)`},
		{"m", "Contains", "a", `CAST("m" AS TEXT) ILIKE $1`},
		{"p", "=", "(1,a)", `CAST("p" AS TEXT) = $1`},
		{"a", "IN", "'{1,2}', '{3}'", `("a" = $1 OR "a" = $2)`},
		{"a", "NOT IN", "'{1,2}', '{3}'", `("a" <> $1 AND "a" <> $2)`},
		{"n", "IN", "1, 2", `"n" IN ($1, $2)`},
	} {
		got, _, err := FilterSet{Filters: []Filter{{Column: c.col, Op: c.op, Value: c.value, Enabled: true}}}.Where(d, nil, 1)
		if err != nil || got != c.want {
			t.Errorf("%s %s: %s %v, want %s", c.col, c.op, got, err, c.want)
		}
	}
	bulk, err := BulkUpdate(d, ref, FilterSet{Filters: []Filter{{Column: "m", Op: "=", Value: "x", Enabled: true}}}, []KeyVal{{"p", "(2,b)"}}, nil)
	if want := `UPDATE "t" SET "p" = CAST(CAST($1 AS text) AS pt) WHERE "m" = CAST($2 AS text)`; err != nil || bulk.Text != want {
		t.Errorf("%s %v", bulk.Text, err)
	}
	if want := `UPDATE "t" SET "p" = CAST(CAST('(2,b)' AS text) AS pt) WHERE "m" = CAST('x' AS text)`; bulk.Display != want {
		t.Errorf("shown %s", bulk.Display)
	}
}
