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
	prev := tok{}     // influxql: the token before this one
	for i < n {
		c := sql[i]
		if end, comment := opaqueEnd(dialect, lex, r, sql, i, prev); end > i {
			if !comment {
				before, prev = sql[end-1], tok{s: "'"}
			}
			i = end
			continue
		}
		if c == ':' && colonAfter(dialect, before) { // {"ok":true}, col:'a':b, x ? "a" :b
			before = c
			i++
			continue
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
			before, prev = c, tok{s: string(rune(c))}
			i++
		}
	}
}

func wordByte(b byte) bool { return isWord(b) || b > 127 }

func isQuote(b byte) bool { return b == '\'' || b == '"' || b == '`' }

// colonAfter reports whether a ':' belongs to what stands before it: the key of a document or of a map, the first half of
// a JavaScript condition.
func colonAfter(dialect string, before byte) bool {
	return isQuote(before) || dialect == "mongo" && (before == 'a' || before == ')' || before == ']' || before == '}')
}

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

var numRe = regexp.MustCompile(`^[+-]?\d+(\.\d+)?$`)

// bareNumber reports a value that is written as a number: a long id and 007 would lose digits as one.
func bareNumber(v string) bool {
	return numRe.MatchString(v) && len(v) <= 15 && !(len(v) > 1 && v[0] == '0' && v[1] != '.')
}

// Bind replaces each parameter with a literal built from vals, in the language of the engine: numbers and NULL stay bare,
// anything else is a string (for Redis every value is one argument). A value is never read as code: where a parameter
// stands in a place that can take no value, Bind says so and the statement must not run. A parameter with no entry in
// vals is left as written.
func Bind(sql string, f ParamFormat, vals map[string]string, dialect string) (string, error) {
	return bindFrom(sql, f, vals, dialect, 0)
}

func bindFrom(sql string, f ParamFormat, vals map[string]string, dialect string, first int) (string, error) {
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
		for i, p := range ps {
			l, err := sqlValue(d, base, sql, f, p, vals[p.name])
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

func sqlValue(d Dialect, base, sql string, f ParamFormat, p param, v string) (string, error) {
	switch {
	case strings.EqualFold(v, "null"):
		return v, nil
	case bareNumber(v) && v[0] != '-':
		return v, nil
	case bareNumber(v) && base == "cql": // no brackets, which are a tuple in some places there; the blank keeps "a -:n" from becoming a comment
		if p.start > 0 && sql[p.start-1] == '-' {
			return " " + v, nil
		}
		return v, nil
	case bareNumber(v):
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
	l := d.Literal(v)
	if base == "mssql" && strings.ContainsFunc(v, func(r rune) bool { return r > 127 }) { // without the N other alphabets become ???
		l = "N" + l
	}
	return pad + l, nil
}
