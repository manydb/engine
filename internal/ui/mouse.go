// mouse.go: Mouse handling: hit testing, clicks, right clicks, dragging column widths.

package ui

import (
	"time"

	tea "charm.land/bubbletea/v2"
)

type mouseState struct {
	lastAt       time.Time
	lastX, lastY int
	opened       bool // the last click opened something, or closed a dialog: a click more at once is not meant for what is there now
	item         any  // where the last click chose an item: a dialog or the connection list; a double click is Enter there
	drag         *colDrag
	pane         *paneDrag
}

// paneDrag is a pane border being dragged: which pane, where the drag started and the pane's size then.
type paneDrag struct {
	key        string // sidebar | detail | console
	x, y, size int
}

type colDrag struct {
	tab *tableTab
	col int
	x   int
}

const doubleClick = 450 * time.Millisecond

func (a *App) mouse(m tea.MouseMsg) tea.Cmd {
	w, mm := a.ws(), m.Mouse()
	ms := &a.term.mouse
	if w == nil || !a.inWS || len(a.overlays) > 0 {
		ms.drag = nil
		if _, ok := m.(tea.MouseClickMsg); !ok {
			return nil
		}
		if len(a.overlays) > 0 {
			return a.clickDialog(mm)
		}
		return a.clickWelcome(mm)
	}
	switch m.(type) {
	case tea.MouseClickMsg:
		a.touched++
		switch mm.Button {
		case tea.MouseLeft:
			double := ms.double(mm)
			if double && ms.opened { // the first click did it; by now another row, or another pane, can be under the pointer
				return nil
			}
			ms.opened = false
			if k, size := w.paneEdge(mm.X, mm.Y); k != "" { // a pane border: drag it to resize, double-click for the default size
				if double {
					delete(a.panes, k)
					a.savePanes()
					return nil
				}
				ms.pane = &paneDrag{key: k, x: mm.X, y: mm.Y, size: size}
				return nil // the press only takes hold of the border
			}
			cmd := w.mouseClick(mm.X, mm.Y, double)
			ms.opened = ms.opened || len(a.overlays) > 0 // one click more must not answer the dialog that just opened
			return cmd
		case tea.MouseRight:
			return w.mouseRight(mm.X, mm.Y)
		}
	case tea.MouseMotionMsg:
		if p := ms.pane; p != nil && mm.Button == tea.MouseLeft {
			n := p.size + mm.X - p.x // the sidebar's right edge follows the pointer
			switch p.key {
			case "detail": // the details' left edge: moving left makes them wider
				n = p.size - (mm.X - p.x)
			case "console": // the console's top edge: moving up makes it taller
				n = p.size - (mm.Y - p.y)
			}
			a.panes[p.key] = max(n, 1) // layoutSized keeps it inside the window
			return nil
		}
		if d := ms.drag; d != nil && mm.Button == tea.MouseLeft {
			if dx := mm.X - d.x; dx != 0 {
				d.tab.grid.Resize(d.col, dx)
				d.x = mm.X
			}
		}
	case tea.MouseReleaseMsg:
		if ms.pane != nil {
			ms.pane = nil
			a.savePanes()
		}
		if d := ms.drag; d != nil {
			ms.drag = nil
			d.tab.saveWidths()
		}
	}
	return nil
}

// paneEdge names the pane border at screen cell (x, y) that a drag resizes, and that pane's size: the sidebar's
// right edge, the row details' left edge (each with the blank column beside it), or the console's top edge.
func (w *Workspace) paneEdge(x, y int) (string, int) {
	W := w.a.w
	sbW, detW, conH, _, mainH := w.layout(W, w.a.bodyH())
	y-- // the top bar
	switch {
	case conH > 0 && y == mainH:
		return "console", conH
	case y < 0 || y >= mainH:
	case sbW > 0 && sbW < W && (x == sbW-1 || x == sbW):
		return "sidebar", sbW
	case detW > 0 && (x == W-detW || x == W-detW-1):
		return "detail", detW
	}
	return "", 0
}

// savePanes keeps the dragged pane sizes for the next start.
func (a *App) savePanes() {
	if a.d.State != nil {
		a.d.State.SetPaneSizes(a.panes)
	}
}

