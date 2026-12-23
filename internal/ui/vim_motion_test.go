package ui

import "testing"

// vimAt is an editor in normal mode with the cursor at p.
func vimAt(text string, p pos) *Editor {
	e := NewEditor("postgres", EditorOpts{TabWidth: 4})
	e.W, e.H = 60, 20
	e.SetText(text)
	e.extra("vim_mode")
	e.cur = p
	return e
}

// keys presses each argument as one key.
func (e *Editor) keys(ks ...string) {
	for _, k := range ks {
		e.Handle(keyMsg(k))
	}
}

func split(s string) (out []string) {
	for _, r := range s {
		out = append(out, string(r))
	}
	return out
}

// #411: every line of these tables is what Vim 9.1 (vim -u NONE -N) makes of the same keys on the same text.
func TestVimMotionsMoveAsInVim(t *testing.T) {
	const text = "select a.b, 'x y'\n\n  from t;"
	for _, c := range []struct {
		from pos
		keys string
		want pos
	}{
		{pos{0, 0}, "w", pos{0, 7}},
		{pos{0, 7}, "w", pos{0, 8}}, // a.b is three words
		{pos{0, 8}, "w", pos{0, 9}},
		{pos{0, 9}, "w", pos{0, 10}},
		{pos{0, 15}, "w", pos{0, 16}},
		{pos{0, 16}, "w", pos{1, 0}}, // an empty line is a word
		{pos{1, 0}, "w", pos{2, 2}},
		{pos{2, 7}, "w", pos{2, 8}},
		{pos{2, 8}, "w", pos{2, 8}},
		{pos{0, 0}, "3w", pos{0, 9}},
		{pos{0, 0}, "e", pos{0, 5}},
		{pos{0, 5}, "e", pos{0, 7}},
		{pos{0, 16}, "e", pos{2, 5}}, // e does not stop on an empty line
		{pos{2, 8}, "b", pos{2, 7}},
		{pos{2, 5}, "b", pos{2, 2}},
		{pos{2, 2}, "b", pos{1, 0}},
		{pos{1, 0}, "b", pos{0, 16}},
		{pos{0, 3}, "b", pos{0, 0}},
		{pos{0, 0}, "b", pos{0, 0}},
		{pos{2, 0}, "$", pos{2, 8}},
		{pos{2, 8}, "0", pos{2, 0}},
		{pos{2, 8}, "^", pos{2, 2}},
		{pos{0, 16}, "l", pos{0, 16}},
		{pos{0, 0}, "2h", pos{0, 0}},
	} {
		e := vimAt(text, c.from)
		e.keys(split(c.keys)...)
		if e.cur != c.want || e.Text() != text {
			t.Errorf("%s from %v: %v, want %v", c.keys, c.from, e.cur, c.want)
		}
	}
}

func TestVimOperatorsAsInVim(t *testing.T) {
	const line, two = "select foo bar", "a b\n  c d\ne"
	for _, c := range []struct {
		text string
		from pos
		keys string
		want string // the text after the keys
		reg  string // what p would put
	}{
		{line, pos{0, 11}, "dw", "select foo ", "bar"},
		{line, pos{0, 13}, "dw", "select foo ba", "r"},
		{line, pos{0, 7}, "dw", "select bar", "foo "},
		{line, pos{0, 0}, "2dw", "bar", "select foo "},
		{line, pos{0, 0}, "9dw", "", line},
		{line, pos{0, 11}, "yw", line, "bar"},
		{line, pos{0, 13}, "dl", "select foo ba", "r"},
		{line, pos{0, 12}, "5dl", "select foo b", "ar"},
		{line, pos{0, 7}, "cwX", "select X bar", "foo"},
		{line, pos{0, 9}, "cwX", "select foX bar", "o"},
		{line, pos{0, 11}, "cwX", "select foo X", "bar"},
		{line, pos{0, 7}, "2cwX", "select X", "foo bar"},
		{line, pos{0, 6}, "cwX", "selectXfoo bar", " "}, // on a blank cw takes the blanks only
		{line, pos{0, 7}, "de", "select  bar", "foo"},
		{line, pos{0, 11}, "db", "select bar", "foo "},
		{line, pos{0, 0}, "db", line, ""},
		{line, pos{0, 7}, "d$", "select ", "foo bar"},
		{line, pos{0, 7}, "d0", "foo bar", "select "},
		{"t.id, x", pos{0, 0}, "dw", ".id, x", "t"},
		{"t.id, x", pos{0, 2}, "cwn", "t.n, x", "id"},
		{two, pos{0, 2}, "dw", "a \n  c d\ne", "b"}, // the last word of a line: the line end stays
		{two, pos{0, 2}, "2dw", "a d\ne", "b\n  c "},
		{two, pos{1, 2}, "db", "a c d\ne", "b\n  "},
		{two, pos{2, 0}, "dj", two, ""}, // no line to go to: nothing happens
		{two, pos{0, 0}, "dk", two, ""},
		{two, pos{1, 0}, "dj", "a b", "  c d\ne"},
		{"a\n\nb", pos{1, 0}, "dw", "a\nb", ""},
	} {
		e := vimAt(c.text, c.from)
		e.keys(split(c.keys)...)
		if e.Text() != c.want || e.vim.reg != c.reg {
			t.Errorf("%s on %q at %v: %q with %q, want %q with %q", c.keys, c.text, c.from, e.Text(), e.vim.reg, c.want, c.reg)
		}
	}
}

// One u takes back a whole change: the text an operator removed and what was typed for it.
func TestVimUndoTakesBackAWholeInsert(t *testing.T) {
	const text = "select foo bar"
	for _, keys := range [][]string{
		{"c", "w", "X", "Y"},
		{"C", "X", "enter", "Y"},
		{"c", "c", "X"},
		{"o", "a", "b", "enter", "c"},
		{"O", "a"},
		{"i", "a", "enter", "b", "backspace", "c"},
		{"A", "a", "tab", "b"},
	} {
		e := vimAt(text, pos{0, 7})
		e.keys("x")
		e.keys(keys...)
		e.keys("esc")
		changed := e.Text()
		e.keys("u")
		if e.Text() != "select oo bar" {
			t.Errorf("%v esc u: %q", keys, e.Text())
		}
		e.keys("ctrl+y")
		if e.Text() != changed {
			t.Errorf("%v: redo gives %q, want %q", keys, e.Text(), changed)
		}
		e.keys("u", "u")
		if e.Text() != text {
			t.Errorf("%v: the second u gives %q", keys, e.Text())
		}
	}
	// two inserts are two steps, and so is what is typed after an arrow key
	e := vimAt("", pos{})
	e.keys("i", "a", "esc", "a", "b", "esc", "a", "c", "left", "d", "esc")
	for _, want := range []string{"abdc", "abc", "ab", "a", ""} {
		if e.Text() != want {
			t.Fatalf("got %q, want %q", e.Text(), want)
		}
		e.keys("u")
	}
}
