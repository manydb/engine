package ui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
	"manydb/internal/keymap"
)

// structure grid columns
const (
	scNum = iota
	scName
	scType
	scNull
	scDefault
	scPK
	scExtra
	scFK
)

// index grid columns
const (
	icName = iota
	icUnique
	icCols
	icAlgo
	icCond
)

type colMeta struct {
	orig, opts string // opts: what the engine says about an index beyond the grid (db.Index.Options)
	id         int    // tells a new column with a foreign key apart (fkKey): its name may still change
}

// fkDraft is one foreign key of the structure grid: a loaded one, in place, or a new one at the end. The grid carries the
// list (Grid.extra), so that undo takes back an edit of a key together with its cells.
type fkDraft struct {
	db.ForeignKey
	isNew bool // Columns holds the fkKey of its column, not a name
	gone  bool
}

func (t *tableTab) fkDrafts() []fkDraft {
	d, _ := t.structGrid.extra.([]fkDraft)
	return d
}

// fksOf lists the keys (indexes into d) that the column with this fkKey is part of.
func fksOf(d []fkDraft, key string) (at []int) {
	for i, f := range d {
		if !f.gone && slices.Contains(f.Columns, key) {
			at = append(at, i)
		}
	}
	return at
}

// loadStructure fetches everything the Structure and Index views need in parallel, reusing cached
// columns; the DDL (several catalog queries on some engines) arrives separately so it never
// holds up the structure grid.
func (t *tableTab) loadStructure() tea.Cmd {
	ws, ref, caps := t.ws, t.ref, t.ws.caps
	cached := ws.meta[ref]
	t.cancelStructure() // a newer load replaces the old one; its late reply is dropped by seq
	t.structSeq++
	seq := t.structSeq
	main, c1 := ws.asyncCancel(t.id, func(ctx context.Context, sess db.Session) tea.Msg {
		var (
			m  = structureLoadedMsg{seq: seq}
			mu sync.Mutex
			wg sync.WaitGroup
		)
		run := func(f func() error) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if err := f(); err != nil {
					mu.Lock()
					if m.err == nil {
						m.err = err
					}
					mu.Unlock()
				}
			}()
		}
		if cached != nil {
			m.cols = cached
		} else {
			run(func() (err error) { m.cols, err = sess.Columns(ctx, ref); return })
		}
		if caps.Indexes {
			run(func() (err error) { m.idxs, err = sess.Indexes(ctx, ref); return })
		}
		if caps.ForeignKeys {
			run(func() error { m.fks, _ = sess.ForeignKeys(ctx, ref); return nil })
		}
		if caps.Triggers {
			run(func() error { m.trgs, _ = sess.Triggers(ctx, ref); return nil })
		}
		wg.Wait()
		return m
	})
	t.structCancel = []context.CancelFunc{c1}
	return tea.Batch(main, t.loadDDL())
}

func (t *tableTab) loadDDL() tea.Cmd {
	ref, seq := t.ref, t.structSeq
	cmd, cancel := t.ws.asyncCancel(t.id, func(ctx context.Context, sess db.Session) tea.Msg {
		d, err := sess.DDL(ctx, ref)
		return ddlLoadedMsg{seq: seq, ddl: d, err: err}
	})
	t.structCancel = append(t.structCancel, cancel)
	return cmd
}

// showStructure puts a reading of the structure in place; a draft is gone with it.
func (t *tableTab) showStructure(m structureLoadedMsg) {
	t.structLoaded, t.structErr = true, ""
	t.cols = mergeFKs(m.cols, m.fks)
	t.pruneHidden()
	t.ws.meta[t.ref] = t.cols
	t.buildStructure(m)
	t.applyCols()
}

// takeStructure is showStructure for one that another program or tab made: the DDL and the rows are read again too.
func (t *tableTab) takeStructure(m structureLoadedMsg) tea.Cmd {
	t.cancelStructure()
	t.structSeq++ // what is on its way is about the table as it was
	t.showStructure(m)
	cmds := []tea.Cmd{t.loadDDL()}
	if !t.keepsEdits() {
		cmds = append(cmds, t.load())
	}
	return tea.Batch(cmds...)
}

// composeDDL is the DDL view text: the loaded DDL plus the table's triggers. Those are comments to the last line: the text is
// copied and run as a script, where what a trigger calls may not be there yet.
func (t *tableTab) composeDDL() {
	t.ddl = t.ddlBase
	trgs := slices.DeleteFunc(slices.Clone(t.loaded.trgs), func(tr db.Trigger) bool { // SQLite: the script makes them itself
		text := strings.TrimRight(tr.Statement, "; \n")
		return strings.HasPrefix(strings.ToUpper(text), "CREATE") && strings.Contains(t.ddlBase, text)
	})
	if len(trgs) == 0 {
		return
	}
	extra := []string{"Triggers are comments here: what they call has to exist first. The table's trigger list has the statement of each."}
	for _, tr := range trgs {
		extra = append(extra, fmt.Sprintf("trigger %s: %s %s\n%s", tr.Name, tr.Timing, tr.Event, tr.Statement))
	}
	for _, x := range extra {
		t.ddl += "\n\n-- " + strings.NewReplacer("\r\n", "\n-- ", "\n", "\n-- ", "\r", "\n-- ").Replace(strings.TrimSpace(x))
	}
}

