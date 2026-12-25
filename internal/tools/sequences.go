package tools

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"manydb/internal/db"
)

var nextvalRe = regexp.MustCompile(`nextval\('((?:[^']|'')+)'::regclass\)`)

// sequenceOf is the name of the sequence, without its schema, that fills a serial column; "" for any other column.
func sequenceOf(c db.Column) string {
	if x, _ := c.Own(); x != "serial" {
		return ""
	}
	if m := nextvalRe.FindStringSubmatch(c.Default); m != nil {
		_, name := calledSeq(m)
		return name
	}
	return ""
}

// calledSeq is the schema, "" when the default does not say it, and the name in a match of nextvalRe.
func calledSeq(m []string) (schema, name string) {
	return db.ParseObject("postgres", strings.ReplaceAll(m[1], "''", "'"))
}

// ownedBy are the sequences that belong to a column of t, without that of an identity.
func ownedBy(t *db.TableDef, col string) (out []string) {
	for _, q := range t.Sequences {
		if q.Column == col && !q.Identity {
			out = append(out, q.Name)
		}
	}
	return out
}

// onlySeq is the sequence that fills a serial column, or the one that belongs to c besides; "" for none and for several.
func onlySeq(t *db.TableDef, c db.Column) string {
	if name := sequenceOf(c); name != "" {
		return name
	}
	if own := ownedBy(t, c.Name); len(own) == 1 {
		return own[0]
	}
	return ""
}

// ownSequences gives the sequences that belong to a column of to the names they have, or get, in from: a serial column's sequence
// keeps its name when the table is renamed, so the name says nothing about the structure. Every default that uses one of them,
// a partition's too, follows. free are the sequences of from and to that no column owns. A new sequence that does not make its
// column a serial one keeps its name.
func ownSequences(from, to []db.TableDef, free []string, dialect string) []db.TableDef {
	if dialect != "postgres" {
		return to
	}
	taken := map[string]bool{}
	for _, name := range free {
		taken[name] = true
	}
	spelled := map[string]string{} // the calls that from has, by sequence, as the server writes them
	for _, t := range from {
		taken[t.Name] = true
		for _, ix := range t.Indexes {
			taken[ix.Name] = true
		}
		for _, c := range t.Columns {
			taken[sequenceOf(c)] = true
			for _, m := range nextvalRe.FindAllStringSubmatch(c.Default, -1) {
				if schema, name := calledSeq(m); schema == "" || schema == t.Schema {
					spelled[name] = m[0]
				}
			}
		}
		i := slices.IndexFunc(to, func(n db.TableDef) bool { return tableKey(n) == tableKey(t) })
		for _, q := range t.Sequences {
			if q.Identity && i >= 0 { // it goes, with its name, before the column gets another sequence
				if c := column(&to[i], q.Column); c != nil && sequenceOf(*c) != "" {
					continue
				}
			}
			taken[q.Name] = true
		}
	}
	for _, t := range to {
		for _, q := range t.Sequences {
			if c := column(&t, q.Column); c == nil || !q.Identity && sequenceOf(*c) != q.Name {
				taken[q.Name] = true
			}
		}
	}
	now := map[string]string{} // the call of nextval, as from has it
	for _, t := range to {
		i := slices.IndexFunc(from, func(o db.TableDef) bool { return tableKey(o) == tableKey(t) })
		for _, c := range t.Columns {
			was := onlySeq(&t, c)
			if was == "" {
				continue
			}
			call := func(name string) string {
				return "nextval(" + sqlLit(db.PG.QualifiedName(db.ObjRef{Schema: t.Schema, Name: name})) + "::regclass)"
			}
			var oc *db.Column
			if i >= 0 {
				oc = column(&from[i], c.Name)
			}
			switch {
			case oc != nil && onlySeq(&from[i], *oc) != "":
				if name := onlySeq(&from[i], *oc); spelled[name] != "" {
					now[was] = spelled[name]
				} else if name != was {
					now[was] = call(name)
				}
			case sequenceOf(c) == "":
			case oc != nil && oc.Default == c.Default: // it is there and only has to become the column's
			default: // the name that the server gives to the sequence of a new serial column
				name := seqName(t.Name, c.Name, 0)
				for n := 1; taken[name]; n++ {
					name = seqName(t.Name, c.Name, n)
				}
				now[was], taken[name] = call(name), true
			}
		}
	}
	out := slices.Clone(to)
	for i := range out {
		out[i].Columns = slices.Clone(out[i].Columns)
		for k := range out[i].Columns {
			c := &out[i].Columns[k]
			c.Default = nextvalRe.ReplaceAllStringFunc(c.Default, func(call string) string {
				schema, name := calledSeq(nextvalRe.FindStringSubmatch(call))
				if n := now[name]; n != "" && (schema == "" || schema == out[i].Schema) {
					return n
				}
				return call
			})
		}
		out[i].Sequences = slices.Clone(out[i].Sequences)
		for k := range out[i].Sequences {
			if n := now[out[i].Sequences[k].Name]; n != "" {
				_, out[i].Sequences[k].Name = calledSeq(nextvalRe.FindStringSubmatch(n))
			}
		}
	}
	return out
}

