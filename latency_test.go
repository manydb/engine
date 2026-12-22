package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

// TestLatency times what a person waits for on every engine: connecting, listing objects, opening a table's first
// page and counting its rows. It needs the test containers (make up) and runs only with MANYDB_LATENCY=1:
//
//	MANYDB_LATENCY=1 go test -run TestLatency -v .
//
// It prints a table and fails an engine only when a step is slower than latencyBudget, which is set far above
// what a local container needs, so a failure means a regression (a missing index on a catalog query, a
// connection opened per call), not a slow laptop.
const latencyBudget = 3 * time.Second

func TestLatency(t *testing.T) {
	if os.Getenv("MANYDB_LATENCY") != "1" {
		t.Skip("set MANYDB_LATENCY=1")
	}
	dir := t.TempDir()
	urls := []string{
		"sqlite://" + filepath.Join(dir, "lat.db"),
		"duckdb://" + filepath.Join(dir, "lat.duckdb"),
		"postgresql://manydb:manydb@127.0.0.1:55432/manydb",
		"mysql://manydb:manydb@127.0.0.1:53306/manydb",
		"mariadb://manydb:manydb@127.0.0.1:53307/manydb",
		"cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable",
		"clickhouse://manydb:manydb@127.0.0.1:59000/manydb",
		"sqlserver://sa:Manydb_1234@127.0.0.1:51433/master",
		"oracle://manydb:manydb@127.0.0.1:51521/FREEPDB1",
		"bigquery://127.0.0.1:59050/manydb?dataset=main",
		"mongodb://manydb:manydb@127.0.0.1:57017/manydb?authSource=admin",
		"redis://:manydb@127.0.0.1:56379/0",
		"cassandra://manydb:manydb@127.0.0.1:59042/manydb",
		"dynamodb://manydb:manydb@127.0.0.1:58000/?region=us-east-1",
		"libsql://127.0.0.1:58080",
		"elasticsearch://elastic:manydb@127.0.0.1:59200",
		"influxdb://manydb:manydb@127.0.0.1:58086/manydb",
	}
	fmt.Printf("\n%-12s %9s %9s %9s %9s %9s %9s  %s\n", "engine", "connect", "reconnect", "ping", "objects", "page", "count", "table")
	for _, u := range urls {
		c, err := config.ParseURL(u)
		if err != nil {
			t.Errorf("%s: %v", u, err)
			continue
		}
		t.Run(c.Driver, func(t *testing.T) {
			d, err := db.Lookup(c.Driver)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			t0 := time.Now()
			s, err := d.Open(ctx, c, nil)
			if err != nil {
				t.Fatalf("connect: %v", err)
			}
			connect := time.Since(t0)
			defer s.Close()
			if c.Driver == config.SQLite || c.Driver == config.DuckDB { // an empty file has nothing to page through
				for _, q := range []string{"CREATE TABLE lat (id INTEGER PRIMARY KEY, name VARCHAR, n INTEGER)", "INSERT INTO lat SELECT i, 'row ' || i, i % 97 FROM " + seq(c.Driver)} {
					if _, err := s.Exec(ctx, q, 0); err != nil {
						t.Fatalf("seed: %v", err)
					}
				}
			}
			reconnect := med(3, func() error {
				s2, err := d.Open(ctx, c, nil)
				if err != nil {
					return err
				}
				return s2.Close()
			}, t)
			ping := med(15, func() error { return s.Ping(ctx) }, t)
			var objs []db.Object
			objects := med(5, func() error { objs, err = s.Objects(ctx, s.CurrentSchema()); return err }, t)
			page, count, name := time.Duration(0), time.Duration(0), "(no objects)"
			if len(objs) > 0 {
				ref := objs[0].ObjRef
				name = ref.Name
				q := db.RowQuery{ObjRef: ref, Limit: 300}
				page = med(5, func() error { _, err := s.Rows(ctx, q); return err }, t)
				count = med(3, func() error { _, err := s.Count(ctx, q, false); return err }, t)
			}
			fmt.Printf("%-12s %9s %9s %9s %9s %9s %9s  %s\n", c.Driver, ms(connect), ms(reconnect), ms(ping), ms(objects), ms(page), ms(count), name)
			for step, v := range map[string]time.Duration{"reconnect": reconnect, "ping": ping, "objects": objects, "first page": page, "count": count} {
				if v > latencyBudget {
					t.Errorf("%s took %s, over the %s budget", step, v.Round(time.Millisecond), latencyBudget)
				}
			}
		})
	}
}

func seq(driver string) string {
	if driver == config.DuckDB {
		return "range(1, 20001) t(i)"
	}
	return "(WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 20000) SELECT i FROM c)"
}

// med runs f n times and returns the median time; an error fails the test and counts as zero.
func med(n int, f func() error, t *testing.T) time.Duration {
	t.Helper()
	ds := make([]time.Duration, 0, n)
	for i := 0; i < n; i++ {
		t0 := time.Now()
		if err := f(); err != nil {
			t.Errorf("%v", err)
			return 0
		}
		ds = append(ds, time.Since(t0))
	}
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	return ds[len(ds)/2]
}

func ms(d time.Duration) string {
	if d == 0 {
		return "-"
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(d.Microseconds())/1000), ".0") + "ms"
}
