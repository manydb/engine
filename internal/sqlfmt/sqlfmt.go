// Package sqlfmt is a keyword-based SQL beautifier and minifier.
// shortcut: token-level only (no grammar): it knows clauses, CASE blocks, ON CONFLICT and FOR UPDATE, but
// not the rest of the grammar; upgrade to a real parser if that bites.
package sqlfmt

import (
	"runtime/debug"
	"strings"
	"unicode"

	"manydb/internal/crashlog"
	"manydb/internal/db"
)

type Options struct {
	Indent    string // "spaces" | "tabs"
	Width     int    // spaces per level
	Uppercase bool
	Dialect   string // may name the string rules of the session, as db.Capabilities.Lexer does
	// IndentType: "standard" (default), "tabular_left" or "tabular_right": clause keywords share one column,
	// left- or right-aligned to the longest one, and the clause bodies line up after it.
	IndentType string
}

type tok struct {
	k byte // w word, n word that is a name (markNames), q quoted, c line comment, b block comment, p punct/operator, ; semicolon
	s string
	g bool // no blank in front of it
}

const opChars = "<>=!|+-*/%&^~"

func digit(s string, i int) bool { return i < len(s) && s[i] >= '0' && s[i] <= '9' }

// numberLen is the length of the number at the start of s, 0 when there is none. The sign of an exponent belongs to
// it: 1e - 5 is an error.
func numberLen(s string) int {
	i := 0
	for digit(s, i) {
		i++
	}
	if i < len(s) && s[i] == '.' && (i > 0 || digit(s, 1)) {
		for i++; digit(s, i); i++ {
		}
	}
	if i == 0 {
		return 0
	}
	if e := i; e < len(s) && (s[e] == 'e' || s[e] == 'E') {
		e++
		if e < len(s) && (s[e] == '+' || s[e] == '-') {
			e++
		}
		if digit(s, e) {
			for i = e; digit(s, i); i++ {
			}
		}
	}
	for i < len(s) && isW(s[i]) { // 0x1F, 1_000, 2nd: as one word
		i++
	}
	return i
}

// qQuoteLen is the length of an Oracle q'[...]' (or nq'[...]') string at the start of s, 0 when there is none.
func qQuoteLen(s string) int {
	n := 0
	if s[0] == 'n' || s[0] == 'N' {
		n = 1
	}
	if len(s) < n+4 || s[n] != 'q' && s[n] != 'Q' || s[n+1] != '\'' || strings.IndexByte(" \t\r\n'", s[n+2]) >= 0 {
		return 0
	}
	end := s[n+2]
	if i := strings.IndexByte("[({<", end); i >= 0 {
		end = "])}>"[i]
	}
	if j := strings.Index(s[n+3:], string([]byte{end, '\''})); j >= 0 {
		return n + 3 + j + 2
	}
	return len(s)
}

func multiOp(s string, my bool) int {
	for _, o := range multiOps {
		if strings.HasPrefix(s, o) && !(my && o[0] != ':' && o[0] != '?') {
			return len(o)
		}
	}
	return 0
}

// pgOpChars are the characters PostgreSQL makes operators of, its own and those of extensions (pgvector's <#>).
const (
	pgOpChars  = "+-*/<>=~!@#%^&|`?"
	beforeMark = "<>=!+-*/%|"
)

// pgOp is the length of the operator with an @, # or ? in it at the start of s, 0 when there is none: a run of pgOpChars up to a
// comment. The ? at the end of a=? and a||? is a placeholder.
func pgOp(s string) int {
	n := 0
	for n < len(s) && strings.IndexByte(pgOpChars, s[n]) >= 0 && !strings.HasPrefix(s[n:], "--") && !strings.HasPrefix(s[n:], "/*") {
		n++
	}
	if n < 2 || !strings.ContainsAny(s[:n], "@#?") || s[:n] == "@@" || strings.Trim(s[:n-1], beforeMark) == "" && s[n-1] == '?' {
		return 0
	}
	return n
}

