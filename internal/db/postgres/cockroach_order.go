package postgres

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"manydb/internal/db"
)

const crdbIdent = `"(?:[^"]|"")+"`

var (
	crdbFirst   = regexp.MustCompile(`^` + crdbIdent)
	crdbDropped = regexp.MustCompile(`^(?:ALTER TABLE .+ DROP CONSTRAINT |DROP INDEX (?:` + crdbIdent + `\.)?)(` + crdbIdent + `)$`)
	crdbRenamed = regexp.MustCompile(`^(ALTER TABLE .+ RENAME CONSTRAINT |ALTER INDEX (?:` + crdbIdent + `\.)?)(` + crdbIdent + `)( (?:RENAME )?TO )(` + crdbIdent + `)$`)
	crdbAdded   = regexp.MustCompile(`^(ALTER TABLE .+? ADD CONSTRAINT |CREATE (?:UNIQUE )?INDEX )(` + crdbIdent + `) `)
	crdbRefs    = regexp.MustCompile(`^ALTER TABLE .* FOREIGN KEY \(.*\) REFERENCES ((?:` + crdbIdent + `\.)?` + crdbIdent + `) \(`)
)

// crdbBefore marks, in the preview, the steps of crdbAlter.
const crdbBefore = " /* runs by itself, before the rest: the server checks the rows only after a commit */"

// crdbAlter is planAlter for a server that checks the rows only after the COMMIT, when what else was in the transaction is done
// and the values of a dropped column are gone, that gives no name free before that, and that drops a unique constraint in no
// transaction. A plan that has more than what the server takes back by itself is cut in two. First, one by one and each with an
// Undo, everything the rows can refuse and what it needs. Then, in one transaction, the rest: it can only be refused before its
// COMMIT. A refused change so leaves the table as it was.
func crdbAlter(old, new *db.TableDef, cons map[string]constraint, pk constraint) ([]db.Statement, error) {
	plan, err := planAlter(old, new, cons, pk)
	if err != nil || !crdbInSteps(plan, old, new, cons, pk) {
		return plan, err
	}
	mid, was := crdbMiddle(old, new)
	if plan, err = planAlter(old, mid, cons, pk); err != nil {
		return nil, err
	}
	tbl := "ALTER TABLE " + qname(old.Schema, old.Name) + " "
	var steps, keys, last []db.Statement
	step := func(text, undo string) { steps = append(steps, db.Statement{Text: tbl + text, Undo: tbl + undo}) }
	for _, r := range db.RenameOrder(mid) {
		step("RENAME COLUMN "+ident(r[0])+" TO "+ident(r[1]), "RENAME COLUMN "+ident(r[1])+" TO "+ident(r[0]))
	}
	added := map[string]string{}
	for _, c := range mid.Columns {
		if c.OrigName == "" {
			added[tbl+"ADD COLUMN "+newColumnSQL(c)] = ident(c.Name)
		}
	}
	noKey, newKey := tbl+"DROP CONSTRAINT "+ident(pkName(old, pk)), ""
	for _, st := range plan {
		clause, _ := strings.CutPrefix(st.Text, tbl)
		switch {
		case strings.HasPrefix(clause, "RENAME COLUMN ") || st.Text == noKey && len(pkOf(mid)) > 0:
		case crdbKey.MatchString(clause):
			newKey = clause
		case added[st.Text] != "":
			step(clause, "DROP COLUMN "+added[st.Text])
		case strings.HasPrefix(clause, "ALTER COLUMN ") && strings.HasSuffix(clause, " SET NOT NULL"):
			step(clause, strings.TrimSuffix(clause, "SET NOT NULL")+"DROP NOT NULL")
		case st.Text != noKey && (crdbDropped.MatchString(st.Text) || crdbRenamed.MatchString(st.Text) || crdbAdded.MatchString(st.Text)):
			keys = append(keys, st)
		default:
			last = append(last, st)
		}
	}
	if keys, err = crdbSteps(keys, was, cons); err != nil {
		return nil, err
	}
	if newKey == "" {
		steps = append(steps, keys...)
	} else if back := crdbOldKey(old, mid, pk); back != "" {
		step("DROP CONSTRAINT "+ident(pkName(old, pk))+", "+newKey, "DROP CONSTRAINT "+crdbKeyName(old, newKey)+", ADD "+back)
		steps = append(steps, keys...)
	} else { // the hidden key does not come back, so this is the last step
		if slices.ContainsFunc(plan, func(st db.Statement) bool { return st.Text == noKey }) {
			newKey = "DROP CONSTRAINT " + ident(pkName(old, pk)) + ", " + newKey
		}
		steps = append(append(steps, keys...), db.Statement{Text: tbl + newKey})
	}
	for i := range steps {
		steps[i].Display = steps[i].Text + crdbBefore
	}
	for _, generated := range []bool{true, false} { // in the order of planAlter
		for _, c := range mid.Columns[len(new.Columns):] {
			if strings.HasPrefix(c.Extra, "GENERATED ALWAYS AS (") == generated {
				last = append(last, stmt(tbl+"DROP COLUMN "+ident(c.Name)))
			}
		}
	}
	if new.Name != old.Name {
		last = append(last, stmt(tbl+"RENAME TO "+ident(new.Name)))
	}
	return append(steps, last...), nil
}

