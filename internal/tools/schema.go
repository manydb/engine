package tools

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"manydb/internal/db"
)

// Schema is one side of a schema diff. What it holds besides tables is compared too: enum types are planned, everything else is
// named when it differs, and what was not even read is in NotCompared. So a diff never says "the same" about what it did not see.
type Schema struct {
	Name   string
	Tables []db.TableDef
	db.SchemaRest
}

// ReadSchema reads a whole schema. Every name in an expression comes with its schema, also where the session's search path would
// find it: the statements of a diff run where another one may be found.
func ReadSchema(ctx context.Context, sess db.Session, name string, progress func(done, total int)) (Schema, error) {
	out := Schema{Name: name}
	read := func(sess db.Session) (err error) {
		out.Tables, err = ReadTables(ctx, sess, name, progress)
		return err
	}
	var err error
	if q, ok := sess.(db.Qualifier); ok {
		err = q.Qualified(ctx, read)
	} else {
		err = read(sess)
	}
	if err != nil {
		return out, err
	}
	if r, ok := sess.(db.SchemaRester); ok {
		rest, err := r.SchemaRest(ctx, name)
		if err != nil {
			return out, err
		}
		if rest != nil {
			out.SchemaRest = *rest
			return out, nil
		}
	}
	// an engine without a reader of its own: what is listed is compared by name
	objs, err := sess.Objects(ctx, name)
	if err != nil {
		return out, err
	}
	for _, o := range objs {
		if o.Kind != db.KindTable {
			kind := string(o.Kind) + "s"
			if o.Kind == db.KindMatView {
				kind = "materialized views"
			}
			out.Objects = append(out.Objects, db.SchemaObject{Kind: kind, Name: o.Name + o.Args, Def: "listed"})
		}
	}
	out.NotCompared = []string{"CHECK constraints", "triggers", "table settings", "the text of views and routines", "owners and grants"}
	return out, nil
}

// SameText is what both UIs say when a diff finds nothing.
func SameText(from, to Schema) string {
	return "No differences: the two schemas have the same structure. Not compared: " + strings.Join(unread(from, to), ", ") + "."
}

func unread(from, to Schema) []string {
	var all []string
	for _, s := range slices.Concat(from.NotCompared, to.NotCompared) {
		if !slices.Contains(all, s) {
			all = append(all, s)
		}
	}
	return all
}

// inSchema are the tables of to under the name of from's schema, where the statements run.
func inSchema(from, to Schema) []db.TableDef {
	out := slices.Clone(to.Tables)
	Rebase(out, from.Name)
	return out
}

// Compare plans the statements that turn from into to, with the DROPs of whole tables and types kept apart. With a NotPlanned
// error they are right, but not all there is to do.
func Compare(from, to Schema, plan PlanFunc, dialect string) (keep, drops []db.Statement, err error) {
	to = plainCaches(from, to)
	tables := ownSequences(from.Tables, inSchema(from, to), append(freeSequences(from), freeSequences(to)...), dialect)
	fromT, tables, left := collations(from, to, tables, dialect)
	fromT, toT, copied := copies(fromT, tables, dialect)
	types := planEnums(from, to, dialect, true, false)
	out, err := leaveOut(fromT, toT, dialect, false, nil, func(to []db.TableDef, left map[string]bool) error {
		d := newDiffer(fromT, to, plan, dialect, false, left)
		d.types = types
		k, g, err := d.steps()
		k, g = types.around(d, k, g)
		keep, drops = statements(k), statements(g)
		return err
	})
	left = append(left, restDiff(types.others(from), types.others(to))...)
	if out = append(append(out.withCopies(copied, keep), types.left...), left...); err == nil && len(out) > 0 {
		if err = out; len(keep)+len(drops) == 0 {
			err = out.Alone()
		}
	}
	return keep, drops, err
}

