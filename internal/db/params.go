package db

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// ParamFormat is one of "colon" (:name), "dollar" ($name), "at" (@name), "brace" (${name}),
// "mustache" ({{name}}) or "question" (positional ?).
type ParamFormat string

// scanParams calls fn for every parameter occurrence outside strings, quoted names and comments. What is one is said by
// the rules that Split and the read-only check use: a parameter found inside a string would have its value read as code.
// A positional one gets its number, counted on from the first of them in front of sql.
func scanParams(sql string, f ParamFormat, dialect string, first int, fn func(p param)) {
	dialect, lex := cutLexer(dialect)
	if dialect == "redis" {
		redisParams(sql, f, first, func(a redisArg) {
			for _, p := range a.params {
				fn(p)
			}
		})
		return
	}
	i, n, q := 0, len(sql), first
	if dialect == "elasticsearch" {
		if IsESRequest(sql) { // {"a":true} is JSON, not a parameter
			return
		}
		i = esSkip(sql, 0) // the editor's own comments
	}
	r := rulesFor(dialect)
	before := byte(0) // the last character that is no blank and no comment
	prev := tok{}     // the token before this one
	choices := 0      // ClickHouse: the x ? a of x ? a : b that wait for their colon
	for i < n {
		c := sql[i]
		if end, comment := opaqueEnd(dialect, lex, r, sql, i, prev); end > i {
			if !comment {
				before, prev = sql[end-1], tok{s: "'"}
			}
			i = end
			continue
		}
		if strings.HasPrefix(sql[i:], "::") && !(isQuote(before) && noCast[dialect]) && dialect != "mongo" { // a cast, whatever stands before it
			before, prev = ':', tok{s: ":"}
			i += 2
			if i < n && sql[i] == ':' { // CockroachDB's type annotation 0:::INT8; a type is never a parameter elsewhere either
				i++
			}
			continue
		}
		if c == ':' && (colonAfter(dialect, before) || f == "colon" && ownColon(dialect, sql, i, before, prev, choices)) { // {"ok":true}, col:'a':b, x ? "a" :b
			if choices > 0 {
				choices--
			}
			before = c
			i++
			continue
		}
		if f == "question" && dialect == "postgres" {
			if w := jsonbOperator(sql, i, before); w > 0 {
				before, prev = '?', tok{s: "?"}
				i += w
				continue
			}
		}
		if end, name := paramAt(sql, i, f); end > i {
			if f == "question" {
				q++
				name = strconv.Itoa(q)
			}
			key := dialect == "mongo" && f == "dollar" && (before == '{' || before == ',') && strings.HasPrefix(strings.TrimSpace(sql[end:]), ":") // {$match: ...}
			if name != "" && !key {
				fn(param{start: i, end: end, name: name, before: before})
			}
			before, prev = 'a', tok{s: "a", word: true}
			i = end
			continue
		}
		switch {
		case wordByte(c):
			j := i + 1
			for j < n && (wordByte(sql[j]) || r.pg && sql[j] == '$' && !(f == "brace" && strings.HasPrefix(sql[j:], "${"))) { // a$$b$$ is one name
				j++
			}
			before, prev = 'a', tok{s: sql[i:j], word: true}
			i = j
		case strings.IndexByte(" \t\r\n", c) >= 0:
			i++
		default:
			if c == '?' && dialect == "clickhouse" {
				choices++
			}
			before, prev = c, tok{s: string(rune(c))}
			i++
		}
	}
}

// jsonbOperator is the length of PostgreSQL's ?, ?| or ?& at i (does a document have a key), 0 when a ? there is a
// parameter: only in front of an operator can a value be followed by another one.
func jsonbOperator(s string, i int, before byte) int {
	if s[i] != '?' || !wordByte(before) && strings.IndexByte(`'")]?@`, before) < 0 {
		return 0
	}
	w := 1
	if i+1 < len(s) && (s[i+1] == '&' || s[i+1] == '|' && !strings.HasPrefix(s[i+1:], "||")) {
		w = 2
	}
	rest := strings.TrimLeft(s[i+w:], " \t\r\n")
	if rest != "" && strings.IndexByte("'$?(", rest[0]) >= 0 || w == 2 && len(rest) > 5 && strings.EqualFold(rest[:5], "array") || len(rest) > 1 && rest[1] == '\'' && (rest[0] == 'e' || rest[0] == 'E') {
		return w
	}
	return 0
}

