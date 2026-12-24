package db

import (
	"regexp"
	"strings"
)

// outlivesTx are PostgreSQL's own functions that a read-only transaction runs and its ROLLBACK does not undo: a
// replication slot made this way keeps the server's WAL until its disk is full, and reading a logical slot consumes it.
const outlivesTx = `pg_(?:create|copy|drop|sync)_\w*replication_slots?|pg_replication_slot_advance|pg_logical_slot_get_\w+|pg_replication_origin_\w+|pg_stat_reset\w*|pg_import_system_collations`

// sideEffectRe matches functions that change state or reach outside the database even inside a statement the
// keyword classifier calls read-only. A trailing identifier tail (dblink_exec, lo_put, ...) is part of the match,
// and a call needs the "(" so a column that happens to be named copy is fine. The query_to_xml and cursor_to_xml
// families run the SQL text they are given, which string concatenation can hide from this filter, so they are refused outright.
// CockroachDB's crdb_internal functions include ones that reset statistics, request bundles or force errors; the
// postgres dialect covers it, and no PostgreSQL function lives in a schema of that name.
var sideEffectRe = regexp.MustCompile(`(?i)\b(set_config|pg_notify|pg_promote|pg_logical_emit_message|pg_file_\w+|dblink\w*|lo_\w+|lowrite|` + outlivesTx + `|pg_backup_\w+|pg_start_backup|pg_stop_backup|pg_wal_replay_(?:pause|resume)|pg_log_backend_memory_contexts|pg_terminate_backend|pg_cancel_backend|pg_read_file|pg_read_binary_file|pg_stat_file|pg_ls_\w+|pg_switch_wal|pg_create_restore_point|pg_reload_conf|pg_rotate_logfile|pg_(?:try_)?advisory_\w+|query_to_xml\w*|cursor_to_xml\w*|setval|nextval|copy|crdb_internal\s*\.\s*\w+)\s*\(`)

// sideEffectByDialect adds each dialect's own file, network and lock primitives. LOAD_FILE and INTO OUTFILE pass
// START TRANSACTION READ ONLY; ClickHouse table functions read files and URLs.
var sideEffectByDialect = map[string]*regexp.Regexp{
	"mysql":      mysqlSideEffect,
	"mariadb":    mysqlSideEffect,
	"mssql":      regexp.MustCompile(`(?i)\b(openquery|openrowset|next\s+value\s+for)\b`), // the first two send text to another server
	"sqlite":     regexp.MustCompile(`(?i)\b(load_extension|writefile)\s*\(`),
	"oracle":     regexp.MustCompile(`(?i)\b(nextval|utl_\w+|dbms_(?:sql|scheduler|job|pipe|lock|session|ldap|xmlgen|xmlquery))\b`),
	"snowflake":  regexp.MustCompile(`(?i)\b(nextval|system\$\w+)\b`),
	"clickhouse": regexp.MustCompile(`(?i)\b(file|url|urlcluster|s3|s3cluster|remote|remotesecure|hdfs|hdfscluster|executable|azureblobstorage|gcs|mysql|postgresql|mongodb|odbc|jdbc|sqlite|input|cluster|clusterallreplicas|deltalake|iceberg|hudi)\s*\(`),
}

// mysqlSideEffect: a function needs its "(" as above, so that a column called sleep is fine. MySQL takes more than \s for a blank there.
var mysqlSideEffect = regexp.MustCompile(`(?i)\b(load_file|get_lock|release_lock|release_all_locks|sleep|benchmark|sys_exec|sys_eval)[\x00-\x20\x7f-\x{10ffff}]*\(|\b(into\s+(?:outfile|dumpfile)|load\s+data)\b`)

// copyStmtRe is COPY used as a statement keyword (COPY t TO PROGRAM ...), which has no "(" after it.
var copyStmtRe = regexp.MustCompile(`(?i)^\s*copy\b`)

// uescRe is a Postgres U&"..." identifier, whose \XXXX escapes can spell any function name past the filter.
var uescRe = regexp.MustCompile(`(?i)\bu&\s*"`)

// dollarTagRe is db's tag rule: digits are allowed after the first character ($a1$), or the closing tag is
// missed and the rest of the statement is blanked in the copy the deny-list sees.
var dollarTagRe = regexp.MustCompile(`^\$(?:[A-Za-z_\x80-\xff][A-Za-z0-9_\x80-\xff]*)?\$`)

