package db

import (
	"strings"
	"unicode"
)

// StatementRangeAt is the byte range [start, end) of the statement of text under offset (in trailing
// whitespace, the previous one), cut by Split; ok is false when text holds no statement.
// (StatementAt, taking already-split statements, predates it and keeps its signature.)
func StatementRangeAt(dialect, text string, offset int) (start, end int, ok bool) {
	s, ok := StatementAt(Split(dialect, text), offset)
	return s.Start, s.End, ok
}

// EditableSelect reports whether stmt is a single SELECT from one table (optionally aliased) whose select list
// is * or plain column references (an alias only if it repeats the column name), with no JOIN, GROUP BY, DISTINCT, UNION, HAVING, window
// function or subquery in the select list or FROM. WHERE, ORDER BY and LIMIT may be anything.
// The caller still has to check the primary key columns are in the select list.
func EditableSelect(stmt, dialect string) (schema, table string, ok bool) {
	schema, table, _, _, ok = editableSelect(stmt, dialect)
	return
}

// editableSelect also says where the table's name is written: stmt[at:to].
func editableSelect(stmt, dialect string) (schema, table string, at, to int, ok bool) {
	defer stopPanic(func() { ok = false })
	toks, good := lexSelect(stmt, dialect)
	if !good || len(toks) == 0 || !strings.EqualFold(toks[0].s, "select") || toks[0].quoted {
		return
	}
	// split into select list, FROM clause and tail at depth 0
	from, depth := -1, 0
	for i, t := range toks {
		if t.quoted {
			continue
		}
		switch {
		case t.s == "(":
			depth++
		case t.s == ")":
			depth--
		case depth == 0:
			switch strings.ToLower(t.s) {
			case "union", "intersect", "except", "group", "having", "window", "into", "distinct", "join", "with", "for", "returning":
				return
			case "from":
				if from < 0 {
					from = i
				}
			}
		}
	}
	if from < 2 || depth != 0 {
		return
	}
	tail := len(toks)
	for i := from + 1; i < len(toks); i++ {
		if t := toks[i]; !t.quoted && (t.s == "(" || isOneOf(t.s, "where", "order", "limit", "offset", "fetch")) {
			if t.s == "(" {
				return // a subquery or function in FROM
			}
			tail = i
			break
		}
	}
	// select list: comma separated [qualifier.]column [[AS] alias] or * or qualifier.*
	items, cur := [][]sqlTok{}, []sqlTok{}
	for _, t := range toks[1:from] {
		if !t.quoted && t.s == "," {
			items, cur = append(items, cur), nil
			continue
		}
		cur = append(cur, t)
	}
	items = append(items, cur)
	for _, it := range items {
		if !plainColumn(it) {
			return
		}
	}
	// FROM: name[.name] [[AS] alias]
	ref := toks[from+1 : tail]
	i := 0
	var parts []string
	for {
		if i >= len(ref) || !ref[i].ident() {
			return
		}
		parts = append(parts, serverName(ref[i], dialect))
		i++
		if i+1 < len(ref) && !ref[i].quoted && ref[i].s == "." {
			i++
			continue
		}
		break
	}
	if len(parts) > 2 {
		return
	}
	first, last := ref[0].at, ref[i-1].end
	if i < len(ref) && !ref[i].quoted && strings.EqualFold(ref[i].s, "as") {
		i++
	}
	if i < len(ref) {
		if !ref[i].ident() {
			return
		}
		i++
	}
	if i != len(ref) {
		return
	}
	if len(parts) == 2 {
		return parts[0], parts[1], first, last, true
	}
	return "", parts[0], first, last, true
}

// NameWhatWasRead writes the schema of the table the server says it read (Result.From) into a SELECT that names the table without one.
// The statement then means that table on every connection: an edit, a refresh and Load more need no search path.
func NameWhatWasRead(stmt string, res *Result, caps Capabilities) string {
	if res == nil || res.From == nil || res.From.Schema == "" {
		return stmt
	}
	schema, table, at, to, ok := editableSelect(stmt, caps.NameDialect())
	d, known := DialectFor(caps.Dialect)
	if !ok || !known || schema != "" || table != res.From.Name {
		return stmt
	}
	return stmt[:at] + d.QualifiedName(*res.From) + stmt[to:]
}

