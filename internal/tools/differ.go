package tools

import (
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"

	"manydb/internal/db"
)

// PlanFunc is db.Session.PlanTable: the statements that turn old into new (old nil = create).
type PlanFunc func(old, new *db.TableDef) ([]db.Statement, error)

// differ plans one direction of a schema diff. The state on both sides is structure only; the one thing read from
// the server is what plan looks up for a table that is not Offline.
type differ struct {
	from, to   []db.TableDef // sorted by key; every to column that exists in from has its OrigName set
	old, new   map[string]*db.TableDef
	plan       PlanFunc
	dialect    string
	q          func(string) string
	down       bool // the reverse script: what it brings back is empty
	splitFKs   bool // foreign keys are statements of their own that can move to the front and the end
	fromTypes  map[string]bool
	left       map[string]bool // tables that stay as they are because their change cannot be planned (true) or is not wanted (false)
	alterPlans map[string][]db.Statement
	types      *enumPlan // nil when only tables are compared
	newSeqs    []Step    // sequences to make before everything that calls them, see planSequences
}

func newDiffer(from, to []db.TableDef, plan PlanFunc, dialect string, down bool, left map[string]bool) *differ {
	d := &differ{plan: plan, dialect: dialect, down: down, left: left, splitFKs: dialect == "postgres" || dialect == "mysql",
		old: map[string]*db.TableDef{}, new: map[string]*db.TableDef{}, fromTypes: map[string]bool{}, alterPlans: map[string][]db.Statement{},
		q: func(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }}
	if dl, ok := db.DialectFor(dialect); ok {
		d.q = dl.Quote
	}
	byKey := func(ts []db.TableDef) []db.TableDef {
		out := append([]db.TableDef(nil), ts...)
		sort.SliceStable(out, func(i, j int) bool { return tableKey(out[i]) < tableKey(out[j]) })
		return out
	}
	d.from, d.to = byKey(from), byKey(to)
	parentsFirst(d.to)
	for i := range d.from {
		d.from[i].Columns = slices.Clone(d.from[i].Columns) // planSequences writes into them
		d.old[tableKey(d.from[i])] = &d.from[i]
		for _, c := range d.from[i].Columns {
			d.fromTypes[parseType(respell(c.Type, d.from[i].Schema, "")).base] = true
		}
	}
	for i := range d.to {
		if o := d.old[tableKey(d.to[i])]; o != nil {
			d.to[i] = align(*o, d.to[i])
			d.to[i].Exact = true
		}
		d.to[i].Columns = slices.Clone(d.to[i].Columns)
		d.new[tableKey(d.to[i])] = &d.to[i]
	}
	d.followParents()
	return d
}

func (d *differ) refKey(owner string, fk db.ForeignKey) string {
	schema := fk.RefSchema
	if schema == "" {
		schema, _, _ = strings.Cut(owner, "\x00")
	}
	return schema + "\x00" + fk.RefTable
}

