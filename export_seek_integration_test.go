package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"webtuidb/internal/config"
	"webtuidb/internal/db"
	"webtuidb/internal/export"
)

type rowSpy struct {
	db.Session
	seek, offset int
}

func (s *rowSpy) Rows(ctx context.Context, q db.RowQuery) (*db.Result, error) {
	if q.Seek != nil {
		s.seek++
	} else if q.Offset > 0 {
		s.offset++
	}
	return s.Session.Rows(ctx, q)
}

// TestExportWalksByKeyOnEveryEngine exports a 2,500-row table (three pages) from each SQL engine and checks
// every row comes out once, in key order, whichever way the engine was paged.
func TestExportWalksByKeyOnEveryEngine(t *testing.T) {
	if os.Getenv("WEBTUIDB_INTEGRATION") != "1" {
		t.Skip("set WEBTUIDB_INTEGRATION=1")
	}
	const n = 2500
	engines := []struct{ url, create, fill string }{
		{"postgresql://webtuidb:webtuidb@127.0.0.1:55432/webtuidb", "CREATE TABLE seek_t (id INT PRIMARY KEY, v TEXT)", "INSERT INTO seek_t SELECT i * 2 - 1000, 'v' || i FROM generate_series(1, 2500) i"},
		{"cockroachdb://webtuidb@127.0.0.1:56257/webtuidb?sslmode=disable", "CREATE TABLE seek_t (id INT PRIMARY KEY, v TEXT)", "INSERT INTO seek_t SELECT i * 2 - 1000, 'v' || i::text FROM generate_series(1, 2500) i"},
		{"mysql://webtuidb:webtuidb@127.0.0.1:53306/webtuidb", "CREATE TABLE seek_t (id INT PRIMARY KEY, v VARCHAR(20))", "INSERT INTO seek_t WITH RECURSIVE d(n) AS (SELECT 0 UNION ALL SELECT n + 1 FROM d WHERE n < 49) SELECT i * 2 - 1000, CONCAT('v', i) FROM (SELECT a.n * 50 + b.n + 1 AS i FROM d a CROSS JOIN d b) x"},
		{"mariadb://webtuidb:webtuidb@127.0.0.1:53307/webtuidb", "CREATE TABLE seek_t (id INT PRIMARY KEY, v VARCHAR(20))", "INSERT INTO seek_t SELECT CAST(seq AS SIGNED) * 2 - 1000, CONCAT('v', seq) FROM seq_1_to_2500"},
		{"clickhouse://webtuidb:webtuidb@127.0.0.1:59000/webtuidb", "CREATE TABLE seek_t (id Int64, v String) ENGINE = MergeTree ORDER BY id PRIMARY KEY id", "INSERT INTO seek_t SELECT number * 2 - 998, concat('v', toString(number + 1)) FROM numbers(2500)"},
		{"sqlserver://sa:Webtuidb_1234@127.0.0.1:51433/master", "CREATE TABLE seek_t (id INT PRIMARY KEY, v VARCHAR(20))", "WITH c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 2500) INSERT INTO seek_t SELECT i * 2 - 1000, CONCAT('v', i) FROM c OPTION (MAXRECURSION 0)"},
		{"oracle://webtuidb:webtuidb@127.0.0.1:51521/FREEPDB1", "CREATE TABLE seek_t (id NUMBER(10) PRIMARY KEY, v VARCHAR2(20))", "INSERT INTO seek_t SELECT LEVEL * 2 - 1000, 'v' || LEVEL FROM dual CONNECT BY LEVEL <= 2500"},
	}
	for _, e := range engines {
		c, err := config.ParseURL(e.url)
		if err != nil {
			t.Fatal(err)
		}
		t.Run(c.Driver, func(t *testing.T) {
			d, err := db.Lookup(c.Driver)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			s, err := d.Open(ctx, c, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			s.Exec(ctx, "DROP TABLE seek_t", 0) // left by a run that was interrupted
			for _, q := range []string{e.create, e.fill} {
				if _, err := s.Exec(ctx, q, 0); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			defer s.Exec(context.Background(), "DROP TABLE seek_t", 0)
			objs, err := s.Objects(ctx, s.CurrentSchema())
			if err != nil {
				t.Fatal(err)
			}
			var ref db.ObjRef
			for _, o := range objs {
				if strings.EqualFold(o.Name, "seek_t") {
					ref = o.ObjRef
				}
			}
			if ref.Name == "" {
				t.Fatal("seek_t is not in the object list")
			}
			spy := &rowSpy{Session: s}
			var b bytes.Buffer
			if err := export.Table(ctx, spy, ref, db.FilterSet{}, export.Options{Format: "csv", Dialect: s.Caps().Dialect}, &b, nil); err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(b.String()), "\n")[1:]
			if len(lines) != n {
				t.Fatalf("%d rows, want %d (by key: %d pages, by offset: %d)", len(lines), n, spy.seek, spy.offset)
			}
			for i, l := range lines {
				if want := fmt.Sprintf("%d,v%d", (i+1)*2-1000, i+1); l != want {
					t.Fatalf("row %d is %q, want %q", i, l, want)
				}
			}
			t.Logf("%s: later pages by key %d, by offset %d", c.Driver, spy.seek, spy.offset)
		})
	}
}
