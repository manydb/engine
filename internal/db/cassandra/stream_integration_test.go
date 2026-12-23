package cassandra

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"

	"manydb/internal/db"
	"manydb/internal/export"
)

// fill writes rows 0 to n-1, a hundred to a partition and every seventh with v = 'x'.
func fill(t *testing.T, s *session, n int) db.ObjRef {
	t.Helper()
	name := tempTable(t, s)
	exec(t, s, "CREATE TABLE "+q(name)+" (p int, c int, v text, PRIMARY KEY (p, c))")
	for i := 0; i < n; i += 100 {
		b := s.sess().Batch(gocql.UnloggedBatch)
		for j := i; j < min(i+100, n); j++ {
			v := "y"
			if j%7 == 0 {
				v = "x"
			}
			b.Query("INSERT INTO "+q(name)+" (p, c, v) VALUES (?, ?, ?)", i/100, j, v)
		}
		if err := b.Exec(); err != nil {
			t.Fatal(err)
		}
	}
	return db.ObjRef{Schema: "manydb", Name: name, Kind: db.KindTable}
}

func TestStreamRows(t *testing.T) {
	s := open(t)
	size := 2500
	if v, _ := strconv.Atoi(os.Getenv("MANYDB_TEST_STREAM_ROWS")); v > 0 { // for a look at the time a big table takes
		size = v
	}
	ref := fill(t, s, size)
	read := func(rq db.RowQuery) (seen map[string]int, pages []int, err error) {
		seen = map[string]int{}
		err = s.StreamRows(context.Background(), rq, func(r *db.Result) error {
			if len(r.Columns) != 3 {
				t.Fatalf("columns %v", r.Columns)
			}
			pages = append(pages, len(r.Rows))
			for _, row := range r.Rows {
				seen[fmt.Sprint(row[1])]++
			}
			return nil
		})
		return
	}
	start := time.Now()
	seen, pages, err := read(db.RowQuery{ObjRef: ref})
	t.Logf("%d rows in %d pages: %v", size, len(pages), time.Since(start))
	if err != nil || len(seen) != size || pages[0] != 1000 || len(pages) != (size+999)/1000 {
		t.Fatalf("%d different rows of %d, pages %v, %v", len(seen), size, pages, err)
	}
	for c, n := range seen {
		if n != 1 {
			t.Fatalf("row %s came %d times", c, n)
		}
	}
	// the last batch is full, and no empty one follows
	if seen, pages, err = read(db.RowQuery{ObjRef: fill(t, s, 1000)}); err != nil || len(seen) != 1000 || len(pages) != 1 {
		t.Errorf("one full page: %d rows, pages %v, %v", len(seen), pages, err)
	}
	// no key covers this filter, so the server wants ALLOW FILTERING
	f := db.FilterSet{Filters: []db.Filter{{Column: "v", Op: "=", Value: "x", Enabled: true}}}
	if seen, _, err = read(db.RowQuery{ObjRef: ref, Filters: f}); err != nil || len(seen) != (size+6)/7 {
		t.Errorf("filtered: %d rows, %v", len(seen), err)
	}
	// an empty table has columns, and one page to say so
	if _, pages, err = read(db.RowQuery{ObjRef: fill(t, s, 0)}); err != nil || fmt.Sprint(pages) != "[0]" {
		t.Errorf("empty table: pages %v, %v", pages, err)
	}
}

func TestStreamRowsStops(t *testing.T) {
	s := open(t)
	ref := fill(t, s, 2500)
	full, n := errors.New("disk full"), 0
	if err := s.StreamRows(context.Background(), db.RowQuery{ObjRef: ref}, func(*db.Result) error { n++; return full }); !errors.Is(err, full) || n != 1 {
		t.Errorf("%v after %d pages", err, n)
	}
	// a cancelled read is an error, never a shorter table
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rows := 0
	err := s.StreamRows(ctx, db.RowQuery{ObjRef: ref}, func(r *db.Result) error { rows += len(r.Rows); cancel(); return nil })
	if !errors.Is(err, context.Canceled) || rows == 2500 {
		t.Errorf("%v after %d rows", err, rows)
	}
	gone := ref
	gone.Name = "manydb_test_none"
	if err := s.StreamRows(context.Background(), db.RowQuery{ObjRef: gone}, func(*db.Result) error { t.Error("a page of no table"); return nil }); err == nil || !strings.Contains(err.Error(), "manydb_test_none") {
		t.Errorf("no such table: %v", err)
	}
}

// Both ways to export a whole table give each row once: in one go, and page by page as for a server that cannot.
func TestExportWholeTable(t *testing.T) {
	s := open(t)
	size := 2500
	if v, _ := strconv.Atoi(os.Getenv("MANYDB_TEST_STREAM_ROWS")); v > 0 {
		size = v
	}
	ref := fill(t, s, size)
	for _, c := range []struct {
		name string
		sess db.Session
	}{{"streamed", s}, {"paged", struct{ db.Session }{s}}} {
		var b strings.Builder
		start := time.Now()
		if err := export.Table(context.Background(), c.sess, ref, db.FilterSet{}, export.Options{Format: "csv"}, &b, nil); err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSpace(b.String()), "\n")
		seen := map[string]bool{}
		for _, l := range lines[1:] {
			seen[l] = true
		}
		t.Logf("%s: %d rows, %d different, %v", c.name, len(lines)-1, len(seen), time.Since(start))
		if len(lines)-1 != size || len(seen) != size {
			t.Errorf("%s: %d rows, %d different, want %d", c.name, len(lines)-1, len(seen), size)
		}
	}
}