// steps plans the direction. drops holds the DROP TABLE statements; everything else is in keep, in this order:
// foreign keys that stand in the way, creates, alters, foreign keys that had to wait.
func (d *differ) steps() (keep, drops []Step, err error) {
	var early, creates, alters, late, gone []Step
	no := refusals{}
	fail := func(t db.TableDef, err error) ([]Step, []Step, error) {
		no[tableKey(t)] = err
		return nil, nil, no
	}

	seqs := d.planSequences(no)
	early, d.newSeqs = append(early, seqs.free...), seqs.make
	var added, doomed []db.TableDef
	for _, t := range d.to {
		if d.old[tableKey(t)] == nil {
			added = append(added, t)
		}
	}
	for _, t := range d.from {
		if d.new[tableKey(t)] == nil {
			doomed = append(doomed, t)
		}
	}
	added, doomed = depOrder(added), depOrder(doomed)
	for i, j := 0, len(doomed)-1; i < j; i, j = i+1, j-1 { // children before the tables they reference
		doomed[i], doomed[j] = doomed[j], doomed[i]
	}

	for i := range d.from { // the keys that are dropped first, and those that stay
		key := tableKey(d.from[i])
		for _, fk := range d.from[i].ForeignKeys {
			ref := d.refKey(key, fk)
			if ref == key || d.old[ref] == nil {
				continue
			}
			if d.touched(key, fk) {
				d.old[ref].KeysGone = append(d.old[ref].KeysGone, db.ObjRef{Schema: d.from[i].Schema, Name: d.from[i].Name, Args: fk.Name})
			} else {
				d.old[ref].KeyedBy = append(d.old[ref].KeyedBy, fk.RefColumns...)
			}
		}
	}
	for i := range d.to { // which tables change at all: a new key into one of them has to wait
		t := &d.to[i]
		if o := d.old[tableKey(*t)]; o != nil {
			if d.alterPlans[tableKey(*t)], err = d.plan(o, t); err != nil {
				fail(*t, err)
			} else if child := d.remadeUnder(t); child != "" {
				fail(*t, fmt.Errorf("the change needs the table made again, and table %q references it, whose rows could go with it: do it by hand with PRAGMA foreign_keys = OFF", child))
			} else if child := d.heldBy(t); child != "" {
				fail(*t, fmt.Errorf("DuckDB drops, renames and changes no column of a table that a foreign key of another one (%q) references; make a new table and copy the rows", child))
			} else if err = d.types.needs(d.alterPlans[tableKey(*t)]); err != nil {
				fail(*t, err)
			}
		}
		if d.old[tableKey(*t)] == nil && t.Partition.Parent != "" && t.Partition.ParentSchema == t.Schema {
			if p := d.new[parentKey(*t)]; p == nil || p.Partition.By == "" {
				fail(*t, fmt.Errorf("it is a partition of %q, which is not partitioned here", t.Partition.Parent))
			}
		}
		for _, p := range t.Partition.Inherits {
			if d.old[tableKey(*t)] == nil && p.Schema == t.Schema && d.new[p.Schema+"\x00"+p.Name] == nil {
				fail(*t, fmt.Errorf("it inherits from %q, which is not here", p.Name))
			}
		}
		for _, n := range needs(*t) {
			if at := d.old[tableKey(*t)]; at == nil && d.left[n] && d.old[n] == nil {
				_, name, _ := strings.Cut(n, "\x00")
				fail(*t, fmt.Errorf("it needs %q, which is not planned", name))
			}
		}
		if ref := d.keyLeftOut(t); ref != "" {
			fail(*t, fmt.Errorf("a foreign key needs the change of table %q, which is not planned", ref))
		}
	}
	if len(no) == 0 {
		d.logRefusals(no)
	}
	for _, t := range doomed { // DROP TABLE takes the partitions along without a word
		if t.Partition.Outside > 0 {
			fail(t, fmt.Errorf("it is only here, and dropping it would drop its %d partitions in other schemas too", t.Partition.Outside))
		}
		for _, p := range d.from {
			if p.Partition.Parent != "" && parentKey(p) == tableKey(t) && d.new[tableKey(p)] != nil {
				fail(t, fmt.Errorf("it is only here, and dropping it would drop its partition %q too, which stays", p.Name))
			}
			if len(p.Partition.Inherits) > 0 && slices.Contains(parentKeys(p), tableKey(t)) && d.new[tableKey(p)] != nil {
				fail(t, fmt.Errorf("it is only here, and table %q, which stays, inherits from it", p.Name))
			}
		}
	}
	if len(no) > 0 {
		return nil, nil, no
	}

	// tables on their way out: free the names a new object needs, and the keys that hold on to a changed column
	names := d.newNames(added)
	freed := func(c db.Check) bool { return !names["ck\x00"+c.Name] }
	for i := range doomed {
		t := doomed[i]
		rest := withOrig(t)
		rest.ForeignKeys = filter(t.ForeignKeys, func(fk db.ForeignKey) bool {
			return !d.splitFKs || !(names["fk\x00"+fk.Name] || d.touched(tableKey(t), fk))
		})
		rest.Indexes = filter(t.Indexes, func(ix db.Index) bool {
			return ix.Primary || d.dialect != "postgres" && d.dialect != "sqlite" || !names["ix\x00"+ix.Name]
		})
		rest.Checks, rest.Exact = filter(t.Checks, freed), true
		rest.Settings = without(t.Settings, names)
		if len(rest.ForeignKeys) == len(t.ForeignKeys) && len(rest.Indexes) == len(t.Indexes) && len(rest.Checks) == len(t.Checks) && rest.Settings == t.Settings {
			continue
		}
		sts, err := d.plan(&t, &rest)
		if err != nil {
			return fail(t, err)
		}
		early = append(early, plain(sts)...)
		doomed[i] = rest
	}

	for i := range d.to {
		t := &d.to[i]
		key := tableKey(*t)
		o := d.old[key]
		if o == nil {
			continue
		}
		sts := d.alterPlans[key]
		start, mid := *o, *t         // the state before and after the ALTERs proper
		if d.dialect == "postgres" { // the old ones hold on to columns, and a partition's own one stands in the way of its table's
			start.Checks = filter(o.Checks, func(c db.Check) bool { return slices.Contains(t.Checks, c) })
			mid.Checks = start.Checks
		}
		if d.splitFKs {
			first := func(fk db.ForeignKey) bool { return d.touched(key, fk) }
			start.ForeignKeys = filter(o.ForeignKeys, func(fk db.ForeignKey) bool { return !first(fk) })
			mid.ForeignKeys = filter(t.ForeignKeys, func(fk db.ForeignKey) bool {
				was := findFK(o.ForeignKeys, fk)
				if was != nil {
					return !first(*was)
				}
				ref := d.refKey(key, fk)
				return ref == key || len(d.alterPlans[ref]) == 0 && !d.logChanges(key)
			})
		}
		if len(start.ForeignKeys) != len(o.ForeignKeys) || len(mid.ForeignKeys) != len(t.ForeignKeys) || len(start.Checks) != len(o.Checks) || len(mid.Checks) != len(t.Checks) {
			bare := withOrig(start)
			bare.Exact = true
			a, err := d.plan(offline(*o), &bare)
			if err != nil {
				return fail(*t, err)
			}
			if sts, err = d.plan(&start, &mid); err != nil {
				return fail(*t, err)
			}
			full := withOrig(*t)
			full.Exact = true
			z, err := d.plan(offline(mid), &full)
			if err != nil {
				return fail(*t, err)
			}
			early, late = append(early, plain(a)...), append(late, d.mark(plain(z), d.keyMarks(o, t))...)
		}
		alters = append(alters, d.mark(plain(sts), append(d.alterMarks(o, t, sts), d.keyMarks(o, t)...))...)
	}

	done, wait := map[string]bool{}, map[string]bool{}
	for i := range added {
		t := added[i]
		key := tableKey(t)
		if t.Partition.Parent != "" { // made from its table, once that is as it should be; then what is its own
			sts, err := d.plan(nil, &t)
			if err != nil {
				return fail(t, err)
			}
			made := d.mark(plain(sts), d.createMarks(&t))
			start, own := t, withOrig(t)
			own.Exact = true
			if p := d.new[parentKey(t)]; p != nil {
				start.Columns = d.inherited(nil, p, nil)
				own.Columns = ownColumns(start.Columns, p, &t)
			}
			start.PrimaryKey, start.Indexes, start.ForeignKeys, start.Checks = nil, nil, nil, nil
			dropKey(&start)
			if sts, err = d.plan(offline(start), &own); err == nil {
				err = d.types.needs(sts)
			}
			if err != nil {
				return fail(t, err)
			}
			if wait[key] = d.old[parentKey(t)] != nil || wait[parentKey(t)]; wait[key] {
				late = append(late, made...)
			} else {
				creates = append(creates, made...)
			}
			late = append(late, plain(sts)...)
			continue
		}
		now := t
		if d.splitFKs {
			now.ForeignKeys = filter(t.ForeignKeys, func(fk db.ForeignKey) bool {
				ref := d.refKey(key, fk)
				if ref == key || done[ref] {
					return true
				}
				if d.old[ref] != nil {
					return len(d.alterPlans[ref]) == 0
				}
				return d.new[ref] == nil // outside the diff: nothing to wait for
			})
		}
		heir := len(t.Partition.Inherits) > 0
		if heir { // made when the tables it inherits from are as they should be
			wait[key] = slices.ContainsFunc(parentKeys(t), func(p string) bool { return len(d.alterPlans[p]) > 0 || wait[p] })
		} else if d.dialect == "duckdb" { // which changes no column of a table that another one references
			wait[key] = has(t.ForeignKeys, func(fk db.ForeignKey) bool { ref := d.refKey(key, fk); return len(d.alterPlans[ref]) > 0 || wait[ref] })
		}
		done[key] = !wait[key]
		sts, err := d.plan(nil, &now)
		if err == nil {
			err = d.types.needs(sts)
		}
		if err != nil {
			return fail(t, err)
		}
		made := d.mark(plain(sts), d.createMarks(&t))
		if wait[key] {
			late = append(late, made...)
		} else {
			creates = append(creates, made...)
		}
		if heir { // a default or NOT NULL of its own in a column that comes from them
			start, own := now, withOrig(now)
			own.Exact = true
			start.Columns = d.handed(&t)
			if sts, err = d.plan(offline(start), &own); err != nil {
				return fail(t, err)
			}
			late = append(late, plain(sts)...)
		}
		if len(now.ForeignKeys) != len(t.ForeignKeys) {
			full := withOrig(t)
			if sts, err = d.plan(offline(now), &full); err != nil {
				return fail(t, err)
			}
			late = append(late, plain(sts)...)
		}
	}

	late = append(append(late, seqs.own...), seqs.drop...)
	left := map[string]bool{}
	for _, t := range doomed {
		left[tableKey(t)] = true
	}
	for i := range doomed { // a table still referenced by one that is dropped after it (a cycle), or whose sequence that one's default calls: cut that first
		delete(left, tableKey(doomed[i]))
		for j := i + 1; d.splitFKs && j < len(doomed); j++ {
			rest := withOrig(doomed[j])
			cut := cutDefaults(&rest, &doomed[i])
			rest.ForeignKeys = filter(doomed[j].ForeignKeys, func(fk db.ForeignKey) bool {
				return d.refKey(tableKey(doomed[j]), fk) != tableKey(doomed[i])
			})
			if !cut && len(rest.ForeignKeys) == len(doomed[j].ForeignKeys) {
				continue
			}
			sts, err := d.plan(offline(doomed[j]), &rest)
			if err != nil {
				return fail(doomed[j], err)
			}
			gone = append(gone, plain(sts)...)
			doomed[j] = rest
		}
		name := d.q(doomed[i].Name)
		if doomed[i].Schema != "" {
			name = d.q(doomed[i].Schema) + "." + name
		}
		word := "TABLE"
		if sp := doomed[i].Spec; sp != nil && sp.Word != "" {
			word = sp.Word
		}
		gone = append(gone, Step{Statement: db.Statement{Text: "DROP " + word + " " + name}, Marks: d.dropMarks(&doomed[i], added)})
	}
	gone, keep = append(gone, seqs.gone...), d.phases(early, creates, alters, late)
	if d.types == nil {
		keep = append(d.newSeqs, keep...)
	}
	return keep, gone, nil
}

