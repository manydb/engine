package db

import (
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/dop251/goja"
)

// BOM is the UTF-8 byte order mark that Windows programs put at the start of a file. It is not part of the SQL: SQLite
// and DuckDB read it as a blank, PostgreSQL and MySQL as the start of a name.
const BOM = "\uFEFF"

// Stmt is one statement of an editor buffer. Start/End are byte offsets into the buffer.
type Stmt struct {
	Text       string // trimmed, includes leading comments
	Start, End int
	Label      string // from a leading "-- name: X" (or label:/tab:) comment
}

var labelRe = regexp.MustCompile(`(?im)^\s*(?:--|#)\s*(?:name|label|tab)\s*:\s*(.+?)\s*$`)

// mayHaveLabel is a cheap test for what labelRe needs, a colon and a line that starts with -- or #, so the
// regular expression (most of the cost of splitting a script) only runs on statements that can match it.
func mayHaveLabel(t string) bool {
	if strings.IndexByte(t, ':') < 0 {
		return false
	}
	for len(t) > 0 {
		line := t
		if i := strings.IndexByte(t, '\n'); i >= 0 {
			line, t = t[:i], t[i+1:]
		} else {
			t = ""
		}
		line = strings.TrimLeftFunc(line, unicode.IsSpace)
		if strings.HasPrefix(line, "--") || strings.HasPrefix(line, "#") {
			return true
		}
	}
	return false
}

// Split cuts text into statements for the given dialect name (postgres, mysql, clickhouse, redis, mongo).
// ';' inside quotes, comments and (postgres) dollar quotes does not split. Redis splits on lines.
// MySQL scripts may switch the terminator with DELIMITER lines, which are dropped.
func Split(dialect, text string) []Stmt {
	out, _ := SplitTerm(dialect, ";", text)
	return out
}

// SplitTerm is Split for a text that starts with the terminator term in effect, which only a MySQL DELIMITER line
// changes. terms[i] is the terminator in effect where statement i starts, so a file read in pieces can be split
// from that statement on.
func SplitTerm(dialect, term, text string) (out []Stmt, terms []string) {
	out, terms, _ = SplitPart(dialect, term, text)
	return out, terms
}