// serverName is the name the server looks up: an unquoted one is folded, so select * from users reads USERS on Oracle,
// even when a table "users" exists too.
func serverName(t sqlTok, dialect string) string {
	switch {
	case t.quoted:
	case dialect == "oracle" || dialect == "snowflake": // every letter, as Oracle does with ü, ß and ı too
		return strings.ToUpper(t.s)
	case dialect == "cockroach":
		return strings.ToLower(t.s)
	case dialect == "postgres": // A to Z only: Ünder stays Ünder
		return strings.Map(func(r rune) rune {
			if r >= 'A' && r <= 'Z' {
				return r + 'a' - 'A'
			}
			return r
		}, t.s)
	}
	return t.s
}

// NameDialect is the dialect EditableSelect needs for a connection: CockroachDB speaks PostgreSQL's, but folds names
// differently.
func (c Capabilities) NameDialect() string {
	if c.Explain == "cockroach" {
		return c.Explain
	}
	return c.Dialect
}

// FindTable is the table of objs that a name from EditableSelect stands for; schema "" matches any. Where the server
// does not tell upper from lower case, a name written in another case is found too, as long as only one table fits.
func FindTable(objs []Object, schema, name, dialect string) (ref ObjRef, ok bool) {
	fits := 0
	for _, o := range objs {
		if o.Kind != KindTable {
			continue
		}
		if o.Name == name && (schema == "" || o.Schema == schema) {
			return o.ObjRef, true
		}
		if strings.EqualFold(o.Name, name) && (schema == "" || strings.EqualFold(o.Schema, schema)) {
			ref = o.ObjRef
			fits++
		}
	}
	return ref, fits == 1 && isOneOf(dialect, "mysql", "mariadb", "sqlite", "duckdb", "mssql")
}

func isOneOf(s string, words ...string) bool {
	for _, w := range words {
		if strings.EqualFold(s, w) {
			return true
		}
	}
	return false
}

type sqlTok struct {
	s      string
	quoted bool // a quoted identifier (s is unquoted) or a string literal
	str    bool

	at, end int // where it is written
}

func (t sqlTok) ident() bool {
	if t.str {
		return false
	}
	if t.quoted {
		return true
	}
	r := []rune(t.s)
	return len(r) > 0 && (unicode.IsLetter(r[0]) || r[0] == '_') && !isOneOf(t.s, "where", "order", "limit", "offset", "fetch", "on", "using", "natural", "cross", "inner", "left", "right", "full", "outer")
}

// plainColumn: * | name | q.name | q.* | name [AS] alias (q may be schema.table, so up to three parts).
func plainColumn(it []sqlTok) bool {
	i := 0
	if len(it) == 1 && !it[0].quoted && it[0].s == "*" {
		return true
	}
	for n := 0; ; n++ {
		if i >= len(it) || n > 2 {
			return false
		}
		if !it[i].quoted && it[i].s == "*" && n > 0 {
			return i == len(it)-1
		}
		if !it[i].ident() {
			return false
		}
		i++
		if i+1 < len(it) && !it[i].quoted && it[i].s == "." {
			i++
			continue
		}
		break
	}
	// an alias is allowed only when it repeats the column's own name: the web edits by result column name,
	// so `name AS id` would write the wrong column.
	col := it[i-1]
	same := func(a sqlTok) bool { return a.ident() && strings.EqualFold(a.s, col.s) && col.s != "*" }
	if i < len(it) && !it[i].quoted && strings.EqualFold(it[i].s, "as") {
		i++
		return i == len(it)-1 && same(it[i])
	}
	return i == len(it) || i == len(it)-1 && same(it[i])
}

// lexSelect splits SQL into words, quoted identifiers, string literals and single punctuation bytes, dropping
// comments and a trailing ';'. ok is false on an unterminated quote or a second statement.
// On MySQL/MariaDB a "double quoted" token is a string (default sql_mode), not an identifier.
func lexSelect(s, dialect string) (toks []sqlTok, ok bool) { return lexQuery(s, dialect, false) }

// lexQuery is lexSelect that can also read [name] as a quoted identifier (SQL Server).
func lexQuery(s, dialect string, brackets bool) (toks []sqlTok, ok bool) {
	return lexStatements(s, dialect, brackets, false)
}