func wordByte(b byte) bool { return isWord(b) || b > 127 }

func isQuote(b byte) bool { return b == '\'' || b == '"' || b == '`' }

// colonAfter reports whether a ':' belongs to what stands before it: the key of a document or of a map, the first half of
// a JavaScript condition.
func colonAfter(dialect string, before byte) bool {
	return isQuote(before) || dialect == "mongo" && (before == 'a' || before == ')' || before == ']' || before == '}')
}

// noCast are the engines without x::type whose maps have quoted keys: {'a'::v} is the key a with the parameter v.
var noCast = map[string]bool{"partiql": true, "cql": true}

// ownColon reports a ':' of the SQL dialect itself with a name right behind it. A value cannot follow another one.
func ownColon(dialect, s string, i int, before byte, prev tok, choices int) bool {
	if i > 0 && (s[i-1] == ')' || s[i-1] == ']') { // a slice a[(i):j], a path into a document src[0]:name
		return true
	}
	switch dialect {
	case "clickhouse": // x ? a :b, but not x ? :a or x ? a AND :b
		return choices > 0 && (before == ')' || before == ']' || before == 'a' && !operandNext[strings.ToUpper(prev.s)])
	case "oracle": // the rows of a trigger
		return triggerRowRe.MatchString(s[i:])
	}
	return false
}

var triggerRowRe = regexp.MustCompile(`(?i)^:(new|old|parent)\s*\.`)

var operandNext = map[string]bool{"AND": true, "OR": true, "NOT": true, "CASE": true, "WHEN": true, "THEN": true, "ELSE": true, "IN": true, "LIKE": true, "ILIKE": true, "BETWEEN": true, "DIV": true, "MOD": true, "SELECT": true, "DISTINCT": true, "INTERVAL": true}

// opaqueEnd is the index after the comment, string, quoted name or regular expression at i, 0 when there is none: as
// Split and scan read them.
func opaqueEnd(dialect, lex string, r lexRules, s string, i int, prev tok) (end int, comment bool) {
	c, js, my := s[i], dialect == "mongo", dialect == "mysql" || dialect == "mariadb"
	at := func(p string) bool { return strings.HasPrefix(s[i:], p) }
	switch {
	case dialect == "influxql":
		if strings.IndexByte("-/'\"`", c) >= 0 {
			switch end, t := influxToken(s, i, prev); t.s {
			case "":
				return end, true
			case "'", "\"", "`", influxBroken:
				return end, false
			}
		}
		return 0, false
	case js && at("//"):
		return jsLineEnd(s, i), true
	case !js && at("--") && (!my || i+2 >= len(s) || strings.IndexByte(" \t\r\n", s[i+2]) >= 0), // MySQL reads 5--3 as 5 - -3
		c == '#' && (my || dialect == "clickhouse" || dialect == "bigquery"),
		r.slashes && at("//"):
		return lineEnd(s, i, r), true
	case at("/*"):
		depth := 1
		for i += 2; i < len(s) && depth > 0; i++ {
			switch {
			case (r.pg || r.nested) && strings.HasPrefix(s[i:], "/*"):
				depth++
				i++
			case strings.HasPrefix(s[i:], "*/"):
				depth--
				i++
			}
		}
		return min(i, len(s)), true
	case js && c == '/':
		return jsRegexEnd(s, i), false
	case r.qquote && c == '\'' && i > 0 && (s[i-1] == 'q' || s[i-1] == 'Q') && qQuoteEnd(s, i) > 0:
		return qQuoteEnd(s, i), false
	case r.triple && (at("'''") || at(`"""`)):
		return tripleEnd(s, i), false
	case r.pg && c == '\'':
		return pgString(s, i, escapes(lex, c, pgEscapesIn(lex, s, i))), false
	case isQuote(c) && !(c == '`' && r.tick):
		return min(skipQuoted(s, i, escapes(lex, c, r.backslash && !(my && c == '`'))), len(s)), false
	case c == '[' && r.bracket:
		return bracketEnd(s, i, r.nested), false
	case c == '$' && r.dollar:
		if tag := dollarTag(s, i); tag != "" {
			if j := strings.Index(s[i+len(tag):], tag); j >= 0 {
				return i + len(tag) + j + len(tag), false
			}
			return len(s), false
		}
	}
	return 0, false
}

