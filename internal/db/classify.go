package db

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// tok is one lexical token outside comments and string literals. Strings and quoted identifiers
// collapse to a single placeholder token so their contents can never look like keywords.
type tok struct {
	s    string
	word bool
}

// scan tokenizes text following each dialect's lexical rules, because a classifier that disagrees
// with the server about where a string or comment ends can be talked into hiding a write:
//   - postgres: ” only inside '...' (backslashes only in E'...'), nested /* */, $tag$...$tag$, # is an operator
//   - mysql: backslash escapes, # and "-- " comments, and /*! ... */ is executed code, not a comment
//   - clickhouse: backslash escapes (also inside backticks), # and -- comments
//
// Whatever the tokenizer cannot decide errs towards "code", never towards "comment".
func scan(dialect, s string) []tok { return scanN(dialect, s, 0) }

// scanN is scan that stops once it has limit tokens (0 = all of them), for callers that only look at the start.
func scanN(dialect, s string, limit int) []tok { return scanC(dialect, s, limit, new(bool)) }

// scanC is scanN that also tells whether it passed a comment.
func scanC(dialect, s string, limit int, comment *bool) []tok {
	var out []tok
	n := len(s)
	dialect, lex := cutLexer(dialect)
	r := rulesFor(dialect)
	pg, my, js := r.pg, dialect == "mysql", dialect == "mongo"
	prev := tok{}    // influxql: the token before this one
	execComment := 0 // inside /*! ... */: the text is code, only the delimiters are skipped
	for i := 0; i < n && (limit <= 0 || len(out) < limit); {
		c := s[i]
		switch {
		case c == BOM[0] && strings.HasPrefix(s[i:], BOM): // at the start of a word a blank, as SQLite reads it
			i += len(BOM)
		case dialect == "influxql":
			end, t := influxToken(s, i, prev)
			if t.s != "" {
				out, prev = append(out, t), t
			} else if c == '-' || c == '/' {
				*comment = true
			}
			i = end
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case js && c == '/' && i+1 < n && s[i+1] == '/': // JavaScript: // comments, and -- is the decrement operator
			*comment = true
			i = jsLineEnd(s, i)
		case r.slashes && c == '/' && i+1 < n && s[i+1] == '/': // CQL
			*comment = true
			i = lineEnd(s, i, r)
		case !js && c == '-' && i+1 < n && s[i+1] == '-' && (!my || i+2 >= n || s[i+2] == ' ' || s[i+2] == '\t' || s[i+2] == '\n' || s[i+2] == '\r'):
			*comment = true
			i = lineEnd(s, i, r)
		case c == '#' && r.hash:
			*comment = true
			i = lineEnd(s, i, r)
		case c == '/' && i+1 < n && s[i+1] == '*':
			*comment = true
			if my && i+2 < n && (s[i+2] == '!' || (s[i+2] == 'M' && i+3 < n && s[i+3] == '!')) {
				execComment++
				i += 3
				for i < n && s[i] >= '0' && s[i] <= '9' { // version number after /*!
					i++
				}
				continue
			}
			depth := 1
			i += 2
			for i < n && depth > 0 {
				switch {
				case (pg || r.nested) && s[i] == '/' && i+1 < n && s[i+1] == '*':
					depth++
					i += 2
				case s[i] == '*' && i+1 < n && s[i+1] == '/':
					depth--
					i += 2
				default:
					i++
				}
			}
		case c == '*' && execComment > 0 && i+1 < n && s[i+1] == '/':
			execComment--
			i += 2
		case js && c == '/' && jsRegexEnd(s, i) > 0:
			i = jsRegexEnd(s, i)
			out = append(out, tok{s: "\""})
		case r.qquote && c == '\'' && i > 0 && (s[i-1] == 'q' || s[i-1] == 'Q') && qQuoteEnd(s, i) > 0:
			i = qQuoteEnd(s, i)
			out = append(out, tok{s: "'"})
		case r.triple && (c == '\'' || c == '"') && strings.HasPrefix(s[i:], strings.Repeat(string(c), 3)):
			i = tripleEnd(s, i)
			out = append(out, tok{s: string(c)})
		case pg && c == '\'':
			i = pgString(s, i, escapes(lex, c, pgEscapesIn(lex, s, i)))
			out = append(out, tok{s: "'"})
		case c == '\'' || c == '"' || c == '`' && !r.tick:
			backslash := r.backslash
			if c == '`' && (dialect == "mysql" || dialect == "mariadb") {
				backslash = false
			}
			if dialect == "clickhouse" {
				backslash = true
			}
			i = skipQuoted(s, i, escapes(lex, c, backslash))
			out = append(out, tok{s: string(c)})
		case c == '[' && r.bracket: // SQLite [identifier]: no escapes, ends at the first ]; SQL Server doubles ]] inside
			i = bracketEnd(s, i, r.nested)
			out = append(out, tok{s: "\""})
		case c == '$' && r.dollar:
			if tag := dollarTag(s, i); tag != "" {
				if j := strings.Index(s[i+len(tag):], tag); j >= 0 {
					i += len(tag) + j + len(tag)
				} else {
					i = n
				}
				out = append(out, tok{s: "$$"})
				continue
			}
			out = append(out, tok{s: "$"})
			i++
		case dialect == "mssql" && (isWord(c) || c > 127 || c == '@' || c == '#'):
			j := tsqlWordEnd(s, i)
			if j == i { // a Unicode blank: SQL Server takes these for spaces
				_, w := utf8.DecodeRuneInString(s[i:])
				i += w
				continue
			}
			out = append(out, tok{s: s[i:j], word: true})
			i = j
		case pg && c >= '0' && c <= '9': // servers before 15 read 1INTO as two words
			j := i
			for j < n && s[j] >= '0' && s[j] <= '9' {
				j++
			}
			if e := j; e < n && s[e]|32 == 'e' {
				if e++; e < n && (s[e] == '+' || s[e] == '-') {
					e++
				}
				for ; e < n && s[e] >= '0' && s[e] <= '9'; e++ {
					j = e + 1
				}
			}
			out = append(out, tok{s: s[i:j], word: true})
			i = j
		case isWord(c) || c > 127:
			j := i
			for j < n && (isWord(s[j]) || s[j] > 127 || pg && s[j] == '$') { // PostgreSQL identifiers may contain $ after the first char
				j++
			}
			out = append(out, tok{s: s[i:j], word: true})
			i = j
		default:
			out = append(out, tok{s: string(c)})
			i++
		}
	}
	return out
}

