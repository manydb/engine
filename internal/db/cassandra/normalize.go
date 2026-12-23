package cassandra

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	gocql "github.com/apache/cassandra-gocql-driver/v2"
	"gopkg.in/inf.v0"
)

// reader scans result rows. Every column is scanned into a **T so NULL (nil) is told apart from the zero value;
// a tuple column occupies one destination per element, as gocql expects.
type reader struct {
	cols []gocql.ColumnInfo
	dest []any
	ptrs [][]reflect.Value // per column: its destination pointers (several for a tuple)
}

func newReader(cols []gocql.ColumnInfo) (r *reader, err error) {
	defer unreadable(&err)
	r = &reader{cols: cols, ptrs: make([][]reflect.Value, len(cols))}
	for i, c := range cols {
		elems := []gocql.TypeInfo{c.TypeInfo}
		if t, ok := c.TypeInfo.(gocql.TupleTypeInfo); ok {
			elems = t.Elems
		}
		for _, e := range elems {
			p := reflect.New(reflect.PointerTo(destType(e)))
			r.ptrs[i] = append(r.ptrs[i], p)
			r.dest = append(r.dest, p.Interface())
		}
	}
	return r, nil
}

// next reads one more row; false = there is none, or the error that the iterator's Close returns ended it.
func (r *reader) next(it *gocql.Iter) (row []any, ok bool, err error) {
	defer unreadable(&err)
	if !it.Scan(r.dest...) {
		return nil, false, nil
	}
	return r.row(), true, nil
}

// unreadable makes an error of a panic: the driver panics on types and values it has no Go form for, and one such cell must
// not end the program.
func unreadable(err *error) {
	if p := recover(); p != nil {
		*err = fmt.Errorf("the result has a value that cannot be read: %v", p)
	}
}

// destType is the Go type a value of a CQL type is read into: the driver's own for scalars, lists and vectors, and types of
// this package where the driver's cannot hold every value.
func destType(ti gocql.TypeInfo) reflect.Type {
	switch t := ti.(type) {
	case gocql.UDTTypeInfo:
		return reflect.TypeFor[udtRow]()
	case gocql.TupleTypeInfo:
		return reflect.TypeFor[tupleRow]()
	case gocql.VectorType:
		return reflect.SliceOf(destType(t.SubType))
	case gocql.CollectionType:
		if t.Type() == gocql.TypeMap {
			return reflect.TypeFor[mapRow]()
		}
		return reflect.SliceOf(destType(t.Elem))
	}
	if z := reflect.TypeOf(ti.Zero()); z != nil {
		return z
	}
	return reflect.TypeFor[rawValue]() // a custom type the driver does not know
}

// readValue reads one element of a map, a tuple or a user-defined type. nil = NULL.
func readValue(ti gocql.TypeInfo, data []byte) (any, error) {
	if data == nil {
		return nil, nil
	}
	p := reflect.New(destType(ti))
	if err := gocql.Unmarshal(ti, data, p.Interface()); err != nil {
		return nil, err
	}
	return p.Elem().Interface(), nil
}

// takeBytes cuts the next length-prefixed value off data. A negative length is NULL.
func takeBytes(data []byte) (val, rest []byte, err error) {
	if len(data) < 4 {
		return nil, nil, errors.New("unexpected end of the value")
	}
	n := int(int32(binary.BigEndian.Uint32(data)))
	if data = data[4:]; n < 0 {
		return nil, data, nil
	}
	if n > len(data) {
		return nil, nil, errors.New("unexpected end of the value")
	}
	return data[:n:n], data[n:], nil
}

// mapRow reads a map as pairs: a Go map cannot have an inet, a blob, a collection, a tuple or a user type as its key.
type mapRow []mapEntry

type mapEntry struct{ key, val any }

func (m *mapRow) UnmarshalCQL(ti gocql.TypeInfo, data []byte) error {
	*m = nil
	t, ok := ti.(gocql.CollectionType)
	if !ok {
		return fmt.Errorf("cannot read %s as a map", typeName(ti))
	}
	if data == nil {
		return nil
	}
	if len(data) < 4 {
		return errors.New("unexpected end of the value")
	}
	n := int(int32(binary.BigEndian.Uint32(data)))
	data = data[4:]
	*m = mapRow{}
	for range n {
		var e mapEntry
		for _, part := range []struct {
			ti  gocql.TypeInfo
			dst *any
		}{{t.Key, &e.key}, {t.Elem, &e.val}} {
			var b []byte
			var err error
			if b, data, err = takeBytes(data); err != nil {
				return err
			}
			if *part.dst, err = readValue(part.ti, b); err != nil {
				return err
			}
		}
		*m = append(*m, e)
	}
	return nil
}

// tupleRow reads a tuple inside another value. The driver's own form panics on a NULL element.
type tupleRow []any