// hit says which pane a screen cell is in and where inside its frame the cell is.
type hit struct {
	pane   string // top | sidebar | main | detail | console | none
	x, y   int    // relative to the pane's frame (0,0 is its top-left corner)
	sx     int    // the screen column
	group  int    // main: the split pane (0 left, 1 right)
	mainW  int
	mainH  int
	conTop int
}

func (w *Workspace) hitTest(x, y int) hit {
	W, H := w.a.w, w.a.bodyH()
	sbW, detW, conH, mainW, mainH := w.layout(W, H)
	y-- // the top bar
	h := hit{pane: "none", sx: x, mainW: mainW, mainH: mainH, conTop: mainH}
	switch {
	case y < 0:
		h.pane = "top"
	case conH > 0 && y >= mainH:
		h.pane, h.x, h.y = "console", x, y-mainH
	case y >= mainH:
	case x < sbW:
		h.pane, h.x, h.y = "sidebar", x, y
	case x == sbW && sbW > 0:
	case x < sbW+boolInt(sbW > 0)+mainW:
		h.pane, h.x, h.y = "main", x-(sbW+boolInt(sbW > 0)), y
		if lw := splitLeftW(mainW); w.panes.split {
			switch { // as splitFrames draws them: left, a blank column, right
			case h.x == lw:
				h.pane = "none"
			case h.x > lw:
				h.group, h.x = 1, h.x-lw-1
			}
		}
	case detW > 0 && x > sbW+boolInt(sbW > 0)+mainW:
		h.pane, h.x, h.y = "detail", x-(sbW+boolInt(sbW > 0)+mainW+1), y
	}
	return h
}

func (w *Workspace) mouseClick(x, y int, double bool) tea.Cmd {
	h := w.hitTest(x, y)
	switch h.pane {
	case "console":
		was := w.focusConsole // an unfocused console shows its last lines; con.top only counts once it had the keys
		w.focusConsole, w.focusSB, w.focusDetail = true, false, false
		ls := w.consoleLines()
		rows := w.consoleRows()
		top := max(0, len(ls)-rows)
		if was {
			top = clamp(w.con.top, 0, max(0, len(ls)-rows))
		} else {
			w.con.top = top
		}
		if i := top + h.y - 1; h.y >= 1 && i < len(ls) {
			w.con.sel = i
		}
	case "sidebar":
		w.focusSB, w.focusConsole, w.focusDetail = true, false, false
		if h.y == 0 { // Objects, Queries and History on the frame's top edge
			sbW, _, _, _, _ := w.layout(w.a.w, w.a.bodyH())
			if i := w.sb.tabAt(h.x-3, sbW-6); i >= 0 && i != w.sb.tab {
				return w.sb.switchTab(i)
			}
			return nil
		}
		rows := w.sb.rows()
		i := w.sb.top + (h.y - 1 - 2) // frame border, then the two header lines of the sidebar
		if i < 0 || i >= len(rows) {
			return nil
		}
		if i == w.sb.sel { // a second click on the selected item opens it
			w.a.term.mouse.opened = !w.sb.searching // while a search is typed, Enter only ends the typing
			return w.a.key(tea.KeyPressMsg{Code: tea.KeyEnter})
		}
		w.sb.sel = i
	case "detail":
		if w.canDetail() {
			w.focusDetail, w.focusSB, w.focusConsole = true, false, false
			return w.clickDetail(h.y-1, double)
		}
	case "main":
		w.focusConsole = false
		w.focusGroup(h.group)
		if h.y == 0 { // the tab bar sits on the frame's top edge
			if i := w.tabAt(h.x, h.group); i >= 0 {
				w.selectTab(i)
			}
			return nil
		}
		return w.clickTab(h, double)
	}
	return nil
}

// focusGroup gives a split pane the focus; without a split it does nothing.
func (w *Workspace) focusGroup(g int) {
	if w.panes.split && g != w.panes.pane {
		w.cyclePane()
		w.focusDetail = false
	}
}

