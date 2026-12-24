package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/config"
)

// The import form takes the path of a database file, and keeps what it cannot read.
func TestImportFormTakesAFileAndKeepsWhatItCannotRead(t *testing.T) {
	h := newHarness(t, nil)
	h.press("i")
	h.want("or the path of a SQLite or DuckDB file")
	form := func() map[string]string { return h.a.overlays[len(h.a.overlays)-1].(*formDlg).values() }
	bad := "postgrsql://admin@db.example.com:5432/shop"
	setField(t, h, "url", bad)
	h.press("enter")
	h.want(`unsupported URL scheme "postgrsql"`)
	if form()["url"] != bad {
		t.Fatalf("the text is gone: %v", form())
	}
	path := filepath.Join(t.TempDir(), "shop.db")
	setField(t, h, "url", path)
	h.press("enter")
	h.want("there is no file")
	os.WriteFile(path, []byte("SQLite format 3\x00rest of the header"), 0o600)
	h.press("enter")
	if v := form(); v["driver"] != "sqlite" || v["name"] != "shop.db" || !strings.HasSuffix(v["database"], "shop.db") {
		t.Fatalf("form %v", v)
	}
	h.want("File path")
	h.wantNot("Database")
	driver := func(want string) { // by its keys: the field follows them
		t.Helper()
		for range config.Drivers {
			if form()["driver"] == want {
				return
			}
			h.press("right")
		}
		t.Fatalf("no driver %s", want)
	}
	h.press("tab")
	driver("duckdb")
	setField(t, h, "database", "")
	h.want("~/data/analytics.duckdb")
	driver("postgres")
	h.want("Database")
	h.wantNot("File path")
}