// seqName is table_column_seq, cut like the server cuts it: the longer of the two loses characters until the whole fits.
func seqName(table, col string, n int) string {
	end := "_seq"
	if n > 0 {
		end += fmt.Sprint(n)
	}
	for len(table)+len(col)+1+len(end) > 63 {
		if len(table) > len(col) {
			table = table[:len(table)-1]
		} else {
			col = col[:len(col)-1]
		}
	}
	return strings.ToValidUTF8(table, "") + "_" + strings.ToValidUTF8(col, "") + end
}

// plainCaches is to with the caches of its sequences in the words of from's server: PostgreSQL has no PER NODE and no PER SESSION.
func plainCaches(from, to Schema) Schema {
	if from.CacheKinds || !to.CacheKinds {
		return to
	}
	to.Objects, to.Tables = slices.Clone(to.Objects), slices.Clone(to.Tables)
	for i := range to.Objects {
		if o := &to.Objects[i]; o.Kind == "sequences" {
			o.Def = db.PlainCache(o.Def)
		}
	}
	for i := range to.Tables {
		t := &to.Tables[i]
		t.Sequences = slices.Clone(t.Sequences)
		for k := range t.Sequences {
			t.Sequences[k].Options = db.PlainCache(t.Sequences[k].Options)
		}
		if t.Settings != nil {
			is := maps.Clone(t.Settings.Is)
			for k, v := range is {
				if strings.HasPrefix(k, "SEQUENCE ") {
					is[k] = db.PlainCache(v)
				}
			}
			t.Settings = &db.TableSettings{Engine: t.Settings.Engine, Is: is}
		}
	}
	return to
}

func freeSequences(s Schema) (out []string) {
	for _, o := range s.Objects {
		if o.Kind == "sequences" {
			out = append(out, o.Name)
		}
	}
	return out
}

// seqAt is a sequence and the column it belongs to.
type seqAt struct {
	db.OwnSequence
	table string // its key
}

// seqSide is what one side of a diff has to do with sequences, by schema and name: who owns each, and which columns call it.
type seqSide struct {
	own   map[string]seqAt
	calls map[string][]seqAt
	order []string // of own
}

func seqKey(t *db.TableDef, name string) string { return t.Schema + "\x00" + name }

// calledBy are the keys of the sequences that the default of c calls.
func calledBy(t *db.TableDef, c db.Column) (out []string) {
	for _, m := range nextvalRe.FindAllStringSubmatch(c.Default, -1) {
		schema, name := calledSeq(m)
		if schema == "" {
			schema = t.Schema
		}
		out = append(out, schema+"\x00"+name)
	}
	return out
}

