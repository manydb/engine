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

// influxBroken is the token of a text InfluxQL cannot read (an open string, a character 0): no read for certain.
const influxBroken = "\x00"

// influxToken reads the token at s[i] as InfluxQL's own scanner does; prev is the token before it in the statement.
// A blank or a comment has no text. A string, a quoted name and a /regular expression/ are placeholders, as in scan.
func influxToken(s string, i int, prev tok) (end int, t tok) {
	at := func(j int) byte {
		if j < len(s) {
			return s[j]
		}
		return 0
	}
	digits := func(j int) int {
		for at(j) >= '0' && at(j) <= '9' {
			j++
		}
		return j
	}
	c := s[i]
	switch {
	case c == ' ' || c == '\t' || c == '\n' || c == '\r':
		return i + 1, tok{}
	case c == '-' && at(i+1) == '-': // a carriage return is a line end to it, and a character 0 ends the comment too
		if j := strings.IndexAny(s[i:], "\n\r\x00"); j >= 0 {
			return i + j, tok{}
		}
		return len(s), tok{}
	case c == '/' && at(i+1) == '*':
		if j := strings.Index(s[i+2:], "*/"); j >= 0 {
			return i + j + 4, tok{}
		}
		return len(s), tok{}
	case c == '/' && influxOperand(prev): // a division
		return i + 1, tok{s: "/"}
	case c == '/': // the server reads a regular expression here, or refuses the whole text
		for j := i + 1; j < len(s) && s[j] != '\n' && s[j] != '\r' && s[j] != 0; j++ {
			if s[j] == '\\' && at(j+1) == '/' { // the only escape: in \\/ the second backslash escapes the slash
				j++
			} else if s[j] == '/' {
				return j + 1, tok{s: "\""}
			}
		}
		return i + 1, tok{s: influxBroken}
	case c == '\'' || c == '"' || c == '`': // it has no backticks and refuses them
		end = min(skipQuoted(s, i, true), len(s))
		if end < i+2 || s[end-1] != c || strings.ContainsAny(s[i:end], "\n\r\x00") {
			return end, tok{s: influxBroken}
		}
		return end, tok{s: string(c)}
	case c >= '0' && c <= '9' || c == '.' && at(i+1) >= '0' && at(i+1) <= '9':
		if j := digits(i); at(j) == '.' { // a decimal number ends with its digits: 1.5INTO is two words
			j = digits(j + 1)
			return j, tok{s: s[i:j], word: true}
		}
		fallthrough // 10m, 1h30m
	case isWord(c) || c > 127:
		for end = i + 1; end < len(s) && (isWord(s[end]) || s[end] > 127); end++ {
		}
		return end, tok{s: s[i:end], word: true}
	}
	return i + 1, tok{s: string(rune(c))}
}

// InfluxListsValues reports SHOW TAG VALUES and SHOW SERIES anywhere in an InfluxQL text. All three words are reserved: a
// column of that name is quoted.
func InfluxListsValues(stmt string) bool {
	up := upper(scan("influxql", stmt))
	return hasAny(up, "SHOW") && hasAny(up, "VALUES", "SERIES")
}

// influxOperand reports a token after which a slash divides (or, at the start of a statement, is an error).
func influxOperand(t tok) bool {
	if t.word {
		return !isOneOf(t.s, "select", "from", "by")
	}
	return t.s == "" || strings.Contains(";'\"`)*", t.s)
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
