package ui

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"manydb/internal/db"
	"manydb/internal/keymap"
	"manydb/internal/store"
)

type sbKind int

const (
	sbHeader sbKind = iota
	sbObject
	sbQuery
	sbHistory
	sbFolder // a Redis key prefix such as "user:"
	sbColumn // a column under an expanded table (obj is the table, label the column, text its type)
)

type sbRow struct {
	kind   sbKind
	text   string // header or folder text
	obj    db.Object
	hasObj bool // a folder that is also a key (user:1 and user:1:name)
	q      store.Query
	h      store.HistoryEntry
	star   bool
	depth  int
	group  string // the custom group whose section this row is in
	stored string // the section of a stored list this row is in: "pinned" or "recent"
	label  string // object name relative to its folder
	path   string // folder path, the key into sidebar.open
	open   bool
	count  int
}

type sidebar struct {
	w           *Workspace
	tab         int // 0 items, 1 queries, 2 history
	objs        []db.Object
	total       int64    // how many objects there are when objs does not hold them all (-1: not known), else 0
	find        finder   // searches the server for the filter's text when objs is cut
	schemas     []string // the user's
	system      []string // the server's own, with [sidebar] load_system_schemas
	dbs         []string
	loading     bool
	open        map[string]bool // expanded Redis key folders
	loadSeq     int
	loads       int // object lists taken in so far
	prefetchSeq int
	err         string
	q           lineEdit
	searching   bool
	schema      string
	sel, top    int
	renamed     [2]db.ObjRef // a table that was just renamed, old and new: the next list puts the cursor from the one on the other
	queries     []store.Query
	hist        []store.HistoryEntry
	histMore    bool               // hist is only the newest histLimit entries
	histOld     bool               // something was added since hist was read; an open History tab reads it again (followHistory)
	histBusy    bool               // hist is being read
	past        *pastSearch        // the search of the filter's text in the whole history
	cols        map[string]bool    // tables whose columns are shown (sidebar.show_columns), by objKey
	qsort       string             // saved-queries order: name | created | modified
	marks       map[string]bool    // multi-select (mark): objKey of the ticked tables
	colsPending map[db.ObjRef]bool // column fetches in flight for expanded tables
	built       struct {           // the list rows() built last, kept while everything it was built from is the same
		ok   bool
		from rowsFrom
		meta []metaUsed
		rows []sbRow
	}
}

// rowsFrom is everything rows() reads apart from the column lists (metaUsed). The object, query and history lists
// are replaced as a whole when they are loaded, never changed in place, so where they start and how long they are
// tells one list from the next (loads counts the object lists too: a driver may hand out the same slice again).
type rowsFrom struct {
	tab, nobjs, nqueries, nhist, npast, loads, found             int
	total                                                        int64
	objs                                                         *db.Object
	queries                                                      *store.Query
	hist, past                                                   *store.HistoryEntry
	q, qsort, pins, recent, groups                               string
	showRecent, showFn, showSeq, showTypes, fuzzy, redis, sorted bool
	open, cols                                                   uint64
}

// metaUsed is a column list rows() showed under an expanded table: the rows are stale once the list is another one.
type metaUsed struct {
	ref  db.ObjRef
	cols *db.Column
	n    int
	ok   bool
}

func metaOf(m map[db.ObjRef][]db.Column, ref db.ObjRef) metaUsed {
	cols, ok := m[ref]
	return metaUsed{ref: ref, cols: first(cols), n: len(cols), ok: ok}
}

// first is where a list starts (nil for an empty one): with its length, which list it is.
func first[T any](l []T) *T {
	if len(l) == 0 {
		return nil
	}
	return &l[0]
}

// setHash is a hash of the keys of m that are set, whatever order the map gives them in.
func setHash(m map[string]bool) (h uint64) {
	for k, on := range m {
		if on {
			f := fnv.New64a()
			f.Write([]byte(k))
			h += f.Sum64() | 1
		}
	}
	return h
}

// rowsFrom collects what the list is built from. The stored lists (pinned, recent, groups) are short.
func (s *sidebar) rowsFrom() rowsFrom {
	showRecent, showFn, showSeq, showTypes, fz := s.cfg()
	f := rowsFrom{tab: s.tab, q: s.q.Value(), qsort: s.qsort, showRecent: showRecent, showFn: showFn, showSeq: showSeq, showTypes: showTypes, fuzzy: fz,
		redis: s.w.caps.Editor == "redis", sorted: s.w.a.d.Cfg.Sidebar.SortColumns, loads: s.loads, found: s.find.rev, total: s.total,
		objs: first(s.objs), nobjs: len(s.objs), queries: first(s.queries), nqueries: len(s.queries), hist: first(s.hist), nhist: len(s.hist)}
	if s.past != nil {
		f.past, f.npast = first(s.past.hits), len(s.past.hits)
	}
	if s.tab != 0 {
		return f
	}
	f.open, f.cols = setHash(s.open), setHash(s.cols)
	st, conn := s.w.a.d.State, s.w.conn.Name
	f.pins = strings.Join(st.Pinned(conn), "\x00")
	if showRecent {
		f.recent = strings.Join(st.Recent(conn), "\x00")
	}
	for _, g := range st.Groups(conn) {
		f.groups += g.Name + "\x00" + strings.Join(g.Items, "\x00") + "\x01"
	}
	return f
}

// reset empties the list for the database the session is on now: what it shows, and what it is searched for, belong to the
// one before. The schema is the session's, so that a bare name in the editor means the table that is listed.
func (s *sidebar) reset() {
	s.objs, s.total, s.schemas, s.system, s.schema, s.sel, s.top = nil, 0, nil, nil, s.w.sess.CurrentSchema(), 0, 0
	s.q.Set("")
	s.searching = false
}

func newSidebar(w *Workspace) *sidebar {
	return &sidebar{w: w, find: finder{w: w}, loading: true, schema: w.sess.CurrentSchema()}
}

type sidebarLoadedMsg struct {
	seq     int
	objs    []db.Object
	total   int64
	schemas []string
	system  []string
	err     error
}

type dbListMsg struct {
	dbs []string
	err error
}

// prefetchMsg fires when the selection has rested on an object for a moment.
type prefetchMsg struct {
	seq int
	ref db.ObjRef
}

