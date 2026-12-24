package ui

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"manydb/internal/db"
	"manydb/internal/keymap"
	"manydb/internal/store"
)

const (
	viewData = iota
	viewStructure
	viewIndex
	viewDDL
	viewJSON // document engines only
	viewTree
)

// viewActions are the actions that show each view.
var viewActions = map[int]string{viewData: "show_data", viewStructure: "show_structure", viewIndex: "show_index", viewDDL: "show_ddl", viewJSON: "show_json", viewTree: "show_tree"}

var viewNames = map[int]string{viewData: "Data", viewStructure: "Structure", viewIndex: "Index", viewDDL: "DDL", viewJSON: "Json", viewTree: "Tree"}

// viewList is the footer order; Index exists only where the engine has indexes, Json and Tree only for document engines.
func (t *tableTab) viewList() []int {
	v := []int{viewData, viewStructure, viewIndex, viewDDL}
	if !t.ws.caps.Indexes {
		v = []int{viewData, viewStructure, viewDDL}
	}
	if t.ws.caps.Document {
		v = append(v, viewJSON, viewTree)
	}
	return v
}

type tableTab struct {
	ws   *Workspace
	id   int
	ref  db.ObjRef
	view int

	grid        *Grid
	cols        []db.Column
	filters     db.FilterSet
	appliedSet  db.FilterSet // what the grid was last loaded with: the bar edits t.filters on every keystroke
	hasApplied  bool
	showFilters bool
	hidden      map[string]bool
	sort        []db.Sort
	limit       int
	offset      int
	at          *db.PageKey // how the page is found, nil = by its offset
	next, prev  *db.PageKey // how the pages beside the one shown are found
	walked      *db.Walked  // of the page shown
	count       db.Count
	counted     bool
	unordered   bool   // the page shown is db.Result.Unordered
	unorderTold bool   // the user was told what that means
	noteTold    string // the db.Result.Message of the page shown: told when it is another one
	noCount     bool   // the engine could not count or estimate
	loading     bool
	err         string
	seq         int
	loadedRows  int
	paste       string // "rows" or "cells" while the clipboard read is pending
	pasteAt     time.Time
	find        FindSpec
	cancels     []context.CancelFunc // stop every in-flight load: rows, count and columns
	committing  bool                 // a commit was sent and its reload has not landed yet
	carry       bool                 // the reload on its way keeps the pending edits: a commit saved only some of them
	tellChanged bool                 // and says which of them stand on another value now (reloadKeeping)
	behind      bool                 // something else wrote to the table, and the rows were not read again because of unsent edits
	closed      bool
	wantPKSort  bool // table.default_sort = pk_asc / pk_desc: applied once the key is known
	sortChosen  bool // the user picked or removed the sort: only then is it remembered, a default sort is nobody's choice (as on the web)
	pkDesc      bool
	waitCols    bool // rows are waiting for the column metadata (the query needs the names)
	resCols     []db.ResultColumn
	fb          filterBar
	shown       *shownRows
	toTop       bool // next load is a different query: put the cursor back on row 1
	took        time.Duration

	pageSort     string // db.Result.PageSort of the page shown
	pageSortTold string // the last one the user was told

	// structure / index / ddl views (read-only until stage B)
	structGrid, idxGrid *Grid
	ddl                 string
	structLoaded        bool
	structErr           string
	ddlTop              int
	ddlBase             string // DDL as loaded; triggers are appended for display
	loaded              structureLoadedMsg
	structSeq           int
	structCancel        []context.CancelFunc
	newCols             int // new columns that were given a foreign key (colMeta.id)
	creating            bool
	moved               *structureLoadedMsg // the table as it is now, when somebody else changed it under the draft (askCarry)
	sentPart            bool                // the last commit of the draft failed and may have saved a part of it
	docs                []string
	database            string // the one the rows were read from: SELECT 3 or use db in the editor moves the session
	jsonCache           struct {
		docs  []string
		lines []string
		kinds [][]tokKind
	}
	tree    *docTree
	jsonTop int
	viewAt  func(x int) string // the action of the view whose name the footer shows at cell x; "" for none
}

func newTableTab(ws *Workspace, id int, ref db.ObjRef) *tableTab {
	t := &tableTab{ws: ws, id: id, ref: ref, grid: &Grid{Dialect: ws.caps.Lexer()}, limit: ws.a.d.Cfg.General.RowLimit, hidden: map[string]bool{}}
	t.grid.Editable = !t.noEdits()
	t.grid.NoStripes, t.grid.DecodeSpatial = !ws.a.d.Cfg.Table.AlternatingRows, ws.a.d.Cfg.Table.DecodeSpatial
	cfg := ws.a.d.Cfg.Table
	ts := ws.a.d.State.Table(t.stateKey())
	t.sort, t.filters, t.showFilters = ts.Sort, ts.Filters, ts.ShowBar
	for _, h := range ts.Hidden {
		t.hidden[h] = true
	}
	if len(ts.Sort) == 0 && !ts.SortNone && (cfg.DefaultSort == "pk_asc" || cfg.DefaultSort == "pk_desc") {
		t.wantPKSort, t.pkDesc = true, cfg.DefaultSort == "pk_desc"
	}
	switch cfg.FilterState { // "remember" keeps what the state file said
	case "show":
		t.showFilters = true
	case "hide":
		t.showFilters = false
	}
	t.markApplied() // applied() never falls back to typed-but-unapplied filters
	return t
}

func (ws *Workspace) openStructure(ref db.ObjRef) tea.Cmd {
	cmd := ws.openObject(ref, false)
	if t, ok := ws.tab().(*tableTab); ok && t.ref == ref {
		return tea.Batch(cmd, t.setView(viewStructure))
	}
	return cmd
}

func (t *tableTab) stateKey() string {
	return store.TableKey(t.ws.conn.Name, t.ws.sess.CurrentDatabase(), t.ref.Schema+"."+t.ref.Name)
}

func (t *tableTab) saveState() {
	var hidden []string
	for h := range t.hidden {
		hidden = append(hidden, h)
	}
	ts := t.ws.a.d.State.Table(t.stateKey())
	ts.Hidden, ts.Filters, ts.ShowBar = hidden, t.applied(), t.showFilters
	if t.sortChosen {
		ts.Sort, ts.SortNone = t.sort, len(t.sort) == 0
	}
	t.ws.a.d.State.SetTable(t.stateKey(), ts)
}

// saveSort is saveState after the program took a sort back: one that is saved is replaced too.
func (t *tableTab) saveSort() {
	t.sortChosen = t.sortChosen || len(t.ws.a.d.State.Table(t.stateKey()).Sort) > 0
	t.saveState()
}

func (t *tableTab) ID() int     { return t.id }
func (t *tableTab) Dirty() bool { return t.grid.HasPending() || t.structPending() || t.creating }

// keepsEdits: loading now would drop edits (or the cell editor) the user has open. A tab that was loading has none.
func (t *tableTab) keepsEdits() bool { return !t.loading && (t.grid.HasPending() || t.grid.Editing()) }

func (t *tableTab) Title() string { return t.ref.Name }

func (t *tableTab) Context() string {
	if t.view == viewData && t.showFilters && t.fb.focus {
		return keymap.FilterBar
	}
	switch t.view {
	case viewData:
		return keymap.Grid
	case viewDDL, viewJSON, viewTree: // text to read, with keys of their own (viewKeys): no column to add or cell to set, as on the web
		return keymap.Global
	}
	return keymap.Structure
}

func (t *tableTab) Init() tea.Cmd {
	if t.creating {
		return nil // nothing to browse until the table exists
	}
	return t.load()
}

// ---- loading ----------------------------------------------------------------------------

type tableLoadedMsg struct {
	seq  int
	res  *db.Result
	err  error
	took time.Duration
	back *sortBack // the rows were read without the sort that the server refused
}

// sortBack is the order to go back to when the server refuses a sort, and its reason.
type sortBack struct {
	sort   []db.Sort
	offset int
	at     *db.PageKey
	why    error
}

type tableCountMsg struct {
	seq int
	n   db.Count
	err error
}

type structureLoadedMsg struct {
	seq  int
	cols []db.Column
	idxs []db.Index
	fks  []db.ForeignKey
	trgs []db.Trigger
	err  error
}

type ddlLoadedMsg struct {
	seq int
	ddl string
	err error
}

// pruneHidden forgets hidden columns the table no longer has (renamed or dropped since the state was
// saved); left in, they miscount the visible columns and keep a keyless grid read-only.
// pruneSort drops the sort columns the table does not have (dropped or renamed since the sort was saved) and says whether there were any.
// Only for a load that failed: a document store may sort by a field that the sampled columns miss.
func (t *tableTab) pruneSort() bool {
	if len(t.cols) == 0 {
		return false
	}
	var keep []db.Sort
	for _, s := range t.sort {
		if slices.ContainsFunc(t.cols, func(c db.Column) bool { return c.Name == s.Column }) {
			keep = append(keep, s)
		}
	}
	if len(keep) == len(t.sort) {
		return false
	}
	t.sort = keep
	t.saveSort()
	return true
}

func (t *tableTab) pruneHidden() {
	if len(t.hidden) == 0 || len(t.cols) == 0 {
		return
	}
	have := map[string]bool{}
	for _, c := range t.cols {
		have[c.Name] = true
	}
	pruned := false
	for h := range t.hidden {
		if !have[h] {
			delete(t.hidden, h)
			pruned = true
		}
	}
	if pruned {
		t.saveState()
	}
}

