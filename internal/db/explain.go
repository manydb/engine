package db

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

var (
	explainLead = regexp.MustCompile(`^(?:\s+|--[^\n]*|#[^\n]*|/\*(?:[^!+](?s:.*?))?\*/)+`) // not "/*!" and "/*+": some servers read those
	explainWord = regexp.MustCompile(`^[A-Za-z]+`)
)

// ErrNotExplainable is what the UIs answer when Explainable is false.
var ErrNotExplainable = errors.New("explain takes one plain statement, without ANALYZE or options in front: with them the server would run it")

// Explainable reports whether putting EXPLAIN in front of stmt only plans it. Text that goes on as "EXPLAIN ANALYZE ..."
// or "EXPLAIN (ANALYZE) ..." would run, past safe mode; so would a start this cannot read, so that is refused too.
func Explainable(stmt string) bool {
	s := explainLead.ReplaceAllString(stmt, "")
	paren := false
	for strings.HasPrefix(s, "(") { // a query in brackets, or EXPLAIN's options
		paren = true
		s = explainLead.ReplaceAllString(s[1:], "")
	}
	switch w := strings.ToUpper(explainWord.FindString(s)); w {
	case "", "ANALYZE", "ANALYSE", "EXPLAIN", "VERBOSE":
		return false
	case "SELECT", "WITH", "VALUES", "TABLE", "FROM":
		return true
	default:
		return !paren
	}
}

// ExplainStatement wraps stmt in the engine's plan-only EXPLAIN, or returns "" for engines without one and for text
// that is not Explainable. mode is Capabilities.ExplainMode: a dialect, or "text" for engines that only print a plain-text plan.
func ExplainStatement(mode, stmt string) string {
	if !Explainable(stmt) {
		return ""
	}
	switch mode {
	case "text":
		return "EXPLAIN " + stmt
	case "postgres": // VERBOSE adds the schema and writes every column as alias.column, which tools.SuggestIndexes reads
		return "EXPLAIN (FORMAT JSON, VERBOSE, ANALYZE false) " + stmt
	case "mysql":
		return "EXPLAIN FORMAT=JSON " + stmt
	case "clickhouse", "cockroach":
		return "EXPLAIN " + stmt
	case "duckdb":
		return "EXPLAIN (FORMAT json) " + stmt
	case "sqlite":
		return "EXPLAIN QUERY PLAN " + stmt
	case "snowflake":
		return "EXPLAIN USING TEXT " + stmt
	}
	return ""
}

// ExplainNode is one plan step; Depth is its nesting level (0 = root).
type ExplainNode struct {
	Depth      int
	Label      string
	Cost, Rows string
}

