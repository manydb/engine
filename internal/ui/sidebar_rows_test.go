package ui

import (
	"fmt"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// Every rows() of the tests is compared with a freshly built list, so anything the list depends on that the kept
// copy does not follow fails whichever test reaches it.
func init() { checkRows = true }

func manyObjects(n int) []db.Object {
	objs := make([]db.Object, n)
	for i := range objs {
		k := db.KindTable
		if i%10 == 9 {
			k = db.KindView
		}
		objs[i] = db.Object{ObjRef: db.ObjRef{Schema: "public", Name: fmt.Sprintf("table_%05d_with_a_long_name", i), Kind: k}, Detail: "12345 rows"}
	}
	return objs
}

func bigSidebar(tb testing.TB, n int) *harness {
	h := newHarness(tb, func(_ *config.Connection, c *config.Config) {})
	h.a.d.NoTimers = true
	h.fake.objs = manyObjects(n)
	h.press("enter")
	if h.a.ws() == nil || len(h.a.ws().sb.objs) != n {
		tb.Fatalf("the sidebar did not load %d objects", n)
	}
	return h
}

// One iteration is a cursor key in the sidebar and the frame after it, with 5,000 tables listed.
func BenchmarkSidebarKeyAndFrame(b *testing.B) {
	h := bigSidebar(b, 5000)
	checkRows = false
	defer func() { checkRows = true }()
	b.ReportAllocs()
	for i := 0; b.Loop(); i++ {
		h.a.Update(keyMsg([]string{"down", "up"}[i%2]))
		_ = h.a.render()
	}
}

// A frame and a cursor key cost the same whether the sidebar lists 50 objects or 5,000: the list is not built again
// for them (it was: a frame made 3,000 allocations with 50 objects and 17,900 with 5,000).
func TestSidebarCostDoesNotGrowWithTheObjects(t *testing.T) {
	cost := func(n int) (frame, key float64) {
		h := bigSidebar(t, n)
		checkRows = false
		defer func() { checkRows = true }()
		h.a.render()
		frame = testing.AllocsPerRun(5, func() { h.a.render() })
		key = testing.AllocsPerRun(5, func() {
			h.a.Update(keyMsg("down"))
			h.a.Update(keyMsg("up"))
		})
		return frame, key
	}
	smallFrame, smallKey := cost(50)
	bigFrame, bigKey := cost(5000)
	if bigFrame > smallFrame*1.1+50 {
		t.Errorf("a frame allocates %.0f times with 5,000 objects and %.0f with 50", bigFrame, smallFrame)
	}
	if bigKey > smallKey*1.1+50 {
		t.Errorf("two cursor keys allocate %.0f times with 5,000 objects and %.0f with 50", bigKey, smallKey)
	}
}

// The kept list follows what it is built from: the search text, the tab, pins, expanded columns and a reload that
// hands the same slice back with other content.
func TestSidebarRowsFollowTheirInputs(t *testing.T) {
	h := bigSidebar(t, 30)
	sb := h.a.ws().sb
	names := func() (out []string) {
		for _, r := range sb.rows() {
			if r.kind == sbObject {
				out = append(out, r.obj.Name)
			}
		}
		return out
	}
	if n := len(names()); n != 30 {
		t.Fatalf("%d objects listed, want 30", n)
	}
	h.press("/")
	h.typeText("00007")
	if got := names(); len(got) != 1 || got[0] != "table_00007_with_a_long_name" {
		t.Fatalf("after a search: %v", got)
	}
	h.press("esc")
	if n := len(names()); n != 30 {
		t.Fatalf("%d objects after the search was cleared, want 30", n)
	}
	pin := func() {
		if _, err := h.a.d.State.TogglePin(sb.w.conn.Name, "public.table_00003_with_a_long_name"); err != nil {
			t.Fatal(err)
		}
	}
	pin() // a pinned table is listed a second time, on top
	if got := names(); len(got) != 31 || got[0] != "table_00003_with_a_long_name" {
		t.Fatalf("after pinning: %d rows, first %q", len(got), got[0])
	}
	pin()
	if n := len(names()); n != 30 {
		t.Fatalf("%d rows after unpinning, want 30", n)
	}
	h.press("2")
	if n := len(sb.rows()); n != 0 {
		t.Fatalf("%d saved queries listed, want none", n)
	}
	h.press("1")
	// a driver that keeps its list and hands the same slice out again, changed: the reload shows the change
	checkRows = false // until the reload the sidebar holds that very slice, so the kept rows and a fresh build differ
	h.fake.objs[0].Name = "renamed_elsewhere"
	h.press("r")
	checkRows = true
	if got := names(); len(got) != 30 || got[0] != "renamed_elsewhere" {
		t.Fatalf("after a reload: %v", got[:1])
	}
}