// hiddenCount is how many of the table's columns are hidden.
func (t *tableTab) hiddenCount() int {
	n := 0
	for _, c := range t.cols {
		if t.hidden[c.Name] {
			n++
		}
	}
	return n
}

func (t *tableTab) visibleCols() []string {
	if len(t.hidden) == 0 || len(t.cols) == 0 {
		return nil
	}
	var out []string
	for _, c := range t.gridCols() {
		if !t.hidden[c.Name] {
			out = append(out, c.Name)
		}
	}
	return out
}

// gridCols are the table's columns that the grid can show: SELECT * leaves an INVISIBLE one out.
func (t *tableTab) gridCols() []db.Column {
	return slices.DeleteFunc(slices.Clone(t.cols), func(c db.Column) bool { return c.Invisible })
}

// applied is the filter set the grid shows (typed-but-unapplied edits excluded); exports and
// bulk updates use it so they never act on rows the user cannot see.
func (t *tableTab) applied() db.FilterSet {
	if t.hasApplied {
		return t.appliedSet
	}
	return t.filters
}

// markApplied snapshots the filters the next load runs with.
func (t *tableTab) markApplied() {
	t.appliedSet = db.FilterSet{Filters: append([]db.Filter(nil), t.filters.Filters...), Or: t.filters.Or}
	t.hasApplied = true
}

func (t *tableTab) query() db.RowQuery {
	return db.RowQuery{ObjRef: t.ref, Filters: t.applied(), Sort: t.sort, Limit: t.limit, Offset: t.offset, At: t.at, Columns: t.visibleCols()}
}

// toPage sets the page that the next load reads: the one at offset or, with at, the one beside that key. The offset then only
// numbers the rows.
func (t *tableTab) toPage(offset int, at *db.PageKey) { t.offset, t.at = offset, at }

// load fetches rows, count and (unless cached) column metadata in parallel: a remote server costs
// one round trip of wall time instead of four in a row. Rows only wait for the columns when the
// query itself needs their names (hidden columns, an Any-column filter).
func (t *tableTab) load() tea.Cmd {
	t.cancelLoads() // one load at a time: holding the sort or page key must not pile up queries
	t.loading, t.err, t.counted, t.noCount = true, "", false, false
	t.next, t.prev, t.walked = nil, nil, nil
	t.grid.Editable = false // the rows are about to be replaced; typing into them would be lost
	t.seq++
	if t.cols == nil {
		t.cols = t.ws.meta[t.ref]
		t.pruneHidden()
	}
	if t.cols != nil {
		t.applyDefaultSort()
		return tea.Batch(t.loadRows(), t.loadCount())
	}
	if t.needColsFirst() || t.wantPKSort {
		t.waitCols = true
		return t.loadCols()
	}
	return tea.Batch(t.loadCols(), t.loadRows(), t.loadCount())
}

// applyDefaultSort turns table.default_sort into a real sort once the primary key is known.
func (t *tableTab) applyDefaultSort() {
	if !t.wantPKSort || t.cols == nil {
		return
	}
	t.wantPKSort = false
	for _, c := range t.cols {
		if c.PK {
			t.sort = append(t.sort, db.Sort{Column: c.Name, Desc: t.pkDesc})
		}
	}
}

func (t *tableTab) needColsFirst() bool {
	if len(t.hidden) > 0 {
		return true
	}
	for _, f := range t.applied().Active() {
		if f.Column == db.AnyColumn {
			return true
		}
	}
	return false
}

func (t *tableTab) loadCols() tea.Cmd {
	ref, caps, seq := t.ref, t.ws.caps, t.seq
	cmd, cancel := t.ws.asyncCancel(t.id, func(ctx context.Context, sess db.Session) tea.Msg {
		cols, err := fetchColumns(ctx, sess, caps, ref)
		return colsMetaMsg{ref: ref, cols: cols, err: err, seq: seq}
	})
	t.cancels = append(t.cancels, cancel)
	return cmd
}

func (t *tableTab) loadRows() tea.Cmd { return t.readRows(t.query(), nil) }

func (t *tableTab) readRows(q db.RowQuery, back *sortBack) tea.Cmd {
	seq := t.seq
	q.AsStored = true
	cmd, cancel := t.ws.asyncCancel(t.id, func(ctx context.Context, sess db.Session) tea.Msg {
		start := time.Now()
		res, err := db.ReadPage(ctx, sess, q)
		return tableLoadedMsg{seq: seq, res: res, err: err, took: time.Since(start), back: back}
	})
	t.cancels = append(t.cancels, cancel)
	return cmd
}

// withoutSort reads the page again after a load that failed, in the order of the rows on screen or in none: a server that
// cannot sort by a column must not take the rows away, nor lock a table whose saved sort it refuses. The sort itself is
// dropped only when this works, so a connection that is down does not cost it. nil when the sort is not a likely cause.
func (t *tableTab) withoutSort(why error) tea.Cmd {
	if len(t.sort) == 0 || t.cols == nil {
		return nil
	}
	back := &sortBack{why: why}
	if s := t.shown; s != nil && reflect.DeepEqual(s.applied.Active(), t.applied().Active()) {
		if slices.Equal(s.sort, t.sort) {
			return nil // these rows were read with it
		}
		back.sort = s.sort
		if s.limit == t.limit {
			back.offset, back.at = s.offset, s.at
		}
	}
	q := t.query()
	q.Sort, q.Offset, q.At = back.sort, back.offset, back.at
	t.loading, t.err = true, ""
	return t.readRows(q, back)
}

func sortNames(sorts []db.Sort) string {
	var names []string
	for _, s := range sorts {
		names = append(names, s.Column)
	}
	return strings.Join(names, ", ")
}

func (t *tableTab) cancelStructure() {
	for _, c := range t.structCancel {
		c()
	}
	t.structCancel = nil
}

func (t *tableTab) cancelLoads() {
	for _, c := range t.cancels {
		c()
	}
	t.cancels = nil
}

// Close stops whatever the tab is loading; results for it are dropped by the tab lookup.
func (t *tableTab) Close() {
	t.closed = true
	t.cancelLoads()
	t.cancelStructure()
}

func (t *tableTab) Busy() bool { return t.loading }

// shownRows is what the rows on screen were loaded with; a cancelled load goes back to it.
type shownRows struct {
	offset, limit int
	at            *db.PageKey
	next, prev    *db.PageKey
	walked        *db.Walked
	sort          []db.Sort
	applied       db.FilterSet
	count         db.Count
	counted       bool
}

// CancelWork stops a running load (prefix . from any pane).
func (t *tableTab) CancelWork() tea.Cmd {
	if !t.loading || len(t.cancels) == 0 {
		return nil
	}
	t.cancelLoads()
	t.loading, t.waitCols, t.committing, t.seq = false, false, false, t.seq+1
	if s := t.shown; s != nil { // the rows on screen stay: so do the page, order and filters they were loaded with
		t.toPage(s.offset, s.at)
		t.next, t.prev, t.walked = s.next, s.prev, s.walked
		t.limit, t.sort, t.appliedSet, t.hasApplied = s.limit, s.sort, s.applied, true
		t.count, t.counted, t.toTop = s.count, s.counted, false
		t.applyCols() // editable again
		t.saveState()
	} else {
		t.err = "load cancelled" // no rows is not the same as an empty table
	}
	return t.ws.a.say("load of %s cancelled", t.ref.Name)
}

func (t *tableTab) loadCount() tea.Cmd { return t.countCmd(len(t.applied().Active()) == 0) }

// loadCountExact replaces an estimated row count with a real COUNT.
func (t *tableTab) loadCountExact() tea.Cmd {
	if t.counted && t.count.Exact {
		return t.ws.a.say("the count is already exact: %d", t.count.N)
	}
	return tea.Batch(t.countCmd(false), t.ws.a.say("counting rows…"))
}

func (t *tableTab) countCmd(estimate bool) tea.Cmd {
	seq, q := t.seq, t.query()
	q.Limit, q.Offset, q.At, q.Sort = 0, 0, nil, nil
	cmd, cancel := t.ws.asyncCancel(t.id, func(ctx context.Context, sess db.Session) tea.Msg {
		n, err := sess.Count(ctx, q, estimate)
		return tableCountMsg{seq: seq, n: n, err: err}
	})
	t.cancels = append(t.cancels, cancel)
	return cmd
}

// refetch asks again for a reply that was dropped because it was sent before a reload of everything: nothing else
// would take the tab out of "loading".
func (t *tableTab) refetch(msg tea.Msg) tea.Cmd {
	switch m := msg.(type) {
	case tableLoadedMsg:
		if m.seq == t.seq && t.loading {
			return t.load()
		}
	case colsMetaMsg:
		switch {
		case m.seq != t.seq:
		case t.loading || t.waitCols:
			return t.load()
		case t.cols == nil:
			return t.loadCols()
		}
	case tableCountMsg:
		if m.seq == t.seq {
			return t.loadCount()
		}
	case structureLoadedMsg:
		if m.seq == t.structSeq {
			return t.loadStructure()
		}
	case ddlLoadedMsg:
		if m.seq == t.structSeq && !t.structPending() { // a new load would drop the edits
			return t.loadStructure()
		}
	}
	return nil
}

