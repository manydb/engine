package ui

import (
	"strings"
	"testing"

	"manydb/internal/db"
)

func sevenTables(f *fakeSession) (names []string) {
	names = []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf"}
	for _, n := range names {
		f.objs = append(f.objs, db.Object{ObjRef: db.ObjRef{Schema: "public", Name: n, Kind: db.KindTable}})
	}
	return names
}

// TestSidebarCursorStaysOnTheOpenedTable: an opened table goes to "Recent", above the list, and the cursor stood on its
// old line, which was another table by then: Delete, Rename and Clone were offered for that one.
func TestSidebarCursorStaysOnTheOpenedTable(t *testing.T) {
	h := newHarness(t, nil)
	names := sevenTables(h.fake)
	h.press("enter")
	h.want("golf")
	w := h.a.ws()
	for i, name := range names {
		h.press("enter")
		if tab, ok := w.tab().(*tableTab); !ok || tab.ref.Name != name {
			t.Fatalf("step %d opened %q, want %s", i, w.tab().Title(), name)
		}
		h.press("ctrl+h")
		if r, ok := w.sb.current(); !ok || r.obj.Name != name || r.stored != "" {
			t.Fatalf("%s is open, the cursor is on %q (section %q)", name, r.obj.Name, r.stored)
		}
		for _, act := range []struct{ label, title string }{{"Rename", "Rename " + name}, {"Clone", "Clone " + name}, {"Truncate", "Truncate " + name + "?"}, {"Delete", "Delete " + name + "?"}} {
			h.press("m")
			h.pickLabel(act.label)
			h.wantDialog(act.title)
			h.press("esc")
		}
		h.prefix("delete")
		h.wantDialog("Delete " + name + "?")
		h.press("esc")
		h.press("down")
	}
}

// TestSidebarCursorKeepsItsItem: the other ways the list changes around the cursor.
func TestSidebarCursorKeepsItsItem(t *testing.T) {
	h := newHarness(t, nil)
	sevenTables(h.fake)
	h.press("enter")
	h.want("golf")
	w := h.a.ws()
	on := func(when, name, section string) {
		t.Helper()
		h.screen()
		if r, ok := w.sb.current(); !ok || r.obj.Name != name || r.stored != section {
			t.Fatalf("%s: the cursor is on %q (section %q), want %q (%q)", when, r.obj.Name, r.stored, name, section)
		}
	}
	h.press("down", "down")
	on("start", "charlie", "")
	h.pump(w.openObject(h.fake.objs[5].ObjRef, false)) // from Open Anything, a followed key, a query
	on("another table opened", "charlie", "")
	h.press("ctrl+h", "p")
	on("pinned", "charlie", "")
	h.press("g")
	on("top", "charlie", "pinned")
	h.press("p")
	on("unpinned in the pinned section", "charlie", "")
	h.press("g")
	on("top", "foxtrot", "recent")
	h.press("r")
	on("reloaded", "foxtrot", "recent")
	h.press("/")
	h.typeText("echo")
	h.press("esc")
	on("search left", "echo", "")
}

// TestSidebarSearchStaysOnTheFirstMatch: following the item must not hold the cursor below better matches.
func TestSidebarSearchStaysOnTheFirstMatch(t *testing.T) {
	h := newHarness(t, nil)
	sevenTables(h.fake)
	h.press("enter")
	h.want("golf")
	h.press("/")
	for _, c := range "alp" {
		h.press(string(c))
		if s := h.a.ws().sb; s.sel != 0 {
			t.Fatalf("after %q the cursor is on row %d (%s)", c, s.sel, strings.TrimSpace(s.rows()[s.sel].obj.Name))
		}
	}
}
