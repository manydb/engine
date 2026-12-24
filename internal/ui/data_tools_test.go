package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/tools"
)

func TestSchemaDiffTextCommentsDropsOut(t *testing.T) {
	keep := []db.Statement{{Text: "CREATE TABLE a (id int)"}}
	drops := []db.Statement{{Text: `DROP TABLE "b"`}}
	off := tools.EditorText(keep, drops, false, []string{"n: why\nnot"})
	if !strings.Contains(off, "-- DROP TABLE \"b\";") || strings.Contains(off, "\nDROP TABLE") || !strings.Contains(off, "commented out below") || !strings.Contains(off, "\n-- NOT PLANNED, still to do by hand: n: why not\n") {
		t.Fatalf("drops must be commented out:\n%s", off)
	}
	on := tools.EditorText(keep, drops, true, nil)
	if !strings.Contains(on, "\nDROP TABLE \"b\";") {
		t.Fatalf("drops requested:\n%s", on)
	}
}

func TestConfirmBulkAsksForDeletes(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	w := h.a.ws()
	ran := 0
	apply := func() tea.Cmd { ran++; return nil }
	w.confirmBulk("t", 1, tools.Confirm([]db.Change{{Kind: db.Insert}}, 1, false), apply)
	if ran != 1 {
		t.Fatal("a small insert batch must run at once")
	}
	w.confirmBulk("t", 1, tools.Confirm([]db.Change{{Kind: db.Delete}}, 1, false), apply)
	if ran != 1 {
		t.Fatal("a delete batch must wait for the typed confirmation")
	}
	f := h.a.overlays[len(h.a.overlays)-1].(*formDlg)
	if f.validate(map[string]string{"confirm": "2"}) == nil || f.validate(map[string]string{"confirm": "1"}) != nil {
		t.Fatal("the count is the confirmation")
	}
}

func TestM5BulkUpdateThroughTheGate(t *testing.T) {
	h := newHarness(t, func(c *config.Connection, _ *config.Config) { c.SafeMode = "alert2" })
	h.connect()
	h.openCustomers()
	h.run("bulk_update")
	h.want("filter the rows first")
	h.a.ws().tab().(*tableTab).filters = db.FilterSet{Filters: []db.Filter{{Column: "name", Op: "=", Value: "Bob", Enabled: true}}}
	h.a.ws().tab().(*tableTab).markApplied()
	h.run("bulk_update")
	setField(t, h, "set", "email=x@y.z ;; name=NULL")
	h.press("enter")
	h.want("Bulk update") // the preview comes first
	h.press("a")
	h.want("send to the server?") // the safe-mode gate sees the UPDATE
	if len(h.fake.applied) != 0 {
		t.Fatal("nothing is sent before confirming")
	}
	h.press("y")
	if len(h.fake.applied) != 1 || len(h.fake.applied[0]) != 1 || !strings.HasPrefix(h.fake.applied[0][0].Text, `UPDATE "public"."customers" SET "email" = $1, "name" = NULL WHERE`) {
		t.Fatalf("applied %+v", h.fake.applied)
	}
}

func TestM5FakeRows(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.run("fake_rows")
	setField(t, h, "n", "3")
	h.press("enter")
	h.press("a") // preview, then apply
	if len(h.fake.applied) != 1 || len(h.fake.applied[0]) != 3 || !strings.HasPrefix(h.fake.applied[0][0].Text, "INSERT") {
		t.Fatalf("applied %+v", h.fake.applied)
	}
}

func TestM5Diffs(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.run("schema_diff")
	setField(t, h, "to", "app")
	h.press("enter")
	if q, ok := h.a.ws().tab().(*queryTab); !ok || !strings.Contains(q.ed.Text(), "ALTER TABLE customers;") { // the fake plans an ALTER for every table
		t.Fatalf("schema diff must land in an editor tab:\n%s", h.screen())
	}
	h.run("data_diff")
	h.press("enter") // customers -> orders: the fake serves the same rows for both
	h.want("nothing to change")
}

