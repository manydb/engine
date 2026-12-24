package export

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"

	"manydb/internal/db"
)

// readBack returns the column names and rows of a Parquet file as Go values (nil for NULL).
func readBack(t *testing.T, raw []byte) ([]string, [][]any) {
	t.Helper()
	f, err := parquet.OpenFile(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatalf("not a Parquet file: %v", err)
	}
	var names []string
	for _, fld := range f.Schema().Fields() {
		names = append(names, fld.Name())
	}
	rd := parquet.NewReader(f)
	defer rd.Close()
	var out [][]any
	buf := make([]parquet.Row, 64)
	for {
		n, err := rd.ReadRows(buf)
		for _, r := range buf[:n] {
			row := make([]any, len(names))
			for _, v := range r {
				if v.IsNull() {
					continue
				}
				switch v.Kind() {
				case parquet.Int64:
					row[v.Column()] = v.Int64()
				case parquet.Double:
					row[v.Column()] = v.Double()
				case parquet.Boolean:
					row[v.Column()] = v.Boolean()
				default:
					row[v.Column()] = string(v.Bytes())
				}
			}
			out = append(out, row)
		}
		if n == 0 || err != nil {
			return names, out
		}
	}
}

func TestParquetTypesOrderAndNulls(t *testing.T) {
	ts := time.Date(2024, 2, 29, 23, 59, 58, 123456000, time.UTC)
	res := &db.Result{Columns: []db.ResultColumn{{Name: "zeta"}, {Name: "id"}, {Name: "ratio"}, {Name: "ok"}, {Name: "at"}, {Name: "blob"}, {Name: "mixed"}, {Name: "empty"}, {Name: "wide"}},
		Rows: [][]any{
			{"é 漢 \x00 'q'", int64(-9223372036854775808), 1.5, true, ts, []byte{0, 255, 10}, int64(1), nil, int64(1)},
			{nil, nil, nil, nil, nil, nil, nil, nil, nil},
			{"", int64(9223372036854775807), 2.0, false, ts.Add(time.Microsecond), []byte{}, "two", nil, 2.5},
		}}
	var b bytes.Buffer
	if err := Write(&b, res, Options{Format: "parquet"}); err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(b.Bytes(), []byte("PAR1")) || !bytes.HasSuffix(b.Bytes(), []byte("PAR1")) {
		t.Fatal("no Parquet magic")
	}
	names, rows := readBack(t, b.Bytes())
	if strings.Join(names, ",") != "zeta,id,ratio,ok,at,blob,mixed,empty,wide" {
		t.Errorf("columns keep the order of the result, not the alphabet: %v", names)
	}
	if len(rows) != 3 {
		t.Fatalf("%d rows", len(rows))
	}
	r := rows[0]
	if r[0] != "é 漢 \x00 'q'" || r[1] != int64(-9223372036854775808) || r[2] != 1.5 || r[3] != true || r[4] != ts.UnixMicro() || r[5] != "\x00\xff\n" || r[6] != "1" || r[7] != nil || r[8] != 1.0 {
		t.Errorf("row 0 %#v", r)
	}
	for i, v := range rows[1] {
		if v != nil {
			t.Errorf("NULL in column %d read back as %#v", i, v)
		}
	}
	if rows[2][0] != "" || rows[2][5] != "" || rows[2][6] != "two" || rows[2][8] != 2.5 || rows[2][1] != int64(9223372036854775807) {
		t.Errorf("an empty string is not NULL; mixed types become text; int and float meet as double: %#v", rows[2])
	}
}

