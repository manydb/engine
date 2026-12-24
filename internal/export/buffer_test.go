package export

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
)

// countWriter counts the Write calls that reach the file an export writes to.
type countWriter struct {
	calls int
	bytes int64
	w     io.Writer
}

func (c *countWriter) Write(p []byte) (int, error) {
	c.calls++
	c.bytes += int64(len(p))
	return c.w.Write(p)
}

func manyRows(n int) *db.Result {
	res := &db.Result{Columns: []db.ResultColumn{{Name: "id"}, {Name: "name"}, {Name: "email"}, {Name: "amount"}, {Name: "ok"}, {Name: "note"}}}
	for i := 0; i < n; i++ {
		res.Rows = append(res.Rows, []any{int64(i), fmt.Sprintf("name %d", i), fmt.Sprintf("user%d@example.com", i), float64(i) / 7, i%2 == 0, nil})
	}
	return res
}

// A row is not a write call on the file: the encoders write through a buffer.
func TestExportWritesThroughABuffer(t *testing.T) {
	res := manyRows(10000)
	for _, f := range []Format{"csv", "json", "sql"} {
		for _, gz := range []bool{false, true} {
			w := &countWriter{w: io.Discard}
			if err := Write(w, res, Options{Format: f, Table: "t", Dialect: "postgres", Gzip: gz}); err != nil {
				t.Fatal(err)
			}
			if limit := int(w.bytes/(32<<10)) + 3; w.calls > limit {
				t.Errorf("%s gzip=%v: %d write calls for %d rows and %d bytes, want at most %d", f, gz, w.calls, len(res.Rows), w.bytes, limit)
			}
		}
	}
}

// failAfter accepts n bytes, then fails every write.
type failAfter struct{ n int }

func (f *failAfter) Write(p []byte) (int, error) {
	if f.n -= len(p); f.n < 0 {
		return 0, io.ErrShortWrite
	}
	return len(p), nil
}

// A disk that fills up still stops the export with its error, although rows now reach it a buffer at a time.
func TestExportReportsAWriteError(t *testing.T) {
	res := manyRows(20000)
	for _, f := range []Format{"csv", "json", "sql"} {
		if err := Write(&failAfter{n: 100 << 10}, res, Options{Format: f, Table: "t", Dialect: "postgres"}); err != io.ErrShortWrite {
			t.Errorf("%s: err = %v, want %v", f, err, io.ErrShortWrite)
		}
		if err := Write(&failAfter{n: 10}, manyRows(3), Options{Format: f, Table: "t", Dialect: "postgres"}); err != io.ErrShortWrite {
			t.Errorf("%s, an export smaller than the buffer: err = %v, want %v", f, err, io.ErrShortWrite)
		}
	}
}

// oldJSONRow is the row encoder as it was: a key encoded per cell and an encoder per value.
func oldJSONRow(cols []string, raw []bool, vals []any, first bool) (string, error) {
	var b strings.Builder
	if !first {
		b.WriteString(",")
	}
	b.WriteString("\n  {")
	for i, v := range vals {
		if i > 0 {
			b.WriteString(", ")
		}
		k, _ := json.Marshal(cols[i])
		b.Write(k)
		b.WriteString(": ")
		if s, ok := v.(string); ok && i < len(raw) && raw[i] {
			var c bytes.Buffer
			if json.Compact(&c, []byte(s)) == nil {
				b.Write(c.Bytes())
				continue
			}
		}
		if x, ok := v.([]byte); ok { // since engine#1089, where the column is not a binary one
			fmt.Fprintf(&b, `"\u005cx%x"`, x)
			continue
		}
		var one strings.Builder
		enc := json.NewEncoder(&one)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(jsonValue(v)); err != nil {
			return "", err
		}
		b.WriteString(strings.TrimRight(one.String(), "\n"))
	}
	b.WriteString("}")
	return b.String(), nil
}

