package ui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
)

// Saving a cell from the popover keeps the line breaks that were not edited.
func TestCellPopoverKeepsLineBreaks(t *testing.T) {
	ctrlS := tea.KeyPressMsg{Code: 's', Mod: tea.ModCtrl}
	for _, c := range []struct{ in, edited, want string }{
		{"a\r\nb\r\nc", "a\nB\nc", "a\r\nB\r\nc"},
		{"a\r\nb", "a\nx\nb", "a\r\nx\r\nb"},  // a new line is of the kind the value uses
		{"a\nb\r\nc", "a\nb\nC", "a\nb\r\nC"}, // mixed: each stays
		{"a\rb", "a\nb!", "a\rb!"},            // old Mac
		{"é\r\nü", "è\nü", "è\r\nü"},          // letters that share a first byte
		{"a\r\n\r\nb", "a\nb", "a\r\nb"},      // a line taken out
		{"a\nb", "a\nc", "a\nc"},              // Unix value
		{"a\r\nb", "", ""},                    // emptied
	} {
		saved, calls := "", 0
		d := newCellEdit("note", c.in, func(s string) tea.Cmd { saved = s; calls++; return nil })
		if d.Update(ctrlS); calls != 0 {
			t.Errorf("%q: saving the untouched value staged %q", c.in, saved)
		}
		d.ed.SetText(c.edited)
		if d.Update(ctrlS); saved != c.want {
			t.Errorf("%q edited to %q: saved %q, want %q", c.in, c.edited, saved, c.want)
		}
	}
}

// Numbers that are the same float64 still sort by value.
func TestCompareCellsExactNumbers(t *testing.T) {
	for _, c := range [][2]string{ // each pair: smaller first
		{"-9007199254740993", "-9007199254740992"},
		{"9007199254740992", "9007199254740993"},
		{"9007199254740992.9", "9007199254740993"},
		{"-0.10000000000000000002", "-0.10000000000000000001"},
		{"9", "10"},
		{"1", "1.0"}, // equal numbers stay in the order of their text
	} {
		if got := compareCells(c[0], c[1]); got >= 0 {
			t.Errorf("compareCells(%s, %s) = %d", c[0], c[1], got)
		}
		if got := compareCells(c[1], c[0]); got <= 0 {
			t.Errorf("compareCells(%s, %s) = %d", c[1], c[0], got)
		}
	}
	if compareCells("5", "5") != 0 {
		t.Error("equal values")
	}
}
