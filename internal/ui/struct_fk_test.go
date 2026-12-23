package ui

import (
	"strings"
	"testing"

	"manydb/internal/db"
)

// keysHarness has the structure of customers open: id has a key of its own and is part of a composite one with name.
func keysHarness(t *testing.T) (*harness, *tableTab) {
	t.Helper()
	h := newHarness(t, nil)
	h.fake.fks = []db.ForeignKey{
		{Name: "c_tenant", Columns: []string{"id"}, RefSchema: "public", RefTable: "orders", RefColumns: []string{"id"}, OnUpdate: "NO ACTION", OnDelete: "CASCADE"},
		{Name: "c_user", Columns: []string{"id", "name"}, RefSchema: "public", RefTable: "orders", RefColumns: []string{"a", "b"}, OnUpdate: "NO ACTION", OnDelete: "NO ACTION"},
	}
	h.connect()
	h.openCustomers()
	h.prefix(")")
	tab := h.a.ws().tab().(*tableTab)
	tab.structGrid.GoCol(scFK, false)
	return h, tab
}

func keysOf(t *testing.T, tab *tableTab) (out []string) {
	t.Helper()
	d, err := tab.newDef()
	if err != nil {
		t.Fatal(err)
	}
	for _, fk := range d.ForeignKeys {
		out = append(out, fk.Name+"("+strings.Join(fk.Columns, ",")+") "+fk.OnDelete)
	}
	return out
}

func wantKeys(t *testing.T, tab *tableTab, want ...string) {
	t.Helper()
	if got := strings.Join(keysOf(t, tab), "; "); got != strings.Join(want, "; ") {
		t.Errorf("keys %q, want %q", got, want)
	}
}

func TestForeignKeyEditLeavesTheOtherKeysOfTheColumn(t *testing.T) {
	h, tab := keysHarness(t)
	cell := func(r int) string { return cellStr(tab.structGrid.Rows[r].Cur[scFK]) }
	if c := cell(0); !strings.Contains(c, "orders(id)") || !strings.Contains(c, "orders(a)") {
		t.Fatalf("the cell shows %q", c)
	}
	h.press("enter")
	h.pickLabel("c_user")
	setChoice(t, h, "del", "CASCADE")
	h.press("enter")
	wantKeys(t, tab, "c_tenant(id) CASCADE", "c_user(id,name) CASCADE")
	if !strings.Contains(cell(1), "del:CASCADE") {
		t.Errorf("the other column of the key still shows %q", cell(1))
	}
	// the other key of the column, with the first edit in place
	h.press("enter")
	h.pickLabel("c_tenant")
	setChoice(t, h, "remove", "true")
	h.press("enter")
	wantKeys(t, tab, "c_user(id,name) CASCADE")

	tab.Do("undo")
	wantKeys(t, tab, "c_tenant(id) CASCADE", "c_user(id,name) CASCADE")
	tab.Do("undo")
	wantKeys(t, tab, "c_tenant(id) CASCADE", "c_user(id,name) NO ACTION")
	if tab.structPending() {
		t.Error("everything was undone")
	}
	tab.Do("redo")
	wantKeys(t, tab, "c_tenant(id) CASCADE", "c_user(id,name) CASCADE")
}

func TestUndoTakesBackANewForeignKey(t *testing.T) {
	h, tab := keysHarness(t)
	g := tab.structGrid
	g.GoRow(2, false) // email: no key yet
	h.press("enter")
	setChoice(t, h, "table", "orders")
	h.press("enter")
	loaded := []string{"c_tenant(id) CASCADE", "c_user(id,name) NO ACTION"}
	wantKeys(t, tab, append(loaded, "(email) NO ACTION")...)
	tab.Do("undo")
	g.GoCol(scDefault, false)
	g.SetCell("'x'")
	wantKeys(t, tab, loaded...)

	// a new column keeps its key when it is named afterwards
	g.AddRow()
	g.GoCol(scFK, false)
	h.press("enter")
	setChoice(t, h, "table", "orders")
	h.press("enter")
	g.GoCol(scName, false)
	g.SetCell("owner")
	wantKeys(t, tab, append(loaded, "(owner) NO ACTION")...)
}
