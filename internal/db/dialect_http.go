package db

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Dialects of the engines behind HTTP APIs: Athena (Trino SQL), Elasticsearch SQL, InfluxQL (InfluxDB 1.x and 2.x) and
// the SQL of InfluxDB 3 (DataFusion).
func init() {
	esc := ` ESCAPE '\'`
	text := func(e string) string { return "CAST(" + e + " AS VARCHAR)" }
	q := func(int) string { return "?" }
	RegisterDialect(Dialect{Name: "athena", Quote: quoteWith(`"`), Param: q, NowExpr: "current_timestamp", LikeTail: esc, LikeCast: true,
		NoDefaultKeyword: true, NoDefaultValues: true, CastText: text,
		Page: func(limit, offset int, _ bool) string { // Trino wants OFFSET first
			if limit <= 0 {
				return ""
			}
			t := ""
			if offset > 0 {
				t = " OFFSET " + strconv.Itoa(offset)
			}
			return t + " LIMIT " + strconv.Itoa(limit)
		}})
	RegisterDialect(Dialect{Name: "elasticsearch", Quote: quoteWith(`"`), Param: q, NowExpr: "NOW()", LikeTail: esc, LikeCast: true, CastText: text})
	RegisterDialect(Dialect{Name: "influxsql", Quote: quoteWith(`"`), Param: q, ILike: true, NowExpr: "now()", LikeCast: true, CastText: text})
	RegisterDialect(Dialect{Name: "influxql", Quote: InfluxQuote, Param: q, NowExpr: "now()", BackslashEscapes: true,
		Cond: func(col string, f Filter) (string, error) { return InfluxCond(col, "", f) }})
}

// InfluxQuote quotes an InfluxQL identifier: a backslash escapes in it.
func InfluxQuote(s string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(s) + `"`
}

// InfluxString is an InfluxQL string literal.
func InfluxString(s string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, "'", `\'`, "\n", `\n`).Replace(s) + "'"
}

var (
	influxNumber = regexp.MustCompile(`^[+-]?\d+(\.\d+)?$`)
	influxNow    = regexp.MustCompile(`(?i)^now\(\)(\s*[-+]\s*\d+(ns|u|µ|ms|s|m|h|d|w))?$`)
)

// InfluxCond renders one filter in InfluxQL, which has no LIKE, IN, BETWEEN or IS NULL: lists become OR, substring
// tests a regular expression. typ is the column's type: float, integer, boolean, string, tag or time; "" (unknown, for
// display) quotes everything but numbers.
func InfluxCond(col, typ string, f Filter) (string, error) {
	c := InfluxQuote(col)
	if typ == "time" || typ == "" && col == "time" {
		c = "time"
	}
	lit := func(v string) (string, error) {
		switch typ {
		case "float", "integer", "unsigned":
			if !influxNumber.MatchString(v) {
				return "", fmt.Errorf("%s is a number: %q is not", col, v)
			}
			return v, nil
		case "boolean":
			if b, err := strconv.ParseBool(strings.ToLower(v)); err == nil {
				return strconv.FormatBool(b), nil
			}
			return "", fmt.Errorf("%s is true or false, not %q", col, v)
		case "":
			if influxNumber.MatchString(v) {
				return v, nil
			}
		}
		if c == "time" && (influxNumber.MatchString(v) || influxNow.MatchString(v)) { // nanoseconds since 1970, or now() - 1h
			return v, nil
		}
		return InfluxString(v), nil
	}
	list := func(op, join string) (string, error) {
		var parts []string
		for _, v := range SplitList(f.Value) {
			l, err := lit(v)
			if err != nil {
				return "", err
			}
			parts = append(parts, c+" "+op+" "+l)
		}
		return "(" + strings.Join(parts, join) + ")", nil
	}
	re := func(op, before, after string) (string, error) {
		switch typ {
		case "", "string", "tag":
		default:
			return "", fmt.Errorf("%s only works on tags and text fields; %s is %s", f.Op, col, typ)
		}
		if strings.Contains(f.Value, "\n") {
			return "", fmt.Errorf("%s cannot search for a line break", f.Op)
		}
		return c + " " + op + " /" + before + strings.ReplaceAll(regexp.QuoteMeta(f.Value), "/", `\/`) + after + "/", nil
	}
	if c == "time" && (f.Op == "<>" || f.Op == "IN" || f.Op == "NOT IN") { // it reads time from ANDed ranges only, and drops the rest silently
		return "", fmt.Errorf("InfluxQL cannot filter time with %s: use a range", f.Op)
	}
	switch f.Op {
	case "=", "<", ">", "<=", ">=":
		v, err := lit(f.Value)
		return c + " " + f.Op + " " + v, err
	case "<>":
		v, err := lit(f.Value)
		return c + " != " + v, err
	case "IN":
		return list("=", " OR ")
	case "NOT IN":
		return list("!=", " AND ")
	case "BETWEEN":
		lo, hi, err := SplitBetween(f.Value)
		if err != nil {
			return "", err
		}
		a, err := lit(lo)
		if err != nil {
			return "", err
		}
		b, err := lit(hi)
		return "(" + c + " >= " + a + " AND " + c + " <= " + b + ")", err
	case "Contains":
		return re("=~", "", "")
	case "Not contains":
		return re("!~", "", "")
	case "Has prefix":
		return re("=~", "^", "")
	case "Has suffix":
		return re("=~", "", "$")
	}
	return "", fmt.Errorf("InfluxQL has no %s", f.Op)
}

