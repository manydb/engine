package clickhouse

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"manydb/internal/db"
)

// misfit counts the values of a column that its new type would hold as other values, and names one: ClickHouse wraps
// numbers, moves dates and cuts digits off without an error, and leaves the number of an Enum member that is gone.
func (s *session) misfit(ctx context.Context, c *db.Conversion) error {
	types, err := s.rows(ctx, "SELECT type, toTypeName(defaultValueOfTypeName("+dialect.Literal(c.Type)+")) FROM system.columns WHERE database = ? AND table = ? AND name = ?", s.dbOf(c.Ref), c.Ref.Name, c.Column)
	if err != nil || len(types) != 1 {
		return err
	}
	from, to := str(types[0][0]), str(types[0][1]) // as the server spells them: INT is Int32, and every Enum member has its number
	x := dialect.Quote(c.Column)
	where := lost(x, from, to, 0)
	if where == "" {
		return nil
	}
	becomes := "''"
	if !strings.HasPrefix(baseType(to), "Enum") { // the member may not exist
		becomes = "ifNull(toString(" + castTo(x, to) + "), 'NULL')"
	}
	rows, err := s.rows(ctx, fmt.Sprintf("SELECT count(), min(toString(%s)), argMin(%s, toString(%s)) FROM %s WHERE %s", x, becomes, x, dialect.QualifiedName(c.Ref), where))
	if err != nil || rows[0][0] == uint64(0) {
		return err
	}
	msg := fmt.Sprintf("%d rows hold a value that %s cannot hold", rows[0][0], to)
	if rows[0][0] == uint64(1) {
		msg = "1 row holds a value that " + to + " cannot hold"
	}
	if !c.Hide {
		msg += ", such as " + brief(str(rows[0][1]))
		if new := str(rows[0][2]); new != "" {
			msg += ", which would become " + brief(new)
		}
	}
	return fmt.Errorf("%s (to change them on purpose, run the ALTER TABLE in the SQL editor)", msg)
}

func brief(s string) string {
	if r := []rune(s); len(r) > 60 {
		return string(r[:60]) + "…"
	}
	return s
}

func castTo(x, typ string) string { return "_CAST(" + x + ", " + dialect.Literal(typ) + ")" }

var (
	intRe     = regexp.MustCompile(`^U?Int\d+$`)
	fieldRe   = regexp.MustCompile("^(\\w+|`[^`]*`) +(.+)$")
	memberNum = regexp.MustCompile(`= *(-?\d+)`)
)

// kindOf groups the types that lost treats alike.
func kindOf(t string) string {
	switch {
	case intRe.MatchString(t), t == "Bool", t == "IPv4":
		return "int"
	case strings.HasPrefix(t, "Enum"):
		return "enum"
	case t == "Float32", t == "Float64":
		return "float"
	case strings.HasPrefix(t, "Decimal("):
		return "decimal"
	case isDate(t):
		return "day"
	case strings.HasPrefix(t, "DateTime"):
		return "clock"
	case t == "String", strings.HasPrefix(t, "FixedString("):
		return "text"
	}
	return ""
}

// members are the names of an Enum, quoted, with their numbers.
func members(enum string) map[string]string {
	names, out := enumNameRe.FindAllString(enum, -1), map[string]string{}
	for i, m := range memberNum.FindAllStringSubmatch(enumNameRe.ReplaceAllString(enum, ""), -1) {
		if i < len(names) {
			out[names[i]] = m[1]
		}
	}
	return out
}

// number is the exact number behind a value.
func number(x, t string) string {
	switch {
	case t == "Bool":
		return "toUInt8(" + x + ")"
	case t == "IPv4", t == "DateTime", strings.HasPrefix(t, "DateTime("):
		return "toUInt32(" + x + ")"
	case strings.HasPrefix(t, "DateTime64"):
		return "toDecimal128(" + x + ", 9)"
	case strings.HasPrefix(t, "Enum"), isDate(t):
		return "toInt32(" + x + ")"
	}
	return x
}

