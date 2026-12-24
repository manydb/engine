package tools

import (
	"fmt"
	"math"
	"math/rand/v2"
	"regexp"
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
		return 1_000_000 + int64(uint64(seed)%uint64(room-1_000_000+1))
	}
	return 0
}

// FakeFor is FakeRows for the table ref. A collection without a field to make up is refused: it has no documents that show any.
func FakeFor(ref db.ObjRef, dialect string, cols []db.Column, n int, seed int64) ([]db.Change, error) {
	changes := FakeRows(dialect, cols, n, seed)
	for i := range changes {
		changes[i].ObjRef = ref
		if db.DocumentJSON(dialect) && len(changes[i].Set) == 0 {
			return nil, fmt.Errorf("%s has no documents that show which fields to fill: insert one first", ref.Name)
		}
	}
	return changes, nil
}

// FakeRows returns n Insert changes (ObjRef left to the caller) with values that fit each column's type in the
// given dialect. Columns the server fills itself are skipped: generated, identity / auto-increment / serial, and a
// primary key with a default. The same seed gives the same values (timestamps are relative to now).
func FakeRows(dialect string, cols []db.Column, n int, seed int64) []db.Change {
	rng := rand.New(rand.NewPCG(uint64(seed), 0x57ebd))
	now := time.Now().Truncate(time.Second)
	var out []db.Change
	for i := 0; i < n; i++ {
		c := db.Change{Kind: db.Insert}
		for _, col := range cols {
			x := strings.ToLower(col.Type)
			extra := strings.ToLower(col.Extra)
			serial := strings.Contains(x, "serial") || strings.Contains(extra, "serial") || strings.Contains(extra, "auto_increment") || strings.Contains(extra, "identity")
			if serial || col.Generated() || col.PK && col.HasDef || dialect == "mssql" && (x == "timestamp" || x == "rowversion") {
				continue
			}
			var v any
			if dialect == "mongo" || dialect == "partiql" {
				if v = fakeField(rng, now, col, pkBase(1<<31-1, n, seed)+int64(i)+1); v != nil {
					c.Set = append(c.Set, db.KeyVal{Col: col.Name, Val: v})
				}
				continue
			}
			if col.PK && wholeNumber(x) {
				// a seeded offset keeps clear of the 1..N ids a table usually already has; tiny types wrap and the insert fails loudly
				hi := intMax(dialect, x)
				v = (pkBase(hi, n, seed) + int64(i) + 1) % (hi + 1)
			} else if v = fakeValue(rng, now, dialect, x, col.Type); v == nil {
				switch {
				case col.HasDef, db.DocumentJSON(dialect): // a document does without the field
					continue
				case col.Nullable:
					v = db.Null
				default: // a type of the user's own: the server says what it wants
					v = fakeText(rng, 0)
				}
			}
			c.Set = append(c.Set, db.KeyVal{Col: col.Name, Val: v})
		}
		out = append(out, c)
	}
	return out
}

// fakeField is a value of the type that a field of a MongoDB document or a DynamoDB item has, key a number no other row has.
// nil leaves the field out: a list, a nested document, or a MongoDB _id that the driver makes.
func fakeField(rng *rand.Rand, now time.Time, col db.Column, key int64) any {
	small := func() any { return int64(rng.IntN(1000)) }
	if col.PK {
		small = func() any { return key }
	}
	switch col.Type {
	case "string", "S":
		if col.PK {
			return fmt.Sprintf("%s %d", words[rng.IntN(len(words))], key)
		}
		return fakeText(rng, 0)
	case "int32", "int64", "N":
		return small()
	case "decimal":
		return fmt.Sprintf("%d.%02d", small(), rng.IntN(100))
	case "double":
		if col.PK {
			return float64(key)
		}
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
func fakeText(rng *rand.Rand, max int) string {
	s := fmt.Sprintf("%s %d", words[rng.IntN(len(words))], rng.IntN(1000))
	if max > 0 && len(s) > max {
		b := make([]byte, max)
		for i := range b {
			b[i] = byte('a' + rng.IntN(26))
		}
		return string(b)
	}
	return s
}

// fakeValue is a value for type x (lower case; typ is as the server spells it), nil when the type is not known.
func fakeValue(rng *rand.Rand, now time.Time, dialect, x, typ string) any {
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
		return fmt.Sprintf("%d days", rng.IntN(30)+1)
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
		return int64(now.Year() - rng.IntN(30))
	case name == "oid":
		return int64(rng.IntN(1000) + 1)
	case wholeNumber(x):
		return int64(rng.IntN(int(min(1000, intMax(dialect, x)))))
	case has("bool"):
		return rng.IntN(2) == 0
	case has("numeric", "decimal", "number"):
		if size < 0 {
			return float64(rng.IntN(100000)) / 100
		}
		units := rng.IntN(int(math.Pow10(max(min(size, scale+3, 9), 1)))) // up to 3 digits before the point, within the precision
		if s := strconv.Itoa(units); scale > 9 {                          // written out: a float would show 1e-10
			return "0." + strings.Repeat("0", max(scale-len(s), 0)) + s
		}
		return float64(units) / math.Pow10(scale)
	case has("float", "double", "real", "money"):
		return float64(rng.IntN(100000)) / 100
	case has("json"):
		return "{}"
	case x == "xml":
		return "<a/>"
	case has("uuid", "uniqueidentifier"):
		return fmt.Sprintf("%08x-%04x-4%03x-a%03x-%012x", rng.Uint32(), rng.Uint32()&0xffff, rng.Uint32()&0xfff, rng.Uint32()&0xfff, rng.Uint64()&0xffffffffffff)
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