func sequencesOf(ts []db.TableDef) (s seqSide, twice map[string][]seqAt) {
	s, twice = seqSide{own: map[string]seqAt{}, calls: map[string][]seqAt{}}, map[string][]seqAt{}
	for i := range ts {
		t := &ts[i]
		for _, q := range t.Sequences {
			key, at := seqKey(t, q.Name), seqAt{q, tableKey(*t)}
			if _, ok := s.own[key]; ok {
				twice[key] = append(twice[key], at)
				continue
			}
			s.own[key], s.order = at, append(s.order, key)
		}
		for _, c := range t.Columns {
			for _, key := range calledBy(t, c) {
				s.calls[key] = append(s.calls[key], seqAt{db.OwnSequence{Column: c.Name}, tableKey(*t)})
			}
		}
	}
	return s, twice
}

// shared: another column than its own calls the sequence. A partition or an heir has the default of its table.
func (s seqSide) shared(key string, tables map[string]*db.TableDef) bool {
	at := s.own[key]
	var follows func(table string) bool
	follows = func(table string) bool {
		return table == at.table || tables[table] != nil && slices.ContainsFunc(parentKeys(*tables[table]), follows)
	}
	return slices.ContainsFunc(s.calls[key], func(c seqAt) bool { return c.Column != at.Column || !follows(c.table) })
}

// seqSteps is what a direction does about sequences besides what the planner does for a serial column. A new one is made before all
// tables, and belongs to its column when they are there; one that goes, or gets another owner, is let go first. So it does not matter
// which tables call it, in a circle too.
type seqSteps struct{ make, free, own, drop, gone []Step }

var (
	seqOptsRe  = regexp.MustCompile(`(?:AS \w+ )?INCREMENT BY -?\d+ MINVALUE .*$`)
	seqStartRe = regexp.MustCompile(` START WITH (-?\d+)`)
	serialRe   = regexp.MustCompile(`(?i)^(?:smallint|integer|bigint|int[248])$`)
)

