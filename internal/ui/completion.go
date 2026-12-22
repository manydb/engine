// completion.go: Completion in the editor: aliases, table references and Mongo method candidates.

package ui

import (
	"regexp"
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

var (
	refKwRe   = regexp.MustCompile(`(?i)\b(from|join|update|into|table)\s+`)
	refItemRe = regexp.MustCompile(`(?i)^\s*(?:only\s+)?((?:"[^"]+"|\w+)(?:\.(?:"[^"]+"|\w+))?)(?:\s+(?:as\s+)?(\w+))?`)
)

// tableRef is a table a statement names: its refKey and its lower-case alias ("" when it has none).
type tableRef struct{ key, alias string }

// tableRefs lists the tables after FROM, JOIN, UPDATE, INTO and TABLE, with every table of a comma-separated FROM
// or UPDATE list (from a x, b y). tableRefs in web/src/components/query/Completion.ts follows the same rules.
func tableRefs(sql string) []tableRef {
	var out []tableRef
	for _, m := range refKwRe.FindAllStringSubmatchIndex(sql, -1) {
		kw := strings.ToLower(sql[m[2]:m[3]])
		for pos := m[1]; pos >= 0; {
			if im := refItemRe.FindStringSubmatchIndex(sql[pos:]); im != nil {
				ref, end := tableRef{key: refKey(sql[pos+im[2] : pos+im[3]])}, im[3]
				if im[4] >= 0 {
					if a := strings.ToLower(sql[pos+im[4] : pos+im[5]]); !notAlias[a] {
						ref.alias, end = a, im[5]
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
			if depth == 0 && endsList[strings.ToLower(sql[i:j])] {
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
