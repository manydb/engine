package ui

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/export"
)

type rowState int

const (
	rowClean rowState = iota
	rowNew
	rowDeleted
)

type gridCol struct {
	Name     string
	Type     string
	PK       bool
	Shared   bool // PK is a key several rows can share (ClickHouse): rows are matched on every value instead
	Place    bool // PK is the place of the row, see db.PlaceKey
	Filled   bool // the server gives a new row its value (db.ServerFills)
	Computed bool // the server refuses a value for it (db.Column.Generated)
	Width    int
	Sized    bool // the user chose Width, so new rows do not change it
}

// A loaded row costs no copy until it is edited: Cur is the same slice as Orig and Dirty is nil until own gives the row its
// own. Write only to a row that own returned.
type gridRow struct {
	Orig  []any       // values as loaded; nil for new rows
	Src   []any       // a new row that is a copy: the values of the loaded row behind it, which say what an edited cell held
	Cur   []any       // values with pending edits applied
	Held  map[int]any // cells that a paste gave a value which does not read as what it is, such as the text \x00ff in a BLOB column: that value, until another one is typed
	Dirty map[int]bool
	State rowState
	Rest  []db.KeyVal // a new row that is a copy: its values in the columns the grid does not show
	Doc   string      // the row's document (db.Result.Docs): a NULL cell whose field it does not hold is a missing field
	Meta  any         // owner-specific data that travels with the row (structure grid keeps the original column name)
}

type gridSnapshot struct {
	rows     []*gridRow
	extra    any
	row, col int
}

// Grid is the data grid: browse, edit with pending changes, undo/redo, selection, copy.
type Grid struct {
	Cols     []gridCol
	Rows     []*gridRow
	Editable bool
	NewRow   func() []any // template for AddRow; nil = every cell DEFAULT
	Dialect  string       // the connection's SQL dialect, for "Copy as INSERT" quoting ("" = postgres)
	W, H     int

	row, col             int
	anchorRow, anchorCol int
	selecting            bool
	top, left            int
	edit                 *lineEdit
	editStart            string // text the cell editor opened with
	undo, redo           []gridSnapshot
	extra                any // edits of the owner that belong to no single row, for undo: replaced, never changed in place
	SortCol              string
	SortDesc             bool
	Sorts                []db.Sort // server-side sort keys: with more than one the header numbers them (▲1 ▼2)
	RowOffset            int       // first row number shown in the gutter (paging)
	NoStripes            bool      // table.alternating_rows = false
	DecodeSpatial        bool      // table.decode_spatial: a geometry shows as WKT
	wktCache             map[wktKey]wktEntry
	land                 []spot // see AllSaved
	landRow              int
	unsorted             []*gridRow // loaded order, kept while SortLocal has the rows sorted
	untouched            bool       // no edit since the rows were loaded or discarded (every edit starts with snapshot): nothing is pending
}

// SetData replaces the contents with a fresh result (drops pending edits and undo history).
func (g *Grid) SetData(cols []gridCol, rows [][]any) {
	old := map[string]gridCol{}
	for _, c := range g.Cols {
		old[c.Name] = c
	}
	g.Cols = cols
	g.Rows = make([]*gridRow, len(rows))
	for i, r := range rows {
		g.Rows[i] = &gridRow{Orig: r, Cur: r}
	}
	for i := range g.Cols {
		// A column only grows on its own: another page or sort order can hold longer values than the first rows.
		if o := old[g.Cols[i].Name]; o.Sized {
			g.Cols[i].Width, g.Cols[i].Sized = o.Width, true
		} else {
			g.Cols[i].Width = max(o.Width, autoWidth(g.Cols[i], rows, i))
		}
	}
	// Keep the cursor when the same columns come back (reload after commit/sort); otherwise start over.
	if !sameNames(old, g.Cols) {
		g.col, g.left = 0, 0
	}
	g.col = clamp(g.col, 0, len(g.Cols)-1)
	g.row = clamp(g.row, 0, len(g.Rows)-1)
	g.top = clamp(g.top, 0, g.row)
	g.edit, g.selecting = nil, false
	g.undo, g.redo = nil, nil
	g.wktCache, g.unsorted, g.SortCol, g.SortDesc, g.Sorts = nil, nil, "", false, nil
	g.untouched = true
}

// SetDocs gives the rows SetData put in their documents.
func (g *Grid) SetDocs(docs []string) {
	if len(docs) == len(g.Rows) {
		for i, d := range docs {
			g.Rows[i].Doc = d
		}
	}
}

// Append adds the next page of the same result below the loaded rows. Pending edits, marks, the undo history, the
// cursor and a column sort stay.
func (g *Grid) Append(rows [][]any, docs ...string) {
	add := make([]*gridRow, len(rows))
	for i, r := range rows {
		add[i] = &gridRow{Orig: r, Cur: r}
		if len(docs) == len(rows) {
			add[i].Doc = docs[i]
		}
	}
	g.Rows = append(g.Rows, add...)
	for i := range g.Cols {
		if c := &g.Cols[i]; !c.Sized {
			c.Width = max(c.Width, autoWidth(*c, rows, i))
		}
	}
	for _, h := range [][]gridSnapshot{g.undo, g.redo} { // an undo step takes back an edit, not the loaded rows
		for i := range h {
			h[i].rows = append(h[i].rows, add...)
		}
	}
	if g.unsorted != nil {
		g.unsorted = append(g.unsorted, add...)
		dir := 1
		if g.SortDesc {
			dir = -1
		}
		g.SortLocal(g.SortCol, dir)
	}
}

func sameNames(old map[string]gridCol, cols []gridCol) bool {
	if len(old) != len(cols) {
		return false
	}
	for _, c := range cols {
		if _, ok := old[c.Name]; !ok {
			return false
		}
	}
	return true
}

// ToTop moves the cursor and scroll to the first row (a new query, not a reload).
func (g *Grid) ToTop() { g.row, g.top, g.selecting = 0, 0, false }

// maxAutoWidth is how wide a column gets by itself.
const maxAutoWidth = 40

// headWidth is the room the header of c takes: its name, the ⚷ of a key and the sort mark, or the place for one.
func headWidth(c gridCol, mark string) int {
	w := width(oneLine(c.Name)) + max(2, 1+width(mark))
	if c.PK {
		w++
	}
	return min(w, maxAutoWidth)
}

// sortMark is the arrow in the header of a sorted column, with its place when several are sorted: ▲1 ▼2.
func (g *Grid) sortMark(name string) string {
	arrow := map[bool]string{false: "▲", true: "▼"}
	if len(g.Sorts) > 1 {
		for k, s := range g.Sorts {
			if s.Column == name {
				return arrow[s.Desc] + strconv.Itoa(k+1)
			}
		}
	}
	if g.SortCol == name {
		return arrow[g.SortDesc]
	}
	return ""
}

// fitHeaders widens the columns whose header needs more room since the rows were set: the key or the sort was not known then.
func (g *Grid) fitHeaders() {
	for i := range g.Cols {
		if c := &g.Cols[i]; !c.Sized {
			c.Width = max(c.Width, headWidth(*c, g.sortMark(c.Name)))
		}
	}
}

func autoWidth(c gridCol, rows [][]any, i int) int {
	w := headWidth(c, "")
	for r := 0; r < len(rows) && r < 1000; r++ { // shortcut: the first 1000 rows size a column; a longer value further down is clipped
		if i < len(rows[r]) {
			w = max(w, min(width(cellText(rows[r][i])), maxAutoWidth))
		}
	}
	return max(w, 4)
}

func (g *Grid) cur() *gridRow {
	if g.row < 0 || g.row >= len(g.Rows) {
		return nil
	}
	return g.Rows[g.row]
}

func (g *Grid) Editing() bool { return g.edit != nil }

// ---- navigation -----------------------------------------------------------------------

func (g *Grid) Move(dr, dc int, extend bool) {
	g.setSelecting(extend)
	g.row = clamp(g.row+dr, 0, len(g.Rows)-1)
	g.col = clamp(g.col+dc, 0, len(g.Cols)-1)
	g.scroll()
}

func (g *Grid) GoRow(r int, extend bool) {
	g.setSelecting(extend)
	g.row = clamp(r, 0, len(g.Rows)-1)
	g.scroll()
}

func (g *Grid) GoCol(c int, extend bool) {
	g.setSelecting(extend)
	g.col = clamp(c, 0, len(g.Cols)-1)
	g.scroll()
}

func (g *Grid) Page(dir int, extend bool) { g.Move(dir*max(1, g.bodyH()-1), 0, extend) }

func (g *Grid) setSelecting(extend bool) {
	if extend && !g.selecting {
		g.anchorRow, g.anchorCol, g.selecting = g.row, g.col, true
	}
	if !extend {
		g.selecting = false
	}
}

func (g *Grid) ClearSelection() { g.selecting = false }

func (g *Grid) bodyH() int { return max(1, g.H-1) } // minus header

func (g *Grid) gutterW() int { return max(3, len(fmt.Sprint(g.RowOffset+len(g.Rows)))) + 1 }

func (g *Grid) scroll() {
	b := g.bodyH()
	if g.row < g.top {
		g.top = g.row
	}
	if g.row >= g.top+b {
		g.top = g.row - b + 1
	}
	g.scrollCol()
}

// scrollCol brings the cursor column into view.
func (g *Grid) scrollCol() {
	if g.col < g.left {
		g.left = g.col
	}
	for g.left < g.col && !g.colFits(g.col) {
		g.left++
	}
}

