package sqlite

import (
	"context"
	"fmt"
	"strings"
	"time"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// admin plans a clone: it writes the CREATE statements SQLite keeps again under the new name. CREATE TABLE ... AS SELECT would lose
// the primary key, the defaults, the checks and the indexes, and a table without a key cannot be edited in the grid. Foreign keys
// are left out, as on MySQL and PostgreSQL: with ON DELETE CASCADE a copy made to keep rows would lose them with their parents.
func admin(s *sqlbase.Session, op db.AdminOp, ref db.ObjRef, opts map[string]string) (out []db.Statement, handled bool, err error) {
	newName := opts["new_name"]
	if op != db.OpClone || ref.Kind != db.KindTable || newName == "" {
		return nil, false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	src, dst := dialect.Quote(ref.Name), dialect.Quote(newName)
	def := tableSQL(ctx, s, ref.Name)
	t := tokens(def)
	if len(t) < 4 || !t[1].is("TABLE") { // a virtual table: only its rows can be copied
		return nil, false, nil
	}
	add := func(t string) { out = append(out, db.Statement{Text: t}) }
	add("CREATE TABLE " + dst + withoutForeignKeys(def[t[2].end:]))
	if opts["with_data"] == "true" {
		cols, err := columns(ctx, s, ref)
		if err != nil {
			return nil, false, err
		}
		var names []string
		for _, c := range cols {
			if !strings.HasPrefix(c.Extra, "GENERATED") {
				names = append(names, dialect.Quote(c.Name))
			}
		}
		list := strings.Join(names, ", ")
		add("INSERT INTO " + dst + " (" + list + ") SELECT " + list + " FROM " + src)
	}
	res, err := s.Q(ctx, "SELECT name, sql FROM sqlite_schema WHERE type = 'index' AND sql IS NOT NULL AND tbl_name = ? ORDER BY name", ref.Name)
	if err != nil {
		return nil, false, fmt.Errorf("indexes of %s: %w", ref.Name, err)
	}
	for _, r := range res.Rows { // index names are unique in the whole file, so the copy's get the new table's name in them
		name, text := sqlbase.Str(r[0]), sqlbase.Str(r[1])
		renamed := strings.Replace(name, ref.Name, newName, 1)
		if renamed == name {
			renamed = newName + "_" + name
		}
		t, unique := tokens(text), "" // CREATE [UNIQUE] INDEX name ON table (...)
		if len(t) > 1 && t[1].is("UNIQUE") {
			t, unique = t[1:], "UNIQUE "
		}
		if len(t) < 6 || !t[1].is("INDEX") || !t[3].is("ON") {
			return nil, false, fmt.Errorf("the definition of index %s could not be read, so the copy would miss it: %s", name, text)
		}
		add("CREATE " + unique + "INDEX " + dialect.Quote(renamed) + " ON " + dst + text[t[4].end:])
	}
	return out, true, nil
}

// token is a word, a quoted name or text, or one punctuation character of a statement; depth counts the open parentheses around it.
type token struct {
	text              string
	start, end, depth int
}

func (t token) is(word string) bool { return strings.EqualFold(t.text, word) }

// tokens splits a statement SQLite has accepted; blanks and comments are skipped.
func tokens(s string) []token {
	var out []token
	depth := 0
	for i := 0; i < len(s); {
		c, end := s[i], i+1
		switch {
		case strings.IndexByte(" \t\r\n\f", c) >= 0:
			i++
			continue
		case strings.HasPrefix(s[i:], "--"):
			i = after(s, i, "\n")
			continue
		case strings.HasPrefix(s[i:], "/*"):
			i = after(s, i+2, "*/")
			continue
		case c == '\'' || c == '"' || c == '`':
			for end = after(s, i+1, string(c)); end < len(s) && s[end] == c; { // a doubled quote is part of the name
				end = after(s, end+1, string(c))
			}
		case c == '[':
			end = after(s, i, "]")
		case wordByte(c):
			for end < len(s) && wordByte(s[end]) {
				end++
			}
		}
		if c == ')' {
			depth--
		}
		out = append(out, token{s[i:end], i, end, depth})
		if c == '(' {
			depth++
		}
		i = end
	}
	return out
}

// after is the index behind the next stop from i on, or the end of s.
func after(s string, i int, stop string) int {
	if n := strings.Index(s[i:], stop); n >= 0 {
		return i + n + len(stop)
	}
	return len(s)
}

func wordByte(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// withoutForeignKeys cuts the REFERENCES clauses and FOREIGN KEY constraints out of the part of a CREATE TABLE behind its name.
func withoutForeignKeys(def string) string {
	t := tokens(def)
	var b strings.Builder
	kept := 0 // def is written up to here
	for i := 1; i < len(t); i++ {
		if t[i].depth != 1 || !t[i].is("REFERENCES") && !(t[i].is("FOREIGN") && i+1 < len(t) && t[i+1].is("KEY")) {
			continue
		}
		from, to := i, i
		if t[from-2].is("CONSTRAINT") { // the key's name; there are always a parenthesis and a column in front
			from -= 2
		}
		if t[i].is("FOREIGN") {
			if t[from-1].text == "," { // SQLite accepts a table constraint without a comma in front
				from--
			}
			for to < len(t) && !(t[to].depth == 1 && t[to].is("REFERENCES")) {
				to++
			}
		}
		to = referencesEnd(t, to)
		b.WriteString(def[kept:t[from-1].end])
		kept, i = t[to-1].end, to-1
	}
	return b.String() + def[kept:]
}

// referencesEnd is the index of the token behind the clause that starts with the REFERENCES at t[i].
func referencesEnd(t []token, i int) int {
	is := func(j int, word string) bool { return j < len(t) && t[j].is(word) }
	i += 2 // REFERENCES table
	if is(i, "(") {
		for i++; !(is(i, ")") && t[i].depth == 1); i++ {
		}
		i++
	}
	for {
		switch {
		case is(i, "ON"): // ON DELETE CASCADE, ON UPDATE SET NULL
			i += 3
			if t[i-1].is("SET") || t[i-1].is("NO") {
				i++
			}
		case is(i, "MATCH"):
			i += 2
		case is(i, "DEFERRABLE"), is(i, "NOT") && is(i+1, "DEFERRABLE"): // not the NOT of NOT NULL
			if is(i, "NOT") {
				i++
			}
			if i++; is(i, "INITIALLY") {
				i += 2
			}
		default:
			return min(i, len(t))
		}
	}
}
