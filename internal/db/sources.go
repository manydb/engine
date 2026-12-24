// sources.go: Which columns a result column of a free statement is made of. Masking follows it through aliases,
// aggregates and subqueries.

package db

import (
	"regexp"
	"slices"
	"strings"
)

// ResultSources lists, for each of the names of a statement's result columns, the identifiers its value is made of:
// the name itself, what the select list has at that place, and everything an alias on the way stands for. It works
// on names alone, without the schema, so it can name too much but not where a value came from. ok is false for a statement
// it cannot read or that is nested too deep: any column may then hold anything. A column with UnknownSource among its sources
// may too: FROM users t(a, b) needs the columns of the table.
// shortcut: whole rows (row_to_json(u)) are not followed.
func ResultSources(lexer, stmt string, names []string) (out [][]string, ok bool) {
	defer stopPanic(func() { ok = false })
	out = make([][]string, len(names))
	dialect, _ := cutLexer(lexer)
	if dialect == "influxql" {
		stmt, lexer = influxPlain(stmt), "sqlite" // no backslash escapes are left in it
	}
	batch := dialect == "mssql" || Compound(lexer, stmt)
	toks, ok := lexStatements(stmt, lexer, dialect == "mssql", batch)
	if !ok && !batch { // more than one statement, or a comment behind the last ;
		if toks, ok = lexStatements(stmt, lexer, dialect == "mssql", true); ok {
			batch = true
		}
	}
	if nesting(toks) > maxNesting { // positions calls itself for what is in parentheses
		return out, false
	}
	if dialect == "elasticsearch" || dialect == "athena" || dialect == "influxsql" {
		toks = fieldPaths(toks)
	}
	t := &tracer{dialect: dialect, batch: batch, aliases: map[string][]string{}, given: map[string]bool{}, words: map[string]bool{}, starred: make([]bool, len(names))}
	toks = t.modifiers(toks)
	t.all = t.from(toks)
	if batch && scripted(dialect) { // a variable is a plain name, and may hold what any statement before gave it
		for i := range out {
			out[i] = t.all
		}
	} else if dialect == "influxql" {
		influxSources(toks, ok, names, out, t.aliases)
	} else if ok && batch {
		for _, st := range selects(toks) { // which of them a result belongs to is not known, so it can come from each
			ok = t.statement(st, out) && ok
		}
		if dialect == "mssql" {
			outputs(toks, out, t.aliases)
		}
	} else if ok {
		ok = t.statement(toks, out)
	}
	for i, n := range names {
		out[i] = t.follow(n, out[i], t.starred[i])
	}
	return out, ok || dialect == "elasticsearch" && IsESRequest(stmt) // JSON, not SQL: maskResult goes through its documents
}

// Reshape says what a statement may show of a masked column where ResultSources cannot follow it.
type Reshape struct {
	All   bool // any value of the result
	Names bool // the names of the result's columns, which PIVOT makes of values
	Stats bool // the statement is a SUMMARIZE: a row about each column, with its smallest and largest value
}

var (
	reshapeRe = regexp.MustCompile(`(?i)\b(?:PIVOT|UNPIVOT|SUMMARIZE)`)
	foldRe    = regexp.MustCompile(`(?is)FOR.*(?:JSON|XML)`)
)

// Reshaped looks at PIVOT, UNPIVOT and SUMMARIZE, which turn values into columns and columns into values. A masked column
// that the statement names may be anywhere in the result then, and so may any column with COLUMNS(...) or ON *. FOR JSON and
// FOR XML of SQL Server fold whole rows into one value, in the result or in a subquery.
func Reshaped(lexer, stmt string, masked func(name string) bool) (r Reshape) {
	defer stopPanic(func() { r = Reshape{All: true, Names: true} })
	dialect, _ := cutLexer(lexer)
	if dialect == "mssql" && foldRe.MatchString(stmt) && folded(lexer, stmt, masked) {
		return Reshape{All: true}
	}
	if !reshapeRe.MatchString(stmt) {
		return r
	}
	if dialect != "duckdb" {
		return pivoted(lexer, dialect, stmt, masked)
	}
	toks, ok := lexStatements(stmt, lexer, false, false)
	for len(toks) > 0 && toks[0].is("(") {
		toks = toks[1:]
	}
	pivot := slices.ContainsFunc(toks, func(t sqlTok) bool { return t.is("pivot", "pivot_wider") })
	unpivot := slices.ContainsFunc(toks, func(t sqlTok) bool { return t.is("unpivot", "pivot_longer") })
	for i, t := range toks {
		switch {
		case t.is("summarize"):
			r.Stats = i == 0
			r.All = r.All || i > 0
		case !pivot && !unpivot && !r.Stats:
		case t.is("*"):
			r.All = r.All || i > 0 && (toks[i-1].is("on", ",", ".") || toks[i-1].is("(") && !(i > 1 && toks[i-2].is("count")))
		case t.is("columns") || (t.ident() || t.str) && masked(t.s):
			r.All = true
		}
	}
	r.All = r.All || !ok || (pivot || unpivot) && leads(dialect, toks, mentions(toks), masked)
	r.Names = r.All && (pivot || !ok)
	return r
}

