package ui

import (
	"strings"
	"testing"

	"manydb/internal/config"
)

// TestTopBarKeepsTheState: in a narrow terminal the path gives way, never the safe mode, "● unsaved", READ-ONLY or the
// tag (engine#978: one cell too many took the whole right side away).
func TestTopBarKeepsTheState(t *testing.T) {
	const long = "a_rather_long_name_of_something_that_goes_on_and_on"
	for _, c := range []struct{ what, conn, db, table string }{
		{"short", "shop", "shop", "customers"},
		{"the name of the issue", "127.0.0.1/qa_tui7b_main", "qa_tui7b_main", "aaa"},
		{"a long connection", long, "shop", "customers"},
		{"a long path", long, long, long + "_2026"},
		{"a user in the name", long + "@db.example.com/shop", "shop", "customers"},
		{"wide characters", strings.Repeat("顧客データ", 6), strings.Repeat("店", 21), strings.Repeat("注文", 15) + "x"},
	} {
		h := newHarness(t, func(conn *config.Connection, _ *config.Config) {
			conn.Name, conn.Tag, conn.SafeMode, conn.Encoding = c.conn, "production", "alert2", "latin1"
		})
		h.connect()
		h.openCustomers()
		w := h.a.ws()
		w.conn.ReadOnly = true
		h.a.wss = append(h.a.wss, w)
		h.fake.curDB = c.db
		tt := w.tab().(*tableTab)
		tt.ref.Name = c.table
		for _, unsaved := range []bool{false, true} {
			if unsaved {
				tt.grid.col = 1
				tt.grid.SetCell("changed")
			}
			for W := 20; W <= 130; W++ {
				h.a.w = W
				bar := stripANSI(h.a.topBar())
				if width(bar) != W || strings.Contains(bar, "\n") {
					t.Fatalf("%s: %d cells wide, not %d: %q", c.what, width(bar), W, bar)
				}
				want := []string{"READ-ONLY"}
				if W >= 26 {
					want = append(want, "⚠ Alert Mode 2")
				}
				if unsaved && W >= 37 {
					want = append(want, "● unsaved")
				}
				if W >= 60 {
					want = append(want, " PRODUCTION ", " ● ")
				}
				if W >= 120 {
					want = append(want, "workspace 1/2")
				}
				for _, s := range want {
					if !strings.Contains(bar, s) {
						t.Errorf("%s, %d wide: no %q in %q", c.what, W, s, bar)
					}
				}
				if W >= 100 && !strings.Contains(bar, c.table[len(c.table)-1:]) {
					t.Errorf("%s, %d wide: the end of the table's name is gone: %q", c.what, W, bar)
				}
			}
		}
	}
}

// TestCutMiddleFitsItsWidth: with wide characters the cut could keep one cell too many.
func TestCutMiddleFitsItsWidth(t *testing.T) {
	for _, s := range []string{"顧客データ顧客データ", "a顧客データ顧客デb", strings.Repeat("店", 21), "public.customers_2026"} {
		for w := 0; w <= width(s); w++ {
			if got := cutMiddle(s, w); width(got) > w || w == width(s) && got != s {
				t.Errorf("%q in %d cells: %q (%d)", s, w, got, width(got))
			}
		}
	}
}