// keyLeftOut is the table that a new foreign key of t references, when the key it needs there is part of a change that is left
// out; "" for none.
func (d *differ) keyLeftOut(t *db.TableDef) string {
	for _, fk := range t.ForeignKeys {
		ref := d.refKey(tableKey(*t), fk)
		if !d.left[ref] || d.left[tableKey(*t)] {
			continue
		}
		if o := d.old[tableKey(*t)]; o != nil && findFK(o.ForeignKeys, fk) != nil {
			continue
		}
		r := d.new[ref]
		if r == nil || !sameSet(keyColumns(r), fk.RefColumns) && !has(r.Indexes, func(ix db.Index) bool { return ix.Unique && sameSet(ix.Columns, fk.RefColumns) }) {
			return fk.RefTable
		}
	}
	return ""
}

// remadeUnder is a table with rows that references t while the plan of t drops it and makes it again (SQLite), on either side of
// the diff; "" for none. The planner only sees the keys the server has now.
func (d *differ) remadeUnder(t *db.TableDef) string {
	if d.dialect != "sqlite" || !slices.ContainsFunc(d.alterPlans[tableKey(*t)], func(s db.Statement) bool { return strings.HasPrefix(s.Text, "DROP TABLE ") }) {
		return ""
	}
	for i, side := range [][]db.TableDef{d.from, d.to} {
		for _, c := range side {
			if i == 1 && d.old[tableKey(c)] == nil || strings.EqualFold(c.Name, t.Name) { // a new table is empty
				continue
			}
			if has(c.ForeignKeys, func(fk db.ForeignKey) bool { return strings.EqualFold(fk.RefTable, t.Name) }) {
				return c.Name
			}
		}
	}
	return ""
}

