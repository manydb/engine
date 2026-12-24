package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

// engine#1127: Session.Schemas is nil on an engine without schemas, and the list of tables was empty.
func TestExportOfSeveralTablesWithoutSchemas(t *testing.T) {
	for _, lazy := range []bool{true, false} {
		h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Sidebar.LazyLoad = lazy })
		h.fake.noSchemas = true
		h.connect() // it wants the sidebar's tables
		ref := db.ObjRef{Name: "customers", Kind: db.KindTable}
		h.pump(h.a.ws().pickExportTables(&ref))
		h.want("Export which tables?")
		h.wantNot("all schemas")
		h.want("[x] customers")
		h.want("[ ] orders")
		h.wantNot("] recent") // a view
		h.press("a", "enter")
		h.want("Export 2 tables: one file each")
	}
}

// exportSeveral goes the whole way: the list with first ticked, all of it ticked, and the files.
func exportSeveral(t *testing.T, h *harness, first string, names ...string) {
	t.Helper()
	h.a.d.Cfg.Export.Filename = "{table}"
	ref := db.ObjRef{Name: first, Kind: db.KindTable}
	h.pump(h.a.ws().pickExportTables(&ref))
	for _, n := range names {
		h.want(map[bool]string{true: "[x] ", false: "[ ] "}[n == first] + n)
	}
	h.press("a", "enter")
	dir := t.TempDir()
	setField(t, h, "folder", dir)
	h.press("enter")
	h.want(fmt.Sprintf("exported %d tables", len(names)))
	for i, n := range names {
		if b, err := os.ReadFile(filepath.Join(dir, n+".csv")); err != nil || string(b) != fmt.Sprintf("id\n%d\n", i+1) {
			t.Errorf("%s: %q %v", n, b, err)
		}
	}
}

// Everything in the terminal that reads the list of schemas, on a real engine that has none.
func TestListsOfSQLite(t *testing.T) {
	h := newURLHarness(t, "sqlite://"+filepath.Join(t.TempDir(), "t.db"))
	h.press("enter")
	if h.a.ws() == nil {
		t.Fatalf("connect failed:\n%s", h.screen())
	}
	for i, n := range []string{"alpha", "beta"} {
		h.query(fmt.Sprintf("CREATE TABLE %s (id INTEGER PRIMARY KEY)", n))
		h.query(fmt.Sprintf("INSERT INTO %s VALUES (%d)", n, i+1))
	}
	w := h.a.ws()
	h.pump(w.sb.load())
	h.want("Tables · 2")
	exportSeveral(t, h, "beta", "alpha", "beta")

	h.pump(w.searchInDatabase())
	setField(t, h, "value", "2")
	h.press("enter")
	h.want("2 tables · 1 with hits · done")
	h.press("esc")

	h.pump(w.diagramFor("", ""))
	h.want("alpha")
	h.wantNot("no tables to draw")
	h.press("esc")
}

func TestE2EClickHouseExportOfSeveralTables(t *testing.T) {
	h := newRealHarness(t, "MANYDB_TEST_URL_CLICKHOUSE", "clickhouse://manydb:manydb@127.0.0.1:59000/manydb")
	h.press("enter")
	if h.a.ws() == nil {
		t.Fatalf("connect failed:\n%s", h.screen())
	}
	name := fmt.Sprintf("manydb_e2e_%d", time.Now().UnixNano()%1_000_000)
	h.query("CREATE DATABASE " + name) // the list has every table of the database: not the shared one's
	t.Cleanup(func() { h.query("DROP DATABASE " + name) })
	h.pump(h.a.ws().openDatabase(name))
	h.want("clickhouse " + name)
	for i, n := range []string{"alpha", "beta"} {
		h.query(fmt.Sprintf("CREATE TABLE %s (id UInt32) ENGINE = MergeTree ORDER BY id", n))
		h.query(fmt.Sprintf("INSERT INTO %s VALUES (%d)", n, i+1))
	}
	exportSeveral(t, h, "beta", "alpha", "beta")
}
