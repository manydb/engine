package db

import (
	"bytes"
	"context"
	"io"
	"regexp"
	"slices"
	"strings"
)

// NamedDatabases are the databases that a SQL file, run with the database's own program (mysql or psql), chooses by itself:
// those it moves to, creates or drops, and on MySQL those it names in front of a table it writes to. dialect is mysql (MariaDB
// too) or postgres. Each is there once, in the order of the file.
// shortcut: files that the file runs (source, \i) are not read, and neither is SQL put together while it runs (PREPARE, DO).
func NamedDatabases(ctx context.Context, r io.Reader, dialect string) ([]string, error) {
	const small, large = 4 << 10, 1 << 20
	f := &sqlFile{r: r}
	var names []string
	term, window := ";", small
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := f.fill(window); err != nil {
			return nil, err
		}
		last := f.eof && len(f.buf) <= window
		text := string(f.buf[:min(window, len(f.buf))])
		stmts, terms, sure := SplitPart(dialect, term, text)
		if last {
			sure = len(stmts)
		}
		next, moved := 0, false // where the next part starts; moved: past text that is no SQL, which was split for nothing
		for i, s := range stmts {
			if at := psqlCommand(dialect, s.Text); at >= 0 { // it ends with its line. The one after the last whole statement can be judged, too
				at += s.Start
				end := strings.IndexByte(text[at:], '\n') + 1
				if end == 0 && !last {
					next = s.Start
					break
				} else if end == 0 {
					end = len(text) - at
				}
				line := text[at : at+end]
				names = add(names, statementDatabases(dialect, text[s.Start:at])...)
				names = add(names, psqlDatabase(line)...)
				f.drop(at + end)
				moved = true
				if psqlCopyRe.MatchString(line) {
					if err := f.dropCopy(ctx); err != nil {
						return nil, err
					}
				}
				break
			}
			if i >= sure {
				next, term = s.Start, terms[i]
				break
			}
			if dialect == "postgres" && copiesIn(s.Text) { // its rows follow, up to a line of \.
				f.drop(s.End)
				if err := f.dropLine(ctx); err != nil {
					return nil, err
				}
				if err := f.dropCopy(ctx); err != nil {
					return nil, err
				}
				moved = true
				break
			}
			names = add(names, statementDatabases(dialect, s.Text)...)
		}
		switch {
		case moved:
			window = small
		case last:
			return names, nil
		case next == 0: // not one whole statement in it
			window *= 2
		default:
			f.drop(next)
			window = max(window, min(window*2, large))
		}
	}
}

func add(names []string, more ...string) []string {
	for _, n := range more {
		if n != "" && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	return names
}

// sqlFile is the part of a file that was read and not used yet.
type sqlFile struct {
	r   io.Reader
	buf []byte
	eof bool
}

// fill reads until n bytes are there, or the file ends.
func (f *sqlFile) fill(n int) error {
	if f.eof || len(f.buf) >= n {
		return nil
	}
	had := len(f.buf)
	buf := make([]byte, n)
	copy(buf, f.buf)
	got, err := io.ReadFull(f.r, buf[had:])
	f.buf = buf[:had+got]
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		f.eof, err = true, nil
	}
	return err
}

func (f *sqlFile) drop(n int) { f.buf = f.buf[n:] }