func (u *tupleRow) UnmarshalCQL(ti gocql.TypeInfo, data []byte) error {
	*u = nil
	t, ok := ti.(gocql.TupleTypeInfo)
	if !ok {
		return fmt.Errorf("cannot read %s as a tuple", typeName(ti))
	}
	if data == nil {
		return nil
	}
	*u = make(tupleRow, len(t.Elems))
	for i := range t.Elems {
		if len(data) == 0 { // written before the tuple type got this element
			return nil
		}
		b, rest, err := takeBytes(data)
		if err != nil {
			return err
		}
		if (*u)[i], err = readValue(t.Elems[i], b); err != nil {
			return err
		}
		data = rest
	}
	return nil
}

// rawValue is a value of a type the driver has no form for, shown as the bytes the server sent.
type rawValue []byte

func (r *rawValue) UnmarshalCQL(_ gocql.TypeInfo, data []byte) error {
	*r = slices.Clone(data)
	return nil
}

// udtRow reads a user-defined type. The driver's map holds 0 or "" for a NULL field, and an edit of another field would
// write that back.
type udtRow map[string]any

func (u *udtRow) UnmarshalUDT(name string, ti gocql.TypeInfo, data []byte) error {
	if *u == nil {
		*u = udtRow{}
	}
	v, err := readValue(ti, data)
	(*u)[name] = v
	return err
}

// row converts the last scanned row.
func (r *reader) row() []any {
	out := make([]any, len(r.cols))
	for i, c := range r.cols {
		if t, ok := c.TypeInfo.(gocql.TupleTypeInfo); ok {
			vals := make([]any, len(t.Elems))
			have := false
			for j, p := range r.ptrs[i] {
				if !p.Elem().IsNil() {
					vals[j], have = p.Elem().Elem().Interface(), true
				}
			}
			if have {
				out[i] = jsonText(c.TypeInfo, vals)
			}
			continue
		}
		if p := r.ptrs[i][0].Elem(); !p.IsNil() {
			out[i] = normalize(c.TypeInfo, p.Elem().Interface())
		}
	}
	return out
}

// normalize converts a driver value to the shapes documented on db.Result. Scalars become native values,
// collections, tuples, UDTs and vectors become JSON text (the same text fromJson() takes back when editing).
func normalize(ti gocql.TypeInfo, v any) any {
	switch ti.(type) {
	case gocql.CollectionType, gocql.TupleTypeInfo, gocql.UDTTypeInfo, gocql.VectorType:
		return jsonText(ti, v)
	}
	switch x := v.(type) {
	case rawValue:
		return []byte(x)
	case int:
		return int64(x)
	case int8:
		return int64(x)
	case int16:
		return int64(x)
	case int32:
		return int64(x)
	case float32: // 0.1f must show as 0.1, not 0.10000000149011612
		f, _ := strconv.ParseFloat(strconv.FormatFloat(float64(x), 'g', -1, 32), 64)
		return f
	case gocql.UUID:
		return x.String()
	case net.IP:
		return x.String()
	case *inf.Dec:
		return x.String()
	case *big.Int:
		if x.IsInt64() {
			return x.Int64()
		}
		return x.String()
	case time.Time:
		if ti.Type() == gocql.TypeDate {
			return x.UTC().Format("2006-01-02")
		}
		return x.UTC()
	case time.Duration: // the time type: nanoseconds since midnight
		return clock(x)
	case gocql.Duration:
		return durationText(x)
	}
	return v
}

func clock(d time.Duration) string {
	t := time.Unix(0, 0).UTC().Add(d)
	return t.Format("15:04:05.999999999")
}

// durationText is a CQL duration literal, which round-trips through fromJson(). The parts of a duration have one sign,
// and it is written once, in front.
func durationText(d gocql.Duration) string {
	if d == (gocql.Duration{}) {
		return "0s"
	}
	var b strings.Builder
	if d.Months < 0 || d.Days < 0 || d.Nanoseconds < 0 {
		b.WriteByte('-')
	}
	abs := func(n int64) uint64 { // also right for the smallest int64
		if n < 0 {
			return -uint64(n)
		}
		return uint64(n)
	}
	add := func(n uint64, u string) {
		if n != 0 {
			b.WriteString(strconv.FormatUint(n, 10) + u)
		}
	}
	add(abs(int64(d.Months)), "mo")
	add(abs(int64(d.Days)), "d")
	ns := abs(d.Nanoseconds)
	for _, p := range []struct {
		n uint64
		u string
	}{{3600e9, "h"}, {60e9, "m"}, {1e9, "s"}, {1e6, "ms"}, {1e3, "us"}, {1, "ns"}} {
		add(ns/p.n, p.u)
		ns %= p.n
	}
	return b.String()
}

func jsonText(ti gocql.TypeInfo, v any) string { return encodeJSON(jsonValue(ti, v)) }

func encodeJSON(v any) string {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // a<b, not a\u003cb
	if err := enc.Encode(v); err != nil {
		return fmt.Sprint(v)
	}
	return strings.TrimSuffix(b.String(), "\n")
}

