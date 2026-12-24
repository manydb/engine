package importer

import (
	"bytes"
	"context"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"

	"manydb/internal/db"
	"manydb/internal/export"
)

func all(t *testing.T, r io.Reader) ([]string, [][]any) {
	t.Helper()
	cols, next, err := open(r, Options{Source: "parquet"})
	if err != nil {
		t.Fatal(err)
	}
	var rows [][]any
	for {
		r, err := next()
		if err == io.EOF {
			return cols, rows
		}
		if err != nil {
			t.Fatal(err)
		}
		rows = append(rows, r)
	}
}

func TestParquetRoundTripWithExport(t *testing.T) {
	ts := time.Date(2024, 2, 29, 23, 59, 58, 120000000, time.UTC)
	res := &db.Result{Columns: []db.ResultColumn{{Name: "id"}, {Name: "name"}, {Name: "f"}, {Name: "ok"}, {Name: "at"}, {Name: "raw"}},
		Rows: [][]any{{int64(1), "é 'q' 漢", 1.5, true, ts, []byte{0, 255}}, {nil, nil, nil, nil, nil, nil}, {int64(-3), "", 0.0, false, time.Unix(0, 0).UTC(), []byte{}}}}
	var b bytes.Buffer
	if err := export.Write(&b, res, export.Options{Format: "parquet"}); err != nil {
		t.Fatal(err)
	}
	cols, rows := all(t, bytes.NewReader(b.Bytes())) // not an *os.File: goes through the spool
	if !reflect.DeepEqual(cols, []string{"id", "name", "f", "ok", "at", "raw"}) || len(rows) != 3 {
		t.Fatalf("%v %d", cols, len(rows))
	}
	want := []any{int64(1), "é 'q' 漢", 1.5, true, "2024-02-29 23:59:58.12", []byte{0, 255}}
	if !reflect.DeepEqual(rows[0], want) {
		t.Errorf("row 0\n got %#v\nwant %#v", rows[0], want)
	}
	if !reflect.DeepEqual(rows[1], make([]any, 6)) {
		t.Errorf("NULLs %#v", rows[1])
	}
	if rows[2][1] != "" || rows[2][4] != "1970-01-01 00:00:00" || !reflect.DeepEqual(rows[2][5], []byte{}) {
		t.Errorf("empty string, epoch and empty bytes: %#v", rows[2])
	}
	// the preview shows the same rows as text
	pc, pr, err := Preview(bytes.NewReader(b.Bytes()), Options{Source: "parquet", Encoding: "utf-16le"}, 2)
	if err != nil || len(pc) != 6 || len(pr) != 2 || pr[0][1] != "é 'q' 漢" || pr[0][0] != "1" {
		t.Errorf("preview (a text encoding is not applied to a binary file): %v %v %v", pc, pr, err)
	}
}

func TestParquetRefusals(t *testing.T) {
	for name, raw := range map[string][]byte{"empty": nil, "short": []byte("PAR1"), "text": []byte(strings.Repeat("a,b,c\n", 50)), "magic only": append(append([]byte("PAR1"), make([]byte, 64)...), []byte("PAR1")...)} {
		if _, _, err := open(bytes.NewReader(raw), Options{Source: "parquet"}); err == nil {
			t.Errorf("%s: opened", name)
		}
	}
	if _, _, err := Preview(strings.NewReader("x"), Options{Source: "parquet"}, 5); err == nil {
		t.Error("a preview of junk succeeded")
	}
}

func TestParquetScaledAndTimes(t *testing.T) {
	for _, c := range []struct {
		n     int64
		scale int
		want  string
	}{{12345, 2, "123.45"}, {-5, 2, "-0.05"}, {5, 0, "5"}, {0, 3, "0.000"}, {-100, 2, "-1.00"}} {
		if got := scaled(bigInt(c.n), c.scale); got != c.want {
			t.Errorf("scaled(%d, %d) = %s, want %s", c.n, c.scale, got, c.want)
		}
	}
	if trimTime("12:00:00.000000000") != "12:00:00" || trimTime("12:00:00.500000000") != "12:00:00.5" || trimTime("2020-01-01") != "2020-01-01" {
		t.Error("trimTime")
	}
}