// lexStatements is lexQuery that takes several statements when many is set: a ; between them is a token then.
func lexStatements(s, dialect string, brackets, many bool) (toks []sqlTok, ok bool) {
	dialect, lex := cutLexer(dialect)
	if dialect == "mariadb" {
		dialect = "mysql"
	}
	r, my := rulesFor(dialect), dialect == "mysql"
	dqString := my && !strings.Contains(lex, LexAnsi)
	execComment := 0 // inside /*! ... */, which MySQL runs
	i, n := 0, len(s)
	for i < n {
		c, at, had := s[i], i, len(toks)
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case c == '-' && i+1 < n && s[i+1] == '-' && (!my || i+2 >= n || s[i+2] <= ' '), c == '#' && r.hash, r.slashes && strings.HasPrefix(s[i:], "//"):
			i = lineEnd(s, i, r)
		case my && (strings.HasPrefix(s[i:], "/*!") || strings.HasPrefix(s[i:], "/*M!")):
			execComment++
			for i += 3; i < n && (s[i] == '!' || s[i] >= '0' && s[i] <= '9'); i++ {
			}
		case execComment > 0 && strings.HasPrefix(s[i:], "*/"):
			execComment--
			i += 2
		case c == '/' && i+1 < n && s[i+1] == '*':
			depth := 1
			for i += 2; depth > 0; i++ {
				switch {
				case i+1 >= n:
					return nil, false
				case s[i] == '*' && s[i+1] == '/':
					depth--
					i++
				case (r.pg || r.nested) && s[i] == '/' && s[i+1] == '*':
					depth++
					i++
				}
			}
		case r.qquote && c == '\'' && i > 0 && (s[i-1] == 'q' || s[i-1] == 'Q') && qQuoteEnd(s, i) > 0:
			i = qQuoteEnd(s, i)
			toks = append(toks, sqlTok{quoted: true, str: true})
		case r.triple && (c == '\'' || c == '"') && strings.HasPrefix(s[i:], strings.Repeat(string(c), 3)):
			i = tripleEnd(s, i)
			toks = append(toks, sqlTok{quoted: true, str: true})
		case r.pg && c == '\'':
			esc := escapes(lex, c, pgEscapes(s, i))
			j := pgString(s, i, esc)
			if j <= i+1 || s[j-1] != c {
				return nil, false
			}
			toks = append(toks, sqlTok{s: pgStringValue(s, i, j, esc), quoted: true, str: true})
			i = j
		case c == '\'' || c == '"' || c == '`' && !r.tick:
			backslash := r.backslash && (c != '`' || !my)
			j := skipQuoted(s, i, escapes(lex, c, backslash))
			if j > n || j <= i+1 || s[j-1] != c {
				return nil, false
			}
			body := strings.ReplaceAll(s[i+1:j-1], string(c)+string(c), string(c))
			toks = append(toks, sqlTok{s: body, quoted: true, str: c == '\'' || c == '"' && dqString})
			i = j
		case c == '[' && brackets:
			var name strings.Builder
			for i++; ; i++ {
				if i >= n {
					return nil, false
				}
				if s[i] == ']' {
					if i+1 >= n || s[i+1] != ']' {
						break
					}
					i++
				}
				name.WriteByte(s[i])
			}
			toks = append(toks, sqlTok{s: name.String(), quoted: true})
			i++
		case c == ';':
			if strings.TrimSpace(strings.TrimLeft(s[i:], "; \t\r\n")) == "" {
				return toks, true
			}
			if !many {
				return nil, false
			}
			toks = append(toks, sqlTok{s: ";"})
			i++
		case r.dollar && dollarTag(s, i) != "":
			tag := dollarTag(s, i)
			j := strings.Index(s[i+len(tag):], tag)
			if j < 0 {
				return nil, false
			}
			toks = append(toks, sqlTok{s: s[i+len(tag) : i+len(tag)+j], quoted: true, str: true})
			i += j + 2*len(tag)
		case isWord(c) || c > 127 || c == '$':
			j := i
			for j < n && (isWord(s[j]) || s[j] > 127 || s[j] == '$') {
				j++
			}
			toks = append(toks, sqlTok{s: s[i:j]})
			i = j
		default:
			toks = append(toks, sqlTok{s: string(c)})
			i++
		}
		if len(toks) > had {
			toks[had].at, toks[had].end = at, i
		}
	}
	return toks, true
}