func replaceAll(x, re, with string) string {
	return "replaceRegexpAll(" + x + ", " + dialect.Literal(re) + ", " + dialect.Literal(with) + ")"
}

// plain is a number or a time as text, without the zeros at the end of its fraction.
func plain(x string) string { return replaceAll("toString("+x+")", `(\.[0-9]*[1-9])0+$|\.0*$`, `\1`) }

// bare is plain without a plus sign and zeros in front, for text that somebody wrote.
func bare(x string) string { return replaceAll(plain(x), `^\+?(-?)0*`, `\1`) }

// digits is a date or time as its digits only: 2024-1-5 and 20240105 are the same.
func digits(x string) string {
	return replaceAll(replaceAll(plain(x), `\b([0-9])\b`, `0\1`), `[^0-9]`, "")
}

// lost is a condition that holds for the values of the column or expression x, of type from, that are not the same value
// any more as a to; "" when that cannot happen, or when the server's own cast fails on every such value. A NULL is never lost.
func lost(x, from, to string, depth int) string {
	cond := changed(x, from, to, depth)
	if strings.Contains(to[:len(to)-len(strings.TrimPrefix(strings.TrimPrefix(to, "LowCardinality("), "Nullable("))], "Nullable(") && kindOf(baseType(from)) == "text" && kindOf(baseType(to)) != "text" {
		return either(cond, "("+x+" IS NOT NULL AND "+castTo(x, to)+" IS NULL)") // text that does not parse is no error there
	}
	return cond
}

// changed is lost without the values that become NULL.
func changed(x, from, to string, depth int) string {
	from0, f, t := from, baseType(from), baseType(to)
	c := castTo(x, to)
	when := func(format string, args ...any) string { return "ifNull(" + fmt.Sprintf(format, args...) + ", 0)" }
	hasE := func(x string) string { return "position(toString(" + x + "), 'e') > 0" }
	fk, tk := kindOf(f), kindOf(t)
	switch {
	case f == t || t == "String":
		return ""
	case fk == "text":
		return lostText(x, c, t, tk, when)
	case fk == "enum" && tk == "enum": // the server keeps the number and looks at no name
		var gone []string
		for name, num := range members(f) {
			if members(t)[name] == "" {
				gone = append(gone, num)
			}
		}
		if len(gone) == 0 {
			return ""
		}
		slices.Sort(gone)
		return when("%s IN (%s)", number(x, f), strings.Join(gone, ", "))
	case tk == "enum" && fk != "":
		var nums []string
		for _, num := range members(t) {
			nums = append(nums, num)
		}
		slices.Sort(nums)
		return when("toString(%s) NOT IN ('%s')", number(x, f), strings.Join(nums, "', '"))
	case fk == "float" && tk == "float": // 0.1 stays 0.1, although the nearest Float32 is another number
		return when("%s != %s AND toString(%s) != toString(%s)", x, c, x, c)
	case fk == "float" && tk == "decimal":
		return when("%s != 0 AND %s != %s AND NOT (%s AND toFloat64(%s) = %s)", x, plain(x), plain(c), hasE(x), c, x)
	case fk == "decimal" && tk == "float":
		return when("%s != %s AND NOT (%s AND ifNull(accurateCastOrNull(%s, %s) = %s, 0))", plain(x), plain(c), hasE(c), c, dialect.Literal(f), x)
	case fk == "decimal" && (tk == "decimal" || tk == "int") || fk == "int" && tk == "decimal":
		return when("%s != %s", plain(number(x, f)), plain(number(c, t)))
	case fk == "day" && tk == "day":
		return when("toString(%s) != toString(%s)", x, c)
	case fk == "day" && tk == "clock":
		return when("toString(%s) != toString(toDate32(%s))", x, c)
	case fk == "clock" && tk == "day":
		return when("%s != concat(toString(%s), ' 00:00:00')", plain(x), c)
	case fk != "" && tk != "" && tk != "text":
		return when("%s != %s", number(x, f), number(c, t))
	}
	if cond, ok := lostInside(x, f, t, depth); ok {
		return cond
	}
	return when("toString(%s) != toString(%s)", castTo(c, from0), x)
}