// grow widens the columns for the pending values of rows, as a page with longer values does; a width the user chose stays.
func (g *Grid) grow(rows ...*gridRow) {
	for _, r := range rows {
		for i := range r.Dirty {
			g.growTo(i, r.Cur[i])
		}
		if r.State == rowNew { // the DEFAULTs are not marked, and are to be read too
			for i, v := range r.Cur {
				g.growTo(i, v)
			}
		}
	}
}

func (g *Grid) growTo(i int, v any) {
	if c := &g.Cols[i]; !c.Sized && c.Width < maxAutoWidth {
		c.Width = max(c.Width, min(width(cellText(v)), maxAutoWidth))
	}
}

// colW is the width column i is drawn with. The one under the cell editor has room for what is typed.
func (g *Grid) colW(i int) int {
	w := g.Cols[i].Width
	if g.edit == nil || i != g.col {
		return w
	}
	text := g.edit.r
	if len(text) > maxAutoWidth {
		text = text[:maxAutoWidth]
	}
	return max(w, 16, min(width(string(drawn(text)))+2, maxAutoWidth)) // 2: lineEdit.View keeps a cell free beside the cursor
}

// colFits reports whether column c is fully visible when scrolled to g.left.
func (g *Grid) colFits(c int) bool {
	used := g.gutterW()
	for i := g.left; i < len(g.Cols); i++ {
		used += g.colW(i) + 1
		if i == c {
			return used <= g.W
		}
	}
	return false
}

// selection returns the inclusive rectangle (cursor alone when not selecting).
func (g *Grid) selection() (r0, c0, r1, c1 int) {
	if !g.selecting {
		return g.row, g.col, g.row, g.col
	}
	return min(g.anchorRow, g.row), min(g.anchorCol, g.col), max(g.anchorRow, g.row), max(g.anchorCol, g.col)
}

func (g *Grid) inSelection(r, c int) bool {
	if !g.selecting {
		return false
	}
	r0, c0, r1, c1 := g.selection()
	return r >= r0 && r <= r1 && c >= c0 && c <= c1
}

// ---- editing --------------------------------------------------------------------------

// snapshot records the row pointers only; a row is cloned (own) before it is mutated, so the
// snapshot keeps the old row and an undo step costs one pointer per row, not a copy of every cell.
func (g *Grid) snapshot() {
	g.untouched = false
	s := gridSnapshot{extra: g.extra, row: g.row, col: g.col, rows: append([]*gridRow(nil), g.Rows...)}
	g.undo = append(g.undo, s)
	depth := 50
	if len(g.Rows) > 20000 { // huge results: keep the undo stack small
		depth = 5
	}
	if len(g.undo) > depth {
		g.undo = g.undo[len(g.undo)-depth:]
	}
	g.redo = nil
}

// own returns row i, cloned first so the snapshot that still points at the old struct is untouched, and so are the
// loaded values, which a row nobody edited shares with its result.
func (g *Grid) own(i int) *gridRow {
	r := g.Rows[i]
	c := *r
	c.Cur = append([]any(nil), r.Cur...)
	c.Dirty = make(map[int]bool, len(r.Dirty))
	for k, v := range r.Dirty {
		c.Dirty[k] = v
	}
	c.Held = maps.Clone(r.Held)
	g.Rows[i] = &c
	return &c
}

// put stages v in cell c. The text that a held value shows is no other value.
func (r *gridRow) put(c int, v any) {
	if _, ok := r.Held[c]; ok {
		if sameValue(v, r.Cur[c]) {
			return
		}
		delete(r.Held, c)
	}
	r.Cur[c] = v
	if r.State == rowNew || !sameValue(v, r.Orig[c]) {
		r.Dirty[c] = true
	} else {
		delete(r.Dirty, c)
	}
}

// hold stages v in cell c as the value that is stored, whatever it reads like.
func (r *gridRow) hold(c int, v any) {
	if r.Held == nil {
		r.Held = map[int]any{}
	}
	r.Cur[c], r.Held[c], r.Dirty[c] = v, v, true
}

func (g *Grid) restore(s gridSnapshot) {
	g.Rows, g.extra, g.row, g.col = s.rows, s.extra, s.row, s.col
	g.row = clamp(g.row, 0, len(g.Rows)-1)
	g.selecting, g.edit = false, nil // the old anchor may point past the restored rows
	g.scroll()
}

func (g *Grid) Undo() bool {
	if len(g.undo) == 0 {
		return false
	}
	cur := g.undo[len(g.undo)-1]
	g.undo = g.undo[:len(g.undo)-1]
	g.snapshotTo(&g.redo)
	g.restore(cur)
	return true
}

func (g *Grid) Redo() bool {
	if len(g.redo) == 0 {
		return false
	}
	nxt := g.redo[len(g.redo)-1]
	g.redo = g.redo[:len(g.redo)-1]
	g.snapshotTo(&g.undo)
	g.restore(nxt)
	return true
}

func (g *Grid) snapshotTo(dst *[]gridSnapshot) {
	keepUndo, keepRedo := g.undo, g.redo
	g.snapshot()
	s := g.undo[len(g.undo)-1]
	g.undo, g.redo = keepUndo, keepRedo
	*dst = append(*dst, s)
}

// sameValue compares for dirty tracking: NULL-ness and text.
func sameValue(a, b any) bool {
	if isSpecial(a) || isSpecial(b) {
		return fmt.Sprintf("%T:%v", a, a) == fmt.Sprintf("%T:%v", b, b) || (db.IsNull(a) && db.IsNull(b))
	}
	return db.FormatValue(a) == db.FormatValue(b)
}

// notText: v is a text that is not UTF-8. It is shown and edited as \x and hex digits, as binary data is (db.Unicode).
func notText(v any) bool {
	s, ok := v.(string)
	return ok && !utf8.ValidString(s)
}

// typedOver is v as it is stored in the place of old: where that is a text that is not UTF-8, \x and hex digits are the bytes of a text. Digits
// that are none stay for BadCell.
func typedOver(old, v any) any {
	if notText(old) {
		if b, err := db.EditedValue(v, old, "", ""); err == nil {
			return b
		}
	}
	return v
}

// fixed says why the cursor cell takes no value although the rows can be edited, nil when it takes one.
func (g *Grid) fixed() error {
	if g.col < len(g.Cols) && g.Cols[g.col].Computed {
		return fmt.Errorf("%s is a generated column: the server computes its value", g.Cols[g.col].Name)
	}
	return nil
}

// beside is the cell that Tab goes to from the cursor (dir 1) or shift+tab (-1), wrapping to the neighbouring row at the ends;
// generated columns are passed over. ok is false at the end of the rows.
func (g *Grid) beside(dir int) (r, c int, ok bool) {
	r, c = g.row, g.col
	for range g.Cols {
		switch c += dir; {
		case c >= len(g.Cols):
			c, r = 0, r+1
		case c < 0:
			c, r = len(g.Cols)-1, r-1
		}
		if !g.Cols[c].Computed {
			break
		}
	}
	return r, c, r >= 0 && r < len(g.Rows)
}

// SetCell writes v into the cursor cell (pending until commit). Returns false when not editable.
func (g *Grid) SetCell(v any) bool {
	r := g.cur()
	if r == nil || !g.Editable || r.State == rowDeleted || g.col >= len(g.Cols) || g.Cols[g.col].Computed {
		return false
	}
	g.snapshot()
	r = g.own(g.row)
	r.put(g.col, typedOver(r.Cur[g.col], v))
	g.grow(r)
	return true
}

// MapColumn stages fn's result in the cursor column of every selected row (just the cursor row when nothing
// is selected): one pending change per row, one undo step. fn returns false to leave a row alone.
// Returns how many rows changed.
func (g *Grid) MapColumn(fn func(old any) (any, bool)) int {
	if !g.Editable || g.col >= len(g.Cols) || g.Cols[g.col].Computed {
		return 0
	}
	type hit struct {
		r int
		v any
	}
	var hits []hit
	for _, i := range g.selectedRows() {
		if r := g.Rows[i]; r.State != rowDeleted {
			if v, ok := fn(r.Cur[g.col]); ok {
				hits = append(hits, hit{i, typedOver(r.Cur[g.col], v)})
			}
		}
	}
	if len(hits) == 0 {
		return 0
	}
	g.snapshot()
	for _, h := range hits {
		r := g.own(h.r)
		r.put(g.col, h.v)
		g.grow(r)
	}
	return len(hits)
}

// SetColumn is MapColumn with one value for every selected row that does not already hold it (row detail multi-row edit).
func (g *Grid) SetColumn(v any) int {
	return g.MapColumn(func(old any) (any, bool) { return v, !sameValue(v, old) })
}

// setSelected stages v in the cursor column of every selected row (Set Value) and returns how many took it.
func (g *Grid) setSelected(v any) int {
	return g.MapColumn(func(any) (any, bool) { return v, true })
}

// settable counts the selected rows that take a value: not the ones marked for deletion.
func (g *Grid) settable() (n int) {
	for _, r := range g.selectedRowPtrs() {
		if r.State != rowDeleted {
			n++
		}
	}
	return n
}

// MoveField moves the cursor column without touching the row selection (the row detail pane walks fields
// while the rows it edits stay selected).
func (g *Grid) MoveField(dc int) {
	g.col = clamp(g.col+dc, 0, len(g.Cols)-1)
	g.scroll()
}

func (g *Grid) StartEdit() bool {
	r := g.cur()
	if r == nil || !g.Editable || r.State == rowDeleted || g.col >= len(r.Cur) || g.fixed() != nil {
		return false
	}
	text := ""
	if v := r.Cur[g.col]; !isSpecial(v) {
		text = db.FormatValue(g.shown(r, g.col))
	}
	e := newLine(text)
	e.Lines = true
	g.edit, g.editStart = &e, text
	return true
}