func (s *sidebar) load() tea.Cmd {
	s.marks = nil // marks are keyed schema.name: they must not outlive a reload or a database switch
	s.loading = true
	s.find.stop()
	w, schema, hasSchemas := s.w, s.schema, s.w.caps.Schemas
	lazy, sysOK := w.a.d.Cfg.Sidebar.LazyLoad, w.a.d.Cfg.Sidebar.LoadSystemSchemas
	s.loadSeq++
	seq := s.loadSeq
	// Schemas and objects in parallel; the database list (only used by Open Anything) arrives on
	// its own so it never holds the sidebar back.
	items := w.async(-1, func(ctx context.Context, sess db.Session) tea.Msg {
		m := sidebarLoadedMsg{seq: seq}
		var schemaErr error
		var wg sync.WaitGroup
		if hasSchemas {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if m.schemas, schemaErr = sess.Schemas(ctx); schemaErr == nil && sysOK {
					m.system, schemaErr = db.SystemSchemas(ctx, sess)
				}
			}()
		}
		if !lazy && hasSchemas { // lazy_load = false: every schema's objects up front
			wg.Wait()
			if schemaErr == nil {
				list := m.schemas
				if slices.Contains(m.system, schema) { // of the server's own only the one that is open: they hold thousands of functions
					list = append(slices.Clone(list), schema)
				}
				for _, sc := range list {
					os, err := sess.Objects(ctx, sc)
					if err != nil {
						m.err = err
						break
					}
					m.objs = append(m.objs, os...)
				}
			}
		} else {
			m.objs, m.err = sess.Objects(ctx, schema)
			if f, ok := db.Finder(sess); ok && len(m.objs) >= sess.Caps().ObjectLimit {
				if n, err := f.ObjectTotal(ctx); err != nil {
					m.total = -1
				} else if n > int64(len(m.objs)) {
					m.total = n
				}
			}
		}
		wg.Wait()
		if m.err == nil {
			m.err = schemaErr
		}
		return m
	})
	dbs := w.async(-1, func(ctx context.Context, sess db.Session) tea.Msg {
		names, err := sess.Databases(ctx)
		return dbListMsg{dbs: names, err: err}
	})
	return tea.Batch(items, dbs)
}

func (s *sidebar) handle(msg tea.Msg) tea.Cmd {
	switch m := msg.(type) {
	case sidebarLoadedMsg:
		if m.seq != s.loadSeq {
			return nil // an older load finished after a newer one started
		}
		s.loading = false
		if m.err != nil {
			s.err = errText(m.err)
			return s.w.a.fail(m.err)
		}
		s.colsPending = nil
		at, onRow := s.current()
		s.err, s.objs, s.total, s.schemas, s.system = "", m.objs, m.total, m.schemas, m.system
		s.loads++
		sortObjects(s.objs)
		s.step(0) // rows keeps the cursor on its item, this puts the first load on one
		if was := s.renamed; onRow && was[0] != (db.ObjRef{}) && at.obj.ObjRef == was[0] {
			s.selectRef(was[1])
		}
		s.renamed = [2]db.ObjRef{}
		return tea.Batch(s.fetchMissingCols(), s.findInList()) // expanded tables whose columns a reload dropped; the filter's text on the new list
	case foundMsg:
		return s.found(m)
	case colsMetaMsg:
		delete(s.colsPending, m.ref)
		if m.err != nil && s.cols[objKey(m.ref)] {
			delete(s.cols, objKey(m.ref)) // fold it: "loading columns…" would never end
			return s.w.a.fail(fmt.Errorf("columns of %s: %w", m.ref.Name, m.err))
		}
		return nil
	case dbListMsg:
		if m.err == nil {
			s.dbs = m.dbs
		}
		return nil
	case prefetchMsg:
		return s.prefetch(m)
	case databasesMsg:
		if m.err != nil {
			s.w.a.askDB = false
			return s.w.a.fail(m.err)
		}
		s.dbs = m.dbs
		if s.w.a.askDB {
			s.w.a.askDB = false
			if len(m.dbs) < 2 {
				return nil
			}
		}
		if len(m.dbs) < 2 { // as on the web: nothing to choose
			return s.w.a.say("Only one database here")
		}
		return s.databasePicker(m.dbs)
	case openTargetMsg:
		return s.w.openChecked(m)
	case schemaSetMsg:
		if m.err != nil {
			return s.w.a.fail(m.err)
		}
		s.schema, s.sel, s.top = s.w.sess.CurrentSchema(), 0, 0 // not m.name: a reconnect may have ended meanwhile
		s.w.forgetNames()
		return s.load()
	case dbSwitchedMsg:
		s.w.switching = false
		if m.err != nil {
			return s.w.a.fail(m.err)
		}
		for _, t := range s.w.tabs { // tabs belong to the previous database
			if c, ok := t.(interface{ Close() }); ok {
				c.Close()
			}
		}
		s.w.tabs, s.w.cur, s.w.focusSB = nil, 0, true
		s.w.panes.reset()
		s.w.away = nil
		s.w.shown = s.w.sess.CurrentDatabase()
		s.w.forget(nil)
		s.reset()
		return tea.Batch(s.load(), s.w.a.did("now using %s", m.name))
	}
	if cmd, ok := s.w.handleGlobal(msg); ok {
		return cmd
	}
	return nil
}

// openable is every schema that can be opened from here: the server's own come last.
func (s *sidebar) openable() []string { return slices.Concat(s.schemas, s.system) }

func kindOrder(k db.Kind) int {
	switch k {
	case db.KindTable:
		return 0
	case db.KindView:
		return 1
	case db.KindMatView:
		return 2
	case db.KindFunction:
		return 3
	case db.KindProcedure:
		return 4
	case db.KindSequence:
		return 5
	case db.KindPackage:
		return 6
	case db.KindTrigger:
		return 7
	}
	return 8
}

func objKey(o db.ObjRef) string {
	if o.Kind == db.KindPackage || o.Kind == db.KindTrigger { // Oracle: a trigger can have the name of a table (web: keyOf)
		o.Name += " (" + string(o.Kind) + ")"
	}
	if o.Schema == "" {
		return o.Name
	}
	return o.Schema + "." + o.Name
}

func (s *sidebar) cfg() (showRecent, showFn, showSeq, showTypes bool, fuzzyMode bool) {
	c := s.w.a.d.Cfg.Sidebar
	return c.ShowRecent, c.ShowFunctions && s.w.caps.Functions, c.ShowSequences && s.w.caps.Sequences, c.ShowTypes, c.Matching != "contains"
}

// objStyle colors an object icon by kind so the sections read at a glance: tables in the
// accent, views in the keyword color, code in the number color, the rest dim.
func objStyle(th Theme, k db.Kind) lipgloss.Style {
	switch k {
	case db.KindView, db.KindMatView:
		return th.Keyword
	case db.KindFunction, db.KindProcedure, db.KindPackage, db.KindTrigger:
		return th.Number
	case db.KindSequence, db.KindType:
		return th.Dim
	}
	return th.Accent
}

func objIcon(k db.Kind) string {
	switch k {
	case db.KindView:
		return "◫"
	case db.KindMatView:
		return "◩"
	case db.KindFunction, db.KindProcedure, db.KindPackage, db.KindTrigger:
		return "ƒ"
	case db.KindSequence:
		return "#"
	case db.KindType:
		return "T"
	}
	return "▦"
}

