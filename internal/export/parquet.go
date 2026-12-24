package export

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/big"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/parquet-go/parquet-go"

	"manydb/internal/db"
)

// parquetEnc writes Apache Parquet. The file states each column's type before its first row, and one value can decide it
// (a NaN in a DECIMAL column, a MySQL date 0000-00-00), so all rows are read first: the first parquetHeld of them stay in
// memory, the others go through a temporary file. The library keeps a row group in memory until it ends, so one ends
// after parquetGroup bytes of values: the memory of an export does not grow with the table. A column gets the type that its database type stands for when every
// value fits it, else the one that its values have in common, else text, or binary where text could not hold the bytes (see
// pqMixed); every column is nullable.
type parquetEnc struct {
	w       io.Writer
	at      io.Writer         // where the export goes, for the place of the temporary file
	dialect string            // decides what "timestamp" and "date" mean
	decl    map[string]string // set by Table: the types of the columns with their precision, by name
	stop    func() error      // set by Table: the error of an export that was cancelled
	say     func(string)      // Options.Note
	cols    []pqCol
	held    [][]any
	heldLen int // bytes of the values in held
	sp      *spool
	pw      *parquet.Writer
	buf     []parquet.Row
	bufLen  int // bytes of the values in buf
	group   int // bytes of the values in the row group that is being written
	closed  bool
}

// pqLong: the library writes the least and the greatest value of a page and of a row group whole, and keeps the latter
// in memory until the file ends. Of long values that doubles the file and helps no reader, so their column has none.
const pqLong = 4 << 10

const (
	parquetHeld      = 10000
	parquetHeldBytes = 16 << 20 // fewer rows than parquetHeld when they are wide
	parquetBufBytes  = 4 << 20
)

var parquetGroup = 32 << 20 // a variable for the tests

type pqKind int

const (
	pqUnknown pqKind = iota // only NULLs seen so far
	pqInt
	pqUint
	pqDouble
	pqBool
	pqBytes
	pqText
	pqDate
	pqTime
	pqStamp   // a wall clock without a zone
	pqInstant // a point in time
	pqDecimal
	pqUUID
	pqJSON
	pqInt32       // these two only for the values of documents
	pqObjectID    // a text; the file says in TypesKey that it was an ObjectId
	pqMixed       // binary data next to other values, or text that is not UTF-8: the bytes of each, and MixedKey says what it was
	pqStampText   // these two are times as text: nanoseconds do not reach one of them, and microseconds would cut another one
	pqInstantText // with the offset, without which it is no point in time
)

// TypesKey is the entry of the file's metadata with what the types of Parquet cannot say, by column: "objectId" for a text
// column of MongoDB ObjectIds, "int" for one of whole numbers of 32 and of 64 bits, "instant" for a text column of points in
// time, each in UTC with +00:00.
const TypesKey = "manydb.types"

// MixedKey is the entry with what the values of the binary columns were that did not only hold binary data (SQLite takes any
// value in any column): JSON with, by column, one Mixed letter for each row of the file, packed with gzip.
const MixedKey = "manydb.mixed"

// The letters of MixedKey. A number or a boolean is in the file as its text.
const (
	MixedNull   = '0'
	MixedText   = 't'
	MixedBinary = 'b'
	MixedInt    = 'i'
	MixedDouble = 'f'
	MixedBool   = 'l'
)

// pqCol is what is known of a column.
type pqCol struct {
	name string
	want pqKind // what the database type stands for, pqUnknown when that says nothing
	seen pqKind // what the values have in common
	bad  bool   // a value does not fit want
	prec int    // DECIMAL: precision and scale as declared, prec 0 = not declared
	frac int
	ints int // the most digits seen before the point
	nano bool
	far  bool // a point in time that a count of nanoseconds cannot hold
	farW bool // the same for a wall clock
	doc  bool // the values are docCells
	i32  bool // one of them is a whole number of 32 bits
	big  bool // a whole number that a double cannot hold
	odd  bool // a time of a year that other readers do not take
	long bool // a value of more than pqLong bytes
	bin  bool // one of them is binary data
	raw  bool // a text that is not UTF-8

	was    *gzip.Writer // pqMixed: the letters for MixedKey, into packed
	packed *bytes.Buffer
}

