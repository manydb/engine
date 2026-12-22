package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

func TestM5ConnectionsExportImport(t *testing.T) {
	h := newHarness(t, func(c *config.Connection, _ *config.Config) { c.Group = "work" })
	path := filepath.Join(t.TempDir(), "c.wtdb")
	h.press("x")
	setChoice(t, h, "scope", "work")
	setField(t, h, "path", path)
	setField(t, h, "pass", "s3cret")
	h.press("enter")
	b, err := os.ReadFile(path)
	if err != nil || strings.Contains(string(b), "shop") {
		t.Fatalf("export must be encrypted: %v %q", err, b)
	}
	h.press("I")
	setField(t, h, "path", path)
	setField(t, h, "pass", "s3cret")
	h.press("enter")
	h.want("Imported 1 connection")
	h.want("Renamed, the name was taken:")
	h.want("shop → shop (imported)")
	if n := len(h.a.d.Conns); n != 2 || h.a.d.Conns[1].Name != "shop (imported)" || h.a.d.Conns[1].Password != "" {
		t.Fatalf("conns after import: %+v", h.a.d.Conns)
	}
	if saved, _ := config.LoadConnections(h.a.d.ConnPath); len(saved) != 2 {
		t.Fatalf("import must be saved, file has %d", len(saved))
	}
}

func TestExportLeavesOutSourceConnections(t *testing.T) {
	h := newHarness(t, nil)
	h.a.d.Conns = append(h.a.d.Conns, config.Connection{Name: "shared", Driver: config.Postgres, Host: "h", Source: "/team.toml"})
	path := filepath.Join(t.TempDir(), "c.toml")
	h.press("x")
	setField(t, h, "path", path)
	h.press("enter")
	h.want("exported 1 connection, left out 1 from a connection source")
	if b, err := os.ReadFile(path); err != nil || !strings.Contains(string(b), "shop") || strings.Contains(string(b), "shared") {
		t.Fatalf("%v %s", err, b)
	}
}

func TestImportResultCleansNamesFromTheFile(t *testing.T) {
	h := newHarness(t, nil)
	path := filepath.Join(t.TempDir(), "c.toml")
	os.WriteFile(path, []byte("[[connection]]\nname = \"evil\\u001b[2J\"\ndriver = \"postgres\"\nhost = \"h\"\nbootstrap = [\"x\"]\n"), 0o600)
	h.press("I")
	setField(t, h, "path", path)
	h.press("enter")
	h.want("Left out for safety:")
	h.want("evil: bootstrap")
	if strings.Contains(h.a.render(), "\x1b[2J") {
		t.Fatal("an escape sequence from the file reached the screen")
	}
}

func TestM5OpenTargetFiltersTable(t *testing.T) {
	h := newHarness(t, func(c *config.Connection, _ *config.Config) {
		c.Open = &config.OpenTarget{Table: "customers", Column: "name", Operation: "eq", Value: "Bob"}
	})
	h.connect()
	fs := h.fake.lastQuery.Filters
	if len(fs.Filters) != 1 || fs.Filters[0] != (db.Filter{Column: "name", Op: "=", Value: "Bob", Enabled: true}) {
		t.Fatalf("filters %+v", fs)
	}
	if h.a.ws().tab() == nil || h.a.ws().tab().Title() != "customers" {
		t.Fatal("the table must be open")
	}
}
