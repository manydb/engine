// menus.go: Context menus built from internal/menus: grid, filter bar, results, sidebar, tabs, welcome and columns.

package ui

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/menus"
	"manydb/internal/querybuild"
	"manydb/internal/store"
)

// gridMenu is right click on a data tab cell: menus.Grid.
func (t *tableTab) gridMenu() tea.Cmd {
	t.ws.focusSB, t.ws.focusDetail = false, false
	t.ws.a.pushMenu("Cell menu", menus.Grid, menus.Env{Editable: t.grid.Editable, Caps: capsMap(t.ws.caps)}, func(it menus.Item) tea.Cmd { return t.ws.a.run(it.Action) })
	return nil
}

// filterBarMenu is right click on the filter bar: menus.FilterBar. Add filter opens the bar on a new row.
func (t *tableTab) filterBarMenu() tea.Cmd {
	t.ws.a.pushMenu("Filters", menus.FilterBar, menus.Env{}, func(it menus.Item) tea.Cmd {
		if it.Action == "filter_add" {
			if !t.showFilters {
				t.openFilters()
			}
			t.filters.Filters = append(t.filters.Filters, t.defaultFilter())
			t.fb.sel, t.fb.focus, t.fb.field = len(t.filters.Filters)-1, true, ffValue
			t.syncEdit()
			return nil
		}
		return t.ws.a.run(it.Action)
	})
	return nil
}

// resultMenu is right click on a query result: menus.Result.
func (t *queryTab) resultMenu() tea.Cmd {
	rv := t.curResult()
	if rv == nil {
		return t.ws.a.say("nothing here: run a query first")
	}
	t.focusResults = true
	editable := t.editableResult() != nil
	list := menus.Result
	if t.rowsAway() != "" { // only what works on the chart or the message
		list = slices.DeleteFunc(slices.Clone(list), func(it menus.Item) bool { return onRows[it.Action] })
	}
	t.ws.a.pushMenu("Result menu", list, menus.Env{Editable: editable}, func(it menus.Item) tea.Cmd {
		switch it.Action {
		case "pin":
			rv.pinned = !rv.pinned
			return t.ws.a.did("%s %s", rv.title, map[bool]string{true: "pinned: it stays when you run again", false: "unpinned"}[rv.pinned])
		case "add_to_board":
			if rv.raw == nil {
				return t.ws.a.say("nothing to chart: this result has no rows")
			}
			return t.ws.addToBoard(rv)
		}
		return t.ws.a.run(it.Action)
	})
	return nil
}

// capsMap names the capability booleans the way menus.Item.When does ("Triggers" for "cap:Triggers").
func capsMap(c db.Capabilities) map[string]bool {
	out := map[string]bool{}
	v := reflect.ValueOf(c)
	for i := 0; i < v.NumField(); i++ {
		if v.Field(i).Kind() == reflect.Bool {
			out[v.Type().Field(i).Name] = v.Field(i).Bool()
		}
	}
	out["QueryBuilder"] = querybuild.Supported(c.Dialect)
	return out
}

// cannot answers an action the engine has no way to do; the menus do not offer it, a key still reaches it.
func (w *Workspace) cannot(what string) tea.Cmd {
	return w.a.say("%s", menus.Cannot(w.conn.Driver, what))
}

// systemTable answers a change of ref when it is the server's own: the menus do not offer one, a key still reaches it.
func (w *Workspace) systemTable(ref db.ObjRef) (tea.Cmd, bool) {
	if !db.SystemTables(w.caps.Dialect, ref.Schema) {
		return nil, false
	}
	return w.a.say("%s", db.SystemNote(ref.Schema)), true
}

// refused answers an action that this connection has no use for, in the words both UIs share (menus.Refused).
func (w *Workspace) refused(action string) (tea.Cmd, bool) {
	_, server := w.sess.(db.SQLBackup)
	why, no := menus.Refused(w.conn, w.caps, server)[action]
	if !no {
		return nil, false
	}
	return w.a.say("%s", why), true
}

// menuRows renders the items that hold in env; an item the terminal cannot do stays in the list, dimmed, with
// the reason (menus.Item.UI == "web").
func menuRows(list []menus.Item, env menus.Env) []pickItem {
	var rows []pickItem
	for _, it := range menus.Filter(list, env) {
		row := pickItem{Label: it.Label, Value: it}
		if it.UI == "web" {
			row.Dim, row.Detail = true, "web only: "+it.Why
		}
		rows = append(rows, row)
	}
	return rows
}

