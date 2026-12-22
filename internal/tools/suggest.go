package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

// Index suggestions from a query plan. Few and well-founded: a table read in full although the query wants a small
// part of it, a join that reads all of the other table for a few rows, or a sort for the first rows only. Nothing here
// runs or changes anything: it reads the plan, plans smaller statements to learn how selective a condition is, and
// reads the table's columns and indexes.
// shortcut: only full scans are looked at, and only =, IN, IS NULL and ranges on plain columns count. No expression,
// partial, text-pattern (LIKE), GIN or covering index is proposed, and none for MariaDB, whose JSON plan differs.

const (
	suggestMinRows  = 10000 // below this reading the whole table is fast enough
	suggestMax      = 3
	suggestMaxCols  = 3
	suggestFewRows  = 20   // once a condition leaves this few rows another column gains nothing
	suggestShare    = 0.05 // an index pays off when it leaves out most of the table
	suggestMyShare  = 0.11 // MySQL guesses 10% for any "=" on a column without a histogram
	suggestTopShare = 0.01 // LIMIT, against the rows of the table
)

// SuggestTimeout is how long the plan waits for its suggestions.
const SuggestTimeout = 10 * time.Second

// NoSuggestion is what the UIs say about a plan without a suggestion.
const NoSuggestion = "no clearly missing index in this plan."

// IndexSuggestion is one CREATE INDEX to review. Reason says what the plan does now.
type IndexSuggestion struct {
	Table   string   `json:"table"`
	Columns []string `json:"columns"`
	SQL     string   `json:"sql"`
	Reason  string   `json:"reason"`
}

// SuggestsIndexes: the engines whose plans SuggestIndexes reads.
func SuggestsIndexes(driver string) bool {
	return driver == config.Postgres || driver == config.MySQL
}

// IndexNote is what to know before creating any of the suggested indexes.
func IndexNote(driver string) string {
	s := "These are estimates: an index may help this query, and it is not certain that the server will use it. Every index takes disk space and makes INSERT, UPDATE and DELETE on its table slower."
	if driver == config.MySQL {
		return s + " MySQL has no statistics for a column without an index or a histogram and guesses 10%, so check that the column has many different values."
	}
	return s + " CREATE INDEX blocks writes to the table while it runs; CREATE INDEX CONCURRENTLY does not."
}

// SuggestionScript is the suggestions as text for an editor tab: each reason as a comment above its statement.
func SuggestionScript(l []IndexSuggestion) string {
	var out []string
	for _, s := range l {
		out = append(out, "-- "+strings.Join(strings.Fields(s.Reason), " ")+"\n"+s.SQL)
	}
	return strings.Join(out, "\n\n") + "\n"
}

type suggester struct {
	ctx   context.Context
	sess  db.Session
	mysql bool
	d     db.Dialect
	rows  map[db.ObjRef]float64
	out   []IndexSuggestion
	seen  map[db.ObjRef]bool // one suggestion per table
}

// fullScan is a table the plan reads from start to end.
type fullScan struct {
	ref   db.ObjRef
	alias string
	conds []cond // on this table alone
	all   bool   // conds is the whole filter: nothing else is checked on the rows
	sort  []sortKey
	limit float64 // rows wanted of the sorted ones; 0 = all or unknown
	joins []cond  // alias.col = something of a table read before
	outer float64 // rows of the other side of the join
	found float64 // rows the join returns
}

type sortKey struct {
	col   string
	order string // "", "DESC", or what else follows the column
}

// SuggestIndexes reads the plan res of stmt (from db.ExplainStatement) and proposes indexes the query may be missing.
// sess is used for metadata and for plan-only EXPLAINs; it must not be a session with an open transaction of the user,
// which a failing statement would break.
func SuggestIndexes(ctx context.Context, sess db.Session, driver string, stmt string, res *db.Result) ([]IndexSuggestion, error) {
	if !SuggestsIndexes(driver) || res == nil {
		return nil, nil
	}
	s := &suggester{ctx: ctx, sess: sess, mysql: driver == config.MySQL, d: db.PG, rows: map[db.ObjRef]float64{}, seen: map[db.ObjRef]bool{}}
	var scans []fullScan
	if s.mysql {
		s.d = db.MySQL
		scans = s.myScans(planMap(res), stmt)
	} else {
		scans = pgScans(planMap(res))
	}
	for _, f := range scans {
		if len(s.out) == suggestMax {
			break
		}
		if s.seen[f.ref] || systemSchema(f.ref.Schema) {
			continue
		}
		if err := s.scan(f); err != nil {
			return s.out, err
		}
	}
	return s.out, nil
}

