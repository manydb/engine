package ui

import (
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"manydb/internal/db"
)

func wideRows(rows, cols int) ([]gridCol, [][]any) {
	gc := make([]gridCol, cols)
	for c := range gc {
		gc[c] = gridCol{Name: fmt.Sprintf("c%d", c), Type: "text", PK: c == 0, Width: 10, Sized: true}
	}
	out := make([][]any, rows)
	for r := range out {
		out[r] = make([]any, cols)
		for c := range out[r] {
			out[r][c] = fmt.Sprintf("r%d c%d", r, c)
		}
	}
	return gc, out
}

// The grid keeps one copy of a loaded row until the row is edited: only the rows an edit changes get their own values
// and a map of changed cells, and no edit reaches the values as loaded (the key of an UPDATE, and what an export reads).
func TestOnlyEditedRowsAreCopied(t *testing.T) {
	const loaded = 6
	for _, tc := range []struct {
		name   string
		do     func(g *Grid)
		copied int // loaded rows that got a copy
		kinds  []db.ChangeKind
	}{
		{"nothing", func(g *Grid) {}, 0, nil},
		{"set a cell", func(g *Grid) { g.SetCell("x") }, 1, []db.ChangeKind{db.Update}},
		{"set the key", func(g *Grid) { g.GoCol(0, false); g.SetCell("x") }, 1, []db.ChangeKind{db.Update}},
		{"set a selection", func(g *Grid) { g.GoRow(2, true); g.SetColumn("x") }, 3, []db.ChangeKind{db.Update, db.Update, db.Update}},
		{"paste cells", func(g *Grid) { g.PasteCells([][]string{{"x", "y"}, {"z"}}) }, 2, []db.ChangeKind{db.Update, db.Update}},
		{"replace", func(g *Grid) { g.Replace(FindSpec{Text: "r4 c1", Op: FindContains}, "x", true) }, 1, []db.ChangeKind{db.Update}},
		{"delete", func(g *Grid) { g.DeleteRows() }, 1, []db.ChangeKind{db.Delete}},
		{"duplicate, then edit the copy", func(g *Grid) { g.DuplicateRows(); g.SetCell("x") }, 0, []db.ChangeKind{db.Insert}},
		{"add a row", func(g *Grid) { g.AddRow(); g.SetCell("x") }, 0, []db.ChangeKind{db.Insert}},
		{"paste rows", func(g *Grid) { g.PasteRows([][]string{{"9", "x"}}) }, 0, []db.ChangeKind{db.Insert}},
		{"sort, then set a cell", func(g *Grid) { g.SortLocal("c1", -1); g.SetCell("x") }, 1, []db.ChangeKind{db.Update}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cols, rows := wideRows(loaded, 3)
			_, want := wideRows(loaded, 3)
			g := &Grid{Editable: true, W: 80, H: 20}
			g.SetData(cols, rows[:4])
			g.Append(rows[4:])
			g.GoCol(1, false)
			check := func(when string, copied int) {
				t.Helper()
				n := 0
				for _, r := range g.Rows {
					if r.State != rowNew && (&r.Cur[0] != &r.Orig[0] || r.Dirty != nil) {
						n++
					}
				}
				if n != copied {
					t.Errorf("%s: %d loaded rows have a copy, want %d", when, n, copied)
				}
				if !reflect.DeepEqual(rows, want) {
					t.Fatalf("%s: an edit reached the loaded values: %v", when, rows)
				}
			}
			kinds := func() (k []db.ChangeKind) {
				for _, c := range g.Changes(db.ObjRef{Name: "t"}) {
					k = append(k, c.Kind)
					if c.Kind != db.Insert && (len(c.Key) != 1 || !strings.HasSuffix(fmt.Sprint(c.Key[0].Val), " c0")) {
						t.Errorf("a change is not keyed by the loaded value: %v", c.Key)
					}
				}
				return k
			}
			tc.do(g)
			_ = g.View(NewTheme(configTheme()), true)
			check("after the edit", tc.copied)
			if k := kinds(); !reflect.DeepEqual(k, tc.kinds) {
				t.Errorf("changes %v, want %v", k, tc.kinds)
			}
			for g.Undo() {
			}
			check("after undo", 0)
			if g.HasPending() || len(g.Rows) != loaded {
				t.Errorf("after undo: pending %v, %d rows", g.HasPending(), len(g.Rows))
			}
			for g.Redo() {
			}
			check("after redo", tc.copied)
			if k := kinds(); !reflect.DeepEqual(k, tc.kinds) {
				t.Errorf("changes after redo %v, want %v", k, tc.kinds)
			}
			g.DiscardPending()
			check("after discard", 0)
			if g.HasPending() || len(g.Rows) != loaded {
				t.Errorf("after discard: pending %v, %d rows", g.HasPending(), len(g.Rows))
			}
			g.SetCell("again") // a discarded row is copied again before it changes
			check("after another edit", 1)
		})
	}
}

// B/op and allocs/op are for 10,000 rows; held-B/row is what the grid keeps beside the result itself.
func benchLoadRows(b *testing.B, cols int, load func(g *Grid, cols []gridCol, rows [][]any)) {
	const n = 10000
	gc, rows := wideRows(n, cols)
	held := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	fresh := func() *Grid {
		g := &Grid{Editable: true, W: 120, H: 40}
		g.SetData(append([]gridCol(nil), gc...), nil) // the widths are known: only the rows are measured
		return g
	}
	before := held()
	g := fresh()
	load(g, gc, rows)
	perRow := float64(held()-before) / n
	runtime.KeepAlive(g)
	b.ReportAllocs()
	for b.Loop() {
		load(fresh(), gc, rows)
	}
	b.ReportMetric(perRow, "held-B/row")
	runtime.KeepAlive(rows)
}

func BenchmarkSetData(b *testing.B) {
	for _, cols := range []int{10, 50} {
		b.Run(fmt.Sprintf("%dcols", cols), func(b *testing.B) {
			benchLoadRows(b, cols, func(g *Grid, gc []gridCol, rows [][]any) { g.SetData(append([]gridCol(nil), gc...), rows) })
		})
	}
}

func BenchmarkAppend(b *testing.B) {
	for _, cols := range []int{10, 50} {
		b.Run(fmt.Sprintf("%dcols", cols), func(b *testing.B) {
			benchLoadRows(b, cols, func(g *Grid, _ []gridCol, rows [][]any) { g.Append(rows) })
		})
	}
}
