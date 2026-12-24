package importer

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"manydb/internal/db"
	"manydb/internal/export"
)

// #1085: times around and after 11 April 2262, where a count of nanoseconds ends, come back from a Parquet file as they were,
// and DuckDB reads the same points in time from it.
func TestIntegrationFarTimesThroughParquet(t *testing.T) {
	const text, nanos, micros = "VARCHAR", "TIMESTAMPTZ_NS", "TIMESTAMP WITH TIME ZONE"
	type column struct {
		typ, file string // file: its type for DuckDB
		vals      []string
	}
	// points in time in UTC; the last hour of summer time in New York comes twice
	now := []string{"2024-11-03 05:30:00.123456789", "2024-11-03 06:30:00.123456789", "2026-12-24 12:00:00.000000001"}
	end := append([]string{"2262-04-11 23:47:16.854775807", "2262-04-11 23:47:17.854775807", "2299-12-31 23:59:59.999999999"}, now...)
	for _, c := range []struct {
		name, env, url, create, show string
		cols                         []column
	}{
		{"clickhouse", "MANYDB_TEST_URL_CLICKHOUSE", "clickhouse://manydb:manydb@127.0.0.1:59000/manydb",
			"CREATE TABLE %s (id Int64, c %s) ENGINE = MergeTree ORDER BY id",
			"toString(toUnixTimestamp64Micro(toDateTime64(c, 6))), toString(c)",
			[]column{
				{"DateTime64(9)", nanos, append([]string{"1900-01-01 00:00:00", "2262-04-11 23:47:16.854775806"}, now...)},
				{"DateTime64(9, 'America/New_York')", nanos, append([]string{"1900-01-01 05:00:00", "2262-04-11 23:47:16.854775806"}, now...)},
				{"DateTime64(9)", text, append([]string{"1900-01-01 00:00:00", "2262-04-11 23:47:16.854775807"}, now...)}, // the last one of the type is infinity for DuckDB
				{"DateTime64(9, 'America/New_York')", text, append([]string{"1900-01-01 05:00:00", "2262-04-11 23:47:16.854775807"}, now...)},
				{"DateTime64(8)", text, append([]string{"1900-01-01 00:00:00"}, end...)},
				{"DateTime64(8, 'America/New_York')", text, append([]string{"1900-01-01 05:00:00"}, end...)},
				{"DateTime64(7, 'Asia/Kolkata')", text, end},
				{"DateTime64(6)", micros, append([]string{"1900-01-01 00:00:00"}, end...)},
				{"DateTime64(3, 'America/New_York')", micros, append([]string{"1900-01-01 05:00:00"}, end...)},
			}},
		{"postgres", "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb",
			"CREATE TABLE %s (id bigint, c %s)",
			"(extract(epoch FROM c) * 1000000)::numeric(30,0)::text, c::text",
			[]column{
				{"timestamp", "TIMESTAMP", []string{"0001-01-01 00:00:00", "2024-11-03 05:30:00.123456", "2262-04-11 23:47:16.854775", "2262-04-11 23:47:17.854775", "2300-01-01 00:00:00.000001", "9999-12-31 23:59:59.999999"}},
				{"timestamptz", micros, []string{"0001-01-01 12:00:00", "2024-11-03 05:30:00.123456", "2024-11-03 06:30:00.123456", "2262-04-11 23:47:16.854775", "2262-04-11 23:47:17.854775", "2300-01-01 00:00:00.000001", "9999-12-31 23:59:59.999999"}},
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			s, driver := openURL(t, c.env, c.url)
			ctx := context.Background()
			from, to := fmt.Sprintf("pq_far_%d", rand.IntN(1e9)), fmt.Sprintf("pq_far_to_%d", rand.IntN(1e9))
			defer s.Exec(ctx, "DROP TABLE IF EXISTS "+from, 0)
			defer s.Exec(ctx, "DROP TABLE IF EXISTS "+to, 0)
			_, noDuck := exec.LookPath("duckdb")
			was := time.Local
			defer func() { time.Local = was }()
			for _, col := range c.cols {
				for _, q := range []string{"DROP TABLE IF EXISTS " + from, "DROP TABLE IF EXISTS " + to, fmt.Sprintf(c.create, from, col.typ), fmt.Sprintf(c.create, to, col.typ)} {
					query(t, s, q)
				}
				for i, v := range col.vals {
					if c.name == "clickhouse" {
						query(t, s, fmt.Sprintf("INSERT INTO %s SELECT %d, CAST(toDateTime64('%s', %d, 'UTC') AS %s)", from, i, v, int(col.typ[len("DateTime64(")]-'0'), col.typ))
					} else {
						query(t, s, fmt.Sprintf("INSERT INTO %s VALUES (%d, '%s+00')", from, i, v)) // a timestamp ignores the offset
					}
				}
				want := query(t, s, "SELECT id, "+c.show+" FROM "+from+" ORDER BY id")
				for _, zone := range []string{"UTC", "Asia/Kolkata", "America/New_York"} {
					loc, err := time.LoadLocation(zone)
					if err != nil {
						t.Fatal(err)
					}
					time.Local = loc
					name, note := filepath.Join(t.TempDir(), "t.parquet"), ""
					f, err := os.Create(name)
					if err != nil {
						t.Fatal(err)
					}
					defer f.Close()
					if err := export.Table(ctx, s, db.ObjRef{Name: from}, db.FilterSet{}, export.Options{Format: "parquet", Dialect: s.Caps().Lexer(), Note: func(n string) { note += n }}, f, nil); err != nil {
						t.Fatal(err)
					}
					if (note != "") != (col.file == text) {
						t.Errorf("%s: note %q", col.typ, note)
					}
					if noDuck == nil {
						if got := asDuckDB(t, name, "DESCRIBE SELECT c FROM FILE")[0]["column_type"]; got != col.file {
							t.Errorf("%s, machine in %s: %v in the file, want %s", col.typ, zone, got, col.file)
						}
						us, count := "epoch_us(c)", want
						switch col.file {
						case nanos:
							us, count = "epoch_ns(c)", query(t, s, "SELECT id, toString(toUnixTimestamp64Nano(c)) FROM "+from+" ORDER BY id")
						case text: // a cast to TIMESTAMPTZ would round what is below a microsecond
							us = `epoch_us(regexp_replace(c, '(\.\d{6})\d+', '\1')::TIMESTAMPTZ)`
						}
						for i, r := range asDuckDB(t, name, "SELECT "+us+"::VARCHAR AS us FROM FILE ORDER BY id") {
							if r["us"] != count.Rows[i][1] {
								t.Errorf("%s, machine in %s: DuckDB reads %v for %v", col.typ, zone, r["us"], want.Rows[i])
							}
						}
					}
					query(t, s, "TRUNCATE TABLE "+to)
					if err := Run(ctx, s, f, Options{Source: "parquet", Table: db.ObjRef{Name: to}, Driver: driver}, nil); err != nil {
						t.Errorf("%s, machine in %s: %v", col.typ, zone, err)
						continue
					}
					if got := query(t, s, "SELECT id, "+c.show+" FROM "+to+" ORDER BY id"); len(got.Rows) != len(col.vals) || fmt.Sprint(got.Rows) != fmt.Sprint(want.Rows) {
						t.Errorf("%s, machine in %s:\n%v\nwant\n%v", col.typ, zone, got.Rows, want.Rows)
					}
				}
			}
		})
	}
}
