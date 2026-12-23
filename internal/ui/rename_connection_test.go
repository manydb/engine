package ui

import (
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/store"
)

func TestRenamedConnectionKeepsItsTabsAndHistory(t *testing.T) {
	h := newHarness(t, nil)
	h.a.d.State.SetOpenTabs("shop", []store.OpenTab{{Kind: "sql", Text: "select 'my work'"}})
	h.a.d.Hist.Append("shop", store.HistoryEntry{SQL: "select 1", Source: "editor"})
	h.press("e")
	setField(t, h, "name", "shop2")
	h.press("enter")
	h.want("saved shop2")
	if l, _ := h.a.d.Hist.List("shop2", "", 0); len(l) != 1 || len(h.a.d.State.OpenTabs("shop2")) != 1 {
		t.Fatalf("history %v, tabs %v", l, h.a.d.State.OpenTabs("shop2"))
	}
	// a copy, and a new connection of the old name, start empty
	h.press("c")
	h.want("duplicated shop2")
	if len(h.a.d.State.OpenTabs("shop2 copy")) != 0 || len(h.a.d.State.OpenTabs("shop")) != 0 {
		t.Fatal("another connection has the tabs")
	}
}

func TestRenamedConnectionInAnOpenWorkspace(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	renamed := slices.Clone(h.a.d.Conns)
	renamed[0].Name = "shop2"
	h.pump(h.a.storeConns(renamed, nil, func(error) tea.Cmd { return nil }))
	h.a.ws().record("select 2", "editor", 0, nil)
	if l, _ := h.a.d.Hist.List("shop2", "select 2", 0); len(l) != 1 {
		t.Fatalf("the open workspace still writes under the old name: %v", l)
	}
}
