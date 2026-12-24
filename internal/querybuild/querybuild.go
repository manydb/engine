// Package querybuild is the query builder's model and its SQL: tables, joins, columns, filters and sorting in,
// one SELECT in the engine's dialect out. The terminal and the web both edit a Query and show what SQL returns.
package querybuild

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"manydb/internal/db"
)

// Query is one SELECT. A table is referred to by its alias, which is unique in the query.
type Query struct {
	Tables   []Table  `json:"tables"`
	Columns  []Column `json:"columns"` // none = every column
	Groups   []Group  `json:"groups"`
	Or       bool     `json:"or"` // the groups are joined by OR instead of AND
	Sort     []Sort   `json:"sort"`
	Distinct bool     `json:"distinct"`
	Limit    int      `json:"limit"` // 0 = no LIMIT in the statement
}

// Table is one table of the FROM clause. Every table but the first is joined to tables above it by On.
type Table struct {
	Schema string  `json:"schema"`
	Name   string  `json:"name"`
	Kind   db.Kind `json:"kind"` // table when empty; views can be queried as well
	Alias  string  `json:"alias"`
	Join   string  `json:"join"` // inner | left | right | full; not used by the first table
	On     []On    `json:"on"`   // none = a cross join
}

func (t Table) Ref() db.ObjRef {
	if t.Kind == "" {
		t.Kind = db.KindTable
	}
	return db.ObjRef{Schema: t.Schema, Name: t.Name, Kind: t.Kind}
}

// On is one equality of a join: Column of the joined table = RefColumn of the table called Ref.
type On struct {
	Column    string `json:"column"`
	Ref       string `json:"ref"`
	RefColumn string `json:"refColumn"`
}

// Column is one entry of the select list. Name * is only for the count of rows.
type Column struct {
	Table string `json:"table"`
	Name  string `json:"name"`
	Agg   string `json:"agg"` // "" or one of Aggregates
	As    string `json:"as"`  // "" = chosen here when one is needed
}

// Group holds filters joined by AND, or by OR.
type Group struct {
	Or      bool     `json:"or"`
	Filters []Filter `json:"filters"`
}

// Filter compares a column, or an aggregate of it, with a value. Op is one of db.Operators.
type Filter struct {
	Table string `json:"table"`
	Name  string `json:"name"`
	Agg   string `json:"agg"`
	Op    string `json:"op"`
	Value string `json:"value"`
}

type Sort struct {
	Table string `json:"table"`
	Name  string `json:"name"`
	Agg   string `json:"agg"`
	Desc  bool   `json:"desc"`
}

// Aggregates in the order the menus list them.
var Aggregates = []string{"count", "count distinct", "sum", "avg", "min", "max"}

// Supported says whether the engine has a SELECT with joins that the builder can write.
func Supported(dialect string) bool { return db.CanSeek(dialect) }

// JoinKinds are the joins the dialect has.
func JoinKinds(dialect string) []string {
	if dialect == "mysql" { // no FULL JOIN in MySQL and MariaDB
		return []string{"inner", "left", "right"}
	}
	return []string{"inner", "left", "right", "full"}
}

// Types answers a column of a table (by alias), false when it is not known. Its type decides how values are written.
type Types func(alias, column string) (db.Column, bool)

// SQL writes the query. warnings are about statements that run but are rarely meant (a cross join).
func SQL(dialect string, q Query, types Types) (sql string, warnings []string, err error) {
	d, ok := db.DialectFor(dialect)
	if dialect = d.Name; !ok || !Supported(dialect) {
		return "", nil, fmt.Errorf("the query builder has no SQL for this engine")
	}
	if len(q.Tables) == 0 {
		return "", nil, fmt.Errorf("add a table first")
	}
	g := &gen{d: d, q: q, types: types, qualify: len(q.Tables) > 1 || q.Tables[0].Alias != q.Tables[0].Name}
	from, warnings, err := g.from()
	if err != nil {
		return "", nil, err
	}
	list, err := g.selectList()
	if err != nil {
		return "", nil, err
	}
	where, having, err := g.conditions()
	if err != nil {
		return "", nil, err
	}
	order, err := g.orderBy()
	if err != nil {
		return "", nil, err
	}
	var b strings.Builder
	b.WriteString("SELECT ")
	if q.Distinct {
		b.WriteString("DISTINCT ")
	}
	b.WriteString(strings.Join(list, ",\n  ") + "\n" + from)
	if len(where) > 0 {
		b.WriteString("\nWHERE " + strings.Join(where, "\n  AND "))
	}
	if g.grouped() && len(g.group) > 0 {
		b.WriteString("\nGROUP BY " + strings.Join(g.group, ", "))
	}
	if len(having) > 0 {
		b.WriteString("\nHAVING " + strings.Join(having, "\n  AND "))
	}
	if len(order) == 0 && q.Distinct && q.Limit > 0 && dialect == "mssql" {
		order = []string{"1"} // its paging needs an ORDER BY, and with DISTINCT that must name a selected column
	}
	if len(order) > 0 {
		b.WriteString("\nORDER BY " + strings.Join(order, ", "))
	}
	if tail := d.PageTail(q.Limit, 0, len(order) > 0); tail != "" {
		b.WriteString("\n" + strings.TrimSpace(tail))
	}
	return b.String(), warnings, nil
}