// enumPlan is what a diff does about types. missing are the names and values that the changed schema will not have, each with what
// to say about it: a table that needs one is left out.
type enumPlan struct {
	create, add, drop []Step
	dropped           []string // type names, by position in drop
	kept              []string // types only in from that stay, because dropping is off
	left              NotPlanned
	missing           []missing
	made              []Step          // sequences, domains and other types that only to has, in the order they need each other
	isMade            map[string]bool // by kind and name, as in SchemaObject
	unmake            []Step          // what drops them again
	change, back      []Step          // of sequences and domains that both have, and what turns them back

	looseHere, looseThere map[string]string // sequences without an owner on each side: name -> options
	names                 map[string]bool   // of everything but tables, their indexes and their sequences that from has
	moved                 map[string]bool   // of the loose ones, those that the plan gives to a column or takes from one
}

type missing struct {
	re  *regexp.Regexp
	why string
}

func planEnums(from, to Schema, dialect string, drops, down bool) *enumPlan {
	p := &enumPlan{}
	if dialect != "postgres" {
		return p
	}
	p.looseHere, p.looseThere, p.names = looseSequences(from), looseSequences(to), map[string]bool{}
	for _, o := range from.Objects {
		if o.Table == "" && !strings.Contains(o.Name, "(") {
			p.names[o.Name] = true
		}
	}
	q := func(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
	list := func(vs []string) string {
		out := make([]string, len(vs))
		for i, v := range vs {
			out[i] = sqlLit(v)
		}
		return strings.Join(out, ", ")
	}
	lacks := func(have, want []string) []string {
		return filter(want, func(v string) bool { return !slices.Contains(have, v) })
	}
	for _, t := range to.Enums {
		name := q(from.Name) + "." + q(t.Name)
		i := slices.IndexFunc(from.Enums, func(o db.Enum) bool { return o.Name == t.Name })
		if i < 0 {
			p.create = append(p.create, Step{Statement: db.Statement{Text: "CREATE TYPE " + name + " AS ENUM (" + list(t.Values) + ")"}})
			continue
		}
		o := from.Enums[i]
		fresh, gone := lacks(o.Values, t.Values), lacks(t.Values, o.Values)
		if down || slices.Equal(o.Values, t.Values) { // what the up script added cannot be taken out again
			continue
		}
		if len(fresh) > 0 && len(gone) == len(fresh) && slices.IndexFunc(t.Values, func(v string) bool {
			at := slices.Index(t.Values, v)
			return slices.Contains(fresh, v) != slices.Contains(gone, o.Values[at])
		}) < 0 {
			var do []string
			for at, v := range t.Values {
				if o.Values[at] != v && slices.Contains(fresh, v) {
					do = append(do, "ALTER TYPE "+name+" RENAME VALUE "+sqlLit(o.Values[at])+" TO "+sqlLit(v))
				}
			}
			p.left = append(p.left, fmt.Sprintf("enum type %s: it has %s here where the other schema has %s. If that is only a new name: %s. If not, add the value by hand with ALTER TYPE … ADD VALUE", t.Name, list(gone), list(fresh), strings.Join(do, "; ")))
			for _, v := range fresh {
				p.miss(from.Name, "type", t.Name, sqlLit(v), fmt.Sprintf("it needs the value %s of the enum type %s, whose change is not planned", sqlLit(v), t.Name))
			}
			continue
		}
		have := slices.Clone(o.Values)
		for at, v := range t.Values {
			if slices.Contains(have, v) {
				continue
			}
			where := ""
			if at > 0 {
				where = " AFTER " + sqlLit(t.Values[at-1])
				k := slices.Index(have, t.Values[at-1])
				have = slices.Insert(have, k+1, v)
			} else {
				if len(have) > 0 {
					where = " BEFORE " + sqlLit(have[0])
				}
				have = slices.Insert(have, 0, v)
			}
			p.add = append(p.add, Step{Statement: db.Statement{Text: "ALTER TYPE " + name + " ADD VALUE " + sqlLit(v) + where},
				Marks: []Mark{{NotUndone, fmt.Sprintf("value %s cannot be taken out of the type again: the down script leaves it there", sqlLit(v))}}})
		}
		if len(gone) > 0 {
			p.left = append(p.left, fmt.Sprintf("enum type %s: only here it has %s, and PostgreSQL cannot remove a value of an enum", t.Name, list(gone)))
		}
		if common := lacks(gone, have); !slices.Equal(common, t.Values) {
			p.left = append(p.left, fmt.Sprintf("enum type %s: the order of its values is %s here and %s in the other schema, which PostgreSQL cannot change", t.Name, list(common), list(t.Values)))
		}
	}
	for _, o := range from.Enums {
		switch {
		case slices.ContainsFunc(to.Enums, func(t db.Enum) bool { return o.Name == t.Name }):
		case !drops:
			p.kept = append(p.kept, o.Name)
		case o.UsedBy != "" && !down:
			p.left = append(p.left, fmt.Sprintf("enum type %s: it is only here, and not dropped because it is used by %s", o.Name, o.UsedBy))
		default:
			p.drop = append(p.drop, Step{Statement: db.Statement{Text: "DROP TYPE " + q(from.Name) + "." + q(o.Name)}})
			p.dropped = append(p.dropped, o.Name)
		}
	}
	if down {
		return p
	}
	base := func(name string) string { name, _, _ = strings.Cut(name, "("); return name }
	p.makeOthers(from, to)
	owned, _ := sequencesOf(from.Tables)
	for _, t := range to.Objects {
		if _, here := owned.own[from.Name+"\x00"+t.Name]; here && t.Kind == "sequences" {
			continue
		}
		what := map[string]string{"types and domains": "type", "sequences": "sequence", "functions and procedures": "function", "collations": "collation"}[t.Kind]
		if what == "" || p.isMade[t.Kind+"\x00"+t.Name] || slices.ContainsFunc(from.Objects, func(o db.SchemaObject) bool { return o.Kind == t.Kind && base(o.Name) == base(t.Name) }) {
			continue
		}
		why := fmt.Sprintf("it needs the %s %s, which is not here: create it first", what, base(t.Name))
		if strings.HasPrefix(t.Def, "CREATE ") && what != "function" {
			why += ": " + respell(t.Def, to.Name, from.Name)
		}
		p.miss(from.Name, what, base(t.Name), "", why)
	}
	return p
}

// makeOthers plans the sequences without an owner, the domains and the other types that only to has. One that needs what is not here
// and not planned, or whose name something here has, is left to be named, and so is a range with a function that needs the range itself.
func (p *enumPlan) makeOthers(from, to Schema) {
	taken, need := map[string]bool{}, func(o db.SchemaObject) *regexp.Regexp {
		var q enumPlan
		q.miss(from.Name, "", o.Name, "", "")
		return q.missing[0].re
	}
	for _, t := range from.Tables {
		taken[t.Name] = true
		for _, ix := range t.Indexes {
			taken[ix.Name] = true
		}
		for _, c := range t.Columns {
			taken[sequenceOf(c)] = true
		}
		for _, q := range t.Sequences {
			taken[q.Name] = true
		}
	}
	for _, e := range from.Enums {
		taken[e.Name] = true
	}
	var wait []db.SchemaObject
	never := slices.Clone(p.missing) // values of enum types
	for _, o := range to.Objects {
		here := slices.ContainsFunc(from.Objects, func(x db.SchemaObject) bool { return x.Kind == o.Kind && x.Name == o.Name })
		switch {
		case here:
		case (o.Kind == "sequences" || o.Kind == "types and domains") && !strings.Contains(o.Def, ", CANONICAL = ") && !strings.HasSuffix(o.Def, " NOT VALID") && strings.HasPrefix(o.Def, "CREATE ") && !taken[o.Name] && !slices.ContainsFunc(from.Objects, func(x db.SchemaObject) bool { return x.Table == "" && x.Name == o.Name }):
			o.Def = respell(o.Def, to.Name, from.Name)
			wait = append(wait, o)
		case o.Table == "":
			name, _, isFn := strings.Cut(o.Name, "(")
			var q enumPlan
			q.miss(from.Name, map[bool]string{true: "function"}[isFn], name, "", "")
			if isFn { // a range names its function without brackets
				never = append(never, missing{re: need(db.SchemaObject{Name: name})})
			}
			never = append(never, q.missing...)
		}
	}
	for _, t := range to.Tables { // its row type
		if !slices.ContainsFunc(from.Tables, func(o db.TableDef) bool { return o.Name == t.Name }) {
			never = append(never, missing{re: need(db.SchemaObject{Name: t.Name})})
		}
	}
	p.isMade = map[string]bool{}
	for again := true; again; {
		again = false
		for i, o := range wait {
			if slices.ContainsFunc(never, func(m missing) bool { return m.re.MatchString(o.Def) }) ||
				slices.ContainsFunc(wait, func(x db.SchemaObject) bool { return x.Name != o.Name && need(x).MatchString(o.Def) }) {
				continue
			}
			word, name := strings.Fields(o.Def)[1], db.PG.QualifiedName(db.ObjRef{Schema: from.Name, Name: o.Name})
			p.made = append(p.made, Step{Statement: db.Statement{Text: o.Def}})
			p.unmake = append([]Step{{Statement: db.Statement{Text: "DROP " + word + " " + name}}}, p.unmake...)
			p.isMade[o.Kind+"\x00"+o.Name] = true
			wait, again = slices.Delete(slices.Clone(wait), i, i+1), true
			break
		}
	}
	for _, o := range wait {
		never = append(never, missing{re: need(o)})
	}
	p.changeOthers(from, to, never)
}

// changeOthers plans the sequences without an owner and the domains that both have and that differ, where the server changes them in place.
func (p *enumPlan) changeOthers(from, to Schema, never []missing) {
	for _, y := range to.Objects {
		i := slices.IndexFunc(from.Objects, func(x db.SchemaObject) bool { return x.Kind == y.Kind && x.Name == y.Name })
		if i < 0 || y.Kind != "sequences" && y.Kind != "types and domains" {
			continue
		}
		x, def := from.Objects[i], respell(y.Def, to.Name, from.Name)
		if x.Def == def {
			continue
		}
		var there, back []Step
		name := db.PG.QualifiedName(db.ObjRef{Schema: from.Name, Name: y.Name})
		if y.Kind == "sequences" {
			there, back = sequenceChange(name, x.Def, def), sequenceChange(name, def, x.Def)
			plain := func(def string) string { return db.PlainCache(sequenceType.ReplaceAllString(def, "")) } // CockroachDB does not say the type, and PostgreSQL no kind of cache
			p.isMade[y.Kind+"\x00"+y.Name] = len(there) == 0 && plain(x.Def) == plain(def)
		} else if a, ok := from.Domains[y.Name]; ok {
			b, ok := to.Domains[y.Name]
			if !ok {
				continue
			}
			fix := func(s string) string { return respell(s, to.Name, from.Name) }
			b.Base, b.Default, b.Checks = fix(b.Base), fix(b.Default), slices.Clone(b.Checks)
			for k := range b.Checks {
				b.Checks[k].Def = fix(b.Checks[k].Def)
			}
			b.Checks = alignChecks(a.Checks, b.Checks, func(a, b string) bool { return a == b })
			if a.Base != b.Base || a.Inside && (a.NotNull != b.NotNull || len(domainChecks(a, b))+len(domainChecks(b, a)) > 0) {
				continue // named
			}
			there, back = domainChange(name, a, b), domainChange(name, b, a)
		}
		if len(there) == 0 || has(there, func(s Step) bool { return has(never, func(m missing) bool { return m.re.MatchString(s.Text) }) }) {
			continue
		}
		p.change, p.back = append(p.change, there...), append(back, p.back...)
		p.isMade[y.Kind+"\x00"+y.Name] = true
	}
}

var (
	sequenceHead = regexp.MustCompile(`^CREATE SEQUENCE (?:(?:"(?:[^"]|"")*"|[^" .]+)\.)?(?:"(?:[^"]|"")*"|[^" .]+)`)
	sequencePart = regexp.MustCompile(`(AS) \S+|(INCREMENT BY|MINVALUE|MAXVALUE|START WITH) -?\d+|(CYCLE)`)
	sequenceType = regexp.MustCompile(` AS (?:smallint|integer|bigint)\b`)
)

func sequenceChange(name, was, is string) []Step {
	options := func(def string) string { return def[len(sequenceHead.FindString(def)):] }
	read := func(def string) map[string]string {
		m := map[string]string{"CYCLE": "NO CYCLE"}
		for _, x := range sequencePart.FindAllStringSubmatch(options(def), -1) {
			m[x[1]+x[2]+x[3]] = x[0]
		}
		return m
	}
	a, b := read(was), read(is)
	typed := a["AS"] != "" && b["AS"] != "" && a["AS"] != b["AS"] // CockroachDB does not say the type
	var set []string
	limits := typed
	for _, k := range []string{"AS", "INCREMENT BY", "MINVALUE", "MAXVALUE", "START WITH", "CACHE", "CYCLE"} {
		if k == "CACHE" {
			set = append(set, db.CacheChange(options(was), options(is))...)
			continue
		}
		if k == "AS" && !typed || a[k] == b[k] && !(typed && strings.HasSuffix(k, "VALUE")) { // a new type brings limits of its own
			continue
		}
		set, limits = append(set, b[k]), limits || strings.HasSuffix(k, "VALUE")
	}
	if len(set) == 0 {
		return nil
	}
	text := "ALTER SEQUENCE " + name + " " + strings.Join(set, " ")
	if limits {
		text += db.Remark("the server refuses it while the number the sequence is at is outside of the new limits")
	}
	return []Step{{Statement: db.Statement{Text: text}}}
}

// domainChecks are the CHECKs of a that b does not have.
func domainChecks(a, b db.Domain) []db.Check {
	return filter(a.Checks, func(c db.Check) bool { return !slices.Contains(b.Checks, c) })
}

func domainChange(name string, a, b db.Domain) (out []Step) {
	add := func(text string, marks ...Mark) {
		out = append(out, Step{Statement: db.Statement{Text: "ALTER DOMAIN " + name + " " + text}, Marks: marks})
	}
	for _, c := range domainChecks(a, b) {
		add("DROP CONSTRAINT " + db.PG.Quote(c.Name))
	}
	switch {
	case a.Default == b.Default:
	case b.Default == "":
		add("DROP DEFAULT")
	default:
		add("SET DEFAULT " + b.Default)
	}
	if a.NotNull && !b.NotNull {
		add("DROP NOT NULL")
	} else if b.NotNull && !a.NotNull {
		add("SET NOT NULL", Mark{MayFail, "the domain becomes NOT NULL, which is refused while a column of it holds NULL"})
	}
	for _, c := range domainChecks(b, a) {
		add("ADD CONSTRAINT "+db.PG.Quote(c.Name)+" "+c.Def, Mark{MayFail, "refused while a column of the domain holds a value that breaks the rule"})
	}
	return out
}

// others is s without the objects that the plan makes or changes, and the sequences that get or lose an owner.
func (p *enumPlan) others(s Schema) Schema {
	s.Objects = filter(s.Objects, func(o db.SchemaObject) bool {
		return !p.isMade[o.Kind+"\x00"+o.Name] && !(o.Kind == "sequences" && p.moved[o.Name])
	})
	return s
}

// miss notes an object of the schema, or a value of an enum type, that the statements must not name.
func (p *enumPlan) miss(schema, what, name, value, why string) {
	either := func(s string) string {
		return `(?:` + regexp.QuoteMeta(s) + `|` + regexp.QuoteMeta(`"`+strings.ReplaceAll(s, `"`, `""`)+`"`) + `)`
	}
	re := `(?:^|[^\w"$.])` + either(schema) + `\.` + either(name)
	if value != "" {
		re = regexp.QuoteMeta(value) + `::` + either(schema) + `\.` + either(name)
	}
	if what == "function" {
		re += `\(`
	} else {
		re += `(?:$|[^\w"$])`
	}
	p.missing = append(p.missing, missing{regexp.MustCompile(re), why})
}

// needs is why a table whose change is sts has to wait for something by hand, nil for nothing.
func (p *enumPlan) needs(sts []db.Statement) error {
	if p == nil {
		return nil
	}
	for _, m := range p.missing {
		if slices.ContainsFunc(sts, func(s db.Statement) bool { return m.re.MatchString(s.Text) }) {
			return errors.New(m.why)
		}
	}
	return nil
}

// around puts the types before the tables that need them, and drops them after those are gone. A type that a table left out still
// uses stays without a word: the table is named.
func (p *enumPlan) around(d *differ, keep, drops []Step) (k, g []Step) {
	first := slices.Concat(p.create, p.add, d.newSeqs, p.made, p.change)
	for i, s := range p.add {
		value, _, _ := strings.Cut(s.Text[strings.Index(s.Text, " ADD VALUE ")+len(" ADD VALUE "):], "' ")
		value = strings.TrimSuffix(value, "'") + "'::"
		if has(slices.Concat(p.made, p.change, keep), func(k Step) bool { return strings.Contains(k.Text, value) }) {
			at := len(p.create) + i
			first[at].Marks = append(slices.Clone(first[at].Marks), Mark{Note, "a statement below uses the value, which PostgreSQL refuses in the transaction that adds it: run this one before the others and commit"})
		}
	}
	last := drops
	if d.down {
		last = slices.Concat(last, p.back, p.unmake)
	}
	for i, s := range p.drop {
		if !has(d.to, func(t db.TableDef) bool {
			return has(t.Columns, func(c db.Column) bool { return typeOf(c.Type, t.Schema) == p.dropped[i] })
		}) {
			last = append(last[:len(last):len(last)], s)
		}
	}
	return append(first, keep...), last
}

// typeOf is the name of a type of the schema without its quotes, "" for a type from elsewhere.
func typeOf(typ, schema string) string {
	short := respell(strings.TrimRight(typ, "[]"), schema, "")
	if short == strings.TrimRight(typ, "[]") {
		return ""
	}
	if strings.HasPrefix(short, `"`) {
		return strings.ReplaceAll(strings.Trim(short, `"`), `""`, `"`)
	}
	return short
}

func sqlLit(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// restDiff names the objects that differ and have no statements, one line for a kind. Those of a table that goes, or that only from
// has, are not worth a word of their own.
func restDiff(from, to Schema) (out NotPlanned) {
	unread := slices.Concat(from.NotCompared, to.NotCompared) // on one side: nothing to compare with
	here := map[string]bool{}
	for _, t := range to.Tables {
		here[t.Name] = true
	}
	key := func(o db.SchemaObject) string { return o.Kind + "\x00" + o.Table + "\x00" + o.Name }
	index := func(s Schema) (keys []string, m map[string]db.SchemaObject) {
		m = map[string]db.SchemaObject{}
		for _, o := range s.Objects {
			if o.Def = anySchema(o.Def, s.Name); o.Def != "" && (o.Table == "" || here[o.Table]) && !slices.Contains(unread, o.Kind) {
				o.Name = anySchema(o.Name, s.Name)
				keys, m[key(o)] = append(keys, key(o)), o
			}
		}
		return keys, m
	}
	from.Objects, to.Objects = keySettings(from, to)
	ak, a := index(from)
	bk, b := index(to)
	var kinds []string
	lines := map[string]*[3][]string{} // only there, only here, different
	for _, k := range append(bk, ak...) {
		x, isHere := a[k]
		y, isThere := b[k]
		if isHere && isThere && x.Def == y.Def {
			continue
		}
		o, at := x, 2
		if !isHere {
			o, at = y, 0
		} else if !isThere {
			at = 1
		}
		if lines[o.Kind] == nil {
			kinds, lines[o.Kind] = append(kinds, o.Kind), &[3][]string{}
		}
		said := o.Name
		switch {
		case o.Setting:
			def := func(o db.SchemaObject) string {
				if o.Def == "" {
					return "nothing"
				}
				return oneLine(o.Def)
			}
			said = strings.Trim(o.Table+"."+o.Name, ".")
			said, at = fmt.Sprintf("%s (%s here, %s in the other schema)", said, def(x), def(y)), 2
		case o.Table != "":
			said += " on " + o.Table
		}
		if l := lines[o.Kind]; !slices.Contains(l[at], said) {
			l[at] = append(l[at], said)
		}
	}
	for _, kind := range kinds {
		var parts []string
		for i, words := range []string{"only in the other schema: ", "only here: ", "different: "} {
			if strings.HasSuffix(kind, " settings") { // each says both sides itself
				words = ""
			}
			if l := lines[kind][i]; len(l) > 0 {
				parts = append(parts, words+strings.Join(l, ", "))
			}
		}
		out = append(out, kind+": "+strings.Join(parts, "; "))
	}
	return out
}

// keySettings are the objects of both sides, where the settings of a primary key, and of a UNIQUE constraint with a name that the server
// made up, have the name of the same key in from. A UNIQUE constraint on both sides also says whether it is CLUSTERED when that differs:
// a new one is planned as what it is, or named when alignUnique had to change it. Those of a foreign key and of a CHECK go by the name
// that align gives it.
func keySettings(from, to Schema) (a, b []db.SchemaObject) {
	a, b = slices.Clone(from.Objects), slices.Clone(to.Objects)
	const ofConstraint = "constraint settings"
	if has(b, func(x db.SchemaObject) bool { return x.Kind == ofConstraint }) {
		for i, t := range inSchema(from, to) {
			at := slices.IndexFunc(from.Tables, func(o db.TableDef) bool { return o.Name == t.Name })
			if at < 0 {
				continue
			}
			as, is := map[string]string{}, align(from.Tables[at], t)
			for k, fk := range to.Tables[i].ForeignKeys {
				as[fk.Name] = is.ForeignKeys[k].Name
			}
			for k, c := range to.Tables[i].Checks {
				as[c.Name] = is.Checks[k].Name
			}
			for k, x := range b {
				if name := as[x.Name]; x.Kind == ofConstraint && x.Table == t.Name && name != "" {
					b[k].Name = name
				}
			}
		}
	}
	for _, t := range to.Tables {
		at := slices.IndexFunc(from.Tables, func(o db.TableDef) bool { return o.Name == t.Name })
		made := at < 0 || len(keyColumns(&t)) > 0 && !sameList(keyColumns(&from.Tables[at]), keyColumns(&t)) // the plan makes the primary key as it is in to
		pkOf := func(x db.SchemaObject, t *db.TableDef) bool {
			return x.Kind == "index settings" && x.Table == t.Name && !strings.Contains(x.Def, "DISABLED") && has(t.Indexes, func(ix db.Index) bool { return ix.Primary && ix.Name == x.Name })
		}
		if made {
			b = slices.DeleteFunc(b, func(x db.SchemaObject) bool { return pkOf(x, &t) })
		}
		if at < 0 {
			continue
		}
		o := &from.Tables[at]
		if made {
			a = slices.DeleteFunc(a, func(x db.SchemaObject) bool { return pkOf(x, o) })
		}
		say := func(objs []db.SchemaObject, name, as, kind string) {
			for i := range objs {
				if x := &objs[i]; x.Kind == "index settings" && x.Table == t.Name && x.Name == name {
					if x.Name = as; kind != "" {
						x.Def = strings.TrimSuffix(kind+", "+x.Def, ", ")
					}
					return
				}
			}
		}
		for i, ix := range alignUnique(o, &t) {
			if kindOf(ix) != kindOf(t.Indexes[i]) {
				say(b, t.Indexes[i].Name, ix.Name, kindOf(t.Indexes[i]))
				continue
			}
			for _, ox := range o.Indexes {
				if ix.Primary && ox.Primary && !has(t.Indexes, func(x db.Index) bool { return x.Name == ox.Name }) {
					say(b, ix.Name, ox.Name, "")
				} else if !ix.Primary && !ox.Primary && ix.Name == ox.Name {
					was, is := kindOf(ox), kindOf(ix)
					if was == "" || is == "" || was == is || !sameList(ox.Columns, ix.Columns) {
						was, is = "", ""
					}
					say(a, ox.Name, ox.Name, was)
					say(b, t.Indexes[i].Name, ix.Name, is)
				}
			}
		}
	}
	return a, b
}

// anySchema is a definition without the name of its schema, also inside of a function's body, so that two can be compared.
func anySchema(def, schema string) string {
	if schema == "" || !strings.Contains(def, schema) {
		return def
	}
	quoted := `"` + strings.ReplaceAll(schema, `"`, `""`) + `"`
	either := `(?:` + regexp.QuoteMeta(quoted) + `|` + regexp.QuoteMeta(schema) + `|` + regexp.QuoteMeta("`"+schema+"`") + `|\[` + regexp.QuoteMeta(schema) + `\])`
	def = regexp.MustCompile(`(^|[^\w".$`+"`"+`\]])`+either+`\.`).ReplaceAllString(def, "${1}")
	return strings.ReplaceAll(def, "'"+schema+"'", "''")
}