func (w *Workspace) mouseRight(x, y int) tea.Cmd {
	h := w.hitTest(x, y)
	switch h.pane {
	case "sidebar":
		w.focusSB, w.focusConsole, w.focusDetail = true, false, false
		if i := w.sb.top + (h.y - 1 - 2); i >= 0 && i < len(w.sb.rows()) {
			w.sb.sel = i
			return w.sb.menu()
		}
	case "console":
		return w.consoleMenu()
	case "main":
		w.focusGroup(h.group)
		if h.y == 0 {
			if i := w.tabAt(h.x, h.group); i >= 0 {
				return w.tabMenu(i)
			}
			return nil
		}
		if t, ok := w.tab().(*tableTab); ok && t.view == viewData {
			gy := h.y - 1 - t.barLines()
			switch {
			case gy == 0:
				if col, edge := t.grid.HeaderAt(h.x - 2); col >= 0 && !edge {
					t.grid.FinishEdit(true)
					t.grid.col = col
					w.focusSB = false
					return w.a.run("column_menu")
				}
			case gy < 0 && t.showFilters: // the filter bar
				return t.filterBarMenu()
			case gy > 0:
				if row, col, ok := t.grid.CellAt(h.x-2, gy); ok {
					t.grid.FinishEdit(true)
					t.grid.row, t.grid.col = row, col
					t.grid.scroll()
					return t.gridMenu()
				}
			}
		}
		if t, ok := w.tab().(*tableTab); ok && (t.view == viewStructure || t.view == viewIndex) && h.y-1 < h.mainH-3 {
			if _, _, _, ok := t.structAt(h.x-2, h.y-1); ok {
				t.clickView(h.x-2, h.y-1, false) // the menu acts on the row under the pointer
				w.focusSB, w.focusDetail, w.focusConsole = false, false, false
				return t.structMenu()
			}
		}
		if t, ok := w.tab().(*builderTab); ok && t.resY > 0 && h.y-1 > t.resY {
			t.click(h.x-2, h.y-1, false)
			return t.resultMenu()
		}
		if t, ok := w.tab().(*queryTab); ok {
			if edH, resH := t.layout(h.mainH - 2); resH > 0 && h.y-1 > edH {
				t.clickResults(h.x-2, h.y-1-edH-1, false) // the menu acts on the cell under the pointer
				return t.resultMenu()
			}
		}
	}
	return nil
}

// consoleRows is the number of statement lines the console frame shows.
func (w *Workspace) consoleRows() int {
	_, _, conH, _, _ := w.layout(w.a.w, w.a.bodyH())
	return max(1, conH-2-boolInt(w.con.searching))
}

// tabAt maps x (relative to the frame's left edge) on group g's tab bar to an index into w.tabs, -1 for none.
func (w *Workspace) tabAt(x, g int) int {
	pos := 3 // "╭─" and the space before the title
	_, _, _, W, _ := w.layout(w.a.w, w.a.bodyH())
	active := w.cur
	if w.panes.split {
		if lw := splitLeftW(W); g == 0 {
			W = lw
		} else {
			W -= lw + 1
		}
		if g != w.panes.pane {
			active = w.indexByID(w.panes.otherID)
		}
	}
	if active >= 0 && active < len(w.tabs) {
		if b, ok := w.tabs[active].(interface{ Busy() bool }); ok && b.Busy() { // paneFrame's " ⠋ loading…"
			W -= 11
		}
	}
	labels, before, _ := w.shownTabs(g, active, W-6)
	pos += 2 * boolInt(before)
	for _, l := range labels {
		if x >= pos && x < pos+width(l.text) {
			return l.idx
		}
		pos += width(l.text) + 1
	}
	return -1
}

