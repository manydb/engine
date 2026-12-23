package ui

import (
	"testing"

	tea "charm.land/bubbletea/v2"
)

// #417: Up, Down and the page keys come back to the column they started from.
func TestVerticalMovesKeepTheirColumn(t *testing.T) {
	const text = "select id,\n  a_rather_long_column_name,\n  b\n\n  日本語日本語日本語\nfrom people"
	for _, c := range []struct {
		name string
		from pos
		keys []string
		want pos
	}{
		{"down, up", pos{1, 28}, []string{"down", "up"}, pos{1, 28}},
		{"over a short and an empty line", pos{1, 9}, []string{"down", "down", "down", "down"}, pos{5, 9}},
		{"wide letters: by cells", pos{1, 8}, []string{"down", "down", "down"}, pos{4, 5}},
		{"with Shift", pos{1, 9}, []string{"shift+down", "shift+down", "shift+down", "shift+down"}, pos{5, 9}},
		{"a sideways move forgets it", pos{1, 28}, []string{"down", "left", "right", "up"}, pos{1, 3}},
		{"an edit forgets it", pos{1, 28}, []string{"down", "x", "backspace", "up"}, pos{1, 3}},
	} {
		e := NewEditor("postgres", EditorOpts{})
		e.W, e.H = 60, 20
		e.SetText(text)
		e.cur = c.from
		e.keys(c.keys...)
		if e.cur != c.want {
			t.Errorf("%s: %v, want %v", c.name, e.cur, c.want)
		}
	}
	e := NewEditor("postgres", EditorOpts{})
	e.W, e.H = 60, 4
	e.SetText(text)
	e.cur = pos{0, 8}
	press(e, tea.KeyPressMsg{Code: tea.KeyPgDown}, tea.KeyPressMsg{Code: tea.KeyPgDown}) // over the empty line
	if e.cur != (pos{5, 8}) {
		t.Errorf("PgDn: %v", e.cur)
	}
	e.H, e.top, e.cur = 20, 0, pos{1, 28}
	e.Handle(tea.KeyPressMsg{Code: tea.KeyDown})
	e.ClickAt(e.gutterW()+3, 2)
	e.keys("up")
	if e.cur != (pos{1, 3}) {
		t.Errorf("a click forgets it: %v", e.cur)
	}
}

// As in Vim 9.1.
func TestVimVerticalMovesKeepTheirColumn(t *testing.T) {
	const text = "select id\nab\n\nfrom people_and_more"
	for _, c := range []struct {
		from pos
		keys string
		want pos
	}{
		{pos{0, 6}, "jjj", pos{3, 6}},
		{pos{0, 6}, "3j", pos{3, 6}},
		{pos{0, 6}, "j2j", pos{3, 6}},
		{pos{0, 2}, "$jk", pos{0, 8}},
		{pos{0, 2}, "$jjj", pos{3, 19}}, // $ stays at the line ends
		{pos{0, 6}, "jhjj", pos{3, 0}},
		{pos{0, 6}, "vjjj", pos{3, 6}},
	} {
		e := vimAt(text, c.from)
		e.keys(split(c.keys)...)
		if e.cur != c.want {
			t.Errorf("%s from %v: %v, want %v", c.keys, c.from, e.cur, c.want)
		}
	}
}