// SplitPart is SplitTerm for the first part of a longer text. sure is how many of the statements are whole and stay as
// they are whatever follows; the rest has to be split again with more text.
func SplitPart(dialect, term, text string) (out []Stmt, terms []string, sure int) {
	defer stopPanic(func() { // one statement that nothing takes for a read
		out, terms, sure = []Stmt{{Text: text, End: len(text)}}, []string{term}, 0
	})
	if rest := strings.TrimLeft(text, BOM); len(rest) < len(text) {
		out, terms, sure = SplitPart(dialect, term, rest)
		for i, marks := 0, len(text)-len(rest); i < len(out); i++ {
			out[i].Start, out[i].End = out[i].Start+marks, out[i].End+marks
		}
		return out, terms, sure
	}
	if dialect == "redis" {
		out = splitLines(text)
		return out, slices.Repeat([]string{term}, len(out)), max(len(out)-1, 0)
	}
	if dialect == "elasticsearch" {
		out = splitES(text)
		return out, slices.Repeat([]string{term}, len(out)), max(len(out)-1, 0)
	}
	dialect, lex := cutLexer(dialect)
	r := rulesFor(dialect)
	pg := r.pg
	var gos []int // SQL Server: the statements before each GO line
	start, i, n := 0, 0, len(text)
	body := bodyScan{dialect: dialect}
	prev := tok{}            // influxql: the token before this one
	depth, slash := 0, false // mongo: open brackets of the statement, and whether it has a / that was read as a division
	flush := func(end int) {
		seg := text[start:end]
		if !onlyBlank(dialect, seg) {
			t := strings.TrimLeftFunc(seg, func(r rune) bool { return unicode.IsSpace(r) || r == '\uFEFF' }) // the mark also stands between files put one after another
			lead := len(seg) - len(t)
			t = strings.TrimSpace(t)
			s := Stmt{Text: t, Start: start + lead, End: start + lead + len(t)}
			if mayHaveLabel(t) {
				if m := labelRe.FindStringSubmatch(t); m != nil {
					s.Label = m[1]
				}
			}
			out, terms = append(out, s), append(terms, term)
		}
	}
	for i < n {
		c := text[i]
		switch {
		case (dialect == "influxql" || dialect == "influxsql") && (c == 'I' || c == 'i') && len(text) > i+6 && strings.EqualFold(text[i:i+6], "INSERT") && !isWord(text[i+6]) && !hasCode(dialect, text[start:i]) &&
			(dialect == "influxql" || !InfluxSQLInsert.MatchString(text[i:])):
			i = linesEnd(text, i)
		case dialect == "influxql" && c != ';':
			end, t := influxToken(text, i, prev)
			if t.s != "" {
				prev = t
			}
			i = end
		case dialect == "mongo" && c == '/' && i+1 < n && text[i+1] == '/': // JavaScript line comment; -- is an operator there
			i = jsLineEnd(text, i)
		case dialect != "mongo" && c == '-' && i+1 < n && text[i+1] == '-' && (dialect != "mysql" || i+2 >= n || text[i+2] == ' ' || text[i+2] == '\t' || text[i+2] == '\n' || text[i+2] == '\r'),
			c == '#' && (dialect == "mysql" || dialect == "clickhouse" || dialect == "bigquery"),
			r.slashes && c == '/' && i+1 < n && text[i+1] == '/':
			i = lineEnd(text, i, r)
		case c == '/' && i+1 < n && text[i+1] == '*':
			depth := 1 // PostgreSQL nests block comments; MySQL and ClickHouse do not
			i += 2
			for i < n && depth > 0 {
				switch {
				case (pg || r.nested) && text[i] == '/' && i+1 < n && text[i+1] == '*':
					depth++
					i += 2
				case text[i] == '*' && i+1 < n && text[i+1] == '/':
					depth--
					i += 2
				default:
					i++
				}
			}
		case dialect == "mongo" && c == '/' && jsRegexEnd(text, i) > 0: // /re/ may contain // ; or quotes
			i = jsRegexEnd(text, i)
		case r.qquote && c == '\'' && i > 0 && (text[i-1] == 'q' || text[i-1] == 'Q') && qQuoteEnd(text, i) > 0:
			i = qQuoteEnd(text, i)
		case r.triple && (c == '\'' || c == '"') && strings.HasPrefix(text[i:], strings.Repeat(string(c), 3)):
			i = tripleEnd(text, i)
		case pg && c == '\'':
			i = pgString(text, i, escapes(lex, c, pgEscapes(text, i)))
		case c == '\'' || c == '"' || c == '`' && !r.tick:
			backslash := r.backslash
			if c == '`' && (dialect == "mysql" || dialect == "mariadb") {
				backslash = false // only doubling escapes inside MySQL backticks
			}
			i = skipQuoted(text, i, escapes(lex, c, backslash))
		case c == '[' && r.bracket: // SQLite and SQL Server [identifier]
			i = bracketEnd(text, i, r.nested)
		case pg && (isWord(c) || c > 127):
			for i < n && (isWord(text[i]) || text[i] > 127 || text[i] == '$') { // a$$b$$ is one identifier, not a dollar quote
				i++
			}
		case c == '$' && r.dollar:
			if tag := dollarTag(text, i); tag != "" {
				if j := strings.Index(text[i+len(tag):], tag); j >= 0 {
					i += len(tag) + j + len(tag)
					continue
				}
				i = n
				continue
			}
			i++
		case dialect == "mysql" && atLineStart(text, i) && len(text) >= i+10 && strings.EqualFold(text[i:i+9], "DELIMITER") && (text[i+9] == ' ' || text[i+9] == '\t'):
			flush(i)
			j := i + 9
			for j < n && text[j] != '\n' {
				j++
			}
			if t := strings.TrimSpace(text[i+9 : j]); t != "" {
				term = t
			}
			i = j
			start = i
		case (dialect == "oracle" || dialect == "mssql") && atLineStart(text, i) && batchLine(dialect, text, i) > 0:
			// a line holding only / (Oracle) or GO (SQL Server) ends a block or batch and is not sent to the server
			flush(i)
			gos = append(gos, len(out))
			i = batchLine(dialect, text, i)
			start = i
		case dialect == "mongo" && (c == '(' || c == '[' || c == '{'):
			depth++
			i++
		case dialect == "mongo" && (c == ')' || c == ']' || c == '}'):
			depth = max(depth-1, 0)
			i++
		case dialect == "mongo" && c == '/':
			slash = true
			i++
		case dialect == "mongo" && c == ';' && !mongoStatementEnds(text[start:i], depth, slash):
			i++
		case strings.HasPrefix(text[i:], term) && (term != ";" || !body.open(text, start, i)):
			flush(i)
			i += len(term)
			start = i
			depth, slash, prev = 0, false, tok{}
		default:
			i++
		}
	}
	flush(n)
	if dialect == "mssql" { // its terminator is always ;
		out, sure = joinBatches(text, out, gos)
		return out, terms[:len(out)], sure
	}
	return out, terms, max(len(out)-1, 0)
}

