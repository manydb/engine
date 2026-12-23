package db

import (
	"regexp"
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
func scan(dialect, s string) []tok {
	var out []tok
	n := len(s)
	dialect, lex := cutLexer(dialect)
	r := rulesFor(dialect)
	pg, my, js := r.pg, dialect == "mysql", dialect == "mongo"
	execComment := 0 // inside /*! ... */: the text is code, only the delimiters are skipped
	for i := 0; i < n; {
		c := s[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case js && c == '/' && i+1 < n && s[i+1] == '/': // JavaScript: // comments, and -- is the decrement operator
			for i < n && s[i] != '\n' {
				i++
			}
		case r.slashes && c == '/' && i+1 < n && s[i+1] == '/': // CQL
			for i < n && s[i] != '\n' {
				i++
			}
		case !js && c == '-' && i+1 < n && s[i+1] == '-' && (!my || i+2 >= n || s[i+2] == ' ' || s[i+2] == '\t' || s[i+2] == '\n' || s[i+2] == '\r'):
			for i < n && s[i] != '\n' && !(r.cr && s[i] == '\r') {
				i++
			}
		case c == '#' && r.hash:
			for i < n && s[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && s[i+1] == '*':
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
		case dialect == "influxql" && c == '/' && influxRegexEnd(s, i) > 0:
			i = influxRegexEnd(s, i)
			out = append(out, tok{s: "\""})
		case r.qquote && c == '\'' && i > 0 && (s[i-1] == 'q' || s[i-1] == 'Q') && qQuoteEnd(s, i) > 0:
			i = qQuoteEnd(s, i)
			out = append(out, tok{s: "'"})
		case r.triple && (c == '\'' || c == '"') && strings.HasPrefix(s[i:], strings.Repeat(string(c), 3)):
			i = tripleEnd(s, i)
			out = append(out, tok{s: string(c)})
		case c == '\'' || c == '"' || c == '`':
			backslash := r.backslash
			if c == '`' && (dialect == "mysql" || dialect == "mariadb") {
				backslash = false
			}
			if pg && c == '\'' && i > 0 && (s[i-1] == 'E' || s[i-1] == 'e') && (i < 2 || !isWord(s[i-2])) {
				backslash = true // E'...' strings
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

// hasWrite reports a write keyword; REPLACE( is the string function, not the statement.
func hasWrite(ts []tok) bool {
	for i, t := range ts {
		w := strings.ToUpper(t.s)
		if !t.word || !writeWords[w] {
			continue
		}
		if w == "REPLACE" && i+1 < len(ts) && ts[i+1].s == "(" {
			continue
		}
		return true
	}
	return false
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

// mongoSafe lists the shell methods a read-only statement may call. Anything else called with
// parentheses (runCommand, adminCommand, eval, forEach, deleteMany, ...) makes the statement
// "not read-only": an allow-list fails safe, a deny-list does not.
var mongoSafe = map[string]bool{}
var mongoHelpers = map[string]bool{} // BSON value constructors: the only calls a plain document may contain

func init() {
	for _, m := range strings.Fields(`ObjectId ISODate NumberLong NumberInt NumberDecimal Date RegExp UUID BinData Timestamp MinKey MaxKey Long Int32 Double Decimal128`) {
		mongoHelpers[m], mongoSafe[m] = true, true
	}
	for _, m := range strings.Fields(`find findOne countDocuments count estimatedDocumentCount distinct aggregate getIndexes
		getCollectionNames getCollectionInfos getCollection getName stats sort limit skip project projection toArray pretty
		explain hint collation batchSize min max maxTimeMS size itcount hasNext next tryNext allowDiskUse comment`) {
		mongoSafe[m] = true
	}
}

var (
	mongoCmd      = regexp.MustCompile(`^\s*\{\s*["']?(\w+)`)
	mongoReadCmd  = map[string]bool{"find": true, "aggregate": true, "count": true, "distinct": true, "listCollections": true, "listDatabases": true, "ping": true, "buildInfo": true, "serverStatus": true, "dbStats": true, "collStats": true, "listIndexes": true, "hello": true, "isMaster": true}
	mongoWriteStr = regexp.MustCompile(`(?i)\$(out|merge|function|accumulator|where)\b|\\u|\\x|=>|\bfunction\b|\bwhile\b|\bfor\b|\beval\b`)
	mongoShow     = regexp.MustCompile(`(?i)^\s*(show\s+(collections|dbs|databases|tables|users|roles)|use\s+\w+)\s*;?\s*$`)
)

// callsOnly reports whether every call in ts is to a name in allowed, and there is no member
// access by string (db.coll["deleteMany"](...)).
func callsOnly(ts []tok, allowed map[string]bool) bool {
	for i, t := range ts {
		next := ""
		if i+1 < len(ts) {
			next = ts[i+1].s
		}
		switch {
		case t.word && next == "(" && !allowed[t.s]:
			return false
		case t.s == "[" && i > 0 && (ts[i-1].word || ts[i-1].s == ")" || ts[i-1].s == "]" || ts[i-1].s == "\""):
			return false
		}
	}
	return true
}

// MongoPlainDocument reports whether text is a document literal with nothing executable in it:
// no calls except BSON helpers like ObjectId(), no functions, no $where. The MongoDB driver uses
// it before evaluating relaxed (shell-style) filter text.
func MongoPlainDocument(text string) bool {
	return !strings.ContainsAny(text, "`") && !mongoWriteStr.MatchString(text) && callsOnly(scan("mongo", text), mongoHelpers)
}

func mongoReadOnly(stmt string) bool {
	if mongoShow.MatchString(stmt) {
		return true
	}
	// Template literals run ${...} before any tag is called, so nothing with a backtick is read-only.
	if strings.ContainsAny(stmt, "`") {
		return false
	}
	if mongoWriteStr.MatchString(stmt) { // checked on the raw text: strings and keys count too
		return false
	}
	ts := scan("mongo", stmt)
	if m := mongoCmd.FindStringSubmatch(stmt); m != nil {
		// a command document: its first key names the command, and nothing else may execute
		return mongoReadCmd[m[1]] && callsOnly(ts, mongoHelpers)
	}
	if len(ts) == 0 {
		return true
	}
	return ts[0].s == "db" && callsOnly(ts, mongoSafe)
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
func IsReadOnly(dialect, stmt string) bool {
	lexer := dialect
	dialect, lex := cutLexer(lexer)
	if strings.Contains(lex, LexMultibyte) && mayJoin(stmt) { // where a string ends depends on the server's reading
		return false
	}
	if f, ok := readOnlyExtra[dialect]; ok {
		return f(stmt)
	}
	switch dialect {
	case "redis":
		f := strings.Fields(strings.TrimSpace(stmt))
		if len(f) == 0 {
			return true
		}
		cmd := strings.ToUpper(f[0])
		if cmd == "CONFIG" || cmd == "CLIENT" || cmd == "MEMORY" || cmd == "OBJECT" { // only the GET/LIST/INFO subcommands
			return len(f) > 1 && (strings.EqualFold(f[1], "GET") || strings.EqualFold(f[1], "LIST") || strings.EqualFold(f[1], "INFO") ||
				strings.EqualFold(f[1], "USAGE") || strings.EqualFold(f[1], "ENCODING") || strings.EqualFold(f[1], "FREQ") || strings.EqualFold(f[1], "IDLETIME"))
		}
		return redisRead[cmd]
	case "mongo":
		return mongoReadOnly(stmt)
	}
	return sqlReadOnly(lexer, stmt)
}

func sqlReadOnly(lexer, stmt string) bool {
	dialect, _ := cutLexer(lexer)
	ts := scan(lexer, stmt)
	for i, t := range ts {
		if t.s == ";" && i < len(ts)-1 {
			return false // several statements: not provably read-only
		}
	}
	for len(ts) > 0 && ts[0].s == "(" {
		ts = ts[1:]
	}
	if len(ts) == 0 {
		return true
	}
	up := upper(ts)
	if dialect == "postgres" && bracketWrite(ts, up) {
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
		return true
	case "FROM": // ClickHouse: FROM t SELECT a
		return dialect == "clickhouse" && !hasWrite(ts)
	case "WITH":
		return !hasWrite(ts) && !(dialect == "mysql" && advancesSequence(up))
	case "EXPLAIN":
		if hasAny(up[1:], "ANALYZE", "ANALYSE") {
			return !hasWrite(ts[1:]) // EXPLAIN ANALYZE runs the statement; EXECUTE/CALL/DO count as writes
		}
		return true
	}
	return false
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

// bracketWrite finds CockroachDB's statement source, FROM [stmt], holding anything but a read:
// SELECT * FROM [DELETE FROM t RETURNING *] deletes. PostgreSQL has no such syntax, so on it this never matches
// (a [ after FROM, JOIN or a comma is a syntax error there).
func bracketWrite(ts []tok, up []string) bool {
	for i := 1; i+1 < len(ts); i++ {
		if ts[i].s != "[" || !(up[i-1] == "FROM" || up[i-1] == "JOIN" || ts[i-1].s == ",") {
			continue
		}
		switch up[i+1] {
		case "SELECT", "SHOW", "VALUES", "TABLE", "WITH":
			if !hasWrite(ts[i+1:]) {
				continue
			}
		case "EXPLAIN":
			if !hasAny(up[i+1:], "ANALYZE", "ANALYSE") {
				continue
			}
		}
		return true
	}
	return false
}

// advancesSequence spots NEXTVAL(..), SETVAL(..) and NEXT VALUE FOR, which change a MariaDB sequence.
func advancesSequence(up []string) bool {
	for i, t := range up {
		if t == "NEXTVAL" || t == "SETVAL" || t == "NEXT" && i+2 < len(up) && up[i+1] == "VALUE" && up[i+2] == "FOR" {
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
func hasCode(dialect, text string) bool { return len(scan(dialect, text)) > 0 }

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
	cr        bool // a carriage return ends a -- comment too (PostgreSQL, SQL Server)
	triple    bool // '''...''' and """...""" strings (BigQuery)
}

func rulesFor(dialect string) lexRules {
	switch dialect {
	case "postgres", "duckdb": // DuckDB parses with libpg_query: same comments, E'' and $$ rules
		return lexRules{pg: true, dollar: true, cr: true}
	case "sqlite":
		return lexRules{bracket: true}
	case "cql":
		return lexRules{dollar: true, slashes: true}
	case "partiql", "elasticsearch":
		return lexRules{}
	case "athena", "influxsql": // Trino does not nest comments, DataFusion does
		return lexRules{nested: dialect == "influxsql"}
	case "influxql":
		return lexRules{backslash: true}
	case "mssql":
		return lexRules{bracket: true, nested: true, cr: true}
	case "oracle":
		return lexRules{qquote: true}
	case "snowflake":
		return lexRules{dollar: true, backslash: true, slashes: true}
	case "bigquery":
		return lexRules{backslash: true, hash: true, triple: true}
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
