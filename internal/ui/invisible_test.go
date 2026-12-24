package ui

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"manydb/internal/config"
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

// Several tables at once: which of them have such a column is not known, so the engines that can are asked about all of them.
func TestExportOfSeveralTablesAsksForInvisibleColumns(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.fake.moreCols = []db.Column{{Name: "secret", Type: "NUMBER", Invisible: true}}
	refs := []db.ObjRef{{Schema: "public", Name: "customers", Kind: db.KindTable}}
	h.pump(h.a.ws().exportTables(refs))
	h.want("one file each")
	h.wantNot("INVISIBLE")
	h.press("esc")
	for _, dialect := range []string{"mysql", "mssql"} {
		h.a.ws().caps.Dialect = dialect
		h.pump(h.a.ws().exportTables(refs))
		h.want("Include INVISIBLE columns, if any")
		h.press("esc")
	}
	h.a.ws().caps.Dialect, h.a.ws().conn.Driver = "postgres", config.Cockroach
	h.pump(h.a.ws().exportTables(refs))
	h.want("Include INVISIBLE columns, if any")
	h.press("esc")
	h.a.ws().caps.Dialect = "oracle"
	for _, on := range []string{"false", "true"} {
		h.pump(h.a.ws().exportTables(refs))
		h.want("Include INVISIBLE columns, if any")
		setField(t, h, "folder", t.TempDir())
		setField(t, h, "invisible", on)
		h.press("enter")
		h.want(map[string]string{"false": "exported 1 table", "true": `no column "secret"`}[on]) // the fake's rows have none
		if got := slices.Contains(h.fake.lastQuery.Columns, "secret"); got != (on == "true") {
			t.Errorf("%s: %+v", on, h.fake.lastQuery)
		}
	}
}