func (t *tableTab) Handle(msg tea.Msg) tea.Cmd {
	switch m := msg.(type) {
	case colsMetaMsg:
		if m.err != nil {
			if m.seq == t.seq && (t.loading || t.waitCols) {
				t.loading, t.waitCols, t.err = false, false, errText(m.err)
			}
			return nil
		}
		if m.seq != 0 && m.seq != t.seq { // a newer load asked for columns too: older metadata must not win (PK flags drive editing)
			return nil
		}
		t.ws.meta[m.ref] = m.cols
		t.cols = m.cols
		t.pruneHidden()
		t.applyDefaultSort()
		if t.waitCols && m.seq == t.seq {
			t.waitCols = false
			return tea.Batch(t.loadRows(), t.loadCount())
		}
		if t.err != "" && !t.loading {
			if t.pruneSort() {
				return t.load()
			}
			if cmd := t.withoutSort(errors.New(t.err)); cmd != nil {
				return cmd
			}
		}
		t.applyCols()
	case tableLoadedMsg:
		if m.seq != t.seq {
			return nil
		}
		t.loading, t.committing = false, false
		if m.err != nil && m.back != nil { // it was not the sort: the first error counts
			t.err = errText(m.back.why)
			return nil
		}
		if m.err != nil {
			t.err = errText(m.err)
			if len(t.filters.Active()) > 0 {
				t.showFilters = true // a saved filter is the likely cause: make it visible so it can be fixed or cleared
			}
			t.ws.log(fmt.Sprintf("-- browse %s: %v", objKey(t.ref), m.err), m.took, m.err)
			if t.pruneSort() {
				return t.load()
			}
			return t.withoutSort(m.err)
		}
		var said tea.Cmd
		if m.back != nil {
			said = t.ws.a.fail(fmt.Errorf("Not sorted by %s: %s", sortNames(t.sort), errText(m.back.why)))
			t.toPage(m.back.offset, m.back.at)
			t.sort = m.back.sort
			t.toTop = t.toTop && t.shown == nil // the rows on screen stay where they are
			t.saveSort()
		}
		t.took = m.took
		t.ws.log(t.describeQuery(), m.took, nil)
		if w := m.res.Walked; w != nil {
			if t.offset = w.Offset; w.Offset == 0 { // the first page is where the table begins, whatever is added before these rows
				t.at = nil
			}
		}
		if len(m.res.Rows) == 0 && t.offset > 0 { // the last page went away (its rows were deleted): show the one before
			t.toPage(t.pageBefore(), nil)
			return t.load()
		}
		var keep []pendingRow
		if t.carry {
			keep = t.grid.pendingRows()
		}
		spots := t.grid.landing()
		t.fill(m.res)
		tell := t.tellChanged
		t.carry, t.behind, t.tellChanged = false, false, false
		lost, gone := t.grid.putBack(keep)
		t.grid.goToSpot(spots)
		why := droppedEdits(lost, gone)
		if why == "" && tell {
			why = t.grid.afterReload(keep)
		}
		if why != "" {
			return t.ws.a.say("%s", why)
		}
		if said != nil {
			return said
		}
		if m.res.Unordered && t.offset > 0 && !t.unorderTold {
			t.unorderTold = true
			return t.ws.a.say(db.UnorderedNote)
		}
		if t.pageSort != t.pageSortTold && t.pageSort != "" { // once for each column
			t.pageSortTold = t.pageSort
			return t.ws.a.say("%s", t.pageSort)
		}
		if note := m.res.Message; note != t.noteTold { // what the driver has to say about the filter, once and not on every page
			if t.noteTold = note; note != "" {
				return t.ws.a.say("%s", note)
			}
		}
	case wholeRowsMsg:
		return t.duplicateWhole(m)
	case tableCountMsg:
		if m.seq == t.seq {
			t.noCount = m.err != nil
		}
		if m.seq == t.seq && m.err == nil {
			t.count, t.counted = m.n, true
			if t.shown != nil && !t.loading {
				t.shown.count, t.shown.counted = m.n, true
			}
			// an estimate is only worth showing for big tables; small ones get the exact number
			if over := t.ws.a.d.Cfg.General.EstimateCountOver; !m.n.Exact && over > 0 && m.n.N < over {
				return t.countCmd(false)
			}
		}
	case structureLoadedMsg:
		if m.seq != t.structSeq {
			return nil
		}
		if m.err != nil {
			t.structLoaded, t.structErr = true, m.err.Error()
			return nil
		}
		t.showStructure(m)
	case ddlLoadedMsg:
		if m.seq != t.structSeq {
			return nil
		}
		if m.err == nil {
			t.ddlBase = m.ddl
			if strings.TrimSpace(m.ddl) == "" { // "" means "still loading" to the view
				t.ddlBase = "-- the server returned no DDL for this object"
			}
		} else {
			t.ddlBase = "-- " + m.err.Error()
		}
		t.composeDDL()
	default:
		if cmd, ok := t.ws.handleGlobal(msg); ok {
			return cmd
		}
	}
	return nil
}

// pageBefore is where to go from a page without rows: one page back, or the last page when an exact count says it is
// further back. An estimate can be far behind the table (MySQL keeps one for a day), so it does not decide.
func (t *tableTab) pageBefore() int {
	size := max(1, t.limit)
	prev := max(0, t.offset-size)
	if t.counted && t.count.Exact && t.count.N > 0 {
		prev = min(prev, int(t.count.N-1)/size*size)
	}
	return prev
}

func (t *tableTab) describeQuery() string {
	s := "-- browse " + objKey(t.ref)
	if n := len(t.filters.Active()); n > 0 {
		s += fmt.Sprintf(" where %d filter(s)", n)
	}
	for _, o := range t.sort {
		s += " order by " + o.Column
		if o.Desc {
			s += " desc"
		}
	}
	return s + fmt.Sprintf(" limit %d offset %d", t.limit, t.offset)
}

func (t *tableTab) fill(res *db.Result) {
	pk, shared, computed, filled := map[string]bool{}, map[string]bool{}, map[string]bool{}, db.ServerFills(t.ws.caps.Dialect, t.cols)
	types := map[string]string{}
	for _, c := range t.cols {
		pk[c.Name], shared[c.Name], types[c.Name] = c.PK, c.KeyNotUnique, c.Type
		computed[c.Name] = c.Generated()
	}
	cols := make([]gridCol, len(res.Columns))
	for i, c := range res.Columns {
		typ := c.Type
		if typ == "" {
			typ = types[c.Name]
		}
		cols[i] = gridCol{Name: c.Name, Type: typ, PK: pk[c.Name], Shared: shared[c.Name], Place: pk[c.Name] && db.PlaceKey(t.ws.caps.Dialect, c.Name), Filled: filled[c.Name], Computed: computed[c.Name]}
	}
	first := len(t.grid.Cols) == 0
	t.grid.SetData(cols, res.Rows)
	t.grid.SetDocs(res.Docs)
	if first {
		t.restoreWidths() // widths dragged with the mouse in an earlier session
	}
	t.resCols = res.Columns
	// Rows are identified by their primary key: with a key column hidden (or, for a table
	// without a key, any column hidden) an edit could hit other rows, so the grid turns read-only.
	// Until the column metadata has arrived the key is unknown, so the grid starts read-only.
	t.grid.Editable = !t.noEdits() && t.cols != nil && t.keyVisible(res.Columns)
	if t.toTop {
		t.grid.ToTop()
		t.toTop = false
	}
	t.grid.RowOffset = t.offset
	t.grid.SortCol, t.grid.SortDesc, t.grid.Sorts = "", false, t.sort
	if len(t.sort) > 0 {
		t.grid.SortCol, t.grid.SortDesc = t.sort[0].Column, t.sort[0].Desc
	}
	t.grid.fitHeaders()
	t.loadedRows, t.unordered, t.pageSort = len(res.Rows), res.Unordered, res.PageSort
	t.docs, t.tree = res.Docs, nil
	t.next, t.prev, t.walked = res.Beside(false), res.Beside(true), res.Walked
	t.shown = &shownRows{offset: t.offset, at: t.at, next: t.next, prev: t.prev, walked: t.walked, limit: t.limit, sort: t.sort, applied: t.applied(), count: t.count, counted: t.counted}
	t.database = t.ws.sess.CurrentDatabase()
}

// applyCols puts column metadata that arrived after the rows onto the grid (key icons, types,
// editability) without reloading the data.
func (t *tableTab) applyCols() {
	if t.cols == nil || len(t.grid.Cols) == 0 {
		return
	}
	by, filled := map[string]db.Column{}, db.ServerFills(t.ws.caps.Dialect, t.cols)
	for _, c := range t.cols {
		by[c.Name] = c
	}
	for i := range t.grid.Cols {
		if c, ok := by[t.grid.Cols[i].Name]; ok {
			t.grid.Cols[i].Filled, t.grid.Cols[i].Computed = filled[c.Name], c.Generated()
			t.grid.Cols[i].PK, t.grid.Cols[i].Shared = c.PK, c.KeyNotUnique
			t.grid.Cols[i].Place = c.PK && db.PlaceKey(t.ws.caps.Dialect, c.Name)
			if t.grid.Cols[i].Type == "" {
				t.grid.Cols[i].Type = c.Type
			}
		}
	}
	t.grid.fitHeaders()
	t.grid.Editable = !t.loading && !t.noEdits() && t.keyVisible(t.resCols)
}

