package ui

import (
	"os"
	"slices"
	"testing"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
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

// #624: a workspace whose connection was deleted or leads elsewhere now stores nothing more under that name.
func TestWorkspaceOfADeletedOrEditedConnection(t *testing.T) {
	writes := func(h *harness, w *Workspace) {
		w.record("select 'old place'", "editor", 0, nil)
		h.a.d.State.SetRowLimit(w.conn.Name, 7)
		w.pickSafeMode()
		h.pickLabel("Alert Mode 1")
	}
	clean := func(h *harness) {
		t.Helper()
		if l, _ := h.a.d.Hist.List("shop", "", 0); len(l) != 0 {
			t.Errorf("history of the new connection: %v", l)
		}
		if n := h.a.d.State.RowLimit("shop", 0); n != 0 {
			t.Errorf("row limit of the new connection: %d", n)
		}
		if c, ok := h.a.connByName("shop"); !ok || c.SafeMode != "" {
			t.Errorf("the new connection: %v %+v", ok, c)
		}
	}
	change := func(h *harness, l []config.Connection) {
		h.pump(h.a.storeConns(l, nil, func(error) tea.Cmd { return h.a.did("saved") }))
	}
	other := config.Connection{Name: "shop", Driver: config.Postgres, Host: "h2"}

	t.Run("deleted while it sends", func(t *testing.T) {
		h := newHarness(t, nil)
		h.connect()
		w := h.a.ws()
		change(h, nil)
		change(h, []config.Connection{other})
		writes(h, w)
		clean(h)
	})
	t.Run("deleted by another program", func(t *testing.T) {
		h := newHarness(t, nil)
		if err := h.a.saveConns(); err != nil {
			t.Fatal(err)
		}
		h.connect()
		w := h.a.ws()
		if err := os.WriteFile(h.a.d.ConnPath, []byte("[[connection]]\nname = \"shop\"\ndriver = \"postgres\"\nhost = \"h2\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := h.a.saveConns(); err != nil {
			t.Fatal(err)
		}
		writes(h, w)
		clean(h)
	})
	t.Run("edited", func(t *testing.T) {
		h := newHarness(t, nil)
		h.connect()
		w := h.a.ws()
		h.prefix("e")
		h.typeText("select 1")
		l := slices.Clone(h.a.d.Conns)
		l[0].Color, l[0].Password = "#ff0000", "new"
		change(h, l)
		if w.conn.Name != "shop" {
			t.Fatalf("a colour and a password: %s", w.conn.Name)
		}
		l = slices.Clone(h.a.d.Conns)
		l[0].Host = "h2"
		change(h, l)
		h.want("its open workspace stays on the place before")
		if l := h.a.d.State.OpenTabs("shop"); len(l) != 1 || l[0].Text != "select 1" {
			t.Fatalf("the SQL written before the edit: %v", l)
		}
		writes(h, w)
		clean(h)
	})
	t.Run("deleted in the list", func(t *testing.T) {
		h := newHarness(t, nil)
		h.connect()
		h.prefix("e")
		h.typeText("select 1")
		h.a.inWS = false
		h.press("d")
		h.want("Its open workspace is closed")
		h.press("y")
		h.want("deleted shop")
		if len(h.a.wss) != 0 {
			t.Fatal("the workspace is still open")
		}
		if l := h.a.d.State.OpenTabs("shop"); len(l) != 1 { // until another connection takes the name
			t.Fatalf("tabs: %v", l)
		}
		change(h, []config.Connection{other})
		if l := h.a.d.State.OpenTabs("shop"); len(l) != 0 {
			t.Fatalf("the new connection has the tabs: %v", l)
		}
	})
}