func yesNo(b bool) string {
	if b {
		return "YES"
	}
	return "NO"
}

func (t *tableTab) fkText(fk db.ForeignKey, col string) string {
	ref := ""
	for i, c := range fk.Columns {
		if c == col && i < len(fk.RefColumns) {
			ref = fk.RefColumns[i]
		}
	}
	return fmt.Sprintf("→ %s(%s)  upd:%s del:%s", t.fkTable(fk), ref, orDefault(fk.OnUpdate, "NO ACTION"), orDefault(fk.OnDelete, "NO ACTION"))
}

// typeChoices are the common column types offered by the Set Value menu, per engine.
func typeChoices(caps db.Capabilities) []string {
	if len(caps.Types) > 0 {
		return caps.Types
	}
	if ty := db.DefaultTypes(caps.Dialect); len(ty) > 0 {
		return ty
	}
	return db.DefaultTypes("postgres")
}

// dataTypes is the engine's own type list (db.DataTypesOf) with the static per-dialect list as fallback.
func (ws *Workspace) dataTypes() []string {
	if ws.sess != nil {
		if ty := db.DataTypesOf(ws.sess); len(ty) > 0 {
			return ty
		}
	}
	return typeChoices(ws.caps)
}

func (t *tableTab) buildStructure(m structureLoadedMsg) {
	t.loaded, t.moved, t.sentPart = m, nil, false
	var fks []fkDraft
	for _, fk := range m.fks {
		fks = append(fks, fkDraft{ForeignKey: fk})
	}
	pk := map[string]bool{}
	for _, c := range m.cols {
		pk[c.Name] = c.PK
	}
	var rows [][]any
	for i, c := range m.cols {
		var def any
		if c.HasDef || c.Default != "" {
			def = c.Default
		}
		rows = append(rows, []any{int64(i + 1), c.Name, c.Type, yesNo(c.Nullable), def, yesNo(c.PK), c.Extra, t.fkCell(fks, c.Name)})
	}
	sg := &Grid{Editable: !t.noDesign()}
	scols := []gridCol{{Name: "#"}, {Name: "column_name"}, {Name: "data_type"}, {Name: "is_nullable"}, {Name: "column_default"}, {Name: "primary_key"}, {Name: "extra"}}
	if t.ws.caps.ForeignKeys { // scFK is the last column; engines without foreign keys do not show it
		scols = append(scols, gridCol{Name: "foreign_key"})
	} else {
		for i := range rows {
			rows[i] = rows[i][:scFK]
		}
	}
	sg.SetData(scols, rows)
	sg.extra = fks
	for i, c := range m.cols {
		sg.Rows[i].Meta = colMeta{orig: c.Name}
	}
	types := t.ws.dataTypes()
	sg.NewRow = func() []any {
		return []any{int64(len(sg.Rows) + 1), "new_column", types[0], "YES", nil, "NO", "", nil}[:len(scols)] // no FK cell where the engine has none
	}
	t.structGrid = sg

	ig := &Grid{Editable: !t.noDesign() && t.ws.caps.Indexes}
	var irows [][]any
	var metas []colMeta
	for _, ix := range m.idxs {
		if ix.Primary {
			continue // the primary key is edited with the primary_key column
		}
		irows = append(irows, []any{ix.Name, yesNo(ix.Unique), db.JoinKeys(ix.Columns, t.hasCol), ix.Algorithm, ix.Condition})
		metas = append(metas, colMeta{orig: ix.Name, opts: ix.Options})
	}
	ig.SetData([]gridCol{{Name: "index_name"}, {Name: "is_unique"}, {Name: "column_name"}, {Name: "algorithm"}, {Name: "condition"}}, irows)
	for i := range metas {
		ig.Rows[i].Meta = metas[i]
	}
	ig.NewRow = func() []any {
		return []any{fmt.Sprintf("%s_idx%d", t.ref.Name, len(ig.Rows)+1), "NO", "", "", ""}
	}
	t.idxGrid = ig

	t.composeDDL()
	t.ddlTop = 0
}

func (t *tableTab) hasCol(name string) bool {
	return slices.ContainsFunc(t.loaded.cols, func(c db.Column) bool { return c.Name == name })
}

// noEdits: the rows of views cannot be edited, nor those of some engines or of the server's own tables, and nothing can on a read_only connection.
func (t *tableTab) noEdits() bool {
	return t.ref.Kind != db.KindTable || t.ws.caps.NoEdit || t.ws.conn.ReadOnly || t.system()
}

