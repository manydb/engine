package ui

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/db"
	"manydb/internal/keymap"
)

// A query result is editable only when it provably maps to one table: a plain
// "SELECT cols FROM table [WHERE|ORDER BY|LIMIT]" whose select list has no aliases or expressions
// and includes the table's whole primary key. Anything else stays read-only, because an edit
// built from a guess could change the wrong rows.
var (
	selectRe = regexp.MustCompile("(?is)^\\s*select\\s+(.+?)\\s+from\\s+((?:\"[^\"]+\"|`[^`]+`|\\w+)(?:\\.(?:\"[^\"]+\"|`[^`]+`|\\w+))?)\\s*(?:(?:where|order\\s+by|limit|offset)\\b.*)?;?\\s*$")
	listRe   = regexp.MustCompile("^\\s*(\\*|(?:\"[^\"]+\"|`[^`]+`|[\\w.]+)(?:\\s*,\\s*(?:\"[^\"]+\"|`[^`]+`|[\\w.]+))*)\\s*$")
	badRe    = regexp.MustCompile(`(?i)\b(join|union|intersect|except|group\s+by|having|distinct|into|over|for\s+update|with)\b|\(`)
)

// editableTable is the engine's FROM-clause check (single table, no join / group / distinct), with the strict
// regexp rule below as the fallback when it cannot parse the statement.
// shortcut: an aliased select list is accepted, so "SELECT a AS b, b AS a" could swap two columns' meaning; the
// caller's primary-key-by-name check is the only guard. Upgrade: reject aliases that rename a table column.
func editableTable(stmt, dialect string) (schema, table string, ok bool) {
	if schema, table, ok = db.EditableSelect(stmt, dialect); ok {
		return
	}
	switch dialect {
	case "postgres", "cockroach", "oracle", "snowflake": // singleTable does not know which names the server folds
		return "", "", false
	}
	return singleTable(stmt)
}

// singleTable returns the schema and table of a simple single-table SELECT.
func singleTable(stmt string) (schema, table string, ok bool) {
	m := selectRe.FindStringSubmatch(stmt)
	// shortcut: any "(" or keyword like JOIN/WITH anywhere (even in a string) disables editing; safe, a little strict
	if m == nil || !listRe.MatchString(m[1]) || badRe.MatchString(stmt) {
		return "", "", false
	}
	unq := func(s string) string { return strings.Trim(s, "\"`") }
	parts := strings.Split(m[2], ".")
	if len(parts) == 2 {
		return unq(parts[0]), unq(parts[1]), true
	}
	return "", unq(parts[0]), true
}

type resultColsMsg struct {
	batch int
	idx   int
	ref   db.ObjRef
	cols  []db.Column
	err   error
}

// makeEditable looks up the table behind result idx and, when its key is in the result, unlocks editing.
func (t *queryTab) makeEditable(idx int) tea.Cmd {
	rv := t.res[idx]
	schema, table, ok := editableTable(rv.stmt, t.ws.caps.NameDialect())
	if !ok || !rv.hasRows || t.ws.caps.Editor != "sql" || t.ws.caps.NoEdit {
		return nil
	}
	if schema == "" && rv.otherNames {
		return nil // which table it read is not known here
	}
	if schema == "" { // an unqualified name resolves against the session's schema, not whatever the sidebar shows
		schema = t.ws.sess.CurrentSchema()
	}
	ref, ok := db.FindTable(t.ws.sb.objs, schema, table, t.ws.caps.Dialect)
	if !ok && rv.otherNames && rv.raw.From != nil { // the sidebar lists the schema it shows, not every one
		ref = *rv.raw.From
		ok = ref.Schema == schema && ref.Name == table
	}
	if !ok {
		return nil
	}
	batch, r, caps := t.batch, ref, t.ws.caps
	if cols, ok := t.ws.meta[r]; ok {
		m := wsMsg{ws: t.ws.id, tab: t.id, gen: t.ws.gen, msg: resultColsMsg{batch: batch, idx: idx, ref: r, cols: cols}} // gen of now: after a switch these are of the old database
		return func() tea.Msg { return m }
	}
	return t.ws.async(t.id, func(ctx context.Context, sess db.Session) tea.Msg {
		cols, err := fetchColumns(ctx, sess, caps, r)
		return resultColsMsg{batch: batch, idx: idx, ref: r, cols: cols, err: err}
	})
}