type gen struct {
	d       db.Dialect
	q       Query
	types   Types
	qualify bool
	group   []string // the expressions of GROUP BY
}

func (g *gen) from() (string, []string, error) {
	var b strings.Builder
	var warn []string
	seen := map[string]bool{}
	for i, t := range g.q.Tables {
		if t.Alias == "" {
			return "", nil, fmt.Errorf("table %s has no alias", t.Name)
		}
		if seen[strings.ToLower(t.Alias)] {
			return "", nil, fmt.Errorf("two tables are called %s: give one another alias", t.Alias)
		}
		name := g.d.QualifiedName(t.Ref())
		if t.Alias != t.Name {
			if !g.d.BareAlias {
				name += " AS"
			}
			name += " " + g.d.Quote(t.Alias)
		}
		if i == 0 {
			b.WriteString("FROM " + name)
			seen[strings.ToLower(t.Alias)] = true
			continue
		}
		var on []string
		for _, o := range t.On {
			if o.Column == "" || o.Ref == "" || o.RefColumn == "" {
				continue // a row that is still being filled in
			}
			if !seen[strings.ToLower(o.Ref)] {
				return "", nil, fmt.Errorf("%s can only be joined to a table above it, not to %s", t.Alias, o.Ref)
			}
			on = append(on, g.d.Quote(t.Alias)+"."+g.d.Quote(o.Column)+" = "+g.d.Quote(o.Ref)+"."+g.d.Quote(o.RefColumn))
		}
		seen[strings.ToLower(t.Alias)] = true
		if len(on) == 0 {
			b.WriteString("\nCROSS JOIN " + name)
			warn = append(warn, t.Alias+" is not joined to another table: every one of its rows is combined with every other row (a cross join)")
			continue
		}
		kind := t.Join
		if kind == "" {
			kind = "inner"
		}
		if !slices.Contains(JoinKinds(g.d.Name), kind) {
			return "", nil, fmt.Errorf("this engine has no %s join", kind)
		}
		b.WriteString("\n" + strings.ToUpper(kind) + " JOIN " + name + " ON " + strings.Join(on, " AND "))
	}
	return b.String(), warn, nil
}

// expr is a column or an aggregate of it as SQL.
func (g *gen) expr(alias, name, agg string) (string, error) {
	if !slices.ContainsFunc(g.q.Tables, func(t Table) bool { return t.Alias == alias }) {
		return "", fmt.Errorf("there is no table called %s in the query", alias)
	}
	if name == "" {
		return "", fmt.Errorf("choose a column of %s", alias)
	}
	if agg != "" && !slices.Contains(Aggregates, agg) {
		return "", fmt.Errorf("unknown aggregate %q", agg)
	}
	col := "*"
	if name != "*" {
		col = g.d.Quote(name)
		if g.qualify {
			col = g.d.Quote(alias) + "." + col
		}
	} else if agg != "count" {
		return "", fmt.Errorf("* can only be counted")
	}
	switch agg {
	case "":
		return col, nil
	case "count distinct":
		return "COUNT(DISTINCT " + col + ")", nil
	}
	return strings.ToUpper(agg) + "(" + col + ")", nil
}

// grouped: an aggregate anywhere makes the statement a grouped one.
func (g *gen) grouped() bool {
	for _, c := range g.q.Columns {
		if c.Agg != "" {
			return true
		}
	}
	for _, gr := range g.q.Groups {
		for _, f := range gr.Filters {
			if f.Agg != "" {
				return true
			}
		}
	}
	return slices.ContainsFunc(g.q.Sort, func(s Sort) bool { return s.Agg != "" })
}