// noDesign is noEdits for the structure.
func (t *tableTab) noDesign() bool {
	return t.ref.Kind != db.KindTable || t.ws.caps.NoDesign || t.ws.conn.ReadOnly || t.system()
}

// system: the table is the server's own.
func (t *tableTab) system() bool { return db.SystemTables(t.ws.caps.Dialect, t.ref.Schema) }

func (t *tableTab) structPending() bool {
	return (t.structGrid != nil && t.structGrid.HasPending()) || (t.idxGrid != nil && t.idxGrid.HasPending()) || t.structReordered()
}

// ---- TableDef from the edited grids -----------------------------------------------------

func cellStr(v any) string {
	if v == nil || v == db.Null || v == db.Empty {
		return ""
	}
	return strings.TrimSpace(db.FormatValue(v))
}

// nameCell is a name as typed; one that was not touched keeps the blanks the server has at its ends.
func nameCell(r *gridRow, col int) string {
	if s, ok := r.Cur[col].(string); ok && r.State != rowNew {
		if m, ok := r.Meta.(colMeta); ok && m.orig == s {
			return s
		}
	}
	return cellStr(r.Cur[col])
}

func (t *tableTab) oldDef() *db.TableDef {
	if t.creating {
		return nil
	}
	m := t.loaded
	d := &db.TableDef{Schema: t.ref.Schema, Name: t.ref.Name}
	for _, c := range m.cols {
		c.OrigName = c.Name
		d.Columns = append(d.Columns, c)
		if c.PK {
			d.PrimaryKey = append(d.PrimaryKey, c.Name)
		}
	}
	for _, ix := range m.idxs {
		if !ix.Primary {
			d.Indexes = append(d.Indexes, ix)
		}
	}
	d.ForeignKeys = m.fks
	return d
}

// untyped: a loaded column without a type, which SQLite allows.
func untyped(r *gridRow) bool {
	return r.State != rowNew && r.Orig != nil && cellStr(r.Orig[scType]) == ""
}

func (t *tableTab) newDef() (*db.TableDef, error) {
	d := &db.TableDef{Schema: t.ref.Schema, Name: t.ref.Name}
	seen := map[string]bool{}
	live := map[string]string{} // the name of every column that still exists, by its fkKey
	for _, r := range t.structGrid.Rows {
		if r.State == rowDeleted {
			continue
		}
		name, typ := nameCell(r, scName), cellStr(r.Cur[scType])
		if name == "" || typ == "" && !untyped(r) {
			return nil, fmt.Errorf("every column needs a name and a data type")
		}
		if seen[name] { // exact: PostgreSQL has "ID" next to "id", and a server that does not says so itself
			return nil, fmt.Errorf("duplicate column name %q", name)
		}
		seen[name] = true
		live[fkKey(r)] = name
		c := db.Column{Name: name, Type: typ, Nullable: cellStr(r.Cur[scNull]) == "YES", Extra: cellStr(r.Cur[scExtra])}
		if r.State != rowNew {
			if m, ok := r.Meta.(colMeta); ok {
				c.OrigName = m.orig
			}
		}
		if def, ok := r.Cur[scDefault].(string); ok && strings.TrimSpace(def) != "" {
			c.Default, c.HasDef = strings.TrimSpace(def), true
		}
		if cellStr(r.Cur[scPK]) == "YES" {
			c.PK = true
			d.PrimaryKey = append(d.PrimaryKey, name)
		}
		d.Columns = append(d.Columns, c)
	}
	if len(d.Columns) == 0 {
		return nil, fmt.Errorf("a table needs at least one column")
	}
	for _, r := range t.idxGrid.Rows {
		if r.State == rowDeleted {
			continue
		}
		name := nameCell(r, icName)
		cols := db.SplitKeys(cellStr(r.Cur[icCols]), func(n string) bool { return seen[n] || t.hasCol(n) })
		if name == "" || len(cols) == 0 {
			return nil, fmt.Errorf("every index needs a name and at least one column")
		}
		ix := db.Index{Name: name, Columns: cols, Unique: cellStr(r.Cur[icUnique]) == "YES", Algorithm: strings.TrimSpace(cellStr(r.Cur[icAlgo])), Condition: strings.TrimSpace(cellStr(r.Cur[icCond]))}
		if r.State != rowNew { // keep the attributes the grid does not edit
			if m, ok := r.Meta.(colMeta); ok {
				ix.Options = m.opts
			}
		}
		d.Indexes = append(d.Indexes, ix)
	}
	for _, f := range t.fkDrafts() {
		if f.gone || slices.ContainsFunc(f.Columns, func(c string) bool { _, ok := live[c]; return !ok }) { // a deleted column takes its foreign keys with it
			continue
		}
		fk := f.ForeignKey
		if f.isNew {
			fk.Columns = []string{live[f.Columns[0]]}
		}
		d.ForeignKeys = append(d.ForeignKeys, fk)
	}
	return d, nil
}