var duckHeld = regexp.MustCompile(`^ALTER TABLE .* (?:DROP COLUMN|RENAME COLUMN|ALTER COLUMN .* (?:TYPE .*|SET NOT NULL|DROP NOT NULL)$)`)

// heldBy is the table whose foreign key keeps DuckDB from the change of t; "" for none. The planner has looked at those that are on
// the server: this finds the ones that the up script makes, for the down script.
func (d *differ) heldBy(t *db.TableDef) string {
	if d.dialect != "duckdb" || !has(d.alterPlans[tableKey(*t)], func(s db.Statement) bool { return duckHeld.MatchString(s.Text) }) {
		return ""
	}
	for _, c := range d.from {
		if c.Name != t.Name && has(c.ForeignKeys, func(fk db.ForeignKey) bool { return d.refKey(tableKey(c), fk) == tableKey(*t) }) {
			return c.Name
		}
	}
	return ""
}

// newNames are the index and foreign key names the to side brings in, which a doomed table may still hold:
// PostgreSQL and SQLite index names are unique per schema, MySQL foreign key and CHECK names per database.
func (d *differ) newNames(added []db.TableDef) map[string]bool {
	out := map[string]bool{}
	note := func(t, o *db.TableDef) {
		for _, ix := range t.Indexes {
			if o == nil || !has(o.Indexes, func(x db.Index) bool { return x.Name == ix.Name }) {
				out["ix\x00"+ix.Name] = true
			}
		}
		if t.Settings != nil {
			for key := range t.Settings.Is {
				if strings.HasPrefix(key, statistics) && (o == nil || o.Settings == nil || o.Settings.Is[key] == "") {
					out[key] = true
				}
			}
		}
		for _, c := range t.Checks {
			if d.dialect == "mysql" && (o == nil || !has(o.Checks, func(x db.Check) bool { return x.Name == c.Name })) {
				out["ck\x00"+c.Name] = true
			}
		}
		for _, fk := range t.ForeignKeys {
			if d.dialect == "mysql" && (o == nil || !has(o.ForeignKeys, func(x db.ForeignKey) bool { return x.Name == fk.Name })) {
				out["fk\x00"+fk.Name] = true
			}
		}
	}
	for i := range added {
		note(&added[i], nil)
	}
	for i := range d.to {
		if o := d.old[tableKey(d.to[i])]; o != nil {
			note(&d.to[i], o)
		}
	}
	return out
}

