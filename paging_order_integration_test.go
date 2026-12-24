package main

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/export"
)

// pageEngine makes tables of $N rows, without a key where $K is empty: id is different in every row, g has ten values.
// limit is a time limit for a statement that the server is told about when it is connected to.
type pageEngine struct{ name, env, create, fill, limit string }

const digits = "(SELECT 0 AS n UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3 UNION ALL SELECT 4 UNION ALL SELECT 5 UNION ALL SELECT 6 UNION ALL SELECT 7 UNION ALL SELECT 8 UNION ALL SELECT 9)"

const mysqlFill = "INSERT INTO $T SELECT x.i, x.i % 10, REPEAT('x', 100) FROM (SELECT a.n + 10 * b.n + 100 * c.n + 1000 * d.n + 10000 * e.n + 100000 * f.n + 1 AS i FROM " +
	digits + " a, " + digits + " b, " + digits + " c, " + digits + " d, " + digits + " e, " + digits + " f) x WHERE x.i <= $N"

var pageEngines = []pageEngine{
	{"sqlite", "", "CREATE TABLE $T (id INTEGER$K, g INTEGER, pad TEXT)", "INSERT INTO $T WITH RECURSIVE s(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM s WHERE i < $N) SELECT i, i % 10, printf('%0100d', 0) FROM s", ""},
	{"postgres", "MANYDB_TEST_URL_POSTGRES", "CREATE TABLE $T (id INT$K, g INT, pad TEXT)", "INSERT INTO $T SELECT i, i % 10, repeat('x', 100) FROM generate_series(1, $N) i", "SET statement_timeout = '700ms'"},
	{"cockroach", "MANYDB_TEST_URL_COCKROACH", "CREATE TABLE $T (id INT$K, g INT, pad TEXT)", "INSERT INTO $T SELECT i, i % 10, repeat('x', 100) FROM generate_series(1, $N) i", "SET statement_timeout = '700ms'"},
	{"mysql", "MANYDB_TEST_URL_MYSQL", "CREATE TABLE $T (id INT$K, g INT, pad VARCHAR(100))", mysqlFill, "SET SESSION max_execution_time = 700"},
	{"mariadb", "MANYDB_TEST_URL_MARIADB", "CREATE TABLE $T (id INT$K, g INT, pad VARCHAR(100))", mysqlFill, "SET SESSION max_statement_time = 0.7"},
	{"mssql", "MANYDB_TEST_URL_MSSQL", "CREATE TABLE $T (id INT$K, g INT, pad VARCHAR(100))", "INSERT INTO $T SELECT TOP ($N) i, i % 10, REPLICATE('x', 100) FROM (SELECT CAST(ROW_NUMBER() OVER (ORDER BY (SELECT NULL)) AS INT) AS i FROM sys.all_columns a CROSS JOIN sys.all_columns b) x", ""},
	{"oracle", "MANYDB_TEST_URL_ORACLE", "CREATE TABLE $T (id NUMBER(10)$K, g NUMBER(10), pad VARCHAR2(100))", "INSERT INTO $T SELECT i, MOD(i, 10), RPAD('x', 100, 'x') FROM (SELECT (a.l - 1) * 1000 + b.l AS i FROM (SELECT LEVEL AS l FROM dual CONNECT BY LEVEL <= 1000) a, (SELECT LEVEL AS l FROM dual CONNECT BY LEVEL <= 1000) b) WHERE i <= $N", ""},
}

// pageRows is how many rows the tables hold; MANYDB_TEST_ROWS makes them bigger (up to 1000000), to measure.
func pageRows() int {
	if n, err := strconv.Atoi(os.Getenv("MANYDB_TEST_ROWS")); err == nil {
		return n
	}
	return 100_000
}

func onPageEngines(t *testing.T, run func(t *testing.T, e pageEngine, open func(bootstrap ...string) db.Session)) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 and MANYDB_TEST_URL_<engine>")
	}
	for _, e := range pageEngines {
		t.Run(e.name, func(t *testing.T) {
			c := config.Connection{Name: "sqlite", Driver: config.SQLite, Database: t.TempDir() + "/pages.db"}
			if e.env != "" {
				url := os.Getenv(e.env)
				if url == "" {
					t.Skip("set " + e.env)
				}
				var err error
				if c, err = config.ParseURL(url); err != nil {
					t.Fatal(err)
				}
			}
			d, err := db.Lookup(c.Driver)
			if err != nil {
				t.Fatal(err)
			}
			run(t, e, func(bootstrap ...string) db.Session {
				c.Bootstrap = bootstrap
				s, err := d.Open(context.Background(), c, nil)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { s.Close() })
				return s
			})
		})
	}
}

func pageExec(t *testing.T, s db.Session, text string) {
	t.Helper()
	if _, err := s.Exec(context.Background(), text, 0); err != nil {
		t.Fatalf("%.200s: %v", text, err)
	}
}