func TestParquetEmptyAndSelection(t *testing.T) {
	var b bytes.Buffer
	if err := Write(&b, &db.Result{Columns: []db.ResultColumn{{Name: "a"}, {Name: "b"}}}, Options{Format: "parquet"}); err != nil {
		t.Fatal(err)
	}
	names, rows := readBack(t, b.Bytes())
	if len(names) != 2 || len(rows) != 0 {
		t.Errorf("an empty result is still a file with its columns: %v %v", names, rows)
	}
	b.Reset()
	res := &db.Result{Columns: []db.ResultColumn{{Name: "a"}, {Name: "b"}, {Name: "c"}}, Rows: [][]any{{int64(1), "x", true}}}
	if err := Write(&b, res, Options{Format: "parquet", Columns: []string{"c", "a"}, Gzip: true}); err != nil {
		t.Fatal(err)
	}
	names, rows = readBack(t, b.Bytes()) // gzip is ignored: the bytes are a Parquet file, not a gzip stream
	if strings.Join(names, ",") != "c,a" || rows[0][0] != true || rows[0][1] != int64(1) {
		t.Errorf("selected columns: %v %v", names, rows)
	}
	if Ext(Options{Format: "parquet", Gzip: true}) != "parquet" || !Binary("parquet") || !Binary("xlsx") || Binary("csv") {
		t.Error("parquet takes no .gz")
	}
	if err := Write(&bytes.Buffer{}, &db.Result{Columns: []db.ResultColumn{{Name: "a"}, {Name: "a"}}, Rows: [][]any{{1, 2}}}, Options{Format: "parquet"}); err == nil || !strings.Contains(err.Error(), "alias") {
		t.Errorf("duplicate column names: %v", err)
	}
	if err := Write(&bytes.Buffer{}, res, Options{Format: "parquet", Columns: []string{"nope"}}); err == nil {
		t.Error("an unknown column was exported")
	}
}