// pivoted is Reshaped for the engines that write FROM t PIVOT (max(v) FOR k IN (...)) and UNPIVOT the same way (SQL Server,
// Oracle, Snowflake, BigQuery). The columns that change their place are always named there. The names that PIVOT gives
// are in the statement, except on Snowflake, whose IN (ANY) and IN (SELECT ...) take them from the values.
func pivoted(lexer, dialect, stmt string, masked func(name string) bool) (r Reshape) {
	if !isOneOf(dialect, "mssql", "oracle", "snowflake", "bigquery") {
		return r
	}
	toks, ok := lexStatements(stmt, lexer, dialect == "mssql", true)
	if !ok {
		return Reshape{All: true, Names: dialect == "snowflake"}
	}
	moved, pivot := false, false
	var sources []string // what PIVOT makes its columns of
	for i, t := range toks {
		if !t.is("pivot", "unpivot") {
			continue
		}
		for i++; i < len(toks) && toks[i].is("xml", "include", "exclude", "nulls"); i++ {
		}
		if i < len(toks) && toks[i].is("(") {
			moved, pivot = true, pivot || t.is("pivot")
			if t.is("pivot") {
				sources = append(sources, mentions(toks[i+1:find(toks, i+1, "in")])...)
			}
		}
	}
	r.All = moved && slices.ContainsFunc(toks, func(t sqlTok) bool { return t.ident() && masked(t.s) }) || leads(dialect, toks, sources, masked)
	r.Names = r.All && pivot && dialect == "snowflake"
	return r
}

// leads says whether one of names stands for a masked column in the statement, or for one that cannot be told: a CTE or a
// subquery may have given it a new name.
func leads(dialect string, toks []sqlTok, names []string, masked func(name string) bool) bool {
	if len(names) == 0 {
		return false
	}
	if nesting(toks) > maxNesting {
		return true
	}
	t := &tracer{dialect: dialect, batch: true, aliases: map[string][]string{}, given: map[string]bool{}, words: map[string]bool{}}
	toks = t.modifiers(toks)
	t.all = t.from(toks)
	parts := [][]sqlTok{toks}
	if dialect == "mssql" || slices.ContainsFunc(toks, func(x sqlTok) bool { return x.is(";") }) {
		parts = selects(toks)
	}
	for _, st := range parts {
		collectAliases(st, t.aliases)
		t.walk(st)
	}
	return slices.ContainsFunc(names, func(n string) bool {
		return slices.ContainsFunc(t.follow(n, []string{n}, false), func(of string) bool { return of == UnknownSource || masked(of) })
	})
}

// folded says whether a T-SQL statement with FOR JSON or FOR XML names a masked column, or a * that may hold one.
func folded(lexer, stmt string, masked func(name string) bool) bool {
	toks, ok := lexStatements(stmt, lexer, true, true)
	folds, shows := false, false
	for i, t := range toks {
		next := func(n int, words ...string) bool { return i+n < len(toks) && toks[i+n].is(words...) }
		switch {
		case t.is("for"):
			folds = folds || next(1, "json", "xml") && next(2, "path", "auto", "raw", "explicit")
		case t.is("*"): // the others multiply, or count rows
			shows = shows || next(1, ",", ")", ";", "from", "into", "where", "for") && !(i > 1 && toks[i-1].is("(") && toks[i-2].is("count", "count_big"))
		case t.ident():
			shows = shows || masked(t.s)
		}
	}
	return folds && shows || !ok
}

