package postgres

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"manydb/internal/db"
)

const crdbIdent = `"(?:[^"]|"")+"`

var (
	crdbDropped = regexp.MustCompile(`^(?:ALTER TABLE .+ DROP CONSTRAINT |DROP INDEX (?:` + crdbIdent + `\.)?)(` + crdbIdent + `)$`)
	crdbLast    = regexp.MustCompile(`(?:` + crdbIdent + `\.)?` + crdbIdent + `$`)
	crdbRenamed = regexp.MustCompile(`^(ALTER TABLE .+ RENAME CONSTRAINT |ALTER INDEX (?:` + crdbIdent + `\.)?)(` + crdbIdent + `)( (?:RENAME )?TO )(` + crdbIdent + `)$`)
	crdbAdded   = regexp.MustCompile(`^(ALTER TABLE .+? ADD CONSTRAINT |CREATE (?:UNIQUE )?INDEX )(` + crdbIdent + `) `)
	crdbRefs    = regexp.MustCompile(`^ALTER TABLE .* FOREIGN KEY \(.*\) REFERENCES ((?:` + crdbIdent + `\.)?` + crdbIdent + `) \(`)
)

// crdbAlter is planAlter for a server that checks a new constraint against the rows only after the COMMIT, where the drop of the
// one it replaces is done already, that gives no name free before that, and that drops a unique constraint in no transaction.
// When a plan both drops and adds indexes or foreign keys, those come after the transaction, one by one: the new ones under a
// name of their own where theirs is taken, then the drops, then the names. Each has an Undo, so a refused one leaves all of them
// as they were. rebuild plans a change that needs a new table, nil where none is.
func crdbAlter(old, new *db.TableDef, cons map[string]constraint, pk constraint, rebuild func(o, n *db.TableDef) ([]db.Statement, error)) ([]db.Statement, error) {
	plan := rebuild
	if plan == nil {
		plan = func(o, n *db.TableDef) ([]db.Statement, error) { return planAlter(o, n, cons, pk) }
	}
	columns, was, now := crdbStages(old, new, func(index string) bool { _, ok := cons[index]; return ok && rebuild == nil })
	keys, err := planAlter(was, now, cons, constraint{})
	if err != nil {
		return nil, err
	}
	adds, drops, unique := false, false, false
	for _, st := range keys {
		m := crdbDropped.FindStringSubmatch(st.Text)
		adds, drops = adds || crdbAdded.MatchString(st.Text), drops || m != nil
		unique = unique || m != nil && rebuild == nil && strings.HasPrefix(st.Text, "ALTER") && slices.ContainsFunc(was.Indexes, func(x db.Index) bool { return ident(x.Name) == m[1] })
	}
	if !unique && !(adds && drops) {
		return plan(old, new)
	}
	body, err := plan(old, columns)
	if err != nil {
		return nil, err
	}
	steps, err := crdbSteps(keys, was, cons)
	return append(body, steps...), err
}

// crdbStages cuts a change in two: old to columns has all but the indexes and foreign keys, was to now has those. later says
// that an index can only be dropped in the second part.
func crdbStages(old, new *db.TableDef, later func(index string) bool) (columns, was, now *db.TableDef) {
	o, n := db.FollowRenames(old, new)
	// what names a dropped column and is changed for it goes before the column does
	names := func(texts ...string) bool {
		return slices.ContainsFunc(old.Columns, func(c db.Column) bool {
			return !slices.ContainsFunc(new.Columns, func(x db.Column) bool { return x.OrigName == c.Name }) && slices.ContainsFunc(texts, func(t string) bool {
				base, _ := db.KeyPart(t)
				return base == c.Name || !isColumn(old, base) && slices.Contains(strings.FieldsFunc(t, func(r rune) bool { return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) }), c.Name)
			})
		})
	}
	toSelf := func(fk db.ForeignKey) bool {
		return fk.RefTable == old.Name && (fk.RefSchema == "" || fk.RefSchema == old.Schema)
	}
	self := func(d *db.TableDef) { // the keys come after the rename of the table
		for i, fk := range d.ForeignKeys {
			if toSelf(fk) {
				d.ForeignKeys[i].RefTable = new.Name
			}
		}
	}
	c := *n
	c.Indexes, c.ForeignKeys = nil, nil
	for i, x := range old.Indexes {
		stays := slices.ContainsFunc(n.Indexes, func(y db.Index) bool { return y.Name == x.Name && indexEqual(o.Indexes[i], y) })
		if x.Primary || stays || later(x.Name) || !names(append(slices.Clone(x.Columns), x.Condition, x.Options)...) {
			c.Indexes = append(c.Indexes, o.Indexes[i])
		}
	}
	for i, x := range old.ForeignKeys {
		stays := slices.ContainsFunc(n.ForeignKeys, func(y db.ForeignKey) bool { return y.Name == x.Name && fkEqual(o.ForeignKeys[i], y) })
		if stays || !names(x.Columns...) && !(toSelf(x) && names(x.RefColumns...)) {
			c.ForeignKeys = append(c.ForeignKeys, o.ForeignKeys[i])
		}
	}
	w, l := c, *n
	w.ForeignKeys, l.ForeignKeys = slices.Clone(c.ForeignKeys), slices.Clone(n.ForeignKeys)
	self(&w)
	self(&l)
	w.Columns = slices.Clone(n.Columns)
	for i, x := range w.Columns {
		w.Columns[i].OrigName = x.Name
	}
	l.Columns = w.Columns
	return &c, &w, &l
}

