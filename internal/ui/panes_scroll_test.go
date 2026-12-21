package ui

import (
	"strings"
	"testing"

	"manydb/internal/config"
)

// Scrolling right stops at the widest line instead of running into empty space, and a window with
// nothing wider than itself does not scroll sideways at all.
func TestPaneDlgHorizontalScrollIsBounded(t *testing.T) {
	th := NewTheme(config.Defaults().Theme)
	wide := strings.Repeat("0123456789", 10) + "END" // 103 cells
	d := &paneDlg{title: "t", lines: func(Theme, int) []string { return []string{wide, "short"} }}

	d.left = 10000 // a key held down
	out := stripANSI(d.View(th, 60, 20))
	if d.left != 103-(58-4) { // the visible text is w-4 = 54 cells: the last position shows the line's end
		t.Fatalf("left should stop at the widest line, got %d", d.left)
	}
	if !strings.Contains(out, "END") {
		t.Fatalf("the end of the widest line must still be visible:\n%s", out)
	}

	d = &paneDlg{title: "t", lines: func(Theme, int) []string { return []string{"short"} }, left: 40}
	d.View(th, 60, 20)
	if d.left != 0 {
		t.Fatalf("nothing is wider than the window, so left must be 0, got %d", d.left)
	}
}