// keyVisible says whether the loaded columns still identify rows safely.
func (t *tableTab) keyVisible(shown []db.ResultColumn) bool {
	have := map[string]bool{}
	for _, c := range shown {
		have[c.Name] = true
	}
	hasPK := false
	for _, c := range t.cols {
		if c.RowKey() {
			hasPK = true
			if !have[c.Name] {
				return false
			}
		}
	}
	return hasPK || t.hiddenCount() == 0 && len(t.gridCols()) == len(t.cols) // no unique key: rows are matched on every value, so none may be hidden
}

// ---- input ------------------------------------------------------------------------------

// guard runs then immediately, or after the user confirms losing pending edits.
func (t *tableTab) guard(then func() tea.Cmd) tea.Cmd {
	if !t.grid.HasPending() {
		return then()
	}
	if t.ws.sends(t) { // the edits are on their way to the server: there is nothing to discard
		return t.ws.a.say("%s", t.ws.sending())
	}
	t.ws.a.push(&confirmDlg{title: "Discard pending changes?", lines: []string{"This changes what is loaded; uncommitted edits in " + t.ref.Name + " will be lost."}, yes: "Discard", danger: true, onYes: func() tea.Cmd {
		t.dropRowEdits()
		return then()
	}})
	return nil
}

// askLosing is guard for an action that writes and then loads tabs again: one question for all of them. Its yes only agrees to
// lose what is unsent now. run calls drop when the action has happened; when it is declined or refused later on, nothing is lost.
func (w *Workspace) askLosing(tabs []*tableTab, run func(drop func()) tea.Cmd) tea.Cmd {
	agreed, nums := map[*tableTab][]pendingRow{}, []string{}
	for i, t := range w.tabs {
		tt, ok := t.(*tableTab)
		if !ok || !slices.Contains(tabs, tt) || !tt.grid.HasPending() {
			continue
		}
		if w.sends(tt) { // the edits are on their way to the server: there is nothing to discard
			return w.a.say("%s", w.sending())
		}
		agreed[tt], nums = tt.grid.pendingRows(), append(nums, w.tabPlace(i))
	}
	if len(agreed) == 0 {
		return run(func() {})
	}
	lines := []string{"This changes what is loaded; uncommitted edits in " + tabs[0].ref.Name + " will be lost."}
	if len(nums) > 1 {
		lines = append(lines, "They are in "+strings.Join(nums[:len(nums)-1], ", ")+" and "+nums[len(nums)-1]+".")
	}
	w.a.push(&confirmDlg{title: "Discard pending changes?", lines: lines, yes: "Discard", danger: true, onYes: func() tea.Cmd {
		return run(func() {
			for t, edits := range agreed {
				t.dropAgreed(edits)
			}
		})
	}})
	return nil
}

// tablesOf are the open tabs of ref.
func (w *Workspace) tablesOf(ref db.ObjRef) (tabs []*tableTab) {
	for _, t := range w.tabs {
		if tt, ok := t.(*tableTab); ok && tt.ref == ref {
			tabs = append(tabs, tt)
		}
	}
	return tabs
}

// rowsChanged is for a write to tables whose tabs did not make it (except: the one that did): their open tabs read the rows
// again. One with unsent edits stays as it is, because they were made on the rows it shows, and its footer says that it is behind.
func (w *Workspace) rowsChanged(except *tableTab, match func(db.ObjRef) bool) tea.Cmd {
	var cmds []tea.Cmd
	for _, x := range w.tabs {
		t, ok := x.(*tableTab)
		switch {
		case !ok || t == except || !match(t.ref):
		case t.Dirty() || t.grid.Editing() || w.sends(t):
			t.behind = true
			if t.structPending() && !t.creating {
				cmds = append(cmds, t.checkMoved())
			}
		default:
			if _, known := w.meta[t.ref]; !known { // the structure may be another one too
				if t.cols, t.structLoaded = nil, false; t.view != viewData {
					cmds = append(cmds, t.loadStructure())
				}
			}
			cmds = append(cmds, t.load())
		}
	}
	return tea.Batch(cmds...)
}

// dropAgreed throws those of the pending row edits away that are in edits; what was typed since stays.
func (t *tableTab) dropAgreed(edits []pendingRow) {
	if t.grid.Editing() || t.ws.sends(t) { // the caller does not load it now (see startImport)
		return
	}
	keep := editsSince(t.grid.pendingRows(), edits)
	t.dropRowEdits()
	t.grid.putBack(keep)
}

// droppedEdits says which edits have no place in the rows that were loaded again (see Grid.putBack), "" when all have one.
func droppedEdits(rows int, cols []string) string {
	var what []string
	if rows > 0 {
		what = append(what, "pending changes to rows that moved or are gone were dropped")
	}
	if len(cols) > 0 {
		what = append(what, "pending values of "+strings.Join(cols, ", ")+" were dropped: the rows have no such column now")
	}
	if len(what) == 0 {
		return ""
	}
	return "The table was reloaded: " + strings.Join(what, "; ")
}

// dropRowEdits throws the pending row edits away now: the load that follows may fail, and a commit must not send them then.
func (t *tableTab) dropRowEdits() {
	t.carry, t.tellChanged = false, false
	t.grid.DiscardPending()
}

func (t *tableTab) Input(msg tea.Msg) tea.Cmd {
	if t.view >= viewJSON {
		return t.docInput(msg)
	}
	if t.view != viewData {
		return t.structInput(msg)
	}
	g := t.grid
	if t.showFilters && t.fb.focus {
		return t.filterInput(msg)
	}
	if cm, ok := msg.(tea.ClipboardMsg); ok {
		mode := t.paste
		t.paste = ""
		if mode == "" {
			return nil
		}
		return t.pasteText(cm.Content, mode)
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
	if p, ok := msg.(tea.PasteMsg); ok { // the terminal's own paste key does what the paste keys do
		mode := "rows"
		if t.paste != "" && time.Since(t.pasteAt) < time.Minute { // asked for just now, and the terminal did not answer
			mode = t.paste
		} else if g.selecting {
			mode = "cells"
		}
		t.paste = ""
		if !g.Editable {
			return t.changed(false)
		}
		return t.pasteText(strings.ReplaceAll(strings.ReplaceAll(p.Content, "\r\n", "\n"), "\r", "\n"), mode) // many terminals send a line break as \r
	}
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil
	}
	key := keymap.FromMsg(k)
	extend := strings.HasPrefix(key, "shift+")
	key = strings.TrimPrefix(key, "shift+")
	switch key {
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
	case "home":
		g.GoCol(0, extend)
	case "end":
		g.GoCol(len(g.Cols)-1, extend)
	case "g":
		g.GoRow(0, false)
	case "G":
		g.GoRow(len(g.Rows)-1, false)
	case "esc":
		g.ClearSelection()
	case "enter": // a popover: cells can hold a whole JSON document
		if !g.Editable || g.cur() == nil || g.cur().State == rowDeleted || g.fixed() != nil {
			return t.quickLook()
		}
		return editCellInPopover(t.ws, g)
	case "space":
		return t.ws.toggleDetail()
	case "s":
		return t.cycleSort()
	case "/":
		return t.findPrompt(g)
	case "n":
		return t.ws.a.findAgain(g, t.find, 1)
	case "N":
		return t.ws.a.findAgain(g, t.find, -1)
	case ">":
		t.resizeCol(2)
	case "<":
		t.resizeCol(-2)
	case "delete", "backspace":
		return t.changed(g.DeleteRows())
	case "i":
		return t.changed(g.AddRow())
	case "e":
		return t.changed(g.StartEdit())
	}
	return nil
}

// pasteText puts clipboard text into the grid: as new "rows", or into the "cells" from the selection on.
func (t *tableTab) pasteText(text, mode string) tea.Cmd {
	data := ParseClip(text, mode == "cells" || len(t.grid.Cols) == 1) // in a table of one column a comma is no separator
	paste := t.grid.PasteRows
	if mode == "cells" {
		paste = t.grid.PasteCells
	}
	if !paste(data) {
		return t.ws.a.fail(t.notPasted())
	}
	return t.ws.a.did("pasted %d row(s)", len(data))
}

// changed answers an editing key: when the grid refused it, it says why.
func (t *tableTab) changed(ok bool) tea.Cmd {
	switch {
	case ok:
		return nil
	case t.loading:
		return t.ws.a.say("%s is still loading", t.ref.Name)
	case !t.grid.Editable:
		return t.ws.a.fail(t.readOnly())
	case len(t.grid.Rows) == 0:
		return t.ws.a.say("there are no rows")
	case t.grid.fixed() != nil:
		return t.ws.a.fail(t.grid.fixed())
	}
	return nil // a row marked for deletion
}

// wholeRowsMsg is the page on screen read again with every column, for a copy of rows.
type wholeRowsMsg struct {
	seq  int
	rows []*gridRow // the rows to copy
	res  *db.Result
	err  error
}

// duplicateRows copies the selected rows. With hidden columns the grid does not have the whole of a loaded row: the page is read
// again with all columns first, or the copy would lack their values and nobody would see it.
func (t *tableTab) duplicateRows() tea.Cmd {
	g := t.grid
	rows := g.selectedRowPtrs()
	whole := db.WholeColumns(t.cols)
	if t.hiddenCount() == 0 && whole == nil || !g.Editable || !slices.ContainsFunc(rows, func(r *gridRow) bool { return r.Orig != nil }) {
		return t.changed(g.DuplicateRows())
	}
	seq, q := t.seq, t.query()
	q.AsStored, q.Columns = true, whole
	cmd, cancel := t.ws.asyncCancel(t.id, func(ctx context.Context, sess db.Session) tea.Msg {
		res, err := db.ReadPage(ctx, sess, q)
		return wholeRowsMsg{seq: seq, rows: rows, res: res, err: err}
	})
	t.cancels = append(t.cancels, cancel)
	return tea.Batch(cmd, t.ws.a.say("reading the hidden columns of %d row(s)…", len(rows)))
}