// pushMenu opens a context menu; do receives the chosen item (never a web-only one: that only explains itself).
func (a *App) pushMenu(title string, list []menus.Item, env menus.Env, do func(it menus.Item) tea.Cmd) {
	a.push(&pickerDlg{title: title, items: menuRows(list, env), onPick: func(row pickItem, _ bool) tea.Cmd {
		it := row.Value.(menus.Item)
		if it.UI == "web" {
			return a.say("%s: web only, %s", it.Label, it.Why)
		}
		return do(it)
	}})
}

func (s *sidebar) objectEnv(r sbRow) menus.Env {
	ref, caps := r.obj.ObjRef, capsMap(s.w.caps)
	if db.SystemTables(s.w.caps.Dialect, ref.Schema) {
		caps["NoEdit"], caps["NoDesign"], caps["NoDrop"] = true, true, true
	}
	return menus.Env{Kind: string(ref.Kind), Caps: menus.KindCaps(caps, string(ref.Kind), s.w.caps.NoDropKinds), Marked: s.marks[objKey(ref)],
		InGroup: r.group != "" || len(s.groupsOf(objKey(ref))) > 0}
}

// objectMenu is the menu on a table, view, function... (menus.SidebarObject).
func (s *sidebar) objectMenu(r sbRow) tea.Cmd {
	s.w.a.pushMenu(r.obj.Name, menus.SidebarObject, s.objectEnv(r), func(it menus.Item) tea.Cmd { return s.objectAction(it.Action, r) })
	return nil
}

func (s *sidebar) objectAction(act string, r sbRow) tea.Cmd {
	ref := r.obj.ObjRef
	w := s.w
	switch act {
	case "open":
		return w.openObject(ref, false)
	case "open_new_tab":
		return w.openObject(ref, true)
	case "new_table":
		return w.newTableDialog()
	case "show_structure":
		return w.openStructure(ref)
	case "edit_definition":
		return w.editDefinition(ref)
	case "triggers":
		return w.triggerMenu(ref)
	case "show_ddl":
		return w.showDDL(ref)
	case "copy_name":
		return tea.Batch(setClip(ref.Name), w.a.did("copied %s", ref.Name))
	case "script_create", "script_drop", "script_truncate", "script_select100":
		if err := w.elsewhere(); err != nil {
			return w.a.fail(err)
		}
		kind := db.ScriptKind(strings.TrimPrefix(act, "script_"))
		return w.async(-1, func(ctx context.Context, sess db.Session) tea.Msg {
			text, err := sess.Script(ctx, kind, ref)
			return scriptMsg{text: text, err: err}
		})
	case "export":
		return w.exportAction()
	case "export_many":
		return w.pickExportTables(&ref)
	case "import":
		return w.importWizard(ref, true)
	case "clone":
		return s.cloneDialog(ref)
	case "rename":
		return s.renameDialog(ref)
	case "truncate":
		return s.adminOp(db.OpTruncate)
	case "delete_item":
		return s.adminOp(db.OpDropObject)
	case "pin":
		return s.togglePin()
	case "mark":
		return s.toggleMark()
	case "group_add":
		return s.addToGroup(ref)
	case "group_remove":
		return s.leaveGroup(r)
	case "query_builder":
		return w.openBuilder(&ref)
	case "diagram":
		return w.diagramAction(ref.Name)
	case "set_color":
		return s.pickItemColour(ref)
	case "new_schema":
		return s.newSchema()
	case "drop_schema":
		return s.dropSchema()
	}
	return w.nothing(act)
}

// leaveGroup removes ref from the group it is shown under, or asks which when it is in several.
func (s *sidebar) leaveGroup(r sbRow) tea.Cmd {
	ref := r.obj.ObjRef
	groups := s.groupsOf(objKey(ref))
	if r.group != "" {
		return s.removeFromGroup(ref, r.group)
	}
	switch len(groups) {
	case 0:
		return s.w.a.say("%s is in no group", ref.Name)
	case 1:
		return s.removeFromGroup(ref, groups[0])
	}
	var items []pickItem
	for _, g := range groups {
		items = append(items, pickItem{Label: g, Value: g})
	}
	s.w.a.push(&pickerDlg{title: "Remove " + ref.Name + " from", items: items, onPick: func(it pickItem, _ bool) tea.Cmd {
		return s.removeFromGroup(ref, it.Value.(string))
	}})
	return nil
}

