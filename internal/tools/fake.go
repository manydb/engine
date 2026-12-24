package tools

import (
	"context"
	"fmt"
	"math"
	"math/rand/v2"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"manydb/internal/db"
)

var words = strings.Fields("alpha bravo cedar delta ember fjord grove harbor iris juniper kilo lumen maple nova onyx pearl quartz river sable tundra")

// intMax is the largest value of the integer type x (unsigned halves are not worth the guess).
func intMax(dialect, x string) int64 {
	switch {
	case dialect == "clickhouse" && strings.Contains(x, "int8"): // eight bytes on PostgreSQL
		return 127
	case dialect == "clickhouse" && strings.Contains(x, "int16"):
		return 1<<15 - 1
	case strings.Contains(x, "tinyint"):
		return 127
	case strings.Contains(x, "smallint"):
		return 1<<15 - 1
	case strings.Contains(x, "mediumint"):
		return 1<<23 - 1
	}
	return 1<<31 - 1
}

func pkBase(hi int64, n int, seed int64) int64 {
	if room := hi - int64(n) - 1; room > 1_000_000 {
		x := uint64(seed) * 0x9e3779b97f4a7c15 // seeds that follow each other start far from each other
		return 1_000_000 + int64((x^x>>32)%uint64(room-1_000_000+1))
	}
	return 0
}

// FakeFor plans n rows of made-up values for the table ref. Its unique indexes and what is in the table are read first, so that no
// value comes twice. A collection without a field to make up is refused: it has no documents that show any.
func FakeFor(ctx context.Context, sess db.Session, ref db.ObjRef, cols []db.Column, n int, seed int64) ([]db.Change, error) {
	dialect := sess.Caps().Dialect
	idxs, _ := sess.Indexes(ctx, ref) // without them the server is the one that says no
	f := newFaker(dialect, cols, idxs, n, seed)
	if f.missing != "" && n > 1 {
		if ddl, err := sess.DDL(ctx, ref); err != nil || !sparseRe.MatchString(ddl) {
			return nil, fmt.Errorf("%s has a unique index on %s, a field that fake data leaves out: only one document can be without it", ref.Name, f.missing)
		}
	}
	taken(ctx, sess, ref, f.cols, f.unique)
	changes, err := f.rows(ref.Name, n)
	if err != nil {
		return nil, err
	}
	for i := range changes {
		changes[i].ObjRef = ref
		if db.DocumentJSON(dialect) && len(changes[i].Set) == 0 {
			return nil, fmt.Errorf("%s has no documents that show which fields to fill: insert one first", ref.Name)
		}
	}
	return changes, nil
}

var sparseRe = regexp.MustCompile(`"?sparse"?: ?true`)

// faker makes rows with values that fit each column's type in the given dialect. Columns the server fills itself are skipped:
// generated, identity / auto-increment / serial, and a primary key with a default. The same seed gives the same values
// (timestamps are relative to now) as long as they are not in the table.
type faker struct {
	dialect string
	cols    []db.Column
	rng     *rand.Rand
	now     time.Time
	unique  []*distinct
	missing string // see uniqueKeys
}

func newFaker(dialect string, cols []db.Column, idxs []db.Index, n int, seed int64) *faker {
	f := &faker{dialect: dialect, cols: slices.Clone(cols), rng: rand.New(rand.NewPCG(uint64(seed), 0x57ebd)), now: time.Now().Truncate(time.Second)}
	size := func(i int) (int64, bool) {
		r := &draw{Rand: rand.New(rand.NewPCG(1, 1)), counting: true, size: 1}
		v := f.value(i, r)
		return r.size, v != nil && v != db.Null
	}
	keys, missing := uniqueKeys(dialect, f.cols, idxs, size)
	f.unique, f.missing = distinctOf(keys, size, n, seed), missing
	return f
}