func (g *Grid) FinishEdit(save bool) {
	if g.edit == nil {
		return
	}
	text := g.edit.Value()
	g.edit = nil
	r := g.cur()
	// Unchanged text is not an edit: opening and closing the editor on a NULL or DEFAULT cell
	// must not turn it into an empty string (use Set Value > EMPTY for that).
	if !save || r == nil || g.col >= len(r.Cur) || text == g.editStart {
		return
	}
	g.SetCell(text)
}

// AddRow adds a new row behind the cursor's.
func (g *Grid) AddRow() bool { return g.addRowAt(g.row + 1) }

func (g *Grid) addRowAt(at int) bool {
	if !g.Editable {
		return false
	}
	g.snapshot()
	cur := make([]any, len(g.Cols))
	dirty := map[int]bool{}
	if g.NewRow != nil {
		cur = g.NewRow()
		for i := range cur {
			dirty[i] = true
		}
	} else {
		for i := range cur {
			cur[i] = db.Default
		}
	}
	at = min(at, len(g.Rows))
	g.Rows = append(g.Rows[:at], append([]*gridRow{{Cur: cur, Dirty: dirty, State: rowNew}}, g.Rows[at:]...)...)
	g.grow(g.Rows[at])
	g.row, g.selecting = at, false
	g.scroll()
	return true
}

func (g *Grid) selectedRows() []int {
	r0, _, r1, _ := g.selection()
	var out []int
	for i := r0; i <= r1 && i < len(g.Rows); i++ {
		out = append(out, i)
	}
	return out
}

func (g *Grid) selectedRowPtrs() []*gridRow {
	var out []*gridRow
	for _, i := range g.selectedRows() {
		out = append(out, g.Rows[i])
	}
	return out
}

// DuplicateRows adds a copy of the selected rows. What the server fills by itself is left to it; any other key is copied,
// so a commit fails until the user has changed it.
func (g *Grid) DuplicateRows() bool { return g.duplicate(g.selectedRows(), nil) }

// wholeRow is what the grid does not show of a loaded row: its values in the hidden columns, and its document with all fields.
type wholeRow struct {
	rest []db.KeyVal
	doc  string
}

// duplicate adds a copy of the rows idx behind the last one; whole has the hidden part of the loaded ones among them.
func (g *Grid) duplicate(idx []int, whole map[int]wholeRow) bool {
	if !g.Editable || len(g.Rows) == 0 || len(idx) == 0 {
		return false
	}
	g.snapshot()
	var dup []*gridRow
	for _, i := range idx {
		src := g.Rows[i]
		d := &gridRow{Cur: append([]any(nil), src.Cur...), Dirty: map[int]bool{}, State: rowNew, Doc: src.Doc, Src: src.Orig, Held: maps.Clone(src.Held), Rest: src.Rest}
		if w, ok := whole[i]; ok {
			d.Rest, d.Doc = w.rest, w.doc
		}
		if src.State == rowNew {
			d.Src = src.Src
		}
		var has map[string]json.RawMessage
		if src.Doc != "" && json.Unmarshal([]byte(src.Doc), &has) != nil {
			has = nil
		}
		for c := range d.Cur {
			_, held := has[g.Cols[c].Name]
			missing := has != nil && !held && !src.Dirty[c] && (db.IsNull(src.Cur[c]) || src.Cur[c] == db.Default) // the copy must not get a null for it
			if g.Cols[c].Filled || missing {
				d.Cur[c] = db.Default
				continue
			}
			d.Dirty[c] = true
		}
		dup = append(dup, d)
	}
	at := idx[len(idx)-1] + 1
	g.Rows = append(g.Rows[:at], append(dup, g.Rows[at:]...)...)
	g.grow(dup...)
	g.row, g.selecting = at, false
	g.scroll()
	return true
}

// toCopy finds the rows again that a copy was asked for, after a read of what the grid does not show of them: their places, and
// of the loaded ones among them the places and the values they were loaded with, in the order of the columns shown.
func (g *Grid) toCopy(rows []*gridRow) (shown []string, loaded []int, orig [][]any, idx []int, err error) {
	for _, c := range g.Cols {
		shown = append(shown, c.Name)
	}
	for _, r := range rows {
		i := slices.IndexFunc(g.Rows, func(o *gridRow) bool { return o == r || r.Orig != nil && o.Orig != nil && &o.Orig[0] == &r.Orig[0] }) // an edit in the meantime made a new gridRow
		if i < 0 {
			return nil, nil, nil, nil, errors.New("not duplicated: the rows were changed in the meantime")
		}
		if idx = append(idx, i); r.Orig != nil {
			loaded, orig = append(loaded, i), append(orig, r.Orig)
		}
	}
	return shown, loaded, orig, idx, nil
}

// duplicateFrom copies the rows idx; full.Rows[at[k]] is the whole of the row loaded[k]. names are the columns the copies got
// that the grid does not show.
func (g *Grid) duplicateFrom(idx, loaded []int, full *db.Result, at []int, filled map[string]bool) (names []string, ok bool) {
	shown, whole := map[string]bool{}, map[int]wholeRow{}
	for _, c := range g.Cols {
		shown[c.Name] = true
	}
	for k, at := range at {
		var w wholeRow
		var has map[string]json.RawMessage
		if at < len(full.Docs) {
			w.doc = full.Docs[at]
			if json.Unmarshal([]byte(w.doc), &has) != nil {
				has = nil
			}
		}
		for c, col := range full.Columns {
			if _, held := has[col.Name]; shown[col.Name] || filled[col.Name] || has != nil && !held {
				continue // in the grid already, the server's own, or a field the document does not have
			}
			w.rest = append(w.rest, db.KeyVal{Col: col.Name, Val: full.Rows[at][c]})
			if !slices.Contains(names, col.Name) {
				names = append(names, col.Name)
			}
		}
		whole[loaded[k]] = w
	}
	return names, g.duplicate(idx, whole)
}

func (g *Grid) DeleteRows() bool {
	if !g.Editable || len(g.Rows) == 0 {
		return false
	}
	idx := g.selectedRows()
	g.snapshot()
	del := map[int]bool{}
	for _, i := range idx {
		del[i] = true
	}
	var kept []*gridRow
	for i, r := range g.Rows {
		switch {
		case !del[i]:
			kept = append(kept, r)
		case r.State == rowNew: // never reached the server: just drop it
		default:
			r = g.own(i)
			r.State = rowDeleted
			kept = append(kept, r)
		}
	}
	g.Rows = kept
	g.row, g.selecting = clamp(g.row, 0, len(g.Rows)-1), false
	g.scroll()
	return true
}

// HasPending reports rows with edits that were not sent. The tab bar and the status line ask on every frame, so a
// grid nobody edited answers without walking its rows.
func (g *Grid) HasPending() bool {
	if g.untouched && !checkUntouched {
		return false
	}
	for _, r := range g.Rows {
		if r.State != rowClean || len(r.Dirty) > 0 {
			if g.untouched {
				panic("ui: a grid row changed without snapshot()")
			}
			return true
		}
	}
	return false
}

// PendingRows counts the rows with uncommitted edits, inserts or deletes. A table's footer asks on every frame, so a grid
// nobody edited answers without walking its rows, as HasPending does.
func (g *Grid) PendingRows() int {
	if g.untouched && !checkUntouched {
		return 0
	}
	n := 0
	for _, r := range g.Rows {
		if r.State != rowClean || len(r.Dirty) > 0 {
			if g.untouched {
				panic("ui: a grid row changed without snapshot()")
			}
			n++
		}
	}
	return n
}

// Changes turns the pending edits into db.Changes for table ref. Rows are identified by their PK
// columns' original values, or by every original value when the table has no primary key or only a
// non-unique one (so duplicate rows in such a table are all affected, as in TablePlus).
func (g *Grid) Changes(ref db.ObjRef) []db.Change {
	var keyCols []int
	for i, c := range g.Cols {
		if c.PK && !c.Shared {
			keyCols = append(keyCols, i)
		}
	}
	if len(keyCols) == 0 {
		for i := range g.Cols {
			keyCols = append(keyCols, i)
		}
	}
	var out []db.Change
	firsts := g.firsts()
	for _, r := range g.changed() {
		key := func() []db.KeyVal {
			kv := make([]db.KeyVal, len(keyCols))
			for i, c := range keyCols {
				kv[i] = db.KeyVal{Col: g.Cols[c].Name, Val: r.Orig[c]}
			}
			return kv
		}
		was := func() []db.KeyVal {
			kv := make([]db.KeyVal, len(g.Cols))
			for i, c := range g.Cols {
				kv[i] = db.KeyVal{Col: c.Name, Val: r.orig(i)}
			}
			return kv
		}
		switch {
		case r.State == rowNew:
			var set []db.KeyVal
			sent, _ := g.sent(r, firsts)
			for _, c := range sent {
				set = append(set, db.KeyVal{Col: g.Cols[c].Name, Val: g.edited(r, c)})
			}
			out = append(out, db.Change{Kind: db.Insert, ObjRef: ref, Set: append(set, r.Rest...), Like: r.Doc})
		case r.State == rowDeleted:
			out = append(out, db.Change{Kind: db.Delete, ObjRef: ref, Key: key(), Was: was()})
		case len(r.Dirty) > 0:
			var set []db.KeyVal
			sent, _ := g.sent(r, firsts)
			for _, c := range sent {
				set = append(set, db.KeyVal{Col: g.Cols[c].Name, Val: g.edited(r, c)})
			}
			out = append(out, db.Change{Kind: db.Update, ObjRef: ref, Key: key(), Set: set, Was: was()})
		}
	}
	return out
}