// touched says whether an existing foreign key is in the way of the change: one of its columns, on either side,
// changes type or goes, or the key it points at is dropped.
func (d *differ) touched(owner string, fk db.ForeignKey) bool {
	if !d.splitFKs {
		return false
	}
	ref := d.refKey(owner, fk)
	return d.columnsChange(owner, fk.Columns) || d.columnsChange(ref, fk.RefColumns) || d.keyGoes(ref, fk.RefColumns) || d.logChanges(ref) && !d.keyStays(owner, fk) || d.logCircle(owner, fk)
}

func (d *differ) columnsChange(key string, cols []string) bool {
	o, t := d.old[key], d.new[key]
	if o == nil || t == nil {
		return false
	}
	for _, name := range cols {
		a, b := column(o, name), column(t, name)
		if a != nil && (b == nil || !strings.EqualFold(strings.TrimSpace(a.Type), strings.TrimSpace(b.Type)) || a.Props.Collation != b.Props.Collation) {
			return true
		}
	}
	return false
}

func (d *differ) keyGoes(key string, cols []string) bool {
	o, t := d.old[key], d.new[key]
	if o == nil || t == nil {
		return false
	}
	if sameSet(keyColumns(o), cols) && (!sameList(keyColumns(o), keyColumns(t)) || has(o.Indexes, func(ix db.Index) bool {
		return ix.Primary && has(t.Indexes, func(n db.Index) bool {
			return n.Primary && ix.Constraint != "" && n.Constraint != "" && (n.Options != ix.Options || n.Rule() != ix.Rule())
		})
	})) {
		return true
	}
	return has(o.Indexes, func(ix db.Index) bool {
		return !ix.Primary && len(ix.Columns) >= len(cols) && sameSet(ix.Columns[:len(cols)], cols) &&
			!has(t.Indexes, func(n db.Index) bool {
				return n.Name == ix.Name && n.Unique == ix.Unique && sameList(n.Columns, ix.Columns) && n.Rule() == ix.Rule()
			})
	})
}

// alignUnique are the indexes of t, where a UNIQUE constraint whose name the server made up on one side, which is another one in every
// schema, has the name of the one of o with the same columns. One of the same kind goes first: CLUSTERED against NONCLUSTERED is
// named (keySettings), as the foreign keys to it and the table's other clustered index stand in the way of making it again. A new one
// is made NONCLUSTERED when the table keeps its clustered index: SQL Server has room for one, and a primary key made anew takes it.
func alignUnique(o, t *db.TableDef) []db.Index {
	out := slices.Clone(t.Indexes)
	named := func(ixs []db.Index, name string) bool {
		return has(ixs, func(x db.Index) bool { return x.Name == name })
	}
	for _, anyKind := range []bool{false, true} {
		for i := range out {
			ix := &out[i]
			for _, ox := range o.Indexes {
				if ix.Constraint == "" || ox.Constraint == "" || ix.Primary || ox.Primary || !ix.AutoName && !ox.AutoName || named(o.Indexes, ix.Name) || named(out, ox.Name) {
					continue
				}
				is := *ix
				if anyKind && kindOf(ox) != "" && kindOf(is) != "" {
					is.Algorithm = ox.Algorithm
				}
				if sameIndex(ox, is) {
					ix.Name = ox.Name
				}
			}
		}
	}
	stays := func(x db.Index, in []db.Index) bool {
		return has(in, func(y db.Index) bool { y.Algorithm = x.Algorithm; return x.Name == y.Name && sameIndex(x, y) })
	}
	pk := keyColumns(t)
	moves := !sameList(keyColumns(o), pk)
	full := len(pk) > 0 && moves && !has(t.Indexes, func(x db.Index) bool { return x.Primary && x.Algorithm == "nonclustered" }) || has(o.Indexes, func(x db.Index) bool {
		return x.Algorithm == "clustered" && (x.Primary && len(pk) > 0 && !moves || !x.Primary && stays(x, out))
	})
	for i, ix := range out {
		if full && kindOf(ix) == "CLUSTERED" && !stays(ix, o.Indexes) {
			out[i].Constraint = "UNIQUE NONCLUSTERED"
		}
	}
	return out
}

// kindOf is CLUSTERED or NONCLUSTERED for a UNIQUE constraint of SQL Server, "" for everything else.
func kindOf(ix db.Index) string {
	if kind, ok := strings.CutPrefix(ix.Constraint, "UNIQUE "); ok && (kind == "CLUSTERED" || kind == "NONCLUSTERED") {
		return kind
	}
	return ""
}