// spooledTime is a time in the temporary file, which does not keep the zone that says how it is shown.
type spooledTime struct {
	At   time.Time
	Text string
}

func (e *parquetEnc) head(cols, types []string) error {
	seen := map[string]bool{}
	for i, c := range cols {
		if seen[c] {
			return fmt.Errorf("parquet: two columns are named %q; give one an alias", c)
		}
		seen[c] = true
		col := pqCol{name: c}
		if col.want, col.prec, col.frac = pqWant(e.dialect, e.decl[c]); col.want == pqUnknown && i < len(types) {
			col.want, col.prec, col.frac = pqWant(e.dialect, types[i])
		}
		e.cols = append(e.cols, col)
	}
	return nil
}

// pqWant is the kind that a column of database type typ should have, and the precision and scale of a DECIMAL.
func pqWant(dialect, typ string) (kind pqKind, prec, scale int) {
	t := strings.ToLower(strings.TrimSpace(typ))
	for _, wrap := range []string{"lowcardinality(", "nullable("} { // ClickHouse
		if x, ok := strings.CutPrefix(t, wrap); ok {
			t = strings.TrimSuffix(x, ")")
		}
	}
	if jsonType(dialect, t) {
		return pqJSON, 0, 0
	}
	name, args := t, ""
	if i, j := strings.IndexByte(t, '('), strings.IndexByte(t, ')'); i >= 0 && j > i {
		name, args = t[:i]+t[j+1:], t[i+1:j] // timestamp(3) without time zone
	}
	if strings.HasSuffix(name, "]") { // a PostgreSQL array
		return pqUnknown, 0, 0
	}
	zoned := strings.Contains(name, "with time zone") || strings.Contains(name, "with local time zone")
	switch name, _, _ = strings.Cut(name, " "); name {
	case "decimal", "numeric", "number", "dec", "fixed", "bignumeric", "newdecimal", "smallmoney", "money":
		p, s, _ := strings.Cut(args, ",")
		prec, _ = strconv.Atoi(strings.TrimSpace(p))
		if s = strings.TrimSpace(s); s != "" {
			var err error
			if scale, err = strconv.Atoi(s); err != nil {
				return pqDecimal, 0, 0
			}
		}
		if prec < 1 || prec > pqMaxDigits || scale < 0 || scale > prec {
			return pqDecimal, 0, 0
		}
		return pqDecimal, prec, scale
	case "hugeint", "uhugeint", "int128", "uint128", "int256", "uint256":
		return pqDecimal, 0, 0
	case "ubigint":
		return pqUint, 0, 0
	case "date", "date32":
		switch dialect {
		case "oracle": // it has a time of the day
			return pqStamp, 0, 0
		case "mongo":
			return pqInstant, 0, 0
		}
		return pqDate, 0, 0
	case "time":
		if !zoned {
			return pqTime, 0, 0
		}
	case "timestamptz", "datetimeoffset", "timestamp_tz", "timestamp_ltz":
		return pqInstant, 0, 0
	case "timestamp", "datetime", "datetime2", "smalldatetime", "datetime32", "datetime64", "timestamp_ntz", "timestamp_s", "timestamp_ms", "timestamp_ns":
		if zoned || dialect == "clickhouse" || (dialect == "bigquery" || dialect == "cql") && name == "timestamp" {
			return pqInstant, 0, 0
		}
		return pqStamp, 0, 0
	case "uuid", "uniqueidentifier":
		return pqUUID, 0, 0
	}
	return pqUnknown, 0, 0
}

// jsonType: a cell of this type holds JSON text, also where the engine has lists, structs and maps of its own.
func jsonType(dialect, t string) bool {
	if t == "json" || t == "jsonb" {
		return true
	}
	starts := func(names ...string) bool {
		return slices.ContainsFunc(names, func(n string) bool { return strings.HasPrefix(t, n) })
	}
	switch dialect {
	case "duckdb":
		return strings.HasSuffix(t, "]") || starts("struct(", "map(", "union(")
	case "clickhouse":
		return starts("array(", "map(", "tuple(", "nested(", "json")
	case "bigquery":
		return starts("array<", "struct<")
	case "snowflake":
		return t == "variant" || t == "object" || t == "array"
	}
	return false
}

