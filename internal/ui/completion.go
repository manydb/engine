// completion.go: Completion in the editor: aliases, table references and Mongo method candidates.

package ui

import (
	"strings"
)

// openComplete shows the autocomplete popup on demand, even with an empty prefix or autocomplete off.
func (e *Editor) openComplete() bool {
	e.ac.open = false
	if e.Complete == nil {
		return false
	}
	p, _ := e.prefixAtCursor()
	items := e.Complete(p)
	if len(items) == 0 {
		return false
	}
	if len(items) > 50 {
		items = items[:50]
	}
	e.ac.open, e.ac.items, e.ac.sel, e.ac.chosen = true, items, 0, true // asked for: Enter takes the first entry
	return true
}

var notAlias = map[string]bool{"where": true, "on": true, "using": true, "join": true, "inner": true, "left": true, "right": true, "full": true, "outer": true,
	"cross": true, "natural": true, "group": true, "order": true, "limit": true, "having": true, "union": true, "except": true, "intersect": true, "offset": true,
	"window": true, "set": true, "select": true, "for": true, "returning": true, "lateral": true, "values": true, "default": true}

// refItem reads one table reference at the start of sql: blanks, an optional ONLY, a name of one or two parts
// (each a word or "quoted"), then an optional alias with or without AS. It returns where the name and the alias
// are (alias0 < 0: none), exactly as the expression
// (?i)^\s*(?:only\s+)?((?:"[^"]+"|\w+)(?:\.(?:"[^"]+"|\w+))?)(?:\s+(?:as\s+)?(\w+))? did, without its cost per reference.
func refItem(sql string) (name0, name1, alias0, alias1 int, ok bool) {
	i := skipBlanks(sql, 0)
	name0, name1 = -1, -1
	if len(sql) >= i+5 && strings.EqualFold(sql[i:i+4], "only") && isBlankByte(sql[i+4]) { // ONLY t; a table called only is read below
		if at := skipBlanks(sql, i+4); refName(sql, at) > at {
			name0, name1 = at, refName(sql, at)
		}
	}
	if name0 < 0 {
		if name0, name1 = i, refName(sql, i); name1 == i {
			return 0, 0, 0, 0, false
		}
	}
	alias0, alias1 = -1, -1
	if b := skipBlanks(sql, name1); b > name1 {
		if n := asLen(sql[b:]); n > 0 && b+n < len(sql) && isBlankByte(sql[b+n]) { // AS x; AS with no word after it is the alias itself
			if c := skipBlanks(sql, b+n); wordEnd(sql, c) > c {
				return name0, name1, c, wordEnd(sql, c), true
			}
		}
		if e := wordEnd(sql, b); e > b {
			alias0, alias1 = b, e
		}
	}
	return name0, name1, alias0, alias1, true
}

func skipBlanks(s string, i int) int {
	for i < len(s) && isBlankByte(s[i]) {
		i++
	}
	return i
}

// wordEnd is the index after the word (letters, digits, _) that starts at i; i itself when there is none. The long
// s (ſ) and the Kelvin sign (K) count as letters: a case-insensitive \w takes them for s and k.
func wordEnd(s string, i int) int {
	for i < len(s) {
		switch {
		case isWordByte(s[i]):
			i++
		case strings.HasPrefix(s[i:], "ſ"):
			i += len("ſ")
		case strings.HasPrefix(s[i:], "\u212a"):
			i += len("\u212a")
		default:
			return i
		}
	}
	return i
}

// refPart is the index after a name part at i, a word or a "quoted name" that is not empty; i itself when there is none.
func refPart(s string, i int) int {
	if i < len(s) && s[i] == '"' {
		if j := strings.IndexByte(s[i+1:], '"'); j > 0 {
			return i + 1 + j + 1
		}
		return i
	}
	return wordEnd(s, i)
}

// refName is the index after a name of one part or two (schema.table) at i; i itself when there is none.
func refName(s string, i int) int {
	e := refPart(s, i)
	if e > i && e < len(s) && s[e] == '.' {
		if e2 := refPart(s, e+1); e2 > e+1 {
			return e2
		}
	}
	return e
}

// asLen is the length of AS at the start of s in any case, 0 when s starts with something else. The long s (ſ)
// counts as an s, as it does for a case-insensitive regular expression.
func asLen(s string) int {
	if len(s) < 2 || s[0] != 'a' && s[0] != 'A' {
		return 0
	}
	if s[1] == 's' || s[1] == 'S' {
		return 2
	}
	if strings.HasPrefix(s[1:], "ſ") {
		return 1 + len("ſ")
	}
	return 0
}

// refKeywords are the words a table reference follows.
var refKeywords = []string{"from", "join", "update", "into", "table"}

// nextRefKeyword finds the next of refKeywords at or after i that is a whole word (any case) with white space after
// it, and returns it in lower case with the index after that white space: what the expression
// (?i)\b(from|join|update|into|table)\s+ finds. It is a plain scan because it runs over the whole editor text after
// every change, and the regular expression needed tens of milliseconds for a script of a few thousand lines.
func nextRefKeyword(sql string, i int) (kw string, end int, ok bool) {
	for i < len(sql) {
		if !isWordByte(sql[i]) {
			i++
			continue
		}
		j := i
		for j < len(sql) && isWordByte(sql[j]) {
			j++
		}
		if j < len(sql) && isBlankByte(sql[j]) {
			for _, k := range refKeywords {
				if len(k) == j-i && strings.EqualFold(k, sql[i:j]) {
					for j < len(sql) && isBlankByte(sql[j]) {
						j++
					}
					return k, j, true
				}
			}
		}
		i = j
	}
	return "", 0, false
}