// paramAt reads the parameter of format f at i. end is 0 when there is none; without a name the text up to end is only
// passed over (a cast ::int, ${a b}). A positional one gets its number from the caller.
func paramAt(s string, i int, f ParamFormat) (end int, name string) {
	c, n := s[i], len(s)
	word := func(j int) int {
		for j < n && wordByte(s[j]) {
			j++
		}
		return j
	}
	switch f {
	case "colon", "dollar", "at":
		mark := map[ParamFormat]byte{"colon": ':', "dollar": '$', "at": '@'}[f]
		if c != mark {
			return 0, ""
		}
		if f == "colon" && i+1 < n && s[i+1] == ':' {
			return i + 2, ""
		}
		if i+1 >= n || s[i+1] != '_' && !alpha(s[i+1]) || i > 0 && (wordByte(s[i-1]) || f != "colon" && s[i-1] == mark) {
			return 0, ""
		}
		end = word(i + 1)
		return end, s[i+1 : end]
	case "question":
		if c == '?' {
			return i + 1, "?"
		}
	case "brace", "mustache":
		open, shut := "${", "}"
		if f == "mustache" {
			open, shut = "{{", "}}"
		}
		if !strings.HasPrefix(s[i:], open) {
			return 0, ""
		}
		j := strings.Index(s[i+len(open):], shut)
		if j < 0 {
			return i + len(open), ""
		}
		end, name = i+len(open)+j+len(shut), strings.TrimSpace(s[i+len(open):i+len(open)+j])
		for k := 0; k < len(name); k++ {
			if !wordByte(name[k]) {
				return end, ""
			}
		}
		return end, name
	}
	return 0, ""
}

func alpha(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c > 127 }

// Params returns the distinct parameter names in order of appearance ("1", "2", ... for question).
func Params(sql string, f ParamFormat, dialect string) []string {
	return paramsFrom(sql, f, dialect, 0)
}

func paramsFrom(sql string, f ParamFormat, dialect string, first int) []string {
	var out []string
	seen := map[string]bool{}
	scanParams(sql, f, dialect, first, func(p param) {
		if !seen[p.name] {
			seen[p.name] = true
			out = append(out, p.name)
		}
	})
	return out
}

var numRe = regexp.MustCompile(`^[+-]?(0|[1-9]\d*)(\.\d+)?$`)

// looseNumbers are the engines where a number does not keep the digits it is written with: 1.10 becomes 1.1 in a text
// column, or everywhere. The others keep them, or refuse a number where a text belongs.
var looseNumbers = map[string]bool{"sqlite": true, "clickhouse": true, "oracle": true, "mongo": true, "partiql": true}

// bareNumber reports a value that is sent as a number: one that reads back with every character it was typed with. A
// phone number (+49...), 007, -0 and a long id do not, and 1.10 does not on a loose engine.
func bareNumber(dialect, v string) bool {
	if !numRe.MatchString(v) || len(v) > 15 || v[0] == '+' {
		return false
	}
	digits := strings.TrimPrefix(v, "-")
	if strings.Trim(digits, "0.") == "" && digits != v { // -0
		return false
	}
	if !looseNumbers[dialect] || !strings.Contains(v, ".") {
		return true
	}
	// a small fraction comes back as 1.0e-05, and one with 14 digits not always as itself; Oracle writes 0.5 as .5
	return v[len(v)-1] != '0' && len(digits) < 15 && !strings.HasPrefix(digits, "0.000") && !(dialect == "oracle" && digits[0] == '0')
}

// numberPlace reports a parameter that stands where only a number can: beside an arithmetic operator, and on SQLite, which
// does not take '1.50' for a number there, compared with the result of a calculation.
func numberPlace(base, sql string, p param) bool {
	switch p.before {
	case '-', '*', '/', '%':
		return true
	case '+': // SQL Server joins texts with it
		return base != "mssql"
	}
	if rest := strings.TrimLeft(sql[p.end:], " \t\r\n"); len(rest) > 1 {
		switch two := rest[:2]; {
		case two == "--", two == "->", two == "/*", two == "//":
		case rest[0] == '+':
			return base != "mssql"
		case strings.IndexByte("-*/%", rest[0]) >= 0:
			return true
		}
	}
	return base == "sqlite" && p.start < maxLookBack && (p.before == '=' || p.before == '<' || p.before == '>' || p.before == 'a') && calculated(scan("sqlite", sql[:p.start]))
}