// pickItemColour is "Set colour…": the same per-table colour the diagram uses (store.State.DiagramColors,
// key "schema.table"), so a table has one colour in both places.
func (s *sidebar) pickItemColour(ref db.ObjRef) tea.Cmd {
	key := objKey(ref)
	items := []pickItem{{Label: "default", Detail: "no colour", Value: ""}}
	for _, c := range diagramPalette[1:] { // the same palette the diagram's `c` offers; the value stored is its ANSI code
		items = append(items, pickItem{Label: c.Name, Detail: c.Code, Value: c.Code})
	}
	s.w.a.push(&pickerDlg{title: "Colour of " + ref.Name, items: items, sel: itemAt(items, s.w.diagramColors()[key]), onPick: func(it pickItem, _ bool) tea.Cmd {
		st, conn := s.w.a.d.State, s.w.conn.Name
		cols := s.w.diagramColors() // migrated to codes
		if code := it.Value.(string); code == "" {
			delete(cols, key)
		} else {
			cols[key] = code
		}
		if err := st.SetDiagramColors(conn, cols); err != nil {
			return s.w.a.fail(err)
		}
		return s.w.a.did("colour of %s saved", ref.Name)
	}})
	return nil
}

// itemColour is the colour set for an object ("" = none); the sidebar paints a dot with it.
func (s *sidebar) itemColour(o db.ObjRef) string {
	return colourCode(s.w.a.d.State.DiagramColors(s.w.conn.Name)[objKey(o)])
}

func (s *sidebar) queryMenu(q store.Query) tea.Cmd {
	list := menus.SidebarQuery
	if q.Shared { // a shared folder is read-only
		list = nil
		for _, it := range menus.SidebarQuery {
			if it.Action != "rename" && it.Action != "move" && it.Action != "publish" && it.Action != "delete_item" {
				list = append(list, it)
			}
		}
	}
	s.w.a.pushMenu(q.Name, list, menus.Env{Kind: "query"}, func(it menus.Item) tea.Cmd {
		w := s.w
		switch it.Action {
		case "open":
			return w.openSaved(q)
		case "open_new_tab":
			return w.openSaved(q)
		case "insert":
			return w.insertIntoEditor(q.SQL)
		case "rename":
			return s.renameQuery(q)
		case "move":
			return s.moveQuery(q)
		case "publish":
			return w.publishQuery(q)
		case "reveal":
			return w.reveal(s.queryFile(q))
		case "delete_item":
			w.a.push(&confirmDlg{title: "Delete saved query " + q.Name + "?", yes: "Delete", danger: true, onYes: func() tea.Cmd {
				return w.a.queriesDo("the deletion of "+q.Name, func() error { return w.a.d.Queries.Delete(q.Path) }, func(err error) tea.Cmd {
					if err != nil {
						return w.a.fail(err)
					}
					return nil
				})
			}})
		}
		return nil
	})
	return nil
}

// queryFile is the absolute path of a saved query's file.
func (s *sidebar) queryFile(q store.Query) string {
	if q.Shared || filepath.IsAbs(q.Path) {
		return q.Path
	}
	return filepath.Join(s.w.a.d.Queries.Root, filepath.FromSlash(q.Path))
}

func (s *sidebar) moveQuery(q store.Query) tea.Cmd {
	s.w.a.push(newForm("Move "+q.Name, []formField{{Key: "folder", Label: "Folder", Kind: fText, Value: q.Folder, Hint: "empty: the top level"}}, func(v map[string]string) tea.Cmd {
		return s.w.a.queriesDo("the saved query "+q.Name, func() error { return s.w.a.d.Queries.Move(q.Path, strings.Trim(v["folder"], "/ ")) }, func(err error) tea.Cmd {
			if err != nil {
				return s.w.a.fail(err)
			}
			return s.w.a.did("moved %s", q.Name)
		})
	}))
	return nil
}

// reveal shows path in the file manager (store.Reveal); where that fails the path is in the status line.
func (w *Workspace) reveal(path string) tea.Cmd {
	return w.a.offLoop("", func() error { return store.Reveal(path) }, func(err error) tea.Cmd {
		if err != nil {
			return w.a.say("could not open the file manager (%v): %s", err, path)
		}
		return nil
	})
}

