package tools

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"manydb/internal/db"
)

// The table settings (db.TableSettings) whose statements depend on other tables: which are written to the log, and who sees which rows.

const (
	statistics  = "EXTENDED STATISTICS " // their names are unique in a schema
	unloggedKey = "UNLOGGED"
)

// alignSettings leaves what only one side has read as it is in o.
func alignSettings(o, t *db.TableSettings) *db.TableSettings {
	if o == nil || t == nil {
		return o
	}
	if o.Engine == t.Engine {
		return t
	}
	both := func(key string) bool {
		return key == "COMMENT" || key == "ENGINE" || key == "ROW_FORMAT" || strings.HasPrefix(key, "SEQUENCE ")
	}
	out := &db.TableSettings{Engine: o.Engine, Is: map[string]string{}}
	for k, v := range o.Is {
		if !both(k) {
			out.Is[k] = v
		}
	}
	for k, v := range t.Is {
		if both(k) {
			out.Is[k] = v
		}
	}
	return out
}

const collateKey = "COLLATE"

var charType = regexp.MustCompile(`(?i)^(?:var)?char\b|^(?:tiny|medium|long)?text\b|^(?:enum|set)\s*\(`)

// collations settles the default collations of the tables of a MySQL diff. One that is its database's is the changed database's in
// the plan. A column of the same collation as its table does not say it, so where the tables differ in it both say it for every
// column: a new default alone changes none of them.
func collations(from, to Schema, tables []db.TableDef, dialect string) (f, t []db.TableDef, left NotPlanned) {
	if dialect != "mysql" {
		return from.Tables, tables, nil
	}
	base := func(s Schema) string {
		for _, o := range s.Objects {
			if o.Kind == "database settings" {
				return o.Def
			}
		}
		return ""
	}
	is := func(t db.TableDef) string {
		if t.Settings == nil {
			return ""
		}
		return t.Settings.Is[collateKey]
	}
	with := func(t db.TableDef, coll string) *db.TableSettings {
		m := maps.Clone(t.Settings.Is)
		if m[collateKey] = coll; coll == "" {
			delete(m, collateKey)
		}
		return &db.TableSettings{Engine: t.Settings.Engine, Is: m}
	}
	explicit := func(cols []db.Column, coll string) []db.Column {
		cols = slices.Clone(cols)
		for i, c := range cols {
			if charType.MatchString(c.Type) && !collateRe.MatchString(c.Type) {
				cols[i].Type += " COLLATE " + coll
			}
		}
		return cols
	}
	f, t = slices.Clone(from.Tables), slices.Clone(tables)
	mine, other := base(from), base(to)
	for i := range t {
		if is(t[i]) == "" || mine == "" || other == "" {
			continue
		}
		coll := is(t[i])
		if coll == other && coll != mine {
			coll = mine
			t[i].Columns = slices.Clone(t[i].Columns)
			for k, c := range t[i].Columns { // the table's own now, and so not said
				t[i].Columns[k].Type = strings.TrimSuffix(c.Type, " COLLATE "+mine)
			}
		}
		abroad := len(f) > 0 && f[0].Settings != nil && f[0].Settings.Engine != t[i].Settings.Engine // each has collations that the other does not know
		k := slices.IndexFunc(f, func(o db.TableDef) bool { return tableKey(o) == tableKey(t[i]) })
		switch {
		case k < 0 && (coll == mine || abroad):
			if t[i].Settings = with(t[i], ""); coll != mine {
				left = append(left, fmt.Sprintf("%s: its default collation is %s in the other schema, which is on another kind of server; the new table gets that of its database", t[i].Name, coll))
			}
		case k < 0 || is(f[k]) == "":
		case is(f[k]) == coll:
			t[i].Settings = with(t[i], coll)
		case abroad:
			left = append(left, fmt.Sprintf("%s: its default collation is %s here and %s in the other schema, which is on another kind of server: do it by hand", t[i].Name, is(f[k]), coll))
		default:
			f[k].Columns, t[i].Columns = explicit(f[k].Columns, is(f[k])), explicit(t[i].Columns, coll)
			t[i].Settings = with(t[i], coll)
		}
	}
	return f, t, left
}

// without is s without the extended statistics whose names are wanted elsewhere, s itself when there are none.
func without(s *db.TableSettings, names map[string]bool) *db.TableSettings {
	if s == nil || !slices.ContainsFunc(slices.Collect(maps.Keys(s.Is)), func(k string) bool { return names[k] }) {
		return s
	}
	is := maps.Clone(s.Is)
	maps.DeleteFunc(is, func(k, _ string) bool { return names[k] })
	return &db.TableSettings{Engine: s.Engine, Is: is}
}

// unlogged says what table key is once the plan has run. One that is left as it is has what it has before the up script.
func (d *differ) unlogged(key string) bool {
	t := d.new[key]
	if t != nil && d.old[key] != nil && t.Keep[unloggedKey] && !d.down {
		t = d.old[key]
	}
	return t != nil && t.Settings != nil && t.Settings.Is[unloggedKey] != ""
}

