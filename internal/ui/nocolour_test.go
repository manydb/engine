package ui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
)

// noColour switches h to a terminal without colours, and back at the end of the test.
func noColour(t *testing.T, h *harness) {
	t.Cleanup(func() { noColours = false })
	h.a.Update(tea.ColorProfileMsg{Profile: colorprofile.ASCII})
}

// plainScreen is the screen as a terminal without colours gets it: with its other attributes.
func (h *harness) plainScreen() string {
	var sb strings.Builder
	w := &colorprofile.Writer{Forward: &sb, Profile: colorprofile.ASCII}
	w.WriteString(h.a.View().Content)
	return sb.String()
}

// reversed are the texts drawn in reverse video.
func reversed(s string) []string {
	var out []string
	on, cur := false, ""
	for len(s) > 0 {
		seq, _, n, _ := ansi.DecodeSequence(s, 0, nil)
		s = s[n:]
		switch {
		case strings.HasPrefix(seq, "\x1b[") && strings.HasSuffix(seq, "m"):
			was := on
			on = false
			for _, p := range strings.Split(strings.TrimSuffix(seq[2:], "m"), ";") {
				on = on || p == "7"
			}
			if was && !on {
				out, cur = append(out, strings.TrimSpace(cur)), ""
			}
		case on:
			cur += seq
		}
	}
	return out
}

func (h *harness) wantReversed(text string) {
	h.t.Helper()
	for _, r := range reversed(h.plainScreen()) {
		if r == text {
			return
		}
	}
	h.t.Fatalf("%q is not marked, only %q:\n%s", text, reversed(h.plainScreen()), h.screen())
}

func TestStateShowsWithoutColours(t *testing.T) {
	h := newHarness(t, nil)
	noColour(t, h)
	h.connect()
	h.openCustomers()
	h.wantReversed("1 ▦ customers")
	h.wantReversed("1") // the cursor
	h.press("l")
	h.wantReversed("Ann")
	h.press("e")
	h.typeText("a")
	h.press("enter", "down", "down")
	h.prefix("delete")
	h.want("1*│")
	h.want("3-│")
	h.press("up", "up")
	h.prefix("i")
	h.want("+│")
	h.press("shift+down")
	n := len(reversed(h.plainScreen()))
	h.press("shift+left")
	if m := len(reversed(h.plainScreen())); m <= n {
		t.Errorf("a wider selection marks no more cells: %d, %d", n, m)
	}
	h.a.fail(errText1{})
	h.want("✗ it broke")
	h.a.did("it works")
	h.want("✓ it works")
}

type errText1 struct{}

func (errText1) Error() string { return "it broke" }

func TestEditorAndFieldsWithoutColours(t *testing.T) {
	h := newHarness(t, nil)
	noColour(t, h)
	h.connect()
	h.prefix("e")
	h.typeText("select abc") // the cursor is on the blank after it
	h.wantReversed("")
	h.press("shift+left", "shift+left")
	found := strings.Join(reversed(h.plainScreen()), "|")
	if !strings.Contains(found, "b|c") {
		t.Errorf("cursor and selection are not marked: %q", found)
	}
	h.prefix("p")
	if len(reversed(h.plainScreen())) == 0 {
		t.Error("no cursor and no selected entry in the list")
	}
	h.want("▸ ")
}

func TestColoursStayWhereThereAreSome(t *testing.T) {
	h := newHarness(t, nil)
	h.a.Update(tea.ColorProfileMsg{Profile: colorprofile.TrueColor})
	h.connect()
	h.openCustomers()
	if r := reversed(h.a.View().Content); len(r) > 0 {
		t.Errorf("reverse video on a terminal with colours: %q", r)
	}
	h.press("l", "e")
	h.typeText("a")
	h.press("enter")
	h.wantNot("1*")
}

func TestDumbTerminalKeepsReverseVideo(t *testing.T) {
	t.Setenv("TERM", "dumb")
	dumb := len(ProgramOptions())
	t.Setenv("TERM", "xterm-256color")
	if n := len(ProgramOptions()); dumb != n+1 {
		t.Errorf("%d options on a dumb terminal, %d on another", dumb, n)
	}
}