// structDraft is a copy of the edited structure (nil: nothing was changed).
func (t *tableTab) structDraft() (*draft, error) {
	if t.structGrid == nil || !t.structLoaded {
		return nil, fmt.Errorf("the structure is still loading")
	}
	if !t.structPending() && !t.creating {
		return nil, nil
	}
	nd, err := t.newDef()
	if err != nil {
		return nil, err
	}
	sess, old, ref, was := t.ws.sess, t.oldDef(), t.ref, t.reading()
	return &draft{sess: sess, edits: [2]*db.TableDef{old, nd}, plan: func() ([]db.Statement, error) {
		if old != nil { // what the draft does not know the plan would drop or put back
			if err := liveStructure(sess, ref, was); err != nil {
				return nil, err
			}
		}
		return sess.PlanTable(old, nd)
	}}, nil
}

func (t *tableTab) commitStructure() tea.Cmd {
	if !t.structPending() && !t.creating {
		return t.ws.a.say("no structure changes")
	}
	if why := t.notNow(); why != "" {
		return t.ws.a.say("%s; wait before committing", why)
	}
	return t.ws.planEdits(t, true, "no structure changes")
}

func (t *tableTab) sendStructure(p *planJob, stmts []db.Statement) tea.Cmd {
	name := t.ref.Name
	send := func() tea.Cmd {
		return t.ws.executeLosing([]*tableTab{t}, p.tab, p.sess, p.stale, nil, stmts, func(err error) tea.Cmd {
			if err != nil {
				t.sentPart = t.sentPart || mayBeSaved(p.sess, stmts, err)
				return nil
			}
			t.creating = false
			t.discardStructure() // the server has the changes now: should the reload fail, a second commit must not send them again
			t.cols, t.structLoaded = nil, false
			t.ws.forget(&t.ref)
			return tea.Batch(t.ws.sb.load(), t.loadStructure(), t.load(), t.ws.rowsChanged(t, oneTable(t.ref)), t.ws.a.did("structure of %s saved", name))
		})
	}
	if t.creating || p.commit { // a commit has looked a moment ago (structDraft)
		return send()
	}
	ref, was := t.ref, t.reading()
	return t.ws.liveCmd(func() func() tea.Cmd { // the preview may have been open for long
		err := liveStructure(p.sess, ref, was)
		return func() tea.Cmd {
			var moved *tableMoved
			switch {
			case errors.As(err, &moved):
				return t.askCarry(moved.now)
			case err != nil:
				return t.ws.a.fail(err)
			}
			return send()
		}
	})
}

func (t *tableTab) discardStructure() {
	if t.creating {
		t.structGrid.DiscardPending()
		return
	}
	t.buildStructure(t.loaded)
}

// ---- views ------------------------------------------------------------------------------

func (t *tableTab) structView(th Theme, W, H int) string {
	if !t.structLoaded && !t.creating {
		return pad(th.Dim.Render("  loading structure…"), W, H)
	}
	if t.structErr != "" {
		return pad(th.Err.Render("  ✗ ")+t.structErr, W, H)
	}
	switch t.view {
	case viewStructure:
		pk := func(r *gridRow) bool { return cellStr(r.Cur[scPK]) == "YES" }
		if t.creating {
			H--
			head := fit(" "+th.OK.Render("+")+" "+th.Bold.Render("new table "+oneLine(t.ref.Name))+
				th.Dim.Render("  ·  add columns with the add-row key, then commit to create it"), W)
			return head + "\n" + railView(th, t.structGrid, W, H, pk)
		}
		return railView(th, t.structGrid, W, H, pk)
	case viewIndex:
		if len(t.idxGrid.Rows) == 0 {
			t.idxGrid.W, t.idxGrid.H = W, H
			return pad(th.Dim.Render("  no indexes  ·  add one with the add-row key"), W, H)
		}
		return railView(th, t.idxGrid, W, H, nil)
	}
	if t.ddl == "" {
		return pad(th.Dim.Render("  loading DDL…"), W, H)
	}
	lines := strings.Split(strings.TrimRight(t.ddl, "\n"), "\n")
	t.ddlTop = clamp(t.ddlTop, 0, max(0, len(lines)-H))
	return codeView(th, lines, lexLines(t.ws.caps.Dialect, lines), t.ddlTop, W, H)
}

// highlight colors one line using lexer (or jsonKinds) kinds, one Render call per run of equal kind.
func highlight(th Theme, line string, kinds []tokKind) string {
	var sb strings.Builder
	r := []rune(line)
	kind := func(i int) tokKind {
		if i < len(kinds) {
			return kinds[i]
		}
		return tkText
	}
	for i := 0; i < len(r); {
		j := i
		for j < len(r) && kind(j) == kind(i) {
			j++
		}
		st := th.Cell
		switch kind(i) {
		case tkKeyword, tkBool:
			st = th.Keyword
		case tkString:
			st = th.String
		case tkComment:
			st = th.Comment
		case tkNumber:
			st = th.Number
		case tkKey:
			st = th.Accent
		case tkPunct:
			st = th.Dim
		case tkNullLit:
			st = th.Null
		}
		sb.WriteString(st.Render(string(r[i:j])))
		i = j
	}
	return sb.String()
}