// logChanges: the table gets another way of keeping its rows, which foreign keys can stand in the way of.
func (d *differ) logChanges(key string) bool {
	o := d.old[key]
	if t := d.new[key]; d.dialect == "mysql" { // a table that is referenced does not take another engine
		return o != nil && t != nil && o.Settings != nil && t.Settings != nil && !o.Keep["ENGINE"] && o.Settings.Is["ENGINE"] != t.Settings.Is["ENGINE"]
	}
	return o != nil && d.new[key] != nil && o.Settings != nil && !o.Keep[unloggedKey] && (o.Settings.Is[unloggedKey] != "") != d.unlogged(key)
}

// keyStays: the foreign key is there before and after the plan.
func (d *differ) keyStays(owner string, fk db.ForeignKey) bool {
	t := d.new[owner]
	return t != nil && findFK(t.ForeignKeys, fk) != nil
}

// logOrder are the tables that become unlogged or logged, in the order the server takes it: at no time may a logged table reference
// an unlogged one.
func (d *differ) logOrder() []db.TableDef {
	var on, off []db.TableDef
	for _, t := range d.to {
		if key := tableKey(t); !d.logChanges(key) {
			continue
		} else if d.unlogged(key) {
			off = append(off, t)
		} else {
			on = append(on, t)
		}
	}
	off = depOrder(off)
	slices.Reverse(off)
	return append(off, depOrder(on)...)
}

// logCircle: the key stands between two tables that both become logged, or both unlogged, and that reference each other, so that no
// order suits it. It is dropped before and added again after them.
func (d *differ) logCircle(owner string, fk db.ForeignKey) bool {
	ref := d.refKey(owner, fk)
	if d.dialect != "postgres" || ref == owner || !d.logChanges(owner) || !d.logChanges(ref) || d.unlogged(owner) != d.unlogged(ref) {
		return false
	}
	at := map[string]int{}
	for i, t := range d.logOrder() {
		at[tableKey(t)] = i
	}
	return (at[owner] > at[ref]) == d.unlogged(owner)
}

// logRefusals finds the tables that cannot become logged or unlogged because of a foreign key: the other table does not.
func (d *differ) logRefusals(no refusals) {
	if d.dialect != "postgres" {
		return
	}
	at := map[string]int{}
	for i, t := range d.logOrder() {
		at[tableKey(t)] = i + 1
	}
	refuse := func(key, why string) {
		no[key] = db.LeftOut{{Part: unloggedKey, Why: "whether it is UNLOGGED is left as it is: " + why}}
	}
	for i := range d.to {
		t := &d.to[i]
		key := tableKey(*t)
		for _, fk := range t.ForeignKeys {
			ref := d.refKey(key, fk)
			if ref == key || d.new[ref] == nil {
				continue
			}
			switch wrong := !d.unlogged(key) && d.unlogged(ref); {
			case wrong && at[key] > 0:
				refuse(key, fmt.Sprintf("it references %q, which stays UNLOGGED", fk.RefTable))
			case wrong && at[ref] > 0:
				refuse(ref, fmt.Sprintf("%q references it and stays logged", t.Name))
			case wrong:
				no[key] = fmt.Errorf("its foreign key %q references %q, which stays UNLOGGED: PostgreSQL refuses that for a logged table", fk.Name, fk.RefTable)
			}
		}
	}
}

const pgTable = `(?:"(?:[^"]|"")*"\.)?"(?:[^"]|"")*"`

var (
	logRe    = regexp.MustCompile(`^ALTER TABLE (` + pgTable + `) SET (?:UN)?LOGGED\b`)
	noRuleRe = regexp.MustCompile(`^DROP POLICY `)
	ruleRe   = regexp.MustCompile(`^(?:CREATE POLICY |ALTER TABLE ` + pgTable + ` (?:ENABLE|DISABLE|FORCE|NO FORCE) ROW LEVEL SECURITY\b)`)
)

// phases puts the parts of a plan together. A policy can name any table and hold on to any column, so the old ones go first and the
// new ones come last. LOGGED and UNLOGGED stand between the foreign keys that go and those that come.
func (d *differ) phases(early, creates, alters, late []Step) []Step {
	if d.dialect != "postgres" {
		return slices.Concat(early, creates, alters, late)
	}
	take := func(re *regexp.Regexp, lists ...*[]Step) (out []Step) {
		for _, l := range lists {
			out = append(out, filter(*l, func(s Step) bool { return re.MatchString(s.Text) })...)
			*l = filter(*l, func(s Step) bool { return !re.MatchString(s.Text) })
		}
		return out
	}
	gone, rules, log := take(noRuleRe, &alters), take(ruleRe, &creates, &alters, &late), take(logRe, &alters)
	place := map[string]int{}
	for i, t := range d.logOrder() {
		place[d.q(t.Schema)+"."+d.q(t.Name)] = i
	}
	at := func(s Step) int { return place[logRe.FindStringSubmatch(s.Text)[1]] }
	slices.SortStableFunc(log, func(a, b Step) int { return at(a) - at(b) })
	return slices.Concat(gone, early, creates, alters, log, late, rules)
}