// InfluxSQLInsert tells an SQL INSERT from line protocol (INSERT weather,city=Oslo temp=21.5) in InfluxDB 3's dialect.
var InfluxSQLInsert = regexp.MustCompile(`(?is)^INSERT\s+INTO\s+\S+\s*(\([^)]*\)\s*)?(VALUES|SELECT)\b`)

// influxRegexEnd is the index after the /regular expression/ that starts at i, or 0 when the slash is a division.
// InfluxQL reads one only after =~ or !~ and after FROM; anywhere else the text stays code, which can only make a
// statement look like more of a write, never less.
func influxRegexEnd(s string, i int) int {
	j := i
	for j > 0 && (s[j-1] == ' ' || s[j-1] == '\t' || s[j-1] == '\n' || s[j-1] == '\r') {
		j--
	}
	if !(j > 1 && s[j-1] == '~' && (s[j-2] == '=' || s[j-2] == '!')) && !(j > 4 && strings.EqualFold(s[j-4:j], "FROM") && !isWord(s[j-5])) {
		return 0
	}
	for k := i + 1; k < len(s) && s[k] != '\n'; k++ {
		if s[k] == '\\' {
			k++
		} else if s[k] == '/' {
			return k + 1
		}
	}
	return 0
}

var (
	athenaInt = regexp.MustCompile(`^[+-]?\d+$`)
	athenaNum = regexp.MustCompile(`^[+-]?(\d+(\.\d*)?|\.\d+)([eE][+-]?\d+)?$`)
)

// AthenaLiteral writes a filter value as a literal of the column's (Hive) type. A value that does not fit stays text, and
// Athena's own message says what is wrong.
func AthenaLiteral(typ, v string) string {
	t, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(typ)), "(")
	text := "'" + strings.ReplaceAll(v, "'", "''") + "'"
	switch t {
	case "tinyint", "smallint", "int", "integer", "bigint", "numeric": // numeric: an aggregate, whatever its type
		if athenaInt.MatchString(v) {
			return v
		}
		if athenaNum.MatchString(v) {
			return "DECIMAL " + text
		}
	case "decimal":
		if athenaNum.MatchString(v) && !strings.ContainsAny(v, "eE") {
			return "DECIMAL " + text
		}
	case "float", "real", "double":
		if athenaNum.MatchString(v) {
			return "DOUBLE " + text
		}
	case "boolean":
		if b, err := strconv.ParseBool(strings.ToLower(v)); err == nil {
			return strconv.FormatBool(b)
		}
	case "date":
		return "DATE " + text
	case "timestamp":
		return "TIMESTAMP " + text
	}
	return text
}