// A file written by another program (DuckDB), with the types its writer uses: decimals, dates, times, unsigned
// integers, UUIDs and a nested column.
func TestParquetFromDuckDB(t *testing.T) {
	bin, err := exec.LookPath("duckdb")
	if err != nil {
		t.Skip("the duckdb command-line tool is not installed")
	}
	dir := t.TempDir()
	flat, nested := filepath.Join(dir, "flat.parquet"), filepath.Join(dir, "nested.parquet")
	sql := `COPY (SELECT * FROM (VALUES
		(1::INTEGER, 'x'::VARCHAR, 12.50::DECIMAL(10,2), DATE '2024-02-29', TIMESTAMP '2024-02-29 01:02:03.5', TIME '04:05:06', true, 18446744073709551615::UBIGINT, 1.5::DOUBLE, '\x00\xFF'::BLOB, 'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'::UUID, -123456789012345678.123456789::DECIMAL(27,9), 7::TINYINT, 2.5::FLOAT),
		(NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL)
	) t(i, s, d, dt, ts, tm, b, u, f, bl, id, big, tiny, fl)) TO '` + flat + `' (FORMAT parquet);
	COPY (SELECT 1 AS a, [1, 2] AS l) TO '` + nested + `' (FORMAT parquet);`
	cmd := exec.Command(bin, "-no-init")
	cmd.Stdin = strings.NewReader(sql)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("duckdb: %v\n%s", err, out)
	}
	f, _ := os.Open(flat)
	defer f.Close()
	cols, rows := all(t, f)
	if len(cols) != 14 || len(rows) != 2 {
		t.Fatalf("%v %d rows", cols, len(rows))
	}
	want := []any{int64(1), "x", "12.50", "2024-02-29", "2024-02-29 01:02:03.5", "04:05:06", true, "18446744073709551615", 1.5, []byte{0, 255},
		"a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11", "-123456789012345678.123456789", int64(7), 2.5}
	if !reflect.DeepEqual(rows[0], want) {
		t.Errorf("row\n got %#v\nwant %#v", rows[0], want)
	}
	if !reflect.DeepEqual(rows[1], make([]any, 14)) {
		t.Errorf("NULL row %#v", rows[1])
	}
	nf, _ := os.Open(nested)
	defer nf.Close()
	if _, _, err := open(nf, Options{Source: "parquet"}); err == nil || !strings.Contains(err.Error(), "nested") {
		t.Errorf("a nested column: %v", err)
	}
}

// recorder is the part of a session Run needs: it collects what is applied.
type recorder struct {
	db.Session
	stmts []db.Statement
}

func (r *recorder) Caps() db.Capabilities {
	return db.Capabilities{Dialect: "postgres", Transactions: true}
}
func (r *recorder) CurrentSchema() string { return "" }
func (r *recorder) Columns(context.Context, db.ObjRef) ([]db.Column, error) {
	return []db.Column{{Name: "id", Type: "bigint"}, {Name: "name", Type: "text"}, {Name: "raw", Type: "bytea"}}, nil
}
func (r *recorder) Plan(c []db.Change) ([]db.Statement, error) { return db.PlanSQL(db.PG, c) }
func (r *recorder) Apply(_ context.Context, st []db.Statement) error {
	r.stmts = append(r.stmts, st...)
	return nil
}

