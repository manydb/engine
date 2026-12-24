// struct_carry.go: A structure draft of a table that was changed meanwhile: what is different, and the draft made again on the
// table as it is now. The rules and the words are those of carryOver in web/src/utils/tabledef.ts (TestParityCarryOver).

package ui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
)

// tableMoved is why a structure draft is not planned: the table is not the one it was made on any more. now is the table as it is.
type tableMoved struct{ now structureLoadedMsg }

func (e *tableMoved) Error() string { return "the table was changed meanwhile" }

// liveStructure reads ref again and gives a tableMoved when it is not what was says.
func liveStructure(sess db.Session, ref db.ObjRef, was structureLoadedMsg) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	d, err := loadDef(ctx, sess, ref)
	switch {
	case err != nil:
		return err
	case len(d.Columns) == 0 && len(was.cols) > 0:
		return fmt.Errorf("%s is not there any more: it was dropped or renamed", ref.Name)
	}
	now := structureLoadedMsg{cols: d.Columns, idxs: d.Indexes, fks: d.ForeignKeys, trgs: was.trgs}
	if len(changedMeanwhile(was, now)) == 0 {
		return nil
	}
	if sess.Caps().Triggers {
		now.trgs, _ = sess.Triggers(ctx, ref)
	}
	return &tableMoved{now}
}

// reading is a copy of what the draft was made on, to compare off the UI loop.
func (t *tableTab) reading() structureLoadedMsg {
	m := t.loaded
	m.cols = slices.Clone(m.cols) // other tabs of the table share them
	return m
}

// part is a column, an index or a foreign key as far as a draft can hold it.
type part struct{ key, name, says string }

func parts(m structureLoadedMsg) (cols, idx, fks []part) {
	for _, c := range m.cols {
		cols = append(cols, part{c.Name, c.Name, fmt.Sprintf("%q", []string{strings.TrimSpace(c.Type), yesNo(c.Nullable), strings.TrimSpace(c.Default), yesNo(c.PK), strings.TrimSpace(c.Extra)})})
	}
	for _, x := range m.idxs {
		if !x.Primary {
			idx = append(idx, part{x.Name, x.Name, fmt.Sprintf("%q", append(slices.Clone(x.Columns), yesNo(x.Unique), x.Algorithm, strings.TrimSpace(x.Condition), x.Options))})
		}
	}
	for _, f := range m.fks {
		fks = append(fks, part{fkID(f), cmp.Or(f.Name, "without a name"), fkSays(f)})
	}
	return cols, idx, fks
}

func fkSays(f db.ForeignKey) string {
	return fmt.Sprintf("%q %q %q", f.Columns, f.RefColumns, []string{f.RefSchema, f.RefTable, orDefault(f.OnUpdate, "NO ACTION"), orDefault(f.OnDelete, "NO ACTION"), f.Options})
}

// fkID is what a foreign key is found by in another reading. SQLite's have no name: such a key is what it says.
func fkID(f db.ForeignKey) string { return cmp.Or(f.Name, "\x00"+fkSays(f)) }

// changedMeanwhile says what is different between two readings of a table.
func changedMeanwhile(was, now structureLoadedMsg) (out []string) {
	ac, ai, af := parts(was)
	bc, bi, bf := parts(now)
	for _, l := range []struct {
		what string
		a, b []part
	}{{"column", ac, bc}, {"index", ai, bi}, {"foreign key", af, bf}} {
		in := func(l []part, key string) int { return slices.IndexFunc(l, func(p part) bool { return p.key == key }) }
		for _, p := range l.b {
			if i := in(l.a, p.key); i < 0 {
				out = append(out, l.what+" "+p.name+" is new")
			} else if l.a[i].says != p.says {
				out = append(out, l.what+" "+p.name+" is another one")
			}
		}
		for _, p := range l.a {
			if in(l.b, p.key) < 0 {
				out = append(out, l.what+" "+p.name+" is gone")
			}
		}
	}
	if len(out) == 0 && !slices.Equal(ac, bc) {
		return []string{"its columns have another order"}
	}
	return out
}

