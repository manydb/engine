package clip

import "testing"

func TestTerminalMayCopy(t *testing.T) {
	for _, c := range []struct {
		term, program string
		want          bool
	}{{"xterm-256color", "", true}, {"dumb", "", false}, {"xterm-256color", "Apple_Terminal", false}, {"", "", true}, {"xterm-ghostty", "ghostty", true}, {"dumb", "iTerm.app", false}} {
		t.Setenv("TERM", c.term)
		t.Setenv("TERM_PROGRAM", c.program)
		if got := TerminalMayCopy(); got != c.want {
			t.Errorf("TERM=%q TERM_PROGRAM=%q: %v, want %v", c.term, c.program, got, c.want)
		}
	}
}
