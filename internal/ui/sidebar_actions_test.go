package ui

import (
	"strings"
	"testing"

	"manydb/internal/keymap"
)

// TestSidebarSendsActionsToTheOpenTab (#486): the views of the open table are asked for with global keys, and were refused
// with the action's internal name while the sidebar had the keyboard.
func TestSidebarSendsActionsToTheOpenTab(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.document = true
	h.connect()
	h.openCustomers()
	w := h.a.ws()
	tab := w.tab().(*tableTab)
	for _, c := range []struct {
		key  string
		view int
	}{{")", viewStructure}, {"alt+i", viewIndex}, {"alt+d", viewDDL}, {"J", viewJSON}, {"T", viewTree}, {"(", viewData}} {
		h.press("ctrl+h")
		if !w.focusSB {
			t.Fatal("the sidebar has the keyboard")
		}
		h.prefix(c.key)
		if tab.view != c.view || w.focusSB {
			t.Errorf("C-d %s from the sidebar: view %d, want %d; sidebar focus %v; %q", c.key, tab.view, c.view, w.focusSB, h.a.toast)
		}
	}
}

func TestDocumentViewsStayRefusedOnSQLFromTheSidebar(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.press("ctrl+h")
	h.prefix("T")
	h.want("document engines")
	if !h.a.ws().focusSB {
		t.Error("nothing opened, so the keyboard stays in the sidebar")
	}
}

// TestRefusedKeysSayWhere: a key of another pane names the pane and the key that goes there, and no internal name shows.
func TestRefusedKeysSayWhere(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	say := func(what, want string, keys ...string) {
		t.Helper()
		h.a.toast = "an older message"
		h.prefix(keys...)
		if h.a.toast != want {
			t.Errorf("%s: %q, want %q", what, h.a.toast, want)
		}
	}
	say("close without a tab", "no tabs open", "w")
	say("discard without a tab", "discard changes: nothing to do here", "backspace")
	say("undo without a tab", "undo: nothing to do here", "z")
	say("structure without a tab", "show table structure: nothing to do here", ")")
	say("add row without a tab", "add row works in the data grid", "i")
	h.openCustomers()
	say("sidebar key in the grid", "search sidebar works in the sidebar (C-h goes there)", "F")
	h.press("ctrl+h")
	say("grid key in the sidebar", "add row works in the data grid (C-l goes there)", "i")
	say("grid key in the sidebar", "show filters works in the data grid (C-l goes there)", "f")
	h.prefix(")")
	say("grid key in the structure", "quick filter on this cell works in the data grid (C-d ( goes there)", "x")
	h.prefix("e")
	say("results key in the editor", "copy rows works in the results", "c")
	h.typeText("select * from customers")
	h.press("esc")
	h.prefix("alt+enter")
	say("results key in the editor", "copy rows works in the results (C-j goes there)", "c")
	h.press("ctrl+j")
	say("editor key in the results", "toggle block comment works in the SQL editor (C-k goes there)", "alt+/")
	h.press("ctrl+k", "ctrl+h")
	say("editor key in the sidebar", "beautify SQL works in the SQL editor (C-l goes there)", "i")
	say("no pane has it", "no binding for that key after the prefix (C-d ? lists them)", "~")
}

// TestNoActionNameReachesTheUser: every bound action, from the sidebar with a table open, speaks in the words of the help.
func TestNoActionNameReachesTheUser(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	w := h.a.ws()
	for _, b := range keymap.DefaultBindings() {
		if !strings.Contains(b.Action, "_") {
			continue
		}
		w.focusSB, h.a.toast = true, ""
		h.a.run(b.Action) // the messages that matter come at once
		h.a.overlays = nil
		if strings.Contains(h.a.toast, b.Action) || strings.Contains(h.a.toast, "not available here") {
			t.Errorf("%s: %q", b.Action, h.a.toast)
		}
	}
}