// codeView is a read-only code pane: an editor-style dim line-number gutter, then highlighted text.
func codeView(th Theme, lines []string, kinds [][]tokKind, top, W, H int) string {
	gw := max(3, len(fmt.Sprint(len(lines)))) + 1
	out := make([]string, H)
	for i := range out {
		if li := top + i; li < len(lines) {
			out[i] = th.Dim.Render(padLeft(fmt.Sprint(li+1), gw-1)+" ") + " " + highlight(th, lines[li], kinds[li])
		}
		out[i] = fit(out[i], W)
	}
	return strings.Join(out, "\n")
}

// railView draws g with a two-cell rail on its left: a symbol for each pending row (+ new,
// ✗ deleted, ● modified) and ⚷ on primary-key columns, so neither relies on the row tint alone.
func railView(th Theme, g *Grid, W, H int, pk func(r *gridRow) bool) string {
	g.W, g.H = max(0, W-2), H
	lines := strings.Split(g.View(th, true), "\n")
	for i, l := range lines {
		rail := th.HeaderCell.Render("  ")
		if ri := g.top + i - 1; i > 0 { // line 0 is the header; g.top is settled by View
			rail = "  "
			if ri < len(g.Rows) {
				r := g.Rows[ri]
				state, key := " ", " "
				switch {
				case r.State == rowNew:
					state = th.New.Render("+") // new_row / deleted_row / modified_row colour the marks, as in the data grid
				case r.State == rowDeleted:
					state = th.Deleted.Strikethrough(false).Render("✗")
				case len(r.Dirty) > 0:
					state = th.Modified.Render("●")
				}
				if pk != nil && pk(r) {
					key = th.Accent.Render("⚷")
				}
				rail = state + key
			}
		}
		lines[i] = rail + l
	}
	return strings.Join(lines, "\n")
}

// structAt maps a cell of the Structure or Index view to its grid and the row and column there.
func (t *tableTab) structAt(x, y int) (g *Grid, row, col int, ok bool) {
	if g = t.editGrid(); g == nil || t.structErr != "" || !t.structLoaded && !t.creating {
		return nil, 0, 0, false
	}
	if t.creating && t.view == viewStructure { // the line that names the new table
		y--
	}
	row, col, ok = g.CellAt(x-2, y) // 2: railView's rail
	return g, row, col, ok
}

// clickView handles a click in a view other than the data: the cursor goes there, a double click is Enter.
func (t *tableTab) clickView(x, y int, double bool) tea.Cmd {
	switch t.view {
	case viewStructure, viewIndex:
		g, row, col, ok := t.structAt(x, y)
		if g != nil {
			g.FinishEdit(true) // the open cell editor belongs to the old cursor cell
		}
		if !ok {
			return nil
		}
		g.row, g.col, g.selecting = row, col, false
		g.scroll()
	case viewTree:
		if t.tree == nil || t.tree.top+y >= len(t.tree.rows()) {
			return nil
		}
		t.tree.sel = t.tree.top + y
	default: // DDL and Json are text without a cursor
		return nil
	}
	if double {
		return t.ws.a.key(tea.KeyPressMsg{Code: tea.KeyEnter})
	}
	return nil
}

// ---- input ------------------------------------------------------------------------------

func (t *tableTab) editGrid() *Grid {
	if t.view == viewIndex {
		return t.idxGrid
	}
	return t.structGrid
}

// cellEditable says whether the column under the cursor takes free text (toggles and FKs are special).
func (t *tableTab) textCol(g *Grid) bool {
	if t.view == viewIndex {
		return g.col != icUnique
	}
	return g.col == scName || g.col == scType || g.col == scDefault
}

func (t *tableTab) structInput(msg tea.Msg) tea.Cmd {
	if t.view == viewDDL {
		return t.ddlInput(msg)
	}
	g := t.editGrid()
	if g == nil {
		return nil
	}
	if g.Editing() {
		if p, ok := msg.(tea.PasteMsg); ok {
			g.edit.Handle(p)
			return nil
		}
		k, ok := msg.(tea.KeyPressMsg)
		if !ok {
			return nil
		}
		g.EditKey(k)
		return nil
	}
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil
	}
	key := keymap.FromMsg(k)
	extend := strings.HasPrefix(key, "shift+")
	switch strings.TrimPrefix(key, "shift+") {
	case "alt+up", "alt+down":
		return t.moveColumn(g, map[string]int{"alt+up": -1, "alt+down": 1}[strings.TrimPrefix(key, "shift+")])
	case "down", "j":
		g.Move(1, 0, extend)
	case "up", "k":
		g.Move(-1, 0, extend)
	case "left", "h":
		g.Move(0, -1, extend)
	case "right", "l":
		g.Move(0, 1, extend)
	case "pgdown":
		g.Page(1, extend)
	case "pgup":
		g.Page(-1, extend)
	case "esc":
		g.ClearSelection()
	case "c":
		return t.copy(g.CopyCells(FmtPlain, t.ref.Name), "cells")
	case "m": // the row menu (menus.Structure): add, delete, move, copy as…
		return t.structMenu()
	case "enter", "e":
		return t.structActivate(g)
	case "space":
		return t.structRowForm(g)
	case "i":
		return t.structAdd(g)
	case "delete", "backspace":
		g.DeleteRows()
	}
	return nil
}

