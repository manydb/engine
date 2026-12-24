package querybuild

import (
	"fmt"
	"slices"
	"strings"

	"manydb/internal/db"
)

// Info is what the builder knows about a table of the query.
type Info struct {
	Columns []db.Column
	FKs     []db.ForeignKey
}

// TypesOf looks columns up in the infos of the query's tables.
func TypesOf(q Query, info func(db.ObjRef) Info) Types {
	return func(alias, column string) (db.Column, bool) {
		for _, t := range q.Tables {
			if t.Alias == alias {
				for _, c := range info(t.Ref()).Columns {
					if c.Name == column {
						return c, true
					}
				}
			}
		}
		return db.Column{}, false
	}
}

// Add puts a table at the end of the query under a free alias, joined by the first foreign key that connects it to
// a table already there. Without one it stays unconnected, which SQL warns about.
func Add(q Query, ref db.ObjRef, info func(db.ObjRef) Info) Query {
	alias := ref.Name
	for k := 2; q.has(alias); k++ {
		alias = fmt.Sprintf("%s_%d", ref.Name, k)
	}
	q.Tables = append(slices.Clone(q.Tables), Table{Schema: ref.Schema, Name: ref.Name, Kind: ref.Kind, Alias: alias, On: []On{}})
	i := len(q.Tables) - 1
	if i > 0 {
		q.Tables[i].Join = "inner"
		if s := Suggest(q, i, info); len(s) > 0 {
			q.Tables[i].On = s[0]
		}
	}
	return q
}

func (q Query) has(alias string) bool {
	return slices.ContainsFunc(q.Tables, func(t Table) bool { return strings.EqualFold(t.Alias, alias) })
}

// Suggest lists the joins foreign keys give table i with the tables above it: its own keys and the keys that point
// at it. A table joined to itself gets both directions.
func Suggest(q Query, i int, info func(db.ObjRef) Info) [][]On {
	out := [][]On{}
	if i <= 0 || i >= len(q.Tables) {
		return out
	}
	add := func(on []On) {
		if !slices.ContainsFunc(out, func(o []On) bool { return slices.Equal(o, on) }) {
			out = append(out, on)
		}
	}
	t := q.Tables[i]
	for _, above := range q.Tables[:i] {
		for _, fk := range info(t.Ref()).FKs {
			if ref := refColumns(fk, above, info); ref != nil {
				on := make([]On, len(ref))
				for k := range ref {
					on[k] = On{Column: fk.Columns[k], Ref: above.Alias, RefColumn: ref[k]}
				}
				add(on)
			}
		}
		for _, fk := range info(above.Ref()).FKs {
			if ref := refColumns(fk, t, info); ref != nil {
				on := make([]On, len(ref))
				for k := range ref {
					on[k] = On{Column: ref[k], Ref: above.Alias, RefColumn: fk.Columns[k]}
				}
				add(on)
			}
		}
	}
	return out
}

// refColumns are the columns of t that fk points at, nil when it points at another table. A key declared without
// them (SQLite allows that) means the primary key.
func refColumns(fk db.ForeignKey, t Table, info func(db.ObjRef) Info) []string {
	if !strings.EqualFold(fk.RefTable, t.Name) || fk.RefSchema != "" && t.Schema != "" && !strings.EqualFold(fk.RefSchema, t.Schema) {
		return nil
	}
	ref := slices.DeleteFunc(slices.Clone(fk.RefColumns), func(c string) bool { return c == "" })
	if len(ref) == 0 {
		for _, c := range info(t.Ref()).Columns {
			if c.PK {
				ref = append(ref, c.Name)
			}
		}
	}
	if len(ref) == 0 || len(ref) != len(fk.Columns) {
		return nil
	}
	return ref
}

// Remove takes table i out with everything that mentions it.
func Remove(q Query, i int) Query {
	if i < 0 || i >= len(q.Tables) {
		return q
	}
	gone := q.Tables[i].Alias
	q.Tables = slices.Delete(slices.Clone(q.Tables), i, i+1)
	for k := range q.Tables {
		q.Tables[k].On = slices.DeleteFunc(slices.Clone(q.Tables[k].On), func(o On) bool { return o.Ref == gone })
	}
	q.Columns = slices.DeleteFunc(slices.Clone(q.Columns), func(c Column) bool { return c.Table == gone })
	q.Sort = slices.DeleteFunc(slices.Clone(q.Sort), func(s Sort) bool { return s.Table == gone })
	groups := []Group{}
	for _, g := range q.Groups {
		g.Filters = slices.DeleteFunc(slices.Clone(g.Filters), func(f Filter) bool { return f.Table == gone })
		if len(g.Filters) > 0 {
			groups = append(groups, g)
		}
	}
	q.Groups = groups
	return q
}

// Rename gives table i another alias everywhere.
func Rename(q Query, i int, alias string) (Query, error) {
	alias = strings.TrimSpace(alias)
	old := q.Tables[i].Alias
	if alias == "" {
		return q, fmt.Errorf("the alias cannot be empty")
	}
	if !strings.EqualFold(alias, old) && q.has(alias) {
		return q, fmt.Errorf("there is already a table called %s in the query", alias)
	}
	q.Tables, q.Columns, q.Sort, q.Groups = slices.Clone(q.Tables), slices.Clone(q.Columns), slices.Clone(q.Sort), slices.Clone(q.Groups)
	q.Tables[i].Alias = alias
	set := func(s *string) {
		if *s == old {
			*s = alias
		}
	}
	for k := range q.Tables {
		q.Tables[k].On = slices.Clone(q.Tables[k].On)
		for j := range q.Tables[k].On {
			set(&q.Tables[k].On[j].Ref)
		}
	}
	for k := range q.Columns {
		set(&q.Columns[k].Table)
	}
	for k := range q.Sort {
		set(&q.Sort[k].Table)
	}
	for k := range q.Groups {
		q.Groups[k].Filters = slices.Clone(q.Groups[k].Filters)
		for j := range q.Groups[k].Filters {
			set(&q.Groups[k].Filters[j].Table)
		}
	}
	return q, nil
}