// align prepares the to side of a table that exists on both: columns are matched by name (the planners keep a column
// only when OrigName names it), and text that differs only in how the schema is spelled takes from's spelling.
func align(o, t db.TableDef) db.TableDef {
	same := func(a, b string) bool { return a != b && respell(a, o.Schema, "") == respell(b, o.Schema, "") }
	t.Columns = append([]db.Column(nil), t.Columns...)
	for i := range t.Columns {
		c := &t.Columns[i]
		c.OrigName = ""
		oc := column(&o, c.Name)
		if oc == nil {
			continue
		}
		c.OrigName = c.Name
		if same(oc.Type, c.Type) || (oc.Props.Type == "") != (c.Props.Type == "") && sameType(oc.Type, c.Type) { // the second: PostgreSQL against CockroachDB
			c.Type = oc.Type
		}
		if same(oc.Default, c.Default) || (oc.Props.Type == "") != (c.Props.Type == "") && sameExpr(respell(oc.Default, o.Schema, ""), respell(c.Default, o.Schema, "")) {
			c.Default = oc.Default
		}
		if (oc.Props.Type == "") != (c.Props.Type == "") { // PostgreSQL has no NOT VISIBLE to compare with that of CockroachDB
			extra, _ := c.Own()
			if _, hidden := oc.Own(); hidden {
				extra = strings.TrimSpace(extra + " " + db.NotVisible)
			}
			c.Extra = extra
		}
		if same(oc.Extra, c.Extra) {
			c.Extra = oc.Extra
		}
		if same(oc.Props.Collation, c.Props.Collation) {
			c.Props.Collation = oc.Props.Collation
		}
		if oc.Props.TypeStorage == "" || c.Props.TypeStorage == "" { // not read on one side: CockroachDB and PostgreSQL
			coll := c.Props.Collation
			c.Props = oc.Props
			c.Props.Collation = coll
		}
	}
	if same(o.Partition.By, t.Partition.By) {
		t.Partition.By = o.Partition.By
	}
	if same(o.Partition.Bound, t.Partition.Bound) {
		t.Partition.Bound = o.Partition.Bound
	}
	t.Settings = alignSettings(o.Settings, t.Settings)
	t.Checks = alignChecks(o.Checks, t.Checks, same)
	t.ForeignKeys = alignForeignKeys(o.ForeignKeys, t.ForeignKeys)
	t.Indexes = alignUnique(&o, &t)
	for i := range t.Indexes {
		ix := &t.Indexes[i]
		for _, ox := range o.Indexes {
			if ox.Name != ix.Name {
				continue
			}
			if same(ox.Condition, ix.Condition) {
				ix.Condition = ox.Condition
			}
			if same(ox.Constraint, ix.Constraint) {
				ix.Constraint = ox.Constraint
			}
			if len(ox.Columns) == len(ix.Columns) {
				ix.Columns = append([]string(nil), ix.Columns...)
				for k := range ix.Columns {
					if same(ox.Columns[k], ix.Columns[k]) {
						ix.Columns[k] = ox.Columns[k]
					}
				}
			}
			if ix.Rule() == "" && sameIndex(ox, *ix) { // whether a constraint stands before a unique index is not compared: it stays as it is
				ix.Constraint = ox.Constraint
			}
		}
	}
	return t
}

var crdbAlias = map[string]string{"string": "text", "bytes": "bytea", "varbit": "bit varying", "timestamp": "timestamp without time zone", "time": "time without time zone", "timetz": "time with time zone"}

// sameType: a and b are one type under a PostgreSQL and a CockroachDB name.
func sameType(a, b string) bool {
	canon := func(s string) colType {
		t := parseType(s)
		if n, ok := crdbAlias[t.base]; ok {
			t.base = n
		}
		if t.base == "text" && len(t.args) > 0 {
			t.base = "character varying"
		}
		if (t.base == "bit" || t.base == "character") && len(t.args) == 0 {
			t.args = []int{1}
		}
		return t
	}
	return reflect.DeepEqual(canon(a), canon(b))
}

// sameExpr: a and b are one expression as PostgreSQL and CockroachDB print it, which differ in the brackets that change nothing and in the
// white space: (a * 2) and a * 2, (now())::date and now()::date.
func sameExpr(a, b string) bool {
	x, okA := lexSQL(a, false)
	y, okB := lexSQL(b, false)
	return okA && okB && len(x) > 0 && slices.EqualFunc(bareExpr(x), bareExpr(y), func(x, y sqlTok) bool { return x.kind == y.kind && x.text == y.text })
}