func isW(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c > 127
}

// dollarLen returns the length of a $tag$ opener at the start of s (0 if none).
func dollarLen(s string) int {
	i := 1
	for i < len(s) && (s[i] == '_' || s[i] >= 'a' && s[i] <= 'z' || s[i] >= 'A' && s[i] <= 'Z' || s[i] > 127 || i > 1 && s[i] >= '0' && s[i] <= '9') {
		i++
	}
	if i < len(s) && s[i] == '$' {
		return i + 1
	}
	return 0
}

var multiOps = []string{"#>>", "#>", "#-", "<@", "@>", "?|", "?&", ":="}

func lex(s, lexer string) []tok {
	var out []tok
	dialect, _, _ := strings.Cut(lexer, "+")
	my := dialect == "mysql" || dialect == "mariadb" || dialect == "clickhouse"
	at := dialect == "mssql" // a<@b compares with a variable there
	hash := dialect == "mssql" || dialect == "oracle"
	pg := dialect == "postgres" || dialect == "duckdb"
	w := func(c byte) bool { return isW(c) || hash && c == '#' }
	// comments, strings, quoted names and regular expressions are what the engine takes for them
	var whole []db.TextToken
	for _, t := range db.TextTokens(lexer, s) {
		if t.Kind == 'c' || t.Kind == 'q' {
			whole = append(whole, t)
		}
	}
	comment := func(i int) bool {
		for _, t := range whole {
			if t.Start >= i {
				return t.Start == i && t.Kind == 'c'
			}
		}
		return false
	}
	end := 0 // of the last token
	add := func(k byte, from, to int) {
		text := s[from:to]
		if k == 'c' {
			text = strings.TrimRight(text, " \t\r\n")
		}
		out = append(out, tok{k: k, s: text, g: from == end && from > 0})
		end = to
	}
	for i := 0; i < len(s); {
		for len(whole) > 0 && whole[0].Start < i {
			whole = whole[1:]
		}
		c, st := s[i], i
		switch {
		case len(whole) > 0 && whole[0].Start == i && whole[0].Kind == 'c':
			i = whole[0].End
			if strings.HasPrefix(s[st:i], "/*") && strings.HasSuffix(s[st:i], "*/") {
				add('b', st, i)
			} else {
				add('c', st, i)
			}
			continue
		case unicode.IsSpace(rune(c)):
			i++
			continue
		case dialect == "oracle" && (i == 0 || !w(s[i-1])) && qQuoteLen(s[i:]) > 0:
			i += qQuoteLen(s[i:])
			add('q', st, i)
			continue
		case len(whole) > 0 && whole[0].Start == i:
			i = whole[0].End
			if c == '\'' || c == '"' && dialect == "bigquery" { // E'', X'', N'', B'', r"", U&'' and _utf8'' stay one token
				j := st
				for j > 0 && isW(s[j-1]) {
					j--
				}
				pre := strings.ToLower(s[j:st])
				if j == st && st >= 2 && s[st-1] == '&' && (s[st-2] == 'U' || s[st-2] == 'u') && (st < 3 || !isW(s[st-3])) {
					if n := len(out); n >= 2 && out[n-1].s == "&" && out[n-2].k == 'w' {
						out, st = out[:n-2], st-2
					}
				} else if j < st && len(out) > 0 && out[len(out)-1].s == s[j:st] && (len(pre) == 1 && strings.Contains("enxb", pre) || len(pre) > 1 && pre[0] == '_' || dialect == "bigquery" && (pre == "r" || pre == "rb" || pre == "br")) {
					out, st = out[:len(out)-1], j
				}
			}
			add('q', st, i)
			continue
		case (i == 0 || !w(s[i-1])) && numberLen(s[i:]) > 0:
			i += numberLen(s[i:])
			add('w', st, i)
			continue
		case c == '[':
			for i++; i < len(s); i++ {
				if s[i] == ']' {
					i++
					break
				}
			}
			add('q', st, i)
			continue
		case c == '$' && (i == 0 || !isW(s[i-1])) && dollarLen(s[i:]) > 0 && strings.Contains(s[i+dollarLen(s[i:]):], s[i:i+dollarLen(s[i:])]):
			tag := s[i : i+dollarLen(s[i:])]
			i += len(tag) + strings.Index(s[i+len(tag):], tag) + len(tag)
			add('q', st, i)
			continue
		case pg && pgOp(s[i:]) > 0:
			i += pgOp(s[i:])
		case c == '@' && strings.HasPrefix(s[i:], "@@"):
			for i += 2; i < len(s) && (isW(s[i]) || s[i] == '.'); i++ {
			}
			add('w', st, i)
			continue
		case multiOp(s[i:], my || at) > 0:
			i += multiOp(s[i:], my || at)
		case c == ';':
			i++
			add(';', st, i)
			continue
		case strings.HasPrefix(s[i:], "::"):
			i += 2
		case strings.IndexByte(opChars, c) >= 0:
			for i < len(s) && strings.IndexByte(opChars, s[i]) >= 0 && !(i > st && comment(i)) && !(i > st && s[i] == '-' && s[i-1] == '-') { // two minus signs written as one operator could become a comment
				i++
			}
		case w(c) || (c == ':' || c == '@' || c == '?') && i+1 < len(s) && isW(s[i+1]) || c == '?':
			i++
			for i < len(s) && w(s[i]) {
				i++
			}
			add('w', st, i)
			continue
		default:
			i++
		}
		add('p', st, i)
	}
	return out
}

