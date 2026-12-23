package sqlite

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"manydb/internal/db"
)

// Every row of a table without a key is on one page and once in the stream of an export, whatever it is sorted by.
func TestPagesAndStreamWithoutKey(t *testing.T) {
	s, _ := open(t, nil)
	ctx := context.Background()
	const n = 2500
	fill := func(name, def, cols string) {
		t.Helper()
		for _, q := range []string{"CREATE TABLE " + name + " " + def,
			fmt.Sprintf("INSERT INTO %s WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d) SELECT %s FROM n", name, n, cols)} {
			if _, err := s.Exec(ctx, q, 0); err != nil {
				t.Fatalf("%s: %v", q, err)
			}
		}
	}
	fill("plain", "(id INT, g INT)", "i, i % 3")
	fill("named", "(id INT, rowid TEXT)", "i, 'x'") // the name of the row address is taken by a column
	fill("taken", "(id INT, rowid INT, _rowid_ INT, oid INT)", "i, 0, 0, 0")
	fill("keyed", "(id TEXT PRIMARY KEY, g INT) WITHOUT ROWID", "i, i % 3")
	fill("indexed", "(id INT, g INT)", "i, i % 3")
	for _, q := range []string{"CREATE INDEX indexed_g ON indexed (g)", "CREATE VIEW v AS SELECT * FROM plain"} {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name  string
		sort  []db.Sort
		loose bool
	}{
		{"plain", nil, false}, {"plain", []db.Sort{{Column: "g", Desc: true}}, false}, {"named", []db.Sort{{Column: "rowid"}}, false},
		{"indexed", []db.Sort{{Column: "g", Desc: true}}, false}, {"keyed", []db.Sort{{Column: "g"}}, false},
		{"taken", nil, true}, {"v", []db.Sort{{Column: "g"}}, true}, {"v", []db.Sort{{Column: "id"}}, false},
	} {
		seen, loose := map[string]int{}, false
		ref := db.ObjRef{Name: c.name}
		for off := 0; off < n; off += 700 {
			res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Sort: c.sort, Limit: 700, Offset: off})
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			loose = loose || res.Unordered
			for _, r := range res.Rows {
				seen[db.FormatValue(r[0])]++
			}
		}
		if loose != c.loose || !loose && len(seen) != n {
			t.Errorf("%s by %v: %d different rows of %d, says that they may repeat: %v", c.name, c.sort, len(seen), n, loose)
		}
		streamed, held := map[string]int{}, 0
		err := s.(db.RowStreamer).StreamRows(ctx, db.RowQuery{ObjRef: ref}, func(res *db.Result) error {
			held = max(held, len(res.Rows))
			for _, r := range res.Rows {
				if len(r) != len(res.Columns) || res.Columns[0].Name != "id" {
					t.Fatalf("%s: columns %v, row %v", c.name, res.Columns, r)
				}
				streamed[db.FormatValue(r[0])]++
			}
			return nil
		})
		if err != nil || len(streamed) != n || held > db.StreamBatch {
			t.Errorf("%s: %d rows in the stream of %d, up to %d at once, %v", c.name, len(streamed), n, held, err)
		}
	}
	// others write between two steps, and an error of the receiver ends the read
	stop, steps := errors.New("disk full"), 0
	err := s.(db.RowStreamer).StreamRows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "plain"}}, func(*db.Result) error {
		if steps++; steps == 2 {
			return stop
		}
		_, err := s.Exec(ctx, "DELETE FROM plain WHERE id < 100", 0)
		return err
	})
	if !errors.Is(err, stop) || steps != 2 {
		t.Errorf("%d steps, %v", steps, err)
	}
}