// clickTab handles a click inside the active tab's body (h.x, h.y are relative to the main frame).
func (w *Workspace) clickTab(h hit, double bool) tea.Cmd {
	bx, by := h.x-2, h.y-1 // frame border and padding
	switch t := w.tab().(type) {
	case *tableTab:
		w.focusSB, w.focusDetail = false, false
		if by == h.mainH-3 { // the footer, the last line inside the frame: the names of the views
			if act := t.viewAt; act != nil && act(bx) != "" {
				return w.a.run(act(bx))
			}
			return nil
		}
		if t.view != viewData {
			return t.clickView(bx, by, double)
		}
		gy := by - t.barLines()
		if bx < 0 {
			return nil
		}
		if gy < 0 {
			return t.clickFilter(bx, by, double)
		}
		t.fb.focus = false // the bar stays open, the keys go to the rows
		g := t.grid
		head, edge := g.HeaderAt(bx) // before the editor closes: its column is wider until then
		row, col, ok := g.CellAt(bx, gy)
		g.FinishEdit(true) // the open cell editor belongs to the old cursor cell
		if gy == 0 {       // the header: grab a column's edge to resize it, click a name to sort by it
			col := head
			switch {
			case col < 0:
			case edge:
				w.a.term.mouse.drag = &colDrag{tab: t, col: col, x: h.sx}
			default:
				g.col = col
				name := g.Cols[col].Name
				return t.guard(func() tea.Cmd { return t.sortBy(name) })
			}
			return nil
		}
		if !ok {
			return nil
		}
		g.row, g.col, g.selecting = row, col, false
		g.scroll()
		if double {
			return w.a.key(tea.KeyPressMsg{Code: tea.KeyEnter})
		}
	case *builderTab:
		w.focusSB, w.focusDetail = false, false
		return t.click(bx, by, double)
	case *queryTab:
		edH, resH := t.layout(h.mainH - 2)
		switch {
		case by < edH:
			w.focusSB, w.focusDetail = false, false
			t.clickEditor(bx, by, edH)
		case resH > 0 && by > edH:
			w.focusSB, w.focusDetail = false, false
			t.focusResults = len(t.res) > 0
			return t.clickResults(bx, by-edH-1, double)
		}
	default: // the assistant has one place to type
		w.focusSB, w.focusDetail = false, false
	}
	return nil
}

// clickDetail puts the cursor of the row details on the field drawn at line y; a double click is Enter.
func (w *Workspace) clickDetail(y int, double bool) tea.Cmd {
	g := w.detailGrid()
	if g == nil {
		return nil
	}
	g.FinishEdit(true) // the open cell editor belongs to the old cursor cell
	if y < 0 || y >= len(w.detailField) || w.detailField[y] < 0 {
		return nil
	}
	g.MoveField(w.detailField[y] - g.col)
	if double {
		return w.a.key(tea.KeyPressMsg{Code: tea.KeyEnter})
	}
	return nil
}

// detailGrid is the grid whose row the details show, nil for none.
func (w *Workspace) detailGrid() *Grid {
	if t, ok := w.tab().(*tableTab); ok {
		return t.grid
	}
	if q := queryOf(w.tab()); q != nil {
		return q.detailGrid()
	}
	return nil
}

// wheelTo lends the keyboard to the pane under the pointer for one turn of the wheel; back returns it to where it was.
// ok is false where the wheel does nothing: the console shows its last lines until it has the keys, sideways in the
// sidebar would open what is highlighted, and the row details stay on a field that is being edited in the grid.
func (a *App) wheelTo(x, y int, sideways bool) (back func(), ok bool) {
	w := a.ws()
	if w == nil || !a.inWS || len(a.overlays) > 0 {
		return func() {}, true
	}
	h := w.hitTest(x, y)
	sb, detail, console, group := w.focusSB, w.focusDetail, w.focusConsole, w.panes.pane
	undo := func() {}
	back = func() {
		undo()
		w.focusGroup(group)
		w.focusSB, w.focusDetail, w.focusConsole = sb, detail, console
	}
	switch h.pane {
	case "console":
		return back, w.consoleFocused()
	case "sidebar":
		w.focusSB, w.focusDetail, w.focusConsole = true, false, false
		return back, !sideways
	case "detail":
		if g := w.detailGrid(); g != nil && g.Editing() { // what is being typed belongs to the field it was typed in
			return back, false
		}
		if q := queryOf(w.tab()); q != nil { // canDetail moves it
			was := q.focusResults
			undo = func() { q.focusResults = was }
		}
		if w.canDetail() {
			w.focusDetail, w.focusSB, w.focusConsole = true, false, false
		}
	case "main":
		w.focusGroup(h.group)
		if w.tab() == nil || w.panes.split && w.panes.pane != h.group {
			break
		}
		w.focusSB, w.focusDetail, w.focusConsole = false, false, false
		by := h.y - 1
		if t, ok := w.tab().(*tableTab); ok && t.view == viewData && t.fb.focus && by >= t.barLines() {
			t.fb.focus = false
			undo = func() { t.fb.focus = true }
		}
		if q := queryOf(w.tab()); q != nil && len(q.res) > 0 {
			was := q.focusResults
			undo = func() { q.focusResults = was }
			if t, ok := w.tab().(*builderTab); ok {
				q.focusResults = t.resY > 0 && by >= t.resY
			} else if edH, resH := q.layout(h.mainH - 2); resH > 0 {
				q.focusResults = by > edH
			}
		}
	}
	return back, true
}