// newColumnLast: the server adds a column at the end, and at most a rebuild of the table could put it elsewhere.
func (t *tableTab) newColumnLast() bool { return !t.ws.caps.ReorderColumns || t.ws.caps.MoveRebuilds }

func (t *tableTab) structAdd(g *Grid) tea.Cmd {
	if g == nil || !g.Editable {
		return t.ws.a.say("%s cannot be edited", t.ref.Name)
	}
	if t.view == viewStructure && !t.creating && t.newColumnLast() {
		g.addRowAt(len(g.Rows))
	} else {
		g.AddRow()
	}
	g.GoCol(1-boolInt(t.view == viewIndex), false)
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// structActivate is Enter on a structure/index cell: toggle YES/NO, open the FK form or that of the whole column, or edit text.
func (t *tableTab) structActivate(g *Grid) tea.Cmd {
	if !g.Editable {
		return t.ws.a.say("%s cannot be edited", t.ref.Name)
	}
	if t.view == viewIndex {
		switch g.col {
		case icUnique:
			t.toggleYesNo(g)
		case icName, icCols, icAlgo, icCond:
			g.StartEdit()
		}
		return nil
	}
	switch g.col {
	case scNull, scPK:
		t.toggleYesNo(g)
	case scFK:
		return t.fkForm(g)
	case scName, scType, scDefault:
		g.StartEdit()
	default: // extra and the number of the row
		return t.structRowForm(g)
	}
	return nil
}

func (t *tableTab) toggleYesNo(g *Grid) {
	v, _ := g.CursorValue()
	if cellStr(v) == "YES" {
		g.SetCell("NO")
	} else {
		g.SetCell("YES")
	}
}

// structSetValue is the alt+enter menu on the structure grid.
func (t *tableTab) structSetValue() tea.Cmd {
	g := t.editGrid()
	if g == nil || !g.Editable {
		return t.ws.a.say("%s cannot be edited", t.ref.Name)
	}
	if t.view == viewStructure {
		switch g.col {
		case scType:
			var items []pickItem
			for _, ty := range t.ws.dataTypes() {
				items = append(items, pickItem{Label: strings.ReplaceAll(ty, `\ `, " "), Value: strings.ReplaceAll(ty, `\ `, " ")})
			}
			items = append(items, pickItem{Label: "Other…", Value: setValueExpr{}}) // free text stays possible
			items, sel := withCurrent(items, nameCell(g.cur(), scType))
			t.ws.a.push(&pickerDlg{title: "Data type", filter: true, items: items, sel: sel, onPick: func(it pickItem, _ bool) tea.Cmd {
				if _, ok := it.Value.(setValueExpr); ok {
					t.ws.a.push(newForm("Data type", []formField{{Key: "t", Label: "Type", Kind: fText, Hint: "e.g. varchar(64), numeric(12,4)"}}, func(m map[string]string) tea.Cmd {
						if ty := strings.TrimSpace(m["t"]); ty != "" {
							g.SetCell(ty)
						}
						return nil
					}))
					return nil
				}
				g.SetCell(it.Value.(string))
				return nil
			}})
			return nil
		case scDefault:
			now := t.ws.sess.Caps().Dialect
			_ = now
			items := []pickItem{{Label: "(none)", Value: nil}, {Label: "NULL", Value: "NULL"}, {Label: "CURRENT_TIMESTAMP", Value: "CURRENT_TIMESTAMP"},
				{Label: "0", Value: "0"}, {Label: "''  (empty string)", Value: "''"}, {Label: "true", Value: "true"}, {Label: "false", Value: "false"}}
			if t.ws.caps.Dialect == "postgres" {
				items = append(items, pickItem{Label: "gen_random_uuid()", Value: "gen_random_uuid()"}, pickItem{Label: "now()", Value: "now()"})
			}
			for _, o := range t.ws.sb.objs { // a sequence default: nextval('schema.seq')
				if o.Kind == db.KindSequence && t.ws.caps.Dialect == "postgres" {
					n := o.Name
					if o.Schema != "" {
						n = o.Schema + "." + o.Name
					}
					items = append(items, pickItem{Label: "nextval('" + n + "')", Value: "nextval('" + n + "'::regclass)"})
				}
			}
			items = append(items, pickItem{Label: "Advanced…", Value: setValueExpr{}})
			items, sel := withCurrent(items, nameCell(g.cur(), scDefault))
			t.ws.a.push(&pickerDlg{title: "Default value", items: items, sel: sel, onPick: func(it pickItem, _ bool) tea.Cmd {
				if _, ok := it.Value.(setValueExpr); ok {
					t.ws.a.push(newForm("Advanced: default expression", []formField{{Key: "expr", Label: "Expression", Kind: fText}}, func(m map[string]string) tea.Cmd {
						if e := strings.TrimSpace(m["expr"]); e != "" {
							g.SetCell(e)
						}
						return nil
					}))
					return nil
				}
				g.SetCell(it.Value)
				return nil
			}})
			return nil
		case scNull, scPK:
			t.toggleYesNo(g)
			return nil
		case scFK:
			return t.fkForm(g)
		}
	}
	return t.structActivate(g)
}

func (t *tableTab) ddlInput(msg tea.Msg) tea.Cmd {
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil
	}
	switch keymap.FromMsg(k) {
	case "down", "j":
		t.ddlTop++
	case "up", "k":
		t.ddlTop = max(0, t.ddlTop-1)
	case "pgdown", "space":
		t.ddlTop += 15
	case "pgup":
		t.ddlTop = max(0, t.ddlTop-15)
	case "g", "home":
		t.ddlTop = 0
	case "G", "end":
		t.ddlTop = 1 << 30
	case "c":
		return tea.Batch(setClip(t.ddl), t.ws.a.did("copied DDL"))
	case "e":
		if t.ref.Kind == db.KindView || t.ref.Kind == db.KindMatView {
			return t.ws.editDefinition(t.ref)
		}
		return t.ws.a.say("tables are changed in the Structure view; e edits views")
	}
	return nil
}