var sqliteNumbers = map[string]bool{"SUM": true, "AVG": true, "TOTAL": true, "COUNT": true, "ROUND": true, "ABS": true, "CEIL": true, "CEILING": true, "FLOOR": true, "SQRT": true, "POWER": true, "MOD": true, "LENGTH": true, "JULIANDAY": true, "UNIXEPOCH": true}

// calculated reports whether ts ends in a comparison (or BETWEEN) whose left side is a number that SQLite calculates.
func calculated(ts []tok) bool {
	is := func(i int, words string) bool {
		return i >= 0 && strings.Contains(words, " "+strings.ToUpper(ts[i].s)+" ")
	}
	i := len(ts) - 1
	if is(i, " AND ") { // BETWEEN :a AND :b
		for i--; i >= 0 && !is(i, " BETWEEN AND OR WHERE "); i-- {
		}
	}
	if is(i, " BETWEEN ") {
		if i--; is(i, " NOT ") {
			i--
		}
	} else {
		from := i
		for is(i, " = < > ! ") {
			i--
		}
		if i == from {
			return false
		}
	}
	const arithmetic = " + - * / % "
	if is(i, " ) ") {
		depth, sum := 0, false
		for ; i >= 0; i-- {
			if is(i, " ) ") {
				depth++
			} else if is(i, " ( ") {
				if depth--; depth == 0 {
					break
				}
			}
			sum = sum || depth == 1 && is(i, arithmetic)
		}
		if i > 0 && ts[i-1].word && !is(i-1, " AND OR NOT WHERE HAVING ON WHEN SELECT ") {
			return sqliteNumbers[strings.ToUpper(ts[i-1].s)]
		}
		return sum || is(i-1, arithmetic)
	}
	for is(i-1, " . ") { // t.price
		i -= 2
	}
	return is(i-1, arithmetic)
}

// maxLookBack: calculated and equated read the statement up to the parameter, for each one again.
// shortcut: behind this many bytes they are not asked; keep the tokens from one parameter to the next if that matters.
const maxLookBack = 100_000

// equated reports a parameter that PostgreSQL compares with = or <> or in an IN list. A quoted number has no type of its
// own there and takes that of the other side, where a bare one fits no text column. Not for < and >: two parameters
// would compare as texts, and an integer column does not take '1.5'.
func equated(sql string, p param) bool {
	rest := strings.TrimLeft(sql[p.end:], " \t\r\n")
	if strings.HasPrefix(rest, "=") && !strings.HasPrefix(rest, "=>") || strings.HasPrefix(rest, "<>") || strings.HasPrefix(rest, "!=") {
		return true
	}
	if p.start >= maxLookBack || strings.IndexByte("=>(,", p.before) < 0 {
		return false
	}
	ts := scan("postgres", sql[:p.start])
	i := len(ts) - 1
	if i < 1 {
		return false
	}
	switch p.before {
	case '=':
		return ts[i].s == "=" && (ts[i-1].s == "!" || !strings.Contains("<>=:~@#%^&|?*/+-", ts[i-1].s))
	case '>':
		return ts[i].s == ">" && ts[i-1].s == "<"
	}
	for ; i > 0 && ts[i].s != "("; i-- {
		if ts[i].s == ")" || strings.EqualFold(ts[i].s, "SELECT") {
			return false
		}
	}
	return i > 0 && strings.EqualFold(ts[i-1].s, "IN")
}

// Bind replaces each parameter with a literal built from vals, in the language of the engine: NULL and a number that keeps
// its digits (see bareNumber, equated) stay bare, anything else is a string (for Redis every value is one argument). A
// value is never read as code: where a parameter stands in a place that can take no value, Bind says so and the statement
// must not run. A parameter with no entry in vals is left as written.
func Bind(sql string, f ParamFormat, vals map[string]string, dialect string) (string, error) {
	return bindFrom(sql, f, vals, dialect, 0, ParamTypes{})
}