// linesEnd is where the line protocol after an INSERT at i ends: at a semicolon outside a "text field". An apostrophe,
// -- and /* are ordinary characters there.
func linesEnd(s string, i int) int {
	for quoted := false; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '"':
			quoted = !quoted
		case ';':
			if !quoted {
				return i
			}
		}
	}
	return len(s)
}

// mongoStatementEnds reports whether a MongoDB shell statement ends at the ';' after seg, or whether that is inside a
// function body or a for (;;). The brackets tell, unless seg has a / that may start a regex jsRegexEnd does not know
// (after return, say), whose brackets are no brackets. Then, and before a statement is made longer, the parser decides:
// a text that parses is complete. One that does not is sent as a whole and fails as a whole, so no part of a broken
// function runs on its own.
func mongoStatementEnds(seg string, depth int, slash bool) bool {
	if depth == 0 && !slash {
		return true
	}
	if t := strings.TrimSpace(seg); strings.HasPrefix(t, "{") { // a command document
		seg = "(" + t + "\n)"
	}
	if longChain(seg) {
		return false
	}
	defer func() { recover() }() // a parser panic: not complete
	_, err := goja.Parse("", seg)
	return err == nil
}

func splitLines(text string) []Stmt {
	var out []Stmt
	off := 0
	for _, line := range strings.SplitAfter(text, "\n") {
		t := strings.TrimSpace(line)
		if strings.TrimLeftFunc(t, blank) != "" && !strings.HasPrefix(t, "#") {
			lead := len(line) - len(strings.TrimLeftFunc(line, unicode.IsSpace))
			out = append(out, Stmt{Text: t, Start: off + lead, End: off + lead + len(t)})
		}
		off += len(line)
	}
	return out
}

// atLineStart reports whether only blanks sit between the previous newline (or the start) and i.
func atLineStart(s string, i int) bool {
	for i > 0 && (s[i-1] == ' ' || s[i-1] == '\t') {
		i--
	}
	return i == 0 || s[i-1] == '\n'
}

// jsNewline reports whether JavaScript ends a line at s[i]: \n, \r, U+2028 or U+2029. Taking \n alone hid the code
// after "//x\r" from Split and from the read-only check.
func jsNewline(s string, i int) bool {
	return s[i] == '\n' || s[i] == '\r' || strings.HasPrefix(s[i:], "\u2028") || strings.HasPrefix(s[i:], "\u2029")
}

// jsLineEnd is the index of the first line end at or after i, or len(s).
func jsLineEnd(s string, i int) int {
	for i < len(s) && !jsNewline(s, i) {
		i++
	}
	return i
}

// jsRegexEnd returns the index after a JavaScript regex literal starting at s[i] (flags are left to the
// caller's word scan), or 0 when the '/' is a division or the literal is not closed on its line.
// shortcut: decides by the previous byte only, so `) / x /` or `} /re/` read as division; fine for shell one-liners.
func jsRegexEnd(s string, i int) int {
	j := i - 1
	for j >= 0 && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '\r') {
		j--
	}
	if j >= 0 && !strings.ContainsRune("(,:=[{!&|?;+-*%<>~^", rune(s[j])) {
		return 0
	}
	class := false
	for k := i + 1; k < len(s); k++ {
		switch {
		case jsNewline(s, k):
			return 0
		case s[k] == '\\':
			k++
		case s[k] == '[':
			class = true
		case s[k] == ']':
			class = false
		case s[k] == '/' && !class:
			return k + 1
		}
	}
	return 0
}

// skipQuoted returns the index after the closing quote. backslash says \x escapes the next byte.
func skipQuoted(s string, i int, backslash bool) int {
	q := s[i]
	i++
	for i < len(s) {
		switch {
		case backslash && s[i] == '\\':
			i += 2
			continue
		case s[i] == q:
			if i+1 < len(s) && s[i+1] == q { // doubled quote
				i += 2
				continue
			}
			return i + 1
		}
		i++
	}
	return i
}

var dollarRe = regexp.MustCompile(`^\$([A-Za-z_\x80-\x{10ffff}][A-Za-z0-9_\x80-\x{10ffff}]*)?\$`)

func dollarTag(s string, i int) string {
	// $1 style parameters are not tags: the regexp requires $ident$ or $$.
	if i > 0 && (isWord(s[i-1])) {
		return ""
	}
	return dollarRe.FindString(s[i:])
}