func (t *queryTab) applyResultCols(m resultColsMsg) tea.Cmd {
	if m.batch != t.batch || m.err != nil || m.idx >= len(t.res) {
		return nil
	}
	rv := t.res[m.idx]
	if rv.grid == nil {
		return nil
	}
	t.ws.meta[m.ref] = m.cols
	pk := map[string]bool{}
	nPK := 0
	computed := map[string]bool{}
	for _, c := range m.cols {
		computed[c.Name] = c.Generated()
		if c.RowKey() { // a result row is only addressed by a key that is unique
			pk[c.Name] = true
			nPK++
		}
	}
	have := map[string]bool{}
	filled := db.ServerFills(t.ws.caps.Dialect, m.cols)
	for i := range rv.grid.Cols {
		rv.grid.Cols[i].Filled, rv.grid.Cols[i].Computed = filled[rv.grid.Cols[i].Name], computed[rv.grid.Cols[i].Name]
		rv.grid.Cols[i].PK = pk[rv.grid.Cols[i].Name]
		if rv.grid.Cols[i].PK {
			have[rv.grid.Cols[i].Name] = true
		}
	}
	rv.grid.fitHeaders()
	if nPK > 0 && len(have) == nPK && !t.ws.conn.ReadOnly { // the whole key is in the result
		ref := m.ref
		rv.ref, rv.cols, rv.grid.Editable = &ref, m.cols, true
		if keep := rv.keep; len(keep) > 0 {
			rv.keep = nil
			lost, gone := rv.grid.putBack(keep)
			return t.ws.a.say("%s", orDefault(droppedEdits(lost, gone), rv.grid.afterReload(keep)))
		}
	}
	return nil
}

func (t *queryTab) curResult() *resultView {
	if t.rc >= 0 && t.rc < len(t.res) {
		return t.res[t.rc]
	}
	return nil
}

// detailGrid is the grid whose row the row-detail pane shows: the result on screen, nil when its rows are not.
func (t *queryTab) detailGrid() *Grid {
	if rv := t.curResult(); rv != nil && rv.grid != nil && !t.hideResults && t.rowsAway() == "" {
		return rv.grid
	}
	return nil
}

func (t *queryTab) Detail() []string {
	if g := t.detailGrid(); g != nil {
		return rowDetail(g)
	}
	return nil
}

func (t *queryTab) DetailCol() int {
	if g := t.detailGrid(); g != nil {
		return g.col
	}
	return 0
}

func (t *queryTab) DetailInfo() string {
	if g := t.detailGrid(); g != nil {
		return detailInfo(g, t.curResult().cols)
	}
	return ""
}

func (t *queryTab) DetailKey(key string) tea.Cmd {
	g := t.detailGrid()
	if g == nil {
		return nil
	}
	return detailKey(t.ws, g, key, func() tea.Cmd { return t.resultOnly("quick_look") }, func() tea.Cmd { return searchField(t.ws, g) })
}

func (t *queryTab) editableResult() *resultView {
	if rv := t.curResult(); rv != nil && rv.grid != nil && rv.grid.Editable && rv.ref != nil {
		return rv
	}
	return nil
}

// resultEditKeys handles typing into a result cell; it reports whether the key was consumed.
func (t *queryTab) resultEditKeys(g *Grid, msg tea.Msg) bool {
	if !g.Editing() {
		return false
	}
	if p, ok := msg.(tea.PasteMsg); ok {
		g.edit.Handle(p)
		return true
	}
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return true
	}
	g.EditKey(k)
	return true
}

// Dirty / Statements / Commit / Discard make results behave like a table tab for the workspace commit keys.
func (t *queryTab) Dirty() bool {
	if t.inTx || t.fileDirty() { // closing rolls the transaction back / loses the file edits: ask first (askClose)
		return true
	}
	return t.unsaved()
}

// unsaved: text or result edits that closing the tab throws away.
func (t *queryTab) unsaved() bool {
	return t.otherText() || t.pendingEdits()
}

// otherText: the unfocused pane has text, which is not saved with the tab: ask before closing.
func (t *queryTab) otherText() bool { return t.other != nil && strings.TrimSpace(t.other.Text()) != "" }

func (t *queryTab) pendingEdits() bool {
	for _, r := range t.res {
		if r.grid != nil && r.grid.HasPending() {
			return true
		}
	}
	return false
}

// Statements is as tableTab.Statements.
func (t *queryTab) Statements() ([]db.Statement, error) {
	d, err := t.draft()
	if d == nil {
		return nil, err
	}
	return d.plan()
}