// planSequences finds these steps, and the tables whose change cannot be made because of a sequence. A column whose sequence it takes
// care of is no longer a serial one for the planner.
func (d *differ) planSequences(no refusals) (s seqSteps) {
	if d.dialect != "postgres" {
		return s
	}
	a, _ := sequencesOf(d.from)
	b, twice := sequencesOf(d.to)
	var looseA, looseB map[string]string
	taken := map[string]bool{}
	if d.types != nil {
		looseA, looseB = d.types.looseHere, d.types.looseThere
		d.types.moved = map[string]bool{}
		for name := range d.types.names {
			taken[name] = true
		}
	}
	for _, t := range d.from {
		taken[t.Name] = true
		for _, ix := range t.Indexes {
			taken[ix.Name] = true
		}
	}
	add := func(list *[]Step, text string, marks ...Mark) {
		*list = append(*list, Step{Statement: db.Statement{Text: text}, Marks: marks})
	}
	table := func(key string) string {
		schema, name, _ := strings.Cut(key, "\x00")
		if schema == "" {
			return d.q(name)
		}
		return d.q(schema) + "." + d.q(name)
	}
	plain := func(at seqAt, tables map[string]*db.TableDef) { // for the planner
		if t := tables[at.table]; t != nil {
			if c := column(t, at.Column); c != nil && c.Extra == "serial" {
				c.Extra = ""
			}
		}
	}
	options := func(key, was, is string) {
		s.make = append(s.make, sequenceChange(table(key), "CREATE SEQUENCE s "+was, "CREATE SEQUENCE s "+is)...)
	}
	// alone: the column is a serial one, and nothing else has to do with its sequence
	alone := func(side seqSide, key string, tables map[string]*db.TableDef, c *db.Column) bool {
		at := side.own[key]
		return c != nil && sequenceOf(*c) == at.Name && len(ownedBy(tables[at.table], at.Column)) == 1 && !side.shared(key, tables)
	}
	col := func(tables map[string]*db.TableDef, at seqAt) *db.Column {
		if t := tables[at.table]; t != nil {
			return column(t, at.Column)
		}
		return nil
	}
	for key, ats := range twice {
		for _, at := range append(ats, b.own[key]) {
			if was, ok := a.own[key]; ok && was.table == at.table && was.Column == at.Column || no[at.table] != nil {
				continue
			}
			if _, stays := d.left[at.table]; !stays {
				no[at.table] = fmt.Errorf("its column %q owns the sequence %q, and here that name is taken", at.Column, at.Name)
			}
		}
	}

	for _, key := range b.order {
		at := b.own[key]
		if at.Identity {
			continue
		}
		c, oc := col(d.new, at), col(d.old, at)
		if c == nil {
			continue
		}
		was, here := a.own[key]
		loose, isLoose := looseA[at.Name]
		serial := sequenceOf(*c) == at.Name
		own := func(marks ...Mark) {
			add(&s.own, "ALTER SEQUENCE "+table(key)+" OWNED BY "+table(at.table)+"."+d.q(at.Column), marks...)
		}
		switch {
		case here && was.Identity && was.table == at.table && was.Column == at.Column && alone(b, key, d.new, c): // the planner ends the identity first
		case here && was.Identity:
			no[at.table] = fmt.Errorf("its column %q owns the sequence %q, and here that name is taken", at.Column, at.Name)
		case here && was.table == at.table && was.Column == at.Column:
			if oc != nil && serial && sequenceOf(*oc) == at.Name && len(ownedBy(d.new[at.table], at.Column)) == 1 && len(ownedBy(d.old[at.table], at.Column)) == 1 {
				continue // its options are settings of the table
			}
			plain(at, d.new)
			plain(was, d.old)
			options(key, was.Options, at.Options)
		case here:
			plain(at, d.new)
			plain(was, d.old)
			add(&s.free, "ALTER SEQUENCE "+table(key)+" OWNED BY NONE")
			options(key, was.Options, at.Options)
			own()
		case isLoose:
			if oc != nil && serial && oc.Default == c.Default {
				continue // the planner gives it to the column
			}
			d.types.moved[at.Name] = true
			plain(at, d.new)
			options(key, loose, at.Options)
			own()
		case taken[at.Name]:
			no[at.table] = fmt.Errorf("its column %q owns the sequence %q, and here something else has that name", at.Column, at.Name)
		case alone(b, key, d.new, c) && (oc != nil || serialRe.MatchString(c.Type)):
		default:
			plain(at, d.new)
			add(&s.make, "CREATE SEQUENCE "+table(key)+" "+at.Options)
			switch start := seqStartRe.FindStringSubmatch(at.Options); {
			case oc == nil:
				own()
			case serial && start != nil && !strings.Contains(at.Options, "INCREMENT BY -"): // after the largest number that is there
				own()
				add(&s.own, "SELECT setval("+sqlLit(table(key))+", greatest(coalesce(max("+d.q(c.Name)+"), 0) + 1, "+start[1]+"), false) FROM "+table(at.table))
			default:
				own(Mark{Note, "its numbers begin at the start: whether a row that is there has one of them already is not looked at"})
			}
		}
	}

	for _, key := range a.order {
		at := a.own[key]
		now, stays := b.own[key]
		if stays && !now.Identity || at.Identity {
			continue
		}
		c, oc := col(d.new, at), col(d.old, at)
		if stays && len(b.calls[key]) > 0 { // an identity gets its own when the old one has gone
			no[at.table] = fmt.Errorf("its sequence %q belongs to an identity column in the other schema, and other defaults take numbers from it", at.Name)
			continue
		}
		if there, ok := looseB[at.Name]; ok {
			if c != nil && oc != nil && sequenceOf(*oc) == at.Name && oc.Default == c.Default {
				continue // the planner takes it from the column
			}
			d.types.moved[at.Name] = true
			plain(at, d.old)
			add(&s.free, "ALTER SEQUENCE "+table(key)+" OWNED BY NONE")
			options(key, at.Options, there)
			continue
		}
		if i := slices.IndexFunc(b.calls[key], func(u seqAt) bool { _, stays := d.left[u.table]; return stays }); i >= 0 {
			_, name, _ := strings.Cut(b.calls[key][i].table, "\x00")
			no[at.table] = fmt.Errorf("its sequence %q would go, and table %q, which stays as it is, takes numbers from it", at.Name, name)
			continue
		}
		if d.new[at.table] == nil || c == nil && !a.shared(key, d.old) || alone(a, key, d.old, oc) {
			continue // it goes with the table or the column
		}
		plain(at, d.old)
		add(&s.free, "ALTER SEQUENCE "+table(key)+" OWNED BY NONE")
		to := &s.drop
		if slices.ContainsFunc(a.calls[key], func(u seqAt) bool { return d.new[u.table] == nil }) {
			to = &s.gone
		}
		add(to, "DROP SEQUENCE "+table(key))
	}

	for i := range d.to { // a sequence that goes with a table that is left out
		t := &d.to[i]
		if _, stays := d.left[tableKey(*t)]; stays || d.types == nil || no[tableKey(*t)] != nil {
			continue
		}
		for _, c := range t.Columns {
			if o := d.old[tableKey(*t)]; o != nil && column(o, c.Name) != nil && column(o, c.Name).Default == c.Default {
				continue
			}
			for _, key := range calledBy(t, c) {
				schema, name, _ := strings.Cut(key, "\x00")
				_, here := a.own[key]
				_, loose := looseB[name]
				if at, ok := b.own[key]; schema == t.Schema && !ok && !here && !loose && looseA[name] == "" {
					no[tableKey(*t)] = fmt.Errorf("the default of its column %q needs the sequence %q, which is not planned", c.Name, name)
				} else if ok && at.Identity && d.old[at.table] == nil && at.table != tableKey(*t) {
					_, owner, _ := strings.Cut(at.table, "\x00")
					if at.Name != seqName(owner, at.Column, 0) || d.waitsFor(at.table, tableKey(*t)) {
						no[tableKey(*t)] = fmt.Errorf("the default of its column %q needs the sequence %q of an identity column of table %q, which is not there in time or gets another name", c.Name, name, owner)
					}
				}
			}
		}
	}
	return s
}