// tsqlWordEnd is the index after the T-SQL name, @variable, #table or number at i; i itself when the character there
// belongs to none. A number ends where its digits do: SELECT 1DELETE FROM t is two statements to SQL Server.
func tsqlWordEnd(s string, i int) int {
	digits := func(j int, hex bool) int {
		for j < len(s) && (s[j] >= '0' && s[j] <= '9' || hex && (s[j]|32 >= 'a' && s[j]|32 <= 'f')) {
			j++
		}
		return j
	}
	if s[i] >= '0' && s[i] <= '9' {
		if s[i] == '0' && i+1 < len(s) && s[i+1]|32 == 'x' {
			return digits(i+2, true)
		}
		j := digits(i, false)
		if j < len(s) && s[j]|32 == 'e' {
			j++
			if j < len(s) && (s[j] == '+' || s[j] == '-') {
				j++
			}
			j = digits(j, false)
		}
		return j
	}
	for i < len(s) {
		c, w := utf8.DecodeRuneInString(s[i:])
		if !(c == '_' || c == '@' || c == '#' || c == '$' || unicode.IsLetter(c) || unicode.IsDigit(c) || unicode.IsMark(c)) {
			break
		}
		i += w
	}
	return i
}

func upper(ts []tok) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = strings.ToUpper(t.s)
	}
	return out
}

var writeWords = map[string]bool{"INSERT": true, "UPDATE": true, "DELETE": true, "MERGE": true, "CREATE": true, "DROP": true,
	"ALTER": true, "TRUNCATE": true, "REPLACE": true, "UPSERT": true, "INTO": true, "GRANT": true, "REVOKE": true, "COPY": true,
	"EXECUTE": true, "CALL": true, "DO": true} // standalone VACUUM/SET/... are already non-SELECT first tokens

// hasWrite reports a word that starts a statement that writes. The same words are functions, and names where the dialect
// does not reserve them: they are passed over only where no statement can start. What cannot be told stays a write.
func hasWrite(dialect string, ts []tok) bool {
	at := func(i int) string {
		if i < 0 || i >= len(ts) {
			return ""
		}
		return strings.ToUpper(ts[i].s)
	}
	inQuery := []bool{false} // for each open bracket: a query has begun in it, so what follows a comma there is an expression or a table
	for i, t := range ts {
		top := len(inQuery) - 1
		switch t.s {
		case "(", "[":
			inQuery = append(inQuery, false)
		case ")", "]":
			if inQuery = inQuery[:top]; top == 0 { // ts starts inside a bracket
				inQuery = []bool{false}
			}
		}
		if !t.word {
			continue
		}
		w, prev := strings.ToUpper(t.s), at(i-1)
		if (w == "SELECT" || w == "FROM") && !beforeCTEName[prev] {
			inQuery[top] = true
		}
		if !writeWords[w] || w == "CREATE" && prev == "SHOW" && (i == 1 || at(i-2) == "(" || at(i-2) == "[") {
			continue
		}
		if w != "INTO" && (writeFunction(dialect, w, at(i+1)) || nameThere(dialect, ts, i, at, inQuery[top])) {
			continue
		}
		return true
	}
	return false
}

