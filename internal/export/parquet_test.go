package export

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/parquet-go/parquet-go"

	"webtuidb/internal/db"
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

func TestParquetStreamsPastTheSample(t *testing.T) {
	var b bytes.Buffer
	s, err := open(&b, Options{Format: "parquet"})
	if err != nil {
		t.Fatal(err)
	}
	cols := []db.ResultColumn{{Name: "n"}, {Name: "late"}}
	page := func(from, n int, late any) *db.Result {
		r := &db.Result{Columns: cols}
		for i := 0; i < n; i++ {
			r.Rows = append(r.Rows, []any{int64(from + i), late})
		}
		return r
	}
	for p := 0; p < 12; p++ { // 12,000 rows: past the 10,000-row sample
		if err := s.add(page(p*1000, 1000, nil)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.finish(); err != nil {
		t.Fatal(err)
	}
	_, rows := readBack(t, b.Bytes())
	if len(rows) != 12000 || rows[11999][0] != int64(11999) || rows[0][0] != int64(0) || rows[10000][0] != int64(10000) {
		t.Fatalf("%d rows", len(rows))
	}
	// a value after the sample that contradicts the column's type stops the export and names the column
	s, _ = open(&bytes.Buffer{}, Options{Format: "parquet"})
	for p := 0; p < 10; p++ {
		s.add(page(p*1000, 1000, nil))
	}
	err = s.add(&db.Result{Columns: cols, Rows: [][]any{{"text now", nil}}})
	if err == nil || !strings.Contains(err.Error(), `"n"`) || !strings.Contains(err.Error(), "CSV") {
		t.Errorf("type change after the sample: %v", err)
	}
	s.abort()
	// a column that was NULL throughout the sample is text, so anything later fits
	s, _ = open(&b, Options{Format: "parquet"})
	b.Reset()
	for p := 0; p < 10; p++ {
		s.add(page(p*1000, 1000, nil))
	}
	if err := s.add(page(10000, 1, int64(7))); err != nil {
		t.Fatalf("a late value in an all-NULL column: %v", err)
	}
	s.finish()
	if _, rows := readBack(t, b.Bytes()); rows[10000][1] != "7" {
		t.Errorf("late value %#v", rows[10000][1])
	}
}