// isBlankByte is \s of a regular expression: tab, line feed, form feed, carriage return, space.
func isBlankByte(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' }

// tableRef is a table a statement names: its refKey and its lower-case alias ("" when it has none).
type tableRef struct{ key, alias string }

// tableRefs lists the tables after FROM, JOIN, UPDATE, INTO and TABLE, with every table of a comma-separated FROM
// or UPDATE list (from a x, b y). tableRefs in web/src/components/query/Completion.ts follows the same rules.
func tableRefs(sql string) []tableRef {
	var out []tableRef
	for kw, at, ok := nextRefKeyword(sql, 0); ok; kw, at, ok = nextRefKeyword(sql, at) {
		for pos := at; pos >= 0; {
			if n0, n1, a0, a1, ok := refItem(sql[pos:]); ok {
				ref, end := tableRef{key: refKey(sql[pos+n0 : pos+n1])}, n1
				if a0 >= 0 {
					if a := strings.ToLower(sql[pos+a0 : pos+a1]); !notAlias[a] {
						ref.alias, end = a, a1
					}
				}
				out = append(out, ref)
				pos += end
			}
			if kw != "from" && kw != "update" {
				break
			}
			pos = nextListItem(sql, pos)
		}
	}
	return out
}

// endsList are the words that end a FROM list. JOIN, ON and USING do not: "from a join b on a.id = b.id, c" goes on.
var endsList = map[string]bool{"where": true, "group": true, "order": true, "having": true, "limit": true, "offset": true, "window": true, "union": true,
	"except": true, "intersect": true, "set": true, "select": true, "values": true, "returning": true, "for": true, "fetch": true, "from": true}

// endsListWord looks w up in endsList in any case without building its lower-case copy (w is letters, digits and _).
func endsListWord(w string) bool {
	var buf [9]byte // "returning", "intersect": no word of endsList is longer
	if len(w) > len(buf) {
		return false
	}
	for i := 0; i < len(w); i++ {
		c := w[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf[i] = c
	}
	return endsList[string(buf[:len(w)])]
}

// nextListItem is the index after the next comma of the table list sql[i:] is in, or -1 when the list ends first.
// Commas inside brackets, quotes and comments do not count.
func nextListItem(sql string, i int) int {
	depth := 0
	for i < len(sql) {
		c := sql[i]
		switch {
		case c == '\'' || c == '"' || c == '`':
			j := strings.IndexByte(sql[i+1:], c)
			if j < 0 {
				return -1
			}
			i += j + 2
			continue
		case strings.HasPrefix(sql[i:], "--"):
			j := strings.IndexByte(sql[i:], '\n')
			if j < 0 {
				return -1
			}
			i += j
			continue
		case strings.HasPrefix(sql[i:], "/*"):
			j := strings.Index(sql[i:], "*/")
			if j < 0 {
				return -1
			}
			i += j + 2
			continue
		case c == '(':
			depth++
		case c == ')':
			if depth--; depth < 0 {
				return -1
			}
		case c == ';':
			return -1
		case c == ',' && depth == 0:
			return i + 1
		case isWordByte(c):
			j := i
			for j < len(sql) && isWordByte(sql[j]) {
				j++
			}
			if depth == 0 && endsListWord(sql[i:j]) {
				return -1
			}
			i = j
			continue
		}
		i++
	}
	return -1
}

func isWordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// aliasesIn maps each table alias in sql to its lower-case table name, schema-qualified as written
// (shop.customers), so c. completes the columns of the table the statement names.
func aliasesIn(sql string) map[string]string {
	out := map[string]string{}
	for _, r := range tableRefs(sql) {
		if r.alias != "" {
			out[r.alias] = r.key
		}
	}
	return out
}

// refKey is the lower-case, unquoted spelling of a table reference: "Shop"."Orders" -> shop.orders.
func refKey(ref string) string { return strings.ToLower(strings.ReplaceAll(ref, `"`, "")) }

// splitRefKey splits a refKey into schema ("" when unqualified) and table.
func splitRefKey(key string) (string, string) {
	if i := strings.LastIndex(key, "."); i >= 0 {
		return key[:i], key[i+1:]
	}
	return "", key
}

// aliasAtCursor resolves qual through the aliases of the statement under the cursor.
func (t *queryTab) aliasAtCursor(qual string) string {
	text := t.ed.Text()
	if s, ok := t.ed.CurrentStatement(); ok {
		text = s.Text
	}
	if tbl, ok := aliasesIn(text)[qual]; ok {
		return tbl
	}
	return qual
}

var mongoMethods = []string{"find", "findOne", "aggregate", "count", "insertOne", "insertMany", "updateOne", "updateMany", "deleteOne", "deleteMany", "sort", "limit", "skip", "project"}

// mongoMethodCandidates suggests the shell methods after "db.<collection>." (qual is "db.<collection>").
func mongoMethodCandidates(qual string) []Candidate {
	if parts := strings.Split(qual, "."); len(parts) != 2 || !strings.EqualFold(parts[0], "db") || parts[1] == "" {
		return nil
	}
	out := make([]Candidate, len(mongoMethods))
	for i, m := range mongoMethods {
		out[i] = Candidate{Text: m, Kind: "method"}
	}
	return out
}
