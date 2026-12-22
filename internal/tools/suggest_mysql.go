package tools

import (
	"slices"
	"strconv"
	"strings"

	"manydb/internal/db"
)

// myScans finds the full scans of a MySQL plan. The plan names tables by alias and shows neither sort keys nor LIMIT,
// so those come from the statement.
func (s *suggester) myScans(root map[string]any, stmt string) (out []fullScan) {
	ts, ok := lexSQL(stmt, true)
	if !ok {
		return nil
	}
	names := myTables(ts)
	table := func(t map[string]any) (fullScan, bool) {
		alias := str(t, "table_name")
		ref, ok := names[alias]
		if !ok || t["materialized_from_subquery"] != nil {
			return fullScan{}, false
		}
		if ref.Schema == "" {
			ref.Schema = s.sess.CurrentDatabase()
		}
		f := fullScan{ref: ref, alias: alias}
		f.conds, f.all = ownConds(str(t, "attached_condition"), alias, true)
		return f, true
	}
	full := func(t map[string]any) bool { // UPDATE and DELETE print a full scan as a walk along the primary key
		return str(t, "access_type") == "ALL" || str(t, "access_type") == "index" && str(t, "key") == "PRIMARY" && t["attached_condition"] != nil
	}
	loop := func(l []any) {
		var ts []map[string]any
		for _, e := range l {
			m, _ := e.(map[string]any)
			t, ok := m["table"].(map[string]any)
			if !ok {
				return
			}
			ts = append(ts, t)
		}
		for i, t := range ts {
			f, ok := table(t)
			if !ok || !full(t) {
				continue
			}
			if i > 0 {
				f.joins = joinConds(str(t, "attached_condition"), f.alias, true)
				f.outer = num(ts[i-1]["rows_produced_per_join"])
				if len(f.joins) > 0 {
					out = append(out, f)
				}
			} else if len(ts) > 1 {
				if j, ok := s.myBackwards(f, ts[1], table); ok {
					out = append(out, j)
				}
			}
		}
	}
	var walk func(v any)
	walk = func(v any) {
		switch v := v.(type) {
		case []any:
			for _, e := range v {
				walk(e)
			}
		case map[string]any:
			if t, ok := v["table"].(map[string]any); ok && full(t) {
				if f, ok := table(t); ok {
					if v["using_filesort"] == true {
						f.sort, f.limit = myOrder(ts, f.alias)
					}
					out = append(out, f)
				}
			}
			if l, ok := v["nested_loop"].([]any); ok {
				loop(l)
			}
			for _, k := range sortedMapKeys(v) {
				if k != "table" || v["nested_loop"] == nil {
					walk(v[k])
				}
			}
		}
	}
	if block, ok := root["query_block"].(map[string]any); ok {
		walk(block)
	}
	return out
}

func sortedMapKeys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// myBackwards: without an index on orders(customer_id) MySQL reads all orders and looks up the customer of each by
// primary key, although the filter is on customers. next is that second table; an index on the column it is looked up
// with lets the join start there.
func (s *suggester) myBackwards(f fullScan, next map[string]any, table func(map[string]any) (fullScan, bool)) (fullScan, bool) {
	refs, _ := next["ref"].([]any)
	other, ok := table(next)
	if !ok || str(next, "access_type") != "eq_ref" || len(refs) != 1 || len(f.conds) > 0 || len(other.conds) == 0 || num(next["filtered"]) > suggestMyShare*100 {
		return f, false
	}
	parts := strings.Split(refs[0].(string), ".")
	if len(parts) != 3 || parts[1] != f.alias {
		return f, false
	}
	n, err := s.tableRows(other.ref)
	if err != nil {
		return f, false
	}
	f.joins = []cond{{alias: f.alias, col: parts[2], other: &cond{}}}
	f.outer = n * num(next["filtered"]) / 100
	return f, true
}

