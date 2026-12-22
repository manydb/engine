package export

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/sqlite"
)

// spy records the row queries an export sends; with drop it hides Seek from the engine, like one that ignores it.
type spy struct {
	db.Session
	qs   []db.RowQuery
	drop bool
}

func (s *spy) Rows(ctx context.Context, q db.RowQuery) (*db.Result, error) {
	s.qs = append(s.qs, q)
	if s.drop {
		q.Seek = nil
	}
	return s.Session.Rows(ctx, q)
}

func seekDB(t *testing.T, stmts ...string) *spy {
	t.Helper()
	d, err := db.Lookup(config.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Open(context.Background(), config.Connection{Name: "t", Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "s.db")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for _, q := range stmts {
		if _, err := s.Exec(context.Background(), q, 0); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return &spy{Session: s}
}

const fill = "WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 3500) "

func exportCSV(t *testing.T, s *spy, table string, fs db.FilterSet, cols ...string) []string {
	t.Helper()
	var b bytes.Buffer
	if err := Table(context.Background(), s, db.ObjRef{Kind: db.KindTable, Name: table}, fs, Options{Format: "csv", Columns: cols}, &b, nil); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(b.String(), "\n"), "\n")
	return lines[1:] // without the header
}

func seeks(s *spy) (seek, offset int) {
	for _, q := range s.qs[1:] { // the first page has nothing to start after
		if q.Seek != nil {
			seek++
		} else {
			offset++
		}
	}
	return
}

func wantSeq(t *testing.T, lines []string, want []string) {
	t.Helper()
	if len(lines) != len(want) {
		t.Fatalf("%d rows, want %d", len(lines), len(want))
	}
	for i := range want {
		if lines[i] != want[i] {
			t.Fatalf("row %d is %q, want %q", i, lines[i], want[i])
		}
	}
}

func TestTableWalksAnIntegerKeyBySeek(t *testing.T) {
	// keys with gaps and negatives: a walk by OFFSET and a walk by key must give the same rows in the same order
	s := seekDB(t, "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)", fill+"INSERT INTO t SELECT i * 3 - 4000, 'v' || i FROM c")
	var want []string
	for i := 1; i <= 3500; i++ {
		want = append(want, fmt.Sprintf("%d,v%d", i*3-4000, i))
	}
	wantSeq(t, exportCSV(t, s, "t", db.FilterSet{}), want)
	if sk, off := seeks(s); sk != 3 || off != 0 {
		t.Errorf("later pages: %d by key, %d by offset; want 3 by key", sk, off)
	}
	for _, q := range s.qs {
		if q.Seek != nil && q.Offset != 0 {
			t.Errorf("a page has both a key to start after and an offset %d", q.Offset)
		}
	}
}

func TestTableSeekKeepsOrFilters(t *testing.T) {
	s := seekDB(t, "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)", fill+"INSERT INTO t SELECT i, CASE WHEN i % 3 = 0 THEN 'a' WHEN i % 3 = 1 THEN 'b' ELSE 'c' END FROM c")
	fs := db.FilterSet{Or: true, Filters: []db.Filter{{Column: "v", Op: "=", Value: "a", Enabled: true}, {Column: "v", Op: "=", Value: "b", Enabled: true}}}
	lines := exportCSV(t, s, "t", fs)
	if len(lines) != 2334 { // 1166 multiples of 3 and 1168... counted below, not assumed
		n := 0
		for i := 1; i <= 3500; i++ {
			if i%3 != 2 {
				n++
			}
		}
		if len(lines) != n {
			t.Fatalf("%d rows, want %d: the key condition must be ANDed with the whole OR group", len(lines), n)
		}
	}
	seen := map[string]bool{}
	for _, l := range lines {
		if seen[l] || strings.HasSuffix(l, ",c") {
			t.Fatalf("row %q is repeated or should have been filtered out", l)
		}
		seen[l] = true
	}
	if sk, _ := seeks(s); sk == 0 {
		t.Error("a filtered export should still walk by key")
	}
}

func TestTableFallsBackToOffset(t *testing.T) {
	cases := []struct {
		name string
		ddl  string
		ins  string
		cols []string
	}{
		{"text key", "CREATE TABLE t (id TEXT PRIMARY KEY, v TEXT)", "INSERT INTO t SELECT printf('k%05d', i), 'v' || i FROM c", nil},
		{"two-column key", "CREATE TABLE t (a INTEGER, b INTEGER, v TEXT, PRIMARY KEY (a, b))", "INSERT INTO t SELECT i / 10, i % 10, 'v' || i FROM c", nil},
		{"no key", "CREATE TABLE t (id INTEGER, v TEXT)", "INSERT INTO t SELECT i, 'v' || i FROM c", nil},
		{"key column not exported", "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)", "INSERT INTO t SELECT i, 'v' || i FROM c", []string{"v"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := seekDB(t, c.ddl, fill+c.ins)
			lines := exportCSV(t, s, "t", db.FilterSet{}, c.cols...)
			if len(lines) != 3500 {
				t.Fatalf("%d rows, want 3500", len(lines))
			}
			seen := map[string]bool{}
			for _, l := range lines {
				if seen[l] {
					t.Fatalf("row %q exported twice", l)
				}
				seen[l] = true
			}
			if sk, off := seeks(s); sk != 0 || off != 3 {
				t.Errorf("later pages: %d by key, %d by offset; want 3 by offset", sk, off)
			}
		})
	}
}

// An engine that takes no notice of Seek returns the first page again: the export must notice, drop that page
// and go on by OFFSET, not write the rows twice or loop for ever.
func TestTableSurvivesAnEngineThatIgnoresSeek(t *testing.T) {
	s := seekDB(t, "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)", fill+"INSERT INTO t SELECT i, 'v' || i FROM c")
	s.drop = true
	lines := exportCSV(t, s, "t", db.FilterSet{})
	var want []string
	for i := 1; i <= 3500; i++ {
		want = append(want, fmt.Sprintf("%d,v%d", i, i))
	}
	wantSeq(t, lines, want)
}

func TestTableSeekAtExactPageBoundaryAndEmpty(t *testing.T) {
	s := seekDB(t, "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)", "CREATE TABLE e (id INTEGER PRIMARY KEY, v TEXT)",
		"WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 2000) INSERT INTO t SELECT i, 'v' FROM c")
	if n := len(exportCSV(t, s, "t", db.FilterSet{})); n != 2000 { // the last page is full, the one after it empty
		t.Errorf("%d rows, want 2000", n)
	}
	var b bytes.Buffer
	if err := Table(context.Background(), s, db.ObjRef{Kind: db.KindTable, Name: "e"}, db.FilterSet{}, Options{Format: "csv"}, &b, nil); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(b.String()); got != "id,v" && got != "" {
		t.Errorf("empty table exported as %q", got)
	}
}

// shared marks the key as one that rows can share, as the ClickHouse sorting key is.
type shared struct{ *spy }

func (s shared) Columns(ctx context.Context, ref db.ObjRef) ([]db.Column, error) {
	cols, err := s.spy.Columns(ctx, ref)
	for i := range cols {
		cols[i].PK, cols[i].KeyNotUnique = i == 0, i == 0
	}
	return cols, err
}

// #63: walking by a key that repeats skipped the rest of a key's rows at every page boundary.
func TestTableExportsEveryRowOfASharedKey(t *testing.T) {
	s := seekDB(t, "CREATE TABLE k (g INTEGER, n INTEGER)", fill+"INSERT INTO k SELECT i / 1500, i FROM c")
	var b bytes.Buffer
	if err := Table(context.Background(), shared{s}, db.ObjRef{Name: "k"}, db.FilterSet{}, Options{Format: "csv", NoHeader: true}, &b, nil); err != nil {
		t.Fatal(err)
	}
	var want []string
	for i := 1; i <= 3500; i++ {
		want = append(want, fmt.Sprintf("%d,%d", i/1500, i))
	}
	wantSeq(t, strings.Split(strings.TrimSpace(b.String()), "\n"), want)
}