// writeFunction tells the functions TRUNCATE(x, 1), REPLACE(..), MySQL's INSERT(..) and ClickHouse's merge(..) from the
// statements: none of those has a bracket right behind its first word.
func writeFunction(dialect, w, next string) bool {
	if next != "(" {
		return false
	}
	switch w {
	case "REPLACE", "TRUNCATE":
		return true
	case "INSERT":
		return dialect == "mysql" || dialect == "snowflake"
	case "MERGE":
		return dialect == "clickhouse"
	}
	return false
}

// beforeCTEName are the words and characters in a WITH that a name follows, even one called select.
var beforeCTEName = map[string]bool{"WITH": true, "RECURSIVE": true, ",": true, "AS": true, ".": true, "BY": true, "SET": true, "CYCLE": true, "USING": true}

// beforeName are the words and characters that an expression or a table follows in a query.
var beforeName = map[string]bool{"SELECT": true, "FROM": true, "JOIN": true, "DISTINCT": true, "WHERE": true, "AND": true, "OR": true, "NOT": true, "ON": true, "HAVING": true,
	"WHEN": true, "THEN": true, "ELSE": true, "CASE": true, ",": true, "=": true, "<": true, "+": true, "-": true, "/": true, "|": true}

// cteBefore are the words and brackets in front of a WITH that begins the CTEs of a query.
var cteBefore = map[string]bool{"(": true, "[": true, ")": true, "ANALYZE": true, "ANALYSE": true, "VERBOSE": true}

// nameThere says whether the write word at i can only be the name of a column, an alias or a CTE. Of what
// follows it only AS and the characters listed count: a table can stand there (UPDATE t), OR (SQLite's UPDATE OR IGNORE t)
// and even a dot (MySQL's UPDATE .t).
func nameThere(dialect string, ts []tok, i int, at func(int) string, inQuery bool) bool {
	switch prev := at(i - 1); {
	case prev == ">" && (at(i-2) == "|" || at(i-2) == ">"): // an operator that chains statements, as BigQuery's |>
		return false
	case prev == "FOR" || prev == "KEY": // FOR UPDATE, FOR NO KEY UPDATE
		return false
	case prev == "WITH" && i > 1 && !cteBefore[at(i-2)]: // a WITH in the middle of a statement begins no CTE
		return false
	}
	switch at(i + 1) {
	case "AS", ",", ")", "=", "<", ">", "+", "-", "/", "|":
		return true
	case ":":
		return at(i+2) == ":"
	}
	switch prev := at(i - 1); prev {
	case "AS":
		return true
	case ".": // of t.update, not of the number in 1.
		return i > 1 && (ts[i-2].word && !(ts[i-2].s[0] >= '0' && ts[i-2].s[0] <= '9') || ts[i-2].s == "\"" || ts[i-2].s == "`")
	case "*":
		return inQuery && dialect == "clickhouse" && at(i) == "REPLACE" // SELECT * REPLACE x + 1 AS x
	case "BY":
		return at(i-2) == "ORDER" || at(i-2) == "GROUP" || at(i-2) == "PARTITION"
	default:
		return inQuery && beforeName[prev]
	}
}

// ReturnsRows reports a write that answers with rows: a RETURNING clause, or T-SQL's OUTPUT. The word counts as a
// clause only outside strings, comments and quoted names, and not as a column that is set or listed.
func ReturnsRows(dialect, stmt string) bool {
	ts := scan(dialect, stmt)
	for i, t := range ts {
		w := strings.ToUpper(t.s)
		if !t.word || w != "RETURNING" && (w != "OUTPUT" || dialect != "mssql") || i > 0 && ts[i-1].s == "." || i+1 == len(ts) {
			continue
		}
		if n := ts[i+1].s; n != "=" && n != "," && n != ")" && n != "." {
			return true
		}
	}
	return false
}

// WithWrites reports a WITH whose own statement, behind the last CTE, is an INSERT, UPDATE, DELETE, MERGE or REPLACE. It
// tells a count from rows, not a write from a read: that is IsReadOnly's, which doubts more.
func WithWrites(dialect, stmt string) bool {
	up := upper(scan(dialect, stmt))
	for len(up) > 0 && up[0] == "(" {
		up = up[1:]
	}
	if len(up) == 0 || up[0] != "WITH" {
		return false
	}
	for depth, i := 0, 1; i < len(up); i++ {
		switch up[i] {
		case "(":
			depth++
			continue
		case ")":
			depth--
			continue
		}
		if depth > 0 || up[i-1] != ")" { // the statement follows the ) of a CTE; elsewhere the word is a name
			continue
		}
		switch up[i] {
		case "INSERT", "UPDATE", "DELETE", "MERGE", "REPLACE":
			return true
		case "SELECT", "VALUES", "TABLE", "FROM":
			return false
		}
	}
	return false
}

