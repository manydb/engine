package ui

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/store"
)

func TestM15MoveTab(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.a.run("new_query_tab")
	w := h.a.ws()
	if len(w.tabs) != 2 {
		t.Fatalf("%d tabs", len(w.tabs))
	}
	first := w.tabs[0]
	h.a.run("move_tab_left")
	if w.tabs[1] != first || w.cur != 0 {
		t.Errorf("after move left: cur=%d tabs=%v", w.cur, w.tabs)
	}
	h.a.run("move_tab_right")
	if w.tabs[0] != first || w.cur != 1 {
		t.Errorf("after move right: cur=%d", w.cur)
	}
	h.a.run("move_tab_right") // already last
	if w.cur != 1 || !strings.Contains(h.a.toast, "last") {
		t.Errorf("edge: cur=%d toast=%q", w.cur, h.a.toast)
	}
}

func TestM4TabMenu(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.prefix("e")
	h.prefix("e")
	if n := len(h.a.ws().tabs); n != 3 {
		t.Fatalf("%d tabs, want 3", n)
	}
	h.prefix("alt+n") // rename the active (second editor) tab
	setField(t, h, "name", "scratch")
	h.press("enter")
	h.want("scratch")
	h.press("ctrl+d", "alt+p") // unrelated prefix key must not disturb the name
	h.press("esc")
	if got := tabNames(h); got[2] != "scratch" {
		t.Fatalf("names %v", got)
	}
	h.a.ws().selectTab(1)
	h.run("close_tabs_right")
	if n := len(h.a.ws().tabs); n != 2 {
		t.Fatalf("close_tabs_right left %d tabs", n)
	}
	h.run("close_other_tabs")
	if got := tabNames(h); len(got) != 1 {
		t.Fatalf("close_other_tabs left %v", got)
	}
	h.run("close_all_tabs")
	if n := len(h.a.ws().tabs); n != 0 {
		t.Fatalf("close_all_tabs left %d tabs", n)
	}
}

func TestM4CloseOthersAsksAboutUnsavedEdits(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.a.ws().tab().(*tableTab).grid.SetCell("zed") // a pending edit: the table tab is dirty
	h.prefix("e")
	h.run("close_other_tabs")
	h.want("unsaved changes")
	h.press("esc")
	if n := len(h.a.ws().tabs); n != 2 {
		t.Fatalf("declining must keep both tabs, have %d", n)
	}
}

// web#399: the question before a split tab closes names the text that goes, and only what is there.
func TestClosingASplitTabNamesItsText(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	h.typeText("select 1")
	h.run("split_down")
	h.typeText("select 2")
	h.prefix("w")
	h.want(secondLost)
	h.wantNot("Pending edits")
	h.press("esc")
	h.run("close_all_tabs")
	h.want("The text of the second editor of 1 tab will be lost.")
	h.wantNot("Pending edits")
	h.press("esc")
	h.queryTab().inTx = true
	h.prefix("w")
	h.want("Everything since BEGIN is rolled back.")
	h.want(secondLost)
	h.press("y")
	if n := len(h.a.ws().tabs); n != 0 {
		t.Fatalf("%d tabs", n)
	}
}

func TestM4AutoSaveTabsRoundTrip(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want int
	}{{"first", 1}, {"all", 2}, {"none", 0}} {
		h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Editor.AutoSaveTabs = tc.mode })
		h.connect()
		h.prefix("e")
		h.typeText("select 1")
		h.prefix("e")
		h.typeText("select 2")
		h.run("disconnect")
		h.press("enter")
		if h.a.ws() != nil {
			t.Fatalf("%s: still connected", tc.mode)
		}
		if got := len(h.a.d.State.OpenTabs("shop")); got != tc.want {
			t.Fatalf("%s: stored %d tabs, want %d", tc.mode, got, tc.want)
		}
		h.a.inWS = false
		h.connect()
		var texts []string
		for _, tb := range h.a.ws().tabs {
			if q, ok := tb.(*queryTab); ok {
				texts = append(texts, q.ed.Text())
			}
		}
		if len(texts) != tc.want || tc.want > 0 && texts[0] != "select 1" {
			t.Fatalf("%s: restored %v", tc.mode, texts)
		}
	}
}

