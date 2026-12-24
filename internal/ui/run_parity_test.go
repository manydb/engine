package ui

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"manydb/internal/db"
	"manydb/internal/websrc"
)

// The run keys run the same statements in the terminal and in the browser (engine#1020: Run all ran everything in the
// terminal and only the selection in the browser). A selection limits both; one of blanks is none.
func TestParityWhatRuns(t *testing.T) {
	const text = "delete from é;\nselect 7;\nselect 8;  "
	at := func(s string) int { return strings.Index(text, s) }
	cases := []struct {
		name         string
		from, to     int // bytes; the cursor is at to
		current, all []string
	}{
		{"no selection", at(" 7"), at(" 7"), []string{"select 7"}, []string{"delete from é", "select 7", "select 8"}},
		{"one statement", at("select 7"), at("\nselect 8"), []string{"select 7"}, []string{"select 7"}},
		{"made backwards", at("\nselect 8"), at("select 7"), []string{"select 7"}, []string{"select 7"}},
		{"two statements", at("select 7"), len(text), []string{"select 7", "select 8"}, []string{"select 7", "select 8"}},
		{"a part of one", at("select 7"), at(" 7"), []string{"select"}, []string{"select"}},
		{"only blanks", len(text) - 2, len(text), []string{"select 8"}, []string{"delete from é", "select 7", "select 8"}},
	}
	texts := func(st []db.Stmt) (out []string) {
		for _, s := range st {
			out = append(out, strings.TrimSpace(s.Text))
		}
		return out
	}
	h := newHarness(t, nil)
	h.connect()
	h.prefix("e")
	q := h.queryTab()
	for _, c := range cases {
		q.ed.SetText(text)
		q.ed.SelectBytes(c.from, c.to)
		if got := texts(q.currentStmts()); !slices.Equal(got, c.current) {
			t.Errorf("terminal, %s: run_current runs %q, want %q", c.name, got, c.current)
		}
		if got := texts(q.allStmts()); !slices.Equal(got, c.all) {
			t.Errorf("terminal, %s: run_all runs %q, want %q", c.name, got, c.all)
		}
	}

	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed: the browser's half runs in it")
	}
	src, err := filepath.Abs(filepath.Join(websrc.Dir(t, filepath.Join("..", "..")), "src", "utils", "runscope.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(src); err != nil {
		t.Skip("this version of the web app has no runscope.ts")
	}
	for _, c := range cases {
		for _, all := range []bool{false, true} {
			u16 := func(b int) int { return len(utf16.Encode([]rune(text[:b]))) }
			in, _ := json.Marshal([]any{text, map[string]int{"from": min(u16(c.from), u16(c.to)), "to": max(u16(c.from), u16(c.to)), "head": u16(c.to)}, all})
			out, err := exec.Command(node, "--input-type=module", "-e", `const { runScope } = await import(process.argv[1]); console.log(JSON.stringify(runScope(...JSON.parse(process.argv[2]))))`, src, string(in)).CombinedOutput()
			if err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			var body struct {
				Text    string
				Current bool
				Offset  int
			}
			if err := json.Unmarshal(out, &body); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			st, want := db.Split("postgres", body.Text), c.all
			if !all {
				want = c.current
			}
			if body.Current { // as /exec takes it
				s, _ := db.StatementAt(st, body.Offset)
				st = []db.Stmt{s}
			}
			if got := texts(st); !slices.Equal(got, want) {
				t.Errorf("browser, %s, all %v: runs %q, want %q", c.name, all, got, want)
			}
		}
	}
}

// Run all with a selection runs the selection, and the bar says it for both keys before one is pressed.
func TestRunAllRunsTheSelection(t *testing.T) {
	for _, runDefault := range []string{"current", "all"} {
		h := newHarness(t, nil)
		h.a.d.Cfg.Editor.RunDefault = runDefault
		h.connect()
		h.prefix("e")
		q := h.queryTab()
		q.ed.SetText("delete from customers;\nselect 7;")
		h.want("run all")
		q.ed.SelectBytes(23, 32)
		h.want("C-d ↵   C-d M-↵  run selection (1 statement)")
		h.wantNot("run all")
		h.fake.execs = nil
		h.prefix("alt+enter")
		if got := strings.Join(h.fake.execs, "|"); got != "select 7" {
			t.Errorf("run_default = %s: ran %q", runDefault, got)
		}
	}
}
