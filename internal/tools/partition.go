package tools

import (
	"reflect"
	"slices"
	"sort"
	"strings"

	"manydb/internal/db"
)

// Partitions on PostgreSQL are tables, whose columns, keys and indexes follow the table they belong to: what a diff plans for
// that one reaches them by itself, and only what is a partition's own (a default, NOT NULL, an index) is planned for it.

func parentKey(t db.TableDef) string { return t.Partition.ParentSchema + "\x00" + t.Partition.Parent }

// parentsFirst puts partitions behind the tables they belong to, and leaves the order alone otherwise.
func parentsFirst(ts []db.TableDef) {
	parent, depth := map[string]string{}, map[string]int{}
	for _, t := range ts {
		if t.Partition.Parent != "" {
			parent[tableKey(t)] = parentKey(t)
		}
	}
	for key := range parent {
		for p, ok := parent[key], true; ok; p, ok = parent[p] {
			depth[key]++
		}
	}
	sort.SliceStable(ts, func(i, j int) bool { return depth[tableKey(ts[i])] < depth[tableKey(ts[j])] })
}

// followParents moves both sides of every partition that stays one: the old side to what the change of its table makes of it,
// the new one to the part that can be its own.
func (d *differ) followParents() {
	type pair struct{ o, t db.TableDef }
	moved := map[string]pair{}
	for i := range d.to {
		t := &d.to[i]
		key, pk := tableKey(*t), parentKey(*t)
		o, was, now := d.old[key], d.old[pk], d.new[pk]
		if t.Partition.Parent == "" || o == nil || parentKey(*o) != pk || was == nil || now == nil {
			continue
		}
		start, own := *o, *t
		start.Columns = d.inherited(was, now, o)
		if _, stays := d.left[key]; stays {
			own.Columns = withOrig(start).Columns
		} else {
			own.Columns = ownColumns(start.Columns, now, t)
		}
		// an index or a primary key that its table gets takes the place of the partition's own one that is the same
		if pk := keyColumns(now); len(pk) > 0 && !sameList(pk, keyColumns(was)) && sameList(pk, keyColumns(o)) {
			dropKey(&start)
			start.Indexes = filter(start.Indexes, func(ix db.Index) bool { return !ix.Primary })
		}
		start.Indexes = filter(start.Indexes, func(ix db.Index) bool {
			return ix.Primary || !has(now.Indexes, func(n db.Index) bool {
				return sameIndex(n, ix) && !has(was.Indexes, func(w db.Index) bool { return w.Name == n.Name && sameIndex(w, n) })
			})
		})
		if _, stays := d.left[key]; stays {
			own.PrimaryKey, own.Indexes = start.PrimaryKey, start.Indexes
			for k := range own.Columns {
				own.Columns[k].PK = start.Columns[k].PK
			}
		}
		start.Offline = o.Offline || !reflect.DeepEqual(start.Columns, o.Columns) || len(start.Indexes) != len(o.Indexes)
		moved[key] = pair{start, own}
	}
	for key, m := range moved {
		*d.old[key], *d.new[key] = m.o, m.t
	}
}

func sameIndex(a, b db.Index) bool {
	how := func(s string) string { return strings.TrimSuffix(strings.ToLower(s), "btree") }
	return a.Unique == b.Unique && sameList(a.Columns, b.Columns) && a.Condition == b.Condition && a.Options == b.Options && how(a.Algorithm) == how(b.Algorithm)
}

// inherited are the columns of a partition after its table went from was to now; o is the partition before it, nil for a new one.
func (d *differ) inherited(was, now, o *db.TableDef) []db.Column {
	out := make([]db.Column, 0, len(now.Columns))
	for _, n := range now.Columns {
		c := n
		c.PK, c.FK, c.OrigName = false, nil, ""
		if o != nil {
			w, oc := column(was, n.Name), column(o, n.Name)
			if w != nil && oc != nil {
				c = *oc
				if w.Type != n.Type {
					c.Type = n.Type
				}
				if w.Nullable != n.Nullable {
					c.Nullable = n.Nullable
				}
				if w.Default != n.Default {
					c.Default, c.HasDef = n.Default, n.HasDef
				}
				if w.Extra != n.Extra {
					c.Extra = n.Extra
				}
			}
		}
		if filled(n) || o != nil && was != nil && column(was, n.Name) != nil && filled(*column(was, n.Name)) {
			c.Extra = "" // an identity or a sequence is the table's; versions differ in whether a partition shows it
		}
		out = append(out, c)
	}
	return out
}

func filled(c db.Column) bool { return c.Extra != "" && !computed(c) }

// ownColumns are the columns start of a partition of p with the defaults and NOT NULL that t has for itself.
func ownColumns(start []db.Column, p, t *db.TableDef) []db.Column {
	out := slices.Clone(start)
	for i := range out {
		c := &out[i]
		c.OrigName = c.Name
		tc, pc := column(t, c.Name), column(p, c.Name)
		if tc == nil {
			continue
		}
		c.PK, c.Default, c.HasDef = tc.PK, tc.Default, tc.HasDef
		c.Nullable = tc.Nullable && (pc == nil || pc.Nullable)
		if !filled(*tc) {
			c.Extra = tc.Extra
		}
		if pc != nil && filled(*pc) {
			c.Extra = ""
		}
	}
	return out
}
