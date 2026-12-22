package tools

import (
	"slices"
	"strings"
)

// The little SQL that SuggestIndexes has to read: the conditions a plan prints and, for MySQL, the FROM, ORDER BY and
// LIMIT of the statement, which its plan leaves out. Anything not understood is reported as not understood.

type sqlTok struct {
	kind     byte // 'i' name, 'q' quoted name, 's' string, 'n' number, 'o' operator or punctuation
	text     string
	from, to int
}

func (t sqlTok) is(word string) bool { return t.kind == 'i' && strings.EqualFold(t.text, word) }
func (t sqlTok) op(s string) bool    { return t.kind == 'o' && t.text == s }
func (t sqlTok) isName() bool        { return t.kind == 'i' || t.kind == 'q' }
func isWordByte(c byte) bool {
	return c == '_' || c == '$' || c >= 0x80 || c|0x20 >= 'a' && c|0x20 <= 'z' || c >= '0' && c <= '9'
}
func isOpByte(c byte) bool              { return strings.IndexByte("<>=!~*+-/%|&^#@?:", c) >= 0 }
func oneTok(ts []sqlTok, s string) bool { return len(ts) == 1 && ts[0].is(s) }

// lexSQL cuts text into tokens; ok is false for an unclosed quote.
func lexSQL(text string, mysql bool) (out []sqlTok, ok bool) {
	for i := 0; i < len(text); {
		c, start := text[i], i
		add := func(kind byte, s string) { out = append(out, sqlTok{kind, s, start, i}) }
		quoted := func(q byte, escapes bool) (string, bool) { // i is on the opening quote; leaves it after the closing one
			var sb strings.Builder
			for i++; i < len(text); i++ {
				switch {
				case escapes && text[i] == '\\' && i+1 < len(text):
					i++
					sb.WriteByte(text[i])
				case text[i] == q && i+1 < len(text) && text[i+1] == q:
					i++
					sb.WriteByte(q)
				case text[i] == q:
					i++
					return sb.String(), true
				default:
					sb.WriteByte(text[i])
				}
			}
			return "", false
		}
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			i++
		case strings.HasPrefix(text[i:], "--") || mysql && c == '#':
			for i < len(text) && text[i] != '\n' {
				i++
			}
		case strings.HasPrefix(text[i:], "/*"):
			end := strings.Index(text[i:], "*/")
			if end < 0 {
				return nil, false
			}
			i += end + 2
		case c == '\'' || mysql && c == '"':
			esc := mysql || len(out) > 0 && out[len(out)-1].is("e") && out[len(out)-1].to == i
			s, closed := quoted(c, esc)
			if !closed {
				return nil, false
			}
			add('s', s)
		case c == '"' || mysql && c == '`':
			s, closed := quoted(c, false)
			if !closed {
				return nil, false
			}
			add('q', s)
		case c >= '0' && c <= '9':
			for i < len(text) && (isWordByte(text[i]) || text[i] == '.') {
				i++
			}
			add('n', text[start:i])
		case isWordByte(c):
			for i < len(text) && isWordByte(text[i]) {
				i++
			}
			add('i', text[start:i])
		case isOpByte(c):
			for i < len(text) && isOpByte(text[i]) {
				i++
			}
			add('o', text[start:i])
		default:
			i++
			add('o', text[start:i])
		}
	}
	return out, true
}

// unparen drops the parentheses that enclose all of ts.
func unparen(ts []sqlTok) []sqlTok {
	for len(ts) > 1 && ts[0].op("(") {
		depth, end := 0, -1
		for i, t := range ts {
			if t.op("(") {
				depth++
			} else if t.op(")") {
				if depth--; depth == 0 {
					end = i
					break
				}
			}
		}
		if end != len(ts)-1 {
			return ts
		}
		ts = ts[1:end]
	}
	return ts
}

// splitTop cuts ts where at says so, outside parentheses and brackets.
func splitTop(ts []sqlTok, at func(sqlTok) bool) [][]sqlTok {
	var out [][]sqlTok
	depth, start := 0, 0
	for i, t := range ts {
		switch {
		case t.op("(") || t.op("["):
			depth++
		case t.op(")") || t.op("]"):
			depth--
		case depth == 0 && at(t):
			out = append(out, ts[start:i])
			start = i + 1
		}
	}
	return append(out, ts[start:])
}

// conjuncts flattens "a AND (b AND c)" into its parts.
func conjuncts(ts []sqlTok) [][]sqlTok {
	ts = unparen(ts)
	if len(ts) == 0 {
		return nil
	}
	// MySQL prints the condition of an outer join as <if>(is_not_null_compl(t), (condition), true)
	if len(ts) > 4 && ts[0].op("<") && ts[1].is("if") && ts[2].op(">") && ts[3].op("(") {
		if args := splitTop(unparen(ts[3:]), func(t sqlTok) bool { return t.op(",") }); len(args) == 3 {
			return conjuncts(args[1])
		}
	}
	between := false
	parts := splitTop(ts, func(t sqlTok) bool {
		if t.is("between") {
			between = true
		} else if t.is("and") {
			if !between {
				return true
			}
			between = false
		}
		return false
	})
	if len(parts) == 1 {
		return parts
	}
	var out [][]sqlTok
	for _, p := range parts {
		out = append(out, conjuncts(p)...)
	}
	return out
}