var redisRead = map[string]bool{}

func init() {
	for _, c := range strings.Fields(`GET MGET GETRANGE STRLEN EXISTS TYPE TTL PTTL EXPIRETIME KEYS SCAN RANDOMKEY DBSIZE
		HGET HMGET HGETALL HKEYS HVALS HLEN HEXISTS HSCAN HSTRLEN LRANGE LLEN LINDEX SMEMBERS SCARD SISMEMBER SMISMEMBER
		SRANDMEMBER SSCAN SINTER SUNION SDIFF ZRANGE ZRANGEBYSCORE ZRANGEBYLEX ZREVRANGE ZREVRANGEBYSCORE ZCARD ZCOUNT
		ZSCORE ZRANK ZREVRANK ZSCAN XLEN XRANGE XREVRANGE XINFO PING INFO TIME ECHO CONFIG OBJECT MEMORY
		BITCOUNT BITPOS GETBIT PFCOUNT GEODIST GEOPOS GEOSEARCH JSON.GET CLIENT LASTSAVE`) {
		redisRead[c] = true
	}
}

// ReadOnlyRefusal is the message every front end shows when a read_only connection is asked to change data.
const ReadOnlyRefusal = "this connection is read-only; data-changing statements are refused"

// WritesRefused says whether a read_only connection must refuse stmts: one of them is not read-only.
// PostgreSQL and MySQL also enforce it on the server; the other engines rely on this check alone.
func WritesRefused(dialect string, stmts []Statement) bool {
	for _, st := range stmts {
		if !st.ReadOnly && !IsReadOnly(dialect, st.Text) {
			return true
		}
	}
	return false
}

// IsReadOnly says whether a statement is SELECT/EXPLAIN/SHOW-like, which Alert/Safe Mode 2 let through.
// It is a keyword heuristic on a dialect-aware token stream: a SELECT that calls a side-effecting
// function still counts as read-only. When in doubt it answers false (the user is asked once more).
// shortcut: no real parser; replace with one if Safe Mode 2 bypasses show up in practice.
func IsReadOnly(dialect, stmt string) (read bool) {
	defer stopPanic(func() { read = false })
	lexer := dialect
	dialect, lex := cutLexer(lexer)
	if strings.Contains(lex, LexMultibyte) && mayJoin(stmt) { // where a string ends depends on the server's reading
		return false
	}
	switch dialect {
	case "redis":
		return redisReadOnly(stmt)
	case "mongo":
		return mongoReadOnly(stmt)
	}
	extra := readOnlyExtra[dialect]
	all := readings(lexer, stmt)
	for _, r := range all {
		if extra != nil && !extra(r.stmt) || extra == nil && !sqlReadOnly(r.lexer, r.stmt) {
			return false
		}
	}
	return len(all) > 0
}

type reading struct{ lexer, stmt string }

// readings are the ways in which the servers behind one dialect read a statement: it is a read only when it is one in
// each of them. None = that cannot be said.
func readings(lexer, stmt string) []reading {
	var out []reading
	dialect, _ := cutLexer(lexer)
	for _, text := range lineReadings(stmt) {
		switch {
		case dialect == "postgres" && strings.Contains(text, "b'"):
			out = append(out, reading{lexer, text}, reading{lexer + "+" + LexCockroach, text})
		case (dialect == "mysql" || dialect == "mariadb") && oddDashRe.MatchString(text):
			return nil
		case (dialect == "mysql" || dialect == "mariadb") && (strings.Contains(text, "/*!") || strings.Contains(text, "/*M!")):
			versions := versionedReadings(lexer, text)
			if versions == nil {
				return nil
			}
			out = append(out, versions...)
		default:
			out = append(out, reading{lexer, text})
		}
	}
	return out
}

// oddLineEnds are the characters besides a line feed that end a line for some programs, and so perhaps a comment for
// some server. A \r\n is no question: its \n ends the line for all of them.
var oddLineEnds = strings.NewReplacer("\v", "\n", "\f", "\n", "\u0085", "\n", "\u2028", "\n", "\u2029", "\n")