// firsts has for each column the first one of its name, or is nil when no name is there twice (SELECT name, * FROM ...).
func (g *Grid) firsts() []int {
	at, out := map[string]int{}, make([]int, len(g.Cols))
	for i, c := range g.Cols {
		if _, ok := at[c.Name]; !ok {
			at[c.Name] = i
		}
		out[i] = at[c.Name]
	}
	if len(at) == len(g.Cols) {
		return nil
	}
	return out
}

// sent lists the changed columns of r in their order, each name once. Of a new row that is a copy, the value that was typed counts,
// not the copied one beside it. clash is a column that was given two different values, or -1.
func (g *Grid) sent(r *gridRow, firsts []int) (cols []int, clash int) {
	clash = -1
	var at map[int]int // the first column of a name: its place in cols
	if firsts != nil {
		at = map[int]int{}
	}
	copied := func(c int) bool { // nobody typed it: a DEFAULT in a new row, or what the row behind a copy has
		return r.State == rowNew && r.Cur[c] == db.Default || c < len(r.Src) && sameValue(r.Cur[c], r.Src[c])
	}
	for c := range g.Cols {
		if !r.Dirty[c] {
			continue
		}
		if firsts != nil {
			if i, twice := at[firsts[c]]; twice {
				switch o := cols[i]; {
				case sameValue(r.Cur[c], r.Cur[o]) || copied(c):
				case copied(o):
					cols[i] = c
				default:
					clash = c
				}
				continue
			}
			at[firsts[c]] = len(cols)
		}
		cols = append(cols, c)
	}
	return cols, clash
}

// changed lists the rows with pending edits in the order their changes are sent.
func (g *Grid) changed() []*gridRow {
	var deletes, updates, inserts []*gridRow
	for _, r := range g.Rows {
		switch {
		case r.State == rowNew:
			inserts = append(inserts, r)
		case r.State == rowDeleted:
			deletes = append(deletes, r)
		case len(r.Dirty) > 0:
			updates = append(updates, r)
		}
	}
	// deletes first, inserts last: a key freed by a delete or update can be reused by an insert
	return append(append(deletes, updates...), inserts...)
}

// Saved takes the marks off the changes that a commit stored before it failed; saved is in the order of Changes. A new row
// goes with its mark: its key may be the server's, which only a reload knows.
func (g *Grid) Saved(saved []bool) {
	rows := g.changed()
	if len(rows) != len(saved) {
		return
	}
	gone := map[*gridRow]bool{}
	for i, r := range rows {
		if !saved[i] {
			continue
		}
		if gone[r] = r.State != rowClean; !gone[r] {
			r.Orig, r.Dirty, r.Held = r.Cur, nil, nil
		}
	}
	g.Rows = slices.DeleteFunc(g.Rows, func(r *gridRow) bool { return gone[r] })
	g.undo, g.redo, g.edit, g.selecting = nil, nil, nil, false // an undo would bring the marks back
	g.row = clamp(g.row, 0, len(g.Rows)-1)
	g.scroll()
}

// pendingRow is a row with pending edits, apart from the rows it was made on.
type pendingRow struct {
	state rowState
	key   string
	set   map[string]any // by column name: a reload can bring other columns
	was   map[string]any // the loaded values under them, of a deleted row all
	src   map[string]any // the same of gridRow.Src
	held  map[string]any // and of gridRow.Held
	rest  []db.KeyVal    // gridRow.Rest
	doc   string
	under string // of a new row: the key of the loaded row it stands under
	cur   bool   // the cursor is on it
}

// rowKey is what tells a loaded row from the others, as Changes does. Behind a place there can be another row after a reload, so the
// values count too.
func (g *Grid) rowKey(r *gridRow) string {
	pk := slices.ContainsFunc(g.Cols, func(c gridCol) bool { return c.PK && !c.Shared && !c.Place })
	var parts []string
	for i, c := range g.Cols {
		if !pk || c.PK && !c.Shared {
			parts = append(parts, fmt.Sprintf("%q=%t%q", c.Name, db.IsNull(r.Orig[i]), db.FormatValue(r.Orig[i])))
		}
	}
	return strings.Join(parts, ",")
}

func (g *Grid) pendingRows() []pendingRow {
	var out []pendingRow
	under := map[*gridRow]*gridRow{}
	var last *gridRow
	for _, r := range g.Rows {
		if r.State != rowNew {
			last = r
		} else if last != nil {
			under[r] = last
		}
	}
	for _, r := range g.changed() {
		p := pendingRow{state: r.State, set: map[string]any{}, rest: r.Rest, doc: r.Doc, cur: r == g.cur()}
		if r.State != rowNew {
			p.key, p.was = g.rowKey(r), map[string]any{}
			for c := range g.Cols {
				if r.State == rowDeleted || r.Dirty[c] {
					p.was[g.Cols[c].Name] = r.Orig[c]
				}
			}
		} else if u := under[r]; u != nil {
			p.under = g.rowKey(u)
		}
		for c := range r.Dirty {
			p.set[g.Cols[c].Name] = r.Cur[c]
		}
		for c, v := range r.Src {
			if p.src == nil {
				p.src = map[string]any{}
			}
			p.src[g.Cols[c].Name] = v
		}
		for c, v := range r.Held {
			if p.held == nil {
				p.held = map[string]any{}
			}
			p.held[g.Cols[c].Name] = v
		}
		out = append(out, p)
	}
	return out
}

// editsSince is what now has that was does not have.
func editsSince(now, was []pendingRow) (out []pendingRow) {
	was = slices.Clone(was)
	for _, p := range now {
		i := slices.IndexFunc(was, func(o pendingRow) bool {
			o.under, o.cur = p.under, p.cur // no edits
			return o.state == p.state && (p.state == rowNew && reflect.DeepEqual(o, p) || p.state != rowNew && o.key == p.key)
		})
		if i < 0 {
			out = append(out, p)
			continue
		}
		o := was[i]
		was = slices.Delete(was, i, i+1)
		if p.state != rowClean {
			continue
		}
		set := map[string]any{}
		for c, v := range p.set {
			if old, ok := o.set[c]; !ok || !reflect.DeepEqual(old, v) {
				set[c] = v
			}
		}
		if p.set = set; len(set) > 0 {
			out = append(out, p)
		}
	}
	return out
}

// putBack marks the rows of a reloaded grid again. A new row stands under the row it stood under, or last when that one is gone. It
// returns how many changes have no row in it any more, and the columns of values that have no column.
func (g *Grid) putBack(ps []pendingRow) (lost int, gone []string) {
	if len(ps) == 0 {
		return 0, nil
	}
	at := map[string]int{}
	for i, r := range g.Rows {
		if k := g.rowKey(r); r.State == rowClean {
			at[k] = i
		}
	}
	col := map[string]int{}
	for i, c := range g.Cols {
		col[c.Name] = i
	}
	g.untouched = false
	added := map[int][]*gridRow{} // the new rows, by the place of the row above them
	var cur *gridRow
	for _, p := range ps {
		i, found := at[p.key]
		if !found && p.state != rowNew {
			lost++
			continue
		}
		var r *gridRow
		if p.state == rowNew {
			r = &gridRow{Cur: make([]any, len(g.Cols)), Dirty: map[int]bool{}, State: rowNew, Doc: p.doc}
			for c := range r.Cur {
				r.Cur[c] = db.Default
				if p.src != nil {
					r.Src = append(r.Src, p.src[g.Cols[c].Name])
				}
			}
			above, ok := at[p.under]
			if !ok {
				above = len(g.Rows) - 1
			}
			added[above] = append(added[above], r)
		} else {
			r = g.own(i)
			r.State = p.state
		}
		if p.cur {
			cur = r
		}
		for _, kv := range p.rest {
			if c, ok := col[kv.Col]; ok { // the column is shown now
				r.hold(c, kv.Val)
			} else {
				r.Rest = append(r.Rest, kv)
			}
		}
		for n, v := range p.set {
			if c, ok := col[n]; ok {
				if r.Cur[c], r.Dirty[c] = v, true; p.held != nil {
					if h, ok := p.held[n]; ok {
						r.hold(c, h)
					}
				}
			} else if !slices.Contains(gone, n) {
				gone = append(gone, n)
			}
		}
		g.grow(r)
	}
	if len(added) > 0 {
		rows := added[-1]
		for i, r := range g.Rows {
			rows = append(append(rows, r), added[i]...)
		}
		g.Rows = rows
	}
	if cur != nil {
		g.row = slices.Index(g.Rows, cur)
		g.scroll()
	}
	slices.Sort(gone)
	return lost, gone
}

// toSend is the value to send for a changed cell, or why it cannot be sent as it is typed. The text of a copied cell is that text, also where
// typing it would make bytes of it: a BLOB column of SQLite can hold the text \x00ff.
func (g *Grid) toSend(r *gridRow, c int) (any, error) {
	if v, ok := r.Held[c]; ok {
		return v, nil
	}
	if s, ok := r.Cur[c].(string); ok && r.State == rowNew && c < len(r.Src) && r.Src[c] == any(s) {
		return s, nil
	}
	return db.EditedValue(r.Cur[c], r.orig(c), g.Cols[c].Type, g.Dialect)
}

// edited is toSend for a cell that can be sent. One that BadCell names is refused before it gets that far.
func (g *Grid) edited(r *gridRow, c int) any {
	v, err := g.toSend(r, c)
	if err != nil {
		return r.Cur[c]
	}
	return v
}