// line is the next line with its end, however long.
func (f *sqlFile) line(ctx context.Context) ([]byte, error) {
	for from := 0; ; {
		if i := bytes.IndexByte(f.buf[from:], '\n'); i >= 0 {
			return f.buf[:from+i+1], nil
		}
		if f.eof {
			return f.buf, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		from = len(f.buf)
		if err := f.fill(max(64<<10, 2*from)); err != nil {
			return nil, err
		}
	}
}

func (f *sqlFile) dropLine(ctx context.Context) error {
	l, err := f.line(ctx)
	f.drop(len(l))
	return err
}

// dropCopy drops the rows of a COPY … FROM stdin and the \. after them.
func (f *sqlFile) dropCopy(ctx context.Context) error {
	for {
		l, err := f.line(ctx)
		if err != nil {
			return err
		}
		f.drop(len(l))
		if len(l) == 0 || string(bytes.TrimRight(l, "\r\n")) == `\.` {
			return nil
		}
	}
}

var (
	psqlCopyRe    = regexp.MustCompile(`(?i)^\\copy\s.*\sfrom\s+stdin\b`)
	psqlConnectRe = regexp.MustCompile(`^\\c(?:onnect)?((?:\s+(?:'(?:[^']|'')*'|"(?:[^"]|"")*"|[^\s\\])+)*)`)
	psqlArgRe     = regexp.MustCompile(`(?:'(?:[^']|'')*'|"(?:[^"]|"")*"|\S)+`)
	conninfoDBRe  = regexp.MustCompile(`^\s*dbname\s*=\s*(?:'((?:[^'\\]|\\.)*)'|([^\s'\\]+))\s*$`)
)

// psqlCommand is where the first \ of a PostgreSQL text outside its strings and comments is, -1 when there is none: a
// command of the psql program, also behind SQL (SELECT … \gexec).
func psqlCommand(dialect, s string) int {
	if dialect != "postgres" || strings.IndexByte(s, '\\') < 0 {
		return -1
	}
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == '\\':
			return i
		case c == '\'':
			i = pgString(s, i, pgEscapes(s, i))
		case c == '"':
			i = skipQuoted(s, i, false)
		case strings.HasPrefix(s[i:], "--"), strings.HasPrefix(s[i:], "/*"):
			i += codeStart(s[i:])
		case c == '$' && dollarTag(s, i) != "":
			tag := dollarTag(s, i)
			end := strings.Index(s[i+len(tag):], tag)
			if end < 0 {
				return -1
			}
			i += end + 2*len(tag)
		default:
			i++
		}
	}
	return -1
}

// copiesIn reports a COPY … FROM STDIN.
func copiesIn(stmt string) bool {
	if w := scanN("postgres", stmt, 1); len(w) == 0 || !strings.EqualFold(w[0].s, "COPY") {
		return false
	}
	w := upper(scan("postgres", stmt))
	for i := range w {
		if w[i] == "STDIN" && w[i-1] == "FROM" {
			return true
		}
	}
	return false
}

// psqlDatabase is the database that a \connect line goes to, none for the one that is open.
func psqlDatabase(line string) []string {
	m := psqlConnectRe.FindStringSubmatch(line)
	if m == nil {
		return nil
	}
	var args []string
	for _, a := range psqlArgRe.FindAllString(strings.TrimRight(m[1], "; \t\r\n"), -1) {
		if strings.HasPrefix(a, "-reuse-previous") {
			continue
		}
		if q := a[:1]; len(a) > 1 && (q == `"` || q == "'") && strings.HasSuffix(a, q) {
			a = strings.ReplaceAll(a[1:len(a)-1], q+q, q)
		}
		args = append(args, a)
	}
	name, host := "-", "-" // \connect database user host port, - for as it is
	if len(args) > 0 {
		name = args[0]
	}
	if len(args) > 2 {
		host = args[2]
	}
	if m := conninfoDBRe.FindStringSubmatch(name); m != nil {
		name = regexp.MustCompile(`\\(.)`).ReplaceAllString(m[1], "$1") + m[2]
	}
	switch {
	case strings.ContainsAny(name, "=") || strings.Contains(name, "://"): // not shown: a password can be in it
		return []string{"what a connection string names"}
	case host != "-":
		return []string{name + " on " + host}
	case name == "-":
		return nil
	}
	return []string{name}
}

const (
	fileGap  = `(?:\s|/\*(?s:.*?)\*/|--[^\n]*\n)`
	fileName = "(`(?:[^`]|``)+`|\"(?:[^\"]|\"\")+\"|[^\\s`\"'.,;()/=]+)"
)