const pqMaxDigits = 38 // what other readers take, in 16 bytes

func kindOf(v any) pqKind {
	switch v.(type) {
	case nil:
		return pqUnknown
	case int64:
		return pqInt
	case uint64:
		return pqUint
	case float64:
		return pqDouble
	case bool:
		return pqBool
	case []byte:
		return pqBytes
	case time.Time:
		switch t := db.FormatValue(v); {
		case len(t) == len(time.DateOnly):
			return pqDate
		case pqOffset(t):
			return pqInstant
		}
		return pqStamp
	}
	if db.IsNull(v) {
		return pqUnknown
	}
	return pqText
}

// pqOffset: the text of a time ends with its offset.
func pqOffset(t string) bool {
	return len(t) > 6 && (t[len(t)-6] == '+' || t[len(t)-6] == '-') && t[len(t)-3] == ':'
}

// merge widens a column's kind by one more value: integers and doubles meet as doubles, a day and a time without a zone
// as such times, anything else that disagrees becomes text.
func merge(a, b pqKind) pqKind {
	switch {
	case a == pqUnknown:
		return b
	case b == pqUnknown || a == b:
		return a
	case a == pqInt && b == pqDouble || a == pqDouble && b == pqInt:
		return pqDouble
	case a == pqDate && b == pqStamp || a == pqStamp && b == pqDate:
		return pqStamp
	}
	return pqText
}

// note takes one more value into account.
func (c *pqCol) note(v any, dialect string) {
	k := kindOf(v)
	if d, ok := v.(docCell); ok {
		c.long = c.long || len(d.J) > pqLong
		if v, k = d.V, d.K; !c.doc { // what the collection's sample says does not matter
			c.doc, c.want, c.prec, c.frac = true, pqUnknown, 0, 0
		}
	}
	if k == pqUnknown {
		return
	}
	if c.doc {
		c.seen, c.i32 = mergeDoc(dialect, c.seen, k), c.i32 || k == pqInt32
		if n, ok := v.(int64); ok {
			c.big = c.big || n > 1<<53 || n < -1<<53
			c.ints = max(c.ints, len(strings.TrimPrefix(strconv.FormatInt(n, 10), "-")))
		}
		if k == pqJSON {
			return
		}
	} else {
		c.seen = merge(c.seen, k)
	}
	switch x := v.(type) {
	case string:
		c.long, c.raw = c.long || len(x) > pqLong, c.raw || !utf8.ValidString(x)
	case []byte:
		c.long, c.bin = c.long || len(x) > pqLong, true
	}
	if t, ok := v.(time.Time); ok {
		c.time(t)
		c.odd = c.odd || !pqYear(t)
	}
	if want := c.want; !c.bad {
		if want == pqUnknown {
			want = k
		}
		switch want {
		case pqDate:
			_, ok := pqDay(v)
			c.bad = !ok
		case pqStamp, pqInstant:
			t, ok := pqAt(v, want)
			c.bad = !ok
			c.time(t)
		case pqTime:
			_, ok := pqClock(v)
			c.bad = !ok
		case pqDecimal:
			ints, frac, ok := pqDigits(v)
			if c.ints = max(c.ints, ints); c.prec == 0 {
				c.frac = max(c.frac, frac)
			} else {
				ok = ok && frac <= c.frac && ints <= c.prec-c.frac
			}
			c.bad = !ok || c.ints+c.frac > pqMaxDigits
		case pqUint:
			_, ok := pqWhole(v)
			c.bad = !ok
		case pqUUID:
			s, _ := v.(string)
			_, ok := pqUUIDOf(s, dialect)
			c.bad = !ok
		case pqJSON:
			s, ok := v.(string)
			c.bad = !ok || !json.Valid([]byte(s)) || !utf8.ValidString(s)
		}
	}
}

