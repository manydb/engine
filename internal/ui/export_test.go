package ui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/export"
)

func TestExportUsesAppliedFiltersOnly(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	tt := h.a.ws().tab().(*tableTab)
	tt.filters = db.FilterSet{Filters: []db.Filter{{Column: "name", Op: "=", Value: "Ann", Enabled: true}}}
	if n := len(tt.applied().Active()); n != 0 {
		t.Fatalf("typed filter leaked into applied(): %d active", n)
	}
	tt.markApplied()
	tt.filters.Filters[0].Value = "Ann typed but not applied"
	if got := tt.applied().Filters[0].Value; got != "Ann" {
		t.Fatalf("applied = %q", got)
	}
}

// P2-62
func TestTUI1ExportNameKeepsOneExtension(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.a.d.Cfg.Export.Filename = "{table}.csv"
	if got := h.a.ws().exportName("users", "csv"); got != "users.csv" {
		t.Fatalf("got %q", got)
	}
	if got := h.a.ws().exportName("users", "json"); got != "users.csv.json" {
		t.Fatalf("got %q", got)
	}
}

// P2-64: export-filtered opens the dialog on an unfiltered table too.
func TestTUI1ExportFilteredWithoutFilters(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.pump(h.a.ws().tab().(*tableTab).exportFiltered())
	h.want("Export customers")
}

func TestM2ExportWritesCSV(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.prefix("E")
	h.want("Export customers")
	path := filepath.Join(t.TempDir(), "out.csv")
	setField(t, h, "path", path)
	h.press("enter")
	b, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(b), "id,name,email") || !strings.Contains(string(b), "Ann,ann@x.io") {
		t.Fatalf("export file %q: %v", b, err)
	}
	h.want("exported 3 rows")
}

func TestM4ExportAllResultTabs(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	queryResult(h, "select * from customers; select 2")
	h.prefix("E")
	h.fakeFormChoice("all", "true")
	dir := t.TempDir()
	setField(t, h, "path", filepath.Join(dir, "out.csv"))
	h.press("enter")
	for _, n := range []string{"out-1.csv", "out-2.csv"} {
		if b, err := os.ReadFile(filepath.Join(dir, n)); err != nil || len(b) == 0 {
			t.Fatalf("%s: %q %v", n, b, err)
		}
	}
	if numberedPath("a/out.csv.gz", 3) != "a/out-3.csv.gz" {
		t.Error("numberedPath must keep a compound extension")
	}
}

func TestM6CSVQuoteModeAndWarning(t *testing.T) {
	old := copyCSV
	defer func() { copyCSV = old }()
	copyCSV = config.CSV{Delimiter: ",", Quote: `"`, LineBreak: "\n", QuoteMode: "always"}
	if got := csvLine([]string{"a", "", "b c"}); got != `"a",,"b c"`+"\n" {
		t.Fatalf("always: %q", got)
	}
	copyCSV.QuoteMode = "needed"
	if got := csvLine([]string{"a", "b,c"}); got != `a,"b,c"`+"\n" {
		t.Fatalf("needed: %q", got)
	}
	h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.CSV.Delimiter, c.CSV.Decimal = ",", "," })
	h.connect()
	h.openCustomers()
	h.run("export")
	h.want("delimiter and decimal separator")
	if export.CheckCSV(h.a.d.Cfg.CSV) == "" {
		t.Fatal("the config must trigger the warning")
	}
}

func TestM9ExportFileNamePattern(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	ws := h.a.ws()
	if got := ws.expandPath("/tmp/out/{table}-x.csv", "orders"); got != "/tmp/out/orders-x.csv" {
		t.Errorf("expandPath: %q", got)
	}
	if got := ws.expandPath("/tmp/{nope}/a.csv", "orders"); !strings.Contains(got, "/a.csv") {
		t.Errorf("only the file name is expanded: %q", got)
	}
}

// A pattern without {table} gives every table the same name: one file must not replace another.
func TestExportOfSeveralTablesKeepsEveryFile(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.a.d.Cfg.Export.Filename = "dump"
	dir := t.TempDir()
	refs := []db.ObjRef{{Schema: "public", Name: "customers", Kind: db.KindTable}, {Schema: "public", Name: "orders", Kind: db.KindTable}}
	h.pump(h.a.ws().exportTables(refs))
	setField(t, h, "folder", dir)
	h.press("enter")
	h.want("exported 2 tables")
	for _, n := range []string{"dump.csv", "dump-2.csv"} {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Error(err)
		}
	}
}