func crdbSteps(keys []db.Statement, was *db.TableDef, cons map[string]constraint) ([]db.Statement, error) {
	var early, adds, drops, late, names []db.Statement
	taken, dropped := map[string]bool{}, map[string]bool{}
	for _, x := range was.Indexes {
		taken[ident(x.Name)] = true
	}
	for _, x := range was.ForeignKeys {
		taken[ident(x.Name)] = true
	}
	for _, st := range keys {
		if m := crdbDropped.FindStringSubmatch(st.Text); m != nil {
			dropped[m[1]] = true
			back, err := crdbPutBack(st.Text, was, cons)
			if err != nil {
				return nil, err
			}
			drops = append(drops, db.Statement{Text: strings.TrimSuffix(st.Text, crdbLast.FindString(st.Text)) + "IF EXISTS " + crdbLast.FindString(st.Text), Undo: back}) // a dropped column may have taken it along
		}
	}
	for _, st := range keys {
		if m := crdbRenamed.FindStringSubmatch(st.Text); m != nil {
			if st.Undo = m[1] + m[4] + m[3] + m[2]; dropped[m[4]] {
				late = append(late, st)
				continue
			}
			early = append(early, st)
			delete(taken, m[2])
			taken[m[4]] = true
		}
	}
	for _, st := range keys {
		if crdbDropped.MatchString(st.Text) || crdbRenamed.MatchString(st.Text) {
			continue
		}
		m := crdbAdded.FindStringSubmatch(st.Text)
		if m == nil { // without a name
			adds = append(adds, st)
			continue
		}
		name, tbl := m[2], qname(was.Schema, was.Name)
		if taken[name] {
			for name = strings.TrimSuffix(m[2], `"`) + `_manydb_new"`; taken[name]; {
				name = strings.TrimSuffix(name, `"`) + `_"`
			}
			st.Text = m[1] + name + st.Text[len(m[1])+len(m[2]):]
			from, to := "ALTER TABLE "+tbl+" RENAME CONSTRAINT ", " TO "
			if strings.HasPrefix(m[1], "CREATE") {
				from, to = "ALTER INDEX "+ident(was.Schema)+".", " RENAME TO "
			}
			names = append(names, db.Statement{Text: from + name + to + m[2], Undo: from + m[2] + to + name})
		}
		taken[name] = true
		if st.Undo = "ALTER TABLE " + tbl + " DROP CONSTRAINT " + name; strings.HasPrefix(m[1], "CREATE") {
			st.Undo = "DROP INDEX " + ident(was.Schema) + "." + name
		}
		adds = append(adds, st)
	}
	out := slices.Concat(early, adds, drops, late, names)
	for i := range out {
		out[i].Display = out[i].Text + crdbAfterCommit
	}
	return out, nil
}

// crdbPutBack is the statement that makes what drop drops: the one step from the table without it.
func crdbPutBack(drop string, was *db.TableDef, cons map[string]constraint) (string, error) {
	without := func(ix, fk int) *db.TableDef {
		t := *was
		if ix >= 0 {
			t.Indexes = slices.Delete(slices.Clone(was.Indexes), ix, ix+1)
		} else {
			t.ForeignKeys = slices.Delete(slices.Clone(was.ForeignKeys), fk, fk+1)
		}
		return &t
	}
	var tries []*db.TableDef
	for i := range was.Indexes {
		tries = append(tries, without(i, -1))
	}
	for i := range was.ForeignKeys {
		tries = append(tries, without(-1, i))
	}
	for _, t := range tries {
		if st, err := planAlter(was, t, cons, constraint{}); err != nil || len(st) != 1 || st[0].Text != drop {
			continue
		}
		if st, err := planAlter(t, was, cons, constraint{}); err == nil && len(st) == 1 {
			return st[0].Text, nil
		}
	}
	return "", fmt.Errorf("no way to put back what this drops, so it is not planned: %s", drop)
}

// crdbReferenced lists the tables that new foreign keys point to: they are locked against that too.
func crdbReferenced(body []db.Statement) []string {
	var out []string
	for _, st := range body {
		if m := crdbRefs.FindStringSubmatch(st.Text); m != nil && !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

// crdbIndexDetails is indexDetails for CockroachDB's definition text: it writes ASC, shows the hidden column of a hash-sharded
// index among the columns, and gives no text at all for an index that is still being made.
func crdbIndexDetails(ix *db.Index, isCol []bool, def string) {
	if len(ix.Columns) == len(isCol) && len(isCol) > 1 && crdbShard(ix.Columns[0]) {
		ix.Columns, isCol = ix.Columns[1:], isCol[1:]
	}
	indexDetails(ix, isCol, strings.TrimSuffix(def, " WHERE ("+ix.Condition+")"))
	for i, c := range ix.Columns {
		ix.Columns[i] = strings.TrimSuffix(c, " ASC")
	}
}
