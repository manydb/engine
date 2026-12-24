// sources_star.go: The parts of a query whose columns are not simply named in its select list: what stands behind a *,
// new names for the columns of a table, VALUES, a UNION, and expressions without a name in a subquery.

package db

import (
	"regexp"
	"slices"
	"strings"
)

// UnknownSource stands among the sources of a column that may hold any column of a table: which one cannot be told
// without the schema.
const UnknownSource = "\x00"

// tracer collects what the names in a statement stand for.
type tracer struct {
	dialect string
	batch   bool // several statements: which one the result belongs to is not known
	all     []string
	aliases map[string][]string // by lower-case name
	given   map[string]bool     // the names that select lists give or take over
	loose   []string            // what the expressions without a name in a subquery are made of: the server names those
	words   map[string]bool     // the functions and types in them, whose names PostgreSQL uses for that
	every   []string            // what any column of a subquery may be made of
	starred []bool              // the columns of the result that stand behind a *, by its place
}

// listing is a select list, or a row of VALUES.
type listing struct {
	toks   []sqlTok
	items  [][]sqlTok
	from   int // where its FROM is in toks
	later  bool
	byName bool // DuckDB: UNION BY NAME
}

func (t *tracer) alias(name string, of ...string) {
	key := strings.ToLower(name)
	t.aliases[key] = append(t.aliases[key], of...)
}

func isStar(item []sqlTok) bool { return len(item) > 0 && item[len(item)-1].is("*") }

// unknownStar: an expression over COLUMNS(...), or a * that a function is applied to, is any number of columns.
func unknownStar(item []sqlTok) bool {
	return slices.ContainsFunc(item, func(t sqlTok) bool { return !t.quoted && t.s == UnknownSource })
}

// from is what an item is made of. DuckDB's #2 and Snowflake's $2 are the second column of the table.
func (t *tracer) from(item []sqlTok) []string {
	out := mentions(item)
	for i, x := range item {
		number := func(s string) bool { return s != "" && strings.Trim(s, "0123456789") == "" }
		if !x.quoted && (unknownStar(item[i:i+1]) || t.dialect == "duckdb" && x.s == "#" && i+1 < len(item) && number(item[i+1].s) ||
			t.dialect == "snowflake" && (strings.HasPrefix(x.s, "$") && number(x.s[1:]) || x.s == "$" && i+1 < len(item) && number(item[i+1].s))) {
			out = append(out, UnknownSource)
		}
	}
	return out
}

// modifiers leaves out what DuckDB, ClickHouse, Snowflake and BigQuery write behind a * or a COLUMNS(...): EXCLUDE and EXCEPT take
// columns away, REPLACE and RENAME are aliases, and with APPLY nothing is known.
func (t *tracer) modifiers(toks []sqlTok) []sqlTok {
	if !isOneOf(t.dialect, "duckdb", "clickhouse", "snowflake", "bigquery") {
		return toks
	}
	at := func(i int, words ...string) bool { return i < len(toks) && toks[i].is(words...) }
	name := func(i int) int { // the end of a.b at i, i without a name there
		if i >= len(toks) || !toks[i].ident() || toks[i].is("select", "all", "distinct", "from", "with", "values", "table") {
			return i
		}
		for i++; at(i, ".") && i+1 < len(toks); i += 2 {
		}
		return i
	}
	renames := func(part []sqlTok) {
		if n := len(part); n > 2 && part[n-2].is("as") {
			t.alias(part[n-1].s, t.from(part[:n-2])...)
			t.given[strings.ToLower(part[n-1].s)] = true
		}
	}
	out := make([]sqlTok, 0, len(toks))
	for i := 0; i < len(toks); i++ {
		star := toks[i].is("*")
		if at(i, "columns") && at(i+1, "(") && isOneOf(t.dialect, "duckdb", "clickhouse") {
			end := closing(toks, i+1)
			first, last := i == 0 || at(i-1, "select", "distinct", "all", ",", ".", ")"), end+1 >= len(toks) || at(end+1, ",", ")", "from", "where", ";", "except", "exclude", "replace", "rename", "apply", "union", "order", "limit", "group")
			i, star = end, first && last // else it is a part of an expression, whose name and number are not known
			if !star {
				out = append(out, sqlTok{s: UnknownSource})
				continue
			}
			toks[min(end, len(toks)-1)] = sqlTok{s: "*"}
		}
		if !star {
			out = append(out, toks[i])
			continue
		}
		mark, j := toks[min(i, len(toks)-1)], i+1
	each:
		for {
			switch {
			case at(j, "except", "exclude") && at(j+1, "(") && !at(j+2, "select", "with", "from", "values", "table", "("):
				j = closing(toks, j+1) + 1
			case at(j, "except", "exclude") && name(j+1) > j+1:
				j = name(j + 1)
			case at(j, "replace", "rename"):
				k := j + 1
				if at(k, "strict") {
					k++
				}
				if at(k, "(") {
					end := closing(toks, k)
					for _, part := range commas(toks[k+1 : min(end, len(toks))]) {
						renames(part)
					}
					j = end + 1
					continue
				}
				as := find(toks, k, "as", ",", "from")
				if !at(as, "as") || as+1 >= len(toks) {
					break each
				}
				renames(toks[k : as+2])
				j = as + 2
			case at(j, "apply"):
				mark = sqlTok{s: UnknownSource}
				if j++; at(j, "(") {
					j = closing(toks, j) + 1
				} else if j = name(j); at(j, "(") { // APPLY quantile(0.5)
					j = closing(toks, j) + 1
				}
			case at(j, "not", "like", "ilike", "glob", "similar", "to") || j < len(toks) && toks[j].str && j > i+1:
				j++
			default:
				break each
			}
		}
		out, i = append(out, mark), j-1
	}
	return out
}

