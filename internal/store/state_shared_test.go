package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A web server that runs while the terminal saves its tabs must restore those, not the ones it read at its start.
func TestStateSeesOtherProcess(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.json")
	a, _ := LoadState(p)
	b, _ := LoadState(p)
	for _, text := range []string{"select 1", "select 2"} { // the same length: the size alone tells nothing
		if err := a.SetOpenTabs("c", []OpenTab{{Kind: "sql", Text: text}}); err != nil {
			t.Fatal(err)
		}
		if l := b.OpenTabs("c"); len(l) != 1 || l[0].Text != text {
			t.Fatalf("the other process sees %+v, want %q", l, text)
		}
	}
}

func TestStateKeepsTheRestOfAnotherShape(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.json")
	os.WriteFile(p, []byte(`{"pane_sizes":[1],"open_tabs":{"c":[{"kind":"sql","text":"keep me"}]}}`), 0o600)
	s, err := LoadState(p)
	if err != nil || s.Recovered != "" {
		t.Fatalf("%v %q", err, s.Recovered)
	}
	if l := s.OpenTabs("c"); len(l) != 1 || l[0].Text != "keep me" {
		t.Fatalf("%+v", l)
	}
}

func TestSecondCorruptStateKeepsTheFirst(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.json")
	for _, bad := range []string{"{one", "{two"} {
		os.WriteFile(p, []byte(bad), 0o600)
		s, err := LoadState(p)
		if err != nil || !strings.Contains(s.Recovered, ".corrupt") {
			t.Fatalf("%v %q", err, s.Recovered)
		}
	}
	if b, _ := os.ReadFile(p + ".corrupt"); string(b) != "{one" {
		t.Fatalf("the first broken file was overwritten: %q", b)
	}
	os.WriteFile(p, nil, 0o600)
	if s, err := LoadState(p); err != nil || s.Recovered != "" {
		t.Fatalf("an empty file: %v %q", err, s.Recovered)
	}
}

func TestHistoryTroubleIsToldOnce(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "history")
	os.WriteFile(dir, nil, 0o600) // a file in the way of the folder fails for root too
	h := &History{Dir: dir}
	told := func() int {
		n := 0
		for range 3 {
			h.Append("c", HistoryEntry{SQL: "select 1"})
			if h.Trouble() != "" {
				n++
			}
		}
		return n
	}
	if n := told(); n != 1 {
		t.Fatalf("told %d times", n)
	}
	os.Remove(dir)
	if n := told(); n != 0 {
		t.Fatalf("told %d times while it works", n)
	}
	os.RemoveAll(dir)
	os.WriteFile(dir, nil, 0o600)
	if n := told(); n != 1 {
		t.Fatalf("a second failure: told %d times", n)
	}
}