// checkMoved looks whether a write from somewhere else changed the table under the unsent draft of t; the footer then says so.
func (t *tableTab) checkMoved() tea.Cmd {
	if t.ws.elsewhere() != nil {
		return nil // sending the draft looks again
	}
	sess, ref, was, seq := t.ws.sess, t.ref, t.reading(), t.structSeq
	return t.ws.liveCmd(func() func() tea.Cmd {
		var moved *tableMoved
		errors.As(liveStructure(sess, ref, was), &moved)
		return func() tea.Cmd {
			switch {
			case t.structSeq != seq || t.closed || t.ws.sends(t): // read again since, by its own commit perhaps
			case moved != nil && !t.structPending():
				return t.takeStructure(moved.now)
			case moved != nil:
				t.moved = &moved.now
			default:
				t.moved = nil // it was changed back
			}
			return nil
		}
	})
}

// askCarry asks what becomes of the draft of t; nothing is sent either way.
func (t *tableTab) askCarry(now structureLoadedMsg) tea.Cmd {
	t.moved = &now
	list := changedMeanwhile(t.loaded, now)
	what := strings.Join(list, ", ")
	if len(list) > 4 {
		what = fmt.Sprintf("%s and %d more", strings.Join(list[:3], ", "), len(list)-3)
	}
	title, lines := "The table was changed meanwhile", []string{"The table was changed meanwhile: " + what + ". Your draft is kept, but it was made on the table as it was."}
	if t.sentPart { // then the change is, or may be, the user's own
		title, lines[0] = "The table is not the one your draft was made on", "The table is not the one your draft was made on: "+what+". The last commit failed and may have saved a part of your changes."
	}
	do := func(f func() tea.Cmd) func() tea.Cmd {
		return func() tea.Cmd {
			if why := t.notNow(); why != "" {
				return t.ws.a.say("%s; your draft is as it was", why)
			}
			return f()
		}
	}
	t.ws.a.push(&textViewDlg{title: title, lines: append(lines, "",
		"c   Carry my changes over: they are made again on the table as it is now. Nothing is sent.",
		"d   Discard my changes: the table is shown as it is now."),
		actions: []viewAction{{Key: "d", Label: "d: discard", Do: do(func() tea.Cmd {
			if n := t.structEdits(); n > 1 {
				return t.ws.askDiscard(n, func() tea.Cmd { return t.discardMoved(now) })
			}
			return t.discardMoved(now)
		})}, {Key: "c", Label: "c: carry over", Do: do(func() tea.Cmd { return t.carryDraft(now) })}}})
	return nil
}

// discardMoved throws the draft away and shows the table as it is now.
func (t *tableTab) discardMoved(now structureLoadedMsg) tea.Cmd {
	t.ws.dropPlan(t)
	return tea.Batch(t.takeStructure(now), t.ws.a.did("changes discarded"))
}

// carryDraft puts the draft on the table as it is now, and says which changes did not come along or meet one of the other side.
func (t *tableTab) carryDraft(now structureLoadedMsg) tea.Cmd {
	left, both, cmd := t.carryOver(now)
	var lines []string
	if len(left) > 0 {
		lines = append(lines, "Not carried over, because it is gone from the table: your change of "+strings.Join(left, ", ")+".")
	}
	if len(both) > 0 {
		lines = append(lines, "Changed by you and in the table: "+strings.Join(both, ", ")+". Your version is in the draft.")
	}
	if len(lines) > 0 { // too much to read in a line that goes away
		t.ws.a.push(&textViewDlg{title: "Your changes were carried over", lines: append(lines, "", "Nothing was sent yet.")})
		return cmd
	}
	return tea.Batch(cmd, t.ws.a.did("your changes were carried over: commit sends them"))
}