// rows flattens the visible list for the current tab and search text. It is asked for by every frame and several
// times by every key, and building it costs a row per object (a tree per key on Redis): the list built last is
// handed out again while nothing it was built from has changed. Callers read it and do not change it.
func (s *sidebar) rows() []sbRow {
	from := s.rowsFrom()
	if b := &s.built; b.ok && b.from == from && !slices.ContainsFunc(b.meta, func(u metaUsed) bool { return u != metaOf(s.w.meta, u.ref) }) {
		if checkRows {
			meta := slices.Clone(b.meta)
			if fresh := s.buildRows(); !reflect.DeepEqual(fresh, b.rows) {
				panic("ui: the sidebar list changed without anything in rowsFrom changing")
			}
			b.meta = meta
		}
		return b.rows
	}
	at, follow := rowKey{}, s.built.ok && from.tab == s.built.from.tab && from.q == s.built.from.q && from.tab != 2 // the history starts at the newest entry
	if follow && s.sel >= 0 && s.sel < len(s.built.rows) && s.built.rows[s.sel].kind != sbHeader {
		at = rowID(s.built.rows[s.sel])
	}
	s.built.meta = s.built.meta[:0]
	s.built.ok, s.built.from, s.built.rows = true, from, s.buildRows()
	if at != (rowKey{}) { // the list changed around the cursor (an opened table goes to "Recent", above it): it stays on its item
		s.selectID(at)
	}
	return s.built.rows
}

// checkRows makes rows() build the list every time and compare it with the kept one (tests turn it on: something
// the list is built from that rowsFrom leaves out panics there).
var checkRows bool

func (s *sidebar) buildRows() []sbRow {
	q := s.q.Value()
	var out []sbRow
	switch s.tab {
	case 1:
		qs := append([]store.Query(nil), s.queries...)
		if s.qsort != "" {
			store.SortQueries(qs, s.qsort)
		}
		for _, x := range qs {
			if _, ok := matchName(q, x.Name, true); ok {
				out = append(out, sbRow{kind: sbQuery, q: x})
			}
		}
		return out
	case 2:
		list := s.hist
		if s.past != nil && s.past.hits != nil {
			list = s.past.hits
		}
		for _, h := range list {
			if strings.Contains(strings.ToLower(h.SQL), strings.ToLower(q)) {
				out = append(out, sbRow{kind: sbHistory, h: h})
			}
		}
		return out
	}
	showRecent, showFn, showSeq, showTypes, fz := s.cfg()
	visible := func(o db.Object) bool {
		switch o.Kind {
		case db.KindFunction, db.KindProcedure:
			return showFn
		case db.KindSequence:
			return showSeq
		case db.KindType:
			return showTypes
		}
		return true
	}
	if q != "" { // search: one flat list ranked by score
		type sc struct {
			o db.Object
			s int
		}
		var hits []sc
		for _, o := range s.objs {
			if !visible(o) {
				continue
			}
			if score, ok := matchName(q, o.Name, fz); ok || s.find.hits[o.Name] {
				hits = append(hits, sc{o, score})
			}
		}
		sort.SliceStable(hits, func(i, j int) bool { return hits[i].s > hits[j].s })
		for _, h := range hits {
			out = append(out, sbRow{kind: sbObject, obj: h.o})
		}
		return out
	}
	byKey := map[string]db.Object{} // for the stored lists below (pinned, recent, groups), which name objects by key
	for _, o := range s.objs {
		byKey[objKey(o.ObjRef)] = o
	}
	pins := s.w.a.d.State.Pinned(s.w.conn.Name)
	pinned := map[string]bool{}
	if len(pins) > 0 {
		out = append(out, sbRow{kind: sbHeader, text: "★ Pinned"})
		for _, p := range pins {
			if o, ok := s.stored(byKey, p); ok {
				out = append(out, sbRow{kind: sbObject, obj: o, star: true, stored: "pinned"})
				pinned[p] = true
			}
		}
	}
	if showRecent {
		var rec []sbRow
		for _, r := range s.w.a.d.State.Recent(s.w.conn.Name) {
			r = strings.TrimPrefix(r, ".") // kept as schema.name, and this engine has no schemas
			if o, ok := s.stored(byKey, r); ok && !pinned[r] {
				rec = append(rec, sbRow{kind: sbObject, obj: o, stored: "recent"})
			}
		}
		if len(rec) > 0 {
			out = appendSection(out, sbRow{kind: sbHeader, text: "Recent"})
			out = append(out, rec...)
		}
	}
	if s.w.caps.Editor == "redis" {
		if s.open == nil {
			s.open = map[string]bool{}
		}
		out = appendSection(out, sbRow{kind: sbHeader, text: "Keys (" + s.listed() + ")"}) // keytree_test reads this
		s.flattenKeys(buildKeyTree(s.objs), 0, &out)
		return out
	}
	for _, g := range s.w.a.d.State.Groups(s.w.conn.Name) { // custom groups sit above the kind sections
		var rows []sbRow
		for _, k := range g.Items {
			if o, ok := byKey[k]; ok && visible(o) {
				rows = append(rows, sbRow{kind: sbObject, obj: o, star: pinned[k], group: g.Name})
			}
		}
		if len(rows) > 0 {
			out = appendSection(out, sbRow{kind: sbHeader, text: "▣ " + g.Name, count: len(rows)})
			out = append(out, rows...)
		}
	}
	counts := map[db.Kind]int{}
	for _, o := range s.objs {
		if visible(o) {
			counts[o.Kind]++
		}
	}
	section := db.Kind("")
	out = slices.Grow(out, len(s.objs)+2*len(counts))
	for _, o := range s.objs {
		if !visible(o) {
			continue
		}
		if o.Kind != section {
			out = appendSection(out, sbRow{kind: sbHeader, text: sectionTitle[o.Kind], count: counts[o.Kind]})
			section = o.Kind
		}
		out = append(out, sbRow{kind: sbObject, obj: o, star: len(pinned) > 0 && pinned[objKey(o.ObjRef)]})
		out = s.columnRows(out, o)
	}
	return out
}

var sectionTitle = map[db.Kind]string{db.KindTable: "Tables", db.KindView: "Views", db.KindMatView: "Materialized views", db.KindFunction: "Functions",
	db.KindProcedure: "Procedures", db.KindSequence: "Sequences", db.KindPackage: "Packages", db.KindTrigger: "Triggers", db.KindType: "Types"}

// columnRows lists the columns of an expanded table (sidebar.show_columns): fetched when first expanded.
func (s *sidebar) columnRows(out []sbRow, o db.Object) []sbRow {
	if !s.cols[objKey(o.ObjRef)] {
		return out
	}
	cols, ok := s.w.meta[o.ObjRef]
	s.built.meta = append(s.built.meta, metaOf(s.w.meta, o.ObjRef))
	if !ok {
		return append(out, sbRow{kind: sbHeader, text: "   loading columns…"})
	}
	cols = append([]db.Column(nil), cols...)
	if s.w.a.d.Cfg.Sidebar.SortColumns {
		sort.SliceStable(cols, func(i, j int) bool { return strings.ToLower(cols[i].Name) < strings.ToLower(cols[j].Name) })
	}
	for _, c := range cols {
		out = append(out, sbRow{kind: sbColumn, obj: o, label: c.Name, text: c.Type, depth: 1})
	}
	return out
}

