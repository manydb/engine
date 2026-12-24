// Package tools holds the pure data tools behind the Tools menu: schema diff, data diff, bulk update and
// fake data. They work on db types only; the UIs run the statements they return through Apply.
package tools

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"

	"manydb/internal/db"
)

func tableKey(t db.TableDef) string { return t.Schema + "\x00" + t.Name }

// SchemaDiff returns the statements that turn from into to: tables only in to are created through
// plan(nil, t), tables in both go through plan(old, new), tables only in from are dropped. Statements
// come out creates, then alters, then drops. Creates follow foreign-key dependencies (a referenced table
// first), drops run the other way (a referencing table first); ties and cycles fall back to name order.
// dialect (db.Capabilities.Dialect) spells the identifiers of the DROP TABLE text (default: ANSI double quotes);
// on PostgreSQL and MySQL foreign keys that would stand in the way of a change are dropped first and added last.
// With a NotPlanned error the statements are right, but not all there is to do.
func SchemaDiff(from, to []db.TableDef, plan PlanFunc, dialect ...string) ([]db.Statement, error) {
	keep, drops, err := SchemaDiffParts(from, to, plan, dialect...)
	return append(keep, drops...), err
}

// Rebase moves the TO tables of a schema diff into the FROM schema, where the statements run: each table, and
// each foreign key that referenced the table's own (TO) schema, now names FROM, so a created table references
// FROM's tables; types, defaults and index expressions that name the TO schema follow. Keys into a third schema are left alone.
func Rebase(to []db.TableDef, from string) {
	for i := range to {
		fks := append([]db.ForeignKey(nil), to[i].ForeignKeys...)
		for k := range fks {
			if fks[k].RefSchema == to[i].Schema {
				fks[k].RefSchema = from
			}
		}
		if p := &to[i].Partition; p.Parent != "" && p.ParentSchema == to[i].Schema {
			p.ParentSchema = from
		}
		if p := &to[i].Partition; len(p.Inherits) > 0 {
			p.Inherits = slices.Clone(p.Inherits)
			for k := range p.Inherits {
				if p.Inherits[k].Schema == to[i].Schema {
					p.Inherits[k].Schema = from
				}
			}
		}
		if to[i].Schema != "" && to[i].Schema != from {
			to[i].Partition.By, to[i].Partition.Bound = respell(to[i].Partition.By, to[i].Schema, from), respell(to[i].Partition.Bound, to[i].Schema, from)
			to[i].Columns, to[i].Indexes = respellDef(to[i], from)
			to[i].Checks = slices.Clone(to[i].Checks)
			for k, c := range to[i].Checks {
				to[i].Checks[k].Def = respell(c.Def, to[i].Schema, from)
			}
			if set := to[i].Settings; set != nil {
				is := maps.Clone(set.Is)
				for k, v := range is {
					if strings.HasPrefix(k, "POLICY ") || strings.HasPrefix(k, statistics) {
						is[k] = respell(v, to[i].Schema, from)
					}
				}
				to[i].Settings = &db.TableSettings{Engine: set.Engine, Is: is}
			}
		}
		to[i].Schema, to[i].ForeignKeys = from, fks
	}
}

// SchemaDiffParts is SchemaDiff with the DROP TABLE statements kept apart, so a caller can make them opt-in.
func SchemaDiffParts(from, to []db.TableDef, plan PlanFunc, dialect ...string) (keep, drops []db.Statement, err error) {
	name := strings.Join(dialect, "")
	to = ownSequences(from, to, nil, name)
	from, to, copied := copies(from, to, name)
	out, err := leaveOut(from, to, name, false, nil, func(to []db.TableDef, left map[string]bool) error {
		d := newDiffer(from, to, plan, name, false, left)
		k, g, err := d.steps()
		keep, drops = statements(k), statements(g)
		return err
	})
	if out = out.withCopies(copied, keep); err == nil && len(out) > 0 {
		if err = out; len(keep)+len(drops) == 0 {
			err = out.Alone()
		}
	}
	return keep, drops, err
}

// needs are the tables that a definition of ClickHouse names: a dictionary's source, the dictionary of a default.
func needs(t db.TableDef) (out []string) {
	if t.Spec != nil {
		for _, n := range t.Spec.Needs {
			out = append(out, t.Schema+"\x00"+n)
		}
	}
	return out
}