// carryOver makes the draft a draft of the table now: what the user changed is changed there too, and what changed on the server
// is taken. left names the changes that have no place any more; both those that change what the server changed as well (they win).
func (t *tableTab) carryOver(now structureLoadedMsg) (left, both []string, cmd tea.Cmd) {
	was, cols, idx, drafts := t.loaded, t.structGrid, t.idxGrid, t.fkDrafts()
	cmd = t.takeStructure(now)

	l, b, moved := carryRows(cols, t.structGrid, colNames(was.cols), "column")
	left, both = append(left, l...), append(both, b...)
	if g := t.structGrid; !t.ws.caps.ReorderColumns && len(g.Rows) > 0 { // the server adds a column at the end (structAdd)
		at := g.Rows[g.row]
		slices.SortStableFunc(g.Rows, func(a, b *gridRow) int { return boolInt(a.State == rowNew) - boolInt(b.State == rowNew) })
		g.row = slices.Index(g.Rows, at)
		g.scroll()
	}
	next := int64(len(now.cols))
	for i, r := range t.structGrid.Rows { // the # column: the place after a move, the next number for a new row
		switch {
		case moved:
			t.structGrid.own(i).Cur[scNum] = int64(i + 1)
		case r.State == rowNew:
			next++
			t.structGrid.own(i).Cur[scNum] = next
		}
	}

	// a column that the draft knew and the table does not have any more takes what the draft puts on it along
	has, gone, rowOf := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, r := range t.structGrid.Rows {
		has[fkKey(r)], has[nameCell(r, scName)], rowOf[fkKey(r)] = true, true, true
	}
	for _, r := range cols.Rows {
		for _, n := range []string{fkKey(r), nameCell(r, scName)} {
			gone[n] = !has[n]
		}
	}
	lost := func(entry string) bool {
		base, _ := db.KeyPart(entry)
		return gone[entry] || gone[base]
	}
	l, b, _ = carryRows(idx, t.idxGrid, idxNames(was.idxs), "index")
	left = append(left, l...)
	known := func(n string) bool { return has[n] || gone[n] }
	kept := t.idxGrid.Rows[:0:0]
	for _, r := range t.idxGrid.Rows {
		if r.State != rowDeleted && r.Dirty[icCols] && slices.ContainsFunc(db.SplitKeys(cellStr(r.Cur[icCols]), known), lost) {
			name := cellStr(r.Cur[icName])
			if r.State == rowNew {
				left = append(left, "index "+name)
				continue
			}
			orig := cellStr(r.Orig[icName])
			left, b = append(left, "index "+orig), slices.DeleteFunc(b, func(s string) bool { return s == "index "+orig })
			r = &gridRow{Orig: r.Orig, Cur: r.Orig, Meta: r.Meta} // the table's own
		}
		kept = append(kept, r)
	}
	t.idxGrid.Rows = kept
	t.idxGrid.row = clamp(t.idxGrid.row, 0, len(kept)-1)
	both = append(both, b...)

	if t.ws.caps.ForeignKeys {
		var here []fkDraft // a new key hangs on the row of its column
		for _, f := range drafts {
			if at := slices.IndexFunc(cols.Rows, func(r *gridRow) bool { return f.isNew && fkKey(r) == f.Columns[0] }); at >= 0 && !rowOf[f.Columns[0]] {
				left = append(left, "foreign key on "+nameCell(cols.Rows[at], scName))
				continue
			}
			here = append(here, f)
		}
		fks, l, b := carryFKs(here, was.fks, t.fkDrafts())
		left, both = append(left, l...), append(both, b...)
		t.setFKs(fks)
	}
	t.structGrid.undo = nil // the draft starts here
	return left, both, cmd
}

func colNames(cols []db.Column) (out []string) {
	for _, c := range cols {
		out = append(out, c.Name)
	}
	return out
}

func idxNames(idxs []db.Index) (out []string) {
	for _, x := range idxs {
		if !x.Primary {
			out = append(out, x.Name)
		}
	}
	return out
}