func TestExportToAPlaceThatCannotBeWritten(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	dir := t.TempDir()
	h.prefix("E")
	setField(t, h, "path", dir)
	h.press("enter")
	h.want("is a folder")
	h.press("esc")
	if err := writeAtomic(filepath.Join(dir, "none", "a.csv"), nil); err == nil || strings.Contains(err.Error(), ".manydb-") || !strings.Contains(err.Error(), "cannot write to the folder") {
		t.Errorf("%v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := someWritten(ctx, errors.New("x"), 1, 3); err.Error() != "stopped (1 of 3 files were written)" {
		t.Error(err)
	}
}

// A result that stopped at the row limit goes into the file as far as it is loaded: the form says so.
func TestExportOfACutResultSaysSo(t *testing.T) {
	h, _ := cursorHarness(t, 5)
	h.run("export")
	h.want("Only the first 2 rows are exported: the query returns more.")
	h.want("-first-2-rows.csv")
	setField(t, h, "path", filepath.Join(t.TempDir(), "part.csv"))
	h.press("enter")
	h.want("exported only the first 2 rows to ")
	h.run("copy_column")
	h.want("copied only the loaded 2 values of id: the query returns more")
	h.run("load_more")
	h.run("load_more")
	h.run("export")
	h.want("Export result")
	h.wantNot("Only the first")
	h.wantNot("-first-")
	h.press("esc")
	h.run("copy_column")
	h.want("copied 5 values of id")
}

// An SQL file is only offered where the engine can read it back.
func TestExportFormatsOfTheEngine(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	options := func() (formats []string, structure bool) {
		t.Helper()
		f, ok := h.a.overlays[len(h.a.overlays)-1].(*formDlg)
		if !ok {
			t.Fatalf("no form:\n%s", h.screen())
		}
		for _, fl := range f.fields {
			if fl.Key == "format" {
				formats = fl.Options
			}
			if fl.Key == "structure" {
				structure = fl.Show(map[string]string{"format": "sql"})
			}
		}
		h.press("esc")
		return formats, structure
	}
	ref := db.ObjRef{Name: "customers", Kind: db.KindTable}
	res := &db.Result{Columns: []db.ResultColumn{{Name: "a"}}, HasRows: true}
	for _, e := range []struct {
		dialect        string
		sql, structure bool
	}{{"postgres", true, true}, {"partiql", true, false}, {"mongo", false, true}, {"redis", false, true}} {
		h.a.ws().caps.Dialect = e.dialect
		for what, open := range map[string]func(){"table": func() { h.pump(h.a.ws().exportAction()) }, "several": func() { h.pump(h.a.ws().exportTables([]db.ObjRef{ref})) }} {
			open()
			if f, s := options(); slices.Contains(f, "sql") != e.sql || s != e.structure {
				t.Errorf("%s, %s: formats %v, structure %v", e.dialect, what, f, s)
			}
		}
		h.a.ws().exportResultForm("panel", res, "sql") // the format a board's panel asks for
		if f, _ := options(); slices.Contains(f, "sql") != e.sql {
			t.Errorf("%s, panel: %v", e.dialect, f)
		}
	}
}

// A Parquet column that is binary because its values are of several kinds is named when the export ends.
func TestExportNamesMixedColumns(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	res := &db.Result{Columns: []db.ResultColumn{{Name: "b"}}, Rows: [][]any{{"text"}, {[]byte{0, 0xff}}}, HasRows: true}
	h.pump(h.a.ws().runExport(filepath.Join(t.TempDir(), "m.parquet"), export.Options{Format: "parquet"}, nil, db.FilterSet{}, res, false))
	if l := h.a.ws().jobs; len(l) != 1 || l[0].err != nil {
		t.Fatalf("jobs %+v", l)
	}
	if s := strings.Join(strings.Fields(h.screen()), " "); !strings.Contains(s, "text that is not UTF-8: b") {
		t.Error(s)
	}
}
