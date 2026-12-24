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
	both := func(key string) bool { return key == "COMMENT" || strings.HasPrefix(key, "SEQUENCE ") }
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

func (d *differ) logChanges(key string) bool {
	o := d.old[key]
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

// logRefusals finds the tables that cannot become logged or unlogged because of a foreign key: the other table does not, or two
// tables reference each other.
func (d *differ) logRefusals(no refusals) {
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
			// a key that is there meanwhile, between two tables that change in the wrong order
			circle := at[key] > 0 && at[ref] > 0 && (at[key] > at[ref]) == d.unlogged(key) && findFK(d.old[key].ForeignKeys, fk) != nil && !d.touched(key, fk)
			switch wrong := !d.unlogged(key) && d.unlogged(ref); {
			case circle:
				refuse(key, fmt.Sprintf("it and %q reference each other, and a logged table cannot reference an unlogged one; drop the foreign key %q first", fk.RefTable, fk.Name))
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
