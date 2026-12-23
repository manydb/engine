package ui

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

var smallSizes = [][2]int{{80, 24}, {60, 15}, {40, 10}}

// The pane that has the keys is on screen, also where two panes have no room.
func TestFocusedSidebarShowsInANarrowTerminal(t *testing.T) {
	h := newHarness(t, nil)
	h.size(40, 10)
	h.press("enter")
	h.want("OBJECTS")
	h.want("▦ customers")
	h.fits("sidebar alone")
	h.press("enter")
	h.want("ann@x.io")
	h.want("DATA")
	h.prefix("alt+h")
	h.want("OBJECTS")
	h.want("▦ customers")
	h.click(8, 6)
	h.fits("sidebar after a click")
	h.size(80, 24)
	h.want("OBJECTS")
	h.want("▦ orders")
	h.want("ann@x.io")
	h.size(40, 10)
	h.prefix("alt+l")
	h.want("DATA")
	h.want("ann@x.io")
}

// Every question shows its answers whole, whatever it asks.
func TestQuestionsShowTheirAnswersAtSmallSizes(t *testing.T) {
	sql := []string{"On shop · shop.public"}
	for i := range 1200 {
		sql = append(sql, fmt.Sprintf("UPDATE customers SET name = 'something quite long' WHERE id = %d", i))
	}
	for _, sz := range smallSizes {
		for i, d := range []*confirmDlg{
			{title: "Delete 1 row?", yes: "Delete", danger: true},
			{title: "Overwrite /home/someone/reports/a/very/long/path/to/the-file-of-the-year.sql?", yes: "Overwrite", danger: true},
			{title: "Alert Mode 1: send to the server?", lines: sql, yes: "Send"},
			{title: "Alert Mode 1: send to the server?", lines: sql, yes: "Send", danger: true, scroll: 1150},
			{title: "Send " + strings.Repeat("a long question ", 40) + "?", lines: sql, yes: "Send without transaction", danger: true},
			{title: "値を" + strings.Repeat("上書き", 30) + "?", lines: []string{strings.Repeat("日本語", 90)}, yes: "上書き", danger: true},
		} {
			h := newHarness(t, nil)
			h.connect()
			h.a.push(d)
			h.size(sz[0], sz[1])
			name := fmt.Sprintf("question %d at %dx%d", i, sz[0], sz[1])
			keys := "↵/y"
			no := "Cancel  Esc/n"
			if d.danger {
				keys, no = "y", "Cancel  ↵/Esc/n"
			}
			s := strings.Join(strings.Fields(strings.NewReplacer("│", " ", "╯", " ").Replace(h.screen())), " ")
			for _, want := range []string{d.yes + " " + keys + " ", strings.Join(strings.Fields(no), " ")} {
				if !strings.Contains(s, want) {
					t.Errorf("%s: %q is missing\n%s", name, want, h.screen())
				}
			}
			if len(d.lines) > 1 && !strings.Contains(s, "scroll") {
				t.Errorf("%s: nothing says that there is more\n%s", name, h.screen())
			}
			h.fits(name)
		}
	}
}

// Resizing with a dialog, an edit or a query open keeps what was typed and where the keys go.
func TestResizeKeepsWhatIsOpen(t *testing.T) {
	sizes := [][2]int{{40, 10}, {200, 50}, {10, 3}, {1, 1}, {0, 0}, {60, 15}, {80, 24}, {120, 36}}
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.press("l", "e")
	h.typeText("xy")
	around := func(what string, check func()) {
		t.Helper()
		for _, s := range sizes {
			h.a.Update(tea.WindowSizeMsg{Width: s[0], Height: s[1]})
			_ = h.a.View()
			if s[0] >= 40 {
				h.fits(what)
				check()
			}
		}
	}
	around("cell edit", func() {
		if g := h.a.ws().tab().(*tableTab).grid; g.edit == nil || g.edit.Value() != "Annxy" {
			t.Fatal("the cell edit is gone")
		}
	})
	h.typeText("z")
	h.press("enter")
	h.want("Annxyz")
	h.prefix("p")
	h.typeText("ord")
	around("list", func() {
		if p, ok := h.a.overlays[0].(*pickerDlg); !ok || p.q.Value() != "ord" {
			t.Fatal("the typed text is gone")
		}
		h.want("orders")
	})
	h.press("esc")
	h.prefix("e")
	h.typeText("select 1")
	q := queryTab1(h)
	q.running = true
	around("running query", func() {
		if h.a.ws().tab() != tabber(q) || h.a.ws().focusSB {
			t.Fatal("the focus moved")
		}
	})
	q.running = false
	h.typeText("23")
	if q.ed.Text() != "select 123" {
		t.Errorf("typed after it: %q", q.ed.Text())
	}
}

func queryTab1(h *harness) *queryTab { return h.a.ws().tab().(*queryTab) }