func (t *queryTab) draft() (*draft, error) {
	rv := t.editableResult()
	if rv == nil || !rv.grid.HasPending() {
		return nil, nil
	}
	if t.otherNames() && !db.SameTable(*rv.ref, t.pin, t.ws.sess) {
		return nil, db.ErrOtherNames
	}
	if err := rv.grid.BadCell(); err != nil {
		return nil, err
	}
	ch := rv.grid.Changes(*rv.ref)
	if err := db.CheckKeys(t.ws.caps.Dialect, t.ws.meta[*rv.ref], ch); err != nil {
		return nil, err
	}
	ch = db.CheckChanged(t.ws.caps.Dialect, t.ws.a.d.Cfg.Table.CheckChanged, ch, rv.cols)
	sess := t.sess()
	return &draft{sess: sess, edits: ch, plan: func() ([]db.Statement, error) { return sess.Plan(ch) }}, nil
}

func (t *queryTab) notNow() string {
	if why := t.ws.notNow(); why != "" && (t.pin == nil || t.ws.applying) { // a pinned connection stays where it is
		return why
	}
	switch rv := t.editableResult(); {
	case t.running:
		return "a query is running"
	case rv != nil && rv.grid.Editing():
		return "a cell is being edited"
	}
	for _, r := range t.res {
		if r != t.editableResult() && r.grid != nil && r.grid.HasPending() {
			return "another result has edits too"
		}
	}
	return ""
}

func (t *queryTab) Commit() tea.Cmd {
	rv := t.editableResult()
	if rv == nil || !rv.grid.HasPending() {
		return t.ws.a.say("no pending result edits")
	}
	for _, r := range t.res {
		if r != rv && r.grid != nil && r.grid.HasPending() {
			return t.ws.a.say("another result has edits too: commit one result at a time (switch with [ and ])")
		}
	}
	if t.running {
		return t.ws.a.say("a query is running; wait for it")
	}
	if why := t.notNow(); why != "" {
		return t.ws.a.say("%s; wait before committing", why)
	}
	return t.ws.planEdits(t, true, "no pending result edits")
}

func (t *queryTab) send(p *planJob, stmts []db.Statement) tea.Cmd {
	rv, idx := t.editableResult(), t.rc
	return t.ws.executeOn(p.tab, p.sess, p.stale, p.draft.edits.([]db.Change), stmts, func(err error) tea.Cmd {
		if saved := db.SavedChanges(stmts, err); saved != nil && !t.closed { // a second commit must send only the others
			rv.grid.Saved(saved)
		}
		var others tea.Cmd
		if t.inTx { // the others see it when the transaction ends
			t.writes = append(t.writes, rv.ref.Name)
		} else if mayBeSaved(p.sess, stmts, err) {
			others = t.ws.rowsChanged(nil, oneTable(*rv.ref))
		}
		if err != nil || t.closed {
			return others
		}
		// refresh only this result in place so other results (and their edits) stay
		rv.grid.AllSaved()
		stmt, err := t.again(rv)
		if err != nil {
			return tea.Batch(others, t.ws.a.fail(fmt.Errorf("committed; %w", err)))
		}
		t.replace, t.running, t.queue, t.batch = idx, true, []db.Stmt{{Text: stmt}}, t.batch+1
		if t.limit > 0 && rv.rows > t.limit { // grown by load more: refresh all of it
			t.override = rv.rows
		}
		t.started = time.Now()
		t.focusResults = true
		return tea.Batch(t.next(), others, t.ws.a.did("committed %d statement(s)", len(stmts)))
	})
}

func (t *queryTab) Pending() int {
	if rv := t.editableResult(); rv != nil {
		return rv.grid.PendingRows()
	}
	return 0
}

func (t *queryTab) Discard() {
	if rv := t.editableResult(); rv != nil {
		rv.grid.DiscardPending()
	}
}

// wholeResultMsg is the rows of a result read again with every column of their table, for a copy of them (db.ReadWhole).
type wholeResultMsg struct {
	rv   *resultView
	rows []*gridRow // the rows to copy
	full *db.Result
	at   []int // of the loaded ones among rows
	err  error
}