// commas splits toks at the commas outside parentheses.
func commas(toks []sqlTok) (out [][]sqlTok) {
	start := 0
	for i := 0; i < len(toks); i++ {
		if toks[i].is("(") {
			i = closing(toks, i)
		} else if toks[i].is(",") {
			out, start = append(out, toks[start:i]), i+1
		}
	}
	return append(out, toks[start:])
}

// listings are the select lists of a query and of the branches of its UNION, the first of which names the columns. none: toks is
// no query. sure is false when a parenthesis is not closed.
func (t *tracer) listings(toks []sqlTok) (out []listing, sure bool) {
	for len(toks) > 0 && toks[0].is("(") && closing(toks, 0) == len(toks)-1 {
		toks = toks[1 : len(toks)-1]
	}
	if len(toks) == 0 || !toks[0].is("select", "with", "(", "values", "from") {
		return nil, true
	}
	sure = true
	op, byName := "", false
	for start := 0; start < len(toks); {
		end := find(toks, start, "union", "intersect", "except", "minus")
		branch, part := toks[start:end], []listing(nil)
		if len(branch) > 0 && branch[0].is("(") { // only what is inside: an ORDER BY or a LIMIT may stand behind the )
			inner := closing(branch, 0)
			if inner >= len(branch) {
				return out, false
			}
			var ok bool
			part, ok = t.listings(branch[1:inner])
			sure = sure && ok
		} else if q := query(branch); q > 0 {
			var ok bool
			part, ok = t.listings(branch[q:])
			sure = sure && ok
		} else {
			part = list(branch)
		}
		if op == "" || op == "union" { // the rows of the others are not shown, or are the same
			for i := range part {
				part[i].later = part[i].later || op != ""
				part[i].byName = part[i].byName || byName
			}
			out = append(out, part...)
		}
		if end < len(toks) {
			op = strings.ToLower(toks[end].s)
		}
		byName = false
		for start = end + 1; start < len(toks) && toks[start].is("all", "distinct", "by", "name"); start++ {
			byName = byName || toks[start].is("by")
		}
	}
	return out, sure
}

// list reads one SELECT, DuckDB's FROM t SELECT a, or VALUES.
func list(toks []sqlTok) []listing {
	k := find(toks, 0, "select", "from", "values")
	if k >= len(toks) {
		return nil
	}
	switch {
	case toks[k].is("select"):
		items, from := listItems(toks, k+1)
		return []listing{{toks: toks, items: items, from: from}}
	case toks[k].is("from"):
		s := find(toks, k, "select")
		if s >= len(toks) {
			return []listing{{toks: toks, items: [][]sqlTok{{{s: "*"}}}, from: k}}
		}
		items, _ := listItems(toks, s+1)
		return []listing{{toks: toks, items: items, from: k}}
	}
	var out []listing
	for i := k + 1; i < len(toks); i++ {
		if toks[i].is("(") {
			end := closing(toks, i)
			out = append(out, listing{toks: toks, items: commas(toks[i+1 : min(end, len(toks))]), from: len(toks), later: len(out) > 0})
			i = end
		} else if !toks[i].is(",", "row") {
			break
		}
	}
	return out
}