// The JSON export writes byte for byte what it wrote before the encoder was reused across cells, but for bytes (engine#1089).
func TestJSONRowsAreUnchanged(t *testing.T) {
	cols := []db.ResultColumn{{Name: "plain"}, {Name: `na"me<&>`}, {Name: "doc", Type: "jsonb"}, {Name: "plain"}} // the second "plain" is written as plain_2
	names := distinct([]string{cols[0].Name, cols[1].Name, cols[2].Name, cols[3].Name})
	raw := []bool{false, false, true, false}
	values := []any{nil, true, false, int64(0), int64(math.MinInt64), int64(math.MaxInt64), uint64(math.MaxUint64), 0.0, -0.0, 1.5, 1e21, 1e-7, 123456789.125, math.NaN(), math.Inf(1), math.MaxFloat64,
		"", "plain", "<b>&amp;</b>", "quote\" back\\slash", "line\nbreak\ttab\r", "\u2028\u2029", "漢字 é ü", `{"a": [1, 2,   {"b": null}]}`, ` [ 1 , 2 ] `, `{"broken": `, "12", "null",
		[]byte{0, 1, 0xff}, time.Date(2024, 1, 2, 3, 4, 5, 6000, time.UTC), db.Null, db.Default, db.Empty, db.Expr("now()"), int32(7), float32(1.25), uint8(9)}
	res := &db.Result{Columns: cols}
	var want strings.Builder
	want.WriteString("[")
	for i, v := range values {
		row := []any{v, values[(i+1)%len(values)], v, values[(i+7)%len(values)]}
		res.Rows = append(res.Rows, row)
		line, err := oldJSONRow(names, raw, row, i == 0)
		if err != nil {
			t.Fatal(err)
		}
		want.WriteString(line)
	}
	want.WriteString("\n]\n")
	var got bytes.Buffer
	if err := Write(&got, res, Options{Format: "json"}); err != nil {
		t.Fatal(err)
	}
	if got.String() != want.String() {
		t.Errorf("the JSON export changed:\n got %q\nwant %q", got.String(), want.String())
	}
}

type pagedRows struct {
	db.Session
	res *db.Result
}

func (p pagedRows) Caps() db.Capabilities { return db.Capabilities{Dialect: "postgres"} }
func (p pagedRows) Columns(context.Context, db.ObjRef) ([]db.Column, error) {
	return []db.Column{{Name: "id", PK: true}}, nil
}
func (p pagedRows) Rows(_ context.Context, q db.RowQuery) (*db.Result, error) {
	from := q.Offset
	if q.Seek != nil {
		from = int(q.Seek.After) + 1
	}
	to := min(from+q.Limit, len(p.res.Rows))
	return &db.Result{Columns: p.res.Columns, Rows: p.res.Rows[min(from, to):to]}, nil
}

// One iteration exports a 100,000-row table to a file; write-calls is how often the file was written to.
func BenchmarkExportTable(b *testing.B) {
	sess := pagedRows{res: manyRows(100000)}
	for _, f := range []Format{"csv", "json", "sql"} {
		b.Run(string(f), func(b *testing.B) {
			file, err := os.Create(filepath.Join(b.TempDir(), "out"))
			if err != nil {
				b.Fatal(err)
			}
			defer file.Close()
			calls := 0
			b.ReportAllocs()
			for b.Loop() {
				if err := file.Truncate(0); err != nil {
					b.Fatal(err)
				}
				file.Seek(0, io.SeekStart)
				w := &countWriter{w: file}
				if err := Table(context.Background(), sess, db.ObjRef{Name: "t"}, db.FilterSet{}, Options{Format: f, Dialect: "postgres"}, w, nil); err != nil {
					b.Fatal(err)
				}
				b.SetBytes(w.bytes)
				calls = w.calls
			}
			b.ReportMetric(float64(calls), "write-calls/op")
		})
	}
}