// crdbInSteps: the rows can refuse a part of plan, and the server would not take back all the rest with it. It does so with
// what is only added, and with a new primary key, which shares its transaction with nothing else.
func crdbInSteps(plan []db.Statement, old, new *db.TableDef, cons map[string]constraint, pk constraint) bool {
	tbl := "ALTER TABLE " + qname(old.Schema, old.Name) + " "
	empty := map[string]bool{} // new columns without a value: no row can stand against them
	for _, c := range new.Columns {
		if c.OrigName == "" && c.Nullable && c.Extra == "" && defOf(c) == "" {
			empty[tbl+"ADD COLUMN "+newColumnSQL(c)] = true
		}
	}
	unique := map[string]bool{}
	for _, c := range cons {
		unique[tbl+"DROP CONSTRAINT "+ident(c.name)] = true
	}
	risk, other, key := false, 0, 0
	for _, st := range plan {
		clause, _ := strings.CutPrefix(st.Text, tbl)
		switch {
		case unique[st.Text]:
			return true
		case crdbKey.MatchString(clause) || st.Text == tbl+"DROP CONSTRAINT "+ident(pkName(old, pk)):
			key++
			risk = risk || crdbKey.MatchString(clause)
		case empty[st.Text]:
		case strings.HasPrefix(clause, "ADD ") || strings.HasPrefix(clause, "CREATE ") || strings.HasPrefix(clause, "ALTER COLUMN ") && strings.HasSuffix(clause, " SET NOT NULL"):
			risk = true
		default:
			other++
		}
	}
	return risk && (other > 0 || key > 0 && key < len(plan))
}

// crdbMiddle is the table after the steps of crdbAlter: new under its old name, with the dropped columns still behind the
// others, out of the way of a new one of the same name. was is the table before them, with the column names of mid. A new
// index or foreign key without a name gets one, by which it can be taken back.
func crdbMiddle(old, new *db.TableDef) (mid, was *db.TableDef) {
	m := *new
	m.Name, m.Columns, m.PrimaryKey = old.Name, slices.Clone(new.Columns), pkOf(new)
	for _, c := range old.Columns {
		if slices.ContainsFunc(new.Columns, func(x db.Column) bool { return x.OrigName == c.Name }) {
			continue
		}
		c.OrigName, c.PK = c.Name, false
		for isColumn(&m, c.Name) || c.Name != c.OrigName && isColumn(old, c.Name) {
			c.Name += "_manydb_old"
		}
		m.Columns = append(m.Columns, c)
	}
	taken := map[string]bool{}
	for _, d := range []*db.TableDef{old, new} {
		for _, x := range d.Indexes {
			taken[x.Name] = true
		}
		for _, x := range d.ForeignKeys {
			taken[x.Name] = true
		}
	}
	name := func(cols []string, end string) string {
		base := old.Name
		for _, c := range cols {
			if c, _ = db.KeyPart(c); isColumn(&m, c) {
				base += "_" + c
			}
		}
		n := base + end
		for i := 1; taken[n]; i++ {
			n = fmt.Sprint(base, end, i)
		}
		taken[n] = true
		return n
	}
	m.Indexes, m.ForeignKeys = slices.Clone(new.Indexes), slices.Clone(new.ForeignKeys)
	for i, x := range m.Indexes {
		if x.Name == "" && !x.Primary {
			m.Indexes[i].Name = name(x.Columns, map[bool]string{true: "_key", false: "_idx"}[x.Unique])
		}
	}
	for i, x := range m.ForeignKeys {
		if x.Name == "" {
			m.ForeignKeys[i].Name = name(x.Columns, "_fkey")
		}
		if x.RefTable == new.Name && (x.RefSchema == "" || x.RefSchema == old.Schema) {
			m.ForeignKeys[i].RefTable = old.Name
		}
	}
	o, _ := db.FollowRenames(old, &m)
	w := m
	w.Indexes, w.ForeignKeys, w.Checks = o.Indexes, o.ForeignKeys, o.Checks
	w.Columns = slices.Clone(m.Columns)
	for i, c := range w.Columns {
		w.Columns[i].OrigName = c.Name
	}
	return &m, &w
}