func bindFrom(sql string, f ParamFormat, vals map[string]string, dialect string, first int, types ParamTypes) (string, error) {
	if dialect == "mariadb" {
		dialect = "mysql"
	}
	base, _ := cutLexer(dialect)
	var ps []param
	scanParams(sql, f, dialect, first, func(p param) {
		if _, ok := vals[p.name]; ok {
			ps = append(ps, p)
		}
	})
	if len(ps) == 0 {
		return sql, nil
	}
	if base == "redis" {
		return bindRedis(sql, f, vals, first)
	}
	lits := make([]string, len(ps))
	switch {
	case base == "mongo":
		if err := mongoPlaces(sql, ps); err != nil {
			return "", err
		}
		for i, p := range ps {
			l, err := mongoLiteral(vals[p.name])
			if err != nil {
				return "", fmt.Errorf("parameter %s: %w", p.name, err)
			}
			lits[i] = l
		}
	case base == "influxql" || base == "influxsql":
		if lineProtocol(base, sql) {
			return "", fmt.Errorf("parameter %s: line protocol takes no parameters, write the value into the INSERT", ps[0].name)
		}
		fallthrough
	default:
		d, _ := DialectFor(dialect)
		as := types.of(dialect, sql, ps)
		for i, p := range ps {
			l, err := sqlValue(d, base, sql, f, p, vals[p.name], as[i], types.Chosen[p.name] != "")
			if err != nil {
				return "", err
			}
			lits[i] = l
		}
	}
	return replaceParams(sql, ps, lits), nil
}

type param struct {
	start, end int
	name       string
	before     byte // the last character in front of it that is no blank and no comment
}

func replaceParams(sql string, ps []param, with []string) string {
	var b strings.Builder
	last := 0
	for i, p := range ps {
		b.WriteString(sql[last:p.start] + with[i])
		last = p.end
	}
	return b.String() + sql[last:]
}

// lineProtocol reports INSERT weather,city=Oslo temp=21.5, which is no SQL.
func lineProtocol(dialect, sql string) bool {
	ts := scanN(dialect, sql, 1)
	if len(ts) == 0 || !strings.EqualFold(ts[0].s, "INSERT") {
		return false
	}
	return dialect == "influxql" || !InfluxSQLInsert.MatchString(sql[strings.Index(strings.ToUpper(sql), "INSERT"):])
}

func sqlValue(d Dialect, base, sql string, f ParamFormat, p param, v string, as ValueType, chosen bool) (string, error) {
	number := bareNumber(base, v)
	if n, ok := as.number(v); ok {
		number, v = true, n
	} else if as == TextValue {
		number = false
	} else if as == NumberValue && chosen && !strings.EqualFold(v, "null") {
		return "", fmt.Errorf("parameter %s: %q is not a number", p.name, v)
	} else if as == BareValue && bareRe.MatchString(v) {
		return v, nil
	} else if numRe.MatchString(v) && len(v) <= 15 && numberPlace(base, sql, p) {
		number, v = true, strings.TrimPrefix(v, "+")
	} else if number && base == "postgres" && equated(sql, p) && !(p.start > 0 && wordByte(sql[p.start-1])) {
		number = false
	}
	switch {
	case strings.EqualFold(v, "null") && !(chosen && as == TextValue):
		return v, nil
	case number && v[0] != '-':
		return v, nil
	case number && base == "cql": // no brackets, which are a tuple in some places there; the blank keeps "a -:n" from becoming a comment
		if p.start > 0 && sql[p.start-1] == '-' {
			return " " + v, nil
		}
		return v, nil
	case number:
		return "(" + v + ")", nil // "a -$n" must not become the comment "a --5"
	}
	// E, N, r or q in front of a string changes how it is read, and a string right behind another one goes on with it
	front, back := p.start > 0 && wordByte(sql[p.start-1]), p.end < len(sql) && wordByte(sql[p.end])
	pad := ""
	if f == "question" { // LIKE? is two words
		if front {
			pad = " "
		}
		front, back = false, false
	}
	if front || back || p.before == '\'' || p.end < len(sql) && sql[p.end] == '\'' {
		return "", fmt.Errorf("parameter %s: a text value cannot be a part of a name or of another text", p.name)
	}
	if base == "influxql" { // it escapes a quote with a backslash, not by doubling it
		return pad + InfluxString(v), nil
	}
	return pad + d.Literal(v), nil
}