// fkKey names a column in the foreign keys whatever happens to its name: the original name, or a number for a new one.
func fkKey(r *gridRow) string {
	m, _ := r.Meta.(colMeta)
	if r.State != rowNew {
		return m.orig
	}
	return fmt.Sprintf("\x00%d", m.id)
}

// fkCell is what the foreign_key cell of a column shows: every key it is part of.
func (t *tableTab) fkCell(d []fkDraft, key string) any {
	var out []string
	for _, i := range fksOf(d, key) {
		out = append(out, t.fkText(d[i].ForeignKey, key))
	}
	switch len(out) {
	case 0:
		return nil
	case 1:
		return out[0]
	}
	return fmt.Sprintf("%d keys: %s", len(out), strings.Join(out, ";  ")) // the count first: the cell may be cut
}

// setFKs makes d the foreign keys of the grid, one undo step. A key of several columns shows on the row of each.
func (t *tableTab) setFKs(d []fkDraft) {
	g := t.structGrid
	g.snapshot()
	g.extra = d
	for i, r := range g.Rows {
		v := t.fkCell(d, fkKey(r))
		if sameValue(v, r.Cur[scFK]) {
			continue
		}
		r = g.own(i)
		r.Cur[scFK] = v
		if r.State == rowNew || !sameValue(v, r.Orig[scFK]) {
			r.Dirty[scFK] = true
		} else {
			delete(r.Dirty, scFK)
		}
	}
}

func anyName(string) bool { return true }

// fkTable names the table a key refers to, with its schema when that is another one.
func (t *tableTab) fkTable(fk db.ForeignKey) string {
	if fk.RefSchema != "" && fk.RefSchema != t.ref.Schema && (t.ref.Schema != "" || t.ws.caps.Schemas) {
		return fk.RefSchema + "." + fk.RefTable
	}
	return fk.RefTable
}

// fkForm edits a foreign key of the column under the cursor (create, change or delete). With several it asks which one.
func (t *tableTab) fkForm(g *Grid) tea.Cmd {
	if !t.ws.caps.ForeignKeys {
		return t.ws.a.say("this engine has no foreign keys")
	}
	r := g.cur()
	if r == nil || r.State == rowDeleted || nameCell(r, scName) == "" {
		return nil
	}
	drafts := t.fkDrafts()
	at := fksOf(drafts, fkKey(r))
	switch len(at) {
	case 0:
		return t.fkEdit(g, -1)
	case 1:
		return t.fkEdit(g, at[0])
	}
	var items []pickItem
	for _, i := range at {
		f := drafts[i]
		label := orDefault(f.Name, "(new key)")
		if len(f.Columns) > 1 {
			label += " (" + db.JoinKeys(f.Columns, t.hasCol) + ")"
		}
		items = append(items, pickItem{Label: label, Detail: t.fkText(f.ForeignKey, fkKey(r)), Value: i})
	}
	items = append(items, pickItem{Label: "New foreign key…", Value: -1})
	t.ws.a.push(&pickerDlg{title: "Foreign keys on " + nameCell(r, scName), items: items, onPick: func(it pickItem, _ bool) tea.Cmd { return t.fkEdit(g, it.Value.(int)) }})
	return nil
}