// pageTable makes and fills a table.
func pageTable(t *testing.T, s db.Session, e pageEngine, name, key string) db.ObjRef {
	t.Helper()
	r := strings.NewReplacer("$T", name, "$N", strconv.Itoa(pageRows()), "$K", key)
	s.Exec(context.Background(), "DROP TABLE "+name, 0) // left by a run that was interrupted
	pageExec(t, s, r.Replace(e.create))
	t.Cleanup(func() { s.Exec(context.Background(), "DROP TABLE "+name, 0) })
	pageExec(t, s, r.Replace(e.fill))
	return pageRef(t, s, name)
}

func pageRef(t *testing.T, s db.Session, name string) db.ObjRef {
	t.Helper()
	objs, err := s.Objects(context.Background(), s.CurrentSchema())
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objs {
		if strings.EqualFold(o.Name, name) {
			return o.ObjRef
		}
	}
	t.Fatal(name + " is not in the object list")
	return db.ObjRef{}
}

// TestTablePagesHoldEveryRow walks tables without a key page by page while others read them, and counts the different
// rows. Pages that cannot promise to hold them all have to say so.
func TestTablePagesHoldEveryRow(t *testing.T) {
	onPageEngines(t, func(t *testing.T, e pageEngine, open func(...string) db.Session) {
		s, other := open(), open()
		ctx := context.Background()
		n := pageRows()
		s.Exec(ctx, "DROP VIEW page_view", 0)
		plain := pageTable(t, s, e, "page_plain", "")
		indexed := pageTable(t, s, e, "page_indexed", "")
		pageExec(t, s, "CREATE INDEX page_indexed_g ON page_indexed (g)")
		pageExec(t, s, "CREATE VIEW page_view AS SELECT id, g, pad FROM page_plain")
		t.Cleanup(func() { s.Exec(ctx, "DROP VIEW page_view", 0) })
		view := pageRef(t, s, "page_view")
		g := "g"
		if e.name == "oracle" {
			g = "G"
		}
		up, down := []db.Sort{{Column: g}}, []db.Sort{{Column: g, Desc: true}}
		where := func(op, v string) db.FilterSet {
			return db.FilterSet{Filters: []db.Filter{{Column: g, Op: op, Value: v, Enabled: true}}}
		}
		for _, c := range []struct {
			what string
			q    db.RowQuery
			want int
		}{
			{"plain", db.RowQuery{ObjRef: plain}, n},
			{"plain, sorted", db.RowQuery{ObjRef: plain, Sort: up}, n},
			{"plain, filtered", db.RowQuery{ObjRef: plain, Filters: where("<", "5")}, n / 2},
			{"indexed", db.RowQuery{ObjRef: indexed}, n},
			{"indexed, sorted", db.RowQuery{ObjRef: indexed, Sort: up}, n},
			{"indexed, sorted down", db.RowQuery{ObjRef: indexed, Sort: down}, n},
			{"indexed, filtered", db.RowQuery{ObjRef: indexed, Filters: where("<", "5")}, n / 2},
			{"indexed, filtered to one", db.RowQuery{ObjRef: indexed, Filters: where("=", "3")}, n / 10},
			{"view", db.RowQuery{ObjRef: view}, n},
			{"view, sorted", db.RowQuery{ObjRef: view, Sort: up}, n},
		} {
			seen, got, loose := map[string]bool{}, 0, false
			var first, last time.Duration
			for page := 0; got < c.want; page++ {
				q := c.q
				q.Offset, q.Limit = got, n/40
				if page == 0 {
					q.Limit = 100
				}
				stop, cancel := context.WithCancel(ctx)
				ended := make(chan struct{})
				go func() { // somebody else is in the middle of reading the same table
					defer close(ended)
					other.Exec(stop, "SELECT COUNT(*), MAX(pad) FROM "+c.q.Name, 0)
				}()
				time.Sleep(time.Duration(page%7) * time.Millisecond)
				start := time.Now()
				res, err := s.Rows(ctx, q)
				last = time.Since(start)
				cancel()
				<-ended
				if err != nil {
					t.Fatalf("%s: %v", c.what, err)
				}
				if len(res.Rows) == 0 {
					break
				}
				if page == 0 {
					first = last
				}
				loose = loose || res.Unordered
				got += len(res.Rows)
				for _, r := range res.Rows {
					seen[db.FormatValue(r[0])] = true
				}
			}
			t.Logf("%-26s %d different rows of %d, no fixed order: %-5v first page %v, last %v", c.what, len(seen), c.want, loose, first.Round(time.Millisecond), last.Round(time.Millisecond))
			if got != c.want || len(seen) != c.want && !loose {
				t.Errorf("%s: %d rows on the pages, %d different ones, want %d", c.what, got, len(seen), c.want)
			}
		}
	})
}