// lineReadings are the texts that stmt can be when it is not known which characters end a -- comment. Cassandra,
// BigQuery, PostgreSQL and SQL Server take a \r alone for one, MySQL, CockroachDB, SQLite and ClickHouse do not, and
// some servers cannot be asked. So each kind is tried as a line feed and as a blank; for the text around the comments
// and in strings the two are the same.
func lineReadings(stmt string) []string {
	out := []string{stmt}
	crlf := strings.Count(stmt, "\r\n")
	if strings.Count(stmt, "\r") > crlf {
		const kept = "\x00\n" // stands for \r\n meanwhile
		s := strings.ReplaceAll(stmt, "\r\n", kept)
		for _, as := range []string{"\n", " "} {
			out = append(out, strings.ReplaceAll(strings.ReplaceAll(s, "\r", as), kept, "\r\n"))
		}
	}
	if oddLineEnds.Replace(stmt) != stmt {
		for _, s := range out[max(0, len(out)-2):] {
			out = append(out, oddLineEnds.Replace(s))
		}
	}
	return out
}

func sqlReadOnly(lexer, stmt string) bool {
	dialect, _ := cutLexer(lexer)
	ts := scan(lexer, stmt)
	for i, t := range ts {
		if t.s == ";" && i < len(ts)-1 {
			return false // several statements: not provably read-only
		}
		if dialect == "influxql" && t.s == influxBroken {
			return false
		}
	}
	for len(ts) > 0 && ts[0].s == "(" {
		ts = ts[1:]
	}
	if len(ts) == 0 {
		return true
	}
	if dialect == "duckdb" {
		ts = unpivotNames(ts)
	}
	up := upper(ts)
	if dialect == "postgres" && (bracketWrite(ts, up) || cteWrite(up)) {
		return false
	}
	if dialect == "mssql" {
		return (up[0] == "SELECT" || up[0] == "WITH") && !tsqlWrite(up)
	}
	switch up[0] {
	case "SELECT", "VALUES", "TABLE":
		if dialect == "mysql" && advancesSequence(up) { // MariaDB: reading NEXTVAL moves the sequence
			return false
		}
		return !hasAny(up, "INTO")
	case "SHOW", "DESCRIBE", "DESC", "EXISTS":
		return dialect != "mysql" || up[0][0] != 'D' || explainReads(dialect, ts[1:]) // MySQL's DESC is EXPLAIN
	case "FROM": // ClickHouse and DuckDB: FROM t SELECT a
		return (dialect == "clickhouse" || dialect == "duckdb") && !hasWrite(dialect, ts)
	case "PIVOT", "PIVOT_WIDER", "PIVOT_LONGER", "UNPIVOT", "SUMMARIZE":
		return dialect == "duckdb" && !hasWrite(dialect, ts)
	case "WITH":
		return !hasWrite(dialect, ts) && !(dialect == "mysql" && advancesSequence(up))
	case "EXPLAIN":
		return explainReads(dialect, ts[1:])
	case "PRAGMA":
		return pragmaReads(dialect, up[1:])
	case "CHECKSUM", "HELP": // CHECKSUM TABLE t, HELP 'topic'
		return dialect == "mysql" && (up[0] == "HELP" || len(up) > 1 && up[1] == "TABLE")
	}
	return false
}

// unpivotNames leaves out the INTO of UNPIVOT t ON a, b INTO NAME n VALUE v, which names columns. DuckDB has no SELECT INTO,
// and an INSERT INTO name still has its first word.
func unpivotNames(ts []tok) []tok {
	unpivot, out := false, make([]tok, 0, len(ts))
	for i, t := range ts {
		w := strings.ToUpper(t.s)
		unpivot = unpivot || w == "UNPIVOT" || w == "PIVOT_LONGER"
		if !(unpivot && w == "INTO" && i+1 < len(ts) && strings.EqualFold(ts[i+1].s, "NAME")) {
			out = append(out, t)
		}
	}
	return out
}

// The PRAGMAs of SQLite and DuckDB that only read: alone, and those that take the name of a table, an index or a count with it.
// PRAGMA foreign_keys reads and PRAGMA foreign_keys(0) sets; optimize, wal_checkpoint, incremental_vacuum, shrink_memory and
// import_database do something without any value. Whatever is not listed counts as a write.
var pragmaAlone, pragmaOf = map[string]map[string]bool{}, map[string]map[string]bool{}

func init() {
	set := func(into map[string]map[string]bool, dialect, names string) {
		into[dialect] = map[string]bool{}
		for _, n := range strings.Fields(strings.ToUpper(names)) {
			into[dialect][n] = true
		}
	}
	set(pragmaOf, "sqlite", `table_info table_xinfo table_list index_list index_info index_xinfo foreign_key_list foreign_key_check integrity_check quick_check`)
	set(pragmaAlone, "sqlite", `table_list foreign_key_check integrity_check quick_check
		application_id auto_vacuum automatic_index busy_timeout cache_size cache_spill cell_size_check checkpoint_fullfsync collation_list
		compile_options data_version database_list defer_foreign_keys encoding foreign_keys freelist_count fullfsync function_list hard_heap_limit
		ignore_check_constraints journal_mode journal_size_limit legacy_alter_table locking_mode max_page_count mmap_size module_list page_count
		page_size pragma_list query_only read_uncommitted recursive_triggers reverse_unordered_selects schema_version secure_delete
		soft_heap_limit synchronous temp_store threads trusted_schema user_version wal_autocheckpoint writable_schema`)
	set(pragmaOf, "duckdb", `table_info storage_info`)
	set(pragmaAlone, "duckdb", `show_tables show_tables_expanded show_databases database_list database_size version platform user_agent collations functions`)
}

