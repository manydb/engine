package ui

import (
	"context"
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/store"
)

// twoConns is a harness with the connections shop and slow; open asks for one and hands back what makes it ready.
func twoConns(t *testing.T) (h *harness, open func(name string) func(error)) {
	h = newHarness(t, nil)
	h.a.d.Conns = append(h.a.d.Conns, config.Connection{Name: "slow", Driver: config.Postgres, Host: "h", Password: "pw"})
	return h, func(name string) func(error) {
		c, _ := h.a.connByName(name)
		h.a.openConnection(c) // the command is not run: the answer comes when the test says so
		return func(err error) {
			_, cmd := h.a.Update(connectedMsg{name: name, o: &Opened{Sess: newFake()}, err: err})
			h.pump(cmd)
		}
	}
}

// A connection that becomes ready does not take the keyboard from somebody who works in another workspace: the rest of
// the typed text would run as commands in its sidebar.
func TestReadyConnectionLeavesTheKeyboard(t *testing.T) {
	h, open := twoConns(t)
	h.connect()
	ready := open("slow")
	h.prefix("e")
	h.typeText("sel")
	ready(nil)
	h.typeText("ect")
	if w := h.a.ws(); w.conn.Name != "shop" || h.queryTab().ed.Text() != "select" {
		t.Fatalf("in %s, the editor has %q", w.conn.Name, h.queryTab().ed.Text())
	}
	if len(h.a.wss) != 2 {
		t.Fatalf("%d workspaces", len(h.a.wss))
	}
	h.want("connected to slow: C-d } goes there")
	h.prefix("}")
	if h.a.ws().conn.Name != "slow" {
		t.Fatal("the key it names goes somewhere else")
	}
	h.want("customers")

	// a paste and a click are work too; a failure is said without a dialog, which would take the keys
	for what, work := range map[string]tea.Msg{"paste": tea.PasteMsg{Content: "x"}, "click": tea.MouseClickMsg{X: 60, Y: 10, Button: tea.MouseLeft}} {
		h, open := twoConns(t)
		h.connect()
		ready := open("slow")
		h.a.Update(work)
		ready(errors.New("no route"))
		if len(h.a.overlays) > 0 || h.a.ws().conn.Name != "shop" {
			t.Errorf("%s: %d dialogs, in %s", what, len(h.a.overlays), h.a.ws().conn.Name)
		}
		h.want("connection to slow failed: no route")
	}

	// a dialog that is open belongs to the workspace under it
	h, open = twoConns(t)
	h.connect()
	ready = open("slow")
	h.a.push(newForm("Form", []formField{{Key: "v", Label: "V", Kind: fText}}, func(map[string]string) tea.Cmd { return nil }))
	ready(nil)
	if h.a.ws().conn.Name != "shop" {
		t.Error("the workspace under a dialog changed")
	}
}

// Somebody who waits for the connection gets it, as before.
func TestReadyConnectionIsShownToWhoWaits(t *testing.T) {
	h, open := twoConns(t)
	h.connect()
	h.prefix("e")
	h.typeText("select 1")
	ready := open("slow")
	ready(nil)
	if h.a.ws().conn.Name != "slow" {
		t.Fatal("nothing was typed since, so it should be shown")
	}
	h, open = twoConns(t)
	ready = open("slow")
	h.press("down")
	ready(errors.New("no route"))
	if len(h.a.overlays) != 1 {
		t.Fatal("on the list of connections a failure has its dialog")
	}

	// but not while a name is being typed into the search of that list
	h, open = twoConns(t)
	ready = open("slow")
	h.press("/", "s")
	ready(nil)
	h.press("h")
	if h.a.inWS || h.a.welcome.search.Value() != "sh" {
		t.Fatalf("in a workspace: %v, the search has %q", h.a.inWS, h.a.welcome.search.Value())
	}
	h.want("connected to slow: C-d")
}

// Of the connections of the last session, the one shown first stays in front.
func TestReopenedConnectionsDoNotReplaceEachOther(t *testing.T) {
	h, _ := twoConns(t)
	h.a.d.State.SetLastSession([]store.Workspace{{Connection: "shop"}, {Connection: "slow"}})
	gate := make(chan struct{})
	h.a.d.Connect = func(_ context.Context, c config.Connection) (*Opened, error) {
		if c.Name == "slow" {
			<-gate
		}
		return &Opened{Sess: newFake()}, nil
	}
	h.stuck = 1
	h.pump(h.a.init())
	if h.a.ws() == nil || h.a.ws().conn.Name != "shop" {
		t.Fatal("shop is not shown")
	}
	close(gate)
	h.stuck = 0
	_, cmd := h.a.Update(connectedMsg{name: "slow", o: &Opened{Sess: newFake()}})
	h.pump(cmd)
	if h.a.ws().conn.Name != "shop" || len(h.a.wss) != 2 || !strings.Contains(h.a.toast, "connected to slow") {
		t.Fatalf("in %s of %d, said %q", h.a.ws().conn.Name, len(h.a.wss), h.a.toast)
	}
}