func (c *pqCol) time(t time.Time) {
	c.nano = c.nano || t.Nanosecond()%1000 != 0
	if y := t.Year(); y < 1678 || y > 2261 {
		wall, _ := pqAt(t, pqStamp)
		c.far, c.farW = c.far || !pqNano(t), c.farW || !pqNano(wall)
	}
}

// pqNano: 64 bits of nanoseconds since 1970 hold t. Not the first and the last number: DuckDB reads them as infinity.
func pqNano(t time.Time) bool {
	return t.After(time.Unix(0, -math.MaxInt64)) && t.Before(time.Unix(0, math.MaxInt64))
}

// kind is the column's type once every value is known.
func (c *pqCol) kind() pqKind {
	if c.doc {
		switch k := c.seen; {
		case k == pqUnknown:
			return pqText
		case k == pqDouble && c.big, k == pqDecimal && c.ints+c.frac > pqMaxDigits, k == pqInstant && c.odd, c.bad:
			return pqJSON
		default:
			return k
		}
	}
	k := c.want
	if c.bad || k == pqUnknown || k == pqDecimal && c.seen == pqInt && c.frac == 0 {
		k = c.seen
	}
	switch k {
	case pqText:
		if c.bin || c.raw {
			return pqMixed
		}
	case pqUnknown:
		return pqText
	case pqDate, pqStamp, pqInstant:
		switch {
		case c.odd:
			return pqText
		case c.nano && c.farW && k == pqStamp:
			return pqStampText
		case c.nano && c.far && k == pqInstant:
			return pqInstantText
		}
	}
	return k
}

// pqDay is the day of a DATE's value, in the years that every reader takes.
func pqDay(v any) (time.Time, bool) {
	switch x := v.(type) {
	case time.Time:
		y, m, d := x.Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC), pqYear(x) && x.Hour() == 0 && x.Minute() == 0 && x.Second() == 0 && x.Nanosecond() == 0
	case string:
		t, err := time.Parse(time.DateOnly, x)
		return t, err == nil && pqYear(t)
	}
	return time.Time{}, false
}

func pqYear(t time.Time) bool { return t.Year() >= 1 && t.Year() <= 9999 }

var (
	pqStampLayouts   = []string{"2006-01-02 15:04:05", "2006-01-02T15:04:05"}
	pqInstantLayouts = []string{"2006-01-02 15:04:05-07", "2006-01-02 15:04:05-07:00", "2006-01-02T15:04:05Z07:00", "2006-01-02 15:04:05 UTC", "2006-01-02 15:04:05-07:00:00", "2006-01-02 15:04:05 -07:00"}
)

// pqAt is the time of a value: its wall clock in UTC for pqStamp, the point in time for pqInstant.
func pqAt(v any, kind pqKind) (time.Time, bool) {
	switch x := v.(type) {
	case time.Time:
		if kind == pqStamp {
			x = time.Date(x.Year(), x.Month(), x.Day(), x.Hour(), x.Minute(), x.Second(), x.Nanosecond(), time.UTC)
		}
		return x.UTC(), pqYear(x.UTC())
	case string:
		layouts := pqStampLayouts
		if kind == pqInstant {
			layouts = pqInstantLayouts
		}
		for _, l := range layouts { // a fraction is read behind the seconds of any layout
			if t, err := time.Parse(l, x); err == nil {
				return t.UTC(), pqYear(t.UTC())
			}
		}
	}
	return time.Time{}, false
}

// pqClock is a TIME in microseconds since midnight. MySQL's can be negative or longer than a day, PostgreSQL's 24:00:00.
func pqClock(v any) (int64, bool) {
	s, _ := v.(string)
	t, err := time.Parse("15:04:05", s)
	if err != nil || t.Nanosecond()%1000 != 0 {
		return 0, false
	}
	return int64(t.Hour()*3600+t.Minute()*60+t.Second())*1e6 + int64(t.Nanosecond()/1000), true
}

func pqWhole(v any) (uint64, bool) {
	switch x := v.(type) {
	case uint64:
		return x, true
	case string:
		n, err := strconv.ParseUint(x, 10, 64)
		return n, err == nil
	}
	return 0, false
}

// pqNumber is the text of an exact number, "" for a double and anything else.
func pqNumber(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case int64, uint64:
		return fmt.Sprint(x)
	}
	return ""
}