func (t sqlTok) is(words ...string) bool { return !t.quoted && isOneOf(t.s, words...) }

// closing is the index of the ) that belongs to the ( at i, len(toks) without one.
func closing(toks []sqlTok, i int) int {
	depth := 0
	for ; i < len(toks); i++ {
		if toks[i].is("(") {
			depth++
		} else if toks[i].is(")") {
			if depth--; depth == 0 {
				return i
			}
		}
	}
	return i
}

// find is the first of words outside parentheses from index i on, len(toks) without one. It stops at the end of
// the parentheses toks[i] is in.
func find(toks []sqlTok, i int, words ...string) int {
	for ; i < len(toks); i++ {
		if toks[i].is("(") {
			if i = closing(toks, i); i >= len(toks) {
				return len(toks)
			}
			continue
		}
		if toks[i].is(")") {
			return len(toks)
		}
		if toks[i].is(words...) {
			return i
		}
	}
	return len(toks)
}

// listItems splits the select list that starts at i into its items; end is where it stops.
func listItems(toks []sqlTok, i int) (items [][]sqlTok, end int) {
	if i < len(toks) && toks[i].is("distinct", "all") {
		i++
	}
	start := i
	for i < len(toks) {
		switch t := toks[i]; {
		case t.is("("):
			i = closing(toks, i)
		case i > start && toks[i-1].is(".", "as"), t.is("limit", "offset", "fetch", "minus") && i+1 < len(toks) && toks[i+1].is(",", "as", "from"):
			// a column or an alias that is called like a keyword
		case t.is(")", "from", "into", "where", "group", "having", "order", "limit", "offset", "fetch", "union", "intersect", "except", "minus", ";"):
			return append(items, toks[start:i]), i
		case t.is(","):
			items = append(items, toks[start:i])
			start = i + 1
		}
		i++
	}
	return append(items, toks[min(start, len(toks)):]), len(toks)
}

// mentions are the identifiers of an expression that can be columns: no qualifiers, function names or keywords.
func mentions(item []sqlTok) []string {
	var out []string
	for i, t := range item {
		if !t.ident() || t.is("as", "case", "when", "then", "else", "end", "and", "or", "not", "null", "is", "in", "like", "between", "distinct", "select", "from", "by", "over", "partition", "asc", "desc", "true", "false") {
			continue
		}
		if i+1 < len(item) && (item[i+1].is(".") || item[i+1].is("(") && !t.quoted) {
			continue
		}
		out = append(out, t.s)
	}
	return out
}

// selects cuts a batch into its statements, for the select lists in them. T-SQL needs no ; between two, so its reserved
// words that start or end one count too.
func selects(toks []sqlTok) (out [][]sqlTok) {
	start, cases, with := 0, 0, false
	cut := func(i int) {
		if i > start {
			out = append(out, toks[start:i])
		}
		start, with = i, false
	}
	for i := 0; i < len(toks); i++ {
		t := toks[i]
		if i > 0 && toks[i-1].is(".", "as") { // a name
			continue
		}
		switch {
		case t.is("("):
			i = closing(toks, i)
		case t.is(";"):
			cut(i)
			start = i + 1
		case t.is("case"):
			cases++
		case t.is("end") && cases > 0:
			cases--
		case t.is("with"):
			if i+2 < len(toks) && !toks[i+1].is("(") && toks[i+2].is("as", "(") { // not a table hint
				cut(i)
				with = true
			}
		case t.is("select"):
			if !with && !(i > 0 && toks[i-1].is("union", "all", "except", "intersect")) {
				cut(i)
			}
			with = false
		case cases == 0 && t.is("begin", "end", "else", "if", "while", "declare", "set", "return", "print", "exec", "execute", "insert", "update", "delete", "merge", "throw", "then", "do", "loop", "repeat", "until"):
			if !(i+1 < len(toks) && toks[i+1].is("(") && t.is("if", "repeat", "insert")) { // functions of MariaDB
				cut(i)
				start = i + 1
			}
		}
	}
	cut(len(toks))
	return out
}