// place says which columns of the result, or of a subquery whose columns get new names, stand at which item. renamed: the
// names of what a * stands for are not the names of the result.
func (t *tracer) place(ls []listing, out [][]string, renamed bool) (sure bool) {
	sure = true
	named := slices.ContainsFunc(ls, func(l listing) bool { return l.byName }) // then the names decide, not the places
	mark := func(i int, unknown bool) {
		if unknown {
			out[i] = append(out[i], UnknownSource)
		} else if !renamed {
			t.starred[i] = true
		}
	}
	for _, l := range ls {
		if len(l.items) == 1 && isStar(l.items[0]) && !named {
			if sub := onlySubquery(l.toks, l.from); sub != nil { // SELECT * FROM (...) has the columns of the subquery
				if in, ok := t.listings(sub); len(in) > 0 || !ok {
					sure = t.place(in, out, renamed || l.later) && ok && sure
					continue
				}
			}
		}
		first, last, unknown := len(l.items), -1, (renamed || l.later) && !named
		for i, it := range l.items {
			if isStar(it) || unknownStar(it) {
				first, last, unknown = min(first, i), i, unknown || unknownStar(it)
			}
		}
		if last < 0 && !named && (len(l.items) == len(out) || renamed) {
			for i, it := range l.items[:min(len(l.items), len(out))] {
				out[i] = append(out[i], t.from(it)...)
			}
			continue
		}
		if last < 0 && !named {
			for i := range out {
				if !t.batch { // the list is read wrong, or an item is more than one column
					out[i] = append(out[i], t.all...)
				}
			}
			continue
		}
		for i := range out {
			switch back := i - len(out) + len(l.items); { // the items behind the last * are counted from the end
			case named:
				mark(i, unknown)
			case i < first:
				out[i] = append(out[i], t.from(l.items[i])...)
			case back > last:
				out[i] = append(out[i], t.from(l.items[back])...)
			default:
				mark(i, unknown)
			}
		}
		for i := max(first, 0); i <= last && i < len(l.items); i++ { // SELECT a.*, upper(x), b.*
			if it := l.items[i]; !isStar(it) {
				t.unnamed(it)
			}
		}
	}
	return sure
}

// notNames: behind these a last word is no alias.
var notNames = []string{"collate", "zone", "and", "or", "not", "like", "ilike", "is", "div", "mod", "between", "regexp", "rlike", "similar", "to", "glob", "from", "in", "over", "end"}

// itemName is the name that an item of a select list has whatever the engine, "" when the server makes one up.
func itemName(item []sqlTok) string {
	names, n := resultName(item), len(item)
	if len(names) != 1 || item[n-1].is("null", "true", "false", "unknown") || n > 1 && item[n-2].is(notNames...) {
		return ""
	}
	return names[0]
}

// unnamed notes an expression without a name in a place where a * or the name that the server gives it can bring it out.
func (t *tracer) unnamed(item []sqlTok) {
	if name := itemName(item); name != "" {
		t.given[strings.ToLower(name)] = true
		return
	}
	of := t.from(item)
	t.loose = append(t.loose, of...)
	for i, x := range item {
		if x.ident() && (i > 0 && item[i-1].is("as", ":") || !slices.Contains(of, x.s)) {
			t.words[strings.ToLower(x.s)] = true
		}
	}
}