// duplicateWhole makes the copies that duplicateRows wanted, all of them or none.
func (t *tableTab) duplicateWhole(m wholeRowsMsg) tea.Cmd {
	g := t.grid
	switch {
	case m.seq != t.seq: // another load has replaced the rows
		return nil
	case m.err != nil:
		return t.ws.a.fail(fmt.Errorf("not duplicated: the hidden columns could not be read: %w", m.err))
	}
	shown, loaded, orig, idx, err := g.toCopy(m.rows)
	if err != nil {
		return t.ws.a.fail(err)
	}
	at := db.WholeRows(shown, orig, m.res)
	if k := slices.Index(at, -1); k >= 0 {
		return t.ws.a.fail(fmt.Errorf("not duplicated: row %d is not the same on the server any more, reload the table (%s)", g.RowOffset+loaded[k]+1, t.keyFor("reload_tab")))
	}
	names, ok := g.duplicateFrom(idx, loaded, m.res, at, db.ServerFills(t.ws.caps.Dialect, t.cols))
	switch {
	case !ok:
		return t.changed(false)
	case len(names) == 0:
		return t.ws.a.did("duplicated %d row(s)", len(idx))
	}
	return t.ws.a.did("duplicated %d row(s), with the hidden %s", len(idx), strings.Join(names, ", "))
}

// readOnly says why the rows cannot be changed, and what to do where something can be done.
func (t *tableTab) readOnly() error {
	var key []string
	hasKey := false
	for _, c := range t.cols {
		if c.RowKey() {
			hasKey = true
			if t.hidden[c.Name] {
				key = append(key, c.Name)
			}
		}
	}
	if t.ws.conn.ReadOnly {
		return errors.New(db.ReadOnlyRefusal)
	}
	if t.system() {
		return errors.New(db.SystemNote(t.ref.Schema))
	}
	if t.ref.Kind == db.KindTable && !t.ws.caps.NoEdit && t.cols != nil {
		switch {
		case len(key) > 0:
			return fmt.Errorf("the key column %s is hidden: show it (%s) to edit the rows", strings.Join(key, ", "), t.keyFor("columns"))
		case !hasKey && len(t.gridCols()) < len(t.cols):
			return fmt.Errorf("%s has no key, so its rows are matched on every column, and it has an INVISIBLE one: change them with a statement", t.ref.Name)
		case !hasKey && t.hiddenCount() > 0:
			return fmt.Errorf("%s has no key, so its rows are matched on every column: show the hidden ones (%s) to edit", t.ref.Name, t.keyFor("columns"))
		}
	}
	return fmt.Errorf("%s is read-only", t.ref.Name)
}

func (t *tableTab) notPasted() error {
	if !t.grid.Editable {
		return t.readOnly()
	}
	if err := t.grid.fixed(); err != nil && len(t.grid.Rows) > 0 {
		return err
	}
	return errClipEmpty
}

// findPrompt opens the find / replace form; n / N repeat the search.
func (t *tableTab) findPrompt(g *Grid) tea.Cmd {
	t.ws.a.findForm("Find in the loaded rows", g, &t.find, true)
	return nil
}

func (t *tableTab) resizeCol(d int) {
	if t.grid.col < len(t.grid.Cols) {
		c := &t.grid.Cols[t.grid.col]
		c.Width, c.Sized = clamp(c.Width+d, 4, 120), true
	}
}

func (t *tableTab) cycleSort() tea.Cmd {
	g := t.grid
	if g.col >= len(g.Cols) {
		return nil
	}
	name := g.Cols[g.col].Name
	return t.guard(func() tea.Cmd { return t.sortBy(name) })
}

func (t *tableTab) sortBy(name string) tea.Cmd {
	switch {
	case len(t.sort) == 0 || t.sort[0].Column != name:
		t.sort = []db.Sort{{Column: name}}
	case !t.sort[0].Desc:
		t.sort = []db.Sort{{Column: name, Desc: true}}
	default:
		t.sort = nil
	}
	t.toPage(0, nil)
	t.toTop, t.sortChosen = true, true
	t.saveState()
	return t.load()
}

func (t *tableTab) quickLook() tea.Cmd {
	v, ok := t.grid.CursorValue()
	if !ok {
		return nil
	}
	if _, text := v.(string); text { // the hex digits of a geometry; bytes keep their other views
		v = t.grid.shown(t.grid.cur(), t.grid.col)
	}
	var save func([]byte) tea.Cmd
	if t.grid.Editable && t.grid.fixed() == nil {
		save = func(b []byte) tea.Cmd { t.grid.SetCell(b); return nil }
	}
	t.ws.a.push(t.ws.a.newQuickLookValue(t.grid.Cols[t.grid.col].Name, v, save))
	return nil
}

// ---- actions ----------------------------------------------------------------------------

// keepsEdit are actions that only look or move panes around: an open cell editor stays open for them.
var keepsEdit = map[string]bool{"help": true, "toggle_console": true, "toggle_sidebar": true, "toggle_row_detail": true,
	"toggle_panels": true, "jobs": true, "connection_details": true, "open_anything": true, "console": true}

func (t *tableTab) Action(name string) (bool, tea.Cmd) {
	// A prefix action while a cell editor is open saves that edit first (like clicking elsewhere);
	// otherwise add_row & co would act on a half-typed cell.
	if t.view == viewData && t.grid.Editing() && !keepsEdit[name] {
		t.grid.FinishEdit(true)
	}
	if g := t.editGrid(); t.view != viewData && g != nil && g.Editing() && !keepsEdit[name] {
		g.FinishEdit(true)
	}
	g := t.grid
	switch name {
	case "show_data":
		return true, t.setView(viewData)
	case "show_structure":
		return true, t.setView(viewStructure)
	case "show_index":
		return true, t.setView(viewIndex)
	case "show_ddl":
		return true, t.setView(viewDDL)
	case "show_json":
		return true, t.setView(viewJSON)
	case "show_tree":
		return true, t.setView(viewTree)
	}
	if t.view != viewData {
		if t.view == viewDDL || t.view >= viewJSON {
			return false, nil
		}
		switch name {
		case "add_row", "delete_rows", "set_value":
			if t.editGrid() == nil {
				return true, t.ws.a.say("the structure is still loading")
			}
		}
		switch name {
		case "copy_rows_as", "copy_cells_as":
			return true, t.structCopyAs()
		case "add_row":
			return true, t.structAdd(t.editGrid())
		case "delete_rows":
			t.editGrid().DeleteRows()
			return true, nil
		case "set_value":
			return true, t.structSetValue()
		}
		return false, nil
	}
	switch name {
	case "add_row":
		return true, t.changed(g.AddRow())
	case "duplicate_rows":
		return true, t.duplicateRows()
	case "delete_rows":
		return true, t.changed(g.DeleteRows())
	case "copy_rows":
		return true, t.copy(g.CopyRows(FmtPlain, t.ref.Name), "rows")
	case "copy_cells":
		return true, t.copy(g.CopyCells(FmtPlain, t.ref.Name), "cells")
	case "copy_rows_as":
		t.ws.a.pushCopyAs("Copy rows as", CopyFormats, func(f CopyFormat) tea.Cmd { return t.copy(g.CopyRows(f, t.ref.Name), "rows") })
	case "copy_cells_as":
		t.ws.a.pushCopyAs("Copy selected cells as", CopyFormats, func(f CopyFormat) tea.Cmd { return t.copy(g.CopyCells(f, t.ref.Name), "cells") })
	case "copy_column":
		return true, t.copyColumn()
	case "column_menu":
		return true, t.columnMenu()
	case "set_value":
		return true, t.setValueMenu()
	case "paste_rows", "paste_cells":
		if !g.Editable {
			return true, t.ws.a.fail(t.readOnly())
		}
		t.paste, t.pasteAt = strings.TrimPrefix(name, "paste_"), time.Now()
		return true, t.ws.a.readClip()
	case "quick_look":
		return true, t.quickLook()
	case "filters":
		switch {
		case t.showFilters && t.fb.focus:
			t.fb.focus, t.showFilters = false, false
		case t.showFilters && len(t.filters.Filters) > 0:
			t.fb.focus = true
		default: // also a bar that is shown without a filter (filter_state = "show"): it gets its first one to type in
			t.openFilters()
		}
	case "apply_filters":
		return true, t.applyFilters()
	case "filter_sql":
		return true, t.showFilterSQL()
	case "filter_clear_all":
		return true, t.clearFilters()
	case "filter_add_copy":
		if !t.showFilters {
			return true, nil
		}
		t.addFilterCopy()
		return true, nil
	case "find":
		return true, t.findPrompt(g)
	case "find_next":
		return true, t.ws.a.findAgain(g, t.find, 1)
	case "find_prev":
		return true, t.ws.a.findAgain(g, t.find, -1)
	case "filter_export":
		return true, t.exportFiltered()
	case "columns":
		return true, t.columnsPicker()
	case "sort_columns":
		return true, t.sortColumns()
	case "bulk_update":
		return true, t.bulkUpdate()
	case "hide_column":
		return true, t.hideColumn()
	case "show_all_columns":
		return true, t.showAllColumns()
	case "quick_filter":
		return true, t.quickFilter()
	case "follow_fk":
		return true, t.followFK()
	case "count_exact":
		return true, t.loadCountExact()
	case "page_settings":
		return true, t.pageSettings()
	case "first_row":
		g.GoRow(0, false)
	case "last_row":
		g.GoRow(len(g.Rows)-1, false)
	case "next_page":
		if t.hasNextPage() {
			return true, t.guard(func() tea.Cmd {
				t.toPage(t.offset+t.limit, t.next)
				t.toTop = true
				return t.load()
			})
		}
	case "prev_page":
		if t.offset > 0 {
			return true, t.guard(func() tea.Cmd {
				t.toPage(max(0, t.offset-t.limit), t.prev)
				t.toTop = true
				return t.load()
			})
		}
	default:
		return false, nil
	}
	return true, nil
}

