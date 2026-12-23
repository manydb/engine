package ui

import (
	"fmt"
	"testing"

	"manydb/internal/config"
	"manydb/internal/keymap"
)

// Every HasPending of the tests still walks the rows of a grid it takes for untouched, and panics on an edit that
// did not go through snapshot().
func init() { checkUntouched = true }

func resultRows(n int) [][]any {
	rows := make([][]any, n)
	for i := range rows {
		rows[i] = []any{int64(i), fmt.Sprintf("name %d", i), nil}
	}
	return rows
}

// bigResult shows an n-row result in a query tab, with the cursor in the rows.
func bigResult(tb testing.TB, n int) *harness {
	h := newHarness(tb, func(_ *config.Connection, c *config.Config) {})
	h.a.d.NoTimers = true
	h.fake.rows = resultRows(n)
	h.connect()
	queryResult(h, "select * from customers")
	if q := h.queryTab(); len(q.res) == 0 || q.res[0].grid == nil || len(q.res[0].grid.Rows) != n {
		tb.Fatalf("no result of %d rows:\n%s", n, h.screen())
	}
	return h
}

// One iteration is a cursor key in a 100,000-row result and the frame after it.
func BenchmarkKeyAndFrameInLargeResult(b *testing.B) {
	h := bigResult(b, 100000)
	checkUntouched = false
	defer func() { checkUntouched = true }()
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		h.a.Update(keyMsg([]string{"down", "up"}[i%2]))
		_ = h.a.render()
	}
}

// A cursor key copies no key map: it made 31 allocations (42 KB) to work out a Quit hint that only Ctrl+C shows.
func TestCursorKeyAllocations(t *testing.T) {
	h := bigResult(t, 50)
	checkUntouched = false
	defer func() { checkUntouched = true }()
	// 9 here, with and without the race detector; it was 31. The limit leaves room for a new check on the way of a key.
	if n := testing.AllocsPerRun(20, func() { h.a.Update(keyMsg("down")); h.a.Update(keyMsg("up")) }) / 2; n > 20 {
		t.Errorf("a cursor key allocates %.0f times, want at most 20", n)
	}
	h.press("ctrl+c") // the hint itself still works
	h.want("Quit with")
}

// The hints of a frame read the key map without copying it: Bindings hands out one list per context.
func TestBindingsAreNotCopied(t *testing.T) {
	km, err := keymap.Build("C-d", map[string][]string{"commit": {"x"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, ctx := range []string{keymap.Global, keymap.Grid, keymap.Editor, keymap.Results, keymap.Sidebar} {
		if n := testing.AllocsPerRun(10, func() { km.Bindings(ctx) }); n != 0 {
			t.Errorf("Bindings(%q) allocates %.0f times", ctx, n)
		}
		l := km.Bindings(ctx)
		if len(l) == 0 {
			t.Fatalf("no bindings in %q", ctx)
		}
		first := l[0]
		_ = append(l, keymap.Binding{Action: "scribble"}) // a caller's append must not reach the shared list
		l = km.Bindings(ctx)
		if l[0] != first || l[len(l)-1].Action == "scribble" {
			t.Errorf("Bindings(%q) changed after a caller appended to it", ctx)
		}
	}
}

// A frame asks every result of every tab whether it holds edits. An unedited grid answers without looking at its
// rows; after an edit and after undoing it the rows decide again.
func TestHasPendingSkipsAnUntouchedGrid(t *testing.T) {
	checkUntouched = false
	defer func() { checkUntouched = true }()
	g := &Grid{Editable: true, W: 80, H: 20}
	g.SetData([]gridCol{{Name: "id", PK: true}, {Name: "name"}}, [][]any{{int64(1), "a"}, {int64(2), "b"}})
	rows := g.Rows
	g.Rows = make([]*gridRow, 1000) // nil rows: walking them would panic
	if g.HasPending() {
		t.Fatal("an untouched grid reports pending edits")
	}
	g.Rows = rows
	if !g.SetCell("z") || !g.HasPending() {
		t.Fatal("an edit is not reported")
	}
	if !g.Undo() || g.HasPending() {
		t.Fatal("after undoing the only edit something is still pending")
	}
	if !g.Redo() || !g.HasPending() {
		t.Fatal("after redoing the edit nothing is pending")
	}
	g.DiscardPending()
	if g.HasPending() {
		t.Fatal("after discarding something is still pending")
	}
	if !g.AddRow() || !g.HasPending() {
		t.Fatal("a new row is not reported")
	}
}