// source notes the columns of a subquery in FROM or of a CTE.
func (t *tracer) source(ls []listing) {
	if len(ls) == 0 {
		return
	}
	star := func(l listing) bool {
		return slices.ContainsFunc(l.items, func(it []sqlTok) bool { return isStar(it) || unknownStar(it) })
	}
	for _, l := range ls {
		for _, it := range l.items {
			if unknownStar(it) {
				t.every = append(t.every, UnknownSource)
			} else if !isStar(it) {
				t.unnamed(it)
			}
		}
	}
	for _, l := range ls[1:] {
		if !l.later || l.byName {
			continue
		}
		if star(l) || star(ls[0]) || len(l.items) != len(ls[0].items) { // the names are those of the first, the values are not
			for _, it := range l.items {
				t.every = append(t.every, t.from(it)...)
			}
			if star(l) {
				t.every = append(t.every, UnknownSource)
			}
			continue
		}
		for i, it := range l.items {
			if name := itemName(ls[0].items[i]); name != "" {
				t.alias(name, t.from(it)...)
			} else {
				t.loose = append(t.loose, t.from(it)...)
			}
		}
	}
}

// walk finds the subqueries in FROM, the CTEs, and the new names in FROM customers t(a, b) and WITH t(a, b) AS (...).
func (t *tracer) walk(toks []sqlTok) {
	type frame struct{ from bool }
	stack := []frame{{}}
	for i, x := range toks {
		cur := &stack[len(stack)-1]
		prev := func(n int, words ...string) bool { return i >= n && toks[i-n].is(words...) }
		switch {
		case prev(1, "."):
		case x.is("("):
			cte := prev(1, "as", "materialized")
			plain := i > 0 && toks[i-1].ident() && !toks[i-1].is("from", "join", "lateral", "using", "apply", "only", "as", "materialized")
			end := closing(toks, i)
			if end < len(toks) && (plain || prev(1, "as")) && i > 1 {
				t.columnList(toks, i, end, cur.from)
			}
			in := frame{from: cte || cur.from && !plain}
			if in.from && end < len(toks) {
				if ls, ok := t.listings(toks[i+1 : end]); ok && !toks[i+1].is("(") {
					t.source(ls)
				}
			}
			stack = append(stack, in)
		case x.is(")"):
			if len(stack) > 1 {
				stack = stack[:len(stack)-1]
			}
		case x.is("from", "join", "using", "apply", "straight_join"):
			cur.from = true
		case x.is("select", "where", "on", "group", "order", "having", "limit", "qualify", "window", "set", "union", "intersect", "except", "values", "returning", "prewhere", ";"):
			cur.from = false
		case x.is("as") && t.dialect == "clickhouse" && i+1 < len(toks) && toks[i+1].ident() && !toks[i+1].is("select"): // an alias may stand on any part of an expression, and in WITH
			start := i
			for depth := 0; start > 0; start-- {
				if p := toks[start-1]; p.is(")") {
					depth++
				} else if p.is("(") {
					if depth--; depth < 0 {
						break
					}
				} else if depth == 0 && p.is(",", "select", "with", "distinct", ";") {
					break
				}
			}
			t.alias(toks[i+1].s, t.from(toks[start:i])...)
		}
	}
}

// unpivot reads the parentheses of UNPIVOT (v FOR n IN (a, b)): v holds the values of the listed columns, n their names. With
// several value columns, UNPIVOT ((v, w) FOR n IN ((a, b), (c, d))), each may hold any of them.
func (t *tracer) unpivot(toks []sqlTok, open, end int) bool {
	k := open - 1
	for k > 0 && toks[k].is("include", "exclude", "nulls") {
		k--
	}
	name := find(toks, open+1, "for")
	in := find(toks, name, "in")
	if !toks[k].is("unpivot") || in+1 >= end || !toks[in+1].is("(") {
		return false
	}
	list := toks[in+2 : closing(toks, in+1)]
	of := t.from(list)
	if slices.ContainsFunc(list, func(x sqlTok) bool { return x.is("*") }) {
		of = append(of, UnknownSource)
	}
	for _, v := range mentions(toks[open+1 : name]) {
		t.alias(v, of...)
		t.given[strings.ToLower(v)] = true
	}
	for _, n := range mentions(toks[name+1 : in]) {
		t.given[strings.ToLower(n)] = true
	}
	return true
}

