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