// toggleColumns expands or folds the columns under the selected table.
func (s *sidebar) toggleColumns() tea.Cmd {
	r, ok := s.current()
	if !ok || r.kind != sbObject || !s.w.a.d.Cfg.Sidebar.ShowColumns {
		return nil
	}
	switch r.obj.Kind {
	case db.KindTable, db.KindView, db.KindMatView:
	default:
		return nil
	}
	if s.cols == nil {
		s.cols = map[string]bool{}
	}
	k := objKey(r.obj.ObjRef)
	s.cols[k] = !s.cols[k]
	if _, cached := s.w.meta[r.obj.ObjRef]; !s.cols[k] || cached {
		return nil
	}
	return s.fetchCols(r.obj.ObjRef)
}

// fetchCols loads the columns of ref for the expanded view (one fetch per table at a time).
func (s *sidebar) fetchCols(ref db.ObjRef) tea.Cmd {
	if s.colsPending[ref] {
		return nil
	}
	if s.colsPending == nil {
		s.colsPending = map[db.ObjRef]bool{}
	}
	s.colsPending[ref] = true
	caps := s.w.caps
	return s.w.async(-1, func(ctx context.Context, sess db.Session) tea.Msg {
		cols, err := fetchColumns(ctx, sess, caps, ref)
		return colsMetaMsg{ref: ref, cols: cols, err: err}
	})
}

// fetchMissingCols re-requests the columns of every expanded table whose metadata was dropped
// (a commit or a reload clears it), so the rows never stay on "loading columns…".
func (s *sidebar) fetchMissingCols() tea.Cmd {
	if len(s.cols) == 0 { // nothing expanded: no key to build for every object after every key press
		return nil
	}
	var cmds []tea.Cmd
	for _, o := range s.objs {
		if !s.cols[objKey(o.ObjRef)] {
			continue
		}
		if _, ok := s.w.meta[o.ObjRef]; !ok {
			cmds = append(cmds, s.fetchCols(o.ObjRef))
		}
	}
	return tea.Batch(cmds...)
}

// rowKey names a row independent of its position: the item, and the section it is listed in (a table can be in several).
type rowKey struct {
	item struct {
		kind              sbKind
		ref               db.ObjRef
		col, path, q, his string
	}
	stored, group string
}

func rowID(r sbRow) (k rowKey) {
	k.item.kind, k.item.ref, k.item.path, k.item.q, k.item.his = r.kind, r.obj.ObjRef, r.path, r.q.Path, r.h.ID
	if r.kind == sbColumn { // of a key in the tree it is only how much of the name is drawn
		k.item.col = r.label
	}
	k.stored, k.group = r.stored, r.group
	return k
}

// selectedID is the identity of the selected row (the zero value when none).
func (s *sidebar) selectedID() rowKey {
	if r, ok := s.current(); ok {
		return rowID(r)
	}
	return rowKey{}
}

// selectID moves the cursor onto the row with that identity, else onto the same item in another section (the last one:
// the full lists are at the end), else onto the nearest selectable row.
func (s *sidebar) selectID(id rowKey) {
	if id != (rowKey{}) {
		other := -1
		for i, r := range s.rows() {
			if r.kind == sbHeader {
				continue
			}
			if k := rowID(r); k == id {
				s.sel = i
				return
			} else if k.item == id.item {
				other = i
			}
		}
		if other >= 0 {
			s.sel = other
			return
		}
	}
	s.step(0)
}

// selectRef moves the cursor onto ref, if the list has it: in the list of its kind, else in a section above. A server
// that folds names may have stored it in another case.
func (s *sidebar) selectRef(ref db.ObjRef) {
	for _, same := range []func(a, b string) bool{func(a, b string) bool { return a == b }, strings.EqualFold} {
		at := -1
		for i, r := range s.rows() {
			if r.kind == sbObject && r.obj.Kind == ref.Kind && r.obj.Schema == ref.Schema && same(r.obj.Name, ref.Name) {
				at = i
			}
		}
		if at >= 0 {
			s.sel = at
			return
		}
	}
}

// appendSection adds a section header, after a blank spacer row when a section came before it.
// The spacer is a header too, so the cursor skips it.
func appendSection(out []sbRow, h sbRow) []sbRow {
	if len(out) > 0 {
		out = append(out, sbRow{kind: sbHeader})
	}
	return append(out, h)
}

func (s *sidebar) current() (sbRow, bool) {
	rows := s.rows()
	if s.sel >= 0 && s.sel < len(rows) && rows[s.sel].kind != sbHeader {
		return rows[s.sel], true
	}
	return sbRow{}, false
}

// step moves the selection by d rows, skipping headers; d==0 snaps onto the nearest item at or after sel.
func (s *sidebar) step(d int) {
	rows := s.rows()
	if d == 0 {
		d = 1
		if s.sel >= 0 && s.sel < len(rows) && rows[s.sel].kind != sbHeader {
			return
		}
		for i := s.sel; i >= 0 && i < len(rows); i++ {
			if rows[i].kind != sbHeader {
				s.sel = i
				return
			}
		}
		return
	}
	for i := s.sel + d; i >= 0 && i < len(rows); i += d {
		if rows[i].kind != sbHeader {
			s.sel = i
			return
		}
	}
}

func (s *sidebar) switchTab(t int) tea.Cmd {
	s.tab, s.sel, s.top = t, 0, 0
	s.clearFilter()
	s.searching = false
	var cmd tea.Cmd
	switch t {
	case 1:
		s.queries, cmd = s.w.a.queries, s.w.a.readQueries()
	case 2:
		cmd = s.readHistory()
	}
	s.step(0)
	return cmd
}

func (s *sidebar) input(msg tea.Msg) tea.Cmd {
	return tea.Batch(s.handleInput(msg), s.fetchMissingCols())
}

func (s *sidebar) handleInput(msg tea.Msg) tea.Cmd {
	if s.searching {
		if k, ok := msg.(tea.KeyPressMsg); ok {
			switch k.Keystroke() {
			case "esc":
				id := s.selectedID() // sel indexes the filtered list: keep the same item selected
				s.searching = false
				s.clearFilter()
				s.selectID(id)
				return nil
			case "enter":
				s.searching = false
				return nil
			case "down":
				s.step(1)
				return nil
			case "up":
				s.step(-1)
				return nil
			}
		}
		if s.q.Handle(msg) {
			s.sel, s.top = 0, 0
			s.step(0)
			return s.findInList()
		}
		return nil
	}
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return nil
	}
	before := s.sel
	cmd := s.key(keymap.FromMsg(k))
	if s.sel != before {
		return tea.Batch(cmd, s.schedulePrefetch())
	}
	return cmd
}