// carryRows makes the edits of the grid from in the grid to, which holds the same table read later. was is the order from was read
// in; moved says that the user has moved rows of it.
func carryRows(from, to *Grid, was []string, what string) (left, both []string, moved bool) {
	orig := func(r *gridRow) string { m, _ := r.Meta.(colMeta); return m.orig }
	edited := func(r *gridRow) (cols []int) {
		for _, c := range slices.Sorted(maps.Keys(r.Dirty)) {
			if to.Cols[c].Name != "foreign_key" { // drawn from the list of keys (carryFKs)
				cols = append(cols, c)
			}
		}
		return cols
	}
	to.untouched = false
	rows, mine := map[string]*gridRow{}, map[string]*gridRow{}
	var theirs, ours []string
	for i, r := range from.Rows {
		key := "o" + orig(r)
		if r.State == rowNew {
			c := *r // its own cells: they are drawn anew
			c.Cur, c.Dirty = slices.Clone(r.Cur), maps.Clone(r.Dirty)
			key = fmt.Sprintf("+%d", i)
			rows[key] = &c
		}
		mine[key], ours = r, append(ours, key)
	}
	for i, r := range to.Rows {
		key, name := "o"+orig(r), cellStr(r.Cur[1])
		if what == "index" {
			name = cellStr(r.Cur[icName])
		}
		if my := mine[key]; my != nil && (my.State != rowClean || len(edited(my)) > 0) {
			r = to.own(i)
			r.State = my.State
			clash := false
			for _, c := range edited(my) {
				same := sameValue(my.Cur[c], r.Orig[c])
				clash = clash || !same && !sameValue(my.Orig[c], r.Orig[c])
				if r.Cur[c] = my.Cur[c]; !same {
					r.Dirty[c] = true
				}
			}
			if clash {
				both = append(both, what+" "+name)
			}
		}
		rows[key], theirs = r, append(theirs, key)
	}
	for _, key := range ours {
		if r := mine[key]; rows[key] == nil && r.State != rowDeleted && len(edited(r)) > 0 {
			left = append(left, what+" "+orig(r))
		}
	}

	// the order of the server, unless the user has moved rows; what the other side does not have goes behind the row it stood behind
	var a, b []string
	for _, n := range was {
		if mine["o"+n] != nil {
			a = append(a, "o"+n)
		}
	}
	for _, key := range ours {
		if key[0] == 'o' {
			b = append(b, key)
		}
	}
	order, others := theirs, ours
	if moved = !slices.Equal(a, b); moved {
		order, others = ours, theirs
	}
	order = slices.DeleteFunc(slices.Clone(order), func(key string) bool { return rows[key] == nil })
	for i, key := range others {
		if rows[key] == nil || slices.Contains(order, key) {
			continue
		}
		at := 0
		for _, before := range others[:i] {
			if n := slices.Index(order, before); n >= 0 {
				at = n + 1
			}
		}
		order = slices.Insert(order, at, key)
	}
	cursor := ""
	if from.row < len(ours) {
		cursor = ours[from.row]
	}
	to.Rows = to.Rows[:0:0]
	for _, key := range order {
		to.Rows = append(to.Rows, rows[key])
	}
	to.grow(to.Rows...)
	to.W, to.H = from.W, from.H
	to.row, to.col = max(0, slices.Index(order, cursor)), clamp(from.col, 0, max(0, len(to.Cols)-1))
	to.scroll()
	return left, both, moved
}

// carryFKs is carryRows for the foreign keys: d is the draft of was, now the keys of the table as it is.
func carryFKs(d []fkDraft, was []db.ForeignKey, now []fkDraft) (out []fkDraft, left, both []string) {
	out = slices.Clone(now)
	for i, f := range d {
		if f.isNew {
			out = append(out, f)
			continue
		}
		old, name := was[i], "foreign key "+cmp.Or(f.Name, "without a name")
		if !f.gone && fkSays(f.ForeignKey) == fkSays(old) {
			continue
		}
		at := slices.IndexFunc(now, func(n fkDraft) bool { return fkID(n.ForeignKey) == fkID(old) })
		if at < 0 {
			if !f.gone {
				left = append(left, name)
			}
			continue
		}
		n, clash := &out[at], false
		n.gone = f.gone
		take := func(old, mine, theirs string, set func()) {
			if mine != old {
				clash = clash || theirs != old && theirs != mine
				set()
			}
		}
		table := func(k db.ForeignKey) string { return k.RefSchema + "\x00" + k.RefTable }
		take(table(old), table(f.ForeignKey), table(n.ForeignKey), func() { n.RefSchema, n.RefTable = f.RefSchema, f.RefTable })
		take(strings.Join(old.RefColumns, "\x00"), strings.Join(f.RefColumns, "\x00"), strings.Join(n.RefColumns, "\x00"), func() { n.RefColumns = f.RefColumns })
		act := func(s string) string { return orDefault(s, "NO ACTION") }
		take(act(old.OnUpdate), act(f.OnUpdate), act(n.OnUpdate), func() { n.OnUpdate = f.OnUpdate })
		take(act(old.OnDelete), act(f.OnDelete), act(n.OnDelete), func() { n.OnDelete = f.OnDelete })
		if clash {
			both = append(both, name)
		}
	}
	return out, left, both
}