// kindsOf are the logical types of a file's columns, or the physical one where there is none.
func kindsOf(t *testing.T, raw []byte) (out []string) {
	t.Helper()
	f, err := parquet.OpenFile(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	for _, fld := range f.Schema().Fields() {
		if lt := fld.Type().LogicalType(); lt != nil {
			out = append(out, lt.String())
		} else {
			out = append(out, fld.Type().Kind().String())
		}
	}
	return out
}

// The rows after the first ones go through a temporary file, and each of them can still decide a column's type.
func TestParquetTypesFromAllRows(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2024, 1, 2, 3, 4, 5, 6000, time.FixedZone("", 5*3600))
	cols := []db.ResultColumn{{Name: "n", Type: "int4"}, {Name: "late", Type: "int4"}, {Name: "amount", Type: "numeric"}, {Name: "nan", Type: "numeric"}, {Name: "day", Type: "date"}, {Name: "ts", Type: "timestamp"}, {Name: "tz", Type: "timestamptz"}, {Name: "odd", Type: "date"}, {Name: "raw", Type: "bytea"}, {Name: "mixed"}}
	write := func(n int, last []any) []byte {
		t.Helper()
		f, err := os.Create(filepath.Join(dir, "out"))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		s, err := open(f, Options{Format: "parquet", Dialect: "postgres"})
		if err != nil {
			t.Fatal(err)
		}
		defer s.abort()
		for p := 0; p < n; p += 1000 {
			r := &db.Result{Columns: cols}
			for i := range 1000 {
				r.Rows = append(r.Rows, []any{int64(p + i), nil, "1.5", "2", db.Day(at), at, at, db.Day(at), []byte{0, 255}, int64(1)})
			}
			if err := s.add(r); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.add(&db.Result{Columns: cols, Rows: [][]any{last}}); err != nil {
			t.Fatal(err)
		}
		if err := s.finish(); err != nil {
			t.Fatal(err)
		}
		if left, _ := os.ReadDir(dir); len(left) != 1 {
			t.Errorf("the temporary file stays: %v", left)
		}
		raw, _ := os.ReadFile(f.Name())
		return raw
	}
	last := []any{int64(12000), int64(7), "-12.345", "NaN", nil, nil, nil, "infinity", nil, "two"}
	for _, n := range []int{1000, 12000} {
		raw := write(n, last)
		want := "INT(64,true)|INT(64,true)|DECIMAL(38,3)|STRING|DATE|TIMESTAMP(isAdjustedToUTC=false,unit=MICROS)|TIMESTAMP(isAdjustedToUTC=true,unit=MICROS)|STRING|BYTE_ARRAY|STRING"
		if got := strings.Join(kindsOf(t, raw), "|"); got != want {
			t.Errorf("%d rows\n got %s\nwant %s", n, got, want)
		}
		_, rows := readBack(t, raw)
		if len(rows) != n+1 {
			t.Fatalf("%d rows of %d", len(rows), n+1)
		}
		wall := time.Date(2024, 1, 2, 3, 4, 5, 6000, time.UTC)
		for _, k := range []int{0, n - 1} {
			r := rows[k]
			if r[0] != int64(k) || r[1] != nil || r[3] != "2" || r[5] != wall.UnixMicro() || r[6] != at.UnixMicro() || r[7] != "2024-01-02" || r[8] != "\x00\xff" || r[9] != "1" {
				t.Errorf("row %d %#v", k, r)
			}
		}
		if r := rows[n]; r[1] != int64(7) || r[3] != "NaN" || r[7] != "infinity" || r[9] != "two" || r[4] != nil {
			t.Errorf("last row %#v", r)
		}
	}
}

func TestParquetWant(t *testing.T) {
	for _, c := range []struct {
		dialect, typ string
		kind         pqKind
		prec, scale  int
	}{
		{"postgres", "numeric(10,2)", pqDecimal, 10, 2}, {"postgres", "numeric(5,-2)", pqDecimal, 0, 0}, {"postgres", "numeric(50,2)", pqDecimal, 0, 0}, {"postgres", "numeric(10,2)[]", pqUnknown, 0, 0}, {"postgres", "_numeric", pqUnknown, 0, 0},
		{"mysql", "decimal(20,0) unsigned zerofill", pqDecimal, 20, 0}, {"oracle", "NUMBER(*,0)", pqDecimal, 0, 0}, {"oracle", "NUMBER(5)", pqDecimal, 5, 0}, {"clickhouse", "Nullable(Decimal(38, 5))", pqDecimal, 38, 5},
		{"postgres", "timestamp(3) without time zone", pqStamp, 0, 0}, {"postgres", "timestamp(3) with time zone", pqInstant, 0, 0}, {"postgres", "time(3) with time zone", pqUnknown, 0, 0}, {"oracle", "TIMESTAMP(6) WITH LOCAL TIME ZONE", pqInstant, 0, 0},
		{"mysql", "timestamp", pqStamp, 0, 0}, {"bigquery", "TIMESTAMP", pqInstant, 0, 0}, {"bigquery", "DATETIME", pqStamp, 0, 0}, {"cql", "timestamp", pqInstant, 0, 0}, {"clickhouse", "LowCardinality(Nullable(DateTime('Asia/Tokyo')))", pqInstant, 0, 0},
		{"oracle", "DATE", pqStamp, 0, 0}, {"mongo", "date", pqInstant, 0, 0}, {"sqlite", "DATE", pqDate, 0, 0}, {"duckdb", "DECIMAL(4,1)[]", pqJSON, 0, 0}, {"duckdb", "STRUCT(a DECIMAL(4,1))", pqJSON, 0, 0}, {"clickhouse", "Array(DateTime)", pqJSON, 0, 0},
		{"postgres", "text", pqUnknown, 0, 0}, {"sqlite", "", pqUnknown, 0, 0},
	} {
		if k, p, s := pqWant(c.dialect, c.typ); k != c.kind || p != c.prec || s != c.scale {
			t.Errorf("%s %s: %d %d %d, want %d %d %d", c.dialect, c.typ, k, p, s, c.kind, c.prec, c.scale)
		}
	}
}

// What does not fit the type of its column makes it text; nothing is rounded or lost.
func TestParquetOddValues(t *testing.T) {
	day := func(y int) time.Time { return db.Day(time.Date(y, 1, 1, 0, 0, 0, 0, time.UTC)) }
	at := time.Date(2024, 1, 2, 3, 4, 5, 123456789, time.UTC)
	for _, c := range []struct {
		typ  string
		vals []any
		kind string
		want []any
	}{
		{"numeric(5,2)", []any{"-1.50", "0.005"}, "STRING", []any{"-1.50", "0.005"}},
		{"numeric(5,2)", []any{"-999.99", "2.500"}, "DECIMAL(5,2)", nil},
		{"numeric", []any{strings.Repeat("9", 38), "0.1"}, "STRING", []any{strings.Repeat("9", 38), "0.1"}},
		{"numeric", []any{int64(1), int64(2)}, "INT(64,true)", []any{int64(1), int64(2)}},
		{"decimal(10,2)", []any{1.25, int64(2)}, "DOUBLE", []any{1.25, 2.0}},
		{"decimal(10,2)", []any{"•••", "1"}, "STRING", []any{"•••", "1"}},
		{"date", []any{day(2024), "0000-00-00"}, "STRING", []any{"2024-01-01", "0000-00-00"}},
		{"date", []any{day(-43)}, "STRING", []any{"-0043-01-01"}},
		{"date", []any{day(2024), at}, "TIMESTAMP(isAdjustedToUTC=false,unit=NANOS)", []any{day(2024).UnixNano(), at.UnixNano()}},
		{"timestamp", []any{at, time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)}, "STRING", []any{"2024-01-02 03:04:05.123456789", "0001-01-01 00:00:00"}},
		{"timestamp", []any{time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)}, "TIMESTAMP(isAdjustedToUTC=false,unit=MICROS)", nil},
		{"time", []any{"24:00:00"}, "STRING", []any{"24:00:00"}},
		{"time", []any{"-12:30:00"}, "STRING", []any{"-12:30:00"}},
		{"uuid", []any{"6F9619FF-8B86-D011-B42D-00C04FC964FF"}, "STRING", []any{"6F9619FF-8B86-D011-B42D-00C04FC964FF"}},
		{"json", []any{"{}", "none"}, "STRING", []any{"{}", "none"}},
		{"int4", []any{int64(1), uint64(1 << 63)}, "STRING", []any{"1", "9223372036854775808"}},
	} {
		res := &db.Result{Columns: []db.ResultColumn{{Name: "v", Type: c.typ}}}
		for _, v := range c.vals {
			res.Rows = append(res.Rows, []any{v})
		}
		var b bytes.Buffer
		if err := Write(&b, res, Options{Format: "parquet", Dialect: "postgres"}); err != nil {
			t.Errorf("%s %v: %v", c.typ, c.vals, err)
			continue
		}
		if got := kindsOf(t, b.Bytes())[0]; got != c.kind {
			t.Errorf("%s %v: %s, want %s", c.typ, c.vals, got, c.kind)
		}
		_, rows := readBack(t, b.Bytes())
		for i := range c.want {
			if rows[i][0] != c.want[i] {
				t.Errorf("%s: %#v, want %#v", c.typ, rows[i][0], c.want[i])
			}
		}
	}
}