func (s *sidebar) historyMenu(h store.HistoryEntry) tea.Cmd {
	conn := s.w.conn.Name
	s.w.a.pushMenu("History", menus.SidebarHistory, menus.Env{Kind: "history"}, func(it menus.Item) tea.Cmd {
		w := s.w
		switch it.Action {
		case "insert":
			return w.insertIntoEditor(h.SQL)
		case "open_new_tab":
			return w.newQueryTab(h.SQL)
		case "add_to_queries":
			return s.addHistoryToQueries(h.SQL)
		case "copy":
			return setClip(h.SQL)
		case "undo_commit":
			return w.undoCommit(h)
		case "clear_all":
			w.a.push(&confirmDlg{title: "Clear all history of " + conn + "?", lines: []string{"This cannot be undone."}, yes: "Clear", danger: true, onYes: func() tea.Cmd {
				if err := w.a.d.Hist.Clear(conn); err != nil {
					return w.a.fail(err)
				}
				s.hist, s.past, s.sel, s.top = nil, nil, 0, 0
				s.histOld = true // one that is being read has the old entries
				return w.a.did("history cleared")
			}})
		}
		return nil
	})
	return nil
}

// newMenu is the "+" menu (key + in the sidebar, or the Open Anything entry "New…").
func (s *sidebar) newMenu() tea.Cmd {
	s.w.a.pushMenu("New", menus.SidebarNew, menus.Env{Caps: capsMap(s.w.caps)}, func(it menus.Item) tea.Cmd {
		w := s.w
		switch it.Action {
		case "new_table":
			return w.newTableDialog()
		case "new_view":
			return w.newQueryTab(s.createTemplate("view"))
		case "new_matview":
			return w.newQueryTab(s.createTemplate("matview"))
		case "new_function":
			return w.newQueryTab(s.createTemplate("function"))
		case "new_schema":
			return s.newSchema()
		case "new_database":
			return s.newDatabase()
		case "new_group":
			return s.newGroup()
		}
		return nil
	})
	return nil
}

// createTemplate is the CREATE statement a "+" entry opens in a SQL tab, in the dialect of the connection.
func (s *sidebar) createTemplate(kind string) string {
	name := "new_" + kind
	if kind == "matview" {
		name = "new_matview"
	}
	if s.w.caps.Schemas && s.schema != "" {
		name = s.schema + "." + name
	}
	switch s.w.caps.Dialect {
	case "postgres":
		switch kind {
		case "view":
			return "CREATE VIEW " + name + " AS\nSELECT 1 AS id;\n"
		case "matview":
			return "CREATE MATERIALIZED VIEW " + name + " AS\nSELECT 1 AS id\nWITH DATA;\n"
		}
		return "CREATE OR REPLACE FUNCTION " + name + "(arg integer)\nRETURNS integer\nLANGUAGE plpgsql AS $$\nBEGIN\n    RETURN arg;\nEND;\n$$;\n"
	case "mysql":
		if kind == "function" {
			return "CREATE FUNCTION " + name + "(arg INT)\nRETURNS INT\nDETERMINISTIC\nRETURN arg;\n"
		}
	case "clickhouse":
		if kind == "matview" {
			return "CREATE MATERIALIZED VIEW " + name + "\nENGINE = MergeTree ORDER BY tuple()\nAS SELECT 1 AS id;\n"
		}
	}
	if kind == "function" {
		return "CREATE FUNCTION " + name + "(arg INT) RETURNS INT\nRETURN arg;\n"
	}
	return "CREATE " + map[string]string{"view": "VIEW", "matview": "MATERIALIZED VIEW"}[kind] + " " + name + " AS\nSELECT 1 AS id;\n"
}