// columnList reads the names between the parentheses at open and end as new ones for the columns of what stands before them.
func (t *tracer) columnList(toks []sqlTok, open, end int, from bool) {
	if t.unpivot(toks, open, end) {
		return
	}
	var names []string
	for _, part := range commas(toks[open+1 : end]) {
		if len(part) == 0 || !part[0].ident() && !part[0].str || len(part) > 1 && !part[1].ident() { // a, or a and its type
			return
		}
		names = append(names, part[0].s)
	}
	out := make([][]string, len(names))
	note := func() {
		for i, n := range names {
			t.alias(n, out[i]...)
			t.given[strings.ToLower(n)] = true
		}
	}
	query := func(inner []sqlTok) bool {
		ls, ok := t.listings(inner)
		return len(ls) > 0 && t.place(ls, out, true) && ok
	}
	if end+1 < len(toks) && toks[end+1].is("as") { // WITH t(a, b) AS [NOT] [MATERIALIZED] (...)
		q := end + 2
		for q < len(toks) && toks[q].is("not", "materialized") {
			q++
		}
		if q < len(toks) && toks[q].is("(") {
			if !query(toks[q+1 : min(closing(toks, q), len(toks))]) {
				for i := range out {
					out[i] = append(out[i], UnknownSource)
				}
			}
			note()
			return
		}
	}
	k := open - 1 // the alias
	if !from || toks[k].is("as") && open < 2 {
		return
	}
	if !toks[k].is("as") { // t AS (a int): a function with columns and no name of its own
		k--
	}
	if k >= 0 && toks[k].is("as") {
		k--
	}
	if k > 0 && toks[k].is("ordinality") && toks[k-1].is("with") {
		k -= 2
	}
	if k < 0 || toks[k].is(",", "from", "join", "lateral", "inner", "left", "right", "full", "outer", "cross", "natural", "only", "apply", "table", "using", "on", "semi", "anti", "asof", "positional", "global", "any", "all") ||
		toks[open-1].is("with", "using", "in", "over", "filter", "on", "index", "key", "partition", "tablesample", "values", "columns", "for") {
		return
	}
	if !toks[k].is(")") {
		if !toks[k].ident() {
			return
		}
		for i := range out {
			out[i] = append(out[i], UnknownSource)
		}
		note()
		return
	}
	start, depth := k, 0
	for ; start >= 0; start-- {
		if toks[start].is(")") {
			depth++
		} else if toks[start].is("(") {
			if depth--; depth == 0 {
				break
			}
		}
	}
	if start < 0 {
		return
	}
	if start > 0 && toks[start-1].is("pivot", "unpivot") { // Snowflake: the columns of the table that are left come first
		for i := range out {
			out[i] = append(out[i], UnknownSource)
		}
	} else if start > 0 && toks[start-1].ident() && !toks[start-1].is("from", "join", "lateral", "using", "apply") { // a function: what it is given
		for i := range out {
			out[i] = append(out[i], t.from(toks[start+1:k])...)
		}
	} else if !query(toks[start+1 : k]) {
		for i := range out {
			out[i] = append(out[i], UnknownSource)
		}
	}
	note()
}

// madeUp are names that servers give to columns without one.
var madeUp = regexp.MustCompile(`^(?:f\d+_|_?col(?:umn)?_?\d+|expr_?\d*|int[248]|float[48]|bpchar|numeric|bool|btrim|ltrim|rtrim|timezone|date_part)$|[^\pL\pN_$]`)

// copyOf is the number that DuckDB and SQLite put behind the second column of a name.
var copyOf = regexp.MustCompile(`[_:]\d+$`)

// follow is every name that a column of the result leads to: its own, those of its item, and what each of them stands for.
func (t *tracer) follow(name string, item []string, starred bool) []string {
	key := strings.ToLower(name)
	todo := append([]string{name}, item...)
	if starred {
		if !t.given[key] || t.words[key] {
			todo = append(todo, t.loose...)
		}
		if base := copyOf.ReplaceAllString(name, ""); base != "" {
			todo = append(todo, base)
		}
	}
	if starred || len(item) > 0 {
		todo = append(todo, t.every...)
	}
	var out []string
	seen, all := map[string]bool{}, false
	for len(todo) > 0 {
		id := todo[0]
		todo = todo[1:]
		key := strings.ToLower(id)
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, id)
		todo = append(todo, t.aliases[key]...)
		if !all && len(t.loose) > 0 && (t.words[key] || madeUp.MatchString(key)) {
			todo, all = append(todo, t.loose...), true
		}
	}
	return out
}
