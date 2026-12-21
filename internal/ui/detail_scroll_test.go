package ui

import (
	"fmt"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
)

// detailTab is a tab with many fields, to drive the row-detail pane.
type detailTab struct{ fields, col int }

func (t *detailTab) ID() int                       { return 1 }
func (t *detailTab) Title() string                 { return "t" }
func (t *detailTab) Dirty() bool                   { return false }
func (t *detailTab) Context() string               { return "grid" }
func (t *detailTab) Init() tea.Cmd                 { return nil }
func (t *detailTab) Input(tea.Msg) tea.Cmd         { return nil }
func (t *detailTab) Handle(tea.Msg) tea.Cmd        { return nil }
func (t *detailTab) Action(string) (bool, tea.Cmd) { return false, nil }
func (t *detailTab) View(Theme, int, int) string   { return "" }
func (t *detailTab) DetailCol() int                { return t.col }
func (t *detailTab) DetailKey(string) tea.Cmd      { return nil }
func (t *detailTab) Detail() []string {
	var l []string
	for i := 0; i < t.fields; i++ {
		l = append(l, fmt.Sprintf("field%02d: value%02d", i, i))
	}
	return l
}

// A row with more fields than the pane is tall scrolls to keep the current field in view, and back again.
func TestDetailPaneScrollsToTheCurrentField(t *testing.T) {
	tab := &detailTab{fields: 30}
	w := &Workspace{tabs: []tabber{tab}, cur: 0, focusDetail: true}
	th := NewTheme(config.Defaults().Theme)
	view := func() string { return stripANSI(w.detailView(th, 40, 10)) }

	if v := view(); !strings.Contains(v, "field00") || strings.Contains(v, "field25") {
		t.Fatalf("at the top the first field shows and the 26th does not:\n%s", v)
	}
	tab.col = 25
	v := view()
	if !strings.Contains(v, "field25") || !strings.Contains(v, "value25") {
		t.Fatalf("the current field must be visible after moving down:\n%s", v)
	}
	if strings.Contains(v, "field00") {
		t.Fatalf("the pane should have scrolled past the first field:\n%s", v)
	}
	if n := len(strings.Split(v, "\n")); n != 10 {
		t.Fatalf("the pane stays exactly 10 lines tall, got %d", n)
	}
	tab.col = 24 // moving up one field inside the window does not scroll
	if v2 := view(); !strings.Contains(v2, "field24") || !strings.Contains(v2, "field25") {
		t.Fatalf("one step up should keep both neighbours in view:\n%s", v2)
	}
	tab.col = 0
	if v := view(); !strings.Contains(v, "field00") {
		t.Fatalf("scrolling back to the top should show the first field:\n%s", v)
	}
}