// jsonValue builds the JSON-ready form of v following its CQL type, so dates, decimals and uuids inside a collection read
// the way the server's own toJson() writes them.
func jsonValue(ti gocql.TypeInfo, v any) any {
	if v == nil {
		return nil
	}
	rv := reflect.ValueOf(v)
	switch t := ti.(type) {
	case gocql.CollectionType:
		if pairs, ok := v.(mapRow); ok {
			m := make(map[string]any, len(pairs))
			for _, e := range pairs {
				m[jsonKey(t.Key, e.key)] = jsonValue(t.Elem, e.val)
			}
			return m
		}
		return jsonSlice(t.Elem, rv)
	case gocql.VectorType:
		return jsonSlice(t.SubType, rv)
	case gocql.TupleTypeInfo:
		out := make([]any, len(t.Elems))
		if rv.Kind() == reflect.Slice {
			for i := range out {
				if i < rv.Len() && !rv.Index(i).IsNil() {
					out[i] = jsonValue(t.Elems[i], rv.Index(i).Interface())
				}
			}
		}
		return out
	case gocql.UDTTypeInfo:
		m := map[string]any{}
		if u, ok := v.(udtRow); ok {
			v = map[string]any(u)
		}
		if mv, ok := v.(map[string]any); ok {
			for _, f := range t.Elements {
				if fv, ok := mv[f.Name]; ok && !isNull(fv) {
					m[jsonField(f.Name)] = jsonValue(f.Type, fv)
				} else {
					m[jsonField(f.Name)] = nil
				}
			}
		}
		return m
	}
	switch x := normalize(ti, v).(type) {
	case []byte:
		return "0x" + hex.EncodeToString(x)
	case time.Time:
		return x.Format("2006-01-02 15:04:05.000+0000")
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return strconv.FormatFloat(x, 'g', -1, 64)
		}
		return x
	default:
		return x
	}
}

// jsonKey is a map's key as the server's JSON has it: the text of a scalar, the JSON of anything else.
func jsonKey(ti gocql.TypeInfo, v any) string {
	switch k := jsonValue(ti, v).(type) {
	case []any, map[string]any:
		return encodeJSON(k)
	default:
		return fmt.Sprint(k)
	}
}

// jsonField is the key of a user type's field in the server's JSON: a name that is not all lower case keeps its CQL quotes
// there, and fromJson() does not find it without them.
func jsonField(name string) string {
	if plainName.MatchString(name) {
		return name
	}
	return `"` + name + `"`
}

var plainName = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// isNull is true for nil and for the typed nils of NULL collections.
func isNull(v any) bool {
	if v == nil {
		return true
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Map:
		return rv.IsNil()
	}
	return false
}

func jsonSlice(elem gocql.TypeInfo, rv reflect.Value) []any {
	out := make([]any, 0, rv.Len())
	for i := 0; i < rv.Len(); i++ {
		out = append(out, jsonValue(elem, rv.Index(i).Interface()))
	}
	return out
}

var typeNames = map[gocql.Type]string{
	gocql.TypeAscii: "ascii", gocql.TypeBigInt: "bigint", gocql.TypeBlob: "blob", gocql.TypeBoolean: "boolean", gocql.TypeCounter: "counter",
	gocql.TypeDecimal: "decimal", gocql.TypeDouble: "double", gocql.TypeFloat: "float", gocql.TypeInt: "int", gocql.TypeText: "text",
	gocql.TypeTimestamp: "timestamp", gocql.TypeUUID: "uuid", gocql.TypeVarchar: "text", gocql.TypeVarint: "varint",
	gocql.TypeTimeUUID: "timeuuid", gocql.TypeInet: "inet", gocql.TypeDate: "date", gocql.TypeTime: "time", gocql.TypeSmallInt: "smallint",
	gocql.TypeTinyInt: "tinyint", gocql.TypeDuration: "duration",
}

// typeName spells a result column's CQL type.
func typeName(ti gocql.TypeInfo) string {
	switch t := ti.(type) {
	case gocql.CollectionType:
		switch t.Type() {
		case gocql.TypeMap:
			return "map<" + typeName(t.Key) + ", " + typeName(t.Elem) + ">"
		case gocql.TypeSet:
			return "set<" + typeName(t.Elem) + ">"
		}
		return "list<" + typeName(t.Elem) + ">"
	case gocql.TupleTypeInfo:
		parts := make([]string, len(t.Elems))
		for i, e := range t.Elems {
			parts[i] = typeName(e)
		}
		return "tuple<" + strings.Join(parts, ", ") + ">"
	case gocql.UDTTypeInfo:
		return t.Name
	case gocql.VectorType:
		return fmt.Sprintf("vector<%s, %d>", typeName(t.SubType), t.Dimensions)
	}
	if n, ok := typeNames[ti.Type()]; ok {
		return n
	}
	return "custom"
}
