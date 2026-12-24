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
				if i >= 0 && k >= 0 && !slices.ContainsFunc(part, func(p db.LeftPart) bool { return from[i].Keep[p.Part] }) {
					said := strings.TrimSuffix(why.Error(), part.Error()) // which script
					keep := maps.Clone(from[i].Keep)
					if keep == nil {
						keep = map[string]bool{}
					}
					for _, p := range part {
						keep[p.Part] = true
						out = append(out, name+": "+said+p.Why)
					}
					from[i].Keep, to[k].Keep = keep, keep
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
			if oc == nil || oc.Extra == c.Extra || !computed(c) && !(computed(*oc) && both) {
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

// viewsAside takes the materialized views out of both sides (ClickHouse, where they are half of what an INSERT does), and says which
// ones differ: a diff does not plan views.
func viewsAside(from, to []db.TableDef) (f, t []db.TableDef, out NotPlanned) {
	view := func(t db.TableDef) bool { return t.Spec != nil && t.Spec.View }
	table := func(t db.TableDef) bool { return !view(t) }
	was := map[string]string{}
	for _, v := range filter(from, view) {
		was[tableKey(v)] = v.Spec.Line
	}
	const no = "a schema diff does not plan materialized views"
	for _, v := range filter(to, view) {
		line, ok := was[tableKey(v)]
		delete(was, tableKey(v))
		if !ok {
			out = append(out, fmt.Sprintf("%s: it is only in the other schema, and %s: create it by hand", v.Name, no))
		} else if line != v.Spec.Line {
			out = append(out, fmt.Sprintf("%s: it is not the same in both, and %s: compare the two by hand", v.Name, no))
		}
	}
	for _, key := range slices.Sorted(maps.Keys(was)) {
		_, name, _ := strings.Cut(key, "\x00")
		out = append(out, fmt.Sprintf("%s: it is only here, and %s: drop it by hand if it should go", name, no))
	}
	return filter(from, table), filter(to, table), out
}
