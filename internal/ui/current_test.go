// current_test.go: a list that changes a value which is set opens on that value, so Enter leaves it as it is (engine#997).

package ui

import (
	"reflect"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/board"
	"manydb/internal/db"
	"manydb/internal/querybuild"
	"manydb/internal/safemode"
)

// opensOn checks which item the list on top is on.
func (h *harness) opensOn(want string) {
	h.t.Helper()
	p, ok := h.a.overlays[len(h.a.overlays)-1].(*pickerDlg)
	if !ok {
		h.t.Fatalf("no list on top:\n%s", h.screen())
	}
	if got := p.shown()[p.sel].Label; strings.TrimLeft(got, "• ") != want {
		h.t.Errorf("%s: opens on %q, want %q", p.title, got, want)
	}
}

func TestBuilderListsOpenOnWhatIsSet(t *testing.T) {
	h := builderHarness(t, nil)
	w := h.a.ws()
	h.pump(w.openBuilder(&db.ObjRef{Schema: w.sb.objs[0].Schema, Name: "customers", Kind: db.KindTable}))
	b := h.builder()
	b.focusOn("+t", 0)
	h.press("enter")
	h.typeText("orders")
	h.press("enter")
	b.q.Tables[1].Join = "left"
	b.q.Columns = []querybuild.Column{{Table: "customers", Name: "name"}, {Table: "orders", Name: "total", Agg: "sum"}, {Table: "customers", Name: "*", Agg: "count"}}
	b.q.Groups = []querybuild.Group{{Filters: []querybuild.Filter{{Table: "orders", Name: "total", Agg: "max", Op: ">=", Value: "5"}}}}
	b.q.Sort = []querybuild.Sort{{Table: "orders", Name: "total", Agg: "sum"}}
	b.changed()
	for _, c := range []struct {
		row  string
		cell int
		want string
	}{
		{"t1", 1, "left"}, {"t1", 2, "customer_id = customers.id"}, {"c0", 0, "No function"}, {"c1", 0, "sum"}, {"c2", 0, "count"},
		{"f0.0", 0, "max"}, {"f0.0", 1, ">="}, {"s0", 0, "sum"},
	} {
		before := b.sql
		b.focusOn(c.row, c.cell)
		h.press("enter")
		h.opensOn(c.want)
		if h.press("enter"); b.sql != before || len(h.a.overlays) != 0 {
			t.Errorf("%s/%d: Enter changed the query to\n%s", c.row, c.cell, b.sql)
		}
	}

	// the column of a filter changes, with its function, operator and value kept
	b.focusOn("f0.0", 0)
	h.press("enter")
	h.pickLabel("Another column")
	h.opensOn("orders.total")
	h.typeText("orders.id")
	h.press("enter")
	if f := b.q.Groups[0].Filters[0]; f != (querybuild.Filter{Table: "orders", Name: "id", Agg: "max", Op: ">=", Value: "5"}) {
		t.Errorf("%+v", f)
	}
	// rows are counted, and a column that takes their place has no function
	h.press("enter")
	h.pickLabel("Another column")
	h.pickLabel("count of rows")
	if f := b.q.Groups[0].Filters[0]; f.Name != "*" || f.Agg != "count" {
		t.Errorf("%+v", f)
	}
	h.press("enter")
	h.pickLabel("Another column")
	h.opensOn("count of rows")
	h.pickLabel("orders.status")
	if f := b.q.Groups[0].Filters[0]; f.Name != "status" || f.Agg != "" {
		t.Errorf("%+v", f)
	}

	// a join by columns chosen by hand, and none
	b.q.Tables[1].On = []querybuild.On{{Column: "status", Ref: "customers", RefColumn: "name"}}
	b.changed()
	b.focusOn("t1", 2)
	h.press("enter")
	h.opensOn("status = customers.name")
	h.press("down") // Choose columns…
	h.press("enter")
	h.opensOn("orders.status")
	h.press("enter")
	h.opensOn("customers.name")
	h.press("enter", "enter", "enter")
	if on := b.q.Tables[1].On; len(on) != 1 || on[0].Column != "status" {
		t.Errorf("%+v", on)
	}
	h.press("enter")
	h.pickLabel("Not joined")
	h.press("enter")
	h.opensOn("Not joined (cross join)")
	if h.press("enter"); len(b.q.Tables[1].On) != 0 {
		t.Errorf("%+v", b.q.Tables[1].On)
	}
}