// depOrder sorts tables so that each comes after the tables it references, or whose sequences it calls (within the set). Tables
// that do not depend on each other, and members of a cycle, stay in name order.
func depOrder(ts []db.TableDef) []db.TableDef {
	sorted := append([]db.TableDef(nil), ts...)
	sort.Slice(sorted, func(i, j int) bool { return tableKey(sorted[i]) < tableKey(sorted[j]) })
	byKey := map[string]int{}
	for i, t := range sorted {
		byKey[tableKey(t)] = i
	}
	owner := map[string]int{} // a sequence that belongs to a column -> its table
	for i, t := range sorted {
		for _, c := range t.Columns {
			if name := sequenceOf(c); name != "" {
				owner[t.Schema+"\x00"+name] = i
			}
		}
	}
	deps := make([][]int, len(sorted))
	for i, t := range sorted {
		for _, p := range parentKeys(t) {
			if j, ok := byKey[p]; ok {
				deps[i] = append(deps[i], j)
			}
		}
		for _, n := range needs(t) {
			if j, ok := byKey[n]; ok && j != i {
				deps[i] = append(deps[i], j)
			}
		}
		for _, c := range t.Columns {
			for _, m := range nextvalRe.FindAllStringSubmatch(c.Default, -1) { // of another table's sequence
				schema, name := db.ParseObject("postgres", strings.ReplaceAll(m[1], "''", "'"))
				if j, ok := owner[cmp.Or(schema, t.Schema)+"\x00"+name]; ok && j != i {
					deps[i] = append(deps[i], j)
				}
			}
		}
		for _, fk := range t.ForeignKeys {
			schema := fk.RefSchema
			if schema == "" {
				schema = t.Schema
			}
			if j, ok := byKey[schema+"\x00"+fk.RefTable]; ok && j != i {
				deps[i] = append(deps[i], j)
			}
		}
	}
	var out []db.TableDef
	state := make([]int, len(sorted)) // 0 new, 1 on the stack (a cycle: skip the edge), 2 done
	var visit func(int)
	visit = func(i int) {
		if state[i] != 0 {
			return
		}
		state[i] = 1
		for _, d := range deps[i] {
			visit(d)
		}
		state[i] = 2
		out = append(out, sorted[i])
	}
	for i := range sorted {
		visit(i)
	}
	return out
}

// DataDiff compares two result sets with the same columns and returns the changes that turn from into to:
// deletes, then inserts and updates (Set holds only the changed columns), keyed by the pk columns (every column
// when pk is empty or names an unknown column). The ObjRef is left for the caller.
func DataDiff(from, to *db.Result, pk []string) []db.Change {
	out, _, _ := dataDiff(from, to, pk, &Unseen{})
	return out
}

// DataDiffChecked is DataDiff that fails when two rows of a side share a key (identical rows when keyless),
// because they would collapse into one and their changes would be missed. cols are the columns of the table the
// changes are written to: what its server computes is not written. No changes means that the tables are the same only when
// left has nothing to say.
func DataDiffChecked(from, to *db.Result, pk []string, dialect string, cols []db.Column) (_ []db.Change, left Unseen, err error) {
	if db.DocumentJSON(dialect) && len(from.Docs) == len(from.Rows) && len(to.Docs) == len(to.Rows) {
		out, err := docDiff(from, to, pk, dialect, cols, &left)
		return out, left, err
	}
	diff := dataDiff
	if dialect == "cql" {
		diff = func(from, to *db.Result, pk []string, left *Unseen) ([]db.Change, bool, error) {
			return cqlDiff(from, to, pk, cols, left)
		}
	}
	out, dup, err := diff(from, to, pk, &left)
	if err == nil && dup {
		err = errDuplicate
	}
	if err != nil {
		return nil, left, err
	}
	return writable(out, dialect, cols), left, nil
}

var errDuplicate = errors.New("duplicate rows share a key, so they cannot be compared; choose a unique key")

// writable drops what the server refuses to be told: generated columns and SQL Server's rowversion everywhere, and
// always-identity columns in an update; an insert keeps those (Change.KeepIdentity). An update left empty goes.
func writable(changes []db.Change, dialect string, cols []db.Column) []db.Change {
	computed, identity, auto := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, c := range cols {
		auto[c.Name] = c.AutoIncrement()
		computed[c.Name] = c.Generated() || dialect == "mssql" && (strings.EqualFold(c.Type, "timestamp") || strings.EqualFold(c.Type, "rowversion"))
		identity[c.Name] = c.AlwaysIdentity()
	}
	out := changes[:0]
	for _, c := range changes {
		var set []db.KeyVal
		for _, kv := range c.Set {
			if computed[kv.Col] || identity[kv.Col] && c.Kind == db.Update {
				continue
			}
			c.KeepIdentity = c.KeepIdentity || identity[kv.Col] || auto[kv.Col]
			set = append(set, kv)
		}
		if c.Set = set; c.Kind != db.Update || len(set) > 0 {
			out = append(out, c)
		}
	}
	return out
}

// cellText is what a data diff compares of a cell.
func cellText(v any) string {
	if v == nil {
		return "\x00nil"
	}
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	return fmt.Sprint(v)
}

