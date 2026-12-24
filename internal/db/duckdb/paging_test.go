package duckdb

import (
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// Every row of a table without a key is on one page and once in the stream of an export.
func TestPagesAndStreamWithoutKey(t *testing.T) {
	if _, err := exec.LookPath("duckdb"); err != nil {
		t.Skip("the duckdb command-line tool is not installed")
	}
	s, err := (drv{}).Open(ctx, config.Connection{Name: "x", Driver: config.DuckDB, Database: filepath.Join(t.TempDir(), "a.duckdb")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const n = 30000
	for _, q := range []string{fmt.Sprintf("CREATE TABLE plain AS SELECT i AS id, i %% 3 AS g FROM range(1, %d) r(i)", n+1),
		"CREATE TABLE named AS SELECT id, 'x' AS rowid FROM plain", "CREATE VIEW v AS SELECT * FROM plain"} {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	for _, c := range []struct {
		name  string
		sort  []db.Sort
		loose bool
	}{{"plain", nil, false}, {"plain", []db.Sort{{Column: "g", Desc: true}}, false}, {"named", nil, true}, {"v", []db.Sort{{Column: "g"}}, true}} {
		ref, seen, loose := db.ObjRef{Schema: "main", Name: c.name}, map[string]int{}, false
		for off := 0; off < n; off += 7000 {
			res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Sort: c.sort, Limit: 7000, Offset: off})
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
	}
	streamed := map[string]int{}
	if err := s.(db.RowStreamer).StreamRows(ctx, db.RowQuery{ObjRef: db.ObjRef{Schema: "main", Name: "plain"}}, func(res *db.Result) error {
		for _, r := range res.Rows {
			streamed[db.FormatValue(r[0])]++
		}
		return nil
	}); err != nil || len(streamed) != n {
		t.Errorf("%d rows in the stream of %d, %v", len(streamed), n, err)
	}
}

// An answer that would be too long to hold ends the tool, and the export goes on with small steps.
func TestLongAnswerEnds(t *testing.T) {
	a := answer{most: 10}
	if n, err := io.Copy(&a, strings.NewReader("0123456789")); n != 10 || err != nil || a.over {
		t.Errorf("%d, %v", n, err)
	}
	if _, err := a.Write([]byte("x")); err != sqlbase.ErrLongAnswer || !a.over || a.buf.Len() != 10 {
		t.Errorf("one byte more: %v", err)
	}
}
