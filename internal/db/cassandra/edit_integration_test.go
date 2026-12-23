package cassandra

import (
	"context"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/export"
)

// Edits as the grid sends them (the key cells are what Rows returned), read back by the server's own toJson().
func TestIntegrationEditsOfHarderKeysAndTypes(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	for _, st := range []string{"DROP TABLE IF EXISTS qa_edit", "DROP TABLE IF EXISTS qa_frozen", "DROP TYPE IF EXISTS qa_addr", "CREATE TYPE qa_addr (street text, zip int)",
		"CREATE TABLE qa_edit (p text, c int, st text static, v text, du duration, ad frozen<qa_addr>, l list<frozen<qa_addr>>, PRIMARY KEY (p, c))",
		"INSERT INTO qa_edit (p, c, st, v, du, ad, l) VALUES ('a', 1, 'S', 'one', -2d3h, {street: 'x<y'}, [{zip: 5}])",
		"INSERT INTO qa_edit (p, st) VALUES ('only', 'S')",
		"CREATE TABLE qa_frozen (p frozen<list<int>>, c frozen<tuple<int, text>>, m frozen<map<text, timestamp>>, u frozen<qa_addr>, dk decimal, v text, PRIMARY KEY (p, c, m, u, dk))",
		"INSERT INTO qa_frozen (p, c, m, u, dk, v) VALUES ([1, 2], (1, 'it''s'), {'k': '2020-01-01 00:00:00.123+0000'}, {street: null, zip: 0}, 1.10, 'v')"} {
		exec(t, s, st)
	}
	t.Cleanup(func() {
		for _, st := range []string{"DROP TABLE qa_edit", "DROP TABLE qa_frozen", "DROP TYPE qa_addr"} {
			s.Exec(context.Background(), st, 0)
		}
	})
	rowOf := func(table, col, want string) (keys []db.KeyVal, cell func(string) any) {
		t.Helper()
		r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref(table)})
		if err != nil {
			t.Fatal(err)
		}
		cols, err := s.Columns(ctx, ref(table))
		if err != nil {
			t.Fatal(err)
		}
		at := map[string]int{}
		for i, c := range r.Columns {
			at[c.Name] = i
		}
		for _, row := range r.Rows {
			if row[at[col]] == want {
				for _, c := range cols {
					if c.PK {
						keys = append(keys, db.KeyVal{Col: c.Name, Val: row[at[c.Name]]})
					}
				}
				return keys, func(n string) any { return row[at[n]] }
			}
		}
		t.Fatalf("no row with %s = %s in %v", col, want, r.Rows)
		return nil, nil
	}
	save := func(c db.Change) {
		t.Helper()
		st, err := s.Plan([]db.Change{c})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Apply(ctx, st); err != nil {
			t.Fatal(err)
		}
	}
	read := func(q string) string {
		t.Helper()
		var parts []string
		for _, r := range exec(t, s, q).Rows {
			for _, v := range r {
				parts = append(parts, db.FormatValue(v))
			}
		}
		return strings.Join(parts, "|")
	}

	k, cell := rowOf("qa_edit", "p", "a")
	if cell("du") != "-2d3h" || cell("ad") != `{"street":"x<y","zip":null}` || cell("l") != `[{"street":null,"zip":5}]` {
		t.Errorf("shown: %v %v %v", cell("du"), cell("ad"), cell("l"))
	}
	save(db.Change{Kind: db.Update, ObjRef: ref("qa_edit"), Key: k, Set: []db.KeyVal{{Col: "du", Val: cell("du")}, {Col: "ad", Val: cell("ad")}, {Col: "l", Val: cell("l")}}})
	if got := read("SELECT toJson(du), toJson(ad), toJson(l) FROM qa_edit WHERE p = 'a'"); got != `"-2d3h"|{"street": "x<y", "zip": null}|[{"street": null, "zip": 5}]` {
		t.Errorf("saved unchanged: %s", got)
	}
	save(db.Change{Kind: db.Update, ObjRef: ref("qa_edit"), Key: k, Set: []db.KeyVal{{Col: "st", Val: "S2"}}})
	save(db.Change{Kind: db.Update, ObjRef: ref("qa_edit"), Key: k, Set: []db.KeyVal{{Col: "st", Val: "S3"}, {Col: "v", Val: "two"}}})
	k, _ = rowOf("qa_edit", "p", "only")
	save(db.Change{Kind: db.Update, ObjRef: ref("qa_edit"), Key: k, Set: []db.KeyVal{{Col: "st", Val: "T"}}})
	if got := read("SELECT st, v FROM qa_edit WHERE p = 'a'") + " " + read("SELECT st FROM qa_edit WHERE p = 'only'"); got != "S3|two T" {
		t.Errorf("static columns: %s", got)
	}

	k, _ = rowOf("qa_frozen", "v", "v")
	save(db.Change{Kind: db.Update, ObjRef: ref("qa_frozen"), Key: k, Set: []db.KeyVal{{Col: "v", Val: "w"}}})
	if got := read("SELECT v FROM qa_frozen"); got != "w" {
		t.Errorf("row with frozen key columns: %s", got)
	}
	save(db.Change{Kind: db.Delete, ObjRef: ref("qa_frozen"), Key: k})
	if got := read("SELECT v FROM qa_frozen"); got != "" {
		t.Errorf("deleted row is still there: %s", got)
	}

	var b strings.Builder
	if err := export.Table(ctx, s, ref("qa_edit"), db.FilterSet{}, export.Options{Format: "csv", Columns: []string{"p", "c", "v"}}, &b, nil); err != nil || !strings.Contains(b.String(), "a,1,two") {
		t.Errorf("table export: %v %q", err, b.String())
	}
	r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref("qa_edit"), Filters: fs(f("v", "IN", "'a,b','two'"))})
	if err != nil || len(r.Rows) != 1 {
		t.Errorf("IN with a quoted comma: %v %v", r, err)
	}
}

func TestIntegrationUnknownKeyspace(t *testing.T) {
	s := open(t)
	if _, err := s.Exec(context.Background(), "USE nowhere", 0); err == nil || !strings.Contains(err.Error(), `keyspace "nowhere"`) {
		t.Errorf("USE of a keyspace that does not exist: %v", err)
	}
}