func systemSchema(s string) bool {
	return strings.HasPrefix(s, "pg_") || slices.Contains([]string{"information_schema", "mysql", "sys", "performance_schema"}, strings.ToLower(s))
}

// planMap is the plan's root: the "Plan" of PostgreSQL, the whole document of MySQL.
func planMap(res *db.Result) map[string]any {
	var sb strings.Builder
	for _, r := range res.Rows {
		if len(r) > 0 {
			if b, ok := r[0].([]byte); ok {
				sb.Write(b)
			} else {
				fmt.Fprint(&sb, r[0])
			}
			sb.WriteByte('\n')
		}
	}
	var pg []map[string]any
	if json.Unmarshal([]byte(sb.String()), &pg) == nil && len(pg) > 0 {
		m, _ := pg[0]["Plan"].(map[string]any)
		return m
	}
	var my map[string]any
	json.Unmarshal([]byte(sb.String()), &my)
	return my
}

func num(v any) float64 {
	switch v := v.(type) {
	case float64:
		return v
	case string:
		f, _ := strconv.ParseFloat(v, 64)
		return f
	}
	return 0
}

func str(m map[string]any, k string) string { s, _ := m[k].(string); return s }

// ---- PostgreSQL --------------------------------------------------------------------------

func kids(n map[string]any) (out []map[string]any) {
	l, _ := n["Plans"].([]any)
	for _, k := range l {
		if m, ok := k.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func pgScans(root map[string]any) (out []fullScan) {
	// workers is how many processes share the rows of a node: under Gather a plan counts the rows of one of them
	var walk func(n map[string]any, workers float64)
	walk = func(n map[string]any, workers float64) {
		if n == nil {
			return
		}
		ks := kids(n)
		if p := num(n["Workers Planned"]); p > 0 {
			workers = p + 1
		}
		if str(n, "Node Type") == "Limit" && len(ks) == 1 {
			k := ks[0]
			for strings.HasPrefix(str(k, "Node Type"), "Gather") && len(kids(k)) == 1 {
				k = kids(k)[0]
			}
			if str(k, "Node Type") == "Sort" && len(kids(k)) == 1 {
				if f, ok := pgScan(kids(k)[0]); ok {
					f.sort, f.limit = pgSort(k["Sort Key"], f.alias), num(n["Plan Rows"])
					out = append(out, f)
				}
			}
		}
		if len(ks) >= 2 {
			for i := range 2 {
				k := ks[i]
				for slices.Contains([]string{"Hash", "Sort", "Materialize", "Gather", "Gather Merge", "Memoize"}, str(k, "Node Type")) && len(kids(k)) == 1 {
					k = kids(k)[0]
				}
				f, ok := pgScan(k)
				if !ok {
					continue
				}
				for _, key := range []string{"Hash Cond", "Merge Cond", "Join Filter"} {
					f.joins = append(f.joins, joinConds(str(n, key), f.alias, false)...)
				}
				f.outer, f.found = num(ks[1-i]["Plan Rows"])*workers, num(n["Plan Rows"])*workers
				if len(f.joins) > 0 {
					out = append(out, f)
				}
			}
		}
		if f, ok := pgScan(n); ok {
			out = append(out, f)
		}
		for _, k := range ks {
			walk(k, workers)
		}
	}
	walk(root, 1)
	return out
}

// pgScan: n reads a whole table. shortcut: a partition (a member of an Append) is left out: its index belongs on the parent.
func pgScan(n map[string]any) (fullScan, bool) {
	if str(n, "Node Type") != "Seq Scan" || str(n, "Parent Relationship") == "Member" || str(n, "Schema") == "" {
		return fullScan{}, false
	}
	f := fullScan{ref: db.ObjRef{Schema: str(n, "Schema"), Name: str(n, "Relation Name"), Kind: db.KindTable}, alias: str(n, "Alias")}
	f.conds, f.all = ownConds(str(n, "Filter"), f.alias, false)
	return f, true
}

// pgSort reads keys such as `o.created_at DESC NULLS LAST`; nil when one of them is not a plain column of alias.
func pgSort(v any, alias string) (out []sortKey) {
	l, _ := v.([]any)
	for _, k := range l {
		text, _ := k.(string)
		ts, ok := lexSQL(text, false)
		if !ok || len(ts) < 3 {
			return nil
		}
		a, col, _, ok := columnRef(ts[:3])
		order := strings.TrimSpace(text[ts[2].to:])
		if !ok || a != alias || !slices.Contains([]string{"", "DESC", "NULLS FIRST", "DESC NULLS LAST"}, order) {
			return nil
		}
		out = append(out, sortKey{col, order})
	}
	return out
}

// ---- conditions --------------------------------------------------------------------------

// ownConds are the conditions of a filter that an index on alias can be searched with; all says there are no others.
func ownConds(filter, alias string, mysql bool) (out []cond, all bool) {
	ts, ok := lexSQL(filter, mysql)
	if !ok {
		return nil, false
	}
	all = true
	for _, p := range conjuncts(ts) {
		if c, ok := readCond(p); ok && c.other == nil && c.alias == alias {
			c.sql = condSQL(filter, c.toks)
			out = append(out, c)
		} else {
			all = false
		}
	}
	return out, all
}

// joinConds are the conditions alias.col = other.col of a join, seen from alias.
func joinConds(text, alias string, mysql bool) (out []cond) {
	ts, ok := lexSQL(text, mysql)
	if !ok {
		return nil
	}
	for _, p := range conjuncts(ts) {
		c, ok := readCond(p)
		if !ok || c.other == nil {
			continue
		}
		if c.alias != alias {
			c = cond{alias: c.other.alias, col: c.other.col, cast: c.other.cast, kind: condEqual, toks: c.toks, other: &c}
		}
		if c.alias == alias {
			out = append(out, c)
		}
	}
	return out
}

// ---- choosing ----------------------------------------------------------------------------

func (s *suggester) scan(f fullScan) error {
	total, err := s.tableRows(f.ref)
	if err != nil || total < suggestMinRows {
		return err
	}
	cols, err := s.sess.Columns(s.ctx, f.ref)
	if err != nil {
		return err
	}
	types := map[string]string{}
	for _, c := range cols {
		types[c.Name] = c.Type
	}
	usable := func(in []cond) (out []cond, all bool) {
		all = true
		for _, c := range in {
			if s.indexable(types, c) {
				out = append(out, c)
			} else {
				all = false
			}
		}
		return out, all
	}
	conds, all := usable(f.conds)
	f.all = f.all && all
	joins, _ := usable(f.joins)
	name, rows := f.ref.Name, about(total)

	if len(f.joins) == 0 {
		best, eq, kept, err := s.pick(f, conds, total)
		if err != nil {
			return err
		}
		if keys := s.sortable(f, conds, types); len(keys) > 0 && f.limit > 0 && f.limit <= total*suggestTopShare && (len(best) == 0 || kept > suggestFewRows) {
			eq = nil
			for _, c := range conds {
				if c.kind == condEqual && !slices.Contains(eq, c.col) {
					eq = append(eq, c.col)
				}
			}
			if len(eq)+len(keys) <= suggestMaxCols {
				return s.add(f.ref, types, eq, eq, keys, fmt.Sprintf("The query reads all of %s (%s) and sorts to return the first %s. An index in this order may let it stop after those.", name, rows, plainRows(f.limit)))
			}
		}
		if len(best) == 0 {
			return nil
		}
		return s.add(f.ref, types, best, eq, nil, fmt.Sprintf("The query reads all of %s (%s) and wants %s of them. An index on %s may let it read only those.", name, rows, strings.TrimSuffix(strings.TrimSuffix(about(kept), " rows"), " row"), strings.Join(best, ", ")))
	}

	if len(joins) == 0 || f.outer > total*s.share() || f.found > total*s.share() {
		return nil
	}
	var on []string
	for _, c := range joins {
		if !slices.Contains(on, c.col) && len(on) < suggestMaxCols {
			on = append(on, c.col)
		}
	}
	return s.add(f.ref, types, on, on, nil, fmt.Sprintf("The query reads all of %s (%s) to join it to %s. An index on %s may let it look those up instead.", name, rows, about(f.outer), strings.Join(on, ", ")))
}

func (s *suggester) share() float64 {
	if s.mysql {
		return suggestMyShare
	}
	return suggestShare
}

// pick chooses the columns that narrow the scan the most: "=" first, then a list, then one range, which ends the
// useful part of an index. A column that does not at least halve the rows is left out. nil when even all of them
// leave too much of the table. eq are the columns whose order does not matter.
func (s *suggester) pick(f fullScan, conds []cond, total float64) (cols, eq []string, kept float64, err error) {
	type rated struct {
		col   string
		conds []cond
		kind  int
		rows  float64
	}
	var l []rated
	for _, c := range conds { // the two ends of a range are one thing
		i := slices.IndexFunc(l, func(r rated) bool { return r.col == c.col })
		if i < 0 {
			l = append(l, rated{col: c.col, kind: c.kind})
			i = len(l) - 1
		}
		l[i].conds, l[i].kind = append(l[i].conds, c), min(l[i].kind, c.kind)
	}
	for i := range l {
		if l[i].rows, err = s.planned(f, l[i].conds); err != nil {
			return nil, nil, 0, err
		}
	}
	sort.SliceStable(l, func(i, j int) bool {
		if l[i].kind != l[j].kind {
			return l[i].kind < l[j].kind
		}
		return l[i].rows < l[j].rows
	})
	kept = total
	var used []cond
	for _, r := range l {
		if len(cols) == suggestMaxCols || kept <= suggestFewRows {
			break
		}
		n := r.rows
		if len(used) > 0 {
			if n, err = s.planned(f, append(used[:len(used):len(used)], r.conds...)); err != nil {
				return nil, nil, 0, err
			}
		}
		if n > kept/2 {
			continue
		}
		cols, used, kept = append(cols, r.col), append(used, r.conds...), n
		if r.kind == condRange {
			break
		}
		eq = append(eq, r.col)
	}
	if kept > total*s.share() {
		return nil, nil, 0, nil
	}
	return cols, eq, kept, nil
}

// sortable are the keys an index can return in order: every condition is "=" or a range on the first key, so the rows
// come out sorted and nearly none is read for nothing.
func (s *suggester) sortable(f fullScan, conds []cond, types map[string]string) []sortKey {
	if !f.all {
		return nil
	}
	eq := map[string]bool{}
	for _, c := range conds {
		if c.kind == condEqual {
			eq[c.col] = true
		} else if c.kind == condIn || len(f.sort) == 0 || c.col != f.sort[0].col {
			return nil
		}
	}
	var out []sortKey
	for _, k := range f.sort {
		if !s.indexable(types, cond{col: k.col}) {
			return nil
		}
		if !eq[k.col] {
			out = append(out, k)
		}
	}
	return out
}

var (
	noIndexPG = regexp.MustCompile(`(?i)\[\]|^(jsonb?|xml|point|line|lseg|box|path|polygon|circle|tsvector|tsquery|bytea|geometry|geography|hstore|bit)\b`)
	noIndexMy = regexp.MustCompile(`(?i)(text|blob|json|geometry|point|linestring|polygon|collection)\b`) // a prefix length or another kind of index
	charMy    = regexp.MustCompile(`(?i)^(?:var)?char\((\d+)\)`)
	myNumber  = regexp.MustCompile(`(?i)^(tinyint|smallint|mediumint|int|bigint|decimal|float|double|year)\b`)
)

func (s *suggester) indexable(types map[string]string, c cond) bool {
	t, ok := types[c.col]
	if !ok {
		return false
	}
	if !s.mysql {
		// a varchar compared as text is the same comparison; any other cast hides the column from an index
		return !noIndexPG.MatchString(t) && (c.cast == "" || c.cast == "text" && strings.HasPrefix(strings.ToLower(t), "character varying") || c.cast == "text" && strings.HasPrefix(strings.ToLower(t), "varchar"))
	}
	if noIndexMy.MatchString(t) || c.cast != "" {
		return false
	}
	if m := charMy.FindStringSubmatch(t); m != nil {
		if n, _ := strconv.Atoi(m[1]); n > 768 { // 3072 bytes of utf8mb4, the longest key
			return false
		}
		// text = 123 compares numbers, which an index on the text cannot answer
		return c.other != nil || !slices.ContainsFunc(c.toks, func(t sqlTok) bool { return t.kind == 'n' })
	}
	return true
}

// ---- asking the server ---------------------------------------------------------------------

// tableRows is the planner's row count of the whole table. It plans, it does not count.
func (s *suggester) tableRows(ref db.ObjRef) (float64, error) {
	if n, ok := s.rows[ref]; ok {
		return n, nil
	}
	n, err := s.planRows("SELECT 1 FROM " + s.d.QualifiedName(ref))
	s.rows[ref] = n
	return n, err
}

// planned is how many rows of the table the planner expects to meet conds.
func (s *suggester) planned(f fullScan, conds []cond) (float64, error) {
	var parts []string
	for _, c := range conds {
		parts = append(parts, "("+c.sql+")")
	}
	return s.planRows("SELECT 1 FROM " + s.d.QualifiedName(f.ref) + " AS " + s.d.Quote(f.alias) + " WHERE " + strings.Join(parts, " AND "))
}

func (s *suggester) planRows(q string) (float64, error) {
	res, err := s.sess.Exec(s.ctx, db.ExplainStatement(s.d.Name, q), 0)
	if err != nil {
		return 0, err
	}
	m := planMap(res)
	if !s.mysql {
		return num(m["Plan Rows"]), nil
	}
	block, _ := m["query_block"].(map[string]any)
	t, _ := block["table"].(map[string]any)
	return num(t["rows_examined_per_scan"]) * num(t["filtered"]) / 100, nil
}

func (s *suggester) add(ref db.ObjRef, types map[string]string, cols, eq []string, keys []sortKey, reason string) error {
	mixed := slices.ContainsFunc(keys, func(k sortKey) bool { return k.order != keys[0].order }) || len(keys) > 0 && strings.Contains(keys[0].order, "NULLS")
	all, parts := slices.Clone(cols), []string{}
	for _, c := range cols {
		parts = append(parts, s.d.Quote(c))
	}
	for _, k := range keys {
		p := s.d.Quote(k.col)
		if mixed && k.order != "" { // one direction can be read backwards, two need the index in that order
			p += " " + k.order
		}
		all, parts = append(all, k.col), append(parts, p)
	}
	if s.mysql { // the whole key has a limit, not only each column
		width := 0
		for _, c := range all {
			if m := charMy.FindStringSubmatch(types[c]); m != nil {
				n, _ := strconv.Atoi(m[1])
				width += n
			}
		}
		if width > 768 {
			return nil
		}
	}
	have, err := s.sess.Indexes(s.ctx, ref)
	if err != nil {
		return err
	}
	for _, ix := range have {
		if covers(ix, eq, all) {
			return nil // there already, and the planner chose not to use it
		}
	}
	s.seen[ref] = true
	s.out = append(s.out, IndexSuggestion{Table: ref.Name, Columns: all, Reason: reason,
		SQL: "CREATE INDEX " + s.d.Quote(indexName(ref.Name, all, have)) + " ON " + s.d.QualifiedName(ref) + " (" + strings.Join(parts, ", ") + ");"})
	return nil
}

// covers: ix starts with the columns of eq in any order, followed by the others in theirs.
func covers(ix db.Index, eq, all []string) bool {
	if ix.Condition != "" || ix.Algorithm != "" && !strings.EqualFold(ix.Algorithm, "btree") || len(ix.Columns) < len(all) {
		return false
	}
	for _, c := range eq {
		if !slices.Contains(ix.Columns[:len(eq)], c) {
			return false
		}
	}
	return slices.Equal(ix.Columns[len(eq):len(all)], all[len(eq):])
}

// indexName is table_col_col_idx, cut to what both engines take (63 bytes) and not one the table has.
func indexName(table string, cols []string, have []db.Index) string {
	base := table + "_" + strings.Join(cols, "_")
	for n := 1; ; n++ {
		tail := "_idx"
		if n > 1 {
			tail += strconv.Itoa(n)
		}
		b := base
		for len(b)+len(tail) > 63 {
			r := []rune(b)
			b = string(r[:len(r)-1])
		}
		if name := b + tail; !slices.ContainsFunc(have, func(ix db.Index) bool { return strings.EqualFold(ix.Name, name) }) {
			return name
		}
	}
}

func plainRows(n float64) string {
	s := strconv.FormatFloat(n, 'f', 0, 64)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	if s == "1" {
		return "1 row"
	}
	return s + " rows"
}

func about(n float64) string { return "about " + plainRows(max(n, 1)) }
