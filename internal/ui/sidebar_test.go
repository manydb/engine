package ui

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"

	"manydb/internal/config"
	"manydb/internal/db"
)

func TestSidebarSelectionFollowsTheItem(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	s := h.a.ws().sb
	rows := s.rows()
	last := -1
	for i, r := range rows {
		if r.kind == sbObject {
			last = i
		}
	}
	s.sel = last
	id := s.selectedID()
	s.objs = append([]db.Object{{ObjRef: db.ObjRef{Schema: "public", Name: "aaa", Kind: db.KindTable}}}, s.objs...)
	s.selectID(id)
	if s.selectedID() != id {
		t.Fatal("the cursor moved to another item")
	}
}

func TestM4SidebarShowColumnsAndSystemSchemas(t *testing.T) {
	h := newHarness(t, func(_ *config.Connection, c *config.Config) {
		c.Sidebar.ShowColumns, c.Sidebar.SortColumns = true, true
	})
	h.connect()
	h.press("space")
	h.want("· email")
	scr := h.screen()
	if strings.Index(scr, "· email") > strings.Index(scr, "· id") {
		t.Fatal("sort_columns must list email before id")
	}
	h.press("space")
	h.wantNot("· email")
	s := h.a.ws().sb
	if !s.keepSchema("public") || s.keepSchema("pg_catalog") || s.keepSchema("information_schema") {
		t.Fatal("system schemas are hidden by default")
	}
	h.a.d.Cfg.Sidebar.LoadSystemSchemas = true
	if !s.keepSchema("pg_catalog") {
		t.Fatal("load_system_schemas shows them")
	}
}

func TestM4SortSavedQueries(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.a.d.Queries.Save("", "zeta", nil, "select 1")
	h.a.d.Queries.Save("", "alpha", nil, "select 2")
	s := h.a.ws().sb
	h.pump(s.switchTab(1))
	s.qsort = "name"
	rows := s.rows()
	if len(rows) != 2 || rows[0].q.Name != "alpha" {
		t.Fatalf("rows %+v", rows)
	}
}

// An engine that cannot create a database has no "New …" row in the picker, and says so when asked (engine#463).
func TestNoNewDatabaseWhereTheEngineRefuses(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	w := h.a.ws()
	for _, c := range []db.Capabilities{{DatabaseNoun: "region", NoDatabases: true}, {DatabaseNoun: "db index", NoNewDB: true}} {
		w.caps = c
		w.sb.databasePicker([]string{"0", "1"})
		h.want("Open " + c.DatabaseNoun)
		if s := h.screen(); strings.Contains(s, "＋ New") || strings.Contains(s, "rename or drop") != c.NoNewDB {
			t.Errorf("%s:\n%s", c.DatabaseNoun, s)
		}
		h.press("esc")
		h.pump(w.sb.newDatabase())
		h.want("create a " + c.DatabaseNoun)
	}
}

// Redis: "Drop…" empties the open db index, the only one the server can empty, and leaves it open (engine#491).
func TestDropEmptiesTheOpenDatabaseOnly(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	w := h.a.ws()
	w.caps.NoNewDB, w.caps.DatabaseNoun = true, "db index"
	cur := w.sess.CurrentDatabase()
	h.pump(w.sb.dropDatabase("other"))
	h.want("only the open db index can be emptied; open other first")
	if len(h.a.overlays) != 0 {
		t.Fatal("a db index that cannot be emptied is asked about")
	}
	h.pump(w.sb.dropDatabase(cur))
	h.want("Empty db index " + cur + "?")
	h.press("enter")
	h.want("to confirm")
	if len(h.fake.applied) != 0 {
		t.Fatalf("sent without the typed name: %+v", h.fake.applied)
	}
	h.typeText(cur)
	h.press("enter")
	if len(h.fake.applied) != 1 || h.fake.applied[0][0].Text != "-- drop_database "+cur {
		t.Fatalf("applied: %+v", h.fake.applied)
	}
	h.want("db index " + cur + " emptied")
	h.wantNot("Open database")
	if len(w.tabs) != 1 {
		t.Fatalf("%d tabs", len(w.tabs))
	}
}

func TestM6NewDatabaseSendsEncodingAndCollation(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.run("open_database")
	h.pickLabel("New database")
	setField(t, h, "name", "fresh")
	setField(t, h, "encoding", "UTF8")
	setField(t, h, "collation", "C")
	h.press("enter")
	last := h.fake.adminOpts[len(h.fake.adminOpts)-1]
	if last["encoding"] != "UTF8" || last["collation"] != "C" {
		t.Fatalf("opts %v", last)
	}
}

// MongoDB has no empty database: the form asks for the first collection, and only there (engine#490).
func TestNewDatabaseAsksForTheFirstCollectionOnMongo(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.a.ws().sb.newDatabase()
	h.wantNot("First collection")
	h.press("esc")
	h.a.ws().caps.Dialect = "mongo"
	h.run("open_database")
	h.pickLabel("New database")
	h.wantNot("Encoding")
	setField(t, h, "name", "fresh")
	h.press("enter")
	h.want("name one") // the form stays open with what was typed
	if n := len(h.fake.adminOpts); n != 0 {
		t.Fatalf("planned without a collection: %v", h.fake.adminOpts)
	}
	setField(t, h, "collection", " first ")
	h.press("enter")
	if n := len(h.fake.adminOpts); n != 1 || h.fake.adminOpts[0]["collection"] != "first" {
		t.Fatalf("opts %v", h.fake.adminOpts)
	}
}