var (
	fileDatabaseRe = regexp.MustCompile(`(?i)^` + fileGap + `*(?:CREATE|DROP|ALTER)(?:` + fileGap + `+OR` + fileGap + `+REPLACE)?` + fileGap + `+(?:DATABASE|SCHEMA)` +
		fileGap + `+(?:IF` + fileGap + `+(?:NOT` + fileGap + `+)?EXISTS` + fileGap + `*)?` + fileName)
	// the mysql program takes these from a line of their own, with or without a semicolon
	fileUseRe = regexp.MustCompile(`(?i)^` + fileGap + `*(?:(?:USE|CONNECT)` + fileGap + `+|USE|\\[ur]\s*)` + fileName)
	// INSERT INTO a.t and the like: the first table only
	fileTableRe = regexp.MustCompile(`(?i)^` + fileGap + `*(?:INSERT|REPLACE|UPDATE|DELETE|TRUNCATE|(?:CREATE|DROP|ALTER|LOCK)\b[^.;(` + "`" + `"]*?\b(?:TABLES?|VIEW))` +
		`(?:` + fileGap + `+(?:LOW_PRIORITY|HIGH_PRIORITY|DELAYED|QUICK|IGNORE|INTO|FROM|TABLE|IF|NOT|EXISTS)\b)*` + fileGap + `*` + fileName + `\s*\.\s*` + fileName)
)

// headLen is enough of a statement for the names at its start (64 characters each, quoted).
const headLen = 1 << 10

// statementDatabases are the databases that one statement of a file moves to, creates or drops, or writes to by name.
func statementDatabases(dialect, stmt string) []string {
	my := dialect == "mysql"
	stmt = stmt[leadingComments(dialect, stmt):]
	w := scanN(dialect, stmt, 12)
	if len(w) == 0 {
		return nil
	}
	head, first := stmt[:min(len(stmt), headLen)], strings.ToUpper(w[0].s)
	is := func(i int, words ...string) bool {
		return i < len(w) && w[i].word && slices.ContainsFunc(words, func(x string) bool { return strings.EqualFold(x, w[i].s) })
	}
	named := is(0, "CREATE", "DROP") && (is(1, "DATABASE", "SCHEMA") || is(1, "OR") && is(3, "DATABASE", "SCHEMA"))
	if !my {
		named = is(0, "CREATE", "DROP", "ALTER") && is(1, "DATABASE") // a SCHEMA is something else there
	}
	// ALTER DATABASE is left out on MySQL: mysqldump writes it, with the name of the dumped database, around a trigger or a
	// routine made under another collation, so a plain backup of one database has it too.
	moves := my && (first == "USE" || first == "CONNECT" || first == `\` && is(1, "u", "r"))
	dot, open := slices.Index(w, tok{s: "."}), slices.Index(w, tok{s: "("})
	writes := my && dot > 0 && (open < 0 || dot < open) && is(0, "INSERT", "REPLACE", "UPDATE", "DELETE", "TRUNCATE", "CREATE", "DROP", "ALTER", "LOCK")
	if !named && !moves && !writes {
		return nil
	}
	if my && strings.Contains(head, "/*") {
		all := map[string]bool{}
		for _, k := range versionedRe.FindAllString(head, -1) {
			all[k] = true
		}
		if t, ok := runVersioned(dialect, head, all); ok {
			head = t
		}
	}
	re := fileTableRe
	if named {
		re = fileDatabaseRe
	} else if moves {
		re = fileUseRe
	}
	m := re.FindStringSubmatch(head)
	switch {
	case m != nil:
		return []string{unquoted(m[1], my)}
	case named || moves: // never taken for a file that stays where it is
		return []string{strings.Join(strings.Fields(head[:min(len(head), 60)]), " ")}
	}
	return nil
}

// leadingComments is the index after the blanks and comments at the start of a statement. MySQL's versioned ones are code.
func leadingComments(dialect, s string) int {
	if dialect == "postgres" {
		return codeStart(s)
	}
	for i := 0; ; {
		for i < len(s) && s[i] <= ' ' {
			i++
		}
		end := -1
		switch t := s[i:]; {
		case strings.HasPrefix(t, "#"), strings.HasPrefix(t, "--") && (len(t) == 2 || t[2] <= ' '):
			end = strings.IndexByte(t, '\n')
		case strings.HasPrefix(t, "/*") && versionedRe.FindStringIndex(t[:min(len(t), 4)]) == nil:
			end = strings.Index(t[2:], "*/")
			if end >= 0 {
				end += 3
			}
		}
		if end < 0 {
			return i
		}
		i += end + 1
	}
}

// unquoted is the name that a file writes as s. PostgreSQL takes one without quotes in lower case.
func unquoted(s string, my bool) string {
	if q := s[:1]; q == "`" || q == `"` {
		return strings.ReplaceAll(s[1:len(s)-1], q+q, q)
	}
	if my {
		return s
	}
	return asciiLower(s)
}
