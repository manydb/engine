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

// Opening a table puts it into Recent, which shifts every row down: the cursor stays on the table that was opened, so
// Down goes to the next one and Delete does not act on another table.
func TestSidebarCursorStaysOnOpenedTable(t *testing.T) {
	h := newHarness(t, nil)
	var objs []db.Object
	for _, n := range []string{"alpha", "bravo", "charlie", "delta"} {
		objs = append(objs, db.Object{ObjRef: db.ObjRef{Schema: "public", Name: n, Kind: db.KindTable}})
	}
	h.fake.objs = objs
	h.connect()
	s := h.a.ws().sb
	cursor := func() sbRow {
		t.Helper()
		r, ok := s.current()
		if !ok {
			t.Fatal("no row under the cursor")
		}
		return r
	}
	for i, want := range []string{"alpha", "bravo", "charlie", "delta"} {
		if i > 0 {
			s.key("down")
		}
		if r := cursor(); r.obj.Name != want || r.sec != "" {
			t.Fatalf("before opening %s the cursor is on %q in %q", want, r.obj.Name, r.sec)
		}
		h.pump(s.activate(false)) // Enter
		if r := cursor(); r.obj.Name != want || r.sec != "" {
			t.Fatalf("after opening %s the cursor is on %q in %q, not on the table under Tables", want, r.obj.Name, r.sec)
		}
	}
	recent := false
	for _, r := range s.rows() {
		recent = recent || r.kind == sbHeader && r.text == "Recent"
	}
	if !recent {
		t.Fatal("the opened tables are not in Recent: the list did not change")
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