// pqDigits counts the digits of an exact number before and behind its point, without the zeros that say nothing.
func pqDigits(v any) (ints, frac int, ok bool) {
	s := strings.TrimLeft(pqNumber(v), "+-")
	before, after, _ := strings.Cut(s, ".")
	digits := func(s string) bool { return strings.Trim(s, "0123456789") == "" }
	if before+after == "" || !digits(before) || !digits(after) {
		return 0, 0, false
	}
	return len(strings.TrimLeft(before, "0")), len(strings.TrimRight(after, "0")), true
}

// pqScaled is the number times 10^scale.
func pqScaled(v any, scale int) (*big.Int, bool) {
	before, after, _ := strings.Cut(strings.TrimPrefix(pqNumber(v), "+"), ".")
	after = strings.TrimRight(after, "0")
	if len(after) > scale {
		return nil, false
	}
	return new(big.Int).SetString(before+after+strings.Repeat("0", scale-len(after)), 10)
}

// pqUUIDOf reads a UUID as every engine writes it back: in lower case, but for SQL Server, which shows upper case.
func pqUUIDOf(s, dialect string) ([]byte, bool) {
	if dialect == "mssql" {
		s = strings.ToLower(s)
	}
	if len(s) != 36 || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' || s != strings.ToLower(s) {
		return nil, false
	}
	b, err := hex.DecodeString(s[:8] + s[9:13] + s[14:18] + s[19:23] + s[24:])
	return b, err == nil
}

func (e *parquetEnc) row(vals []any) error {
	for i := range e.cols {
		if i < len(vals) {
			e.cols[i].note(vals[i], e.dialect)
		}
	}
	if e.sp == nil && len(e.held) < parquetHeld && e.heldLen < parquetHeldBytes {
		e.held = append(e.held, vals)
		for _, v := range vals {
			if d, ok := v.(docCell); ok {
				v, e.heldLen = d.V, e.heldLen+len(d.J)
			}
			switch x := v.(type) {
			case string:
				e.heldLen += len(x)
			case []byte:
				e.heldLen += len(x)
			}
			e.heldLen += 16 // the value itself
		}
		return nil
	}
	if e.sp == nil {
		var err error
		if e.sp, err = newSpool(e.at); err != nil {
			return err
		}
	}
	for i := range e.cols {
		var v any
		if i < len(vals) {
			v = vals[i]
		}
		if err := e.sp.put(v); err != nil {
			return err
		}
	}
	return nil
}

// put adds one value to the file: a letter for its kind, and then its bits, or its length and its bytes. An export has
// millions of them, and gob, which add uses, takes several times as long.
func (s *spool) put(v any) error {
	text := func(kind byte, x string) error {
		s.buf.Write(binary.AppendUvarint(append(s.buf.AvailableBuffer(), kind), uint64(len(x))))
		_, err := s.buf.WriteString(x)
		return err
	}
	bits := func(kind byte, x uint64) error {
		_, err := s.buf.Write(binary.LittleEndian.AppendUint64(append(s.buf.AvailableBuffer(), kind), x))
		return err
	}
	switch x := v.(type) {
	case int64:
		return bits('i', uint64(x))
	case uint64:
		return bits('u', x)
	case float64:
		return bits('f', math.Float64bits(x))
	case bool:
		if x {
			return bits('t', 1)
		}
		return bits('t', 0)
	case string:
		return text('s', x)
	case json.Number:
		return text('n', x.String())
	case []byte:
		return text('b', string(x))
	case docCell:
		s.buf.WriteByte('d')
		s.buf.WriteByte(byte(x.K))
		if err := text('s', x.J); err != nil {
			return err
		}
		return s.put(x.V)
	case time.Time:
		_, off := x.Zone()
		if err := bits('z', uint64(x.Unix())); err != nil {
			return err
		}
		if err := bits('z', uint64(uint32(off))<<32|uint64(x.Nanosecond())); err != nil {
			return err
		}
		return text('z', db.FormatValue(x))
	}
	if db.IsNull(v) {
		return s.buf.WriteByte('0')
	}
	return text('s', db.FormatValue(v))
}