var kwText = map[string]string{} // the keywords, each by itself

func init() {
	for _, w := range strings.Fields(`SELECT FROM WHERE GROUP BY HAVING ORDER LIMIT OFFSET INSERT INTO VALUES UPDATE SET DELETE
		JOIN LEFT RIGHT INNER OUTER FULL CROSS NATURAL ON UNION ALL INTERSECT EXCEPT AND OR NOT IN IS NULL AS BETWEEN LIKE
		ILIKE DISTINCT ASC DESC CASE WHEN THEN ELSE END EXISTS USING WITH RETURNING OVER PARTITION CONFLICT DO NOTHING FOR`) {
		kwText[w] = w
	}
}

var phrases = []string{"ON CONFLICT", "DO UPDATE SET", "DO NOTHING", "FOR UPDATE", "FOR NO KEY UPDATE", "FOR SHARE", "FOR KEY SHARE", "GROUP BY", "ORDER BY", "INSERT INTO", "DELETE FROM", "UNION ALL", "UNION", "INTERSECT", "EXCEPT",
	"SELECT", "FROM", "WHERE", "HAVING", "LIMIT", "OFFSET", "VALUES", "UPDATE", "SET", "ON", "RETURNING"}

var joinMods = map[string]bool{"NATURAL": true, "LEFT": true, "RIGHT": true, "FULL": true, "INNER": true, "CROSS": true, "OUTER": true, "JOIN": true}

// clauseLen returns how many tokens at i form a clause keyword (0 if none).
func clauseLen(t []tok, i int) int {
	up := func(j int) string {
		if j < len(t) && t[j].k == 'w' {
			return strings.ToUpper(t[j].s)
		}
		return ""
	}
	if joinMods[up(i)] {
		for j := i; joinMods[up(j)]; j++ {
			if up(j) == "JOIN" {
				return j - i + 1
			}
		}
		return 0
	}
	first := up(i)
	for _, f := range phraseWords {
		if f[0] != first {
			continue
		}
		ok := true
		for j := 1; j < len(f) && ok; j++ {
			ok = up(i+j) == f[j]
		}
		if ok {
			return len(f)
		}
	}
	return 0
}