// SideEffect returns the first denied function or verb in stmt ("" = none). It matches on a copy of the
// statement with comments and string literals removed and quoted identifiers unquoted, so 'copy' in a literal or
// "-- copy this" does not trip it while "dblink_exec"(...) still does.
func SideEffect(dialect, stmt string) string {
	if uescRe.MatchString(stmt) {
		return "a unicode-escaped identifier"
	}
	return anyReading(dialect, stmt, func(text string) string { return sideEffectIn(dialect, text) })
}

// anyReading is the first thing that check finds in one of the readings of stmt, without its comments and literals.
func anyReading(lexer, stmt string, check func(text string) string) string {
	all := readings(lexer, stmt)
	if len(all) == 0 {
		return "a comment that not every server reads alike"
	}
	for _, r := range all {
		if fn := check(stripLiterals(r.lexer, r.stmt)); fn != "" {
			return fn
		}
	}
	return ""
}

// sideEffectIn is SideEffect on a text that has no comments and literals any more.
func sideEffectIn(dialect, c string) string {
	if copyStmtRe.MatchString(c) {
		return "copy"
	}
	if m := sideEffectRe.FindStringSubmatch(c); m != nil {
		return strings.ToLower(m[1])
	}
	base, _ := cutLexer(dialect)
	if re := sideEffectByDialect[base]; re != nil {
		if m := re.FindStringSubmatch(c); m != nil {
			return strings.ToLower(strings.Join(strings.Fields(strings.Join(m[1:], "")), " "))
		}
	}
	return ""
}

// stripLiterals blanks comments and string literals and unquotes "ident" and `ident`.
func stripLiterals(dialect, sql string) string {
	return strip(dialect, sql, func(ident string) string { return ident }, nil)
}