// lostText is lost for text, which can be written in more ways than one: 05 fits a number, and 300 does not fit a UInt8.
func lostText(x, c, t, kind string, when func(string, ...any) string) string {
	s := "toString(" + x + ")"
	switch {
	case t == "Bool", t == "IPv4", kind == "enum", kind == "text":
		return "" // the server refuses what it cannot keep
	case kind == "int":
		wide := "toInt256"
		if strings.HasPrefix(t, "U") {
			wide = "toUInt256"
		}
		return when("%s IS NOT NULL AND ifNull(%sOrNull(%s) != %s(%s), 1)", x, wide, s, wide, c)
	case kind == "decimal":
		return when("%s != %s AND toFloat64OrNull(%s) != 0 AND NOT (position(lower(%s), 'e') > 0 AND toFloat64OrNull(%s) = toFloat64(%s))", bare(s), bare(c), s, s, s, c)
	case kind == "float":
		exact := 15 // so many digits always come back as they were
		if t == "Float32" {
			exact = 6
		}
		sig := replaceAll(replaceAll(replaceAll("lower("+s+")", `e.*`, ""), `[^0-9]`, ""), `^0+|0+$`, "")
		return when("%s != %s AND NOT match(%s, '(?i)nan|inf') AND (isInfinite(%s) OR %s = 0 AND %s != '' OR length(%s) > %d)", bare(s), bare(c), s, c, c, sig, sig, exact)
	case kind == "day":
		return when("%s != %s AND %s != concat(%s, '000000')", digits(s), digits(c), digits(s), digits(c))
	case kind == "clock":
		return when("%s != %s AND concat(%s, '000000') != %s AND %s != %s", digits(s), digits(c), digits(s), digits(c), plain(s), plain(number(c, t)))
	case isContainer(t):
		return when("%s != %s", replaceAll(s, `\s`, ""), replaceAll("toString("+c+")", `\s`, ""))
	}
	return ""
}

// lostInside is lost for the values inside an array, a map or a tuple; ok is false for other types and for tuples whose
// fields have other names, which the server fills by name.
func lostInside(x, f, t string, depth int) (cond string, ok bool) {
	args := func(t, word string) []string {
		if !strings.HasPrefix(t, word+"(") {
			return nil
		}
		return splitKey(t[len(word)+1 : len(t)-1])
	}
	v := fmt.Sprintf("_manydb%d", depth)
	if a, b := args(f, "Array"), args(t, "Array"); len(a) == 1 && len(b) == 1 {
		if cond = lost(v, a[0], b[0], depth+1); cond != "" {
			cond = "arrayExists(" + v + " -> " + cond + ", " + x + ")"
		}
		return cond, true
	}
	if a, b := args(f, "Map"), args(t, "Map"); len(a) == 2 && len(b) == 2 {
		if cond = either(lost(v+"k", a[0], b[0], depth+1), lost(v+"v", a[1], b[1], depth+1)); cond != "" {
			cond = "arrayExists((" + v + "k, " + v + "v) -> " + cond + ", mapKeys(" + x + "), mapValues(" + x + "))"
		}
		return cond, true
	}
	a, b := args(f, "Tuple"), args(t, "Tuple")
	if len(a) == 0 || len(a) != len(b) {
		return "", false
	}
	var conds []string
	for i := range a {
		an, at := field(a[i])
		bn, bt := field(b[i])
		if an != bn && an != "" && bn != "" {
			return "", false
		}
		conds = append(conds, lost(fmt.Sprintf("tupleElement(%s, %d)", x, i+1), at, bt, depth))
	}
	return either(conds...), true
}

// field takes "name Type" of a tuple apart.
func field(s string) (name, typ string) {
	if m := fieldRe.FindStringSubmatch(s); m != nil {
		return m[1], m[2]
	}
	return "", s
}

func either(conds ...string) string {
	var some []string
	for _, c := range conds {
		if c != "" {
			some = append(some, c)
		}
	}
	if len(some) < 2 {
		return strings.Join(some, "")
	}
	return "(" + strings.Join(some, " OR ") + ")"
}