// waitsFor: the new table a is made after b, by depOrder.
func (d *differ) waitsFor(a, b string) bool {
	added := depOrder(filter(d.to, func(t db.TableDef) bool { return d.old[tableKey(t)] == nil }))
	at := func(key string) int {
		return slices.IndexFunc(added, func(t db.TableDef) bool { return tableKey(t) == key })
	}
	return at(b) >= 0 && at(a) > at(b)
}

// cutDefaults takes the defaults of t that call a sequence of the table owner, which is dropped before it. It writes into the columns.
func cutDefaults(t, owner *db.TableDef) (cut bool) {
	for i, c := range t.Columns {
		if slices.ContainsFunc(calledBy(t, c), func(key string) bool {
			return slices.ContainsFunc(owner.Sequences, func(q db.OwnSequence) bool { return seqKey(owner, q.Name) == key })
		}) {
			t.Columns[i].Default, t.Columns[i].HasDef, cut = "", false, true
		}
	}
	return cut
}

// looseSequences are the options of the sequences of s that no column owns, by name.
func looseSequences(s Schema) map[string]string {
	out := map[string]string{}
	for _, o := range s.Objects {
		if o.Kind == "sequences" {
			out[o.Name] = seqOptsRe.FindString(o.Def)
		}
	}
	return out
}