// newGroup names a custom item group and puts the marked tables (or the one under the cursor) in it.
// shortcut: a group without items is not kept (State.Groups drops empty ones), so it needs at least one object.
func (s *sidebar) newGroup() tea.Cmd {
	refs := s.markedRefs()
	if r, ok := s.current(); ok && r.kind == sbObject && len(refs) == 0 {
		refs = []db.ObjRef{r.obj.ObjRef}
	}
	if len(refs) == 0 {
		return s.w.a.say("select an object (or mark some) first: a group is made from the items you put in it")
	}
	s.w.a.push(newForm("New item group", []formField{{Key: "name", Label: "Name", Kind: fText}}, func(v map[string]string) tea.Cmd {
		name := strings.TrimSpace(v["name"])
		if name == "" {
			return nil
		}
		err := s.editGroups(func(gs []store.ItemGroup) []store.ItemGroup {
			for i := range gs {
				if gs[i].Name == name {
					for _, ref := range refs {
						if !contains(gs[i].Items, objKey(ref)) {
							gs[i].Items = append(gs[i].Items, objKey(ref))
						}
					}
					return gs
				}
			}
			g := store.ItemGroup{Name: name}
			for _, ref := range refs {
				g.Items = append(g.Items, objKey(ref))
			}
			return append(gs, g)
		})
		if err != nil {
			return s.w.a.fail(err)
		}
		return s.w.a.did("group %s has %s", name, plural(len(refs), "item"))
	}))
	return nil
}

func (s *sidebar) databaseMenu(name string) tea.Cmd {
	s.w.a.pushMenu(name, menus.Database, menus.Env{Kind: "database", Caps: capsMap(s.w.caps)}, func(it menus.Item) tea.Cmd {
		switch it.Action {
		case "open":
			return s.w.openDatabase(name)
		case "open_workspace":
			c := s.w.conn
			c.Database = name
			return s.w.a.openConnection(c)
		case "copy_name":
			return tea.Batch(setClip(name), s.w.a.did("copied %s", name))
		case "new_database":
			return s.newDatabase()
		case "rename":
			if name == s.w.sess.CurrentDatabase() {
				return s.w.a.say("the open database cannot be renamed; open another one first")
			}
			s.w.a.push(newForm("Rename "+name, []formField{{Key: "new_name", Label: "New name", Kind: fText, Value: name}}, func(v map[string]string) tea.Cmd {
				return s.databaseAdmin(db.OpRenameDatabase, name, map[string]string{"new_name": strings.TrimSpace(v["new_name"])}, "renamed")
			}))
		case "drop":
			return s.dropDatabase(name)
		}
		return nil
	})
	return nil
}

func (s *sidebar) dropDatabase(name string) tea.Cmd {
	if s.w.caps.NoDatabases {
		return s.w.cannot("drop a " + s.w.caps.DatabaseNoun)
	}
	open, noun := name == s.w.sess.CurrentDatabase(), s.w.caps.DatabaseNoun
	title, warn, submit := "Drop "+name+"?", "This deletes the database and everything in it from "+s.w.conn.Name+".", "Enter: drop"
	run := func(map[string]string) tea.Cmd { return s.databaseAdmin(db.OpDropDatabase, name, nil, "dropped") }
	switch {
	case s.w.caps.NoNewDB && !open: // it is emptied, and the server empties only the one that is open
		return s.w.a.say("only the open %s can be emptied; open %s first", noun, name)
	case s.w.caps.NoNewDB:
		title, warn, submit = "Empty "+noun+" "+name+"?", s.w.lostNote(s.w.tableRefs()...)+"This deletes everything in "+noun+" "+name+" of "+s.w.conn.Name+".", "Enter: empty"
		run = func(map[string]string) tea.Cmd { return s.emptyDatabase(name) }
	case open:
		return s.w.a.say("the open database cannot be dropped; open another one first")
	}
	f := newForm(title, []formField{
		{Key: "warn", Label: "", Kind: fLabel, Value: warn},
		{Key: "confirm", Label: "Type its name", Kind: fText},
	}, run)
	f.validate = func(v map[string]string) error {
		if v["confirm"] != name {
			return fmt.Errorf("type “%s” to confirm", name)
		}
		return nil
	}
	f.submit = submit
	s.w.a.push(f)
	return nil
}

// emptyDatabase deletes what is in the open database, which stays: the sidebar and the open tables are read again.
func (s *sidebar) emptyDatabase(name string) tea.Cmd {
	return s.w.planAdmin(db.OpDropDatabase, db.ObjRef{Name: name}, nil, func(err error) tea.Cmd {
		if err != nil {
			return nil
		}
		cmds := []tea.Cmd{s.load(), s.w.a.did("%s %s emptied", s.w.caps.DatabaseNoun, name)}
		for _, t := range s.w.tabs {
			if t, ok := t.(*tableTab); ok {
				cmds = append(cmds, s.w.closeTabsFor(t.ref, false))
			}
		}
		return tea.Batch(cmds...)
	})
}

