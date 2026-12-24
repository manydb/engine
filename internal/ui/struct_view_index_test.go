package ui

import "testing"

// The method and the condition are cells like the name and the columns, as in the browser.
func TestIndexMethodAndConditionAreEdited(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.run("show_index")
	h.press("i")
	tt := h.a.ws().tab().(*tableTab)
	for col, text := range map[int]string{icName: "by_name", icCols: "name", icAlgo: "hash", icCond: "id > 1"} {
		tt.idxGrid.GoCol(col, false)
		h.press("enter", "ctrl+u")
		h.typeText(text)
		h.press("enter")
	}
	h.prefix("s")
	new := h.fake.lastNew
	if new == nil {
		h.press("y")
		new = h.fake.lastNew
	}
	for _, ix := range new.Indexes {
		if ix.Name == "by_name" {
			if ix.Algorithm != "hash" || ix.Condition != "id > 1" || len(ix.Columns) != 1 || ix.Columns[0] != "name" {
				t.Fatalf("planned %+v", ix)
			}
			return
		}
	}
	t.Fatalf("no index planned: %+v\n%s", new.Indexes, h.screen())
}
