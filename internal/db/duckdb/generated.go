package duckdb

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// colText is what duckdb_tables().sql says about a column and duckdb_columns() does not: that has no collation, and shows the
// expression of a generated column as a default.
type colText struct {
	name, collation, compression string
	expr                         string // of a generated column
	typ, gen                     int    // where the type starts and GENERATED ALWAYS AS does
}

// columnTexts reads the columns of a CREATE TABLE as DuckDB writes it: one line without comments, the constraints last.
func columnTexts(sql string) []colText {
	toks := db.TextTokens("duckdb", sql)
	text := func(i int) string {
		if i >= len(toks) {
			return ""
		}
		return sql[toks[i].Start:toks[i].End]
	}
	word := func(i int, w string) bool {
		return i < len(toks) && toks[i].Kind == 'w' && strings.EqualFold(text(i), w)
	}
	// past is behind what starts at i: the bracket that closes it, or i itself
	past := func(i int) int {
		for depth := 0; i < len(toks); i++ {
			if toks[i].Kind == 'p' && text(i) == "(" {
				depth++
			} else if toks[i].Kind == 'p' && text(i) == ")" {
				depth--
			}
			if depth <= 0 {
				return i + 1
			}
		}
		return i
	}
	i := slices.IndexFunc(toks, func(t db.TextToken) bool { return t.Kind == 'p' && sql[t.Start] == '(' }) + 1
	if i == 0 {
		return nil
	}
	var out []colText
	for i < len(toks) && text(i) != ")" {
		c := colText{name: bare(text(i))}
		if i++; i < len(toks) {
			c.typ = toks[i].Start
		}
		for rest := false; i < len(toks) && !(toks[i].Kind == 'p' && (text(i) == "," || text(i) == ")")); { // rest: behind the type and its collation
			switch {
			case !rest && word(i, "COLLATE"):
				from := i + 1
				for i += 2; text(i) == "."; i += 2 {
				}
				if from < len(toks) {
					c.collation = sql[toks[from].Start:toks[min(i, len(toks))-1].End]
				}
			case !rest && word(i, "GENERATED") && word(i+1, "ALWAYS") && word(i+2, "AS") && text(i+3) == "(":
				end := past(i + 3)
				if end > i+4 {
					c.gen, c.expr = toks[i].Start, strings.TrimSpace(sql[toks[i+3].End:toks[end-1].Start])
				}
				i, rest = end, true
			case word(i, "USING") && word(i+1, "COMPRESSION"):
				c.compression = text(i + 2)
				i, rest = i+3, true
			default:
				rest = rest || word(i, "DEFAULT") || word(i, "CHECK")
				i = past(i)
			}
		}
		out = append(out, c)
		if text(i) == "," {
			i++
		}
	}
	return out
}

func bare(name string) string {
	if len(name) > 1 && name[0] == '"' {
		return strings.ReplaceAll(name[1:len(name)-1], `""`, `"`)
	}
	return name
}

// runnable is the CREATE TABLE of duckdb_tables(), which DuckDB does not always read again: it takes no collation in front of
// GENERATED, and writes one where the column has it from its expression. Without a type the column gets both from there.
func runnable(sql string) string {
	cols := columnTexts(sql)
	for i := len(cols) - 1; i >= 0; i-- {
		if c := cols[i]; c.expr != "" && c.collation != "" {
			sql = sql[:c.typ] + sql[c.gen:]
		}
	}
	return sql
}

var collated = regexp.MustCompile(`(?i)^\w+\s+COLLATE\s`) // only a VARCHAR can be

func columnSQL(c db.Column) string {
	if c.Generated() && collated.MatchString(c.Type) { // see runnable
		return dialect.Quote(c.Name) + " " + c.Extra
	}
	return sqlbase.ColumnDef(dialect.Quote, c)
}

// uses says that a generated column is made from the column of that name.
func uses(c db.Column, name string) bool {
	return c.Generated() && mentions(strings.TrimPrefix(c.Extra, "GENERATED ALWAYS AS "), name)
}

func mentions(expr, col string) bool {
	return slices.ContainsFunc(db.TextTokens("duckdb", expr), func(t db.TextToken) bool {
		x := expr[t.Start:t.End]
		return (t.Kind == 'w' || x[0] == '"') && strings.EqualFold(bare(x), col) && !strings.HasPrefix(expr[t.End:], "(") // not a function
	})
}