// phraseWords is phrases split into words once: clauseLen runs for every word of a statement, and splitting each of
// the phrases again every time was most of what formatting cost.
var phraseWords = func() [][]string {
	out := make([][]string, len(phrases))
	for i, p := range phrases {
		out[i] = strings.Fields(p)
	}
	return out
}()

func space(p, t tok) bool {
	switch {
	case t.g && (t.s[0] == ':' || t.s[0] == '@' || p.s == "@") && (p.k != 'p' || p.s == "@"): // 'user'@'host', src:name, {id:Int32}
		return false
	case t.k == ';' || t.k == 'p' && strings.Contains(",.)}", t.s) && len(t.s) == 1 || t.s == "::":
		return false
	case p.k == 'p' && (p.s == "(" || p.s == "." || p.s == "{" || p.s == "::"):
		return false
	case t.s == "(":
		return !(p.k == 'n' || p.k == 'w' && keyword(p.s) == "" || p.k == 'p' && p.s == "}")
	case t.s == "{":
		return !(p.k == 'w' && strings.HasSuffix(p.s, "$"))
	case t.k == 'q' && t.s[0] == '[':
		return p.k == 'p' && p.s != ")"
	}
	return true
}

func cased(x tok, o *Options) string {
	if o.Uppercase {
		return strings.ToUpper(x.s)
	}
	return x.s
}

type frame struct {
	lvl               int
	inline, lst, kase bool // kase: inside CASE ... END, laid out as a block
}

// maxIndent is where lines stop moving to the right: 1 MB of brackets in brackets would be many GB of blanks.
const maxIndent = 100

// render lays out one statement. o == nil means minified.
func render(t []tok, o *Options) string {
	ind := ""
	if o != nil {
		ind = "\t"
		if o.Indent != "tabs" {
			ind = strings.Repeat(" ", max(o.Width, 1))
		}
	}
	var b strings.Builder
	st := []frame{{}}
	pend, cur, between := -1, 0, false
	var prev, prev2 tok
	emit := func(x tok, s string) {
		switch {
		case pend >= 0 && b.Len() > 0:
			b.WriteString("\n" + strings.Repeat(ind, min(pend, maxIndent)))
			cur = pend
		case pend >= 0:
			b.WriteString(strings.Repeat(ind, min(pend, maxIndent)))
			cur = pend
		case b.Len() > 0 && (space(prev, x) || x.s == "(" && strings.EqualFold(prev2.s, "INTO")): // INSERT INTO t (cols)
			b.WriteByte(' ')
		}
		pend = -1
		b.WriteString(s)
		prev2, prev = prev, x
	}
	for i := 0; i < len(t); i++ {
		x, top := t[i], &st[len(st)-1]
		up, s := keyword(x.s), x.s
		if o != nil && o.Uppercase && x.k == 'w' && up != "" {
			s = up
		}
		switch {
		case x.k == 'c' && o == nil:
		case x.k == 'c':
			emit(x, s)
			pend = cur
		case o == nil:
			if x.k == 'p' && x.s == "(" {
				st = append(st, frame{})
			}
			emit(x, s)
		case x.k == 'w' && !top.inline && clauseLen(t, i) > 0:
			n := clauseLen(t, i)
			pend = top.lvl
			if up == "ON" && n == 1 { // a join condition; ON CONFLICT is a clause of its own
				pend++
			}
			for j := 0; j < n; j++ {
				emit(t[i+j], cased(t[i+j], o))
			}
			i += n - 1
			last := strings.ToUpper(t[i].s)
			top.lst = up == "SELECT" || last == "SET"
			if up == "SELECT" && i+1 < len(t) && strings.EqualFold(t[i+1].s, "DISTINCT") {
				i++
				emit(t[i], cased(t[i], o))
			}
			if top.lst {
				pend = top.lvl + 1
			}
		case x.k == 'w' && up == "CASE" && !top.inline:
			emit(x, s)
			st = append(st, frame{lvl: cur + 1, kase: true})
		case x.k == 'w' && (up == "WHEN" || up == "ELSE") && top.kase:
			pend = top.lvl
			emit(x, s)
		case x.k == 'w' && up == "END" && top.kase:
			pend = top.lvl - 1
			st = st[:len(st)-1]
			emit(x, s)
		case x.k == 'w' && !top.inline && !top.kase && (up == "AND" || up == "OR"):
			if up == "AND" && between {
				between = false
			} else {
				pend = top.lvl + 1
			}
			emit(x, s)
		case x.k == 'w' && up == "BETWEEN":
			between = true
			emit(x, s)
		case x.s == "," && x.k == 'p' && top.lst && !top.inline:
			emit(x, s)
			pend = top.lvl + 1
		case x.s == "(" && x.k == 'p':
			sub := i+1 < len(t) && strings.EqualFold(t[i+1].s, "SELECT")
			emit(x, s)
			st = append(st, frame{lvl: top.lvl + 1, inline: !sub})
		case x.s == ")" && x.k == 'p':
			if len(st) > 1 {
				if !top.inline {
					pend = top.lvl - 1
				}
				st = st[:len(st)-1]
			}
			emit(x, s)
		default:
			emit(x, s)
		}
	}
	return b.String()
}