// pragmaReads judges what follows PRAGMA: a listed name, on SQLite behind a schema and a dot, and at most one name or number
// in parentheses.
func pragmaReads(dialect string, up []string) bool {
	if n := len(up); n > 0 && up[n-1] == ";" {
		up = up[:n-1]
	}
	if dialect == "sqlite" && len(up) > 2 && up[1] == "." {
		up = up[2:]
	}
	switch len(up) {
	case 1:
		return pragmaAlone[dialect][up[0]]
	case 4:
		return pragmaOf[dialect][up[0]] && up[1] == "(" && up[3] == ")"
	}
	return false
}

// readVerbs start the statements that EXPLAIN ANALYZE, which runs them, and a CockroachDB CTE may hold and still read.
var readVerbs = map[string]bool{"SELECT": true, "WITH": true, "VALUES": true, "TABLE": true, "SHOW": true, "FROM": true}

// explainReads judges what follows EXPLAIN. Without ANALYZE nothing runs. An option in quotes can be ANALYZE as well:
// EXPLAIN ("analyze") DELETE FROM t deletes.
func explainReads(dialect string, ts []tok) bool {
	up := upper(ts)
	runs, i := hasAny(up, "ANALYZE", "ANALYSE"), 0
options:
	for i < len(ts) {
		switch {
		case up[i] == "ANALYZE" || up[i] == "ANALYSE" || up[i] == "VERBOSE":
			i++
		case up[i] == "FORMAT" && i+2 < len(ts) && ts[i+1].s == "=":
			i += 3
		case ts[i].s == "(" && i+1 < len(ts) && ts[i+1].s != "(" && !readVerbs[up[i+1]]:
			for ; i < len(ts) && ts[i].s != ")"; i++ {
				runs = runs || ts[i].s == "\""
			}
			i++
		default:
			break options
		}
	}
	if !runs {
		return true
	}
	for i < len(ts) && ts[i].s == "(" {
		i++
	}
	return i < len(ts) && readVerbs[up[i]] && !hasWrite(dialect, ts)
}

var tsqlWriteWords = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`INTO INSERT UPDATE DELETE MERGE EXEC EXECUTE CREATE ALTER DROP TRUNCATE GRANT REVOKE DENY BACKUP
		RESTORE WRITETEXT UPDATETEXT BULK ADD TRIGGER WAITFOR OPEN CLOSE DBCC KILL SHUTDOWN RECONFIGURE CHECKPOINT SET SETUSER REVERT USE BEGIN COMMIT ROLLBACK SAVE`) {
		tsqlWriteWords[w] = true
	}
}

// tsqlWrite finds a statement that changes something behind a SELECT: T-SQL needs no ; between statements, so
// "SELECT * FROM t" and a DELETE on the next line are one text. All these words are reserved: a column or alias of that
// name must be quoted, which scan has already set apart.
func tsqlWrite(up []string) bool {
	at := func(i int) string {
		if i >= 0 && i < len(up) {
			return up[i]
		}
		return ""
	}
	for i, w := range up {
		switch w { // Service Broker and sequences: these words are not reserved, so their neighbours decide
		case "CONVERSATION":
			h := at(i + 1)
			if h == "GROUP" && at(i-1) == "GET" || at(i-1) == "ON" && at(i-2) == "SEND" || (at(i-1) == "END" || at(i-1) == "MOVE") && (h == "'" || strings.HasPrefix(h, "@")) {
				return true
			}
		case "RECEIVE":
			if at(i-1) == ";" {
				return true
			}
		case "VALUE": // NEXT VALUE FOR takes a number out of the sequence
			if at(i-1) == "NEXT" && at(i+1) == "FOR" {
				return true
			}
		}
		if !tsqlWriteWords[w] {
			continue
		}
		next := at(i + 1)
		if w == "MERGE" && (next == "JOIN" || next == "UNION") || w == "USE" && (next == "HINT" || next == "PLAN") { // query hints
			continue
		}
		return true
	}
	return false
}