// schedulePrefetch loads the column metadata of the highlighted table once the cursor rests on it,
// so pressing Enter only has to fetch rows. Only metadata: rows of an expensive view are never
// queried just because the cursor passed over it.
func (s *sidebar) schedulePrefetch() tea.Cmd {
	r, ok := s.current()
	if !ok || r.kind != sbObject || s.w.a.d.NoTimers {
		return nil
	}
	switch r.obj.Kind {
	case db.KindTable, db.KindView, db.KindMatView:
	default:
		return nil
	}
	if _, cached := s.w.meta[r.obj.ObjRef]; cached {
		return nil
	}
	s.prefetchSeq++
	seq, ref, id, gen := s.prefetchSeq, r.obj.ObjRef, s.w.id, s.w.gen
	return tea.Tick(150*time.Millisecond, func(time.Time) tea.Msg { return wsMsg{ws: id, tab: -1, gen: gen, msg: prefetchMsg{seq: seq, ref: ref}} })
}

func (s *sidebar) prefetch(m prefetchMsg) tea.Cmd {
	if m.seq != s.prefetchSeq { // the cursor moved on
		return nil
	}
	if _, cached := s.w.meta[m.ref]; cached {
		return nil
	}
	caps := s.w.caps
	return s.w.async(-1, func(ctx context.Context, sess db.Session) tea.Msg {
		cols, err := fetchColumns(ctx, sess, caps, m.ref)
		return colsMetaMsg{ref: m.ref, cols: cols, err: err}
	})
}

func (s *sidebar) key(k string) tea.Cmd {
	switch k {
	case "down", "j":
		s.step(1)
	case "up", "k":
		s.step(-1)
	case "pgdown":
		for i := 0; i < 10; i++ {
			s.step(1)
		}
	case "pgup":
		for i := 0; i < 10; i++ {
			s.step(-1)
		}
	case "home", "g":
		s.sel = 0
		s.step(0)
	case "end", "G":
		s.sel = len(s.rows()) - 1
	case "/":
		s.searching = true
	case "esc":
		s.clearFilter()
		s.marks = nil
	case "1":
		return s.switchTab(0)
	case "2":
		return s.switchTab(1)
	case "3":
		return s.switchTab(2)
	case "tab": // T-P3-12: Tab cycles the sidebar tabs too
		return s.switchTab((s.tab + 1) % 3)
	case "right", "l":
		if r, ok := s.current(); ok && r.kind == sbFolder {
			s.open[r.path] = true
			return nil
		}
		return s.activate(false)
	case "left", "h":
		if r, ok := s.current(); ok && r.kind == sbFolder && r.open {
			s.open[r.path] = false
		}
	case "space":
		if r, ok := s.current(); ok && r.kind == sbFolder {
			s.open[r.path] = !s.open[r.path]
		} else if ok && r.kind == sbObject {
			return s.toggleColumns()
		}
	case "enter":
		return s.activate(false)
	case "o":
		return s.activate(true)
	case "m":
		return s.menu()
	case "+":
		return s.newMenu()
	case "p":
		return s.togglePin()
	case "N":
		return s.w.newTableDialog()
	case "s":
		return s.pickSchema()
	case "r":
		return s.load()
	case "S":
		return s.sortOrSave()
	case "i":
		return s.importFile()
	case "f":
		return s.openFile()
	}
	return nil
}

func (s *sidebar) activate(newTab bool) tea.Cmd {
	r, ok := s.current()
	if !ok {
		return nil
	}
	switch r.kind {
	case sbFolder:
		if r.hasObj && !newTab { // a key that is also a prefix: Enter opens it, h/l fold
			return s.w.openObject(r.obj.ObjRef, false)
		}
		s.open[r.path] = !s.open[r.path]
	case sbObject, sbColumn:
		return s.w.openObject(r.obj.ObjRef, newTab)
	case sbQuery:
		return s.w.openSaved(r.q)
	case sbHistory:
		return s.w.newQueryTab(r.h.SQL)
	}
	return nil
}

func (s *sidebar) togglePin() tea.Cmd {
	r, ok := s.current()
	if !ok || r.kind != sbObject {
		return nil
	}
	on, err := s.w.a.d.State.TogglePin(s.w.conn.Name, objKey(r.obj.ObjRef))
	if err != nil {
		return s.w.a.fail(err)
	}
	if on {
		return s.w.a.did("pinned %s", r.obj.Name)
	}
	return s.w.a.did("unpinned %s", r.obj.Name)
}

func (s *sidebar) pickSchema() tea.Cmd {
	if !s.w.caps.Schemas {
		return nil
	}
	var items []pickItem
	for _, sc := range s.openable() {
		d := ""
		if slices.Contains(s.system, sc) {
			d = "system"
		}
		if sc == s.schema {
			d = "current"
		}
		items = append(items, pickItem{Label: sc, Detail: d, Value: sc})
	}
	s.w.a.push(&pickerDlg{title: "Schema", filter: true, items: items, sel: itemAt(items, s.schema), onPick: func(it pickItem, _ bool) tea.Cmd {
		return s.w.useSchema(it.Value.(string))
	}})
	return nil
}

func (s *sidebar) action(name string) (bool, tea.Cmd) {
	switch name {
	case "sidebar_search":
		s.searching = true
		return true, nil
	case "delete_item":
		return true, s.adminOp(db.OpDropObject)
	case "truncate":
		return true, s.adminOp(db.OpTruncate)
	case "mark":
		return true, s.toggleMark()
	case "new_schema":
		return true, s.newSchema()
	}
	return false, nil
}

// menu is the item context menu.
func (s *sidebar) menu() tea.Cmd {
	r, ok := s.current()
	if !ok {
		return nil
	}
	if r.kind == sbQuery {
		return s.queryMenu(r.q)
	}
	if r.kind == sbHistory {
		return s.historyMenu(r.h)
	}
	if r.kind != sbObject {
		return nil
	}
	return s.objectMenu(r)
}

// databasePicker lists databases: Enter opens one, Ctrl/Alt+Enter opens its menu (open, rename, drop).
func (s *sidebar) databasePicker(dbs []string) tea.Cmd {
	cur := s.w.sess.CurrentDatabase()
	noun := s.w.caps.DatabaseNoun
	var items []pickItem
	hint := "Enter: open   Esc: cancel"
	if !s.w.caps.NoDatabases {
		if !s.w.caps.NoNewDB {
			items = append(items, pickItem{Label: "＋ New " + noun + "…", Value: "\x00new"})
		}
		hint = "Enter: open   Ctrl/Alt+Enter: rename or drop   Esc: cancel"
	}
	for _, d := range dbs {
		mark := ""
		if d == cur {
			mark = "current"
		}
		items = append(items, pickItem{Label: d, Detail: mark, Value: d})
	}
	s.w.a.push(&pickerDlg{title: "Open " + noun, filter: true, items: items, sel: itemAt(items, cur), hint: hint,
		onPick: func(it pickItem, ctrl bool) tea.Cmd {
			name := it.Value.(string)
			switch {
			case name == "\x00new":
				return s.newDatabase()
			case ctrl:
				return s.databaseMenu(name)
			}
			return s.w.openDatabase(name)
		}})
	return nil
}

