package ui

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// wantDialog looks for text in the dialog on top as it reads: a long line is broken wherever the dialog ends.
func (h *harness) wantDialog(text string) {
	h.t.Helper()
	joined := func(s string) string {
		return strings.Join(strings.Fields(strings.NewReplacer("│", " ").Replace(s)), "")
	}
	if len(h.a.overlays) == 0 || !strings.Contains(joined(topView(h)), joined(text)) {
		h.t.Fatalf("no dialog with %q:\n%s", text, h.screen())
	}
}

// Only what was done gets the green check mark.
func TestRefusalsAreNotShownAsSuccess(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.want("✓ connected to shop")
	h.run("close_pane")
	h.want("• there is one pane: nothing to close")
	h.wantNot("✓")
	h.a.did("saved x")
	h.want("✓ saved x")
	h.a.say("select or open a table first")
	h.want("• select or open a table first")
	h.a.counted(0, "replaced 0 cell(s)")
	h.want("• replaced 0 cell(s)")
	h.a.fail(errors.New("no"))
	h.want("✗ no")
	h.a.trouble = "the disk is full"
	h.a.did("saved x")
	h.want("✗ saved x  ·  the disk is full")
	h.a.did("saved x")
	h.want("✓ saved x")
}

// A message written with did claims a success, so it must not be one of the words a refusal starts with.
func TestDidIsForThingsDone(t *testing.T) {
	fs, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, f := range fs {
		if !strings.HasSuffix(f.Name(), ".go") || strings.HasSuffix(f.Name(), "_test.go") {
			continue
		}
		b, _ := os.ReadFile(f.Name())
		for i, l := range strings.Split(string(b), "\n") {
			_, msg, ok := strings.Cut(l, `.did("`)
			if !ok {
				continue
			}
			n++
			for _, bad := range []string{"no ", "nothing", "cannot", "not supported", "still ", "first\"", "is not ", "…\"", "wait"} {
				if strings.Contains(msg, bad) && !strings.HasPrefix(msg, "variables saved") {
					t.Errorf("%s:%d: %s", f.Name(), i+1, strings.TrimSpace(l))
				}
			}
		}
	}
	if n < 80 {
		t.Errorf("only %d messages of success found", n)
	}
}

// A message is readable at every size: beside the place, alone on its line, or over the body.
func TestMessagesAreWholeAtSmallSizes(t *testing.T) {
	const long = "tool paths set for this session (shop comes from /etc/manydb/shared/team.toml)"
	for _, sz := range [][2]int{{120, 36}, {80, 24}, {60, 15}, {40, 10}} {
		h := newHarness(t, nil)
		h.connect()
		h.openCustomers()
		h.size(sz[0], sz[1])
		for _, zen := range []bool{false, true} {
			if zen {
				h.a.ws().togglePanels()
			}
			for _, msg := range []string{"there is one pane: nothing to close", long} {
				h.a.say("%s", msg)
				s := h.screen()
				if words := strings.Join(strings.Fields(s), ""); !strings.Contains(words, strings.ReplaceAll("•"+msg, " ", "")) {
					t.Errorf("%dx%d zen %v: %q is cut:\n%s", sz[0], sz[1], zen, msg, s)
				}
				h.fits("message")
			}
		}
	}
}