func TestParquetRunInsertsTypedValues(t *testing.T) {
	res := &db.Result{Columns: []db.ResultColumn{{Name: "id"}, {Name: "name"}, {Name: "raw"}},
		Rows: [][]any{{int64(1), "Ann", []byte{1, 2}}, {int64(2), nil, nil}, {int64(3), "", []byte{}}}}
	var b bytes.Buffer
	export.Write(&b, res, export.Options{Format: "parquet"})
	rec := &recorder{}
	err := Run(context.Background(), rec, bytes.NewReader(b.Bytes()), Options{Source: "parquet", Table: db.ObjRef{Name: "people"}, EmptyIsNull: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.stmts) != 3 {
		t.Fatalf("%d statements", len(rec.stmts))
	}
	if !reflect.DeepEqual(rec.stmts[0].Args, []any{"1", "Ann", []byte{1, 2}}) {
		t.Errorf("binary stays bytes: %#v", rec.stmts[0].Args)
	}
	if len(rec.stmts[2].Args) != 2 || !reflect.DeepEqual(rec.stmts[2].Args[1], []byte{}) { // a nil slice goes in as NULL
		t.Errorf("empty bytes: %#v", rec.stmts[2].Args)
	}
	if !strings.Contains(rec.stmts[1].Text, "NULL, NULL") || !strings.Contains(rec.stmts[2].Text, "NULL") {
		t.Errorf("NULLs and empty-as-NULL: %q / %q", rec.stmts[1].Text, rec.stmts[2].Text)
	}
}

func bigInt(n int64) *big.Int { return big.NewInt(n) }

func TestParquetTimestampUnitsAndZones(t *testing.T) {
	at := time.Date(2024, 1, 2, 3, 4, 5, 123000000, time.UTC)
	for unit, n := range map[string]int64{"MILLIS": at.UnixMilli(), "MICROS": at.UnixMicro(), "NANOS": at.UnixNano()} {
		c := pqCol{kind: parquet.Int64, logical: strings.ToUpper("TIMESTAMP(isAdjustedToUTC=false,unit=" + unit + ")")}
		if got := c.value(parquet.Int64Value(n)); got != "2024-01-02 03:04:05.123" {
			t.Errorf("%s: %v", unit, got)
		}
		c.logical = strings.ToUpper("TIMESTAMP(isAdjustedToUTC=true,unit=" + unit + ")")
		if got, ok := c.value(parquet.Int64Value(n)).(instant); !ok || !time.Time(got).Equal(at) {
			t.Errorf("%s: %v", unit, got)
		}
	}
	for _, c := range [][3]string{
		{"postgres", "timestamp with time zone", "2024-01-02 03:04:05.123+00:00"}, {"postgres", "timestamp without time zone", "2024-01-02 03:04:05.123"}, {"postgres", "text", "2024-01-02 03:04:05.123+00:00"},
		{"mysql", "datetime(6)", "2024-01-02 03:04:05.123"}, {"oracle", "TIMESTAMP(6) WITH TIME ZONE", "2024-01-02 03:04:05.123000000 +00:00"}, {"mssql", "datetimeoffset", "2024-01-02 03:04:05.123+00:00"},
		{"clickhouse", "Nullable(DateTime64(3, 'Asia/Tokyo'))", "1704164645.123"}, {"clickhouse", "DateTime64(3)", "1704164645.123"}, {"bigquery", "TIMESTAMP", "2024-01-02 03:04:05.123+00:00"}, {"bigquery", "DATETIME", "2024-01-02 03:04:05.123"},
	} {
		if got := fit(cell(instant(at), Options{}), c[1], c[0], Options{Source: "parquet"}); got != c[2] {
			t.Errorf("%s %s: %v, want %s", c[0], c[1], got, c[2])
		}
	}
}

func TestInstantForClickHouse(t *testing.T) {
	for _, c := range []struct {
		at, typ string
		want    any
	}{
		{"1970-01-01T00:00:00Z", "DateTime", "0000000000"}, {"1970-01-01T00:00:01Z", "DateTime('Asia/Tokyo')", "0000000001"}, {"1970-01-01T02:46:39Z", "Nullable(DateTime)", "0000009999"},
		{"2106-02-07T06:28:15Z", "DateTime", "4294967295"}, {"1970-01-01T00:00:00.5Z", "DateTime64(3)", "0000000000.5"}, {"2299-12-31T23:59:59Z", "DateTime64(3)", "10413791999.0"},
		{"1969-12-31T23:59:59.5Z", "DateTime64(3)", db.Expr("fromUnixTimestamp64Nano(toInt64(-500000000))")}, {"1899-12-31T23:59:59.5Z", "DateTime64(6)", "1899-12-31 23:59:59.5"},
	} {
		at, err := time.Parse(time.RFC3339, c.at)
		if err != nil {
			t.Fatal(err)
		}
		if got := instant(at).forColumn(c.typ, "clickhouse"); got != c.want {
			t.Errorf("%s in %s: %v, want %v", c.at, c.typ, got, c.want)
		}
	}
	for _, c := range [][2]string{{"1969-12-31T23:59:59Z", "DateTime"}, {"2106-02-07T06:28:16Z", "DateTime"}, {"1899-12-31T23:59:59Z", "DateTime64(3)"}, {"2300-01-01T00:00:00Z", "DateTime64(3)"}, {"2262-04-11T23:47:17Z", "DateTime64(9)"}} {
		at, _ := time.Parse(time.RFC3339, c[0])
		zone := func() *time.Location { return time.FixedZone("west", -5*3600) } // where the clock of 1969 is one of 1970
		if v := instant(at).forColumn(c[1], "clickhouse"); db.ClickHouseHolds(c[1], v, zone) == "" {
			t.Errorf("%s in %s goes in as %v", c[0], c[1], v)
		}
	}
}
