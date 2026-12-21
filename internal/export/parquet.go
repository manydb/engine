package export

import (
	"fmt"
	"io"
	"reflect"
	"strings"
	"time"

	"github.com/parquet-go/parquet-go"

	"webtuidb/internal/db"
)

// parquetEnc writes Apache Parquet. A Parquet file states each column's type before its first row, but the
// encoder only learns the values as they stream by, so it holds back the first parquetSample rows, types every
// column from them (64-bit integer, double, boolean, timestamp, bytes, else text; every column nullable) and
// then streams the rest.
// shortcut: a value past the sample that does not fit its column's type (text in a column that looked numeric)
// stops the export with the column named; widening the sample or exporting as CSV is the way around it.
type parquetEnc struct {
	w      io.Writer
	cols   []string
	kinds  []pqKind
	held   [][]any
	pw     *parquet.Writer
	rows   int64
	buf    []parquet.Row
	closed bool
}

const parquetSample = 10000

type pqKind int

const (
	pqUnknown pqKind = iota // only NULLs seen so far
	pqInt
	pqDouble
	pqBool
	pqTime
	pqBytes
	pqText
)

func (e *parquetEnc) head(cols []string) error {
	seen := map[string]bool{}
	for _, c := range cols {
		if seen[c] {
			return fmt.Errorf("parquet: two columns are named %q; give one an alias", c)
		}
		seen[c] = true
	}
	e.cols = cols
	return nil
}

func kindOf(v any) pqKind {
	switch v.(type) {
	case nil:
		return pqUnknown
	case int64:
		return pqInt
	case float64:
		return pqDouble
	case bool:
		return pqBool
	case time.Time:
		return pqTime
	case []byte:
		return pqBytes
	}
	if db.IsNull(v) {
		return pqUnknown
	}
	return pqText
}

// merge widens a column's kind by one more value: integers and doubles meet as doubles, anything else that
// disagrees becomes text.
func merge(a, b pqKind) pqKind {
	switch {
	case a == pqUnknown:
		return b
	case b == pqUnknown || a == b:
		return a
	case a == pqInt && b == pqDouble || a == pqDouble && b == pqInt:
		return pqDouble
	}
	return pqText
}

func (e *parquetEnc) row(vals []any) error {
	if e.pw == nil {
		e.held = append(e.held, vals)
		if len(e.held) < parquetSample {
			return nil
		}
		return e.start()
	}
	return e.put(vals)
}

// orderedGroup is a schema group that keeps its fields in the order given (parquet.Group sorts them by name).
type orderedGroup struct {
	parquet.Group
	fields []parquet.Field
}

func (g orderedGroup) Fields() []parquet.Field { return g.fields }

type pqField struct {
	parquet.Node
	name string
}

func (f pqField) Name() string { return f.name }
func (f pqField) Value(base reflect.Value) reflect.Value {
	return base.MapIndex(reflect.ValueOf(f.name))
}

func (e *parquetEnc) start() error {
	e.kinds = make([]pqKind, len(e.cols))
	for _, r := range e.held {
		for i := range e.kinds {
			if i < len(r) {
				e.kinds[i] = merge(e.kinds[i], kindOf(r[i]))
			}
		}
	}
	g := orderedGroup{Group: parquet.Group{}}
	for i, c := range e.cols {
		var n parquet.Node
		switch e.kinds[i] {
		case pqInt:
			n = parquet.Int(64)
		case pqDouble:
			n = parquet.Leaf(parquet.DoubleType)
		case pqBool:
			n = parquet.Leaf(parquet.BooleanType)
		case pqTime:
			n = parquet.Timestamp(parquet.Microsecond)
		case pqBytes:
			n = parquet.Leaf(parquet.ByteArrayType)
		default: // text, and a column that held only NULLs
			n = parquet.String()
			e.kinds[i] = pqText
		}
		n = parquet.Optional(n)
		g.Group[c] = n
		g.fields = append(g.fields, pqField{n, c})
	}
	e.pw = parquet.NewWriter(e.w, parquet.NewSchema("webtuidb", g))
	held := e.held
	e.held = nil
	for _, r := range held {
		if err := e.put(r); err != nil {
			return err
		}
	}
	return nil
}

func (e *parquetEnc) put(vals []any) error {
	e.rows++
	row := make(parquet.Row, len(e.cols))
	for i := range e.cols {
		var v any
		if i < len(vals) {
			v = vals[i]
		}
		if v == nil || db.IsNull(v) {
			row[i] = parquet.NullValue().Level(0, 0, i)
			continue
		}
		var pv parquet.Value
		ok := true
		switch e.kinds[i] {
		case pqInt:
			x, is := v.(int64)
			pv, ok = parquet.Int64Value(x), is
		case pqDouble:
			switch x := v.(type) {
			case float64:
				pv = parquet.DoubleValue(x)
			case int64:
				pv = parquet.DoubleValue(float64(x))
			default:
				ok = false
			}
		case pqBool:
			x, is := v.(bool)
			pv, ok = parquet.BooleanValue(x), is
		case pqTime:
			x, is := v.(time.Time)
			pv, ok = parquet.Int64Value(x.UnixMicro()), is
		case pqBytes:
			x, is := v.([]byte)
			pv, ok = parquet.ByteArrayValue(x), is
		default:
			switch x := v.(type) {
			case string:
				pv = parquet.ByteArrayValue([]byte(x))
			case []byte:
				pv = parquet.ByteArrayValue([]byte(strings.ToValidUTF8(string(x), "\uFFFD")))
			default:
				pv = parquet.ByteArrayValue([]byte(db.FormatValue(v)))
			}
		}
		if !ok {
			return fmt.Errorf("parquet: column %q held %s in its first %d rows but row %d has %T (%v); export this result as CSV or JSON instead",
				e.cols[i], [...]string{"nothing", "whole numbers", "numbers", "booleans", "timestamps", "binary data", "text"}[e.kinds[i]], parquetSample, e.rows, v, v)
		}
		row[i] = pv.Level(0, 1, i)
	}
	e.buf = append(e.buf, row)
	if len(e.buf) >= 1000 {
		return e.flush()
	}
	return nil
}

func (e *parquetEnc) flush() error {
	if len(e.buf) == 0 {
		return nil
	}
	_, err := e.pw.WriteRows(e.buf)
	e.buf = e.buf[:0]
	return err
}

func (e *parquetEnc) close() error {
	if e.closed {
		return nil
	}
	e.closed = true
	if e.pw == nil { // fewer rows than the sample (or none): type the columns from what there is
		if err := e.start(); err != nil {
			return err
		}
	}
	if err := e.flush(); err != nil {
		return err
	}
	return e.pw.Close()
}