// resultName is what the engine is expected to call an item: its alias, its column, or for a bare expression the
// name of its function (PostgreSQL) and ?column?.
func resultName(item []sqlTok) []string {
	n := len(item)
	if n == 0 {
		return nil
	}
	last := item[n-1]
	if n > 1 && item[n-2].is("as") {
		return []string{last.s}
	}
	if last.ident() && !last.is("end") && (n == 1 || item[n-2].is(".", ")", "end") || item[n-2].quoted || item[n-2].ident() || item[n-2].s[0] >= '0' && item[n-2].s[0] <= '9') {
		return []string{last.s}
	}
	return []string{"?column?", item[0].s}
}

// collectAliases records what every named item of every select list and RETURNING in the statement, at any depth, is made of.
func collectAliases(toks []sqlTok, into map[string][]string) {
	for i, t := range toks {
		if !t.is("select", "returning") {
			continue
		}
		items, _ := listItems(toks, i+1)
		for _, it := range items {
			for _, name := range resultName(it) {
				key := strings.ToLower(name)
				into[key] = append(into[key], mentions(it)...)
			}
		}
	}
}

// statement adds to out[i] what the statement has at place i, for every branch of a UNION, and notes what its names stand
// for. False: a parenthesis is not closed.
func (t *tracer) statement(toks []sqlTok, out [][]string) bool {
	collectAliases(toks, t.aliases)
	t.walk(toks)
	if r := find(toks, 0, "returning"); r < len(toks) {
		items, _ := listItems(toks, r+1)
		return t.place([]listing{{toks: toks, items: items, from: len(toks)}}, out, false)
	}
	ls, sure := t.listings(toks) // none: the rows of EXPLAIN SELECT ... are not the select list
	return t.place(ls, out, false) && sure
}

// query is where the statement itself starts behind the CTEs of WITH a AS (...) (SELECT ...), 0 when it is not in parentheses.
func query(toks []sqlTok) int {
	if len(toks) == 0 || !toks[0].is("with") {
		return 0
	}
	for i := 1; i < len(toks); i++ {
		if toks[i].is("(") {
			if toks[i-1].is(")") {
				return i
			}
			i = closing(toks, i)
		}
	}
	return 0
}

func place(items [][]sqlTok, out [][]string) {
	first, last := len(items), -1
	for i, it := range items {
		if len(it) > 0 && isStar(it) {
			first, last = min(first, i), i
		}
	}
	if last < 0 && len(items) != len(out) {
		return
	}
	for i, it := range items {
		at := i
		if i > last && last >= 0 {
			at = len(out) - len(items) + i
		} else if i >= first {
			continue
		}
		if at >= 0 && at < len(out) {
			out[at] = append(out[at], mentions(it)...)
		}
	}
}

// onlySubquery is the statement inside FROM (...) when nothing is joined to it, else nil.
func onlySubquery(toks []sqlTok, from int) []sqlTok {
	if from+1 >= len(toks) || !toks[from].is("from") || !toks[from+1].is("(") {
		return nil
	}
	end := closing(toks, from+1)
	if end >= len(toks) || find(toks, end+1, "join", "straight_join", ",", "apply") < len(toks) && find(toks, end+1, "join", "straight_join", ",", "apply") < find(toks, end+1, "where", "group", "order", "select") {
		return nil
	}
	return toks[from+2 : end]
}

// fieldPaths makes every part of a.b.c a mention of its own, by dropping the dots: a may be a masked object and b a
// field of it, or b a sub-field that holds the same text (Elasticsearch's email.keyword). A table alias called like a
// masked column hides too much then, which is the safe side.
func fieldPaths(toks []sqlTok) []sqlTok {
	out := make([]sqlTok, 0, len(toks))
	for i, t := range toks {
		if t.is(".") && i > 0 && i+1 < len(toks) && toks[i-1].ident() && toks[i+1].ident() {
			continue
		}
		out = append(out, t)
	}
	return out
}

// outputs is collectAliases and positions for the OUTPUT clauses of T-SQL, the RETURNING of its INSERT, UPDATE, DELETE and MERGE.
func outputs(toks []sqlTok, out [][]string, into map[string][]string) {
	for i, t := range toks {
		if !t.is("output") || i > 0 && toks[i-1].is(".", "as") {
			continue
		}
		items, star := outputItems(toks, i+1), false
		for _, it := range items {
			star = star || len(it) > 0 && it[len(it)-1].is("*")
		}
		place(items, out)
		for _, it := range items {
			for _, name := range append(resultName(it), "") {
				if name != "" || star { // after a * the place of a column without a name is not known
					key := strings.ToLower(name)
					into[key] = append(into[key], mentions(it)...)
				}
			}
		}
	}
}