// ExplainTree turns the result of an ExplainStatement into an indented tree. PostgreSQL and MySQL return
// a JSON document; anything else is plain text, one node per line, nested by leading blanks (two per level).
func ExplainTree(dialect string, res *Result) ([]ExplainNode, error) {
	if res == nil || len(res.Rows) == 0 {
		return nil, fmt.Errorf("explain: empty plan")
	}
	if dialect == "sqlite" {
		return sqliteTree(res)
	}
	if dialect == "duckdb" {
		return duckTree(res)
	}
	var parts []string
	for _, r := range res.Rows {
		if len(r) > 0 {
			parts = append(parts, fmt.Sprint(textOf(r[0])))
		}
	}
	text := strings.Join(parts, "\n")
	var out []ExplainNode
	switch dialect {
	case "postgres":
		var doc []map[string]any
		if err := json.Unmarshal([]byte(text), &doc); err != nil || len(doc) == 0 {
			return nil, fmt.Errorf("explain: not a PostgreSQL JSON plan")
		}
		pgWalk(doc[0]["Plan"], 0, &out)
	case "mysql":
		var doc map[string]any
		if err := json.Unmarshal([]byte(text), &doc); err != nil {
			return nil, fmt.Errorf("explain: not a MySQL JSON plan")
		}
		myWalk("plan", doc, -1, &out)
	case "cockroach":
		out = crdbTree(text)
	default:
		for _, l := range strings.Split(text, "\n") {
			if t := strings.TrimLeft(l, " \t"); t != "" {
				out = append(out, ExplainNode{Depth: (len(l) - len(t)) / 2, Label: strings.TrimRight(t, " \t\r")})
			}
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("explain: empty plan")
	}
	return out, nil
}

func textOf(v any) any {
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	return v
}

func pgWalk(v any, depth int, out *[]ExplainNode) {
	m, ok := v.(map[string]any)
	if !ok {
		return
	}
	label, _ := m["Node Type"].(string)
	if s, ok := m["Index Name"].(string); ok {
		label += " using " + s
	}
	if s, ok := m["Relation Name"].(string); ok {
		label += " on " + s
	}
	n := ExplainNode{Depth: depth, Label: label}
	if f, ok := m["Total Cost"].(float64); ok {
		n.Cost = fmt.Sprintf("%.2f", f)
	}
	if f, ok := m["Plan Rows"].(float64); ok {
		n.Rows = fmt.Sprintf("%.0f", f)
	}
	*out = append(*out, n)
	kids, _ := m["Plans"].([]any)
	for _, k := range kids {
		pgWalk(k, depth+1, out)
	}
}

// myWalk emits a node for every JSON object that is not just cost_info; arrays (nested_loop, ...) hold
// one-key wrappers like {"table": {...}} that are unwrapped.
func myWalk(key string, m map[string]any, depth int, out *[]ExplainNode) {
	if depth >= 0 {
		n := ExplainNode{Depth: depth, Label: key}
		if t, ok := m["table_name"].(string); ok {
			n.Label = "table " + t
			if a, ok := m["access_type"].(string); ok {
				n.Label += " (" + a + ")"
			}
		}
		if ci, ok := m["cost_info"].(map[string]any); ok {
			for _, k := range []string{"query_cost", "prefix_cost", "read_cost"} {
				if s, ok := ci[k].(string); ok {
					n.Cost = s
					break
				}
			}
		} else if f, ok := m["cost"].(float64); ok { // MariaDB, whose costs are milliseconds: often far below 1
			n.Cost = fmt.Sprintf("%.2f", f)
			if f < 1 {
				n.Cost = fmt.Sprintf("%.3g", f)
			}
		}
		for _, k := range []string{"rows_produced_per_join", "rows_examined_per_scan", "rows"} { // rows: MariaDB
			if f, ok := m[k].(float64); ok {
				n.Rows = fmt.Sprintf("%.0f", f)
				break
			}
		}
		*out = append(*out, n)
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		switch v := m[k].(type) {
		case map[string]any:
			if k != "cost_info" {
				myWalk(k, v, depth+1, out)
			}
		case []any:
			for _, e := range v {
				if em, ok := e.(map[string]any); ok {
					for _, ek := range sortedKeys(em) {
						if sub, ok := em[ek].(map[string]any); ok {
							myWalk(ek, sub, depth+1, out)
						}
					}
				}
			}
		}
	}
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// crdbTree reads CockroachDB's EXPLAIN tree: "• name" opens a node, its depth is the column of the bullet
// (four per level), and the "│ key: value" lines under it add the table and the row estimate.
// The header (distribution, vectorized) and the index recommendations after the tree are left out.
func crdbTree(text string) []ExplainNode {
	var out []ExplainNode
	for _, l := range strings.Split(text, "\n") {
		l = strings.TrimRight(l, "\r")
		if i := strings.Index(l, "• "); i >= 0 {
			out = append(out, ExplainNode{Depth: len([]rune(l[:i])) / 4, Label: strings.TrimSpace(l[i+len("• "):])})
			continue
		}
		if len(out) == 0 {
			continue
		}
		if strings.TrimSpace(l) == "" && !strings.ContainsAny(l, "│└") {
			break // the blank line after the tree: index recommendations follow
		}
		k, v, ok := strings.Cut(strings.TrimSpace(strings.TrimLeft(l, " │└─")), ": ")
		if !ok {
			continue
		}
		n := &out[len(out)-1]
		switch k {
		case "table":
			n.Label += " on " + v
		case "estimated row count":
			n.Rows, _, _ = strings.Cut(v, " ")
		}
	}
	return out
}

// sqliteTree reads EXPLAIN QUERY PLAN rows (id, parent, notused, detail): a node's depth is its parent's plus one.
func sqliteTree(res *Result) ([]ExplainNode, error) {
	depth := map[string]int{}
	var out []ExplainNode
	for _, r := range res.Rows {
		if len(r) < 4 {
			return nil, fmt.Errorf("explain: not a SQLite query plan")
		}
		d := 0
		if p, ok := depth[fmt.Sprint(r[1])]; ok {
			d = p + 1
		}
		depth[fmt.Sprint(r[0])] = d
		out = append(out, ExplainNode{Depth: d, Label: fmt.Sprint(textOf(r[3]))})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("explain: empty plan")
	}
	return out, nil
}

// duckTree reads EXPLAIN (FORMAT json): one row per root node with the columns name, children and extra_info,
// the last two as JSON text.
func duckTree(res *Result) ([]ExplainNode, error) {
	col := map[string]int{}
	for i, c := range res.Columns {
		col[c.Name] = i
	}
	ni, okN := col["name"]
	if !okN {
		return nil, fmt.Errorf("explain: not a DuckDB JSON plan")
	}
	var out []ExplainNode
	var walk func(n map[string]any, depth int)
	walk = func(n map[string]any, depth int) {
		node := ExplainNode{Depth: depth, Label: fmt.Sprint(n["name"])}
		if info, ok := n["extra_info"].(map[string]any); ok {
			for _, k := range []string{"Table", "Filters", "Join Type", "Conditions"} {
				if v, ok := info[k]; ok {
					node.Label += " " + strings.TrimSpace(fmt.Sprint(v))
				}
			}
			if v, ok := info["Estimated Cardinality"]; ok {
				node.Rows = fmt.Sprint(v)
			}
		}
		out = append(out, node)
		kids, _ := n["children"].([]any)
		for _, k := range kids {
			if m, ok := k.(map[string]any); ok {
				walk(m, depth+1)
			}
		}
	}
	for _, r := range res.Rows {
		n := map[string]any{"name": textOf(r[ni])}
		for _, k := range []string{"children", "extra_info"} {
			if i, ok := col[k]; ok && i < len(r) {
				var v any
				if json.Unmarshal([]byte(fmt.Sprint(textOf(r[i]))), &v) == nil {
					n[k] = v
				}
			}
		}
		walk(n, 0)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("explain: empty plan")
	}
	return out, nil
}