// tabMenu is the menu of tab i (right click on the tab bar, or the Open Anything entry "Tab menu").
func (w *Workspace) tabMenu(i int) tea.Cmd {
	if i < 0 || i >= len(w.tabs) {
		return w.a.say("no tab to open a menu for")
	}
	t := w.tabs[i] // the tab, not its index: the list can change while the menu is open
	w.a.pushMenu(w.tabTitle(t), menus.Tab, menus.Env{}, func(it menus.Item) tea.Cmd {
		for j, x := range w.tabs {
			if x == t {
				w.selectTab(j)
				return w.action(it.Action)
			}
		}
		return w.a.say("that tab is closed")
	})
	return nil
}

func (w *welcome) menu() tea.Cmd {
	r, ok := w.current()
	if !ok {
		return nil
	}
	c := r.conn
	w.a.pushMenu(c.Name, menus.Welcome, menus.Env{}, func(it menus.Item) tea.Cmd {
		switch it.Action {
		case "connect":
			return w.a.openConnection(c)
		case "edit":
			return w.edit()
		case "duplicate":
			return w.duplicate()
		case "delete_item":
			return w.remove()
		case "test":
			return w.testConn(c)
		case "copy_url":
			c.Password = ""
			return tea.Batch(setClip(c.FormatURL()), w.a.did("copied %s as URL without the password", c.Name))
		case "copy_url_password":
			return w.input(tea.KeyPressMsg{Code: 'U', Text: "U"})
		case "import_url":
			return w.importURL()
		case "export_connections":
			return w.exportConns()
		case "import_connections":
			return w.importConns()
		case "sort":
			return w.pickSort()
		}
		return nil
	})
	return nil
}

// testConn opens c, reports the server and closes it again (the connection form's ctrl+t, and the menu's Test).
func (w *welcome) testConn(c config.Connection) tea.Cmd {
	connect := w.a.d.Connect
	return tea.Batch(w.a.say("testing %s…", c.Name), func() tea.Msg {
		o, err := connect(context.Background(), c)
		info := ""
		if o != nil {
			info = o.Sess.ServerInfo()
			o.Close()
		}
		return testedMsg{name: c.Name, info: info, err: err}
	})
}

// colMenu holds what the column menu needs from its owner; a nil hook answers with a note.
type colMenu struct {
	a       *App
	g       *Grid
	sort    func(name string, dir int) tea.Cmd
	several func() tea.Cmd
	filter  func(name string) tea.Cmd
	hide    func() tea.Cmd
	showAll func() tea.Cmd
	def     func(name string) string // the column definition; "" = name and type from the grid
	copy    func(text, what string) tea.Cmd
	column  func() tea.Cmd // copy the column's values
}

func (m colMenu) open() tea.Cmd {
	if m.g.col >= len(m.g.Cols) {
		return m.a.say("no column here")
	}
	name := m.g.Cols[m.g.col].Name
	m.a.pushMenu("Column "+name, menus.Header, menus.Env{Caps: capsMap(db.Capabilities{})}, func(it menus.Item) tea.Cmd { return m.run(it.Action, name) })
	return nil
}

func (m colMenu) run(act, name string) tea.Cmd {
	note := func(what string) tea.Cmd { return m.a.say("%s: %s", what, "not available here") }
	switch act {
	case "sort_asc", "sort_desc", "sort_none":
		if m.sort == nil {
			return note("sort")
		}
		return m.sort(name, map[string]int{"sort_asc": 1, "sort_desc": -1, "sort_none": 0}[act])
	case "sort_columns":
		if m.several == nil {
			return m.a.say("sorting by several columns: use the table's data tab (results sort by one column)")
		}
		return m.several()
	case "filter_column":
		if m.filter == nil {
			return note("filter")
		}
		return m.filter(name)
	case "hide_column":
		if m.hide == nil {
			return m.a.say("hiding columns: use the table's data tab")
		}
		return m.hide()
	case "show_all_columns":
		if m.showAll == nil {
			return m.a.say("showing columns: use the table's data tab")
		}
		return m.showAll()
	case "copy_name":
		return m.copy(name, "column name")
	case "copy_column":
		return m.column()
	case "copy_definition":
		def := ""
		if m.def != nil {
			def = m.def(name)
		}
		if def == "" {
			def = name + " " + m.g.Cols[m.g.col].Type
		}
		return m.copy(strings.TrimSpace(def), "column definition")
	}
	return nil
}