func dataDiff(from, to *db.Result, pk []string, left *Unseen) (_ []db.Change, dup bool, err error) {
	idx := func(r *db.Result) map[string]int {
		m := map[string]int{}
		for i, c := range r.Columns {
			m[c.Name] = i
		}
		return m
	}
	fi, ti := idx(from), idx(to)
	keyCols := pk
	for _, c := range pk {
		if _, ok := ti[c]; !ok {
			keyCols = nil
		}
		if _, ok := fi[c]; !ok {
			keyCols = nil
		}
	}
	if len(keyCols) == 0 {
		keyCols = nil
		for _, c := range to.Columns {
			keyCols = append(keyCols, c.Name)
		}
	}
	str := cellText
	keyOf := func(row []any, ix map[string]int) string {
		var parts []string
		for _, c := range keyCols {
			if i, ok := ix[c]; ok && i < len(row) {
				parts = append(parts, str(row[i]))
			}
		}
		return strings.Join(parts, "\x01")
	}
	keyVals := func(row []any, ix map[string]int) []db.KeyVal {
		var kv []db.KeyVal
		for _, c := range keyCols {
			if i, ok := ix[c]; ok && i < len(row) {
				kv = append(kv, db.KeyVal{Col: c, Val: row[i]})
			}
		}
		return kv
	}
	for _, side := range []*db.Result{from, to} {
		for i, c := range side.Columns {
			if !slices.Contains(keyCols, c.Name) {
				continue
			}
			for _, r := range side.Rows {
				if i < len(r) && maskedIn(c.Name, r[i]) != nil {
					return nil, false, errMaskedKey(c.Name)
				}
			}
		}
	}
	// what is masked in cell i of a row of to; a Redis hash has the name of the value in the cell before it
	masked := func(r []any, i int) []string {
		m := maskedIn(to.Columns[i].Name, r[i])
		if f, ok := ti["field"]; ok && m != nil && len(to.Columns) == 2 && to.Columns[i].Name == "value" {
			return maskedIn(str(r[f]), r[i])
		}
		return m
	}
	old := map[string][]any{}
	for _, r := range from.Rows {
		k := keyOf(r, fi)
		if _, ok := old[k]; ok {
			dup = true
		}
		old[k] = r
	}
	wasOf := func(r []any) []db.KeyVal {
		kv := make([]db.KeyVal, len(from.Columns))
		for i, c := range from.Columns {
			kv[i] = db.KeyVal{Col: c.Name, Val: r[i]}
		}
		return kv
	}
	var out []db.Change
	seen := map[string]bool{}
	for _, r := range to.Rows {
		seen[keyOf(r, ti)] = true
	}
	for _, r := range from.Rows { // deletes go first: a new row may take over a unique value of a deleted one
		if !seen[keyOf(r, fi)] {
			out = append(out, db.Change{Kind: db.Delete, Key: keyVals(r, fi), Was: wasOf(r)})
		}
	}
	clear(seen)
	for _, r := range to.Rows {
		k := keyOf(r, ti)
		dup = dup || seen[k]
		seen[k] = true
		o, ok := old[k]
		if !ok {
			c, hidden := db.Change{Kind: db.Insert}, false
			for i, col := range to.Columns {
				if m := masked(r, i); m != nil {
					hidden = true
					left.add(&left.Columns, m...)
				}
				c.Set = append(c.Set, db.KeyVal{Col: col.Name, Val: r[i]})
			}
			if hidden {
				left.Rows++
			} else {
				out = append(out, c)
			}
			continue
		}
		var set []db.KeyVal
		for i, col := range to.Columns {
			j, ok := fi[col.Name]
			if m := masked(r, i); m != nil && ok {
				left.add(&left.Columns, m...)
				if str(o[j]) != str(r[i]) {
					left.add(&left.Differ, m...)
				}
				continue
			}
			if ok && str(o[j]) != str(r[i]) {
				set = append(set, db.KeyVal{Col: col.Name, Val: r[i]})
			}
		}
		if len(set) > 0 {
			out = append(out, db.Change{Kind: db.Update, Key: keyVals(o, fi), Set: set, Was: wasOf(o)})
		}
	}
	return left.settle(out), dup, nil
}

// BulkUpdate renders UPDATE ref SET ... WHERE <filters> for a SQL dialect name (postgres, mysql, ...).
func BulkUpdate(ref db.ObjRef, filters db.FilterSet, set []db.KeyVal, dialect string, cols []db.Column) (db.Statement, error) {
	d, ok := db.DialectFor(dialect)
	if !ok {
		return db.Statement{}, fmt.Errorf("bulk update: %q is not a SQL dialect", dialect)
	}
	return db.BulkUpdate(d.WithColumns(cols), ref, filters, set, nil)
}