func (g *gen) selectList() ([]string, error) {
	if len(g.q.Columns) == 0 {
		if g.grouped() {
			return nil, fmt.Errorf("an aggregate needs columns: tick the ones to group by, or add the aggregate to the columns")
		}
		return []string{"*"}, nil
	}
	exprs := make([]string, len(g.q.Columns))
	names := make([]string, len(g.q.Columns))
	uses := map[string]int{}
	for i, c := range g.q.Columns {
		e, err := g.expr(c.Table, c.Name, c.Agg)
		if err != nil {
			return nil, err
		}
		if c.Agg == "" && !slices.Contains(g.group, e) {
			g.group = append(g.group, e)
		}
		exprs[i], names[i] = e, c.As
		if c.As == "" {
			names[i] = c.Name
			if c.Name == "*" {
				names[i] = "count"
			} else if c.Agg != "" {
				names[i] = strings.ReplaceAll(c.Agg, " ", "_") + "_" + c.Name
			}
		}
		uses[strings.ToLower(names[i])]++
	}
	taken := map[string]bool{}
	for i, c := range g.q.Columns { // names given by hand are kept as they are
		if c.As != "" {
			taken[strings.ToLower(names[i])] = true
		}
	}
	for i, c := range g.q.Columns {
		if c.As == "" {
			n := names[i]
			if uses[strings.ToLower(n)] > 1 { // two columns called id: say whose
				n = c.Table + "_" + n
			}
			for base, k := n, 2; taken[strings.ToLower(n)]; k++ {
				n = fmt.Sprintf("%s_%d", base, k)
			}
			taken[strings.ToLower(n)] = true
			names[i] = n
		}
		if c.Agg != "" || names[i] != c.Name {
			exprs[i] += " AS " + g.d.Quote(names[i])
		}
	}
	return exprs, nil
}

// conditions splits the filters into WHERE and HAVING, each a list to join by AND. A condition with an aggregate
// anywhere in an OR can only be checked after grouping, so all of it goes to HAVING.
func (g *gen) conditions() (where, having []string, err error) {
	put := func(cond string, fs []Filter) error {
		if !slices.ContainsFunc(fs, func(f Filter) bool { return f.Agg != "" }) {
			where = append(where, cond)
			return nil
		}
		for _, f := range fs {
			if f.Agg != "" {
				continue
			}
			if e, _ := g.expr(f.Table, f.Name, ""); !slices.Contains(g.group, e) {
				return fmt.Errorf("%s.%s is compared together with an aggregate by OR: add it to the columns, or put it in its own AND group", f.Table, f.Name)
			}
		}
		having = append(having, cond)
		return nil
	}
	var whole []string // the groups when they are joined by OR
	var all []Filter
	for _, gr := range g.q.Groups {
		var parts []string
		var used []Filter
		for _, f := range gr.Filters {
			if f.Name == "" {
				continue // a row that is still being filled in
			}
			s, err := g.condition(f)
			if err != nil {
				return nil, nil, err
			}
			parts, used = append(parts, s), append(used, f)
		}
		switch {
		case len(parts) == 0:
		case g.q.Or:
			s := strings.Join(parts, map[bool]string{true: " OR ", false: " AND "}[gr.Or])
			if len(parts) > 1 {
				s = "(" + s + ")"
			}
			whole, all = append(whole, s), append(all, used...)
		case gr.Or && len(parts) > 1:
			if err := put("("+strings.Join(parts, " OR ")+")", used); err != nil {
				return nil, nil, err
			}
		default:
			for i := range parts {
				if err := put(parts[i], used[i:i+1]); err != nil {
					return nil, nil, err
				}
			}
		}
	}
	if len(whole) > 0 {
		err = put(strings.Join(whole, " OR "), all)
	}
	return where, having, err
}