// strip writes name's answer for each quoted identifier and lit's for each '...' and $tag$...$tag$ string (nil = an empty string).
func strip(dialect, sql string, name, lit func(text string) string) string {
	if lit == nil {
		lit = func(string) string { return "''" }
	}
	var b strings.Builder
	dialect, lex := cutLexer(dialect)
	my := dialect == "mysql" || dialect == "mariadb"
	r := rulesFor(dialect)
	for i := 0; i < len(sql); {
		c := sql[i]
		switch {
		case c == '-' && strings.HasPrefix(sql[i:], "--") && (!my || i+2 >= len(sql) || sql[i+2] <= ' '), c == '#' && r.hash, r.slashes && strings.HasPrefix(sql[i:], "//"): // MySQL reads 5--3 as 5 - -3
			i = lineEnd(sql, i, r)
			b.WriteByte(' ')
		case my && (strings.HasPrefix(sql[i:], "/*!") || strings.HasPrefix(sql[i:], "/*M!")):
			// /*!50000 SELECT ... */ runs on MySQL: keep the body, drop only the marker and its version digits (NEW-2)
			i += 3
			for i < len(sql) && (sql[i] == '!' || sql[i] >= '0' && sql[i] <= '9') {
				i++
			}
			b.WriteByte(' ')
		case c == '/' && strings.HasPrefix(sql[i:], "/*"):
			depth := 0
			for i < len(sql) {
				if strings.HasPrefix(sql[i:], "/*") && (depth == 0 || r.pg || r.nested) {
					depth++
					i += 2
				} else if strings.HasPrefix(sql[i:], "*/") {
					depth--
					i += 2
					if depth == 0 {
						break
					}
				} else {
					i++
				}
			}
			b.WriteByte(' ')
		case r.qquote && c == '\'' && i > 0 && (sql[i-1] == 'q' || sql[i-1] == 'Q') && qQuoteEnd(sql, i) > 0:
			i = qQuoteEnd(sql, i)
			b.WriteString("''")
		case r.triple && (c == '\'' || c == '"') && strings.HasPrefix(sql[i:], strings.Repeat(string(c), 3)):
			i = tripleEnd(sql, i)
			b.WriteString("''")
		case r.pg && c == '\'':
			esc := escapes(lex, c, pgEscapesIn(lex, sql, i))
			end := pgString(sql, i, esc)
			b.WriteString(lit(pgStringValue(sql, i, end, esc)))
			i = end
		case r.pg && c == '\v': // a blank to PostgreSQL 16, but not to a regular expression
			b.WriteByte(' ')
			i++
		case r.pg && identByte(c): // whole, so that the $ in a name opens no string
			j := i
			for j < len(sql) && pgIdent(sql[j]) {
				j++
			}
			b.WriteString(sql[i:j])
			i = j
		case c == '\'':
			// backslash escapes: PostgreSQL only in E'...'
			esc := r.backslash || (i > 0 && (sql[i-1] == 'e' || sql[i-1] == 'E') && (i < 2 || !identByte(sql[i-2])))
			esc = escapes(lex, c, esc)
			i++
			from := i
			for i < len(sql) {
				if esc && sql[i] == '\\' {
					i += 2
					continue
				}
				if sql[i] == '\'' {
					if i+1 < len(sql) && sql[i+1] == '\'' {
						i += 2
						continue
					}
					break
				}
				i++
			}
			b.WriteString(lit(strings.ReplaceAll(sql[from:min(i, len(sql))], "''", "'")))
			i++
		case c == '$' && dialect != "mysql" && dialect != "mariadb":
			if tag := dollarTagRe.FindString(sql[i:]); tag != "" && (i == 0 || !identByte(sql[i-1])) {
				i += len(tag)
				body, _, _ := strings.Cut(sql[i:], tag)
				b.WriteString(lit(body))
				i = min(i+len(body)+len(tag), len(sql))
				break
			}
			b.WriteByte(c)
			i++
		case c == '"' || c == '`' && !r.tick:
			esc := escapes(lex, c, r.backslash && (c != '`' || !my))
			j := i + 1
			for j < len(sql) {
				if esc && sql[j] == '\\' {
					j += 2
					continue
				}
				if sql[j] == c {
					if j+1 < len(sql) && sql[j+1] == c {
						j += 2
						continue
					}
					break
				}
				j++
			}
			if j > len(sql) {
				j = len(sql)
			}
			b.WriteByte(' ')
			b.WriteString(name(strings.ReplaceAll(sql[i+1:min(j, len(sql))], string(c)+string(c), string(c))))
			b.WriteByte(' ')
			i = j + 1
		case c == '[' && r.bracket:
			j := bracketEnd(sql, i, r.nested)
			b.WriteString(" " + name(strings.TrimSuffix(sql[i+1:j], "]")) + " ")
			i = j
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String()
}

func identByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// escapesRe are the functions that still change something inside a read-only transaction: dblink runs its SQL on a
// connection of its own, the file functions write on the server, outlivesTx is not undone, sys_exec runs a program,
// INTO OUTFILE writes a file on the server, and set_config can turn the read-only setting of the connection off.
var escapesRe = map[string]*regexp.Regexp{
	"postgres": regexp.MustCompile(`(?i)\b(dblink\w*|lo_(?:export|import|unlink|create|creat|put|from_bytea|open|truncate\w*)|lowrite|pg_file_\w+|set_config|` + outlivesTx + `)\s*\(`),
	"mysql":    regexp.MustCompile(`(?i)\b(sys_exec|sys_eval)\s*\(|\b(into\s+(?:outfile|dumpfile))\b`),
	"mssql":    regexp.MustCompile(`(?i)\b(openquery|openrowset)\s*\(`),
	"athena":   regexp.MustCompile(`(?i)\b(system\s*\.\s*query)\s*\(`), // sends its text to the database behind a federated catalog
}

// EscapesReadOnly returns the function in stmt that a read_only connection must refuse by name, because the server's
// read-only mode does not stop it ("" = none).
func EscapesReadOnly(dialect, stmt string) string {
	lexer := dialect
	if dialect, _ = cutLexer(lexer); dialect == "mariadb" {
		dialect = "mysql"
	}
	re := escapesRe[dialect]
	if re == nil {
		return ""
	}
	if dialect == "postgres" && uescRe.MatchString(stmt) {
		return "a unicode-escaped identifier"
	}
	return anyReading(lexer, stmt, func(text string) string { return escapesIn(dialect, text) })
}

func escapesIn(dialect, c string) string {
	if m := escapesRe[dialect].FindStringSubmatch(c); m != nil {
		return strings.ToLower(strings.Join(strings.Fields(strings.Join(m[1:], "")), " "))
	}
	return ""
}

var calledRe = regexp.MustCompile(`([\w$\x{80}-\x{10ffff}]+|\x01)\s*\(`)

// CalledNames lists every name that stands before a "(" in stmt, lower-cased and once: the functions it calls, and
// keywords, types and aliases with them. ok is false when a quoted name there cannot be told apart from the text
// around it.
func CalledNames(dialect, stmt string) (names []string, ok bool) {
	c := strip(dialect, stmt, func(ident string) string {
		for i := range len(ident) {
			if !identByte(ident[i]) && ident[i] != '$' {
				return "\x01"
			}
		}
		return ident
	}, nil)
	seen := map[string]bool{}
	for _, m := range calledRe.FindAllStringSubmatch(c, -1) {
		if m[1] == "\x01" {
			return nil, false
		}
		if n := strings.ToLower(m[1]); !seen[n] {
			seen[n] = true
			names = append(names, n)
		}
	}
	return names, true
}
