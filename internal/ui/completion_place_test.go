package ui

import (
	"fmt"
	"strings"
	"testing"
)

// #401: wherever the cursor is, the list leaves its line alone, stays inside the editor and shows the entry picked.
func TestCompletionListNeverCoversTheTypedLine(t *testing.T) {
	var all []Candidate
	for i := range 12 {
		all = append(all, Candidate{Text: fmt.Sprintf("people_%d", i), Kind: "table"})
	}
	th := NewTheme(configTheme())
	for H := 2; H <= 24; H++ {
		for row := 0; row < H; row++ {
			for _, wrap := range []bool{false, true} {
				e := newEd()
				e.H, e.Opts.Wrap = H, wrap
				e.Complete = func(p string) []Candidate { return all }
				e.SetText(strings.Repeat("\n", H-1))
				e.cur.row = row
				typ(e, "from p")
				for range 11 { // to the last entry
					press(e, kDown)
				}
				lines := strings.Split(stripANSI(e.View(th, true)), "\n")
				shown := 0
				for _, l := range lines {
					if strings.Contains(l, "people_") {
						shown++
					}
				}
				if len(lines) != H || !strings.Contains(lines[row], "from p") || strings.Contains(lines[row], "people_") {
					t.Fatalf("H %d row %d wrap %v: the typed line is covered:\n%s", H, row, wrap, strings.Join(lines, "\n"))
				}
				if want := min(8, max(row, H-row-1)); shown != want {
					t.Fatalf("H %d row %d: %d entries shown, want %d", H, row, shown, want)
				}
				if sel := e.ac.items[e.ac.sel].Text; !strings.Contains(strings.Join(lines, "\n"), "› "+sel) {
					t.Fatalf("H %d row %d: the picked entry %s is not in the list", H, row, sel)
				}
			}
		}
	}
}
