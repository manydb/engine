package tools

import (
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"

	"manydb/internal/db"
)

// Partitions on PostgreSQL are tables, whose columns, keys and indexes follow the table they belong to: what a diff plans for
// that one reaches them by itself, and only what is a partition's own (a default, NOT NULL, an index) is planned for it.

func parentKey(t db.TableDef) string { return t.Partition.ParentSchema + "\x00" + t.Partition.Parent }

// parentKeys are the tables that t follows: the one it is a partition of, or those it inherits from.
func parentKeys(t db.TableDef) (out []string) {
	if t.Partition.Parent != "" {
		out = append(out, parentKey(t))
	}
	for _, p := range t.Partition.Inherits {
		out = append(out, p.Schema+"\x00"+p.Name)
	}
	return out
}

// parentsFirst puts partitions and heirs behind the tables they belong to, and leaves the order alone otherwise.
func parentsFirst(ts []db.TableDef) {
	parents := map[string][]string{}
	for _, t := range ts {
		parents[tableKey(t)] = parentKeys(t)
	}
	depth := map[string]int{}
	var under func(key string) int
	under = func(key string) int {
		if n, ok := depth[key]; ok {
			return n
		}
		depth[key] = 0
		n := 0
		for _, p := range parents[key] {
			n = max(n, under(p)+1)
		}
		depth[key] = n
		return n
	}
	for key := range parents {
		under(key)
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
	for i := range d.to { // the same for a table that inherits, which has columns of its own besides
		t := &d.to[i]
		key := tableKey(*t)
		o := d.old[key]
		if o == nil || len(t.Partition.Inherits) == 0 || !sameList(parentKeys(*o), parentKeys(*t)) {
			continue
		}
		start, own := *o, *t
		start.Columns, start.Partition.Inherited = d.passedOn(o)
		if _, stays := d.left[key]; stays {
			own.Columns, own.Partition.Inherited = withOrig(start).Columns, start.Partition.Inherited
		} else {
			own.Columns = slices.Clone(t.Columns)
			for k := range own.Columns {
				c := &own.Columns[k]
				c.OrigName = ""
				if column(&start, c.Name) != nil {
					c.OrigName = c.Name
				}
			}
		}
		start.Offline = o.Offline || !reflect.DeepEqual(start.Columns, o.Columns)
		moved[key] = pair{start, own}
	}
	for key, m := range moved {
		if gone := filter(d.old[key].Columns, func(c db.Column) bool { return column(&m.o, c.Name) == nil }); len(gone) > 0 {
			takeAlong(&m.o, gone)
		}
		*d.old[key], *d.new[key] = m.o, m.t
	}
}

// takeAlong takes out of t what the server drops with the columns that are gone from it.
func takeAlong(t *db.TableDef, gone []db.Column) {
	on := func(names []string) bool {
		return has(gone, func(c db.Column) bool { return slices.Contains(names, c.Name) })
	}
	in := func(text string) bool {
		text = quotedRe.ReplaceAllString(text, "")
		return has(gone, func(c db.Column) bool {
			return regexp.MustCompile(`(?:^|\W)` + regexp.QuoteMeta(c.Name) + `(?:\W|$)`).MatchString(text)
		})
	}
	if on(keyColumns(t)) {
		dropKey(t)
	}
	t.Indexes = filter(t.Indexes, func(ix db.Index) bool {
		return !in(strings.Join(append(slices.Clone(ix.Columns), ix.Condition, ix.Options), ","))
	})
	t.ForeignKeys = filter(t.ForeignKeys, func(fk db.ForeignKey) bool { return !on(fk.Columns) })
}

// passedOn are the columns of o, which inherits, after the changes of the tables it inherits from, and those of them that it
// has only from there.
func (d *differ) passedOn(o *db.TableDef) (cols []db.Column, inherited []string) {
	cols, inherited = slices.Clone(o.Columns), slices.Clone(o.Partition.Inherited)
	held := func(name string) bool {
		return slices.ContainsFunc(parentKeys(*o), func(p string) bool { return d.new[p] != nil && column(d.new[p], name) != nil })
	}
	for _, p := range parentKeys(*o) {
		was, now := d.old[p], d.new[p]
		if was == nil || now == nil {
			continue
		}
		var next []db.Column
		for _, c := range cols {
			w, n := column(was, c.Name), column(now, c.Name)
			switch {
			case w != nil && n != nil:
				c = changed(c, *w, *n)
			case w != nil && !held(c.Name) && slices.Contains(inherited, c.Name):
				inherited = filter(inherited, func(name string) bool { return name != c.Name })
				continue
			}
			next = append(next, c)
		}
		cols = next
		for _, n := range now.Columns {
			if column(was, n.Name) == nil && !slices.ContainsFunc(cols, func(c db.Column) bool { return c.Name == n.Name }) {
				cols, inherited = append(cols, handedDown(n)), append(inherited, n.Name)
			}
		}
	}
	return cols, inherited
}

// handed are the columns of a new table that inherits, right after CREATE TABLE.
func (d *differ) handed(t *db.TableDef) []db.Column {
	out := slices.Clone(t.Columns)
	for i, c := range out {
		if !slices.Contains(t.Partition.Inherited, c.Name) {
			continue
		}
		for _, p := range parentKeys(*t) {
			if d.new[p] == nil {
				continue
			}
			if n := column(d.new[p], c.Name); n != nil {
				out[i] = handedDown(*n)
				out[i].PK, out[i].FK, out[i].Nullable = c.PK, c.FK, n.Nullable && !c.PK
				break
			}
		}
	}
	return out
}

// handedDown is a column of a table as one that is made to inherit from it gets it.
func handedDown(c db.Column) db.Column {
	c.PK, c.FK, c.OrigName, c.Props.Comment = false, nil, "", ""
	if filled(c) {
		c.Extra = ""
	}
	return c
}

// changed is the column c of a partition or an heir after its table changed that column from w to n.
func changed(c, w, n db.Column) db.Column {
	if w.Type != n.Type || w.Props.Collation != n.Props.Collation { // the server starts again with the storage of the type
		c.Type, c.Props.Collation = n.Type, n.Props.Collation
		c.Props.Storage, c.Props.TypeStorage, c.Props.Compression = n.Props.Storage, n.Props.TypeStorage, ""
	} else if w.Props.Storage != n.Props.Storage { // the compression is set for one table at a time
		c.Props.Storage = n.Props.Storage
	}
	if w.Nullable != n.Nullable {
		c.Nullable = n.Nullable
	}
	if w.Default != n.Default {
		c.Default, c.HasDef = n.Default, n.HasDef
	}
	if w.Extra != n.Extra && !filled(w) && !filled(n) {
		c.Extra = n.Extra
	}
	return c
}

func sameIndex(a, b db.Index) bool {
	how := func(s string) string { return strings.TrimSuffix(strings.ToLower(s), "btree") }
	return a.Unique == b.Unique && sameList(a.Columns, b.Columns) && a.Condition == b.Condition && a.Options == b.Options && a.Rule() == b.Rule() && how(a.Algorithm) == how(b.Algorithm)
}

// inherited are the columns of a partition after its table went from was to now; o is the partition before it, nil for a new one.
func (d *differ) inherited(was, now, o *db.TableDef) []db.Column {
	out := make([]db.Column, 0, len(now.Columns))
	for _, n := range now.Columns {
		c := n
		c.PK, c.FK, c.OrigName, c.Props.Comment = false, nil, "", ""
		if o != nil {
			w, oc := column(was, n.Name), column(o, n.Name)
			if w != nil && oc != nil {
				c = changed(*oc, *w, n)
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
		c.Props.Storage, c.Props.Compression, c.Props.Comment = tc.Props.Storage, tc.Props.Compression, tc.Props.Comment
		if !filled(*tc) {
			c.Extra = tc.Extra
		}
		if pc != nil && filled(*pc) {
			c.Extra = ""
		}
	}
	return out
}