// bareExpr is ts without the brackets around a whole operand, argument or part of a CASE, and without those around a value, a call or a
// cast of one, which no operator beside them can take apart. All others stay, as they can say what is computed first.
func bareExpr(ts []sqlTok) []sqlTok {
	word := func(t sqlTok, words ...string) bool { return slices.ContainsFunc(words, t.is) }
	var out []sqlTok
	for i := 0; i < len(ts); i++ {
		if !ts[i].op("(") {
			out = append(out, ts[i])
			continue
		}
		end, depth := i, 0
		for ; end < len(ts); end++ {
			if ts[end].op("(") {
				depth++
			} else if ts[end].op(")") {
				if depth--; depth == 0 {
					break
				}
			}
		}
		if end == len(ts) { // not closed: not understood
			return append(out, ts[i:]...)
		}
		in := bareExpr(ts[i+1 : end])
		starts := i == 0 || ts[i-1].op("(") || ts[i-1].op("[") || ts[i-1].op(",") || word(ts[i-1], "case", "when", "then", "else")
		ends := end == len(ts)-1 || ts[end+1].op(")") || ts[end+1].op("]") || ts[end+1].op(",") || word(ts[end+1], "when", "then", "else", "end")
		row := len(in) == 0 || len(splitTop(in, func(t sqlTok) bool { return t.op(",") })) > 1
		operand := starts || ts[i-1].kind == 'o' && !ts[i-1].op(")") && !ts[i-1].op("]") // else the brackets of a call
		if !row && (starts && ends || operand && (end == len(ts)-1 || !ts[end+1].op("[") && !ts[end+1].op(".")) && bareValue(in)) {
			out = append(out, in...)
		} else {
			out = append(append(append(out, ts[i]), in...), ts[end])
		}
		i = end
	}
	return out
}

// bareValue: ts is a constant, a name, a call or something in brackets, with any number of casts after it.
func bareValue(ts []sqlTok) bool {
	i := 0
	is := func(s string) bool { return i < len(ts) && ts[i].op(s) }
	name := func() bool {
		for i < len(ts) && ts[i].isName() {
			if i++; !is(".") {
				return true
			}
			i++
		}
		return false
	}
	group := func() { // brackets and what is in them
		for depth := 0; is("(") || depth > 0 && i < len(ts); i++ {
			if ts[i].op("(") {
				depth++
			} else if ts[i].op(")") {
				if depth--; depth == 0 {
					i++
					return
				}
			}
		}
	}
	if len(ts) > 0 && (ts[0].kind == 's' || ts[0].kind == 'n') {
		i++
	} else if !is("(") && !name() {
		return false
	}
	group()
	for is("::") {
		if i++; !name() {
			return false
		}
		for group(); i < len(ts) && slices.ContainsFunc([]string{"precision", "varying", "with", "without", "time", "zone"}, ts[i].is); group() {
			i++
		}
		for is("[") && i+1 < len(ts) && ts[i+1].op("]") {
			i += 2
		}
	}
	return i == len(ts)
}

// alignChecks gives a CHECK that says what one of o says that one's spelling, and its name too: names that the server made up are
// others in every schema. A name that t has for another rule stays with it.
func alignChecks(o, t []db.Check, same func(a, b string) bool) []db.Check {
	out, used := slices.Clone(t), map[string]bool{}
	eq := func(a, b string) bool { return a == b || same(a, b) || checkText(a) == checkText(b) }
	done := make([]bool, len(out))
	for _, byName := range []bool{true, false} {
		for i, c := range out {
			for _, x := range o {
				if done[i] || used[x.Name] || !eq(x.Def, c.Def) || byName != (x.Name == c.Name) || !byName && has(t, func(y db.Check) bool { return y.Name == x.Name }) {
					continue
				}
				out[i], done[i], used[x.Name] = x, true, true
			}
		}
	}
	return out
}

// alignForeignKeys gives a foreign key of t the name of the one of o that says the same, when the server made up one of the two names:
// it is another one in every schema.
func alignForeignKeys(o, t []db.ForeignKey) []db.ForeignKey {
	out := slices.Clone(t)
	named := func(fks []db.ForeignKey, name string) bool {
		return has(fks, func(x db.ForeignKey) bool { return x.Name == name })
	}
	for i := range out {
		for _, x := range o {
			if fk := &out[i]; (x.AutoName || fk.AutoName) && !named(o, fk.Name) && !named(out, x.Name) && sameFK(x, *fk) {
				fk.Name = x.Name
			}
		}
	}
	return out
}

var charsetRe = regexp.MustCompile(`(^|[^\w'])_(?:utf8mb4|utf8mb3|latin1|ascii|binary)'`)

// checkText is a CHECK in one spelling for MySQL and MariaDB, which differ in the outer brackets and in what they write before a text.
func checkText(def string) string {
	s, ok := strings.CutPrefix(strings.TrimSpace(def), "CHECK ")
	if !ok || !strings.Contains(s, "`") {
		return def
	}
	s = charsetRe.ReplaceAllString(s, "${1}'")
	for ts, ok := lexSQL(s, true); ok; ts, ok = lexSQL(s, true) {
		in := unparen(ts)
		if len(in) == len(ts) || len(in) == 0 {
			break
		}
		s = s[in[0].from:in[len(in)-1].to]
	}
	return s
}

