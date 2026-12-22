package ui

import (
	"testing"

	"manydb/internal/db"
)

// Deleting every row of the last page left "rows 5–4" and an empty grid: the tab goes to the page before.
func TestEmptyLastPageGoesBack(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	tt := h.a.ws().tab().(*tableTab)
	tt.limit, tt.offset = 2, 4 // three rows are left
	h.prefix("r")
	if tt.offset != 2 || h.fake.lastQuery.Offset != 2 {
		t.Fatalf("offset %d, asked for %d", tt.offset, h.fake.lastQuery.Offset)
	}
	h.want("Cy")
}

// An estimated count can be a day old: 100 for a table that has 500 rows must not lead to the first page.
func TestEmptyLastPageIgnoresAnEstimate(t *testing.T) {
	for _, c := range []struct {
		count db.Count
		want  int
	}{{db.Count{N: 100}, 400}, {db.Count{N: 100, Exact: true}, 0}, {db.Count{N: 250, Exact: true}, 200}} {
		tt := &tableTab{limit: 100, offset: 500, counted: true, count: c.count}
		if got := tt.pageBefore(); got != c.want {
			t.Errorf("%+v: offset %d, want %d", c.count, got, c.want)
		}
	}
}
