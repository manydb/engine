package ui

import (
	"strings"
	"testing"
)

// While a chart or the message is shown in place of the rows of a result, no key and no action touches those rows: the
// marked row of a delete, or the value a paste replaced, would be one that nobody sees.
func TestHiddenRowsOfAResultAreLeftAlone(t *testing.T) {
	for _, view := range []struct {
		name       string
		show, back []string
		says       string
	}{
		{"chart", []string{"ctrl+d", "g"}, []string{"ctrl+d", "g"}, "the chart is shown, not the rows: C-d g"},
		{"message", []string{"m"}, []string{"m"}, "the message is shown, not the rows: m goes"},
		{"message over the chart", []string{"ctrl+d", "g", "m"}, []string{"m"}, "the message is shown, not the rows: m goes"},
	} {
		t.Run(view.name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.connect()
			queryResult(h, "select * from customers")
			rv := h.queryTab().curResult()
			if !rv.grid.Editable {
				t.Fatal("the result cannot be edited")
			}
			h.prefix("delete") // one edit is on its way before the view changes
			h.press("down")
			state := func() string { return stripANSI(rv.grid.View(h.a.th, true)) }
			before := state()
			h.press(view.show...)
			for _, k := range [][]string{{"down"}, {"j"}, {"up"}, {"shift+down"}, {"pgdown"}, {"G"}, {"g"}, {"l"}, {"left"}, {"/"}, {"n"}, {"N"}, {"c"}, {"y"}, {"e"},
				{"ctrl+d", "delete"}, {"ctrl+d", "i"}, {"ctrl+d", "s"}, {"ctrl+d", "backspace"}, {"ctrl+d", "z"}, {"ctrl+d", "Z"}, {"ctrl+d", "c"}, {"ctrl+d", "C"}, {"ctrl+d", "f"}, {"ctrl+d", "alt+H"}} {
				h.a.toast = ""
				h.press(k...)
				if !strings.Contains(h.a.toast, view.says) {
					t.Errorf("%v said %q", k, h.a.toast)
				}
			}
			for _, a := range []string{"duplicate_rows", "set_value", "paste_rows", "paste_cells", "copy_rows_as", "copy_cells_as", "copy_column", "quick_look"} {
				h.a.toast = ""
				h.pump(h.a.run(a))
				if !strings.Contains(h.a.toast, view.says) {
					t.Errorf("%s said %q", a, h.a.toast)
				}
			}
			if len(h.a.overlays) > 0 || len(h.fake.applied) > 0 || state() != before {
				t.Fatalf("overlays %d, sent %v, rows:\n%s\nwere:\n%s", len(h.a.overlays), h.fake.applied, state(), before)
			}
			h.press(view.back...)
			if rv.chart || rv.msgView {
				t.Fatal("the rows are not back")
			}
			h.prefix("s")
			if len(h.fake.applied) == 0 && len(h.a.overlays) == 0 {
				t.Fatal("with the rows back, the edit can be sent")
			}
		})
	}
}

// The same for the views of a table that show text in place of the rows.
func TestHiddenRowsOfATableAreLeftAlone(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.document = true
	h.connect()
	h.openCustomers()
	tt := h.a.ws().tab().(*tableTab)
	h.prefix("delete")
	h.press("down")
	before := tt.grid.PendingRows()
	for _, v := range []struct {
		show string
		name string
	}{{"show_ddl", "DDL"}, {"show_json", "Json"}, {"show_tree", "Tree"}} {
		h.pump(h.a.run(v.show))
		for a := range onRows {
			h.a.toast = ""
			h.pump(h.a.run(a))
			if !strings.Contains(h.a.toast, "the "+v.name+" is shown, not the rows: C-d (") {
				t.Errorf("%s in %s said %q", a, v.name, h.a.toast)
			}
		}
	}
	if tt.grid.PendingRows() != before || len(h.fake.applied) > 0 || len(h.a.overlays) > 0 {
		t.Fatalf("%d rows changed, were %d; sent %v", tt.grid.PendingRows(), before, h.fake.applied)
	}
	h.pump(h.a.run("show_data"))
	h.prefix("z")
	if tt.grid.HasPending() {
		t.Fatal("undo works again in the Data view")
	}
}
