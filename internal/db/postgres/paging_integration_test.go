package postgres

import (
	"context"
	"fmt"
	"testing"

	"manydb/internal/db"
)

// Tables without a key whose rows lie in several files, and what has no row address.
func TestPagesWithoutKey(t *testing.T) {
	s := openTest(t)
	ctx := context.Background()
	run := func(q string) {
		t.Helper()
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	drop := "DROP TABLE IF EXISTS pg_parts, pg_parent, pg_child, pg_docs CASCADE"
	run(drop)
	t.Cleanup(func() { s.Exec(ctx, drop, 0) })
	const n = 60000
	fill := fmt.Sprintf(" SELECT i, i %% 3, repeat('x', 500) FROM generate_series(1, %d) i", n)
	run("CREATE TABLE pg_parts (id INT, g INT, pad TEXT) PARTITION BY LIST (g)")
	for g := range 3 {
		run(fmt.Sprintf("CREATE TABLE pg_parts_%d PARTITION OF pg_parts FOR VALUES IN (%d)", g, g))
	}
	run("INSERT INTO pg_parts" + fill)
	run("CREATE TABLE pg_parent (id INT, g INT, pad TEXT)")
	run("CREATE TABLE pg_child () INHERITS (pg_parent)")
	run("INSERT INTO pg_parent" + fill + " WHERE i % 2 = 0")
	run("INSERT INTO pg_child" + fill + " WHERE i % 2 = 1")
	run("CREATE TABLE pg_docs (id INT, g INT, doc JSON)")
	run(fmt.Sprintf(`INSERT INTO pg_docs SELECT i, i %% 3, json_build_object('i', i) FROM generate_series(1, %d) i`, n))
	run("CREATE VIEW pg_docs_v AS SELECT * FROM pg_docs")
	raw := db.FilterSet{Filters: []db.Filter{{Column: db.RawColumn, Value: "id IN (SELECT id FROM pg_docs)", Enabled: true}}}
	for _, c := range []struct {
		name  string
		sort  []db.Sort
		where db.FilterSet
		loose bool
	}{
		{"pg_parts", nil, db.FilterSet{}, false}, {"pg_parts", []db.Sort{{Column: "pad", Desc: true}}, db.FilterSet{}, false},
		{"pg_parent", nil, db.FilterSet{}, false}, {"pg_parent", []db.Sort{{Column: "g"}}, db.FilterSet{}, false},
		{"pg_docs", []db.Sort{{Column: "g"}}, db.FilterSet{}, false}, {"pg_parent", nil, raw, false},
		{"pg_docs_v", nil, db.FilterSet{}, true}, {"pg_docs_v", []db.Sort{{Column: "g"}}, db.FilterSet{}, true}, {"pg_docs_v", []db.Sort{{Column: "id"}}, db.FilterSet{}, false},
	} {
		seen, loose := map[any]bool{}, false
		q := db.RowQuery{ObjRef: db.ObjRef{Schema: "public", Name: c.name}, Sort: c.sort, Filters: c.where, Limit: 7000}
		for ; q.Offset < n; q.Offset += q.Limit {
			res, err := s.Rows(ctx, q)
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			loose = loose || res.Unordered
			for _, r := range res.Rows {
				seen[r[0]] = true
			}
		}
		if loose != c.loose || !loose && len(seen) != n {
			t.Errorf("%s by %v: %d of %d rows, says that they may repeat: %v", c.name, c.sort, len(seen), n, loose)
		}
	}
	// a table that fits on one page has nothing to say, and the settings of a page end with it
	if res, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Schema: "public", Name: "pg_docs_v"}, Limit: n + 1}); err != nil || res.Unordered {
		t.Errorf("one page: %v %v", res.Unordered, err)
	}
	if res, err := s.Exec(ctx, "SELECT current_setting('enable_indexscan') || current_setting('synchronize_seqscans')", 1); err != nil || res.Rows[0][0] != "onon" {
		t.Errorf("settings left behind: %v %v", res.Rows, err)
	}
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Schema: "public", Name: "pg_parts"}, Limit: 5, Filters: db.FilterSet{Filters: []db.Filter{{Column: "id", Op: "=", Value: "x", Enabled: true}}}}); err == nil {
		t.Error("a filter that is no number")
	}
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Schema: "public", Name: "pg_parts"}, Limit: 5}); err != nil {
		t.Errorf("after a page that failed: %v", err)
	}
}
