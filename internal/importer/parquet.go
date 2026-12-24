package importer

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/parquet-go/parquet-go"

	"manydb/internal/db"
	"manydb/internal/export"
)

// spool gives random access to r: a Parquet file is read from its footer, which a stream cannot offer. A file on
// disk is used as it is; anything else is copied to a temporary file that is removed when reading ends.
func spool(r io.Reader) (io.ReaderAt, int64, func(), error) {
	if f, ok := r.(*os.File); ok {
		if st, err := f.Stat(); err == nil && st.Mode().IsRegular() {
			return f, st.Size(), func() {}, nil
		}
	}
	tmp, err := os.CreateTemp("", "manydb-parquet-*")
	if err != nil {
		return nil, 0, nil, err
	}
	done := func() { tmp.Close(); os.Remove(tmp.Name()) }
	n, err := io.Copy(tmp, r)
	if err != nil {
		done()
		return nil, 0, nil, err
	}
	return tmp, n, done, nil
}

var (
	decimalRe = regexp.MustCompile(`^DECIMAL\((\d+),(\d+)\)`)
	unitRe    = regexp.MustCompile(`UNIT=(MILLIS|MICROS|NANOS)`)
)

// pqCol says how one leaf column's values become cell values.
type pqCol struct {
	name    string
	kind    parquet.Kind
	logical string        // the logical type as the file spells it: STRING, DATE, TIMESTAMP(...), DECIMAL(p,s), JSON, UUID, ...
	scale   int           // decimals
	was     string        // what the export says of the column (see export.TypesKey), "" for nothing
	mixed   *bufio.Reader // what it says of each value (see export.MixedKey), nil for nothing
}

// openParquet reads a flat Parquet file: one value per column per row. Text is text, numbers are numbers, dates,
// times and timestamps become ISO text, decimals exact decimal text, and bytes without a text type stay bytes.
// shortcut: files with nested columns (lists, structs, maps) are refused; flatten them first.
// info, when it is not nil, gets what is known of the columns.
func openParquet(r io.Reader, info *[]pqCol) ([]string, func() ([]any, error), error) {
	ra, size, done, err := spool(r)
	if err != nil {
		return nil, nil, err
	}
	if size < 12 {
		done()
		return nil, nil, errors.New("not a Parquet file (it is too short)")
	}
	f, err := parquet.OpenFile(ra, size)
	if err != nil {
		done()
		return nil, nil, fmt.Errorf("not a readable Parquet file: %w", err)
	}
	var cols []pqCol
	var names []string
	was := map[string]string{}
	if t, ok := f.Lookup(export.TypesKey); ok {
		json.Unmarshal([]byte(t), &was) // without it the values are what the file shows
	}
	letters := map[string][]byte{}
	if t, ok := f.Lookup(export.MixedKey); ok {
		json.Unmarshal([]byte(t), &letters)
	}
	for _, fld := range f.Schema().Fields() {
		if !fld.Leaf() || fld.Repeated() {
			done()
			return nil, nil, fmt.Errorf("column %q is nested (a list, struct or map): only flat Parquet files can be imported", fld.Name())
		}
		c := pqCol{name: fld.Name(), kind: fld.Type().Kind(), was: was[fld.Name()]}
		if lt := fld.Type().LogicalType(); lt != nil {
			c.logical = strings.ToUpper(lt.String())
		}
		if m := decimalRe.FindStringSubmatch(c.logical); m != nil {
			c.scale, _ = strconv.Atoi(m[2])
		}
		if c.kind == parquet.ByteArray && c.logical == "" {
			c.mixed = lettersOf(letters[c.name], f.NumRows())
		}
		cols, names = append(cols, c), append(names, c.name)
	}
	if info != nil {
		*info = cols
	}
	rd := parquet.NewReader(f)
	buf := make([]parquet.Row, 256)
	var have []parquet.Row
	closed := false
	finish := func() {
		if !closed {
			closed = true
			rd.Close()
			done()
		}
	}
	next := func() ([]any, error) {
		for len(have) == 0 {
			if closed {
				return nil, io.EOF
			}
			n, err := rd.ReadRows(buf)
			have = buf[:n]
			if n == 0 {
				finish()
				if err == nil || err == io.EOF {
					return nil, io.EOF
				}
				return nil, fmt.Errorf("read parquet: %w", err)
			}
		}
		row := have[0]
		have = have[1:]
		out, was := make([]any, len(cols)), make([]byte, len(cols))
		for i, c := range cols {
			if c.mixed != nil {
				was[i], _ = c.mixed.ReadByte() // lettersOf has read them all
			}
		}
		for _, v := range row {
			i := v.Column()
			if i < 0 || i >= len(cols) || v.IsNull() {
				continue
			}
			if out[i] = cols[i].value(v); was[i] != 0 {
				out[i] = mixed{out[i].([]byte), was[i]}
			}
		}
		return out, nil
	}
	return names, next, nil
}