func serverFills(dialect string, col db.Column) bool {
	x, extra := strings.ToLower(col.Type), strings.ToLower(col.Extra)
	serial := strings.Contains(x, "serial") || strings.Contains(extra, "serial") || strings.Contains(extra, "auto_increment") || strings.Contains(extra, "identity")
	return serial || col.Generated() || col.PK && col.HasDef || dialect == "mssql" && (x == "timestamp" || x == "rowversion")
}

// rows returns n Insert changes, ObjRef left to the caller. table is for the error.
func (f *faker) rows(table string, n int) ([]db.Change, error) {
	var out []db.Change
	free := &draw{Rand: f.rng}
	for i := 0; i < n; i++ {
		vals := make([]any, len(f.cols))
		for _, d := range f.unique {
			if !d.next(vals, f.value, f.rng) {
				return nil, d.full(table, f.cols, i, n)
			}
		}
		c := db.Change{Kind: db.Insert}
		for j, col := range f.cols {
			if vals[j] == nil {
				vals[j] = f.value(j, free)
			}
			if vals[j] != nil {
				c.Set = append(c.Set, db.KeyVal{Col: col.Name, Val: vals[j]})
			}
		}
		out = append(out, c)
	}
	return out, nil
}

// value is a value for column i, nil when it is left out.
func (f *faker) value(i int, r *draw) any {
	col := f.cols[i]
	if serverFills(f.dialect, col) {
		return nil
	}
	if f.dialect == "mongo" || f.dialect == "partiql" {
		return fakeField(r, f.now, col)
	}
	v := fakeValue(r, f.now, f.dialect, strings.ToLower(col.Type), col.Type)
	if v != nil {
		return v
	}
	switch {
	case col.HasDef, db.DocumentJSON(f.dialect): // a document does without the field
		return nil
	case col.Nullable:
		return db.Null
	}
	return fakeText(r, 0) // a type of the user's own: the server says what it wants
}

// fakeField is a value of the type that a field of a MongoDB document or a DynamoDB item has.
// nil leaves the field out: a list, a nested document, or a MongoDB _id that the driver makes.
func fakeField(rng *draw, now time.Time, col db.Column) any {
	small := func() int64 { return int64(rng.IntN(rng.wide(1000, 1<<31-1))) }
	switch col.Type {
	case "string", "S":
		return fakeText(rng, 0)
	case "int32", "int64", "N":
		return small()
	case "decimal":
		return fmt.Sprintf("%d.%02d", small(), rng.IntN(100))
	case "double":
		return fakeValue(rng, now, "", "double", "")
	case "uuid":
		return fakeValue(rng, now, "", "uuid", "")
	case "binData", "B":
		return fakeValue(rng, now, "", "bytes", "")
	case "bool", "BOOL", "date", "objectId":
		switch {
		case col.PK:
			return nil
		case col.Type == "objectId":
			return fmt.Sprintf("%08x%016x", rng.Uint32(), rng.Uint64())
		}
		return fakeValue(rng, now, "", strings.ToLower(col.Type), "")
	}
	return nil
}

var (
	typeSize  = regexp.MustCompile(`\(\s*(\d+)(?:\s*,\s*(-?\d+))?`)
	quoted    = regexp.MustCompile(`'((?:[^']|'')*)'`)
	otherInts = regexp.MustCompile(`point|interval|print|range|[<\[]`)
)

func wholeNumber(x string) bool { return strings.Contains(x, "int") && !otherInts.MatchString(x) }

// fakeText is a word and a number, or random letters where that does not fit into max characters (0 = no limit).
func fakeText(rng *draw, max int) string {
	letters := rng.counting && max > 0 && max < len("juniper 999999999") // counted once, not for a word that is thrown away
	s := ""
	if !letters {
		s = fmt.Sprintf("%s %d", words[rng.IntN(len(words))], rng.IntN(rng.wide(1000, 1_000_000_000)))
	}
	if letters || max > 0 && len(s) > max {
		b := make([]byte, max)
		for i := range b {
			b[i] = byte('a' + rng.IntN(26))
		}
		return string(b)
	}
	return s
}