// How a condition narrows an index.
const (
	condEqual = iota // one value: every later column of the index stays in order
	condIn           // a list of values
	condRange        // ends the useful part of an index
)

type cond struct {
	alias, col string
	cast       string // the type the column is cast to; only free for some column types
	kind       int
	toks       []sqlTok
	sql        string
	other      *cond // the column on the other side of a join condition
}

// columnRef reads alias.column or db.alias.column, with the cast to text PostgreSQL prints for varchar.
func columnRef(ts []sqlTok) (alias, col, cast string, ok bool) {
	ts = unparen(ts)
	if parts := splitTop(ts, func(t sqlTok) bool { return t.op("::") }); len(parts) == 2 {
		a, c, inner, ok := columnRef(parts[0])
		if !ok || inner != "" || len(parts[1]) == 0 {
			return "", "", "", false
		}
		var words []string
		for _, t := range parts[1] {
			words = append(words, t.text)
		}
		return a, c, strings.Join(words, " "), true
	}
	if n := len(ts); (n == 3 || n == 5) && ts[n-1].isName() && ts[n-2].op(".") && ts[n-3].isName() && (n == 3 || ts[1].op(".") && ts[0].isName()) {
		return ts[n-3].text, ts[n-1].text, "", true
	}
	return "", "", "", false
}

// steady are the functions whose value holds for the whole statement, so an index can be searched for it.
var steady = []string{"now", "current_timestamp", "date_trunc", "to_timestamp", "to_date", "make_date", "make_interval", "lower", "upper", "concat", "curdate", "interval", "any", "character", "varying"}

// isValue: ts is something an index can be searched for: no column, subquery, unknown function or collation of its own.
func isValue(ts []sqlTok) bool {
	for i, t := range ts {
		next := i+1 < len(ts) && ts[i+1].from >= t.to
		switch {
		case t.kind == 'q' || strings.Contains(t.text, "$") && t.kind == 'i':
			return false
		case t.is("collate") || t.is("select") || t.is("subplan") || t.is("initplan"):
			return false
		case t.op(".") || t.op("?"):
			return false
		case t.kind == 'i' && next && ts[i+1].op("(") && !slices.Contains(steady, strings.ToLower(t.text)) && !(i > 0 && ts[i-1].op("::")):
			return false
		}
	}
	return len(ts) > 0
}

// readCond reads one conjunct. ok is false for everything an ordinary index on a column does not help with.
func readCond(ts []sqlTok) (cond, bool) {
	ts = unparen(ts)
	at, depth := -1, 0
	for i, t := range ts {
		if t.op("(") || t.op("[") {
			depth++
		} else if t.op(")") || t.op("]") {
			depth--
		} else if depth == 0 && (t.op("=") || t.op("<") || t.op(">") || t.op("<=") || t.op(">=") || t.is("in") || t.is("between") || t.is("is")) {
			at = i
			break
		} else if depth == 0 && t.is("or") {
			return cond{}, false
		}
	}
	if at < 1 {
		return cond{}, false
	}
	left, op, right := ts[:at], ts[at], ts[at+1:]
	for _, t := range right { // "a = 1 OR b = 2" without parentheses
		if t.is("or") || t.is("and") && !op.is("between") {
			return cond{}, false
		}
	}
	read := func(side, rest []sqlTok) (cond, bool) {
		alias, col, cast, ok := columnRef(side)
		if !ok {
			return cond{}, false
		}
		c := cond{alias: alias, col: col, cast: cast, toks: ts, kind: condEqual}
		switch {
		case op.is("is"):
			return c, oneTok(rest, "null")
		case op.is("between"):
			c.kind = condRange
			return c, isValue(rest)
		case op.is("in"):
			c.kind = condIn
			return c, isValue(rest)
		case !op.op("="):
			c.kind = condRange
			return c, isValue(rest)
		}
		if len(rest) > 0 && rest[0].is("any") {
			c.kind = condIn
		}
		if a, k, kc, ok := columnRef(rest); ok && c.kind == condEqual {
			c.other = &cond{alias: a, col: k, cast: kc}
			return c, a != alias
		}
		return c, isValue(rest)
	}
	if c, ok := read(left, right); ok {
		return c, true
	}
	if op.kind != 'o' {
		return cond{}, false
	}
	return read(right, left)
}

// condSQL is the source of a condition, without the <cache> marks MySQL prints around a value it computes once.
func condSQL(text string, ts []sqlTok) string {
	var sb strings.Builder
	at := ts[0].from
	for i := 0; i+2 < len(ts); i++ {
		if ts[i].op("<") && ts[i+1].is("cache") && ts[i+2].op(">") {
			sb.WriteString(text[at:ts[i].from] + " ")
			at = ts[i+2].to
		}
	}
	return sb.String() + text[at:ts[len(ts)-1].to]
}