// lettersOf reads what the export noted of the values of a column. A note that does not have one letter for each row is not
// used: another program changed the file.
// shortcut: one that kept the note and only changed the order of the rows is not noticed; the bytes are right even so.
func lettersOf(packed []byte, rows int64) *bufio.Reader {
	open := func() io.Reader {
		r, err := gzip.NewReader(bytes.NewReader(packed))
		if err != nil {
			return bytes.NewReader(nil)
		}
		return r
	}
	if n, err := io.Copy(io.Discard, io.LimitReader(open(), rows+1)); err != nil || n != rows || rows == 0 {
		return nil
	}
	return bufio.NewReader(open())
}

// mixed is a value of a binary column that did not only hold binary data, with its letter (see export.MixedKey).
type mixed struct {
	b   []byte
	was byte
}

// value is what it was in the table.
func (m mixed) value() any {
	switch s := string(m.b); m.was {
	case export.MixedText:
		return s
	case export.MixedInt:
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
	case export.MixedDouble:
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f
		}
	case export.MixedBool:
		return s == "true"
	}
	return m.b
}

// forColumn is what a column of type typ takes: only SQLite's hold values of any kind.
func (m mixed) forColumn(typ, dialect string) any {
	if dialect == "sqlite" {
		return m.value()
	}
	if m.was == export.MixedBinary || hasAny(typ, binaryTypes) {
		return m.b
	}
	return string(m.b)
}

// inJSON is m as the import of a JSON file goes on with it: as it is for a column that takes bytes, else as the text the file has.
func (m mixed) inJSON(typ, dialect string) any {
	if dialect == "sqlite" || dialect == "clickhouse" || hasAny(typ, binaryTypes) {
		return m
	}
	if m.was == export.MixedBinary {
		return db.FormatValue(m.b)
	}
	return db.FormatValue(db.Unicode(string(m.b)))
}

func (c pqCol) value(v parquet.Value) any {
	l := c.logical
	switch c.kind {
	case parquet.Boolean:
		return v.Boolean()
	case parquet.Int32, parquet.Int64:
		n := v.Int64()
		if c.kind == parquet.Int32 {
			n = int64(v.Int32())
		}
		switch {
		case strings.HasPrefix(l, "DECIMAL"):
			return scaled(big.NewInt(n), c.scale)
		case l == "DATE":
			return time.Unix(n*86400, 0).UTC().Format("2006-01-02")
		case strings.HasPrefix(l, "TIMESTAMP") && strings.Contains(l, "ISADJUSTEDTOUTC=TRUE"):
			return instant(stamp(n, unitRe.FindStringSubmatch(l)))
		case strings.HasPrefix(l, "TIMESTAMP"):
			return trimTime(stamp(n, unitRe.FindStringSubmatch(l)).Format("2006-01-02 15:04:05.000000000"))
		case strings.HasPrefix(l, "TIME"):
			return trimTime(stamp(n, unitRe.FindStringSubmatch(l)).Format("15:04:05.000000000"))
		case strings.HasPrefix(l, "INT(") && strings.Contains(l, "FALSE") && c.kind == parquet.Int64 && n < 0: // unsigned 64-bit past int64
			return strconv.FormatUint(uint64(n), 10)
		case strings.HasPrefix(l, "INT(32,FALSE") && n < 0:
			return int64(uint32(n))
		}
		return n
	case parquet.Int96: // the legacy timestamp: nanoseconds of the day, then the Julian day
		b := v.Bytes()
		if len(b) == 12 {
			nanos := int64(binary.LittleEndian.Uint64(b[:8]))
			days := int64(binary.LittleEndian.Uint32(b[8:])) - 2440588
			return trimTime(time.Unix(days*86400, nanos).UTC().Format("2006-01-02 15:04:05.000000000"))
		}
		return v.String()
	case parquet.Float:
		return float64(v.Float())
	case parquet.Double:
		return v.Double()
	}
	b := append([]byte{}, v.Bytes()...) // the reader reuses its buffers; not nil when it is empty, which a driver sends as NULL
	switch {
	case strings.HasPrefix(l, "DECIMAL"): // big-endian two's complement
		n := new(big.Int).SetBytes(b)
		if len(b) > 0 && b[0]&0x80 != 0 {
			n.Sub(n, new(big.Int).Lsh(big.NewInt(1), uint(len(b)*8)))
		}
		return scaled(n, c.scale)
	case l == "UUID" && len(b) == 16:
		return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
	case l == "STRING" && c.was == "instant":
		if t, err := time.Parse("2006-01-02 15:04:05-07:00", string(b)); err == nil {
			return instant(t.UTC())
		}
		return string(b)
	case l == "STRING" || l == "JSON" || l == "ENUM" || l == "UTF8":
		return string(b)
	}
	return b
}