// TestTableExportWhileWritten exports tables while another connection changes rows, adds some and removes those again:
// each row that is there all the time is in the file once.
func TestTableExportWhileWritten(t *testing.T) {
	onPageEngines(t, func(t *testing.T, e pageEngine, open func(...string) db.Session) {
		s, writer := open(), open()
		ctx := context.Background()
		n := pageRows()
		for _, key := range []string{"", " PRIMARY KEY"} {
			ref := pageTable(t, s, e, "page_export", key)
			for _, busy := range []bool{false, true} {
				stop, ended := make(chan struct{}), make(chan int)
				go func() {
					i := 0
					for busy {
						select {
						case <-stop:
							busy = false
							continue
						default:
						}
						i++
						if e.name == "sqlite" { // a file lock has no queue: a writer that never rests can keep the reader out for longer than the five seconds it waits
							time.Sleep(time.Millisecond)
						}
						at := i * 7919 % n
						writer.Exec(ctx, fmt.Sprintf("UPDATE page_export SET pad = 'changed' WHERE id BETWEEN %d AND %d", at, at+5), 0)
						writer.Exec(ctx, fmt.Sprintf("INSERT INTO page_export VALUES (%d, 1, 'new')", -i), 0)
						if i > 20 {
							writer.Exec(ctx, fmt.Sprintf("DELETE FROM page_export WHERE id = %d", 20-i), 0)
						}
					}
					<-stop
					ended <- i
				}()
				var b bytes.Buffer
				start := time.Now()
				err := export.Table(ctx, s, ref, db.FilterSet{}, export.Options{Format: "csv", Dialect: s.Caps().Dialect}, &b, nil)
				took := time.Since(start)
				close(stop)
				rounds := <-ended
				if err != nil {
					t.Errorf("key %q, %d rounds of writes: %v", key, rounds, err)
					continue
				}
				rows, err := csv.NewReader(&b).ReadAll()
				if err != nil {
					t.Fatal(err)
				}
				seen, twice := map[string]bool{}, 0
				for _, r := range rows[1:] {
					if strings.HasPrefix(r[0], "-") { // added meanwhile
						continue
					}
					if seen[r[0]] {
						twice++
					}
					seen[r[0]] = true
				}
				t.Logf("key %q, %d rounds of writes: %d different rows of %d, %d twice, %v", key, rounds, len(seen), n, twice, took.Round(time.Millisecond))
				if len(seen) != n || twice > 0 {
					t.Errorf("key %q, %d rounds of writes: the file has %d of %d rows, %d of them twice", key, rounds, len(seen), n, twice)
				}
			}
		}
	})
}

// TestTableExportThatIsHeldUp exports a table whose reader stops for a while after the first rows, as a slow disk or a
// long table does: others can write meanwhile, the server's time limit for a statement does not end it, and a cancel or a
// server that ends the statement is an error, never a short file.
func TestTableExportThatIsHeldUp(t *testing.T) {
	onPageEngines(t, func(t *testing.T, e pageEngine, open func(...string) db.Session) {
		other := open()
		n := pageRows()
		ref := pageTable(t, other, e, "page_held", "")
		var bootstrap []string
		if e.limit != "" {
			bootstrap = []string{e.limit}
		}
		s := open(bootstrap...)
		run := func(ctx context.Context, held func()) (int, error) {
			var b bytes.Buffer
			first := true
			err := export.Table(ctx, s, ref, db.FilterSet{}, export.Options{Format: "csv", Dialect: s.Caps().Dialect}, &b, func(int64) {
				if first {
					first = false
					held()
				}
			})
			return strings.Count(b.String(), "\n") - 1, err
		}

		rows, err := run(context.Background(), func() {
			start := time.Now()
			pageExec(t, other, "UPDATE page_held SET pad = 'changed' WHERE id > "+strconv.Itoa(n-10))
			pageExec(t, other, "UPDATE page_held SET pad = 'changed' WHERE id < 10")
			if d := time.Since(start); d > 3*time.Second {
				t.Errorf("a write took %v during an export", d)
			}
			time.Sleep(1500 * time.Millisecond)
		})
		if err != nil || rows != n {
			t.Errorf("held up for longer than the time limit: %d of %d rows, %v", rows, n, err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		start := time.Now()
		if rows, err = run(ctx, cancel); !errors.Is(err, context.Canceled) || time.Since(start) > 5*time.Second {
			t.Errorf("cancelled: %d rows, %v, after %v", rows, err, time.Since(start))
		}
		if _, err := s.Rows(context.Background(), db.RowQuery{ObjRef: ref, Limit: 10}); err != nil {
			t.Errorf("the session after a cancelled export: %v", err)
		}

		pl, ok := other.(db.ProcessLister)
		if !ok || !other.Caps().ProcessList { // SQLite, Oracle
			return
		}
		killed := false
		rows, err = run(context.Background(), func() {
			ps, err := pl.Processes(context.Background())
			if err != nil {
				t.Error(err)
			}
			for _, p := range ps {
				if q := strings.ToLower(p.Query); strings.Contains(q, "page_held") && strings.Contains(q, "select") {
					killed = pl.Kill(context.Background(), p.ID) == nil || killed
				}
			}
		})
		t.Logf("the server ended the statement (%v) after %d of %d rows: %v", killed, rows, n, err)
		if killed && err == nil && rows != n {
			t.Error("a short file and no error")
		}
	})
}