// fakeValue is a value for type x (lower case; typ is as the server spells it), nil when the type is not known.
func fakeValue(rng *draw, now time.Time, dialect, x, typ string) any {
	for _, w := range []string{"nullable(", "lowcardinality("} { // ClickHouse
		if strings.HasPrefix(x, w) {
			return fakeValue(rng, now, dialect, strings.TrimSuffix(x[len(w):], ")"), strings.TrimSuffix(typ[len(w):], ")"))
		}
	}
	has := func(parts ...string) bool {
		for _, p := range parts {
			if strings.Contains(x, p) {
				return true
			}
		}
		return false
	}
	size, scale := -1, 0
	if m := typeSize.FindStringSubmatch(x); m != nil {
		size, _ = strconv.Atoi(m[1])
		scale, _ = strconv.Atoi(m[2])
	}
	p := func() string { return fmt.Sprintf("%d,%d", rng.IntN(100), rng.IntN(100)) }
	name, _, _ := strings.Cut(x, "(")
	name, _, _ = strings.Cut(name, " ")
	switch {
	case dialect == "elasticsearch" && (x == "long" || x == "unsigned_long" || x == "short" || x == "byte"):
		return int64(rng.IntN(100))
	case dialect == "elasticsearch" && x == "keyword":
		return fakeText(rng, 0)
	case dialect == "elasticsearch" && x == "date": // the default format wants the T
		return now.Add(-time.Duration(rng.IntN(365*24)) * time.Hour).UTC().Format(time.RFC3339)
	case strings.HasPrefix(x, "enum") || strings.HasPrefix(x, "set("):
		opts := quoted.FindAllStringSubmatch(typ, -1)
		if len(opts) == 0 {
			return nil
		}
		return strings.ReplaceAll(opts[rng.IntN(len(opts))][1], "''", "'")
	case strings.HasSuffix(x, "[]"):
		if dialect == "duckdb" {
			return "[]"
		}
		return "{}"
	case has("<") || strings.HasPrefix(x, "array") || strings.HasPrefix(x, "map(") || strings.HasPrefix(x, "tuple("):
		return nil
	case strings.HasSuffix(name, "multirange"):
		return "{}"
	case strings.HasSuffix(name, "range"):
		return "empty"
	case has("interval"):
		return fmt.Sprintf("%d days", rng.IntN(rng.wide(30, 10_000))+1)
	case name == "bit" || name == "varbit":
		if dialect == "mssql" {
			return rng.IntN(2) == 0
		}
		if size < 1 {
			size = 1
		}
		if dialect == "mysql" {
			return int64(rng.IntN(1 << min(size, 16)))
		}
		return fmt.Sprintf("%0*b", size, rng.IntN(1<<min(size, 16)))
	case name == "year":
		return int64(now.Year() - rng.IntN(rng.wide(30, 100)))
	case name == "oid":
		return int64(rng.IntN(rng.wide(1000, 1<<31-1)) + 1)
	case wholeNumber(x):
		return int64(rng.IntN(rng.wide(int(min(1000, intMax(dialect, x))), int(intMax(dialect, x))+1)))
	case has("bool"):
		return rng.IntN(2) == 0
	case has("numeric", "decimal", "number"):
		if size < 0 {
			return float64(rng.IntN(rng.wide(100_000, 1_000_000_000))) / 100
		}
		units := rng.IntN(int(math.Pow10(max(min(size, rng.wide(scale+3, 9), 9), 1)))) // up to 3 digits before the point, within the precision
		if s := strconv.Itoa(units); scale > 9 {                                       // written out: a float would show 1e-10
			return "0." + strings.Repeat("0", max(scale-len(s), 0)) + s
		}
		return float64(units) / math.Pow10(scale)
	case has("float", "double", "real", "money"):
		return float64(rng.IntN(rng.wide(100_000, 1_000_000))) / 100 // what a real, which keeps 7 digits, tells apart
	case has("json"):
		if rng.counting {
			return fmt.Sprintf(`{"n": %d}`, rng.IntN(1_000_000_000))
		}
		return "{}"
	case x == "xml":
		return "<a/>"
	case has("uuid", "uniqueidentifier"):
		return fmt.Sprintf("%08x-%04x-4%03x-a%03x-%012x", rng.Uint32(), rng.Uint32()&0xffff, rng.Uint32()&0xfff, rng.Uint32()&0xfff, rng.Uint64()&0xffffffffffff)
	case rng.counting && x == "date" && dialect != "" && dialect != "oracle": // a day, from the last hundred years
		y, m, d := now.Date()
		return time.Date(y, m, d-rng.IntN(36_500), 0, 0, 0, 0, time.UTC)
	case rng.counting && strings.HasPrefix(x, "smalldatetime"): // keeps no seconds
		return now.UTC().Truncate(time.Minute).Add(-time.Duration(rng.IntN(5_000_000)) * time.Minute)
	case rng.counting && (has("timestamp", "datetime") || strings.HasPrefix(x, "date")): // UTC: no hour comes twice in autumn
		return now.UTC().Add(-time.Duration(rng.IntN(300_000_000)) * time.Second)
	case has("timestamp", "datetime") || strings.HasPrefix(x, "date") || strings.HasPrefix(x, "smalldatetime"):
		return now.Add(-time.Duration(rng.IntN(30*24*3600)) * time.Second)
	case strings.HasPrefix(x, "time"):
		return fmt.Sprintf("%02d:%02d:%02d", rng.IntN(24), rng.IntN(60), rng.IntN(60))
	case name == "inet" || name == "inet4" || name == "ipv4":
		return fmt.Sprintf("10.%d.%d.%d", rng.IntN(256), rng.IntN(256), rng.IntN(254)+1)
	case name == "inet6" || name == "ipv6":
		return fmt.Sprintf("2001:db8::%x", rng.IntN(65535)+1)
	case name == "cidr":
		return fmt.Sprintf("10.%d.%d.0/24", rng.IntN(256), rng.IntN(256))
	case name == "macaddr":
		return fmt.Sprintf("02:00:00:%02x:%02x:%02x", rng.IntN(256), rng.IntN(256), rng.IntN(256))
	case name == "macaddr8":
		return fmt.Sprintf("02:00:00:ff:fe:%02x:%02x:%02x", rng.IntN(256), rng.IntN(256), rng.IntN(256))
	case dialect == "mysql" && (name == "point" || name == "geometry"):
		return db.Expr("ST_GeomFromText('POINT(" + strings.Replace(p(), ",", " ", 1) + ")')")
	case dialect == "mysql" && name == "linestring":
		return db.Expr("ST_GeomFromText('LINESTRING(0 0, " + strings.Replace(p(), ",", " ", 1) + ")')")
	case dialect == "mysql" && name == "polygon":
		return db.Expr(fmt.Sprintf("ST_GeomFromText('POLYGON((0 0, %d 0, 0 %d, 0 0))')", rng.IntN(100)+1, rng.IntN(100)+1))
	case name == "point":
		return "(" + p() + ")"
	case name == "line":
		return fmt.Sprintf("{1,-1,%d}", rng.IntN(100))
	case name == "lseg", name == "path", name == "polygon":
		return "((" + p() + "),(" + p() + "))"
	case name == "box":
		return "(" + p() + "),(" + p() + ")"
	case name == "circle":
		return "<(" + p() + ")," + strconv.Itoa(rng.IntN(100)+1) + ">"
	case has("blob", "binary", "bytea", "bytes", "image") || name == "raw":
		b := make([]byte, 8)
		if size > 0 && size < 8 {
			b = b[:size]
		}
		for i := range b {
			b[i] = byte(rng.IntN(256))
		}
		return b
	case x == `"char"`:
		return fakeText(rng, 1)
	case x == "", has("char", "text", "clob", "string", "ascii"), name == "name", name == "tsvector":
		return fakeText(rng, size)
	}
	return nil
}
