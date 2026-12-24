package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
	"manydb/internal/export"
)

func streamed(ctx context.Context, s db.Session, q db.RowQuery) (ids []uint64, pages []int, err error) {
	err = db.StreamRows(ctx, s, q, func(r *db.Result) error {
		if len(r.Columns) == 0 || r.Truncated {
			return fmt.Errorf("%d columns, cut: %v", len(r.Columns), r.Truncated)
		}
		pages = append(pages, len(r.Rows))
		for _, row := range r.Rows {
			ids = append(ids, row[0].(uint64))
		}
		return nil
	})
	return
}

func fillNumbers(t *testing.T, s db.Session, engine string, n int) db.ObjRef {
	t.Helper()
	name := tmpName()
	ctx := context.Background()
	t.Cleanup(func() { s.Exec(ctx, "DROP TABLE IF EXISTS "+name, 0) })
	for _, q := range []string{"CREATE TABLE " + name + " (id UInt64, g UInt8) ENGINE = " + engine,
		fmt.Sprintf("INSERT INTO %s SELECT number, number %% 7 FROM numbers(%d) WHERE number %% 2 = 1", name, n), fmt.Sprintf("INSERT INTO %s SELECT number, number %% 7 FROM numbers(%d) WHERE number %% 2 = 0", name, n)} {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	return db.ObjRef{Name: name, Kind: db.KindTable}
}

func TestStreamRows(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	const n = 150000 // more than one block
	want := make([]uint64, n)
	for i := range want {
		want[i] = uint64(i)
	}
	ro := readonlyUser(t, s)
	for _, engine := range []string{"MergeTree ORDER BY id", "MergeTree ORDER BY (g, id)", "MergeTree ORDER BY tuple()", "Log", "Memory"} {
		ref := fillNumbers(t, s, engine, n)
		for who, x := range map[string]db.Session{"": s, " (readonly = 1)": ro} {
			ids, pages, err := streamed(ctx, x, db.RowQuery{ObjRef: ref, Limit: 5, Offset: 5})
			if err != nil || len(pages) != n/db.StreamBatch {
				t.Fatalf("%s%s: %d batches, %v", engine, who, len(pages), err)
			}
			if engine == "MergeTree ORDER BY id" && !slices.Equal(ids, want) {
				t.Errorf("%s%s: not in the order of the key", engine, who)
			}
			if slices.Sort(ids); !slices.Equal(ids, want) {
				t.Errorf("%s%s: %d rows, or not each of them once", engine, who, len(ids))
			}
		}
		ids, _, err := streamed(ctx, s, db.RowQuery{ObjRef: ref, Columns: []string{"id"}, Sort: []db.Sort{{Column: "id", Desc: true}},
			Filters: db.FilterSet{Filters: []db.Filter{{Column: "id", Op: "<", Value: "1500", Enabled: true}}}})
		if slices.Reverse(ids); err != nil || !slices.Equal(ids, want[:1500]) {
			t.Errorf("%s, filtered and sorted: %d rows, %v", engine, len(ids), err)
		}
	}
	if ids, pages, err := streamed(ctx, s, db.RowQuery{ObjRef: fillNumbers(t, s, "MergeTree ORDER BY id", 0)}); err != nil || len(ids) != 0 || len(pages) != 1 {
		t.Errorf("an empty table: batches %v, %v", pages, err)
	}
}

// The limits of an account are for a query that gets out of hand. Where it may not lift them, the export goes by pages, which stay below.
func TestStreamRowsPastLimits(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	ref := fillNumbers(t, s, "MergeTree ORDER BY id", 30000)
	for settings, stream := range map[string]bool{
		"max_result_rows = 2000, max_execution_time = 60":                                        true,
		"max_result_rows = 2000, result_overflow_mode = 'break', max_block_size = 1000":          true,
		"max_result_rows = 2000, readonly = 1":                                                   false,
		"max_result_rows = 2000 MAX 5000 MIN 1":                                                  false,
		"max_result_rows = 2000 READONLY, result_overflow_mode = 'break', max_block_size = 1000": false,
	} {
		x := userWith(t, s, settings)
		ids, _, err := streamed(ctx, x, db.RowQuery{ObjRef: ref})
		if stream && (err != nil || len(ids) != 30000) || !stream && !errors.Is(err, db.ErrNoStream) {
			t.Errorf("%s: %d rows, %v", settings, len(ids), err)
		}
		var b strings.Builder
		if err := export.Table(ctx, x, ref, db.FilterSet{}, export.Options{Format: "csv"}, &b, nil); err != nil || strings.Count(b.String(), "\n") != 30001 {
			t.Errorf("%s: exported %d lines, %v", settings, strings.Count(b.String(), "\n"), err)
		}
	}
}

func TestStreamRowsStops(t *testing.T) {
	s := open(t)
	ref := fillNumbers(t, s, "MergeTree ORDER BY id", 100000)
	full, n := errors.New("disk full"), 0
	if err := db.StreamRows(context.Background(), s, db.RowQuery{ObjRef: ref}, func(*db.Result) error { n++; return full }); !errors.Is(err, full) || n != 1 {
		t.Errorf("%v after %d batches", err, n)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	rows := 0
	if err := db.StreamRows(ctx, s, db.RowQuery{ObjRef: ref}, func(r *db.Result) error { rows += len(r.Rows); cancel(); return nil }); !errors.Is(err, context.Canceled) || rows != db.StreamBatch {
		t.Errorf("cancelled: %v after %d rows", err, rows)
	}
	// an error of the server in the middle
	f := db.FilterSet{Filters: []db.Filter{{Column: db.RawColumn, Op: "=", Value: "throwIf(id = 90000) = 0", Enabled: true}}}
	if ids, _, err := streamed(context.Background(), s, db.RowQuery{ObjRef: ref, Filters: f}); err == nil || errors.Is(err, db.ErrNoStream) {
		t.Errorf("a read that failed: %d rows, %v", len(ids), err)
	}
	if _, _, err := streamed(context.Background(), s, db.RowQuery{ObjRef: db.ObjRef{Name: "manydb_test_none"}}); err == nil || errors.Is(err, db.ErrNoStream) {
		t.Errorf("no such table: %v", err)
	}
	if rows, err := s.(*session).rows(context.Background(), "SELECT count() FROM system.processes WHERE query LIKE '%"+ref.Name+"%' AND query NOT LIKE '%system.processes%'"); err != nil || str(rows[0][0]) != "0" {
		t.Errorf("still running: %v %v", rows, err)
	}
}

// One read writes the file that pages wrote, with a value of every type.
func TestExportOneReadLikePages(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	size := 2500
	if v, _ := strconv.Atoi(os.Getenv("MANYDB_TEST_STREAM_ROWS")); v > 0 { // for a look at the time a big table takes
		size = v
	}
	n := tmpName()
	t.Cleanup(func() { s.Exec(ctx, "DROP TABLE IF EXISTS "+n, 0) })
	for _, q := range []string{`CREATE TABLE ` + n + ` (id UInt64, i8 Int8, i64 Int64, u64 UInt64, i256 Int256, f32 Float32, f64 Float64, d Decimal(20, 6), d256 Decimal(60, 10), s String, sn Nullable(String), fs FixedString(4),
		lc LowCardinality(String), b Bool, dt Date, dt32 Date32, ts DateTime, tz DateTime('Asia/Tokyo'), ts6 DateTime64(6), u UUID, ip4 IPv4, ip6 IPv6, e Enum8('new' = 1, 'it''s' = 2), odd Enum8('a(b' = 1, 'c' = 2),
		a Array(Nullable(Int32)), m Map(String, Array(UInt8)), tu Tuple(x Int32, y String), nn Nested(k String, v Int32), p Point, agg AggregateFunction(sum, UInt64), mat UInt64 MATERIALIZED id + 1) ENGINE = MergeTree ORDER BY id`,
		`INSERT INTO ` + n + ` SELECT number, number % 200 - 100, -9223372036854775808 + number, 18446744073709551615 - number, toInt256('-57896044618658097711785492504343953926634992332820282019728792003956564819968') + number, number / 7,
		multiIf(number % 50 = 1, nan, number % 50 = 2, inf, number / 7), number / 7, toDecimal256('12345678901234567890123456789012345678.0123456789', 10), concat('=a,"b"\n', char(9), toString(number), 'é\\'), if(number % 3 = 0, NULL, toString(number)), unhex('00ff4100'),
		toString(number % 5), number % 2, toDate('1999-12-31') + number % 5000, toDate32('1905-01-01') + number, toDateTime('2024-03-31 00:59:59') + number, toDateTime(number * 3600), toDateTime64('2024-01-01 00:00:00.123456', 6) + number, toUUID('61f0c404-5cb3-11e7-907b-a6006ad3dba0'),
		toIPv4('10.0.0.1'), toIPv6('2001:db8::1'), 1 + number % 2, 1 + number % 2, [number, NULL], map('k', [1, 2], '', []), (number, 'y'), ['a', 'b'], [1, 2], (1.5, number), initializeAggregation('sumState', number) FROM numbers(` + strconv.Itoa(size) + `)`} {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	reads := func() (stmts, rows string) {
		s.Exec(ctx, "SYSTEM FLUSH LOGS", 0)
		r, err := s.(*session).rows(ctx, "SELECT count(), sum(read_rows) FROM system.query_log WHERE type = 'QueryFinish' AND event_date >= today() - 1 AND has(tables, currentDatabase() || '."+n+"') AND query_kind = 'Select'")
		if err != nil {
			t.Fatal(err)
		}
		return str(r[0][0]), str(r[0][1])
	}
	some := db.FilterSet{Filters: []db.Filter{{Column: "lc", Op: "=", Value: "3", Enabled: true}}}
	for _, c := range []struct {
		o  export.Options
		fs db.FilterSet
	}{{export.Options{Format: "csv"}, db.FilterSet{}}, {export.Options{Format: "json"}, db.FilterSet{}}, {export.Options{Format: "sql"}, db.FilterSet{}},
		{export.Options{Format: "csv", Columns: []string{"s", "agg", "id"}}, some}, {export.Options{Format: "csv", Columns: []string{"mat", "odd"}}, db.FilterSet{}}} {
		c.o.Dialect = "clickhouse"
		var files [2]string
		for i, x := range []db.Session{s, struct{ db.Session }{s}} {
			var b strings.Builder
			before, rows := reads()
			start := time.Now()
			if err := export.Table(ctx, x, db.ObjRef{Name: n, Kind: db.KindTable}, c.fs, c.o, &b, nil); err != nil {
				t.Fatal(c.o, err)
			}
			took := time.Since(start)
			after, now := reads()
			t.Logf("%s, %d columns, %s: %v, statements on the table %s -> %s, rows read %s -> %s", c.o.Format, len(c.o.Columns), []string{"one read", "pages"}[i], took, before, after, rows, now)
			files[i] = b.String()
		}
		if files[0] != files[1] || len(files[0]) < 1000 {
			t.Errorf("%v: one read writes another file than pages (%d and %d bytes)", c.o, len(files[0]), len(files[1]))
		}
	}
}