// duplicateRows copies the selected rows, as tableTab.duplicateRows: columns the statement did not select are read first.
func (t *queryTab) duplicateRows(rv *resultView) tea.Cmd {
	g := rv.grid
	rows := g.selectedRowPtrs()
	shown, _, orig, _, err := g.toCopy(rows)
	switch {
	case err != nil:
		return t.ws.a.fail(err)
	case len(orig) == 0 || !db.RestColumns(t.ws.caps, rv.cols, rv.raw.Columns):
		g.DuplicateRows()
		return nil
	case t.running:
		return t.ws.a.say("a query is running; wait for it")
	case t.otherNames() && !db.SameTable(*rv.ref, t.pin, t.ws.sess):
		return t.ws.a.fail(db.ErrOtherNames)
	}
	sess, ref, cols := t.sess(), *rv.ref, rv.cols // the tab's own connection: its transaction may have written the rows
	cmd, _ := t.ws.asyncCancel(t.id, func(ctx context.Context, _ db.Session) tea.Msg {
		full, at, err := db.ReadWhole(ctx, sess, ref, cols, shown, orig)
		return wholeResultMsg{rv: rv, rows: rows, full: full, at: at, err: err}
	})
	return tea.Batch(cmd, t.ws.a.say("reading the other columns of %d row(s)…", len(orig)))
}

// duplicateWhole makes the copies that duplicateRows wanted, all of them or none.
func (t *queryTab) duplicateWhole(m wholeResultMsg) tea.Cmd {
	if !slices.Contains(t.res, m.rv) { // run again meanwhile
		return nil
	}
	if m.err != nil {
		return t.ws.a.fail(fmt.Errorf("not duplicated: the columns that are not in the result could not be read: %w", m.err))
	}
	g := m.rv.grid
	_, loaded, _, idx, err := g.toCopy(m.rows)
	if err != nil {
		return t.ws.a.fail(err)
	}
	if k := slices.Index(m.at, -1); k >= 0 {
		return t.ws.a.fail(fmt.Errorf("not duplicated: row %d is not the same on the server any more, run the query again", loaded[k]+1))
	}
	names, ok := g.duplicateFrom(idx, loaded, m.full, m.at, db.ServerFills(t.ws.caps.Dialect, m.rv.cols))
	switch {
	case !ok:
		return nil
	case len(names) == 0:
		return t.ws.a.did("duplicated %d row(s)", len(idx))
	}
	return t.ws.a.did("duplicated %d row(s), with the unselected %s", len(idx), strings.Join(names, ", "))
}

const noResultPaste = "paste into the table tab; results take typed edits"

// resultAction runs grid editing actions on an editable result.
func (t *queryTab) resultAction(name string) (bool, tea.Cmd) {
	rv := t.editableResult()
	if rv == nil || !t.focusResults {
		return false, nil
	}
	g := rv.grid
	g.FinishEdit(true) // an open inline editor would otherwise land in the row the action moves to
	if len(g.Rows) == 0 && slices.Contains([]string{"duplicate_rows", "delete_rows", "set_value"}, name) {
		return true, t.ws.a.say("there are no rows")
	}
	switch name {
	case "add_row":
		g.AddRow()
	case "duplicate_rows":
		return true, t.duplicateRows(rv)
	case "delete_rows":
		g.DeleteRows()
	case "set_value":
		items := []pickItem{{Label: "NULL", Value: db.Null}, {Label: "DEFAULT", Value: db.Default}, {Label: "EMPTY", Value: db.Empty}}
		t.ws.a.pushSetValue(g, items)
	case "paste_rows", "paste_cells":
		return true, t.ws.a.say(noResultPaste)
	default:
		return false, nil
	}
	return true, nil
}

func resultHint(th Theme, km *keymap.Map, rv *resultView) string {
	switch {
	case rv != nil && rv.isText():
		return th.chips("↵", "read in full", "[ ]", "result tab", "p", "pin", "Esc", "editor")
	case rv != nil && rv.chart:
		return th.chips("b", "add to a board", "m", "message", "[ ]", "result tab", "p", "pin", "Esc", "editor")
	}
	if rv == nil || rv.grid == nil {
		return th.chips("[ ]", "result tab", "Esc", "editor")
	}
	if rv.grid.Editing() {
		return th.chips(cellEditKeys...)
	}
	enter := rv.grid.enterDoes(rv.grid.Editable)
	if rv.grid.Editable {
		return th.chips(keyIf("↵", enter), enter, "[ ]", "result tab", boundKey(km, keymap.Results, "commit"), "commit", "Esc", "editor")
	}
	return th.chips(keyIf("↵", enter), enter, "[ ]", "result tab", "p", "pin", "/", "find", "Esc", "editor")
}