// clickResults handles a click at (x, y) of the results pane, whose first line is the result tabs: a tab is shown,
// a cell gets the cursor (a double click is Enter on it), a column name is sorted by.
func (t *queryTab) clickResults(x, y int, double bool) tea.Cmd {
	if len(t.res) == 0 || x < 0 {
		return nil
	}
	if y == 0 {
		ws := t.resWidths()
		from, to := tabWindow(ws, t.rc, t.resBarW)
		pos := 2 * boolInt(from > 0)
		for i := from; i < to; i++ {
			if x >= pos && x < pos+ws[i] {
				t.rc = i
				break
			}
			pos += ws[i] + 1
		}
		return nil
	}
	rv := t.curResult()
	if rv == nil || rv.isErr || rv.msgView || rv.chart || !rv.hasRows || rv.grid == nil {
		return nil
	}
	g := rv.grid
	if y == 1 { // the header: ascending, descending, then the loaded order again
		if col, edge := g.HeaderAt(x); col >= 0 && !edge {
			g.FinishEdit(true)
			g.col = col
			dir, name := 1, g.Cols[col].Name
			if g.SortCol == name {
				dir = map[bool]int{false: -1, true: 0}[g.SortDesc]
			}
			g.SortLocal(name, dir)
		}
		return nil
	}
	row, col, ok := g.CellAt(x, y-1)
	if !ok {
		return nil
	}
	g.FinishEdit(true) // a value being typed belongs to the cell it was typed in
	g.row, g.col, g.selecting = row, col, false
	g.scroll()
	if double {
		return t.ws.a.key(tea.KeyPressMsg{Code: tea.KeyEnter})
	}
	return nil
}

// clickEditor puts the cursor of the editor under (x, y); with a split editor the click also picks the pane.
func (t *queryTab) clickEditor(x, y, edH int) {
	t.focusResults = false
	if t.other == nil || edH < 5 {
		t.ed.ClickAt(x, y)
		return
	}
	hTop := (edH - 1) / 2
	if y == hTop { // the rule between the panes
		return
	}
	lower := y > hTop
	if lower != t.focusBottom {
		t.swapPane()
	}
	if lower {
		y -= hTop + 1
	}
	t.ed.ClickAt(x, y)
}

// barLines is the height of the filter bar (or pills) above the grid.
func (t *tableTab) barLines() int {
	n := len(t.filterView(t.ws.a.th, t.grid.W))
	if !t.showFilters && len(t.filters.Active()) > 0 {
		n = 1
	}
	return n
}

// saveWidths remembers the column widths of this table (State.TableState.ColWidths).
func (t *tableTab) saveWidths() {
	ts := t.ws.a.d.State.Table(t.stateKey())
	ts.ColWidths = map[string]int{}
	for _, c := range t.grid.Cols {
		if c.Sized {
			ts.ColWidths[c.Name] = c.Width
		}
	}
	t.ws.a.d.State.SetTable(t.stateKey(), ts)
}

// restoreWidths applies the saved widths to the columns that just arrived. An earlier version saved the width of every
// column with the one that was dragged: one that is just what the column has by itself was not chosen.
func (t *tableTab) restoreWidths() {
	for i := range t.grid.Cols {
		if c := t.grid.Cols[i]; c.PK && t.ws.a.d.State.Table(t.stateKey()).ColWidths[c.Name] == c.Width-1 {
			continue // that version gave a key no room for its ⚷
		}
		if w := clamp(t.ws.a.d.State.Table(t.stateKey()).ColWidths[t.grid.Cols[i].Name], 0, 120); w > 0 && w != t.grid.Cols[i].Width {
			t.grid.Cols[i].Width, t.grid.Cols[i].Sized = max(w, 4), true
		}
	}
}