// fkEdit is the form for the key at of the drafts, on the column under the cursor; -1 makes a new one.
func (t *tableTab) fkEdit(g *Grid, at int) tea.Cmd {
	col, drafts := nameCell(g.cur(), scName), t.fkDrafts()
	var cur *db.ForeignKey
	if at >= 0 {
		cur = &drafts[at].ForeignKey
	}
	var tables []string
	for _, o := range t.ws.sb.objs {
		if o.Kind == db.KindTable {
			tables = append(tables, o.Name)
		}
	}
	if len(tables) == 0 {
		return t.ws.a.say("no tables to reference")
	}
	acts := []string{"NO ACTION", "RESTRICT", "CASCADE", "SET NULL", "SET DEFAULT"}
	v := map[string]string{"table": tables[0], "cols": "id", "upd": "NO ACTION", "del": "NO ACTION", "remove": "false"}
	if cur != nil {
		v["table"], v["cols"] = t.fkTable(*cur), db.JoinKeys(cur.RefColumns, anyName)
		v["upd"], v["del"] = orDefault(cur.OnUpdate, "NO ACTION"), orDefault(cur.OnDelete, "NO ACTION")
		if !contains(tables, v["table"]) {
			tables = append(tables, v["table"])
		}
	}
	f := newForm("Foreign key on "+col, []formField{
		{Key: "table", Label: "Referenced table", Kind: fChoice, Value: v["table"], Options: tables},
		{Key: "cols", Label: "Referenced columns", Kind: fText, Value: v["cols"]},
		{Key: "upd", Label: "On update", Kind: fChoice, Value: v["upd"], Options: acts},
		{Key: "del", Label: "On delete", Kind: fChoice, Value: v["del"], Options: acts},
		{Key: "remove", Label: "Delete this key", Kind: fBool, Value: "false", Show: func(map[string]string) bool { return cur != nil }},
	}, func(vals map[string]string) tea.Cmd {
		d := slices.Clone(drafts)
		if vals["remove"] == "true" {
			d[at].gone = true
			t.setFKs(d)
			return nil
		}
		refCols := db.SplitKeys(vals["cols"], anyName)
		fk := db.ForeignKey{RefSchema: t.ref.Schema, RefTable: vals["table"], RefColumns: refCols, OnUpdate: vals["upd"], OnDelete: vals["del"]}
		if cur != nil {
			fk.Name, fk.Columns, fk.Options = cur.Name, cur.Columns, cur.Options
			if vals["table"] == t.fkTable(*cur) {
				fk.RefSchema, fk.RefTable = cur.RefSchema, cur.RefTable
			}
		}
		if cur == nil {
			fk.Columns = []string{t.fkColumn(g)}
			d = append(d, fkDraft{ForeignKey: fk, isNew: true})
		} else {
			d[at].ForeignKey = fk
		}
		t.setFKs(d)
		return nil
	})
	f.validate = func(vals map[string]string) error {
		if vals["remove"] != "true" && strings.TrimSpace(vals["cols"]) == "" {
			return fmt.Errorf("name the referenced column(s)")
		}
		return nil
	}
	t.ws.a.push(f)
	return nil
}

// fkColumn is the fkKey of the column under the cursor; a new column gets its number here.
func (t *tableTab) fkColumn(g *Grid) string {
	if r := g.cur(); r.State == rowNew && r.Meta == nil {
		t.newCols++
		g.own(g.row).Meta = colMeta{id: t.newCols}
	}
	return fkKey(g.cur())
}

// ---- new table --------------------------------------------------------------------------

func (ws *Workspace) newTableDialog() tea.Cmd {
	if no, ok := ws.refused("new_table"); ok {
		return no
	}
	if ws.conn.ReadOnly {
		return ws.a.fail(errors.New(db.ReadOnlyRefusal))
	}
	if no, ok := ws.systemTable(db.ObjRef{Schema: ws.sb.schema}); ok {
		return no
	}
	ws.a.push(newForm("New table", []formField{{Key: "name", Label: "Table name", Kind: fText}}, func(v map[string]string) tea.Cmd {
		name := strings.TrimSpace(v["name"])
		if name == "" {
			return ws.a.fail(fmt.Errorf("a table needs a name"))
		}
		ref := db.ObjRef{Schema: ws.sb.schema, Name: name, Kind: db.KindTable}
		t := newTableTab(ws, ws.newID(), ref)
		t.creating, t.structLoaded, t.view = true, true, viewStructure
		t.loaded = structureLoadedMsg{}
		t.buildStructure(t.loaded)
		t.structGrid.Editable = true
		t.structGrid.AddRow() // a first column to start from
		t.structGrid.Rows[0].Cur[scName], t.structGrid.Rows[0].Cur[scType], t.structGrid.Rows[0].Cur[scNull], t.structGrid.Rows[0].Cur[scPK] = "id", ws.dataTypes()[0], "NO", "YES"
		return ws.addTab(t)
	}))
	return nil
}