// respellDef is respell on every type, default and expression of a table.
func respellDef(t db.TableDef, to string) ([]db.Column, []db.Index) {
	cols, ixs := append([]db.Column(nil), t.Columns...), append([]db.Index(nil), t.Indexes...)
	for i := range cols {
		c := &cols[i]
		c.Type, c.Default, c.Extra = respell(c.Type, t.Schema, to), respell(c.Default, t.Schema, to), respell(c.Extra, t.Schema, to)
		c.Props.Collation = respell(c.Props.Collation, t.Schema, to)
	}
	for i := range ixs {
		ixs[i].Condition, ixs[i].Constraint = respell(ixs[i].Condition, t.Schema, to), respell(ixs[i].Constraint, t.Schema, to)
		ixs[i].Columns = append([]string(nil), ixs[i].Columns...)
		for k, c := range ixs[i].Columns {
			ixs[i].Columns[k] = respell(c, t.Schema, to)
		}
	}
	return cols, ixs
}

var (
	quotedRe = regexp.MustCompile(`'(?:[^']|'')*'(?:::regclass)?`)
	bareRe   = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)
)

// respell rewrites "schema." prefixes in a type or expression to another schema ("" = no prefix). String literals
// are left alone, except the object name of a '…'::regclass (a serial's nextval).
func respell(s, from, to string) string {
	if from == "" || !strings.Contains(s, from) {
		return s
	}
	quoted := `"` + strings.ReplaceAll(from, `"`, `""`) + `"`
	re := regexp.MustCompile(`(^|[^\w".$])(?:` + regexp.QuoteMeta(quoted) + `|` + regexp.QuoteMeta(from) + `)\.`)
	if to != "" {
		if !bareRe.MatchString(to) {
			to = `"` + strings.ReplaceAll(to, `"`, `""`) + `"`
		}
		to += "."
	}
	fix := func(x string) string { return re.ReplaceAllString(x, "${1}"+strings.ReplaceAll(to, "$", "$$")) }
	var out strings.Builder
	at := 0
	for _, m := range quotedRe.FindAllStringIndex(s, -1) {
		out.WriteString(fix(s[at:m[0]]))
		if lit := s[m[0]:m[1]]; strings.HasSuffix(lit, "::regclass") {
			out.WriteString("'" + fix(lit[1:]))
		} else {
			out.WriteString(lit)
		}
		at = m[1]
	}
	return out.String() + fix(s[at:])
}

func plain(sts []db.Statement) []Step {
	out := make([]Step, len(sts))
	for i, s := range sts {
		out[i].Statement = s
	}
	return out
}

func statements(steps []Step) []db.Statement {
	var out []db.Statement
	for _, s := range steps {
		out = append(out, s.Statement)
	}
	return out
}

// withOrig is t as a target that keeps every column.
func withOrig(t db.TableDef) db.TableDef {
	t.Columns = append([]db.Column(nil), t.Columns...)
	for i := range t.Columns {
		t.Columns[i].OrigName = t.Columns[i].Name
	}
	return t
}

func offline(t db.TableDef) *db.TableDef { t.Offline = true; return &t }

func filter[T any](xs []T, keep func(T) bool) []T {
	var out []T
	for _, x := range xs {
		if keep(x) {
			out = append(out, x)
		}
	}
	return out
}

func has[T any](xs []T, ok func(T) bool) bool { return len(filter(xs, ok)) > 0 }

func column(t *db.TableDef, name string) *db.Column {
	for i := range t.Columns {
		if t.Columns[i].Name == name {
			return &t.Columns[i]
		}
	}
	return nil
}

func keyColumns(t *db.TableDef) []string {
	if len(t.PrimaryKey) > 0 {
		return t.PrimaryKey
	}
	var out []string
	for _, c := range t.Columns {
		if c.PK {
			out = append(out, c.Name)
		}
	}
	return out
}

func sameList(a, b []string) bool { return strings.Join(a, "\x00") == strings.Join(b, "\x00") }

func sameSet(a, b []string) bool {
	a, b = append([]string(nil), a...), append([]string(nil), b...)
	sort.Strings(a)
	sort.Strings(b)
	return len(a) > 0 && sameList(a, b)
}

// findFK is the key of the same name that says the same thing, or nil.
func findFK(fks []db.ForeignKey, fk db.ForeignKey) *db.ForeignKey {
	for i, x := range fks {
		if x.Name != "" && x.Name == fk.Name && sameFK(x, fk) {
			return &fks[i]
		}
	}
	return nil
}

// sameFK: a and b say the same thing, whatever their names are.
func sameFK(a, b db.ForeignKey) bool {
	act := func(s string) string {
		if s = strings.ToUpper(strings.TrimSpace(s)); s == "" {
			return "NO ACTION"
		}
		return s
	}
	return a.RefTable == b.RefTable && a.RefSchema == b.RefSchema && sameList(a.Columns, b.Columns) && sameList(a.RefColumns, b.RefColumns) &&
		act(a.OnDelete) == act(b.OnDelete) && act(a.OnUpdate) == act(b.OnUpdate)
}