// pageSettings is the Limit / Offset box under the grid.
func (t *tableTab) pageSettings() tea.Cmd {
	t.ws.a.push(newForm("Rows per page and offset", []formField{
		{Key: "limit", Label: "Limit", Kind: fText, Value: strconv.Itoa(t.limit)},
		{Key: "offset", Label: "Offset", Kind: fText, Value: strconv.Itoa(t.offset)},
	}, func(v map[string]string) tea.Cmd {
		lim, _ := strconv.Atoi(strings.TrimSpace(v["limit"]))
		off, _ := strconv.Atoi(strings.TrimSpace(v["offset"]))
		return t.guard(func() tea.Cmd {
			t.toPage(off, nil)
			t.limit, t.toTop = lim, true
			return t.load()
		})
	}).checked(func(v map[string]string) error {
		lim, err1 := strconv.Atoi(strings.TrimSpace(v["limit"]))
		off, err2 := strconv.Atoi(strings.TrimSpace(v["offset"]))
		if err1 != nil || err2 != nil || lim < 1 || off < 0 {
			return fmt.Errorf("limit must be 1 or more, offset 0 or more")
		}
		return nil
	}))
	return nil
}

func (t *tableTab) copy(text, what string) tea.Cmd {
	g := t.grid
	if t.view != viewData {
		g = t.editGrid()
	}
	return t.ws.a.copyCells(g, text, what)
}

func (t *tableTab) copyColumn() tea.Cmd {
	more := ""
	if t.offset > 0 || t.hasNextPage() {
		more = "the table has more rows"
	}
	return t.ws.a.copyColumn(t.grid, more)
}

func (t *tableTab) setValueMenu() tea.Cmd {
	if !t.grid.Editable {
		return t.ws.a.fail(t.readOnly())
	}
	items := []pickItem{{Label: "NULL", Value: db.Null}, {Label: "DEFAULT", Value: db.Default}, {Label: "EMPTY", Value: db.Empty}, {Label: "NOW()", Value: db.Expr("NOW()")}}
	if t.ws.caps.Dialect == "clickhouse" {
		items[3].Value = db.Expr("now()")
	}
	t.ws.a.pushSetValue(t.grid, items)
	return nil
}

// Do implements undo/redo/reload for the workspace actions.
func (t *tableTab) Do(name string) tea.Cmd {
	if t.view == viewStructure || t.view == viewIndex {
		if g := t.editGrid(); g != nil {
			switch name {
			case "undo":
				g.Undo()
				return nil
			case "redo":
				g.Redo()
				return nil
			}
		}
		if name == "undo" || name == "redo" {
			return nil
		}
		if name == "reload_tab" { // the structure views reload the structure, not the rows
			if t.structPending() {
				t.ws.a.push(&confirmDlg{title: "Reload and discard pending changes?", yes: "Reload", danger: true, onYes: func() tea.Cmd {
					t.discardStructure()
					t.structLoaded, t.cols = false, nil
					t.ws.forget(&t.ref)
					return t.loadStructure()
				}})
				return nil
			}
			t.structLoaded, t.cols = false, nil
			t.ws.forget(&t.ref)
			return t.loadStructure()
		}
	}
	switch name {
	case "undo":
		t.grid.Undo()
	case "redo":
		t.grid.Redo()
	case "reload_tab":
		if t.Dirty() {
			t.ws.a.push(&confirmDlg{title: "Reload and discard pending changes?", yes: "Reload", danger: true, onYes: func() tea.Cmd {
				t.dropRowEdits()
				if t.structPending() {
					t.discardStructure()
				}
				return t.load()
			}})
			return nil
		}
		t.cols, t.structLoaded = nil, false
		t.ws.forget(&t.ref)
		return t.load()
	}
	return nil
}

// Statements plans the pending edits at once, waiting for the server if need be; the app itself goes through planEdits.
func (t *tableTab) Statements() ([]db.Statement, error) {
	d, err := t.draft()
	if d == nil {
		return nil, err
	}
	return d.plan()
}

// draft is a copy of the pending edits of the view that is open.
func (t *tableTab) draft() (*draft, error) {
	if t.view == viewStructure || t.view == viewIndex {
		return t.structDraft()
	}
	if !t.grid.HasPending() {
		return nil, nil
	}
	if now := t.ws.sess.CurrentDatabase(); t.ws.away == nil && t.database != "" && now != t.database { // the same name there is another table or key (away: startPlan says to wait)
		return nil, fmt.Errorf("these rows are from %s, but the connection is now on %s: switch back to send the changes", t.database, now)
	}
	if err := t.grid.BadCell(); err != nil {
		return nil, err
	}
	ch := db.WithColumns(t.grid.Changes(t.ref), t.cols)
	if err := db.CheckKeys(t.ws.caps.Dialect, t.cols, ch); err != nil {
		return nil, err
	}
	ch = db.CheckChanged(t.ws.caps.Dialect, t.ws.a.d.Cfg.Table.CheckChanged, ch, t.cols)
	sess := t.ws.sess
	return &draft{sess: sess, edits: ch, plan: func() ([]db.Statement, error) { return sess.Plan(ch) }}, nil
}

// notNow is why the edits cannot be sent at this moment (see committer).
func (t *tableTab) notNow() string {
	why := t.ws.notNow()
	switch g := t.editGrid(); {
	case why != "":
	case t.view == viewData && (t.loading || t.committing):
		why = "the table is still loading"
	case t.view == viewData && t.grid.Editing() || t.view != viewData && g != nil && g.Editing():
		why = "a cell is being edited"
	}
	return why
}

// Pending counts the marks Discard drops in the view that is open.
func (t *tableTab) Pending() int {
	if t.view == viewStructure || t.view == viewIndex {
		return t.structEdits()
	}
	return t.grid.PendingRows()
}

func (t *tableTab) structEdits() int {
	if t.structGrid == nil || t.idxGrid == nil {
		return 0
	}
	n := t.structGrid.PendingRows() + t.idxGrid.PendingRows()
	if t.structReordered() { // a move marks no row, but it changes the place of two
		n = max(n, 2)
	}
	return n
}

func (t *tableTab) Discard() {
	if t.view == viewStructure || t.view == viewIndex {
		t.discardStructure()
		return
	}
	t.grid.DiscardPending()
}

// rowsAway is as queryTab.rowsAway. The structure has rows of its own, with the same actions.
func (t *tableTab) rowsAway() string {
	if t.view == viewDDL || t.view >= viewJSON {
		return "the " + viewNames[t.view] + " is shown, not the rows: " + orDefault(t.keyFor("show_data"), "the Data view") + " goes back to them"
	}
	return ""
}

func (t *tableTab) Commit() tea.Cmd {
	if t.view == viewStructure || t.view == viewIndex {
		return t.commitStructure()
	}
	if !t.grid.HasPending() {
		return t.ws.a.say("no pending changes")
	}
	if t.loading || t.committing {
		return t.ws.a.say("still loading; wait before committing again")
	}
	if why := t.notNow(); why != "" {
		return t.ws.a.say("%s; wait before committing", why)
	}
	return t.ws.planEdits(t, true, "no pending changes")
}

// send sends the statements of p, which still are what the tab holds (see planJob.stale).
func (t *tableTab) send(p *planJob, stmts []db.Statement) tea.Cmd {
	changes, rows := p.draft.edits.([]db.Change)
	if !rows {
		return t.sendStructure(p, stmts)
	}
	send := func() tea.Cmd {
		return t.ws.executeOn(p.tab, p.sess, p.stale, changes, stmts, func(err error) tea.Cmd {
			var others tea.Cmd
			if mayBeSaved(p.sess, stmts, err) {
				others = t.ws.rowsChanged(t, oneTable(t.ref))
			}
			if saved := db.SavedChanges(stmts, err); saved != nil && !t.closed { // a second commit must send only the others
				t.grid.Saved(saved)
				t.committing, t.carry = true, true
				return tea.Batch(t.load(), others)
			}
			if err != nil || t.closed {
				return others
			}
			t.committing = true // until the reload lands (the apply itself is covered by w.applying)
			t.grid.AllSaved()   // the server has them now; a second commit must not resend the INSERTs
			return tea.Batch(t.load(), others, t.ws.a.did("committed %d statement(s)", len(stmts)))
		})
	}
	if t.keylessWrites() {
		title := t.ref.Name + " has no primary key"
		if t.sharedKey() {
			title = t.ref.Name + " has no unique key"
		}
		t.ws.a.push(&confirmDlg{title: title, yes: "Commit anyway", danger: true, onYes: send,
			lines: []string{"Rows are identified by all of their values, so every row identical to an edited or deleted one is changed or deleted too."}})
		return nil
	}
	return send()
}