// BadCell is why a changed cell cannot be sent as it is typed.
func (g *Grid) BadCell() error {
	firsts := g.firsts()
	for i, r := range g.Rows {
		if firsts != nil && len(r.Dirty) > 1 && r.State != rowDeleted {
			if _, c := g.sent(r, firsts); c >= 0 {
				return fmt.Errorf("row %d: column %s is in the result twice and was given two different values; make them the same", g.RowOffset+i+1, g.Cols[c].Name)
			}
		}
		for c := range r.Dirty {
			if _, err := g.toSend(r, c); err != nil && r.State != rowDeleted {
				return fmt.Errorf("row %d, column %s: %w", g.RowOffset+i+1, g.Cols[c].Name, err)
			}
		}
	}
	return nil
}

// spot is what a row is found by once its changes are stored and the rows are read again: the text of its key columns, or of all
// where no column is a key.
type spot map[string]string

func spotText(v any) string {
	if db.IsNull(v) {
		return "\x00" // no text of a value
	}
	return db.FormatValue(v)
}

// AllSaved drops the pending edits, which the server has now. The cursor goes where its row is when the rows are read again (landing).
func (g *Grid) AllSaved() {
	spots := g.cursorSpots()
	g.DiscardPending()
	g.land, g.landRow = spots, g.row
}

// landing is where the cursor goes in the rows read after a commit, nil when it was moved since.
func (g *Grid) landing() (to []spot) {
	if g.row == g.landRow {
		to = g.land
	}
	g.land = nil
	return to
}

// cursorSpots tells the row of the cursor, and when it cannot be told alone (the server makes its key) the loaded row it stands under.
func (g *Grid) cursorSpots() (out []spot) {
	pk := slices.ContainsFunc(g.Cols, func(c gridCol) bool { return c.PK })
	add := func(r *gridRow) {
		s := spot{}
		for i, c := range g.Cols {
			if pk && !c.PK {
				continue
			}
			if isSpecial(r.Cur[i]) && !db.IsNull(r.Cur[i]) {
				return
			}
			s[c.Name] = spotText(r.Cur[i])
		}
		out = append(out, s)
	}
	for i := g.row; i >= 0 && i < len(g.Rows); i-- {
		if r := g.Rows[i]; i == g.row || r.State != rowNew {
			if add(r); r.State != rowNew {
				break
			}
		}
	}
	return out
}

// goToSpot puts the cursor on the first of the spots that is among the rows, and leaves it where it is when none is.
func (g *Grid) goToSpot(spots []spot) {
	for _, s := range spots {
		cols, found := []int{}, map[string]bool{}
		for i, c := range g.Cols {
			if _, ok := s[c.Name]; ok {
				cols, found[c.Name] = append(cols, i), true
			}
		}
		if len(cols) == 0 || len(found) != len(s) {
			continue
		}
		if i := slices.IndexFunc(g.Rows, func(r *gridRow) bool {
			return !slices.ContainsFunc(cols, func(c int) bool { return spotText(r.Cur[c]) != s[g.Cols[c].Name] })
		}); i >= 0 {
			g.row = i
			g.scroll()
			return
		}
	}
}

func (r *gridRow) orig(c int) any {
	if c < len(r.Orig) {
		return r.Orig[c]
	}
	if c < len(r.Src) {
		return r.Src[c]
	}
	return nil // a new row
}

func (g *Grid) DiscardPending() {
	var kept []*gridRow
	for _, r := range g.Rows {
		if r.State == rowNew {
			continue
		}
		r.State = rowClean
		r.Cur, r.Dirty, r.Held = r.Orig, nil, nil
		kept = append(kept, r)
	}
	g.Rows, g.undo, g.redo, g.edit, g.selecting = kept, nil, nil, nil, false
	g.row = clamp(g.row, 0, len(g.Rows)-1)
	g.untouched = true
}

// checkUntouched makes HasPending walk the rows of an untouched grid all the same and panic when one has an edit
// (tests turn it on).
var checkUntouched bool

// ---- copy -----------------------------------------------------------------------------

type CopyFormat string

const (
	FmtPlain     CopyFormat = "Plain Text"
	FmtJSON      CopyFormat = "JSON"
	FmtHTML      CopyFormat = "HTML"
	FmtMarkdown  CopyFormat = "Markdown Table"
	FmtCSV       CopyFormat = "CSV"
	FmtCSVHeader CopyFormat = "CSV with Header"
	FmtInsert    CopyFormat = "INSERT Statement"
)

var CopyFormats = []CopyFormat{FmtPlain, FmtJSON, FmtHTML, FmtMarkdown, FmtCSV, FmtCSVHeader, FmtInsert}

func jsonValue(v any) any {
	switch x := db.Unicode(v).(type) {
	case nil:
		return nil
	case []byte:
		return fmt.Sprintf("\\x%x", x)
	case string, bool, int64, uint64, float64:
		return x
	default:
		if v == db.Null || v == db.Default {
			return nil
		}
		return db.FormatValue(v)
	}
}

func plain(v any) string {
	if v == nil || v == db.Null {
		return "NULL"
	}
	return db.FormatValue(v) // Empty -> "", Default -> "DEFAULT", Expr -> its text
}

// copyCSV is [csv] from the config (set by NewApp), so copied CSV matches exported CSV.
var copyCSV = config.CSV{Delimiter: ",", Quote: `"`, LineBreak: "\n"}

// csvLine neutralises every cell as text (header names); data rows go through csvJoin with clipCell.
func csvLine(cells []string) string {
	out := make([]string, len(cells))
	for i, c := range cells {
		out[i] = export.Neutralize(c)
	}
	return csvJoin(out, func(int) bool { return false })
}

// csvJoin quotes already-neutralised cells; [csv] quote_mode applies as it does to exported CSV. Two cells
// more are quoted, for a paste: one with a tab, or the text would read as tab separated, and a text that is the word for NULL (null_as).
func csvJoin(cells []string, null func(i int) bool) string {
	d, lb := orDefault(copyCSV.Delimiter, ","), orDefault(copyCSV.LineBreak, "\n")
	out := make([]string, len(cells))
	for i, c := range cells {
		if out[i] = export.CSVField(copyCSV, c); out[i] == c && (strings.Contains(c, "\t") || c != "" && c == copyCSV.NullAs && !null(i)) {
			q := orDefault(copyCSV.Quote, `"`)
			out[i] = q + c + q
		}
	}
	if len(out) == 1 && out[0] == "" { // an empty line is no row when it is read again
		q := orDefault(copyCSV.Quote, `"`)
		out[0] = q + q
	}
	return strings.Join(out, d) + lb
}

// csvCell is v of a column of type typ as the CSV export writes it: NULL is [csv] null_as, a number has [csv] decimal.
func csvCell(v any, typ string) string {
	if v == nil || db.IsNull(v) {
		return copyCSV.NullAs
	}
	return export.CSVDecimal(copyCSV, typ, v, clipCell(v))
}

// clipCell is the clipboard text of v (see clipRaw), which holds Unicode only.
func clipCell(v any) string { return clipRaw(db.Unicode(v)) }

// clipRaw is the text of v with spreadsheet formulas defused. It decides on the value: numbers
// (and text that parses as one) stay as they are, so -42 is not copied as '-42. The in-app paste
// (clipValue) strips the one added quote again.
func clipRaw(v any) string {
	s := plain(v)
	switch v.(type) {
	case nil, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64, bool:
		return s
	}
	if _, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
		return s
	}
	if quotedFormula(s) {
		return "'" + s // the apostrophes are data: clipValue strips only the one added here
	}
	return export.Neutralize(s)
}

// clipWord is clipCell for tab separated text, as the web writes it (tabField in web/src/utils/copy.ts) and ParseClip reads it. A bare
// NULL is read as a real one and a tab or a line break ends a cell, so the text "NULL", a value that holds one of these and one that
// starts with a quote go in quotes. One value alone is copied as it is.
func (g *Grid) clipWord(r *gridRow, c int, alone bool) string {
	v := r.Cur[c]
	if !alone {
		v = g.clipMarked(r, c)
	}
	s := clipCell(v)
	if !alone && (s == "NULL" && !db.IsNull(v) || strings.HasPrefix(s, `"`) || strings.ContainsAny(s, "\t\r\n")) {
		return `"` + strings.ReplaceAll(s, `"`, `""`) + `"`
	}
	return s
}

// clipExact is a copied value whose text can be taken for another one: binary data, and a text that can read like it.
type clipExact struct{ v any }