// bracketWrite finds CockroachDB's statement source, FROM [stmt] or TABLE [stmt], holding anything but a read:
// SELECT * FROM [DELETE FROM t RETURNING *] deletes. PostgreSQL has no such syntax, so on it this never matches: a [
// after one of these words, a bracket or a comma is a syntax error there, save for the inner lists of ARRAY[[1], [2]].
func bracketWrite(ts []tok, up []string) bool {
	var array []bool // for each open bracket: the [ of an ARRAY, or of a list in one
	for i := 0; i+1 < len(ts); i++ {
		switch ts[i].s {
		case "(":
			array = append(array, false)
			continue
		case ")", "]":
			array = array[:max(0, len(array)-1)]
			continue
		case "[":
		default:
			continue
		}
		list := i > 0 && (ts[i-1].s == "[" || ts[i-1].s == ",") && len(array) > 0 && array[len(array)-1]
		array = append(array, list || i > 0 && ts[i-1].word && up[i-1] == "ARRAY")
		if list || i == 0 {
			continue
		}
		switch up[i+1] {
		case "SELECT", "SHOW", "VALUES", "TABLE", "WITH":
			if hasWrite("postgres", ts[i+1:]) {
				return true
			}
			continue
		case "EXPLAIN":
			if hasAny(up[i+2:], "ANALYZE", "ANALYSE") || !explainReads("postgres", ts[i+2:]) {
				return true
			}
			continue
		case "INSERT", "UPDATE", "UPSERT", "DELETE": // never an index, whatever stands before the [
			return true
		}
		switch up[i-1] {
		case "FROM", "JOIN", "TABLE", "LATERAL", "ONLY", "USING", ",", "(":
			return true
		}
	}
	return false
}

// cteWrite finds a CTE that holds anything but a read: CockroachDB takes any statement there that answers with rows,
// so WITH a AS (RESTORE ...) SELECT 1 restores. hasWrite knows the usual verbs; this refuses the ones it does not. It
// follows the grammar of PostgreSQL up to the statement itself, and what it cannot follow counts as a write.
func cteWrite(up []string) bool {
	if up[0] != "WITH" {
		return false
	}
	i := 1
	is := func(words ...string) bool { // steps over words when they come next
		for j, w := range words {
			if i+j >= len(up) || up[i+j] != w {
				return false
			}
		}
		i += len(words)
		return true
	}
	group := func() bool { // steps over ( ... )
		depth := 0
		for ; i < len(up); i++ {
			if up[i] == "(" {
				depth++
			} else if up[i] == ")" {
				depth--
			}
			if depth == 0 {
				i++
				return true
			}
		}
		return false
	}
	names := func() bool { // a, b SET c
		for i += 1; is(","); i++ {
		}
		if !is("SET") {
			return false
		}
		i++
		return true
	}
	reads := func(j int) bool { // the statement at j, in brackets or not, starts like a read
		for j < len(up) && up[j] == "(" {
			j++
		}
		return j < len(up) && (readVerbs[up[j]] || up[j] == "EXPLAIN")
	}
	is("RECURSIVE")
	for {
		i++ // the name
		if i < len(up) && up[i] == "(" && !group() {
			return true
		}
		if !is("AS") {
			return true
		}
		is("NOT")
		is("MATERIALIZED")
		if i >= len(up) || up[i] != "(" || !reads(i) || !group() {
			return true
		}
		if (is("SEARCH", "DEPTH", "FIRST", "BY") || is("SEARCH", "BREADTH", "FIRST", "BY")) && !names() {
			return true
		}
		if is("CYCLE") {
			if !names() {
				return true
			}
			for i < len(up) && up[i] != "USING" { // TO value DEFAULT value
				i++
			}
			i += 2
		}
		if !is(",") {
			return !reads(i)
		}
	}
}

// afterName follows a column called nextval. A call has a bracket there, perhaps with a blank before it that scan does not know (\v).
var afterName = map[string]bool{",": true, ")": true, "=": true, "<": true, ">": true, ";": true, "AS": true, "FROM": true, "IN": true, "IS": true, "ASC": true, "DESC": true, "LIMIT": true}

// advancesSequence spots NEXTVAL(..), SETVAL(..), Oracle mode's s.NEXTVAL and NEXT VALUE FOR, which change a MariaDB sequence.
func advancesSequence(up []string) bool {
	for i, t := range up {
		call := i+1 < len(up) && !afterName[up[i+1]] || i > 0 && up[i-1] == "."
		if (t == "NEXTVAL" || t == "SETVAL") && call || t == "NEXT" && i+2 < len(up) && up[i+1] == "VALUE" && up[i+2] == "FOR" {
			return true
		}
	}
	return false
}

func hasAny(toks []string, words ...string) bool {
	for _, t := range toks {
		for _, w := range words {
			if t == w {
				return true
			}
		}
	}
	return false
}

// hasCode reports whether text has anything besides whitespace and comments (used by Split).
func hasCode(dialect, text string) bool { return len(scanN(dialect, text, 1)) > 0 }