func (s *sidebar) newDatabase() tea.Cmd {
	if no, ok := s.w.refused("new_database"); ok {
		return no
	}
	noun := s.w.caps.DatabaseNoun
	mongo := s.w.caps.Dialect == "mongo"
	s.w.a.push(newForm("New "+noun, []formField{
		{Key: "name", Label: "Name", Kind: fText},
		{Key: "collection", Label: "First collection", Kind: fText, Show: func(map[string]string) bool { return mongo }},
		{Key: "encoding", Label: "Encoding", Kind: fText, Show: func(map[string]string) bool { return s.w.caps.Dialect == "postgres" || s.w.caps.Dialect == "mysql" }},
		{Key: "collation", Label: "Collation", Kind: fText, Show: func(map[string]string) bool { return s.w.caps.Dialect == "postgres" || s.w.caps.Dialect == "mysql" }},
		{Key: "strategy", Label: "Replication strategy", Kind: fText, Value: "SimpleStrategy", Show: func(map[string]string) bool { return s.w.caps.Dialect == "cql" }},
		{Key: "replication", Label: "Replication (factor, or dc1:3,dc2:2)", Kind: fText, Value: "1", Show: func(map[string]string) bool { return s.w.caps.Dialect == "cql" }},
	}, func(v map[string]string) tea.Cmd {
		name := strings.TrimSpace(v["name"])
		if name == "" {
			return s.w.a.fail(fmt.Errorf("a %s needs a name", noun))
		}
		return s.databaseAdmin(db.OpCreateDatabase, name, map[string]string{"encoding": v["encoding"], "collation": v["collation"], "strategy": v["strategy"], "replication": v["replication"], "collection": strings.TrimSpace(v["collection"])}, "created")
	}).checked(func(v map[string]string) error {
		if mongo && strings.TrimSpace(v["collection"]) == "" {
			return errors.New("MongoDB makes a database with its first collection: name one")
		}
		return nil
	}))
	return nil
}

func (s *sidebar) databaseAdmin(op db.AdminOp, name string, opts map[string]string, done string) tea.Cmd {
	return s.w.planAdmin(op, db.ObjRef{Name: name}, opts, func(err error) tea.Cmd {
		if err != nil {
			return nil
		}
		return tea.Batch(s.w.a.did("%s %s", name, done), s.w.pickDatabase())
	})
}

type scriptMsg struct {
	text string
	err  error
}

func (s *sidebar) adminOp(op db.AdminOp) tea.Cmd {
	if s.w.caps.NoDrop {
		return s.w.cannot("drop or truncate tables")
	}
	var ref db.ObjRef
	if refs := s.markedRefs(); len(refs) > 1 { // marked tables win over the one under the cursor
		return s.adminMany(op, refs)
	} else if len(refs) == 1 { // asked by its name, not as "1 table": a search may hide it
		ref = refs[0]
	} else if r, ok := s.current(); ok && r.kind == sbObject {
		ref = r.obj.ObjRef
	} else {
		return nil
	}
	if no, ok := s.w.systemTable(ref); ok {
		return no
	}
	if slices.Contains(s.w.caps.NoDropKinds, ref.Kind) { // the menu does not offer it, a key still comes here
		return s.w.cannot(string(op) + " a " + string(ref.Kind))
	}
	opts := map[string]string{}
	run := func() tea.Cmd {
		return s.w.planAdmin(op, ref, opts, func(err error) tea.Cmd {
			if err != nil {
				return nil
			}
			s.marks = nil
			return tea.Batch(s.w.closeTabsFor(ref, op == db.OpDropObject), s.load(), s.w.a.did("%s %s done", op, ref.Name))
		})
	}
	verb := map[db.AdminOp]string{db.OpDropObject: "Delete", db.OpTruncate: "Truncate"}[op]
	f := newForm(verb+" "+ref.Name+"?", []formField{
		{Key: "cascade", Label: "Cascade", Kind: fBool, Value: "false", Show: func(map[string]string) bool { return s.w.caps.CanCascade(ref.Kind) }},
		{Key: "restart", Label: "Restart identity", Kind: fBool, Value: "false", Show: func(map[string]string) bool { return op == db.OpTruncate && s.w.caps.Dialect == "postgres" }},
		{Key: "warn", Label: "", Kind: fLabel, Value: s.w.onPlace(ref) + s.w.lostNote(ref) + "This cannot be undone. Type the name to confirm."},
		{Key: "confirm", Label: "Type its name", Kind: fText},
	}, func(v map[string]string) tea.Cmd {
		opts["cascade"], opts["restart_identity"] = v["cascade"], v["restart"]
		return run()
	})
	f.validate = func(v map[string]string) error {
		if v["confirm"] != ref.Name {
			return fmt.Errorf("type “%s” to confirm", ref.Name)
		}
		return nil
	}
	f.idx = 3 // start on the confirmation field
	f.submit = "Enter: " + strings.ToLower(verb)
	s.w.a.push(f)
	return nil
}

func (s *sidebar) cloneDialog(ref db.ObjRef) tea.Cmd {
	if s.w.caps.NoDesign {
		return s.w.cannot("clone tables")
	}
	if no, ok := s.w.systemTable(ref); ok {
		return no
	}
	withData := "true"
	if s.w.caps.Dialect == "cql" { // Cassandra cannot copy rows: default to structure only
		withData = "false"
	}
	s.w.a.push(newForm("Clone "+ref.Name, []formField{
		{Key: "new_name", Label: "New name", Kind: fText, Value: ref.Name + "_clone"},
		{Key: "with_data", Label: "Duplicate content", Kind: fBool, Value: withData},
		{Kind: fLabel, Value: s.w.caps.CloneNote, Show: func(map[string]string) bool { return s.w.caps.CloneNote != "" }},
	}, func(v map[string]string) tea.Cmd {
		return s.w.planAdmin(db.OpClone, ref, map[string]string{"new_name": v["new_name"], "with_data": v["with_data"]}, func(err error) tea.Cmd {
			if err != nil {
				return nil
			}
			return s.load()
		})
	}))
	return nil
}

func (s *sidebar) renameDialog(ref db.ObjRef) tea.Cmd {
	if s.w.caps.NoDesign {
		return s.w.cannot("rename tables")
	}
	if no, ok := s.w.systemTable(ref); ok {
		return no
	}
	s.w.a.push(newForm("Rename "+ref.Name, []formField{{Key: "new_name", Label: "New name", Kind: fText, Value: ref.Name}},
		func(v map[string]string) tea.Cmd {
			run := func() tea.Cmd {
				return s.w.planAdmin(db.OpRenameObject, ref, map[string]string{"new_name": v["new_name"]}, func(err error) tea.Cmd {
					if err != nil {
						return nil
					}
					to := ref
					to.Name = v["new_name"]
					s.renamed = [2]db.ObjRef{ref, to}
					return tea.Batch(s.w.closeTabsFor(ref, true), s.load())
				})
			}
			if s.w.applying { // it is refused: no reason to ask about edits
				return s.w.a.say("%s", s.w.sending())
			}
			if s.w.dirtyTables(ref) > 0 { // the tab closes with the old name
				s.w.a.push(&confirmDlg{title: "Discard pending changes in the tab(s) being closed?", lines: []string{"Renaming " + ref.Name + " closes its tab; its pending edits will be lost."}, yes: "Discard", danger: true, onYes: run})
				return nil
			}
			return run()
		}))
	return nil
}