// planTable takes out of a change what DuckDB has no statement for: it adds no generated column to a table that is there and
// changes none, and it does not change the type or the collation of a column that a generated one, a key, a CHECK or an index needs.
// These are a db.LeftOut; when the caller answers with Keep, they stay as they are and the rest is planned.
func planTable(s *sqlbase.Session, old, new *db.TableDef) ([]db.Statement, bool, error) {
	if old == nil {
		return nil, false, nil
	}
	o, n := *old, *new
	n.Columns, n.Indexes = slices.Clone(new.Columns), slices.Clone(new.Indexes)
	keep := func(name string) bool { return old.Keep["column "+name] || new.Keep["column "+name] }
	was := func(c db.Column) *db.Column {
		if i := slices.IndexFunc(o.Columns, func(x db.Column) bool { return c.OrigName != "" && x.Name == c.OrigName }); i >= 0 {
			return &o.Columns[i]
		}
		return nil
	}
	changed := false
	n.Columns = slices.DeleteFunc(n.Columns, func(c db.Column) bool { return was(c) == nil && keep(c.Name) })
	for i, c := range n.Columns {
		if oc := was(c); oc != nil && keep(c.Name) {
			n.Columns[i] = *oc
			n.Columns[i].OrigName, n.Columns[i].PK = oc.Name, c.PK
		}
	}
	for _, c := range o.Columns {
		if keep(c.Name) && !slices.ContainsFunc(n.Columns, func(x db.Column) bool { return x.OrigName == c.Name }) {
			c.OrigName = c.Name
			n.Columns = append(n.Columns, c)
		}
	}
	if len(old.Keep)+len(new.Keep) > 0 {
		one := func(k string) bool { // that only one of the two tables has
			named := func(c db.Column) bool { return c.Name == k }
			return keep(k) && slices.ContainsFunc(old.Columns, named) != slices.ContainsFunc(new.Columns, named)
		}
		its := func(x db.Index) bool { return slices.ContainsFunc(x.Columns, one) } // the index stays, or is not made, with the column
		o.Indexes, n.Indexes = slices.DeleteFunc(slices.Clone(o.Indexes), its), slices.DeleteFunc(n.Indexes, its)
		o.Keep, n.Keep, changed = nil, nil, true
	}

	var left db.LeftOut
	leave := func(name, why string, a ...any) {
		left = append(left, db.LeftPart{Part: "column " + name, Why: fmt.Sprintf("column %q ", name) + fmt.Sprintf(why, a...)})
	}
	const byHand = "; make a new table and copy the rows"
	stays := func(c db.Column) bool {
		return slices.ContainsFunc(n.Columns, func(x db.Column) bool { return x.OrigName == c.Name })
	}
	for _, c := range n.Columns {
		oc := was(c)
		switch {
		case oc == nil:
			if c.Generated() {
				its := ""
				if i := slices.IndexFunc(n.Indexes, func(x db.Index) bool { return slices.Contains(x.Columns, c.Name) }); i >= 0 {
					its = fmt.Sprintf(", nor is its index (%q)", n.Indexes[i].Name)
				}
				leave(c.Name, "is not added%s: DuckDB cannot add a generated column to a table that is there"+byHand, its)
			}
			continue
		case oc.Generated() && !c.Generated():
			leave(c.Name, "stays a generated one: DuckDB cannot make an ordinary column of it"+byHand)
			continue
		case !oc.Generated() && c.Generated():
			leave(c.Name, "stays an ordinary one: DuckDB cannot make a generated column of it"+byHand)
			continue
		case c.Generated() && strings.TrimSpace(oc.Extra) != strings.TrimSpace(c.Extra):
			leave(c.Name, "keeps its expression: DuckDB cannot change that of a generated column"+byHand)
			continue
		case c.Generated() && sqlbase.ColumnChanged(*oc, c):
			leave(c.Name, "stays as it is: DuckDB cannot change the type, NULL or default of a generated column"+byHand)
			continue
		case strings.EqualFold(strings.TrimSpace(oc.Type), strings.TrimSpace(c.Type)):
			continue
		}
		if i := slices.IndexFunc(o.Columns, func(x db.Column) bool { return uses(x, oc.Name) && stays(x) }); i >= 0 {
			leave(c.Name, "stays %s: DuckDB cannot change the type or collation of a column that a generated one (%q) is made from"+byHand, oc.Type, o.Columns[i].Name)
			continue
		}
		if slices.ContainsFunc(o.Checks, func(k db.Check) bool { return mentions(k.Def, oc.Name) }) {
			leave(c.Name, "stays %s: DuckDB cannot change the type or collation of a column with a CHECK constraint"+byHand, oc.Type)
			continue
		}
		for _, x := range o.Indexes {
			if (x.Primary || x.Constraint != "") && slices.Contains(x.Columns, oc.Name) {
				leave(c.Name, "stays %s: DuckDB cannot change the type or collation of a column in a primary key or UNIQUE constraint"+byHand, oc.Type)
				break
			}
			if !x.Primary && x.Constraint == "" && slices.ContainsFunc(n.Indexes, func(y db.Index) bool {
				return y.Name == x.Name && y.Unique == x.Unique && slices.Equal(y.Columns, x.Columns)
			}) {
				leave(c.Name, "stays %s: DuckDB cannot change the type or collation of a column while the table has an index; drop the index (%q), change the column and make the index again", oc.Type, x.Name)
				break
			}
		}
	}
	for _, c := range o.Columns {
		if stays(c) {
			continue
		}
		if i := slices.IndexFunc(o.Columns, func(x db.Column) bool { return x.Name != c.Name && uses(x, c.Name) && stays(x) }); i >= 0 {
			leave(c.Name, "is not dropped: the generated column %q is made from it", o.Columns[i].Name)
		}
	}
	if len(left) > 0 {
		return nil, true, left
	}

	// a column goes after the generated ones that are made from it
	var first, rest []db.Column
	for rest = slices.Clone(o.Columns); ; {
		i := slices.IndexFunc(rest, func(c db.Column) bool {
			return c.Generated() && !stays(c) && !slices.ContainsFunc(rest, func(x db.Column) bool { return x.Name != c.Name && uses(x, c.Name) })
		})
		if i < 0 {
			break
		}
		first, rest = append(first, rest[i]), slices.Delete(rest, i, i+1)
	}
	if sorted := append(first, rest...); !slices.EqualFunc(sorted, o.Columns, func(a, b db.Column) bool { return a.Name == b.Name }) {
		o.Columns, changed = sorted, true
	}
	if !changed {
		return nil, false, nil
	}
	out, err := s.PlanTable(&o, &n)
	return out, true, err
}