func isWord(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// StatementAt picks the statement under the cursor; in trailing whitespace it picks the previous one.
func StatementAt(stmts []Stmt, offset int) (Stmt, bool) {
	var prev *Stmt
	for i := range stmts {
		s := &stmts[i]
		if offset >= s.Start && offset <= s.End {
			return *s, true
		}
		if s.End < offset {
			prev = s
		}
	}
	if prev != nil {
		return *prev, true
	}
	if len(stmts) > 0 {
		return stmts[0], true
	}
	return Stmt{}, false
}

// batchLine returns the index after a line that holds only the block terminator (/ on Oracle, GO on SQL Server)
// and starts at i, or 0 when the line is something else.
func batchLine(dialect, text string, i int) int {
	end := strings.IndexByte(text[i:], '\n')
	if end < 0 {
		end = len(text)
	} else {
		end += i
	}
	line := strings.TrimSpace(text[i:end])
	if dialect == "oracle" && line == "/" || dialect == "mssql" && strings.EqualFold(line, "GO") {
		return end
	}
	return 0
}

// bodyScan tells whether a ';' is still inside a routine body, where it ends an inner statement:
//   - sqlite: CREATE TRIGGER ... BEGIN ...; END (CASE ... END inside is counted)
//   - oracle: an anonymous block (BEGIN / DECLARE), WITH FUNCTION ... or CREATE ... PROCEDURE, FUNCTION, TRIGGER, PACKAGE or TYPE
//     BODY runs to a line holding only /
//   - mssql: CREATE / ALTER PROCEDURE, FUNCTION or TRIGGER runs to a GO line (or the end of the text)
//   - mysql: CREATE PROCEDURE, FUNCTION, TRIGGER or EVENT ... BEGIN ...; END, so a body needs no DELIMITER
//   - postgres: CREATE FUNCTION / PROCEDURE ... BEGIN ATOMIC ...; END, and the (...; ...) actions of CREATE RULE
//   - mariadb (which is mysql here): IF, CASE, LOOP, WHILE, REPEAT, FOR and BEGIN NOT ATOMIC outside a routine, see flowBlock
//   - bigquery, snowflake: the same blocks, BEGIN … END and routines, see flowBlock. A BigQuery script that starts with
//     DECLARE, or can end at a RETURN or RAISE, runs to the end of the text
//   - cql: BEGIN BATCH ...; APPLY BATCH
//
// The blocks of a T-SQL batch are put together afterwards, by joinBatches.
//
// It reads every part of a statement once and keeps the depth: a routine of thousands of statements read again from
// its CREATE at each ';' took seconds.
type bodyScan struct {
	dialect string
	begun   bool // the first part of the statement at start was read
	start   int  // where that statement starts
	next    int  // everything before it was read
	kind    bodyKind
	depth   int
	began   bool // the BEGIN of the body was seen
	flow    flowBlock
}

type bodyKind int

const (
	noBody    bodyKind = iota
	batchBody          // everything up to a / or GO line
	blockBody          // BEGIN ... END
	ruleBody           // PostgreSQL's parenthesised rule actions
	cqlBatch
	compound // statements that hold others: MariaDB, BigQuery, Snowflake
)

// open reports whether the statement that starts at start goes on after the ';' at end.
func (b *bodyScan) open(text string, start, end int) bool {
	if !b.begun || b.start != start {
		*b = bodyScan{dialect: b.dialect, begun: true, start: start, next: start}
		if !mayHaveBody(b.dialect, text[start:end]) {
			return false
		}
		seg := text[start:end]
		if scripted(b.dialect) {
			seg, b.flow.dialect = plainSpace(seg), b.dialect
		}
		b.kind = bodyOf(b.dialect, upper(scan(b.dialect, seg)))
	}
	if b.kind == noBody || b.kind == batchBody {
		return b.kind == batchBody
	}
	part := text[b.next:end] // a ';' outside strings and comments: no token spans two parts
	if scripted(b.dialect) {
		part = plainSpace(part)
	}
	up := upper(scan(b.dialect, part))
	b.next = end
	if b.kind == compound {
		return b.flow.read(up)
	}
	if b.kind == cqlBatch {
		n := len(up)
		return !(n >= 2 && up[n-2] == "APPLY" && up[n-1] == "BATCH")
	}
	for i, w := range up {
		prev, next := "", ""
		if i > 0 {
			prev = up[i-1]
		}
		if i+1 < len(up) {
			next = up[i+1]
		}
		switch {
		case b.kind == ruleBody:
			switch w {
			case "(":
				b.depth++
			case ")":
				b.depth--
			}
		case w == "BEGIN" && (b.dialect != "postgres" || next == "ATOMIC"):
			b.depth, b.began = b.depth+1, true
		case b.dialect == "postgres" && (!b.began || prev == "." || prev == "AS"): // before the body, or a name
		case w == "CASE" && !(b.dialect == "mysql" && prev == "END"): // MySQL's END CASE was counted at its END
			b.depth++
		case w == "END":
			if b.dialect == "mysql" {
				switch next { // END IF and the like close blocks that are not counted; END FOR is MariaDB's
				case "IF", "LOOP", "WHILE", "REPEAT", "FOR":
					continue
				}
			}
			b.depth--
		}
	}
	return b.depth > 0 || b.dialect == "sqlite" && !b.began
}

const gapRe = `(?is)^(?:\s+|--[^\n]*\n|#[^\n]*\n|/\*.*?\*/)*`

var createHeadRe = regexp.MustCompile(gapRe + `(?:CREATE|ALTER)\b`)

var myHeadRe = regexp.MustCompile(gapRe + "(?:(?:CREATE|ALTER|IF|CASE|LOOP|WHILE|REPEAT|FOR|BEGIN)\\b|[\\w$]+\\s*:|`)")

// mayHaveBody is a cheap test, so that a dump's INSERTs are not scanned twice.
func mayHaveBody(dialect, seg string) bool {
	switch dialect {
	case "mysql":
		return myHeadRe.MatchString(seg)
	case "postgres":
		return createHeadRe.MatchString(seg)
	case "bigquery", "snowflake":
		up := upper(scanN(dialect, plainSpace(seg), 8))
		return opensScript(dialect, up) || makesRoutine(dialect, up)
	}
	return dialect == "sqlite" || dialect == "oracle" || dialect == "mssql" || dialect == "cql"
}

// bodyOf tells from the start of a statement (up to its first ';') what kind of body it opens.
func bodyOf(dialect string, up []string) bodyKind {
	if len(up) == 0 {
		return noBody
	}
	switch {
	case dialect == "bigquery" && (up[0] == "DECLARE" || up[0] == "RETURN" || up[0] == "RAISE"): // a variable lives as long as the script
		return batchBody
	case scripted(dialect):
		return compound // mayHaveBody asked for it
	case dialect == "oracle" && len(up) == 1 && up[0] == "BEGIN": // BEGIN; opens no block, but a transaction on a pinned connection
		return noBody
	case dialect == "cql" && up[0] == "BEGIN":
		return cqlBatch
	case dialect == "oracle" && (up[0] == "BEGIN" || up[0] == "DECLARE" || up[0] == "WITH" && len(up) > 1 && (up[1] == "FUNCTION" || up[1] == "PROCEDURE")):
		return batchBody
	case dialect == "mysql" && opensMariaBlock(up):
		return compound
	case up[0] != "CREATE" && up[0] != "ALTER":
		return noBody
	}
	head := up[1:min(len(up), 8)]
	switch dialect {
	case "mysql":
		head = up[1:min(len(up), 14)] // CREATE OR REPLACE DEFINER = `u` @ `h` AGGREGATE FUNCTION
	case "postgres":
		head = up[1:min(len(up), 4)] // CREATE OR REPLACE FUNCTION
	}
	for _, w := range head {
		routine := false
		switch w {
		case "TRIGGER":
			routine = dialect != "postgres" // it only names a function there
		case "PROCEDURE", "FUNCTION":
			routine = dialect != "sqlite"
		case "PROC", "PACKAGE":
			routine = dialect == "oracle" || dialect == "mssql"
		case "EVENT":
			routine = dialect == "mysql"
		case "TYPE":
			routine = dialect == "oracle" && hasAny(up[:min(len(up), 8)], "BODY")
		case "RULE":
			if dialect == "postgres" {
				return ruleBody
			}
		case "TABLE", "VIEW", "INDEX", "DATABASE", "SCHEMA", "USER", "ROLE":
			return noBody
		case "SEQUENCE":
			if dialect != "mysql" {
				return noBody
			}
		}
		switch {
		case !routine:
		case dialect == "oracle" || dialect == "mssql":
			return batchBody
		default:
			return blockBody // shortcut: a MySQL body that is a bare IF or loop without BEGIN is still cut at its first ';' and needs DELIMITER
		}
	}
	return noBody
}