func TestSpoolKeepsValues(t *testing.T) {
	s, err := newSpool(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.close()
	at := time.Date(1700, 1, 2, 3, 4, 5, 123456789, time.FixedZone("", -(3*3600+30*60)))
	vals := []any{nil, int64(math.MinInt64), uint64(math.MaxUint64), math.Inf(-1), true, false, "", "é\x00", []byte{}, []byte{0, 255}, json.Number("1e400"), at, db.Day(at), db.Null, strings.Repeat("x", 200_000), docCell{V: "5", J: `{"$numberDecimal":"5"}`, K: pqDecimal}, docCell{V: []byte{}, K: pqBytes}, int64(7)}
	for _, v := range vals {
		if err := s.put(v); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.rewind(); err != nil {
		t.Fatal(err)
	}
	r := bufio.NewReader(s.f)
	for _, want := range vals {
		got, err := get(r)
		if err != nil {
			t.Fatal(err)
		}
		if x, ok := want.(time.Time); ok {
			if g, ok := got.(spooledTime); !ok || !g.At.Equal(x) || g.At.Format(time.RFC3339Nano) != x.Format(time.RFC3339Nano) || g.Text != db.FormatValue(x) {
				t.Errorf("%v came back as %+v", x, got)
			}
			continue
		}
		if db.IsNull(want) {
			want = nil
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%#v came back as %#v", want, got)
		}
	}
	if _, err := get(r); err != io.EOF {
		t.Errorf("behind the last value: %v", err)
	}
}

// The library holds a row group in memory until it ends, and the encoder holds rows before that: both end by their
// size, not only by a number of rows, and the file holds the same rows as one that is a single group.
func TestParquetMemoryIsBounded(t *testing.T) {
	const wide = 1 << 20
	rows := make([][]any, 100)
	text := strings.Repeat("é", wide/2)
	for i := range rows {
		rows[i] = []any{int64(i), text, nil, "1.5", time.Date(2024, 1, 2, 3, 4, i%60, 0, time.UTC)}
	}
	rows[99][3] = nil
	cols := []string{"id", "body", "none", "n", "at"}
	write := func() []byte {
		var b bytes.Buffer
		e := &parquetEnc{w: &b, dialect: "postgres"}
		if err := e.head(cols, []string{"int8", "text", "text", "numeric(10,2)", "timestamp"}); err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if err := e.row(r); err != nil {
				t.Fatal(err)
			}
		}
		if e.heldLen > parquetHeldBytes+2*wide || e.sp == nil {
			t.Errorf("%d bytes of rows are kept in memory", e.heldLen)
		}
		if err := e.close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	raw := write()
	f, err := parquet.OpenFile(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatal(err)
	}
	groups := f.Metadata().RowGroups
	for i, g := range groups {
		if g.TotalByteSize > int64(parquetGroup+parquetBufBytes+2*wide) || g.NumRows == 0 {
			t.Errorf("row group %d has %d rows, %d bytes", i, g.NumRows, g.TotalByteSize)
		}
	}
	if len(groups) != 4 {
		t.Errorf("%d row groups, want 4", len(groups))
	}
	if len(raw) > 101*wide {
		t.Errorf("%d bytes for %d rows of %d", len(raw), len(rows), wide)
	}
	defer func(n int) { parquetGroup = n }(parquetGroup)
	parquetGroup = math.MaxInt
	one := write()
	names, got := readBack(t, raw)
	oneNames, want := readBack(t, one)
	if len(got) != len(rows) || !reflect.DeepEqual(names, oneNames) || !reflect.DeepEqual(got, want) || !reflect.DeepEqual(kindsOf(t, raw), kindsOf(t, one)) {
		t.Errorf("%d rows in groups differ from %d in one group", len(got), len(want))
	}
}

// #1085: nanoseconds since 1970 end on 11 April 2262. Digits below microseconds next to a later time make the column text: a
// point in time with its offset, a wall clock as it is, and the export says so.
func TestParquetNanosecondsEnd(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	last := time.Unix(0, math.MaxInt64-1) // DuckDB shows the number after it as infinity
	first, second := time.Unix(0, 1730611800000000001).In(ny), time.Unix(0, 1730615400000000001).In(ny)
	wall := func(s string) time.Time {
		at, err := time.Parse("2006-01-02 15:04:05", s)
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	const far = "Written as text, because timestamps in nanoseconds only reach from 1677 to 11 April 2262: v"
	for name, c := range map[string]struct {
		typ        string
		vals       []any
		kind, note string
		want       []any
	}{
		"last":           {"timestamptz", []any{first, last.In(ny)}, "TIMESTAMP(isAdjustedToUTC=true,unit=NANOS)", "", []any{first.UnixNano(), int64(math.MaxInt64 - 1)}},
		"last, Kolkata":  {"timestamptz", []any{last.In(time.FixedZone("IST", 19800))}, "TIMESTAMP(isAdjustedToUTC=true,unit=NANOS)", "", []any{int64(math.MaxInt64 - 1)}},
		"hour twice":     {"timestamptz", []any{first, second, last.Add(1).In(ny)}, "STRING", far, []any{"2024-11-03 05:30:00.000000001+00:00", "2024-11-03 06:30:00.000000001+00:00", "2262-04-11 23:47:16.854775807+00:00"}},
		"own offset":     {"timestamptz", []any{first, time.Date(9999, 1, 1, 0, 0, 0, 100, time.FixedZone("", 19800))}, "STRING", far, []any{"2024-11-03 05:30:00.000000001+00:00", "9999-01-01 00:00:00.0000001+05:30"}},
		"text":           {"timestamptz", []any{"2024-01-02 03:04:05.1234567 +05:30", "9999-01-01 00:00:00.0000000 +00:00"}, "STRING", far, []any{"2024-01-02 03:04:05.1234567 +05:30", "9999-01-01 00:00:00.0000000 +00:00"}},
		"before":         {"timestamptz", []any{time.Unix(0, -math.MaxInt64)}, "STRING", far, []any{"1677-09-21 00:12:43.145224193+00:00"}},
		"microseconds":   {"timestamptz", []any{first.Truncate(time.Microsecond), time.Date(9999, 12, 31, 18, 0, 0, 999999000, ny)}, "TIMESTAMP(isAdjustedToUTC=true,unit=MICROS)", "", nil},
		"clock":          {"timestamp", []any{wall("2262-04-11 23:47:16.854775806")}, "TIMESTAMP(isAdjustedToUTC=false,unit=NANOS)", "", []any{int64(math.MaxInt64 - 1)}},
		"later clock":    {"timestamp", []any{wall("2024-01-02 03:04:05"), wall("9999-12-31 23:59:59.9999999")}, "STRING", far, []any{"2024-01-02 03:04:05", "9999-12-31 23:59:59.9999999"}},
		"clock in Tokyo": {"timestamp", []any{time.Date(2262, 4, 12, 1, 0, 0, 1, time.FixedZone("JST", 32400))}, "STRING", far, []any{"2262-04-12 01:00:00.000000001"}}, // the point in time would fit
	} {
		for _, rows := range []int{0, parquetHeld} { // the second time all of it goes through the temporary file
			res := &db.Result{Columns: []db.ResultColumn{{Name: "v", Type: c.typ}}}
			for range rows {
				res.Rows = append(res.Rows, []any{nil})
			}
			for _, v := range c.vals {
				res.Rows = append(res.Rows, []any{v})
			}
			var b bytes.Buffer
			note := ""
			if err := Write(&b, res, Options{Format: "parquet", Dialect: "postgres", Note: func(s string) { note += s }}); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			if got := kindsOf(t, b.Bytes())[0]; got != c.kind || note != c.note {
				t.Errorf("%s, %d rows before: %s, note %q; want %s, %q", name, rows, got, note, c.kind, c.note)
			}
			_, got := readBack(t, b.Bytes())
			for i := range c.want {
				if got[rows+i][0] != c.want[i] {
					t.Errorf("%s, %d rows before: %#v, want %#v", name, rows, got[rows+i][0], c.want[i])
				}
			}
		}
	}
	note := ""
	res := &db.Result{Columns: []db.ResultColumn{{Name: "b"}, {Name: "v", Type: "timestamp"}}, Rows: [][]any{{"a", wall("2300-01-01 00:00:00.000000001")}, {[]byte{1}, nil}}}
	if err := Write(io.Discard, res, Options{Format: "parquet", Note: func(s string) { note = s }}); err != nil { // the callers keep the last note
		t.Fatal(err)
	}
	if !strings.HasPrefix(note, "Written as binary") || !strings.HasSuffix(note, ": b. "+far) {
		t.Errorf("note %q", note)
	}
}