// closeTabsFor closes the tabs of a dropped or renamed table; after a truncate they stay and load again.
func (w *Workspace) closeTabsFor(ref db.ObjRef, closeThem bool) tea.Cmd {
	w.forget(&ref) // its structure (or existence) just changed
	var cmds []tea.Cmd
	for i := len(w.tabs) - 1; i >= 0; i-- {
		if t, ok := w.tabs[i].(*tableTab); ok && t.ref == ref {
			if closeThem {
				w.closeTab(i)
				continue
			}
			t.toPage(0, nil)
			t.dropRowEdits()
			cmds = append(cmds, t.load())
		}
	}
	return tea.Batch(cmds...)
}

// title is the sidebar's tab strip, set into the frame's top edge like the main pane's tabs. When the
// strip is wider than maxW the idle tabs shrink to their digit, so no label is cut off with "…".
func (s *sidebar) title(th Theme, maxW int, focused bool) string {
	if !focused { // like the main tab bar: the active tab dims while the keys go elsewhere
		th.TabActive = th.TabActive.Faint(true)
	}
	items := []string{"1 Objects", "2 Queries", "3 History"} // the digits switch tabs (T-P3-12)
	if full := th.segmented(items, nil, s.tab); width(full) <= maxW {
		return full
	}
	digits := ""
	for i := range items {
		if i != s.tab {
			digits += " " + items[i][:1]
			items[i] = items[i][:1]
		}
	}
	if compact := th.segmented(items, nil, s.tab); width(compact) <= maxW {
		return compact
	}
	return th.TabActive.Render(" "+items[s.tab]+" ") + th.Dim.Render(digits) // narrowest: the other digits as plain text
}

// tabAt is the sidebar tab drawn at cell x of the title (-1 for none). Every form of the title shows each tab's digit.
func (s *sidebar) tabAt(x, maxW int) int {
	title := stripANSI(s.title(s.w.a.th, maxW, true))
	if x < 0 || x >= len(title) {
		return -1
	}
	for i := min(x+1, len(title)-1); i >= 0; i-- { // the blank before a digit belongs to it, too
		if t := strings.IndexByte("123", title[i]); t >= 0 {
			return t
		}
	}
	return -1
}

func (s *sidebar) hint(th Theme) string {
	if s.searching {
		return th.chips(searchKeys...)
	}
	switch s.tab {
	case 1:
		return th.chips("↵", "open", "S", "sort", "i", "import .sql", "f", "open file")
	case 2:
		return th.chips("↵", "open", "S", "save as", "i", "import")
	}
	if len(s.marks) > 0 {
		return th.chips(fmt.Sprint(len(s.marks)), "marked", "↵", "open", "m", "menu")
	}
	return th.chips("↵", "open", "/", "find", "m", "menu")
}

func (s *sidebar) view(th Theme, W, H int, focused bool) string {
	var head []string
	where := s.w.sess.CurrentDatabase()
	if s.w.caps.Schemas {
		where += "." + s.schema
	}
	where = oneLine(where)
	switch {
	case s.searching || s.q.Value() != "":
		head = append(head, " "+th.Accent.Render("/")+" "+s.q.View(W-4, th, s.searching))
	case s.tab == 0 && s.w.caps.Schemas:
		hint := "  s switch schema"
		for _, h := range []string{hint, "  s schema", ""} { // the shortest hint that fits, rather than a cut one
			if hint = h; width(where)+1+width(h) <= W {
				break
			}
		}
		head = append(head, fit(" "+th.Bold.Render(where)+th.Dim.Render(hint), W))
	case s.tab == 0:
		head = append(head, fit(" "+th.Bold.Render(where), W))
	case s.tab == 1:
		head = append(head, fit(" "+th.Bold.Render("Saved queries")+th.Dim.Render(fmt.Sprintf(" · %d", len(s.queries))), W))
	default:
		head = append(head, fit(" "+th.Bold.Render(s.w.conn.Name)+th.Dim.Render("  newest first"), W))
	}
	head = append(head, fit(s.cutNote(th), W))
	rows := s.rows()
	listH := max(1, H-len(head))
	s.sel = clamp(s.sel, 0, max(0, len(rows)-1))
	if s.sel < s.top {
		s.top = s.sel
	}
	if s.sel >= s.top+listH {
		s.top = s.sel - listH + 1
	}
	pk := s.w.a.d.Keys.ShownAnywhere // for the empty-state chips
	var body []string
	switch {
	case s.loading:
		body = append(body, th.Warn.Render(" "+s.w.a.spinner())+th.Dim.Render(" loading…"))
	case s.err != "":
		body = append(body, " "+th.Err.Bold(true).Render("✗ Could not load"))
		for _, l := range wordWrap(s.err, max(8, W-3)) {
			body = append(body, "   "+l)
		}
		body = append(body, "", " "+th.chips("r", "reload"))
	case len(rows) == 0 && (s.find.busy || s.past.running()):
	case len(rows) == 0 && s.q.Value() != "":
		body = append(body, th.Dim.Render(" Nothing matches"), "", " "+th.chips("Esc", "clear search"))
	case len(rows) == 0 && s.tab == 1:
		body = append(body, th.Dim.Render(" No saved queries yet"), "", " "+th.chips(pk("new_query_tab"), "new query"),
			" "+th.Dim.Render("then ")+th.chip(pk("add_to_queries"))+th.Dim.Render(" saves it"))
	case len(rows) == 0 && s.tab == 2:
		body = append(body, th.Dim.Render(" Nothing run yet"), "", " "+th.chips(pk("new_query_tab"), "new query"))
	case len(rows) == 0:
		body = append(body, th.Dim.Render(" Nothing here yet"), "", " "+th.chips("N", "new table"))
	}
	for i := s.top; i < min(len(rows), s.top+listH) && len(body) < listH; i++ {
		r := rows[i]
		var line string
		switch r.kind {
		case sbHeader:
			count := ""
			if r.count > 0 {
				count = th.Dim.Render(fmt.Sprintf(" · %d", r.count))
			}
			line = fit(" "+th.Section.Render(oneLine(r.text))+count, W)
		case sbObject:
			mark := " "
			if r.star {
				mark = th.Warn.Render("★")
			}
			if s.marks[objKey(r.obj.ObjRef)] {
				mark = th.OK.Render("✓")
			}
			detail := ""
			if r.obj.Detail != "" {
				detail = th.Dim.Render(" " + oneLine(r.obj.Detail))
			}
			name := r.obj.Name
			if r.label != "" {
				name = r.label
			}
			open, st := " ", lipgloss.NewStyle()
			if t, ok := s.w.tab().(*tableTab); ok && t.ref == r.obj.ObjRef { // the table the focused tab shows, as the web sidebar marks it
				open, st = th.Accent.Render("▎"), st.Bold(true)
			}
			if hex := s.itemColour(r.obj.ObjRef); hex != "" { // "Set colour…" (shared with the diagram)
				st = st.Foreground(lipgloss.Color(hex))
			}
			name = st.Render(oneLine(name))
			arrow := ""
			if s.w.a.d.Cfg.Sidebar.ShowColumns && kindOrder(r.obj.Kind) <= kindOrder(db.KindMatView) {
				arrow = th.Dim.Render("▸ ")
				if s.cols[objKey(r.obj.ObjRef)] {
					arrow = th.Dim.Render("▾ ")
				}
			}
			if !s.w.a.d.Cfg.Sidebar.LazyLoad && r.obj.Schema != "" && s.w.caps.Schemas {
				name += th.Dim.Render(" " + oneLine(r.obj.Schema))
			}
			line = fit(open+strings.Repeat("  ", r.depth)+mark+arrow+objStyle(th, r.obj.Kind).Render(objIcon(r.obj.Kind))+" "+name+detail, W)
		case sbColumn:
			line = fit("     "+th.Dim.Render("· ")+oneLine(r.label)+th.Dim.Render("  "+oneLine(r.text)), W)
		case sbFolder:
			arrow := "▸"
			if r.open {
				arrow = "▾"
			}
			line = fit(" "+strings.Repeat("  ", r.depth)+th.Accent.Render(arrow)+" "+oneLine(r.text)+th.Dim.Render(fmt.Sprintf("  %d", r.count)+map[bool]string{true: "+"}[s.cut()]), W)
		case sbQuery:
			name := th.Bold.Render(r.q.Name)
			if r.q.Folder != "" {
				name = th.Dim.Render(r.q.Folder+"/") + name
			}
			kw := ""
			if len(r.q.Keywords) > 0 {
				kw = th.Dim.Render("  " + strings.Join(r.q.Keywords, ", "))
			}
			icon := th.Accent.Render("≡")
			if r.q.Shared {
				icon = th.Dim.Render("⇄")
			}
			line = fit(" "+icon+" "+name+kw, W)
		case sbHistory:
			when := r.h.Time.Format("Jan 02")
			if r.h.Time.Format(time.DateOnly) == time.Now().Format(time.DateOnly) { // today: the time is enough
				when = r.h.Time.Format("15:04")
			}
			unknown := ""
			if r.h.Unknown { // a commit the server did not confirm
				unknown = th.Warn.Render("? ")
			} else if r.h.Partial { // the rest of its commit failed
				unknown = th.Warn.Render("½ ")
			}
			if db := s.w.sess.CurrentDatabase(); r.h.Database != "" && r.h.Database != db { // the list is of the connection
				unknown += th.Dim.Render(r.h.Database + ": ")
			}
			line = fit(" "+th.Dim.Render(fit(when, 6))+" "+unknown+strings.Join(strings.Fields(r.h.SQL), " "), W)
		}
		if i == s.sel && r.kind != sbHeader {
			st := th.SelRow
			if !focused {
				st = th.SelBlur
			}
			line = st.Render(stripANSI(line))
		}
		body = append(body, line)
	}
	return onBackground(th.SidebarBG, padLines(append(head, body...), W, H)) // sidebar_bg theme key
}

