package ui

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

// SELECT * leaves an INVISIBLE column out, so the grid offers none, hiding another does not bring it in, and the export asks.
func TestInvisibleColumnStaysOutOfTheGrid(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	w := h.a.ws()
	tt := w.tab().(*tableTab)
	tt.cols = append(slices.Clone(tt.cols), db.Column{Name: "secret", Type: "NUMBER", Invisible: true})
	w.meta[tt.ref] = tt.cols
	tt.hidden["email"] = true
	if got := strings.Join(tt.visibleCols(), ","); got != "id,name" {
		t.Errorf("visible: %s", got)
	}
	tt.hidden = map[string]bool{}
	h.prefix("E")
	h.want("Include INVISIBLE columns (secret)")
	path := filepath.Join(t.TempDir(), "out.csv")
	setField(t, h, "path", path)
	h.press("enter")
	if b, err := os.ReadFile(path); err != nil || strings.Contains(string(b), "secret") {
		t.Errorf("%s %v", b, err)
	}
	for i := range tt.cols {
		tt.cols[i].PK = false
	}
	if tt.keyVisible([]db.ResultColumn{{Name: "id"}, {Name: "name"}, {Name: "email"}}) || !strings.Contains(tt.readOnly().Error(), "INVISIBLE") {
		t.Error("rows without a key are matched on every value, and one is not there")
	}
}