// inDocument is v, a value of the column that is not NULL, for a field of a MongoDB document or a DynamoDB item: with the
// type that the file gives it, whatever a text looks like. id: the field is a MongoDB _id, whose text can be an ObjectId.
func (c pqCol) inDocument(v any, dialect string, id bool) any {
	mongo := dialect == "mongo"
	quoted := func(s string) any {
		b, _ := json.Marshal(s) // a string cannot fail
		return db.JSONValue(b)
	}
	if m, ok := v.(mixed); ok {
		if v = m.value(); m.was == export.MixedText && !utf8.Valid(m.b) { // a document has no such text
			v = m.b
		}
	}
	switch x := v.(type) {
	case int64:
		if mongo && (c.kind == parquet.Int32 || c.was == "int") && int64(int32(x)) == x {
			return int32(x)
		}
	case instant:
		if mongo { // it keeps milliseconds
			return db.JSONValue(fmt.Sprintf(`{"$date":{"$numberLong":"%d"}}`, time.Time(x).UnixMilli()))
		}
		return quoted(x.plain())
	case string:
		l := c.logical
		switch {
		case strings.HasPrefix(l, "DECIMAL"), c.kind == parquet.Int64 && strings.HasPrefix(l, "INT("): // that one is past int64
			if mongo {
				return db.JSONValue(`{"$numberDecimal":"` + x + `"}`)
			}
			return db.JSONValue(x)
		case l == "UUID" && mongo:
			return db.JSONValue(`{"$uuid":"` + x + `"}`)
		case l == "JSON" && json.Valid([]byte(x)):
			return db.JSONValue(x)
		case mongo && (c.was == "objectId" || id) && db.IsObjectID(x):
			if id && c.was == "" { // it is one where the collection has no text ids
				return x
			}
			return db.DocValue(`{"$oid":"` + x + `"}`)
		case mongo && id:
			if q, ok := db.QuotedID(x); ok {
				return q
			}
		}
		return quoted(x)
	}
	return v
}

func stamp(n int64, unit []string) time.Time {
	switch {
	case len(unit) == 2 && unit[1] == "MILLIS":
		return time.UnixMilli(n).UTC()
	case len(unit) == 2 && unit[1] == "NANOS":
		return time.Unix(0, n).UTC()
	}
	return time.UnixMicro(n).UTC()
}

// instant is a timestamp that the file calls a point in time; forColumn says what a column takes for it.
type instant time.Time

func (t instant) String() string { return t.plain() + "+00:00" }

// plain is the clock in UTC.
func (t instant) plain() string {
	return trimTime(time.Time(t).Format("2006-01-02 15:04:05.000000000"))
}

var chZoneRe = regexp.MustCompile(`DateTime(?:64)?\([^)]*'([^']+)'\)`)

// forColumn is t as text that a column of type typ reads as the same point in time; one without a zone gets the clock
// in UTC.
func (t instant) forColumn(typ, dialect string) any {
	l := strings.ToLower(typ)
	zoned := strings.Contains(l, "with time zone") || strings.Contains(l, "with local time zone") || strings.HasPrefix(l, "timestamptz") || strings.HasPrefix(l, "timestamp_tz") || strings.HasPrefix(l, "timestamp_ltz") || strings.HasPrefix(l, "datetimeoffset")
	switch {
	case dialect == "oracle" && zoned: // the session's format has a space in between
		return time.Time(t).Format("2006-01-02 15:04:05.000000000 -07:00")
	case dialect == "clickhouse" && strings.Contains(typ, "DateTime"):
		return t.forClickHouse(typ)
	case zoned, dialect == "bigquery" && l == "timestamp", hasAny(typ, textTypes):
		return t.String()
	}
	return t.plain()
}

// forClickHouse is t for a DateTime or DateTime64. The server reads a clock in the zone of the column or in its own, where an
// hour can come twice; seconds since 1970 are the same in every zone.
func (t instant) forClickHouse(typ string) any {
	at, n := time.Time(t), time.Time(t).Unix()
	if n < 0 && strings.Contains(typ, "DateTime64") {
		if m := chZoneRe.FindStringSubmatch(typ); m != nil {
			if loc, err := time.LoadLocation(m[1]); err == nil {
				at = at.In(loc)
			}
		}
		if at.Year() < 1900 { // before the type begins: Plan refuses the clock
			return trimTime(at.Format("2006-01-02 15:04:05.000000000"))
		}
		return db.Expr(fmt.Sprintf("fromUnixTimestamp64Nano(toInt64(%d))", at.UnixNano())) // as text, '-0.5' is read as 0.5
	}
	s := trimTime(fmt.Sprintf("%010d.%09d", n, at.Nanosecond())) // up to four digits are read as a year
	if len(s) > 10 && !strings.Contains(s, ".") {                // Plan takes more digits for a count of the column's fractions
		s += ".0"
	}
	return s
}

// trimTime drops trailing zeros of the fraction (and the point when nothing is left of it).
func trimTime(s string) string {
	if !strings.Contains(s, ".") {
		return s
	}
	return strings.TrimSuffix(strings.TrimRight(s, "0"), ".")
}

// scaled writes n / 10^scale as exact decimal text.
func scaled(n *big.Int, scale int) string {
	if scale <= 0 {
		return n.String()
	}
	neg := n.Sign() < 0
	digits := new(big.Int).Abs(n).String()
	for len(digits) <= scale {
		digits = "0" + digits
	}
	out := digits[:len(digits)-scale] + "." + digits[len(digits)-scale:]
	if neg {
		out = "-" + out
	}
	return out
}