func format(sql string, o *Options, dialect string) string {
	var out []string
	var cur []tok
	flush := func(semi bool) {
		markNames(cur)
		s := render(cur, o)
		if s != "" && o != nil && strings.HasPrefix(o.IndentType, "tabular_") && !multiline(cur) {
			s = tabular(s, o)
		}
		if len(cur) == 0 || s == "" {
			cur = nil
			return
		}
		if semi {
			if cur[len(cur)-1].k == 'c' && o != nil {
				s += "\n"
			}
			s += ";"
		}
		out = append(out, s)
		cur = nil
	}
	for _, x := range lex(sql, dialect) {
		if x.k == ';' {
			flush(true)
		} else {
			cur = append(cur, x)
		}
	}
	flush(false)
	if o == nil {
		return strings.Join(out, "\n")
	}
	return strings.Join(out, "\n\n")
}

// multiline: tabular shifts rendered lines, which would change a multi-line string or block comment.
func multiline(t []tok) bool {
	for _, x := range t {
		if (x.k == 'q' || x.k == 'b') && strings.Contains(x.s, "\n") {
			return true
		}
	}
	return false
}

// Beautify lays the statements out over several lines. Text that is no SQL, and a statement that would not mean the same
// afterwards, stays as it is.
func Beautify(sql string, o Options) string {
	return checked(sql, &o, o.Dialect)
}

// Uglify minifies sql; dialect is as in Options.Dialect, and what Beautify leaves alone it leaves alone too.
func Uglify(sql, dialect string) string {
	return checked(sql, nil, dialect)
}

func checked(sql string, o *Options, lexer string) (out string) {
	defer unchanged(sql, &out)
	if verbatim(sql, lexer) {
		return sql
	}
	if out := format(sql, o, lexer); sameMeaning(lexer, sql, out) {
		return out
	}
	return sql
}

// unchanged answers a panic with the text as it was: an editor is formatted on the goroutine of the whole program.
func unchanged(sql string, out *string) {
	if r := recover(); r != nil {
		_ = crashlog.Save(r, debug.Stack())
		*out = sql
	}
}

// verbatim: text that is not SQL, where a moved blank changes the meaning: JavaScript, Redis commands, raw Elasticsearch
// requests and InfluxDB line protocol.
func verbatim(text, dialect string) bool {
	switch dialect {
	case "mongo", "redis":
		return true
	case "elasticsearch", "influxql", "influxsql":
	default:
		return false
	}
	for _, st := range db.Split(dialect, text) {
		if dialect == "elasticsearch" && db.IsESRequest(st.Text) || dialect != "elasticsearch" && !db.IsReadOnly(dialect, st.Text) {
			return true
		}
	}
	return false
}