func TestListsOpenOnWhatIsSet(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	w := h.a.ws()
	ref := w.sb.objs[0].ObjRef
	tab := w.tab().(*tableTab)
	state := h.a.d.State
	for name, c := range map[string]struct {
		open func() tea.Cmd
		want string
	}{
		"filter column":   {func() tea.Cmd { tab.columnPicker("email", nil); return nil }, "email"},
		"filter operator": {func() tea.Cmd { tab.operatorPicker("LIKE", nil); return nil }, "LIKE"},
		"safe mode":       {func() tea.Cmd { w.level = safemode.Alert2; return w.pickSafeMode() }, safemode.Alert2.Label()},
		"row limit":       {(&queryTab{ws: w, limit: 5000}).pickLimit, "5000 rows"},
		"schema":          {func() tea.Cmd { w.sb.schemas, w.sb.schema = []string{"a", "b", "c"}, "b"; return w.sb.pickSchema() }, "b"},
		"database":        {func() tea.Cmd { return w.sb.databasePicker([]string{"aaa", w.sess.CurrentDatabase(), "zzz"}) }, w.sess.CurrentDatabase()},
		"diagram schema":  {func() tea.Cmd { return w.diagramSchemaPicker([]string{"a", "b"}, "b", nil) }, "b"},
		"saved queries": {func() tea.Cmd {
			w.sb.tab, w.sb.qsort = 1, "modified"
			defer func() { w.sb.tab = 0 }()
			return w.sb.sortOrSave()
		}, "modified"},
		"connections": {func() tea.Cmd { state.SetConnectionSort("driver"); return h.a.welcome.pickSort() }, "driver"},
		"table colour": {func() tea.Cmd {
			state.SetDiagramColors("shop", map[string]string{objKey(ref): "41"})
			return w.sb.pickItemColour(ref)
		}, "green"},
		"status colour":     {func() tea.Cmd { w.conn.Color = "#98C379"; return w.pickColour() }, "green"},
		"own status colour": {func() tea.Cmd { w.conn.Color = "#123456"; return w.pickColour() }, "custom…"},
		"encoding":          {(&quickLookDlg{a: h.a, enc: "UTF-8"}).pickEncoding, "UTF-8"},
		"model":             {func() tea.Cmd { w.panes.model = "claude-haiku-5-5"; return (&assistantTab{ws: w}).pickModel() }, "claude-haiku-5-5"},
		"workspaces":        {h.a.pickWorkspace, h.a.stackLabel(w)},
		"board dropdown": {func() tea.Cmd {
			p := board.Panel{Title: "City", Kind: "dropdown", Var: "city", Options: []string{"Oslo", "Rome", "Bonn"}}
			v := &boardView{w: w, b: board.Board{Name: "b", Panels: []board.Panel{p}}, vals: map[string]string{"city": "Rome"}}
			return v.activateDropdown(p)
		}, "Rome"},
	} {
		t.Run(name, func(t *testing.T) {
			was := h.t
			h.t = t
			defer func() { h.t = was }()
			h.pump(c.open())
			h.opensOn(c.want)
			h.press("esc")
		})
	}
}

func TestStructureListsOpenOnWhatIsSet(t *testing.T) {
	h, tab := keysHarness(t)
	g := tab.structGrid
	for _, c := range []struct {
		col  int
		val  any
		want string
	}{
		{scType, "bigint", "bigint"}, {scType, "varchar(77)", "varchar(77)"}, {scDefault, nil, "(none)"}, {scDefault, "0", "0"}, {scDefault, "'x'::text", "'x'::text"},
	} {
		g.GoCol(c.col, false)
		g.SetCell(c.val)
		h.pump(tab.structSetValue())
		h.opensOn(c.want)
		if h.press("enter"); !reflect.DeepEqual(g.cur().Cur[c.col], c.val) {
			t.Errorf("Enter made %v of %v", g.cur().Cur[c.col], c.val)
		}
	}
}

func TestPasswordCommandListOpensOnWhatIsSet(t *testing.T) {
	h := newHarness(t, nil)
	h.press("n")
	h.typeText("pg")
	h.press("ctrl+o")
	h.pickLabel("1Password")
	h.press("ctrl+o")
	h.opensOn("1Password")
}