// Two terminals on one connection (#659): the one that quits last keeps what the other one saved.
func TestSavedTabsOfTwoTerminals(t *testing.T) {
	texts := func(s *store.State) (out []string) {
		for _, o := range s.OpenTabs("shop") {
			out = append(out, o.Text)
		}
		return
	}
	for _, tc := range []struct {
		name, before, a, b, want string
	}{
		{"only the first changed it", "draft", " finished", "", "draft finished"},
		{"only the last changed it", "draft", "", " finished", "draft finished"},
		{"both changed it", "draft", " one", " two", "draft one|draft two"},
		{"a new one, and no editor at all", "", "new", "", "new"},
	} {
		a, b := newHarness(t, nil), newHarness(t, nil)
		b.a.d.State, _ = store.LoadState(a.a.d.State.Path)
		if tc.before != "" {
			a.a.d.State.SetOpenTabs("shop", []store.OpenTab{{Kind: "sql", Text: tc.before}})
		}
		a.connect()
		b.connect()
		for _, x := range []struct {
			h    *harness
			text string
		}{{a, tc.a}, {b, tc.b}} {
			if x.text != "" && tc.before == "" {
				x.h.prefix("e")
			}
			if x.text != "" {
				x.h.press("ctrl+end")
				x.h.typeText(x.text)
			}
		}
		a.a.ws().close()
		b.a.ws().close()
		if got := strings.Join(texts(a.a.d.State), "|"); got != tc.want {
			t.Errorf("%s: stored %q, want %q", tc.name, got, tc.want)
		}
		if tc.name == "both changed it" { // the second text comes back in a tab, and stays until that is closed
			c := newHarness(t, nil)
			c.a.d.State = a.a.d.State
			c.connect()
			if n := len(c.a.ws().tabs); n != 2 {
				t.Fatalf("%d tabs came back", n)
			}
			c.a.ws().close()
			if got := strings.Join(texts(a.a.d.State), "|"); got != tc.want {
				t.Errorf("after the next start: %q", got)
			}
		}
	}
}

// Neither the text of a tab that begins with "-- sensitive" nor what it runs is written (#665); the tab beside it is.
func TestSensitiveTabIsNotStored(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	h.queryTab().ed.SetText("-- sensitive\nselect 'pw'")
	h.press("ctrl+end")
	h.prefix("enter")
	h.want("select 'pw'")
	h.run("explain")
	h.press("esc")
	h.prefix("e")
	h.queryTab().ed.SetText("select 1")
	h.prefix("enter")
	h.a.ws().close()
	dir := filepath.Dir(h.a.d.State.Path)
	filepath.WalkDir(dir, func(p string, d os.DirEntry, _ error) error {
		if b, _ := os.ReadFile(p); strings.Contains(string(b), "'pw'") {
			t.Errorf("%s has it: %s", p, b)
		}
		return nil
	})
	if l := h.a.d.State.OpenTabs("shop"); len(l) != 1 || l[0].Text != "select 1" {
		t.Errorf("tabs: %v", l)
	}
	if l, _ := h.a.d.Hist.List("shop", "", 0); len(l) != 1 || l[0].SQL != "select 1" {
		t.Errorf("history: %v", l)
	}
}

// #937: what is typed is in the file a moment later, without the workspace being closed. A "-- sensitive" tab is not.
func TestTypedSQLIsStoredWhileItIsTyped(t *testing.T) {
	h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Editor.AutoSaveTabs = "all" })
	h.connect()
	w := h.a.ws()
	stored := func() (out []string) {
		again, err := store.LoadState(h.a.d.State.Path) // what the next start finds
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range again.OpenTabs("shop") {
			out = append(out, o.Text)
		}
		return out
	}
	h.prefix("e")
	h.typeText("select 'kept'")
	early, long := w.keepTabs(), w.keepTabs() // a timer ends once
	w.keepTabs()
	h.pump(func() tea.Msg { return early() })
	if got := stored(); len(got) != 0 {
		t.Fatalf("stored while the typing went on: %q", got)
	}
	w.tabsSince = time.Now().Add(-tabsWait) // it went on for long
	h.pump(func() tea.Msg { return long() })
	if got := stored(); !slices.Equal(got, []string{"select 'kept'"}) {
		t.Fatalf("after %s: %q", tabsWait, got)
	}
	h.typeText(" as x")
	h.prefix("e")
	h.queryTab().ed.SetText("-- sensitive\nselect 'pw'")
	late := w.keepTabs()
	h.pump(func() tea.Msg { return late() })
	if got := stored(); !slices.Equal(got, []string{"select 'kept' as x"}) {
		t.Fatalf("after a rest: %q", got)
	}
}