// get reads the next value that put wrote.
func get(r *bufio.Reader) (any, error) {
	kind, err := r.ReadByte()
	if err != nil {
		return nil, err
	}
	bits := func() (uint64, error) {
		var b [8]byte
		_, err := io.ReadFull(r, b[:])
		return binary.LittleEndian.Uint64(b[:]), err
	}
	text := func() ([]byte, error) {
		n, err := binary.ReadUvarint(r)
		if err != nil {
			return nil, err
		}
		b := make([]byte, n)
		_, err = io.ReadFull(r, b)
		return b, err
	}
	switch kind {
	case '0':
		return nil, nil
	case 'i':
		x, err := bits()
		return int64(x), err
	case 'u':
		return bits()
	case 'f':
		x, err := bits()
		return math.Float64frombits(x), err
	case 't':
		x, err := bits()
		return x == 1, err
	case 's':
		x, err := text()
		return string(x), err
	case 'n':
		x, err := text()
		return json.Number(x), err
	case 'b':
		return text()
	case 'd':
		k, err := r.ReadByte()
		if err != nil {
			return nil, err
		}
		j, err := get(r)
		if err != nil {
			return nil, err
		}
		v, err := get(r)
		return docCell{V: v, J: j.(string), K: pqKind(k)}, err
	case 'z':
		sec, _ := bits()
		r.ReadByte()
		rest, _ := bits()
		r.ReadByte()
		x, err := text()
		at := time.Unix(int64(sec), int64(uint32(rest))).In(time.FixedZone("", int(int32(rest>>32))))
		return spooledTime{at, string(x)}, err
	}
	return nil, fmt.Errorf("the temporary file is damaged")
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

func (e *parquetEnc) start() {
	g, types := orderedGroup{Group: parquet.Group{}}, map[string]string{}
	var mixed, far, notes []string
	var opts []parquet.WriterOption
	for i := range e.cols {
		c := &e.cols[i]
		if c.long {
			opts = append(opts, parquet.SkipPageBounds(c.name), parquet.SkipPageStatistics(c.name))
		}
		unit := parquet.TimeUnit(parquet.Microsecond)
		if c.nano {
			unit = parquet.Nanosecond
		}
		c.want = c.kind()
		var n parquet.Node
		switch c.want {
		case pqInt:
			if n = parquet.Int(64); c.i32 {
				types[c.name] = "int"
			}
		case pqInt32:
			n = parquet.Int(32)
		case pqObjectID:
			n, types[c.name] = parquet.String(), "objectId"
		case pqUint:
			n = parquet.Uint(64)
		case pqDouble:
			n = parquet.Leaf(parquet.DoubleType)
		case pqBool:
			n = parquet.Leaf(parquet.BooleanType)
		case pqBytes:
			n = parquet.Leaf(parquet.ByteArrayType)
		case pqMixed:
			n, mixed = parquet.Leaf(parquet.ByteArrayType), append(mixed, c.name)
			c.packed = &bytes.Buffer{}
			c.was = gzip.NewWriter(c.packed)
		case pqStampText, pqInstantText:
			n, far = parquet.String(), append(far, c.name)
			if c.want == pqInstantText && c.seen == pqStamp { // else a value has an offset of its own, which its text keeps
				types[c.name] = "instant"
			}
		case pqDate:
			n = parquet.Date()
		case pqTime:
			n = parquet.TimeAdjusted(parquet.Microsecond, false)
		case pqStamp, pqInstant:
			n = parquet.TimestampAdjusted(unit, c.want == pqInstant)
		case pqDecimal:
			if c.prec == 0 { // the next export of the column should have the same type if it can
				c.prec = pqMaxDigits
			}
			switch {
			case c.prec <= 9:
				n = parquet.Decimal(c.frac, c.prec, parquet.Int32Type)
			case c.prec <= 18:
				n = parquet.Decimal(c.frac, c.prec, parquet.Int64Type)
			default:
				n = parquet.Decimal(c.frac, c.prec, parquet.FixedLenByteArrayType(16))
			}
		case pqUUID:
			n = parquet.UUID()
		case pqJSON:
			n = parquet.JSON()
		default:
			n = parquet.String()
		}
		n = parquet.Optional(n)
		g.Group[c.name] = n
		g.fields = append(g.fields, pqField{n, c.name})
	}
	e.pw = parquet.NewWriter(e.w, append(opts, parquet.NewSchema("manydb", g))...)
	if len(types) > 0 {
		b, _ := json.Marshal(types)
		e.pw.SetKeyValueMetadata(TypesKey, string(b))
	}
	if len(mixed) > 0 {
		notes = append(notes, "Written as binary, because of binary data next to other values or text that is not UTF-8: "+strings.Join(mixed, ", "))
	}
	if len(far) > 0 {
		notes = append(notes, "Written as text, because timestamps in nanoseconds only reach from 1677 to 11 April 2262: "+strings.Join(far, ", "))
	}
	if len(notes) > 0 && e.say != nil {
		e.say(strings.Join(notes, ". ")) // the callers keep one note
	}
}

// mixed is the bytes of a value of a pqMixed column and its letter for MixedKey.
func mixed(v any) ([]byte, byte) {
	switch x := v.(type) {
	case []byte:
		return x, MixedBinary
	case string:
		return []byte(x), MixedText
	case int64:
		return strconv.AppendInt(nil, x, 10), MixedInt
	case float64:
		return strconv.AppendFloat(nil, x, 'g', -1, 64), MixedDouble
	case bool:
		return strconv.AppendBool(nil, x), MixedBool
	case spooledTime:
		return []byte(x.Text), MixedText
	}
	return []byte(db.FormatValue(v)), MixedText
}

// instantText is a point in time with an offset: the one it is shown with, else in UTC.
func instantText(v any) string {
	s, at := db.FormatValue(v), time.Time{}
	switch x := v.(type) {
	case spooledTime:
		s, at = x.Text, x.At
	case time.Time:
		at = x
	default: // text of the driver, which has its offset
		return s
	}
	if pqOffset(s) {
		return s
	}
	return at.UTC().Format("2006-01-02 15:04:05.999999999-07:00")
}

// noteMixed writes what the values of the pqMixed columns were, once the last row is in the file.
func (e *parquetEnc) noteMixed() error {
	was := map[string][]byte{}
	for _, c := range e.cols {
		if c.was != nil {
			if err := c.was.Close(); err != nil {
				return err
			}
			was[c.name] = c.packed.Bytes()
		}
	}
	if len(was) > 0 {
		b, _ := json.Marshal(was)
		e.pw.SetKeyValueMetadata(MixedKey, string(b))
	}
	return nil
}

// value is v as the column's type has it; every value was noted before the type was chosen.
func (c *pqCol) value(v any, dialect string) (parquet.Value, bool) {
	if c.doc {
		d, ok := v.(docCell)
		if !ok { // a masked value
			d.V = v
		}
		if v = d.V; c.want == pqJSON {
			return parquet.ByteArrayValue([]byte(d.json())), true
		}
	}
	if c.want == pqMixed {
		b, letter := mixed(v)
		c.was.Write([]byte{letter}) // into memory
		return parquet.ByteArrayValue(b), true
	}
	if c.want == pqInstantText {
		return parquet.ByteArrayValue([]byte(instantText(v))), true
	}
	if x, ok := v.(spooledTime); ok {
		if v = x.At; c.want == pqText || c.want == pqStampText {
			v = x.Text
		}
	}
	switch c.want {
	case pqInt32:
		x, ok := v.(int64)
		return parquet.Int32Value(int32(x)), ok
	case pqInt:
		x, ok := v.(int64)
		return parquet.Int64Value(x), ok
	case pqUint:
		x, ok := pqWhole(v)
		return parquet.Int64Value(int64(x)), ok
	case pqDouble:
		if x, ok := v.(int64); ok {
			return parquet.DoubleValue(float64(x)), true
		}
		x, ok := v.(float64)
		return parquet.DoubleValue(x), ok
	case pqBool:
		x, ok := v.(bool)
		return parquet.BooleanValue(x), ok
	case pqBytes:
		x, ok := v.([]byte)
		return parquet.ByteArrayValue(x), ok
	case pqDate:
		x, ok := pqDay(v)
		return parquet.Int32Value(int32(x.Unix() / 86400)), ok
	case pqTime:
		x, ok := pqClock(v)
		return parquet.Int64Value(x), ok
	case pqStamp, pqInstant:
		x, ok := pqAt(v, c.want)
		if c.nano {
			return parquet.Int64Value(x.UnixNano()), ok
		}
		return parquet.Int64Value(x.UnixMicro()), ok
	case pqDecimal:
		x, ok := pqScaled(v, c.frac)
		if !ok {
			return parquet.Value{}, false
		}
		switch {
		case c.prec <= 9:
			return parquet.Int32Value(int32(x.Int64())), true
		case c.prec <= 18:
			return parquet.Int64Value(x.Int64()), true
		}
		if x.Sign() < 0 { // two's complement
			x.Add(x, new(big.Int).Lsh(big.NewInt(1), 128))
		}
		return parquet.FixedLenByteArrayValue(x.FillBytes(make([]byte, 16))), true
	case pqUUID:
		s, _ := v.(string)
		b, ok := pqUUIDOf(s, dialect)
		return parquet.FixedLenByteArrayValue(b), ok
	}
	return parquet.ByteArrayValue([]byte(db.FormatValue(v))), true
}

func (e *parquetEnc) put(vals []any) error {
	row := make(parquet.Row, len(e.cols))
	for i := range e.cols {
		if i >= len(vals) || vals[i] == nil || db.IsNull(vals[i]) {
			if e.cols[i].was != nil {
				e.cols[i].was.Write([]byte{MixedNull})
			}
			row[i] = parquet.NullValue().Level(0, 0, i)
			e.bufLen++
			continue
		}
		v, ok := e.cols[i].value(vals[i], e.dialect)
		if !ok {
			return fmt.Errorf("parquet: column %q cannot hold %T (%v)", e.cols[i].name, vals[i], vals[i])
		}
		row[i] = v.Level(0, 1, i)
		e.bufLen += 8
		if k := v.Kind(); k == parquet.ByteArray || k == parquet.FixedLenByteArray {
			e.bufLen += len(v.ByteArray())
		}
	}
	e.buf = append(e.buf, row)
	if len(e.buf) >= 1000 || e.bufLen >= parquetBufBytes {
		return e.flush()
	}
	return nil
}

func (e *parquetEnc) flush() error {
	if len(e.buf) == 0 {
		return nil
	}
	if e.stop != nil {
		if err := e.stop(); err != nil {
			return err
		}
	}
	if _, err := e.pw.WriteRows(e.buf); err != nil {
		return err
	}
	e.group += e.bufLen
	clear(e.buf) // the values of a short batch must not stay behind it
	e.buf, e.bufLen = e.buf[:0], 0
	if e.group < parquetGroup {
		return nil
	}
	e.group = 0
	return e.pw.Flush() // ends the row group
}

func (e *parquetEnc) close() error {
	if e.closed {
		return nil
	}
	e.closed = true
	defer e.discard()
	e.start()
	for i, r := range e.held {
		if err := e.put(r); err != nil {
			return err
		}
		e.held[i] = nil
	}
	if e.sp != nil {
		if err := e.sp.rewind(); err != nil {
			return err
		}
		rd := bufio.NewReaderSize(e.sp.f, 64<<10)
		for {
			if _, err := rd.Peek(1); err == io.EOF { // behind the last row
				break
			}
			vals := make([]any, len(e.cols))
			for i := range vals {
				v, err := get(rd)
				if err != nil {
					return fmt.Errorf("read the temporary file: %w", err)
				}
				vals[i] = v
			}
			if err := e.put(vals); err != nil {
				return err
			}
		}
	}
	if err := e.flush(); err != nil {
		return err
	}
	if err := e.noteMixed(); err != nil {
		return err
	}
	return e.pw.Close()
}

// discard removes the temporary file; it is safe to call twice.
func (e *parquetEnc) discard() {
	if e.sp != nil {
		e.sp.close()
		e.sp = nil
	}
}