// sharedKey: the table's primary key is not unique (ClickHouse), so edits match the row on every value.
func (t *tableTab) sharedKey() bool {
	for _, c := range t.cols {
		if c.KeyNotUnique {
			return true
		}
	}
	return false
}

// keylessWrites: an update or delete is pending on a table without a unique key.
func (t *tableTab) keylessWrites() bool {
	for _, c := range t.cols {
		if c.RowKey() {
			return false
		}
	}
	if t.ws.caps.Document { // documents are keyed by _id / the redis key
		return false
	}
	for _, ch := range t.grid.Changes(t.ref) {
		if ch.Kind != db.Insert {
			return true
		}
	}
	return false
}

// DetailCol is the field the detail pane's cursor is on: the grid's current column.
func (t *tableTab) DetailCol() int { return t.grid.col }

func (t *tableTab) DetailKey(key string) tea.Cmd {
	return detailKey(t.ws, t.grid, key, t.quickLook, t.searchField)
}

// detailKey handles a key while the detail pane has focus: j/k move between fields, Enter edits
// the field in the popover (or quick-looks it when the rows are read-only).
func detailKey(ws *Workspace, g *Grid, key string, look, search func() tea.Cmd) tea.Cmd {
	if detailMove(g, key) {
		return nil
	}
	switch key {
	case "/":
		return search()
	case "enter":
		if !g.Editable || g.cur() == nil || g.cur().State == rowDeleted || g.fixed() != nil {
			return look()
		}
		return editFieldInPopover(ws, g)
	case "p", "m": // PRETTY / MINIFY the JSON field in every selected row
		if !g.Editable {
			return ws.a.fail(fmt.Errorf("read-only: PRETTY / MINIFY stage an edit"))
		}
		if err := g.fixed(); err != nil {
			return ws.a.fail(err)
		}
		n := g.MapColumn(func(v any) (any, bool) { return reformatJSON(v, key == "p") })
		if n == 0 {
			return ws.a.say("nothing to %s: the field is not JSON (or already is)", map[string]string{"p": "pretty-print", "m": "minify"}[key])
		}
		return ws.a.did("%s %d row(s); commit to apply", map[string]string{"p": "pretty-printed", "m": "minified"}[key], n)
	}
	return nil
}

// detailMove moves the grid cursor one field for the detail pane's keys; it reports whether key was one.
func detailMove(g *Grid, key string) bool {
	switch key {
	case "j", "down", "tab":
		g.MoveField(1)
	case "k", "up", "shift+tab":
		g.MoveField(-1)
	case "home", "g":
		g.MoveField(-len(g.Cols))
	case "end", "G":
		g.MoveField(len(g.Cols))
	default:
		return false
	}
	return true
}

// DetailInfo is the line the row detail pane shows for the current column: "type · nullable · default · key".
func (t *tableTab) DetailInfo() string { return detailInfo(t.grid, t.cols) }

func detailInfo(g *Grid, cols []db.Column) string {
	if g.col >= len(g.Cols) {
		return ""
	}
	for _, c := range cols {
		if c.Name == g.Cols[g.col].Name {
			return oneLine(g.Cols[g.col].Name + ": " + columnInfo(c))
		}
	}
	return oneLine(g.Cols[g.col].Name + ": " + g.Cols[g.col].Type)
}

func (t *tableTab) Detail() []string { return rowDetail(t.grid) }

func rowDetail(g *Grid) []string {
	r := g.cur()
	if r == nil {
		return nil
	}
	var out []string
	for i, c := range g.Cols {
		mark := " "
		if r.Dirty[i] {
			mark = "*"
		}
		out = append(out, fmt.Sprintf("%s%s: %s", mark, oneLine(c.Name), detailText(g.shown(r, i))), "")
	}
	return out
}

// ---- view -------------------------------------------------------------------------------

func (t *tableTab) setView(v int) tea.Cmd {
	if act := map[int]string{viewIndex: "show_index", viewJSON: "show_json", viewTree: "show_tree"}[v]; act != "" {
		if no, ok := t.ws.refused(act); ok {
			return no
		}
	}
	t.view = v
	if v >= viewJSON {
		return nil
	}
	if v != viewData && !t.structLoaded {
		return t.loadStructure()
	}
	return nil
}

func (t *tableTab) View(th Theme, W, H int) string {
	body := t.bodyView(th, W, H-1)
	return body + "\n" + t.footer(th, W)
}

func (t *tableTab) bodyView(th Theme, W, H int) string {
	switch {
	case t.err != "" && t.view == viewData: // a failed row load must not hide the structure / DDL views
		msg := append(t.filterView(th, W), "", "  "+th.Err.Bold(true).Render("✗ Could not load "+oneLine(t.ref.Name)))
		for _, l := range wordWrap(t.err, max(10, W-6)) {
			msg = append(msg, "    "+l)
		}
		msg = append(msg, "")
		if len(t.filters.Active()) > 0 {
			msg = append(msg, "    "+th.Dim.Render("A filter is active and may be the cause."),
				"    "+th.chips(t.keyFor("filters"), "edit it", "M-c", "clear all (in the bar)", t.keyFor("reload_tab"), "reload"))
		} else {
			msg = append(msg, "    "+th.chips(t.keyFor("reload_tab"), "reload"))
		}
		return pad(strings.Join(msg, "\n"), W, H)
	case t.loading && len(t.grid.Cols) == 0 && t.view == viewData:
		return pad("\n  "+th.Warn.Render(t.ws.a.spinner())+th.Dim.Render(" loading "+oneLine(t.ref.Name)+"…"), W, H)
	}
	switch t.view {
	case viewJSON:
		return t.jsonView(th, W, H)
	case viewTree:
		if t.tree == nil {
			t.tree = newDocTree(t.docs)
		}
		return t.tree.view(th, W, H)
	}
	if t.view != viewData {
		return t.structView(th, W, H)
	}
	bar := t.filterView(th, W)
	if !t.showFilters && (len(t.applied().Active()) > 0 || t.filtersEdited()) { // hidden bar: the filters still show as pills
		bar = []string{fit(" "+t.filterPills(th)+"   "+th.chips(t.keyFor("filters"), "edit"), W)}
	}
	t.grid.W, t.grid.H = W, max(2, H-len(bar))
	var out string
	if len(t.grid.Cols) > 0 && len(t.grid.Rows) == 0 && !t.loading {
		empty := th.Dim.Render("No rows match the filters") + "   " + th.chips(t.keyFor("filters"), "edit filters")
		if len(t.applied().Active()) == 0 {
			empty = th.Dim.Render("No rows yet")
			if t.grid.Editable {
				empty += "   " + th.chips(t.keyFor("add_row"), "add a row")
			}
		}
		lines := append(strings.Split(t.grid.View(th, true), "\n")[:1], "", "  "+empty)
		out = pad(strings.Join(lines, "\n"), W, t.grid.H)
	} else {
		out = t.grid.View(th, !t.ws.focusSB && !t.fb.focus)
	}
	if len(bar) > 0 {
		out = strings.Join(bar, "\n") + "\n" + out
	}
	return out
}

func pad(s string, W, H int) string {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		lines = append(lines, fit(l, W))
	}
	for len(lines) < H {
		lines = append(lines, strings.Repeat(" ", W))
	}
	return strings.Join(lines, "\n")
}

// keyFor is the key bound to action, as shown in chips ("C-d f"); "" when unbound.
func (t *tableTab) keyFor(action string) string { return t.ws.a.d.Keys.ShownAnywhere(action) }

// boundKey is the key bound to action in ctx (else global), as shown in hints ("C-d s"); "" when unbound,
// so hints follow a [keys] rebinding and drop an action that lost its key (T-P2-06; chips skips "").
func boundKey(km *keymap.Map, ctx, action string) string { return km.Shown(ctx, action) }

// filterPills renders the filters as pills (column bold, operator dim, value plain) joined by
// the dim and/or; disabled filters are struck through. They are the applied filters (the ones the
// rows came from), marked "not applied" when the bar holds other edits.
func (t *tableTab) filterPills(th Theme) string {
	bg := lipgloss.Color(th.pal["header_bg"])
	ap := t.applied()
	join := th.Dim.Render(" and ")
	if ap.Or {
		join = th.Dim.Render(" or ")
	}
	var pills []string
	for _, f := range ap.Filters {
		col := oneLine(f.Column)
		f.Value = oneLine(f.Value) // the filter as it is drawn
		switch f.Column {
		case db.AnyColumn:
			col = "any column"
		case db.RawColumn:
			col, f.Op = "sql", "" // raw SQL has no operator
		}
		if !f.Enabled {
			pills = append(pills, th.on(th.CurRow, th.Dim).Strikethrough(true).Render(" "+strings.TrimSpace(col+" "+f.Op+" "+f.Value)+" "))
			continue
		}
		p := th.Bold.Background(bg).Render(" "+col) + th.on(th.CurRow, th.Dim).Render(" "+f.Op)
		if f.Value != "" {
			p += lipgloss.NewStyle().Background(bg).Render(" " + f.Value)
		}
		pills = append(pills, p+lipgloss.NewStyle().Background(bg).Render(" "))
	}
	s := th.Section.Render("Filters") + "  " + strings.Join(pills, join)
	if t.filtersEdited() {
		s += th.Warn.Render(" · not applied")
	}
	return s
}