func TestM9QueryRenameAndInsert(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	w := h.a.ws()
	h.run("new_query_tab")
	q, err := h.a.d.Queries.Save("", "old", nil, "select 9")
	if err != nil {
		t.Fatal(err)
	}
	h.pump(w.sb.renameQuery(q))
	h.typeText("2")
	h.press("enter")
	list, _ := h.a.d.Queries.List()
	if len(list) != 1 || list[0].Name != "old2" || list[0].SQL != "select 9" {
		t.Fatalf("after rename: %+v", list)
	}
	h.pump(w.insertIntoEditor("select 7"))
	if !strings.Contains(h.queryTab().ed.Text(), "select 7") {
		t.Fatal("not inserted")
	}
}

// The coloured pieces of a line end with a reset; sidebar_bg goes on after each of them, up to the edge.
func TestSidebarBackgroundCoversEveryCell(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	sb := h.a.ws().sb
	for _, name := range []string{"dark", "light", "jade-dark"} {
		th := NewTheme(config.Theme{Name: name})
		on, _, _ := strings.Cut(th.SidebarBG.Render("x"), "x")
		if on == "" {
			t.Fatalf("%s: no sidebar_bg", name)
		}
		for _, w := range []int{14, 28, 70} {
			for tab := range 3 {
				sb.switchTab(tab)
				for i, l := range strings.Split(sb.view(th, w, 20, true), "\n") {
					if width(l) != w {
						t.Errorf("%s: line %d is %d cells wide, not %d", name, i, width(l), w)
					}
					for _, piece := range strings.SplitAfter(strings.TrimSuffix(l, ansi.ResetStyle), ansi.ResetStyle) {
						if !strings.HasPrefix(piece, on) {
							t.Fatalf("%s, %d wide, tab %d, line %d: no background under %q", name, w, tab, i, piece)
						}
					}
				}
			}
		}
	}
}

// TestCursorFollowsARenamedTable: after a rename the cursor was on a neighbour of the old line, and Enter opened that one
// (engine#946). The other actions that read the list again keep it on its table as well.
func TestCursorFollowsARenamedTable(t *testing.T) {
	list := func(names ...string) (out []db.Object) {
		for _, n := range names {
			out = append(out, db.Object{ObjRef: db.ObjRef{Schema: "public", Name: n, Kind: db.KindTable}})
		}
		return out
	}
	all := []string{"aaa", "alpha9", "customers", "gamma", "orders", "people", "zeta"}
	without := func(name string, more ...string) []db.Object {
		out := append([]string(nil), more...)
		for _, n := range all {
			if n != name {
				out = append(out, n)
			}
		}
		return list(out...)
	}
	for _, c := range []struct{ what, on, search, to, stored, want string }{
		{what: "to the top", on: "people", to: "a", want: "a"},
		{what: "to the end", on: "alpha9", to: "zzz", want: "zzz"},
		{what: "upwards", on: "orders", to: "ab", want: "ab"},
		{what: "downwards", on: "aaa", to: "ppp", want: "ppp"},
		{what: "stored in another case", on: "zeta", to: "Beta", stored: "beta", want: "beta"},
		{what: "in a filtered list", on: "people", search: "pe", to: "open", want: "open"},
	} {
		h := newHarness(t, nil)
		h.fake.objs = list(all...)
		h.connect()
		s := h.a.ws().sb
		if c.search != "" {
			h.press("/")
			h.typeText(c.search)
			h.press("enter")
		}
		ref := db.ObjRef{Schema: "public", Name: c.on, Kind: db.KindTable}
		s.selectRef(ref)
		h.fake.objs = without(c.on, orStr(c.stored, c.to))
		h.pump(s.renameDialog(ref))
		setField(t, h, "new_name", c.to)
		h.press("enter")
		if r, ok := s.current(); !ok || r.obj.Name != c.want {
			t.Errorf("%s: %s became %s, the cursor is on %q", c.what, c.on, c.to, r.obj.Name)
		}
	}

	h := newHarness(t, nil)
	h.fake.objs = list(all...)
	h.connect()
	s := h.a.ws().sb
	at := func(what, want string) {
		t.Helper()
		if r, ok := s.current(); !ok || r.obj.Name != want {
			t.Errorf("%s: the cursor is on %q, not %q", what, r.obj.Name, want)
		}
	}
	gamma := db.ObjRef{Schema: "public", Name: "gamma", Kind: db.KindTable}
	// moved on before the list came: it stays where the user put it
	s.selectRef(gamma)
	s.renamed = [2]db.ObjRef{{Schema: "public", Name: "people", Kind: db.KindTable}, {Schema: "public", Name: "ab", Kind: db.KindTable}}
	h.fake.objs = without("people", "ab")
	h.pump(s.load())
	at("a rename the cursor has left", "gamma")
	h.fake.objs = list(append(all, "alpha9_clone")...)
	h.pump(s.cloneDialog(gamma))
	h.press("enter")
	at("clone", "gamma")
	h.pump(s.schemaAdmin(db.OpCreateSchema, "s2", nil, "created"))
	at("a new schema", "gamma")
	h.fake.objs = without("aaa")
	h.pump(s.load())
	at("a table before it is gone", "gamma")
	h.press("/")
	h.typeText("a")
	h.press("enter")
	s.selectRef(gamma)
	h.fake.objs = without("aaa", "a1", "a2")
	h.pump(s.load())
	at("a reload of a filtered list", "gamma")
}