var crdbKey = regexp.MustCompile(`^ADD (?:CONSTRAINT (` + crdbIdent + `) )?PRIMARY KEY \(`)

// crdbKeyName is the name of the primary key that clause adds.
func crdbKeyName(old *db.TableDef, clause string) string {
	if m := crdbKey.FindStringSubmatch(clause); m != nil && m[1] != "" {
		return m[1]
	}
	return ident(old.Name + "_pkey")
}

// crdbOldKey is the definition of old's primary key under the column names of mid; "" for the hidden one.
func crdbOldKey(old, mid *db.TableDef, pk constraint) string {
	cols, moved := pkOf(old), false
	for i, name := range cols {
		at := slices.IndexFunc(mid.Columns, func(c db.Column) bool { return c.OrigName == name })
		if at < 0 {
			return ""
		}
		if now := mid.Columns[at].Name; now != name {
			cols, moved = slices.Clone(cols), true
			cols[i] = now
		}
	}
	if len(cols) == 0 {
		return ""
	}
	name := pkName(old, pk)
	if pk.def != "" && !moved { // with its order and hash sharding
		return "CONSTRAINT " + ident(name) + " " + pk.def
	}
	return constraint{name: name, head: "PRIMARY KEY", tail: pk.tail}.sql(cols)
}

var crdbIndexRe = regexp.MustCompile(`^((?:DROP|ALTER) INDEX ` + crdbIdent + `\.)(` + crdbIdent + `(?: RENAME TO .*)?)$`)

// crdbOwnIndexes writes the indexes that plan drops and renames with their table: here two tables can each have one of the same
// name, and the server refuses the name alone then. plan has the table under its old name, which it changes last.
func crdbOwnIndexes(plan []db.Statement, t *db.TableDef) {
	own := func(text string) string {
		m := crdbIndexRe.FindStringSubmatch(text)
		if m == nil {
			return text
		}
		return m[1] + ident(t.Name) + "@" + m[2]
	}
	for i, st := range plan {
		plan[i].Text, plan[i].Undo = own(st.Text), own(st.Undo)
		if mark, ok := strings.CutPrefix(st.Display, st.Text); ok {
			plan[i].Display = plan[i].Text + mark
		}
	}
}

// crdbSteps orders the changes of indexes and foreign keys: the new ones under a name of their own where theirs is taken, then
// the drops, then the names. was is the table before them.
func crdbSteps(keys []db.Statement, was *db.TableDef, cons map[string]constraint) ([]db.Statement, error) {
	var early, adds, drops, late, names []db.Statement
	taken, dropped := map[string]bool{}, map[string]bool{}
	for _, x := range was.Indexes {
		taken[ident(x.Name)] = true
	}
	for _, x := range was.ForeignKeys {
		taken[ident(x.Name)] = true
	}
	for _, x := range was.Checks {
		taken[ident(x.Name)] = true
	}
	for _, st := range keys {
		if m := crdbDropped.FindStringSubmatch(st.Text); m != nil {
			dropped[m[1]] = true
			back, err := crdbPutBack(st.Text, was, cons)
			if err != nil {
				return nil, err
			}
			drops = append(drops, db.Statement{Text: st.Text, Undo: back})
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
	return slices.Concat(early, adds, drops, late, names), nil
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
	for i := range was.Checks {
		t := *was
		t.Checks = slices.Delete(slices.Clone(was.Checks), i, i+1)
		tries = append(tries, &t)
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
