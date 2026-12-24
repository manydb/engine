package db

import (
	"context"
	"regexp"
	"strings"
	"time"
)

// ValueType is how a parameter is sent when it is not left to the look of its value. DynamoDB and Cassandra never compare a
// number with a text, and have no cast there: a key "42" is only found by '42'.
type ValueType string

const (
	TextValue   ValueType = "text"
	NumberValue ValueType = "number"
	BareValue   ValueType = "bare" // Cassandra: a uuid or a boolean, which has a literal without quotes
)

// ValueTyper is a session whose engine needs that. The answer is by column, for those whose type the table fixes.
type ValueTyper interface {
	ValueTypes(ctx context.Context, ref ObjRef) (map[string]ValueType, error)
}

// ParamTypes are the types of the parameters of a run: those chosen in the dialog, by name, before those of the columns that
// they are compared with. The zero value leaves all to the look of the values.
type ParamTypes struct {
	Chosen  map[string]ValueType
	columns map[ObjRef]map[string]ValueType
}

// AsksValueType says whether the dialogs offer the choice between text and number: where a statement cannot say it itself.
func AsksValueType(dialect string) bool {
	base, _ := cutLexer(dialect)
	return base == "partiql" || base == "cql"
}

// ParamTypesFor reads the tables that the parameters of stmts are compared with the columns of. It asks the server, so not on
// the UI loop. A table that cannot be read leaves the values to their look, and the statement to the server.
func ParamTypesFor(ctx context.Context, sess Session, stmts []Stmt, f ParamFormat, chosen map[string]ValueType) ParamTypes {
	out := ParamTypes{Chosen: chosen}
	dialect := sess.Caps().Lexer()
	t, ok := sess.(ValueTyper)
	if !ok || !AsksValueType(dialect) {
		return out
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	out.columns = map[ObjRef]map[string]ValueType{}
	for _, s := range stmts {
		ref, _ := paramColumns(dialect, s.Text, paramsOf(s.Text, f, dialect))
		if _, read := out.columns[ref]; read || ref.Name == "" {
			continue
		}
		out.columns[ref], _ = t.ValueTypes(ctx, ref)
	}
	return out
}

func paramsOf(sql string, f ParamFormat, dialect string) []param {
	var ps []param
	scanParams(sql, f, dialect, 0, func(p param) { ps = append(ps, p) })
	return ps
}

// of is the type of each of ps, "" where nothing says it.
func (t ParamTypes) of(dialect, sql string, ps []param) []ValueType {
	out := make([]ValueType, len(ps))
	if t.columns != nil {
		ref, cols := paramColumns(dialect, sql, ps)
		for i, c := range cols {
			if c == startsWith {
				out[i] = TextValue
			} else if c != "" {
				out[i] = t.columns[ref][c]
			}
		}
	}
	for i, p := range ps {
		if c := t.Chosen[p.name]; c != "" {
			out[i] = c
		}
	}
	return out
}

// startsWith stands for the column of a parameter that is the beginning of a text: begins_with(col, :v).
const startsWith = "\x00begins_with"

// ptok is a token of a statement with the names and texts in it, which scan leaves out.
type ptok struct {
	s     string
	kind  byte // 'n' a name or a word, 'q' a quoted name, 's' a text, 'p' a parameter, 0 a sign
	param int
}

func (t ptok) is(words ...string) bool {
	for _, w := range words {
		if t.kind == 'n' && strings.EqualFold(t.s, w) || t.kind == 0 && t.s == w {
			return true
		}
	}
	return false
}

func (t ptok) name() bool { return t.kind == 'n' || t.kind == 'q' }

func paramToks(dialect, sql string, ps []param) []ptok {
	base, lex := cutLexer(dialect)
	r := rulesFor(base)
	var out []ptok
	for i, next := 0, 0; i < len(sql); {
		if next < len(ps) && i == ps[next].start {
			out = append(out, ptok{kind: 'p', param: next})
			i = ps[next].end
			next++
			continue
		}
		if end, comment := opaqueEnd(base, lex, r, sql, i, tok{}); end > i {
			if t := sql[i:end]; !comment && len(t) > 1 {
				q := t[:1]
				k := ptok{s: strings.ReplaceAll(t[1:len(t)-1], q+q, q), kind: 's'}
				if q == `"` {
					k.kind = 'q'
				}
				out = append(out, k)
			}
			i = end
			continue
		}
		if c := sql[i]; wordByte(c) {
			j := i + 1
			for j < len(sql) && wordByte(sql[j]) {
				j++
			}
			t := ptok{s: sql[i:j], kind: 'n'}
			if base == "cql" { // unquoted names are lower case there
				t.s = strings.ToLower(t.s)
			}
			out = append(out, t)
			i = j
			continue
		}
		if strings.IndexByte(" \t\r\n", sql[i]) < 0 {
			out = append(out, ptok{s: sql[i : i+1]})
		}
		i++
	}
	return out
}

// paramColumns is the table of sql, one statement of DynamoDB or Cassandra, and for each of ps the column that it is compared
// with or written to, "" where that is not plain to see.
func paramColumns(dialect, sql string, ps []param) (ref ObjRef, cols []string) {
	cols = make([]string, len(ps))
	ts := paramToks(dialect, sql, ps)
	base, _ := cutLexer(dialect)
	at := func(i int) ptok {
		if i < 0 || i >= len(ts) {
			return ptok{}
		}
		return ts[i]
	}
	alias := ""
	for i, t := range ts {
		if !t.is("FROM", "INTO", "UPDATE") || !at(i+1).name() {
			continue
		}
		end := i + 2
		if ref.Name = at(i + 1).s; at(i+2).is(".") && at(i+3).name() {
			end = i + 4
			if base == "cql" { // keyspace.table; "table"."index" on DynamoDB
				ref.Schema, ref.Name = ref.Name, at(i+3).s
			}
		}
		if at(end).is("AS") {
			end++
		}
		if a := at(end); a.name() && !a.is("WHERE", "SET", "USING", "VALUE", "VALUES", "REMOVE", "ORDER", "LIMIT", "PER", "ALLOW", "GROUP", "IF") {
			alias = a.s
		}
		break
	}
	if ref.Name == "" {
		return ref, cols
	}
	// column is the one whose name ends at i, or starts there: alias.col is one, a path into a document is none.
	column := func(i, step int) string {
		first, last := i, i
		for at(last).name() && at(last+step).is(".") && at(last+2*step).name() {
			last += 2 * step
		}
		if first > last {
			first, last = last, first
		}
		if first != last && at(first).kind != 0 && last == first+2 && at(first).s == alias && alias != "" {
			first = last
		}
		if first != last || !at(first).name() || at(first-1).is("]", ")") || at(last+1).is("(", "[", ".") {
			return ""
		}
		return at(first).s
	}
	sign := func(t ptok) bool { return t.is("=", "<", ">", "!") }
	for i, t := range ts {
		if t.kind != 'p' {
			continue
		}
		c := ""
		switch prev := at(i - 1); {
		case at(i-1).is("+", "-", "*", "/", "%", "|") || at(i+1).is("+", "-", "*", "/", "%", "|"): // a part of a calculation
		case sign(prev):
			j := i - 1
			for sign(at(j)) {
				j--
			}
			c = column(j, -1)
		case sign(at(i + 1)):
			j := i + 1
			for sign(at(j)) {
				j++
			}
			c = column(j, 1)
		case prev.is("BETWEEN"):
			c = column(i-2, -1)
		case prev.is("AND") && at(i-3).is("BETWEEN"):
			c = column(i-4, -1)
		case prev.is(":") && base == "partiql" && at(i-2).kind == 's': // VALUE {'id': :v}
			depth, j := 0, i
			for ; j >= 0 && !(depth == 0 && at(j).is("{")); j-- {
				switch {
				case at(j).is("}", "]"):
					depth++
				case at(j).is("{", "["):
					depth--
				}
			}
			if at(j - 1).is("VALUE") {
				c = at(i - 2).s
			}
		case prev.is("(", ",", "["):
			c = listed(at, i, base, column)
		}
		cols[t.param] = c
	}
	return ref, cols
}

// listed is the column of the parameter at i that stands in brackets: IN (:a, :b), INSERT INTO t (a, b) VALUES (:a, :b).
func listed(at func(int) ptok, i int, base string, column func(i, step int) string) string {
	if n := at(i + 1); !n.is(",", ")", "]") {
		return ""
	}
	nth, j, depth := 0, i-1, 0
	for ; j >= 0 && !(depth == 0 && at(j).is("(", "[")); j-- {
		switch {
		case at(j).is(")", "]", "}"):
			depth++
		case at(j).is("(", "[", "{"):
			depth--
		case depth == 0 && at(j).is(","):
			nth++
		}
	}
	switch before := at(j - 1); {
	case before.is("IN"):
		return column(j-2, -1)
	case before.is("begins_with") && base == "partiql":
		return startsWith
	case before.is("VALUES") && at(j-2).is(")"):
		k := j - 3
		for k >= 0 && !at(k).is("(") {
			k--
		}
		if name := at(k + 1 + 2*nth); name.name() && k+1+2*nth < j-2 {
			return name.s
		}
	}
	return ""
}

var (
	typedNumRe = regexp.MustCompile(`^[+-]?\d+(\.\d+)?$`)
	bareRe     = regexp.MustCompile(`^(?i:true|false|[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12})$`)
)

// number is v as a number literal without the zeros and the plus sign that a number does not keep.
func (t ValueType) number(v string) (string, bool) {
	if t != NumberValue || !typedNumRe.MatchString(v) {
		return "", false
	}
	sign, digits := "", strings.TrimPrefix(v, "+")
	if d, ok := strings.CutPrefix(digits, "-"); ok {
		sign, digits = "-", d
	}
	if digits = strings.TrimLeft(digits, "0"); digits == "" || digits[0] == '.' {
		digits = "0" + digits
	}
	return sign + digits, true
}