// columnDefinition is "name type NOT NULL DEFAULT x PRIMARY KEY" for a loaded column.
func columnDefinition(c db.Column) string {
	parts := []string{c.Name, c.Type}
	if !c.Nullable {
		parts = append(parts, "NOT NULL")
	}
	if c.HasDef || c.Default != "" {
		parts = append(parts, "DEFAULT "+c.Default)
	}
	if c.PK {
		parts = append(parts, "PRIMARY KEY")
	}
	if c.Extra != "" {
		parts = append(parts, c.Extra)
	}
	return strings.Join(parts, " ")
}

// columnInfo is the "type · nullable · default · key" line the row detail shows for a column.
func columnInfo(c db.Column) string {
	parts := []string{c.Type, map[bool]string{true: "nullable", false: "not null"}[c.Nullable]}
	if c.HasDef || c.Default != "" {
		parts = append(parts, "default "+c.Default)
	} else {
		parts = append(parts, "no default")
	}
	switch {
	case c.PK:
		parts = append(parts, "primary key")
	case c.FK != nil:
		parts = append(parts, "foreign key → "+c.FK.RefTable)
	default:
		parts = append(parts, "no key")
	}
	return strings.Join(parts, " · ")
}

// tableColumnMenu is column_menu on the data tab: sort / filter / hide act through the tab's own state.
func (t *tableTab) columnMenu() tea.Cmd {
	g := t.grid
	m := colMenu{a: t.ws.a, g: g, copy: t.copy, column: t.copyColumn,
		sort: func(name string, dir int) tea.Cmd {
			return t.guard(func() tea.Cmd {
				t.sort = nil
				if dir != 0 {
					t.sort = []db.Sort{{Column: name, Desc: dir < 0}}
				}
				t.toPage(0, nil)
				t.toTop, t.sortChosen = true, true
				t.saveState()
				return t.load()
			})
		},
		several: t.sortColumns,
		filter:  t.filterWithColumn,
		hide:    t.hideColumn,
		showAll: t.showAllColumns,
		def: func(name string) string {
			for _, c := range t.cols {
				if c.Name == name {
					return columnDefinition(c)
				}
			}
			return ""
		},
	}
	return m.open()
}

// filterWithColumn opens the filter bar on a new filter for the column (reusing an empty first one).
func (t *tableTab) filterWithColumn(name string) tea.Cmd {
	t.openFilters()
	fs := &t.filters.Filters
	i := len(*fs) - 1
	if f := (*fs)[i]; f.Value != "" || len(*fs) > 1 && f.Column != name {
		*fs = append(*fs, t.defaultFilter())
		i++
	}
	(*fs)[i].Column = name
	t.fb.sel, t.fb.field = i, ffValue
	t.syncEdit()
	return nil
}

// resultColumnMenu is column_menu on a query result: sorting is local, "filter" opens Find on that column.
func (t *queryTab) resultColumnMenu(rv *resultView) tea.Cmd {
	g := rv.grid
	if g == nil {
		return t.ws.a.say("nothing here: this result has no rows")
	}
	m := colMenu{a: t.ws.a, g: g, copy: t.copyOut, column: func() tea.Cmd { return t.copyColumn(rv) },
		sort:   func(name string, dir int) tea.Cmd { g.SortLocal(name, dir); return nil },
		filter: func(name string) tea.Cmd { rv.find.Col = name; return t.findPrompt(rv) },
	}
	return m.open()
}

// structMenu is the structure editor's row menu (menus.Structure).
func (t *tableTab) structMenu() tea.Cmd {
	g := t.editGrid()
	if g == nil {
		return t.ws.a.say("the structure is still loading")
	}
	t.ws.a.pushMenu("Structure", menus.Structure, menus.Env{Caps: capsMap(t.ws.caps), Editable: g.Editable}, func(it menus.Item) tea.Cmd {
		switch it.Action {
		case "add_row":
			return t.structAdd(g)
		case "delete_rows":
			g.DeleteRows()
		case "set_value":
			return t.structSetValue()
		case "move_up":
			return t.moveColumn(g, -1)
		case "move_down":
			return t.moveColumn(g, 1)
		case "copy_rows_as":
			return t.structCopyAs()
		}
		return nil
	})
	return nil
}