func TestSchemaDiffCountsEveryDropOnce(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.fake.tables = map[string][]db.Object{
		"public": {{ObjRef: db.ObjRef{Schema: "public", Name: "old_log", Kind: db.KindTable}}},
		"app":    {{ObjRef: db.ObjRef{Schema: "app", Name: "invoices", Kind: db.KindTable}}},
	}
	for _, drops := range []string{"true", "false"} { // without them it stands in the tab as a comment
		h.run("schema_diff")
		setField(t, h, "to", "app")
		setField(t, h, "drops", drops)
		h.press("enter")
		h.want("schema diff: 2 statements written")
	}
}

func TestSchemaDiffRefusesAnUnknownSchema(t *testing.T) { // it lists no tables: the diff would drop every one
	h := newHarness(t, nil)
	h.connect()
	h.run("schema_diff")
	setField(t, h, "to", "ap")
	h.press("enter")
	h.want(`schema "ap" does not exist`)
}

func TestCheckExpr(t *testing.T) {
	for _, ok := range []string{"now()", "coalesce(a, 'it''s')"} {
		if err := checkExpr(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"1; DROP TABLE t", "1 -- x", "1 /* x", "$$x$$", "'abc", "(1", "1)"} {
		if checkExpr(bad) == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

// T-P3-08 + T-P3-22: a preview shows tabs as → and applies with Enter; the bulk update says how many rows match.
func TestFlowBulkUpdatePreviewEnterAndCount(t *testing.T) {
	h := newHarness(t, func(c *config.Connection, _ *config.Config) { c.SafeMode = "alert2" })
	h.connect()
	h.pump(h.a.ws().previewStatements("Fix", nil, []db.Statement{{Text: "UPDATE t SET a = 'multi\nline\tnote'"}}, nil))
	h.want("line→note")
	h.press("esc")
	h.openCustomers()
	h.prefix("f")
	h.typeText("2")
	h.press("enter", "esc")
	h.run("bulk_update")
	h.want("3 rows match the filter") // the fake counts every row
	setField(t, h, "set", "email=x@y.z")
	h.press("enter") // the preview
	h.press("enter") // applies it, through the safe-mode gate
	h.want("send to the server?")
}

// Migration files: the preview shows both scripts with their marks, nothing is written before saving, Esc on the save
// form goes back to the preview, and the numbers continue from the folder.
func TestSchemaDiffMigrationFiles(t *testing.T) {
	dir := t.TempDir()
	h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.General.MigrationsDir = dir })
	h.connect()
	h.fake.tables = map[string][]db.Object{
		"public": {{ObjRef: db.ObjRef{Schema: "public", Name: "old_log", Kind: db.KindTable}}},
		"app":    {{ObjRef: db.ObjRef{Schema: "app", Name: "invoices", Kind: db.KindTable}}},
	}
	open := func() {
		h.run("schema_diff")
		setField(t, h, "to", "app")
		setField(t, h, "drops", "true")
		setChoice(t, h, "as", asMigration)
		h.press("enter")
	}
	writeTo(t, filepath.Join(dir, "0041_first.up.sql"), "-- mine", 0o644)
	open()
	v := h.a.overlays[len(h.a.overlays)-1].(*textViewDlg)
	text := strings.Join(v.lines, "\n")
	for _, want := range []string{"==== up script: 2 statements; 1 LOSES DATA, 1 NOTE ====", `-- LOSES DATA: table "old_log" goes with its rows`, "==== down script: 2 statements", "-- COMES BACK EMPTY: table \"old_log\""} {
		if !strings.Contains(text, want) {
			t.Errorf("the preview lacks %q:\n%s", want, text)
		}
	}
	h.press("s")
	h.press("esc")
	h.want("Migration files")
	if es, _ := os.ReadDir(dir); len(es) != 1 {
		t.Fatalf("a preview writes nothing: %v", es)
	}
	h.press("s")
	setField(t, h, "name", "../Add Invoices!")
	h.press("enter")
	h.want("0042_add_invoices.up.sql")
	for _, n := range []string{"0042_add_invoices.up.sql", "0042_add_invoices.down.sql"} {
		if b, err := os.ReadFile(filepath.Join(dir, n)); err != nil || !strings.Contains(string(b), "DROP TABLE") {
			t.Errorf("%s: %v %s", n, err, b)
		}
	}
	if len(h.fake.applied) != 0 {
		t.Error("nothing is sent to the server")
	}
	// drops off: the table only in FROM stays and neither script names it
	h.press("esc")
	h.run("schema_diff")
	setField(t, h, "to", "app")
	setChoice(t, h, "as", asMigration)
	h.press("enter")
	text = strings.Join(h.a.overlays[len(h.a.overlays)-1].(*textViewDlg).lines, "\n")
	if strings.Contains(text, "DROP TABLE \"public\".\"old_log\"") || !strings.Contains(text, "Left alone, only in the changed schema: old_log") {
		t.Errorf("drops off:\n%s", text)
	}
}

// #69: a bulk update converts typed values like a cell edit does.
func TestBulkUpdateTypesValues(t *testing.T) {
	h := newHarness(t, nil)
	h.fake.dialect = "mysql"
	h.connect()
	h.openCustomers()
	tt := h.a.ws().tab().(*tableTab)
	tt.filters = db.FilterSet{Filters: []db.Filter{{Column: "name", Op: "=", Value: "Bob", Enabled: true}}}
	tt.markApplied()
	tt.cols = append(tt.cols, db.Column{Name: "flags", Type: "bit(8)"})
	h.run("bulk_update")
	setField(t, h, "set", "flags=6")
	h.press("enter", "a")
	if len(h.fake.applied) != 1 || h.fake.applied[0][0].Args[0] != uint64(6) {
		t.Fatalf("applied %+v", h.fake.applied)
	}
}

// A bulk update and the shown WHERE match the rows the grid shows: the blanks of an Oracle CHAR do not count in either.
func TestBulkUpdateOfOracleChar(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	tab := h.a.ws().tab().(*tableTab)
	tab.ws.caps.Dialect = "oracle"
	tab.cols = []db.Column{{Name: "id", Type: "NUMBER", PK: true}, {Name: "name", Type: "CHAR(5)"}, {Name: "email", Type: "VARCHAR2(5)"}}
	for col, want := range map[string]string{"name": `"name" <> CAST('ab' AS CHAR(2000))`, "email": `"email" <> 'ab'`} {
		tab.filters = db.FilterSet{Filters: []db.Filter{{Column: col, Op: "<>", Value: "ab", Enabled: true}}}
		tab.markApplied()
		h.pump(tab.showFilterSQL())
		if d := h.a.overlays[len(h.a.overlays)-1].(*textViewDlg); d.lines[0] != "WHERE "+want {
			t.Errorf("filter SQL %q, want %s", d.lines, want)
		}
		h.press("esc")
		h.run("bulk_update")
		setField(t, h, "set", "email=x")
		h.press("enter", "a")
		if n := len(h.fake.applied); n == 0 || !strings.HasSuffix(h.fake.applied[n-1][0].Display, "WHERE "+want) {
			t.Errorf("applied %+v, want %s", h.fake.applied, want)
		}
	}
}

// The rows do not fit the new table: the copy goes again, so the same tab runs once the rows are in order. A copy that this run
// did not make stays.
func TestSQLiteDiffRunsAgain(t *testing.T) {
	const plan = `CREATE TABLE "manydb_new_notes" (body text NOT NULL); INSERT INTO "manydb_new_notes" ("body") SELECT "body" FROM "notes"; DROP TABLE "notes"; ALTER TABLE "manydb_new_notes" RENAME TO "notes"`
	h := builderHarness(t, nil)
	one := func(sql string) string {
		t.Helper()
		res, err := h.a.ws().sess.Exec(context.Background(), sql, 10)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(res.Rows)
	}
	const copies = `SELECT count(*) FROM sqlite_schema WHERE name LIKE 'manydb_new_%'`
	one("INSERT INTO notes VALUES ('a'), (NULL)")
	for range 2 {
		q := h.runScript(plan)
		if len(q.res) != 2 || !strings.Contains(q.res[1].msg, "The 2 statements after it were not run") || !strings.Contains(q.res[1].msg, `The copy "manydb_new_notes" was dropped again.`) {
			t.Fatalf("%+v", q.res[len(q.res)-1])
		}
		if one(copies) != "[[0]]" || one("SELECT count(*) FROM notes") != "[[2]]" {
			t.Fatal("the copy is still there, or rows are gone")
		}
	}
	one("UPDATE notes SET body = 'b' WHERE body IS NULL")
	if q := h.runScript(plan); len(q.res) != 4 || q.firstErr >= 0 || one("SELECT body FROM notes ORDER BY body") != "[[a] [b]]" {
		t.Fatalf("%+v", q.res)
	}

	one(`CREATE TABLE "manydb_new_notes" (body text NOT NULL)`)
	h.runScript(`INSERT INTO "manydb_new_notes" ("body") VALUES (NULL)`)
	h.runScript(plan) // its CREATE is refused
	if one(copies) != "[[1]]" {
		t.Fatal("a table that the run did not make was dropped")
	}
}

// Once a tool has written, the open table shows it, also when the plan broke off half way, and a message says what was done (#917).
func TestToolReloadsTheOpenTable(t *testing.T) {
	ref := db.ObjRef{Schema: "public", Name: "customers", Kind: db.KindTable}
	changes := []db.Change{{Kind: db.Insert, ObjRef: ref}, {Kind: db.Insert, ObjRef: ref}, {Kind: db.Update, ObjRef: ref}}
	stmts := []db.Statement{{Text: "INSERT 1", Change: 1}, {Text: "INSERT 2", Change: 2}, {Text: "UPDATE 3", Change: 3}}
	for _, c := range []struct {
		name  string
		err   error
		shown bool
		says  string
	}{
		{"all", nil, true, "data diff: 2 inserted, 1 updated"},
		{"half", db.PartlyApplied(errors.New("E11000 duplicate key"), []int{0, 1}), true, "2 of 3 changes saved, 1 not saved"},
		{"none", db.NothingSaved(errors.New("refused")), false, "refused"},
	} {
		h := newHarness(t, nil)
		edited := editName(h)
		w := h.a.ws()
		h.pump(w.openObject(edited.ref, true)) // the same table again, without edits
		clean := w.tab().(*tableTab)
		h.prefix("e") // another tab is in front
		h.fake.failApply = c.err
		h.pump(w.previewStatements("x", changes, stmts, w.wrote(changes, stmts, "data diff: "+tools.Did(changes))))
		h.fake.rows = append(slices.Clone(h.fake.rows), append([]any{int64(500), "FROM THE TOOL"}, make([]any, len(h.fake.rows[0])-2)...))
		h.press("enter")
		h.want(c.says)
		if c.err != nil {
			h.press("esc")
		}
		shows := func(tab *tableTab) bool {
			return slices.ContainsFunc(tab.grid.Rows, func(r *gridRow) bool { return db.FormatValue(r.Orig[1]) == "FROM THE TOOL" })
		}
		if shows(clean) != c.shown || clean.behind {
			t.Errorf("%s: the open table shows the new row: %v", c.name, shows(clean))
		}
		if shows(edited) || edited.grid.PendingRows() != 1 || edited.behind != c.shown {
			t.Errorf("%s: with an unsent edit: new row %v, %d edited rows, behind %v", c.name, shows(edited), edited.grid.PendingRows(), edited.behind)
		}
		w.selectTab(slices.Index(w.tabs, tabber(edited)))
		if !c.shown {
			h.wantNot("rows changed meanwhile")
			continue
		}
		h.want("rows changed meanwhile")
		h.run("reload_tab")
		h.press("y")
		h.wantNot("rows changed meanwhile")
		h.want("FROM THE TOOL")
	}
}

// A diff that finds nothing says what it did not compare, and an object that has no statements is not "the same".
func TestSchemaDiffSaysWhatItLeftOut(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	h.fake.tables = map[string][]db.Object{"public": {}, "app": {}}
	diff := func() {
		h.run("schema_diff")
		setField(t, h, "to", "app")
		h.press("enter")
	}
	diff()
	h.want("No differences: the two schemas have the same structure.")
	h.want("owners and grants")
	h.press("esc")
	h.fake.tables["app"] = []db.Object{{ObjRef: db.ObjRef{Schema: "app", Name: "v", Kind: db.KindView}}}
	diff()
	h.want("views: only in the other schema: v")
}