// readOnlyExtra holds classifiers registered with RegisterReadOnly; they replace the generic one for that dialect.
var readOnlyExtra = map[string]func(stmt string) bool{}

func RegisterReadOnly(dialect string, f func(stmt string) bool) { readOnlyExtra[dialect] = f }

// lexRules are the lexical facts about a dialect that Split and scan must agree with the server on:
// a classifier that thinks a string or comment is open when the server has closed it can be talked
// into hiding a write, so every dialect states each flag explicitly.
type lexRules struct {
	pg        bool // nested /* */, E'..' strings, identifiers may contain $
	dollar    bool // $tag$..$tag$ quoted strings
	backslash bool // \ escapes inside '..' "..": MySQL, ClickHouse, Mongo shell
	hash      bool // # starts a line comment
	slashes   bool // // starts a line comment (CQL)
	bracket   bool // [ident] quoting (SQLite, SQL Server)
	nested    bool // /* /* */ */ nests (SQL Server; PostgreSQL has it through pg)
	qquote    bool // q'[...]' alternative quoting (Oracle)
	cr        bool // a carriage return ends a line comment too (PostgreSQL, SQL Server, Cassandra, BigQuery). Where that is not known, readings tries both
	tick      bool // ` is a character of operators, not a quote (PostgreSQL)
	triple    bool // '''...''' and """...""" strings (BigQuery)
}

// lineEnd is the index of the end of the line comment at i.
func lineEnd(s string, i int, r lexRules) int {
	for i < len(s) && s[i] != '\n' && !(r.cr && s[i] == '\r') {
		i++
	}
	return i
}

func rulesFor(dialect string) lexRules {
	switch dialect {
	case "postgres", "duckdb": // DuckDB parses with libpg_query: same comments, E'' and $$ rules
		return lexRules{pg: true, dollar: true, cr: true, tick: true}
	case "sqlite":
		return lexRules{bracket: true}
	case "cql":
		return lexRules{dollar: true, slashes: true, cr: true}
	case "partiql", "elasticsearch":
		return lexRules{}
	case "athena", "influxsql": // Trino does not nest comments, DataFusion does
		return lexRules{nested: dialect == "influxsql"}
	case "influxql": // scan and Split read it with influxToken
		return lexRules{backslash: true, cr: true}
	case "mssql":
		return lexRules{bracket: true, nested: true, cr: true}
	case "oracle":
		return lexRules{qquote: true}
	case "snowflake":
		return lexRules{dollar: true, backslash: true, slashes: true}
	case "bigquery":
		return lexRules{backslash: true, hash: true, triple: true, cr: true}
	case "clickhouse":
		return lexRules{backslash: true, hash: true, dollar: true}
	}
	return lexRules{backslash: true, hash: dialect != "mongo"} // mysql, redis, mongo, unknown: the cautious superset
}

// bracketEnd is the index after the ] closing the [identifier] at i. doubled: ]] is a literal ] (SQL Server).
func bracketEnd(s string, i int, doubled bool) int {
	for j := i + 1; j < len(s); j++ {
		if s[j] != ']' {
			continue
		}
		if doubled && j+1 < len(s) && s[j+1] == ']' {
			j++
			continue
		}
		return j + 1
	}
	return len(s)
}

// qQuoteEnd is the index after an Oracle q'[...]' literal whose opening quote is at i (s[i-1] is the q), or 0
// when what follows is not one. The delimiter pairs with its bracket; any other character closes with itself.
func qQuoteEnd(s string, i int) int {
	if i >= 2 && isWord(s[i-2]) && !((s[i-2] == 'n' || s[i-2] == 'N') && (i < 3 || !isWord(s[i-3]))) {
		return 0 // the q ends a longer word: an ordinary string follows an identifier
	}
	if i+1 >= len(s) {
		return 0
	}
	open := s[i+1]
	if open == ' ' || open == '\t' || open == '\n' || open == '\r' || open == '\'' {
		return 0
	}
	end := open
	switch open {
	case '[':
		end = ']'
	case '(':
		end = ')'
	case '{':
		end = '}'
	case '<':
		end = '>'
	}
	if j := strings.Index(s[i+2:], string([]byte{end, '\''})); j >= 0 {
		return i + 2 + j + 2
	}
	return len(s)
}

// tripleEnd is the index after the BigQuery triple-quoted string that opens at i; a backslash escapes the next byte.
func tripleEnd(s string, i int) int {
	q := s[i : i+3]
	for j := i + 3; j < len(s); j++ {
		if s[j] == '\\' {
			j++
			continue
		}
		if strings.HasPrefix(s[j:], q) {
			return j + 3
		}
	}
	return len(s)
}
