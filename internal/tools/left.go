package tools

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"manydb/internal/db"
)

// NotPlanned is the error of a schema diff that leaves something out, one "table: why" for each. The statements for everything
// else come with it.
type NotPlanned []string

func (e NotPlanned) Error() string { return strings.Join(e, "\n") }

// Alone is the error to show when there is nothing else in the diff.
func (e NotPlanned) Alone() error { return fmt.Errorf("%w\nNothing else differs.", e) }

// refusals are the tables whose change the planner has no statements for, by tableKey, and why.
type refusals map[string]error

func (r refusals) Error() string { return fmt.Sprintf("%d tables cannot be planned", len(r)) }

// leaveOut runs plan until it refuses nothing more: a table it refuses stays as it is in from, and is named in the answer. Where the
// planner refuses only parts of a table (db.LeftOut), these stay, also in from, and the rest is planned.
// both says that plan needs the way back as well. stay are the tables of to that are there only because they are kept.
func leaveOut(from, to []db.TableDef, dialect string, both bool, stay map[string]bool, plan func(to []db.TableDef, left map[string]bool) error) (NotPlanned, error) {
	to, out := keepComputed(from, to, dialect, both)
	to, out = keepChecks(from, to, dialect, out)
	to = freeKeyNames(from, to, dialect)
	left := map[string]bool{} // with those of stay, as false
	for key := range stay {
		left[key] = false
	}
	for {
		err := plan(to, left)
		var no refusals
		if !errors.As(err, &no) {
			return out, err
		}
		for _, key := range slices.Sorted(maps.Keys(no)) {
			_, name, _ := strings.Cut(key, "\x00")
			why := no[key]
			is := func(t db.TableDef) bool { return tableKey(t) == key }
			if part := (db.LeftOut)(nil); errors.As(why, &part) {
				i, k := slices.IndexFunc(from, is), slices.IndexFunc(to, is)
				var was map[string]bool
				if k >= 0 {
					was = to[k].Keep
				} else if i >= 0 { // a table that only the down script makes
					was = from[i].Keep
				}
				if (i >= 0 || k >= 0) && !slices.ContainsFunc(part, func(p db.LeftPart) bool { return was[p.Part] }) {
					said := strings.TrimSuffix(why.Error(), part.Error()) // which script
					keep := maps.Clone(was)
					if keep == nil {
						keep = map[string]bool{}
					}
					for _, p := range part {
						keep[p.Part] = true
						out = append(out, name+": "+said+p.Why)
					}
					if i >= 0 {
						from[i].Keep = keep
					}
					if k >= 0 {
						to[k].Keep = keep
					}
					continue
				}
			}
			if left[key] || errors.Is(why, context.Canceled) || errors.Is(why, context.DeadlineExceeded) { // not about the change
				return nil, fmt.Errorf("%s: %w", name, why)
			}
			left[key] = true
			out = append(out, name+": "+why.Error())
			to = filter(to, func(t db.TableDef) bool { return !is(t) })
			if i := slices.IndexFunc(from, is); i >= 0 {
				to = append(to, from[i])
			}
		}
	}
}

// freeKeyNames gives a primary key of a SQL Server diff another name where a table, a key or a CHECK of another table has it before the
// plan has run: a schema has each name once, and the up script may drop that one later, or not at all. Both scripts then use the new name.
func freeKeyNames(from, to []db.TableDef, dialect string) []db.TableDef {
	if dialect != "mssql" {
		return to
	}
	used := map[string]string{} // name -> the table it belongs to
	note := func(t db.TableDef) {
		add := func(name string) {
			if name = strings.ToLower(name); used[name] == "" {
				used[name] = tableKey(t)
			}
		}
		add(t.Name)
		for _, x := range t.Indexes {
			if x.Primary || x.Constraint != "" {
				add(x.Name)
			}
		}
		for _, fk := range t.ForeignKeys {
			add(fk.Name)
		}
		for _, c := range t.Checks {
			add(c.Name)
		}
	}
	for _, t := range from {
		note(t)
	}
	held := maps.Clone(used)
	for _, t := range to {
		note(t)
	}
	to = slices.Clone(to)
	for i := range to {
		t := &to[i]
		k := slices.IndexFunc(t.Indexes, func(x db.Index) bool { return x.Primary && x.Name != "" })
		if k < 0 {
			continue
		}
		if at := held[strings.ToLower(t.Indexes[k].Name)]; at == "" || at == tableKey(*t) {
			continue
		}
		base := []rune("PK_" + t.Name)
		base = base[:min(len(base), 120)] // of 128
		name := string(base)
		for n := 2; used[strings.ToLower(name)] != ""; n++ {
			name = fmt.Sprintf("%s_%d", string(base), n)
		}
		used[strings.ToLower(name)] = tableKey(*t)
		t.Indexes = slices.Clone(t.Indexes)
		t.Indexes[k].Name = name
	}
	return to
}

// keepChecks takes the CHECK constraints out of the change of a DuckDB table that is there: ALTER TABLE cannot add or drop one.
func keepChecks(from, to []db.TableDef, dialect string, out NotPlanned) ([]db.TableDef, NotPlanned) {
	if dialect != "duckdb" {
		return to, out
	}
	to = slices.Clone(to)
	for i := range to {
		at := slices.IndexFunc(from, func(t db.TableDef) bool { return tableKey(t) == tableKey(to[i]) })
		if at < 0 {
			continue
		}
		was, is := from[at].Checks, align(from[at], to[i]).Checks
		say := func(cs, other []db.Check, words string) (l []string) {
			for _, c := range cs {
				if !slices.Contains(other, c) {
					l = append(l, words+c.Def)
				}
			}
			return l
		}
		if l := append(say(is, was, "only in the other schema: "), say(was, is, "only here: ")...); len(l) > 0 {
			out = append(out, fmt.Sprintf("%s: its CHECK constraints are left as they are: DuckDB cannot change those of a table that is there (%s); make a new table and copy the rows", to[i].Name, strings.Join(l, "; ")))
		}
		to[i].Checks = was
	}
	return to, out
}

// keepComputed takes the columns out of a PostgreSQL diff that no statement can change in place: one that becomes computed or
// gets another expression, and with both one that stops being computed. The rest of their table is still compared.
func keepComputed(from, to []db.TableDef, dialect string, both bool) ([]db.TableDef, NotPlanned) {
	var out NotPlanned
	if dialect != "postgres" {
		return to, nil
	}
	to = slices.Clone(to)
	for i := range to {
		at := slices.IndexFunc(from, func(t db.TableDef) bool { return tableKey(t) == tableKey(to[i]) })
		if at < 0 {
			continue
		}
		t := align(from[at], to[i])
		for k, c := range t.Columns {
			oc := column(&from[at], c.Name)
			if oc == nil || !computed(c) && !(computed(*oc) && both) {
				continue
			}
			is, _ := c.Own()
			if was, _ := oc.Own(); was == is { // whether it is NOT VISIBLE can change
				continue
			}
			why := "a column with values cannot become a generated one"
			if computed(*oc) && computed(c) {
				why = "the expression of a generated column cannot be changed"
			} else if computed(*oc) {
				why = "it stops being generated, which the down script could not take back"
			}
			out = append(out, fmt.Sprintf("%s: column %q is left as it is: %s; drop the column and add it again by hand", t.Name, c.Name, why))
			t.Columns[k] = *oc
			t.Columns[k].PK = c.PK
			to[i] = t
		}
	}
	return to, out
}