// outputItems splits the list of an OUTPUT clause, which any reserved word that starts something else ends.
func outputItems(toks []sqlTok, start int) (items [][]sqlTok) {
	cases, i := 0, start
	for ; i < len(toks); i++ {
		t := toks[i]
		if t.is("(") {
			i = closing(toks, i)
			continue
		}
		if t.is("case") {
			cases++
		} else if t.is("end") && cases > 0 {
			cases--
		} else if t.is(",") {
			items, start = append(items, toks[start:i]), i+1
		} else if cases == 0 && !t.quoted && (tsqlWriteWords[strings.ToUpper(t.s)] ||
			t.is(";", ")", "from", "where", "values", "default", "select", "with", "using", "option", "output", "declare", "if", "else", "end", "while", "return", "print", "raiserror", "goto", "break", "continue")) {
			break
		}
	}
	return append(items, toks[min(start, len(toks)):min(i, len(toks))])
}

// influxPlain rewrites what lexQuery cannot read of InfluxQL: a backslash escapes a quote there, and a regular
// expression may stand for the fields it matches, like *.
func influxPlain(s string) string {
	var b strings.Builder
	prev := tok{}
	for i := 0; i < len(s); {
		end, t := influxToken(s, i, prev)
		switch c := s[i]; {
		case t.s == "": // a blank or a comment
			b.WriteByte(' ')
		case t.s == "'" || t.s == "\"" && c == '"':
			b.WriteByte(c)
			for j := i + 1; j < end-1; j++ {
				if s[j] == '\\' {
					j++
				}
				if s[j] == c {
					b.WriteByte(c)
				}
				b.WriteByte(s[j])
			}
			b.WriteByte(c)
		case t.s == "\"": // a regular expression
			b.WriteByte('*')
		case t.word: // 1.5AS is two words
			b.WriteString(t.s + " ")
		default:
			b.WriteString(s[i:end])
		}
		if t.s != "" {
			prev = t
		}
		i = end
	}
	return b.String()
}

// influxSources is collectAliases and positions for InfluxQL. Its results start with the tags of GROUP BY and the time,
// so the select list is matched from the end. It names a column itself where no alias does: mean, mean_1, temp_n for
// temp * n, and mean_temp for MEAN(*).
func influxSources(toks []sqlTok, ok bool, names []string, out [][]string, aliases map[string][]string) {
	used := map[string]bool{}
	for _, t := range toks {
		if t.ident() {
			used[strings.ToLower(t.s)] = true
		}
	}
	if !ok { // it cannot be read, so every column may hold every name in it
		for i, n := range names {
			if n != "time" {
				for u := range used {
					out[i] = append(out[i], u)
				}
			}
		}
		return
	}
	collectAliases(toks, aliases)
	var all []string
	each, star := false, false // MEAN(*): a column for each field; *: the fields themselves
	selects := 0
	for i, t := range toks {
		if !t.is("select") {
			continue
		}
		items, _ := listItems(toks, i+1)
		var values [][]sqlTok
		for _, it := range items {
			all = append(all, mentions(it)...)
			for k, x := range it {
				if x.is("*") && k > 0 && it[k-1].is("(") {
					each = true
				}
			}
			star = star || len(it) > 0 && it[0].is("*")
			if len(it) != 1 || !strings.EqualFold(it[0].s, "time") {
				values = append(values, it)
			}
		}
		if selects++; selects == 1 && len(values) <= len(out) {
			place(values, out[len(out)-len(values):])
		}
	}
	for i, n := range names {
		low := strings.ToLower(n)
		if low == "time" || used[low] {
			continue
		}
		if base := strings.TrimRight(low, "0123456789"); base != low && strings.HasSuffix(base, "_") {
			out[i] = append(out[i], aliases[strings.TrimSuffix(base, "_")]...)
		}
		if !star || selects > 1 {
			out[i] = append(out[i], all...)
		}
		if each {
			for k, c := range n {
				if c == '_' {
					out[i] = append(out[i], n[k+1:])
				}
			}
		}
	}
}