func (t *tableTab) footer(th Theme, W int) string {
	var names, keys []string
	active := 0
	for i, id := range t.viewList() {
		names = append(names, viewNames[id])
		keys = append(keys, t.keyFor(viewActions[id]))
		if id == t.view {
			active = i
		}
	}
	draw := func(keys []string, from, to int) string { // the views [from, to), for the pointer too
		t.viewAt = func(x int) string {
			if i := segmentAt(names[from:to], keys, active-from, x); i >= 0 {
				return viewActions[t.viewList()[from+i]]
			}
			return ""
		}
		return th.segmented(names[from:to], keys, active-from)
	}
	left := draw(keys, 0, len(names))
	// short is right without what can be left out, when it has a warning that has to stay
	right, short := "", ""
	if t.ws.applying { // a commit can wait for another session's lock for a long time
		right = th.Warn.Render(t.ws.a.spinner()) + th.Dim.Render(" sending changes")
	} else if t.view == viewData && t.err == "" { // after a failed load the old row range would mislead
		var parts []string
		if t.loading {
			parts = append(parts, th.Warn.Render(t.ws.a.spinner())+th.Dim.Render(" loading"))
		}
		if n := t.grid.PendingRows(); n > 0 {
			parts = append(parts, th.Warn.Render(fmt.Sprintf("● %d pending", n)))
		}
		if t.behind {
			parts = append(parts, th.Warn.Render("rows changed meanwhile")+"  "+th.chips(t.keyFor("reload_tab"), "reload"))
		}
		if len(t.hidden) > 0 {
			parts = append(parts, th.Dim.Render(fmt.Sprintf("%d hidden col(s)", len(t.hidden))))
		}
		total := th.Dim.Render("…")
		if t.noCount {
			total = th.Dim.Render("?  ") + th.chips(t.keyFor("count_exact"), "count")
		}
		if t.counted {
			total = th.Bold.Render(strconv.FormatInt(t.count.N, 10))
			if !t.count.Exact {
				total = th.Dim.Render("≈") + total // an estimate from the planner; C-d # counts exactly
			}
		}
		if t.loadedRows == 0 { // not "rows 0–0 of 0"
			parts = append(parts, th.Dim.Render("No rows")) // the web footer says the same
		} else {
			parts = append(parts, th.Dim.Render("rows ")+th.Bold.Render(fmt.Sprintf("%d–%d", t.offset+1, t.offset+t.loadedRows))+th.Dim.Render(" of ")+total)
		}
		if t.unordered {
			parts = append(parts, th.Warn.Render("no fixed order"))
		}
		if t.pageSort != "" {
			parts = append(parts, th.Warn.Render("only this page sorted"))
		}
		sep := th.Dim.Render(" · ")
		if t.unordered || t.pageSort != "" || t.behind {
			short = strings.Join(parts, sep)
		}
		if d := t.took.Round(time.Millisecond); d > 0 {
			parts = append(parts, th.Dim.Render(d.String()))
		}
		if t.offset > 0 || t.hasNextPage() {
			parts = append(parts, th.chips(t.keyFor("page_settings"), "pages"))
		}
		right = strings.Join(parts, sep)
	}
	if (t.view == viewStructure || t.view == viewIndex) && t.moved != nil && !t.ws.applying {
		what := th.chips(t.keyFor("commit"), "carry over or discard")
		if !t.structPending() { // its edits were taken back meanwhile
			what = th.chips(t.keyFor("reload_tab"), "reload")
		}
		short = th.Warn.Render("table changed meanwhile")
		right = short + "  " + what
	}
	gap := W - width(left) - width(right) - 1
	if gap < 1 { // not enough room for the keys: names only, the frame hint still lists the keys
		left = draw(nil, 0, len(names))
		gap = W - width(left) - width(right) - 1
	}
	if gap < 1 && short != "" {
		if right, gap = short, W-width(left)-width(short)-1; gap < 1 {
			left = draw(nil, active, active+1)
			gap = W - width(left) - width(right) - 1
		}
	}
	if gap < 1 {
		return fit(left+" "+right, W)
	}
	return left + strings.Repeat(" ", gap) + right + " "
}

// Hint is shown in the frame's bottom edge: the keys that matter for the current view.
func (t *tableTab) Hint(th Theme) string {
	km := t.ws.a.d.Keys
	if g := t.hintGrid(); g != nil && g.Editing() {
		return th.chips(cellEditKeys...)
	}
	enter := t.enterDoes()
	switch {
	case t.view == viewData && t.showFilters && t.fb.focus:
		return th.chips("↵", "apply", "Tab", "field", "Space", "pick", "M-n", "add", "Esc", "hide")
	case t.view == viewData && !t.editable(): // nothing to edit or commit (T-P3-14)
		return th.chips(keyIf("↵", enter), enter, "hjkl", "move", boundKey(km, keymap.Grid, "filters"), "filter")
	case t.view == viewData:
		return th.chips(keyIf("↵", enter), enter, "hjkl", "move", boundKey(km, keymap.Grid, "add_row"), "add row", boundKey(km, keymap.Grid, "commit"), "commit", boundKey(km, keymap.Grid, "filters"), "filter")
	case (t.view == viewStructure || t.view == viewIndex) && t.noDesign():
		return th.chips("hjkl", "move", boundKey(km, keymap.Global, "show_data"), "data")
	case t.view == viewStructure || t.view == viewIndex:
		return th.chips(keyIf("↵", enter), enter, boundKey(km, keymap.Structure, "add_row"), "add", "Del", "remove", boundKey(km, keymap.Structure, "commit"), "commit")
	}
	return th.chips(t.viewKeys()...)
}

// cellEditKeys are the key/label pairs of a grid while a cell is typed into.
var cellEditKeys = []string{"↵", "save", "Tab", "next cell", "Esc", "cancel"}

// searchKeys are those of the search field over a list, in which every letter is typed.
var searchKeys = []string{"↵", "to the list", "Esc", "clear"}

var consoleFindKeys = []string{"↵", "find", "Esc", "cancel"}

// keyIf is key while it does something, "" (no hint) otherwise.
func keyIf(key, does string) string {
	if does == "" {
		return ""
	}
	return key
}

// hintGrid is the grid the current view shows; nil for text and while the structure loads.
func (t *tableTab) hintGrid() *Grid {
	switch t.view {
	case viewData:
		return t.grid
	case viewStructure, viewIndex:
		return t.editGrid()
	}
	return nil
}

// editable is whether the rows can be edited. grid.Editable is off during a load; the hints say then what holds after it.
func (t *tableTab) editable() bool {
	if !t.loading || t.noEdits() {
		return t.grid.Editable
	}
	var shown []db.ResultColumn
	for _, c := range t.gridCols() {
		if !t.hidden[c.Name] {
			shown = append(shown, db.ResultColumn{Name: c.Name})
		}
	}
	return t.cols == nil || t.keyVisible(shown)
}

// enterDoes names what Enter does on the cursor cell, "" when it does nothing.
func (t *tableTab) enterDoes() string {
	g := t.hintGrid()
	switch {
	case t.view == viewData && t.loading && g.cur() == nil: // the first rows are on their way
		return enterOn(t.editable())
	case t.view == viewData:
		return g.enterDoes(t.editable())
	case g == nil || g.cur() == nil || g.cur().State == rowDeleted || !g.Editable:
		return ""
	case t.view == viewIndex:
		return map[int]string{icUnique: "toggle", icName: "edit", icCols: "edit", icAlgo: "edit", icCond: "edit"}[g.col]
	}
	return map[int]string{scNull: "toggle", scPK: "toggle", scFK: "foreign key", scName: "edit", scType: "edit", scDefault: "edit", scNum: "column form", scExtra: "column form"}[g.col]
}

// enterDoes names what Enter does on the cursor cell of a grid of rows: a row marked for deletion is only looked at.
func (g *Grid) enterDoes(editable bool) string {
	if g.cur() == nil {
		return ""
	}
	return enterOn(editable && g.cur().State != rowDeleted && g.fixed() == nil)
}

func enterOn(editable bool) string {
	if editable {
		return "edit"
	}
	return "quick look"
}

// viewKeys are the key/label pairs of a view that is only read: DDL, Json and Tree.
func (t *tableTab) viewKeys() []string {
	switch {
	case t.view == viewTree:
		return []string{"↵", "fold", "E/C", "expand/collapse all"}
	case t.view == viewDDL && (t.ref.Kind == db.KindView || t.ref.Kind == db.KindMatView):
		return []string{"j/k", "scroll", "c", "copy", "e", "edit view"}
	}
	return []string{"j/k", "scroll", "c", "copy"}
}

func hexDump(b []byte) string {
	var sb strings.Builder
	for i := 0; i < len(b); i += 16 {
		end := min(i+16, len(b))
		fmt.Fprintf(&sb, "%08x  % x\n", i, b[i:end])
	}
	return sb.String()
}

// prettyValue indents JSON values; anything else is shown as is.
func prettyValue(s string) string {
	t := strings.TrimSpace(s)
	if len(t) < 2 || (t[0] != '{' && t[0] != '[') {
		return s
	}
	if out, ok := indentJSON(t); ok {
		return out
	}
	return s
}

// hasNextPage: the page filled the limit and, when the exact count is known, rows remain after it
// (a table of exactly limit rows has no empty second page).
func (t *tableTab) hasNextPage() bool {
	if t.walked != nil { // the offset of such a page is not counted again when rows before it come or go
		return t.walked.More
	}
	if t.loadedRows < t.limit {
		return false
	}
	return !(t.counted && t.count.Exact && int64(t.offset+t.loadedRows) >= t.count.N)
}