// clipHeld is v as the app's own paste gets it: a NULL, DEFAULT or expression as itself, what clipExact is for in one, anything else as its
// text on the clipboard.
func clipHeld(v any) any {
	s, text := v.(string)
	_, bin := v.([]byte)
	switch {
	case bin, text && strings.HasPrefix(s, `\`) && utf8.ValidString(s):
		return clipExact{v}
	case db.IsNull(v):
		return nil
	case isSpecial(v) && v != db.Empty:
		return v
	}
	return clipRaw(v)
}

// clipMarked is cell c of r for the clipboard, where binary data is \x and hex digits. In a BLOB column of SQLite a text can read the same: it
// gets one more backslash, as in a CSV export, which the paste of another manydb takes away (pasted). The web does the same (clipTexts in
// web/src/utils/copy.ts).
func (g *Grid) clipMarked(r *gridRow, c int) any {
	if s, ok := r.Cur[c].(string); ok && g.mixes(c) {
		return export.MarkText(s)
	}
	return r.Cur[c]
}

// mixes: column c holds bytes, and can hold a text too.
func (g *Grid) mixes(c int) bool { return g.Dialect == "sqlite" && db.HoldsBytes(g.Cols[c].Type) }

// clipFields is a record of texts as a paste takes it.
func clipFields(rec []string) []any {
	out := make([]any, len(rec))
	for i, s := range rec {
		out[i] = s
	}
	return out
}

// quotedFormula: s is apostrophes then a formula character (apostrophe-equals-x, two apostrophes-plus-x): the shape clipCell quotes once more.
func quotedFormula(s string) bool {
	k := len(s) - len(strings.TrimLeft(s, "'"))
	return k > 0 && k < len(s) && strings.ContainsRune("=+-@\t\r", rune(s[k]))
}

// FormatRect renders rows r0..r1, cols c0..c1 in the given format.
func (g *Grid) FormatRect(r0, c0, r1, c1 int, f CopyFormat, table string) string {
	names := make([]string, 0, c1-c0+1)
	for c := c0; c <= c1; c++ {
		names = append(names, g.Cols[c].Name)
	}
	cell := func(r, c int) any { return g.Rows[r].Cur[c] }
	var b strings.Builder
	var recs [][]any // what a paste of this text gives back
	switch f {
	case FmtCSV, FmtCSVHeader:
		if f == FmtCSVHeader {
			b.WriteString(csvLine(names))
			recs = append(recs, clipFields(names))
		}
		for r := r0; r <= r1; r++ {
			rec, held := make([]string, 0, len(names)), make([]any, 0, len(names))
			for c := c0; c <= c1; c++ {
				rec, held = append(rec, csvCell(g.clipMarked(g.Rows[r], c), g.Cols[c].Type)), append(held, clipHeld(cell(r, c)))
			}
			b.WriteString(csvJoin(rec, func(i int) bool { return held[i] == nil }))
			recs = append(recs, held)
		}
	case FmtJSON: // written object by object so the keys keep the column order (a map is sorted: T-P3-19)
		enc := func(v any, ind string) string {
			var buf bytes.Buffer
			e := json.NewEncoder(&buf)
			e.SetIndent(ind, "  ")
			e.SetEscapeHTML(false)
			e.Encode(v)
			return strings.TrimRight(buf.String(), "\n")
		}
		b.WriteString("[")
		for r := r0; r <= r1; r++ {
			if r > r0 {
				b.WriteString(",")
			}
			b.WriteString("\n  {")
			for c := c0; c <= c1; c++ {
				if c > c0 {
					b.WriteString(",")
				}
				b.WriteString("\n    " + enc(g.Cols[c].Name, "") + ": " + enc(jsonValue(cell(r, c)), "    "))
			}
			b.WriteString("\n  }")
		}
		b.WriteString("\n]")
	case FmtHTML:
		b.WriteString("<table>\n<tr>")
		for _, n := range names {
			b.WriteString("<th>" + html.EscapeString(n) + "</th>")
		}
		b.WriteString("</tr>\n")
		for r := r0; r <= r1; r++ {
			b.WriteString("<tr>")
			for c := c0; c <= c1; c++ {
				v := ""
				if x := cell(r, c); x != nil { // NULL is an empty cell, as on the web
					v = html.EscapeString(plain(db.Unicode(x)))
				}
				b.WriteString("<td>" + v + "</td>")
			}
			b.WriteString("</tr>\n")
		}
		b.WriteString("</table>")
	case FmtMarkdown:
		esc := func(s string) string { return strings.ReplaceAll(strings.ReplaceAll(s, "|", `\|`), "\n", " ") }
		hdr := make([]string, len(names))
		for i, n := range names {
			hdr[i] = esc(n)
		}
		b.WriteString("| " + strings.Join(hdr, " | ") + " |\n|" + strings.Repeat(" --- |", len(names)) + "\n")
		for r := r0; r <= r1; r++ {
			b.WriteString("|")
			for c := c0; c <= c1; c++ {
				b.WriteString(" " + esc(plain(db.Unicode(cell(r, c)))) + " |")
			}
			b.WriteString("\n")
		}
	case FmtInsert:
		d, ok := db.DialectFor(g.Dialect) // backticks on MySQL/ClickHouse, as the web does
		if !ok {
			d = db.PG
		}
		var list []int // without the columns that an INSERT cannot set, unless there are no others
		for c := c0; c <= c1; c++ {
			if !g.Cols[c].Computed {
				list = append(list, c)
			}
		}
		if len(list) == 0 {
			for c := c0; c <= c1; c++ {
				list = append(list, c)
			}
		}
		qn := make([]string, len(list))
		for i, c := range list {
			qn[i] = d.Quote(g.Cols[c].Name)
		}
		for r := r0; r <= r1; r++ {
			vals := make([]string, 0, len(list))
			for _, c := range list {
				vals = append(vals, d.UnicodeLiteral(cell(r, c)))
			}
			fmt.Fprintf(&b, "INSERT INTO %s (%s) VALUES (%s);\n", d.Quote(table), strings.Join(qn, ", "), strings.Join(vals, ", "))
		}
	default: // plain: tab separated
		for r := r0; r <= r1; r++ {
			rec, held := make([]string, 0, len(names)), make([]any, 0, len(names))
			for c := c0; c <= c1; c++ {
				rec, held = append(rec, g.clipWord(g.Rows[r], c, r0 == r1 && c0 == c1)), append(held, clipHeld(cell(r, c)))
			}
			b.WriteString(strings.Join(rec, "\t") + "\n")
			recs = append(recs, held)
		}
	}
	if recs == nil {
		return strings.TrimRight(b.String(), "\r\n")
	}
	text := strings.TrimSuffix(strings.TrimSuffix(b.String(), "\n"), "\r") // only the last row's own line break goes: empty rows count
	if (r0 != r1 || c0 != c1) && strings.Contains(text, "\r\n") && !bareBreak(text) {
		text += "\n" // says that the \r\n in the one row is data, see clipBreaks
	}
	return lastClip.keep(text, recs)
}

// empty: there is no cell to copy. PostgreSQL allows a table without columns, and it can have rows.
func (g *Grid) empty() bool { return len(g.Rows) == 0 || len(g.Cols) == 0 }

// CopyRows is the selected rows with all columns; CopyCells is just the selected rectangle.
func (g *Grid) CopyRows(f CopyFormat, table string) string {
	if g.empty() {
		return ""
	}
	r0, _, r1, _ := g.selection()
	return g.FormatRect(r0, 0, r1, len(g.Cols)-1, f, table)
}

func (g *Grid) CopyCells(f CopyFormat, table string) string {
	if g.empty() {
		return ""
	}
	r0, c0, r1, c1 := g.selection()
	return g.FormatRect(r0, c0, r1, c1, f, table)
}

func (g *Grid) CopyColumn() string {
	if g.empty() {
		return ""
	}
	var vals []string
	var recs [][]any
	for _, r := range g.Rows {
		vals, recs = append(vals, g.clipWord(r, g.col, len(g.Rows) == 1)), append(recs, []any{clipHeld(r.Cur[g.col])})
	}
	return lastClip.keep(strings.Join(vals, "\n"), recs)
}

// CursorValue is the raw value under the cursor.
func (g *Grid) CursorValue() (any, bool) {
	if r := g.cur(); r != nil && g.col < len(r.Cur) {
		return r.Cur[g.col], true
	}
	return nil, false
}

// ---- render ---------------------------------------------------------------------------

func isBool(v any) bool { _, ok := v.(bool); return ok }

func isNumber(v any) bool {
	switch v.(type) {
	case int64, uint64, float64, int, int32:
		return true
	}
	return false
}

// shownWidth is the width column c is drawn with when used cells of the line are taken: at the right edge what is left there, so that
// a value that does not fit ends in … like in any other narrow column, and a number never looks like another one.
func (g *Grid) shownWidth(c, used int) int { return min(g.colW(c), g.W-used-1) }

func (g *Grid) View(th Theme, focused bool) string {
	if g.W < 8 || g.H < 2 {
		return ""
	}
	if g.edit != nil { // its column is wider than before, and grows with the text
		g.scrollCol()
	}
	gw := g.gutterW()
	// Widths are tracked as ints: measuring the growing line after every cell made a frame O(cells²).
	var hdr strings.Builder
	hdr.WriteString(th.HeaderCell.Render(fit("", gw)))
	keyed := th.on(th.HeaderCell, th.Accent)
	hsep := th.HeaderCell.Foreground(lipgloss.Color(th.pal["grid_line"])).Render("│")
	for i, used := g.left, gw; i < len(g.Cols) && used < g.W; i++ {
		c, w := g.Cols[i], g.shownWidth(i, used)
		used += g.colW(i) + 1
		name, st := oneLine(c.Name), th.HeaderCell
		room := w
		if c.PK {
			room--
		}
		if mark := g.sortMark(c.Name); mark != "" { // the sorted column is the one the eye looks for
			st = keyed
			if left := room - 1 - width(mark); left < 1 {
				name = mark
			} else { // a name that does not fit is cut, never the arrow
				name = strings.TrimRight(fit(name, min(left, max(1, width(name)))), " ") + " " + mark
			}
		}
		cell := st.Render(fit(name, room))
		if c.PK && w > 0 {
			cell = keyed.Render("⚷") + cell // the key mark in accent, as the web draws it
		}
		hdr.WriteString(hsep + cell)
	}
	head := ansi.Truncate(hdr.String(), g.W, "")
	if pad := g.W - width(head); pad > 0 {
		head += th.HeaderCell.Render(strings.Repeat(" ", pad))
	}
	lines := []string{head}
	sep := th.GridLine.Render("│") // styled once per frame, not once per cell
	for vi := 0; vi < g.bodyH(); vi++ {
		ri := g.top + vi
		if ri >= len(g.Rows) {
			lines = append(lines, strings.Repeat(" ", g.W))
			continue
		}
		r := g.Rows[ri]
		base := th.Cell
		switch {
		case r.State == rowDeleted:
			base = th.Deleted
		case r.State == rowNew:
			base = th.New
		case ri == g.row && focused && !g.selecting:
			base = th.CurRow // the whole current row is tinted so the cursor is easy to find
		case ri%2 == 1 && !g.NoStripes:
			base = th.AltRow
		}
		// worked out once per row, not once per cell
		null, num, boolean := th.on(base, th.Null), th.on(base, lipgloss.NewStyle().Foreground(th.Number.GetForeground())), th.on(base, lipgloss.NewStyle().Foreground(th.Keyword.GetForeground()))
		var sb strings.Builder
		sb.WriteString(th.Dim.Render(padLeft(fmt.Sprint(g.RowOffset+ri+1), gw-1) + rowMark(r)))
		for ci, used := g.left, gw; ci < len(g.Cols) && used < g.W; ci++ {
			w := g.shownWidth(ci, used)
			used += g.colW(ci) + 1
			v := r.Cur[ci]
			if g.edit != nil && ri == g.row && ci == g.col {
				sb.WriteString(sep + g.edit.View(w, th, true))
				continue
			}
			cell := fit(g.cellString(r, ci, w), w)
			if isNumber(v) {
				cell = padLeft(strings.TrimRight(cell, " "), w)
			}
			st := base
			switch {
			case ri == g.row && ci == g.col && focused:
				st = th.SelCell
			case g.inSelection(ri, ci):
				st = th.SelRow
			case r.Dirty[ci] && r.State == rowClean:
				st = th.Modified
			case specialCell(v):
				st = null
			case isNumber(v): // typed values get the editor's colors so a row reads at a glance
				st = num
			case isBool(v):
				st = boolean
			}
			sb.WriteString(sep + st.Render(cell))
		}
		line := ansi.Truncate(sb.String(), g.W, "")
		if pad := g.W - width(line); pad > 0 {
			line += strings.Repeat(" ", pad)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// clipCopy is the last text copied from a grid with its cells: pasting that text gives the same cells back, whatever
// line breaks, tabs, commas or empty values they hold.
type clipCopy struct {
	text string
	recs [][]any // nil = NULL, see clipHeld
}

var lastClip clipCopy // used on the UI loop only

func (c *clipCopy) keep(text string, recs [][]any) string {
	c.text, c.recs = clipText(text), recs
	return text
}

// clipText is s as a clipboard may hand it back: line breaks as \n, one at the end dropped.
func clipText(s string) string {
	return strings.TrimSuffix(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
}

// ParseClip splits clipboard text into rows of fields: parseClip in web/src/utils/copy.ts does the same, and testdata/clip.json holds
// the cases that both are tested with. Text copied from a grid here gives its cells back. Other text is
// tab separated (spreadsheets, Copy rows of both programs), every line a row, an empty one too. For rows, text without a tab
// between two fields is CSV with the [csv] delimiter and quote when every line has the same number of fields, two at least.
// Otherwise it is one value per line: a comma in a name must not split it. A field is a string, or nil for NULL.
func ParseClip(text string, cells bool) [][]any {
	if clipText(text) == lastClip.text && lastClip.recs != nil {
		return lastClip.recs
	}
	if text = clipBreaks(text); text == "" {
		return nil
	}
	if d, q := orDefault(copyCSV.Delimiter, ","), orDefault(copyCSV.Quote, `"`); !cells && !tabbed(text, d, q) {
		recs := slices.DeleteFunc(clipSplit(text, d, q, copyCSV.NullAs), blankLine)
		if len(recs) > 0 && len(recs[0]) > 1 && !slices.ContainsFunc(recs, func(rec []any) bool { return len(rec) != len(recs[0]) }) {
			return recs
		}
	}
	recs := clipSplit(text, "\t", `"`, "NULL")
	if slices.ContainsFunc(recs, func(rec []any) bool { return len(rec) > 1 }) {
		for blankLine(recs[len(recs)-1]) { // of one column they are empty values, after several columns they are no rows
			recs = recs[:len(recs)-1]
		}
	}
	return recs
}

func blankLine(rec []any) bool { return len(rec) == 1 && rec[0] == "" }

// bareBreak: s has a \n without a \r before it.
func bareBreak(s string) bool { return strings.Count(s, "\n") > strings.Count(s, "\r\n") }

// clipBreaks is clipboard text without the line break at its end. When every line break is \r\n, the clipboard may have made
// them so (Windows): they are \n again. With a bare \n among them nobody touched them, and a \r\n inside a value is data.
func clipBreaks(s string) string {
	if !bareBreak(s) {
		s = strings.ReplaceAll(s, "\r\n", "\n")
	}
	if t, ok := strings.CutSuffix(s, "\r\n"); ok {
		return t
	}
	return strings.TrimSuffix(s, "\n")
}

// tabbed: there is a tab in text that is not inside a quoted field, of CSV with this delimiter and quote.
func tabbed(text, delim, quote string) bool {
	for start := true; text != ""; {
		if start {
			if _, n := quotedField(text, delim, quote); n > 0 {
				text, start = text[n:], false
				continue
			}
		}
		n := 1
		switch {
		case text[0] == '\t':
			return true
		case strings.HasPrefix(text, delim):
			n, start = len(delim), true
		default:
			start = text[0] == '\n'
		}
		text = text[n:]
	}
	return false
}

// clipSplit reads fields that stand between separators and rows that stand between line breaks. A field that is quoted as a whole, as
// spreadsheets write one with a tab or line break in it, is unquoted; a quote inside a field is text. null without quotes
// is NULL, if there is such a word: both programs copy it like that, and a text that is the same word with quotes.
func clipSplit(text, sep, quote, null string) [][]any {
	recs, rec := [][]any{}, []any{}
	for {
		var f any
		if q, n := quotedField(text, sep, quote); n > 0 {
			f, text = q, text[n:]
		} else {
			n := 0
			for n < len(text) && text[n] != '\n' && !strings.HasPrefix(text[n:], sep) {
				n++
			}
			if n > 0 && n < len(text) && text[n] == '\n' && text[n-1] == '\r' {
				n--
			}
			if f = text[:n]; null != "" && f == null {
				f = nil
			}
			text = text[n:]
		}
		rec = append(rec, f)
		if text == "" {
			return append(recs, rec)
		}
		if rest, ok := strings.CutPrefix(text, sep); ok {
			text = rest
			continue
		}
		recs, rec, text = append(recs, rec), []any{}, strings.TrimPrefix(strings.TrimPrefix(text, "\r"), "\n")
	}
}

// quotedField is the "…" field s starts with and its length, 0 when the quotes do not enclose the whole field.
func quotedField(s, sep, quote string) (string, int) {
	if !strings.HasPrefix(s, quote) {
		return "", 0
	}
	for i, q := len(quote), len(quote); ; {
		n := strings.Index(s[i:], quote)
		if n < 0 {
			return "", 0
		}
		i += n + q
		rest := s[i:]
		if strings.HasPrefix(rest, quote) {
			i += q
			continue
		}
		if rest == "" || strings.HasPrefix(rest, sep) || rest[0] == '\n' || strings.HasPrefix(rest, "\r\n") {
			return strings.ReplaceAll(s[q:i-q], quote+quote, quote), i
		}
		return "", 0
	}
}

// clipValue is the value a pasted field stands for. Text stays text: ParseClip has made the NULLs nil already, so a cell
// whose value is the word NULL stays that word and a copy/paste round trip cannot change the data.
func clipValue(f any) any {
	if x, ok := f.(clipExact); ok {
		return db.FormatValue(x.v)
	}
	s, ok := f.(string)
	if !ok {
		return f
	}
	if quotedFormula(s) {
		return s[1:] // undo the quote clipCell (or export.Neutralize) put in front of a formula
	}
	return s
}

// paste stages the pasted field f in cell c. In SQLite, where any column takes any kind of value, a copied cell stays the text or the bytes it is;
// elsewhere the type of the column says what its text is.
func (g *Grid) paste(r *gridRow, c int, f any) {
	x, exact := f.(clipExact)
	s, text := f.(string)
	marked := false
	if text && g.mixes(c) {
		s, marked = export.MarkedText(s)
	}
	switch old := r.orig(c); {
	case exact && g.Dialect == "sqlite" && (r.State == rowNew || !reflect.DeepEqual(old, x.v)):
		r.hold(c, x.v)
	case marked && (r.State == rowNew || old != any(s)):
		r.hold(c, s)
	case exact && g.Dialect == "sqlite", marked: // the value that is stored
		delete(r.Held, c)
		delete(r.Dirty, c)
		r.Cur[c] = old
	default:
		r.put(c, clipValue(f))
	}
}

// PasteRows inserts the parsed rows as new rows after the cursor. Values go to columns in order;
// columns the clipboard does not cover, or has as DEFAULT, stay DEFAULT and are left out of the INSERT.
func (g *Grid) PasteRows(data [][]any) bool {
	if !g.Editable || len(data) == 0 {
		return false
	}
	if len(data) > 1 && g.isHeader(data[0]) { // "CSV with Header": the column names are not a row to insert
		data = data[1:]
	}
	g.snapshot()
	var add []*gridRow
	for _, rec := range data {
		r := &gridRow{Cur: make([]any, len(g.Cols)), Dirty: map[int]bool{}, State: rowNew}
		for c := range r.Cur {
			r.Cur[c] = db.Default
			if c < len(rec) && rec[c] != db.Default && !g.Cols[c].Computed {
				g.paste(r, c, rec[c])
			}
		}
		add = append(add, r)
	}
	at := min(g.row+1, len(g.Rows))
	g.Rows = append(g.Rows[:at], append(add, g.Rows[at:]...)...)
	g.grow(add...)
	g.row, g.selecting = at, false
	g.scroll()
	return true
}

// PasteCells writes the parsed block into existing cells from the top left of the selection on, or from the cursor (clipped at the grid edge).
func (g *Grid) PasteCells(data [][]any) bool {
	if !g.Editable || len(data) == 0 || len(g.Rows) == 0 {
		return false
	}
	r0, c0, _, _ := g.selection()
	wide := 0
	for _, rec := range data {
		wide = max(wide, len(rec))
	}
	if !slices.ContainsFunc(g.Cols[min(c0, len(g.Cols)):min(c0+wide, len(g.Cols))], func(c gridCol) bool { return !c.Computed }) {
		return false
	}
	g.snapshot()
	for i, rec := range data {
		r := r0 + i
		if r >= len(g.Rows) || g.Rows[r].State == rowDeleted {
			continue
		}
		for j, f := range rec {
			c := c0 + j
			if c >= len(g.Cols) {
				break
			}
			if g.Cols[c].Computed {
				continue
			}
			g.paste(g.own(r), c, f)
		}
		g.grow(g.Rows[r])
	}
	return true
}

// Find moves the cursor to the next (dir=1) or previous (dir=-1) cell whose text contains text.
func (g *Grid) Find(text string, dir int) bool { return g.FindCase(text, dir, false) }

// FindCase is Find with an optional case-sensitive match.
func (g *Grid) FindCase(text string, dir int, matchCase bool) bool {
	return g.FindSpec(FindSpec{Text: text, Op: FindContains, Case: matchCase}, dir)
}

// Find operators.
const (
	FindContains    = "contains"
	FindNotContains = "not contains"
	FindPrefix      = "has prefix"
	FindSuffix      = "has suffix"
)

var FindOps = []string{FindContains, FindNotContains, FindPrefix, FindSuffix}

// FindSpec is a result search: text, the column to look in ("" = any), how to compare and case.
type FindSpec struct {
	Text string
	Col  string
	Op   string
	Case bool
}

func (s FindSpec) fold(x string) string {
	if s.Case {
		return x
	}
	return strings.ToLower(x)
}

func (s FindSpec) match(cell string) bool {
	c, t := s.fold(cell), s.fold(s.Text)
	switch s.Op {
	case FindNotContains:
		return !strings.Contains(c, t)
	case FindPrefix:
		return strings.HasPrefix(c, t)
	case FindSuffix:
		return strings.HasSuffix(c, t)
	}
	return strings.Contains(c, t)
}

// cols is the column indexes the spec looks in.
func (g *Grid) findCols(s FindSpec) []bool {
	in := make([]bool, len(g.Cols))
	for i, c := range g.Cols {
		in[i] = s.Col == "" || c.Name == s.Col
	}
	return in
}

// FindSpec moves the cursor to the next (dir=1) or previous (dir=-1) cell matching s.
func (g *Grid) FindSpec(s FindSpec, dir int) bool {
	if s.Text == "" || len(g.Rows) == 0 || len(g.Cols) == 0 {
		return false
	}
	in := g.findCols(s)
	n := len(g.Rows) * len(g.Cols)
	pos := g.row*len(g.Cols) + g.col
	for i := 1; i <= n; i++ {
		p := ((pos+dir*i)%n + n) % n
		r, c := p/len(g.Cols), p%len(g.Cols)
		if in[c] && s.match(cellText(g.Rows[r].Cur[c])) {
			g.row, g.col, g.selecting = r, c, false
			g.scroll()
			return true
		}
	}
	return false
}

// replaceIn rewrites cell text for the operator: Contains replaces every occurrence, Prefix / Suffix the
// affected end. Not contains has no match text to replace, so it never rewrites.
func (s FindSpec) replaceIn(cell, with string) (string, bool) {
	if s.Op == FindNotContains || !s.match(cell) {
		return cell, false
	}
	switch s.Op {
	case FindPrefix:
		if n, ok := s.endLen(cell, true); ok {
			return with + cell[n:], true
		}
		return cell, false
	case FindSuffix:
		if n, ok := s.endLen(cell, false); ok {
			return cell[:len(cell)-n] + with, true
		}
		return cell, false
	}
	if s.Case {
		return strings.ReplaceAll(cell, s.Text, with), true
	}
	// case-insensitive: walk the lowered copy (same byte offsets for ASCII; other scripts fall back to exact)
	lc, lt := strings.ToLower(cell), strings.ToLower(s.Text)
	if len(lc) != len(cell) || len(lt) != len(s.Text) { // folding changed byte lengths (K, İ…): match rune by rune on cell itself
		return foldReplace(cell, s.Text, with)
	}
	var b strings.Builder
	for {
		i := strings.Index(lc, lt)
		if i < 0 {
			break
		}
		b.WriteString(cell[:i] + with)
		cell, lc = cell[i+len(lt):], lc[i+len(lt):]
	}
	b.WriteString(cell)
	return b.String(), true
}

// endLen is the byte length of the start (prefix) or end of cell that matches s.Text, compared on rune
// boundaries of cell itself, so case folding that changes byte length cannot push an index out of range.
func (s FindSpec) endLen(cell string, prefix bool) (int, bool) {
	eq := func(a string) bool { return a == s.Text || !s.Case && strings.EqualFold(a, s.Text) }
	for i := 0; i <= len(cell); i++ {
		at := i
		if !prefix {
			at = len(cell) - i
		}
		if at < len(cell) && at > 0 && !utf8.RuneStart(cell[at]) {
			continue
		}
		if prefix && eq(cell[:i]) {
			return i, true
		}
		if !prefix && eq(cell[len(cell)-i:]) {
			return i, true
		}
	}
	return 0, false
}

// textual reports whether a column of that type holds text (an unknown type counts as text).
func textual(typ string) bool {
	t := strings.ToLower(typ)
	if t == "" {
		return true
	}
	for _, k := range []string{"char", "text", "string", "clob", "enum", "json", "name"} {
		if strings.Contains(t, k) {
			return true
		}
	}
	return false
}

// Replace rewrites matching cells through the pending-edit path: only the cursor cell (all=false) or every
// matching cell, as one undo step. Returns how many cells changed; 0 when the grid is not editable.
func (g *Grid) Replace(s FindSpec, with string, all bool) int {
	n, _ := g.ReplaceSkip(s, with, all)
	return n
}

// ReplaceSkip is Replace that also reports how many cells it left alone: with "(any column)" the primary
// key columns and non-text columns are not rewritten (choose the column to edit one of those).
func (g *Grid) ReplaceSkip(s FindSpec, with string, all bool) (changed, skipped int) {
	if !g.Editable || s.Text == "" || len(g.Rows) == 0 {
		return 0, 0
	}
	in := g.findCols(s)
	type hit struct {
		r, c int
		v    string
	}
	var hits []hit
	try := func(r, c int) {
		row := g.Rows[r]
		if !in[c] || row.State == rowDeleted || isSpecial(row.Cur[c]) {
			return
		}
		raw := db.FormatValue(db.Unicode(row.Cur[c])) // not cellText: that folds line breaks
		if v, ok := s.replaceIn(raw, with); ok && v != raw {
			if g.Cols[c].Computed || notText(row.Cur[c]) || s.Col == "" && (g.Cols[c].PK || !textual(g.Cols[c].Type)) {
				skipped++
				return
			}
			hits = append(hits, hit{r, c, v})
		}
	}
	if all {
		for r := range g.Rows {
			for c := range g.Cols {
				try(r, c)
			}
		}
	} else {
		try(g.row, g.col)
	}
	if len(hits) == 0 {
		return 0, skipped
	}
	g.snapshot()
	for _, h := range hits {
		row := g.own(h.r)
		row.put(h.c, h.v)
		g.grow(row)
	}
	return len(hits), skipped
}

// isHeader: rec is this grid's column names, in order (the first line of a "CSV with Header" copy).
func (g *Grid) isHeader(rec []any) bool {
	if len(rec) == 0 || len(rec) > len(g.Cols) {
		return false
	}
	for i, s := range rec {
		if clipValue(s) != g.Cols[i].Name { // a header copy neutralises names like -id too
			return false
		}
	}
	return true
}

// foldReplace replaces every case-insensitive occurrence of t in cell, comparing whole runes of cell with
// strings.EqualFold, so text whose lower case has another byte length (the Kelvin sign) still matches.
func foldReplace(cell, t, with string) (string, bool) {
	n := utf8.RuneCountInString(t)
	if n == 0 {
		return cell, false
	}
	var b strings.Builder
	found := false
	for i := 0; i < len(cell); {
		j, k := i, 0
		for k < n && j < len(cell) {
			_, w := utf8.DecodeRuneInString(cell[j:])
			j, k = j+w, k+1
		}
		if k == n && strings.EqualFold(cell[i:j], t) {
			b.WriteString(with)
			i, found = j, true
			continue
		}
		_, w := utf8.DecodeRuneInString(cell[i:])
		b.WriteString(cell[i : i+w])
		i += w
	}
	return b.String(), found
}