// onBackground joins lines that hold styled pieces on the background of st. Each piece ends with a reset, which ends the background too: it is set again there.
func onBackground(st lipgloss.Style, lines []string) string {
	on, _, _ := strings.Cut(st.Render("x"), "x")
	if on == "" {
		return strings.Join(lines, "\n")
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = on + strings.ReplaceAll(l, ansi.ResetStyle, ansi.ResetStyle+on) + ansi.ResetStyle
	}
	return strings.Join(out, "\n")
}

// insertIntoEditor types sql at the cursor of the current SQL editor; with none open it opens one holding sql.
func (w *Workspace) insertIntoEditor(sql string) tea.Cmd {
	t, ok := w.tab().(*queryTab)
	if !ok {
		return w.newQueryTab(sql)
	}
	t.ed.Insert(sql)
	w.focusSB = false
	return t.afterEdit()
}

// renameQuery asks for a saved query's new name; the folder stays.
func (s *sidebar) renameQuery(q store.Query) tea.Cmd {
	s.w.a.push(newForm("Rename "+q.Name, []formField{{Key: "name", Label: "New name", Kind: fText, Value: q.Name}}, func(v map[string]string) tea.Cmd {
		name := strings.TrimSpace(v["name"])
		if name == "" || name == q.Name {
			return nil
		}
		var nq store.Query
		st := s.w.a.d.Queries
		// open editors keep auto-saving into the renamed file; until it is there they hold their saves back
		var open []*queryTab
		for _, tb := range s.w.tabs {
			if qt, ok := tb.(*queryTab); ok && qt.savedAs == q.Path {
				qt.savedAs, open = "", append(open, qt)
			}
		}
		return s.w.a.queriesDo("the saved query "+name, func() error {
			var err error
			nq, err = st.Rename(q.Path, q.Folder, name)
			if errors.Is(err, store.ErrExists) {
				return fmt.Errorf("a saved query named %q already exists", name)
			}
			return err
		}, func(err error) tea.Cmd {
			to := nq.Path
			if err != nil {
				to = q.Path
			}
			cmds := []tea.Cmd{nil}
			for _, qt := range open {
				if qt.savedAs == "" {
					qt.savedAs = to
					cmds = append(cmds, qt.autoSave())
				}
			}
			if err != nil {
				cmds[0] = s.w.a.fail(err)
			} else {
				cmds[0] = s.w.a.did("renamed to %s", nq.Name)
			}
			return tea.Batch(cmds...)
		})
	}))
	return nil
}

// addHistoryToQueries is the save-query dialog of the editor, pre-filled with a history entry's SQL.
func (s *sidebar) addHistoryToQueries(sql string) tea.Cmd {
	s.w.a.push(newForm("Add to saved queries", []formField{
		{Key: "name", Label: "Name", Kind: fText},
		{Key: "keywords", Label: "Keywords", Kind: fText},
		{Key: "folder", Label: "Folder", Kind: fText},
	}, func(v map[string]string) tea.Cmd {
		var kws []string
		for _, k := range strings.Split(v["keywords"], ",") {
			if k = strings.TrimSpace(k); k != "" {
				kws = append(kws, k)
			}
		}
		folder := strings.Trim(v["folder"], "/ ")
		return s.w.a.ifNoQuery(folder, v["name"], func() tea.Cmd {
			return s.w.a.saveQuery(folder, v["name"], kws, sql, nil)
		})
	}).checked(savedQueryName))
	return nil
}