// condition writes one filter with the filter bar's own code: the column is an expression that is already quoted,
// and every value goes through the dialect's literal.
func (g *gen) condition(f Filter) (string, error) {
	e, err := g.expr(f.Table, f.Name, f.Agg)
	if err != nil {
		return "", err
	}
	if !slices.Contains(db.Operators(g.d.Name), f.Op) {
		return "", fmt.Errorf("unknown filter operator %q", f.Op)
	}
	fs := db.FilterSet{Filters: []db.Filter{{Column: "x", Op: f.Op, Value: f.Value, Enabled: true}}}
	d := g.d
	d.Quote = func(string) string { return e }
	var col db.Column
	known := false
	if g.types != nil {
		col, known = g.types(f.Table, f.Name)
	}
	switch f.Agg {
	case "count", "count distinct", "sum", "avg":
		col, known = db.Column{Type: "numeric"}, true
	}
	padded := g.d.Name == "oracle" && strings.Contains(strings.ToUpper(col.Type), "CHAR") // Oracle pads a literal itself
	if known && (f.Op == "Has suffix" || !padded) {
		d = d.WithColumns([]db.Column{{Name: "x", Type: col.Type, JSONText: col.JSONText, Composite: col.Composite}})
	}
	_, args, err := fs.Where(d, nil, 1)
	if err != nil {
		return "", fmt.Errorf("%s: %w", f.Name, err)
	}
	d.Param = func(n int) string {
		if s, ok := args[n-1].(string); ok && ordinary(f.Op) {
			if g.d.Name == "athena" { // it converts no text: a date is only compared with DATE '...'
				return db.AthenaLiteral(col.Type, s)
			}
			if g.d.Name == "sqlite" && boolean.MatchString(col.Type) { // the filter already has true and false as numbers too
				return g.d.Literal(s)
			}
			if single.MatchString(col.Type) && (g.d.Name == "postgres" || g.d.Name == "clickhouse") { // a bare 1.1 is a wider number, which no such column holds; text is read as the column's type
				return g.d.Literal(s)
			}
			return g.d.Literal(typed(s, col.Type))
		}
		return g.d.Literal(args[n-1])
	}
	s, _, err := fs.Where(d, nil, 1)
	return s, err
}

// ordinary operators compare values; the others match text.
func ordinary(op string) bool {
	switch op {
	case "=", "<>", "<", ">", "<=", ">=", "IN", "NOT IN", "BETWEEN", "NOT BETWEEN":
		return true
	}
	return false
}

var (
	number  = regexp.MustCompile(`^-?\d+(\.\d+)?$`)
	numeric = regexp.MustCompile(`(?i)^(nullable\(|lowcardinality\()*(u?(tiny|small|medium|big|huge)?int(eger)?\d*|(big|small)?serial|number|(big)?(numeric|decimal)|dec|float\d*|double|real)\b`)
	single  = regexp.MustCompile(`(?i)^(nullable\(|lowcardinality\()*(real|float4|float32)\b`)
	boolean = regexp.MustCompile(`(?i)^(nullable\()?bool(ean)?\b`)
)

// typed is the value to write for a column of type typ: a number stays a number, because '5' is text to SQLite once
// the column is inside an aggregate, and always to BigQuery.
func typed(v, typ string) any {
	s := strings.TrimSpace(v)
	switch {
	case strings.Contains(typ, "["): // an array of numbers
	case number.MatchString(s) && numeric.MatchString(typ):
		return db.Expr(s)
	case boolean.MatchString(typ) && strings.EqualFold(s, "true"):
		return true
	case boolean.MatchString(typ) && strings.EqualFold(s, "false"):
		return false
	}
	return v
}

func (g *gen) orderBy() ([]string, error) {
	var out []string
	for _, s := range g.q.Sort {
		if s.Name == "" {
			continue
		}
		e, err := g.expr(s.Table, s.Name, s.Agg)
		if err != nil {
			return nil, err
		}
		if s.Agg == "" && g.grouped() && !slices.Contains(g.group, e) {
			return nil, fmt.Errorf("%s.%s is not in the columns: a grouped query is sorted by its columns or by an aggregate", s.Table, s.Name)
		}
		if g.q.Distinct && len(g.q.Columns) > 0 && !slices.ContainsFunc(g.q.Columns, func(c Column) bool { return c.Table == s.Table && c.Name == s.Name && c.Agg == s.Agg }) {
			return nil, fmt.Errorf("%s.%s is not in the columns: with Distinct only those can be sorted", s.Table, s.Name)
		}
		if typ := g.unsortable(s); typ != "" { // sorted by its text, as in the table view
			if g.q.Distinct { // the server wants what it sorts by in the select list
				return nil, fmt.Errorf("%s.%s cannot be sorted with Distinct: PostgreSQL has no order for %s", s.Table, s.Name, typ)
			}
			e = g.d.CastText(e)
		}
		if s.Desc {
			e += " DESC"
		}
		out = append(out, e)
	}
	return out, nil
}

// unsortable is the type of a PostgreSQL column that ORDER BY refuses, "" for any other.
func (g *gen) unsortable(s Sort) string {
	if g.d.Name != "postgres" || g.types == nil || s.Agg != "" {
		return ""
	}
	col, _ := g.types(s.Table, s.Name)
	if !slices.Contains(db.Unsortable["postgres"], strings.TrimSuffix(strings.ToLower(col.Type), "[]")) {
		return ""
	}
	return col.Type
}