// myTables maps the aliases of every FROM, JOIN and UPDATE to their table. An alias used for two tables is left out.
func myTables(ts []sqlTok) map[string]db.ObjRef {
	out, twice := map[string]db.ObjRef{}, map[string]bool{}
	inFrom := map[int]bool{}
	depth := 0
	words := []string{"on", "using", "where", "set", "join", "inner", "left", "right", "cross", "natural", "straight_join", "group", "order", "limit", "having", "union", "intersect", "except", "use", "force", "ignore", "partition", "window", "for", "lock", "into", "values", "select"}
	word := func(t sqlTok) bool { return t.kind == 'i' && slices.Contains(words, strings.ToLower(t.text)) }
	for i := 0; i < len(ts); i++ {
		t := ts[i]
		start := false
		switch {
		case t.op("("):
			depth++
			inFrom[depth] = false
		case t.op(")"):
			depth--
		case t.is("from") || t.is("update"):
			inFrom[depth], start = true, true
		case t.is("join") || t.is("straight_join"):
			start = true
		case t.op(","):
			start = inFrom[depth]
		case t.is("where") || t.is("group") || t.is("order") || t.is("limit") || t.is("having") || t.is("set") || t.is("select") || t.is("window"):
			inFrom[depth] = false
		}
		if !start || i+1 >= len(ts) || !ts[i+1].isName() || word(ts[i+1]) {
			continue
		}
		ref := db.ObjRef{Name: ts[i+1].text, Kind: db.KindTable}
		j := i + 2
		if j+1 < len(ts) && ts[j].op(".") && ts[j+1].isName() {
			ref.Schema, ref.Name = ref.Name, ts[j+1].text
			j += 2
		}
		alias := ref.Name
		if j < len(ts) && ts[j].is("as") {
			j++
		}
		if j < len(ts) && ts[j].isName() && !word(ts[j]) {
			alias = ts[j].text
		}
		if have, ok := out[alias]; ok && have != ref {
			twice[alias] = true
		}
		out[alias] = ref
	}
	for a := range twice {
		delete(out, a)
	}
	return out
}

// myOrder reads the ORDER BY and LIMIT of a plain SELECT on one table. No keys when one is not simply a column.
func myOrder(ts []sqlTok, alias string) (keys []sortKey, limit float64) {
	for len(ts) > 0 && ts[len(ts)-1].op(";") {
		ts = ts[:len(ts)-1]
	}
	if len(ts) == 0 || !ts[0].is("select") {
		return nil, 0
	}
	depth, order, lim, from := 0, -1, -1, -1
	for i, t := range ts {
		switch {
		case t.op("("):
			depth++
		case t.op(")"):
			depth--
		case depth > 0:
		case t.is("union") || t.is("intersect") || t.is("except") || t.is("group") || t.is("distinct"):
			return nil, 0
		case t.is("from") && from < 0:
			from = i
		case t.is("order") && i+1 < len(ts) && ts[i+1].is("by"):
			order = i + 2
		case t.is("limit"):
			lim = i
		}
	}
	if order < 0 || lim < order || from < 0 {
		return nil, 0
	}
	comma := func(t sqlTok) bool { return t.op(",") }
	var renamed []string // a name of the select list hides the column of that name in ORDER BY
	for _, item := range splitTop(ts[1:from], comma) {
		if n := len(item); n > 1 && item[n-1].isName() && !item[n-2].op(".") {
			renamed = append(renamed, strings.ToLower(item[n-1].text))
		}
	}
	for _, k := range splitTop(ts[order:lim], comma) {
		dir := ""
		if n := len(k); n > 1 && (k[n-1].is("asc") || k[n-1].is("desc")) {
			if k[n-1].is("desc") {
				dir = "DESC"
			}
			k = k[:n-1]
		}
		col := ""
		switch {
		case len(k) == 1 && k[0].isName() && !slices.Contains(renamed, strings.ToLower(k[0].text)):
			col = k[0].text
		case len(k) == 3 && k[0].isName() && k[0].text == alias && k[1].op(".") && k[2].isName():
			col = k[2].text
		default:
			return nil, 0
		}
		keys = append(keys, sortKey{col, dir})
	}
	for i, t := range ts[lim+1:] { // LIMIT n | LIMIT skip, n | LIMIT n OFFSET skip: all of them are read
		if n, err := strconv.ParseFloat(t.text, 64); t.kind == 'n' && err == nil && i%2 == 0 {
			limit += n
		} else if i != 1 || !t.op(",") && !t.is("offset") {
			return nil, 0
		}
	}
	return keys, limit
}
