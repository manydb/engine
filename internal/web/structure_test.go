package web

import (
	"context"
	"fmt"
	"manydb/internal/db"
	"slices"
	"strings"
	"testing"
)

func TestAlterColumnPlansARename(t *testing.T) {
	e, rf := richEnv(t, nil)
	id := e.open()
	ref := map[string]any{"schema": "public", "name": "t", "kind": "table"}
	e.ok("POST", "/api/sessions/"+id+"/plan/table", map[string]any{"ref": ref, "op": "alter_column", "column": "name", "col": map[string]any{"Name": "title", "Type": "varchar(40)", "Nullable": false, "Default": "'x'", "HasDef": true}})
	c := rf.nw.Columns[1]
	if c.Name != "title" || c.OrigName != "name" || c.Type != "varchar(40)" || c.Nullable || !c.HasDef || c.Default != "'x'" || rf.old.Columns[1].Name != "name" {
		t.Fatalf("new column = %+v, old = %+v", c, rf.old.Columns[1])
	}
	for _, bad := range []map[string]any{{"Name": "id", "Type": "int"}, {"Name": "", "Type": "int"}, {"Name": "z", "Type": ""}} {
		if code, _ := e.call("POST", "/api/sessions/"+id+"/plan/table", map[string]any{"ref": ref, "op": "alter_column", "column": "name", "col": bad}, "tok"); code != 400 {
			t.Errorf("%v: %d, want 400", bad, code)
		}
	}
}

// Any change to a table was refused when one of its columns had an enum, a collation, a quoted type or a precision in
// the middle.
func TestColumnTypes(t *testing.T) {
	for _, x := range [][2]string{{"postgres", "int"}, {"postgres", "numeric( 10 , 2 )"}, {"postgres", "double precision"}, {"postgres", "text[]"}, {"postgres", "_int4"}, {"postgres", "int[][]"}, {"postgres", "numeric(12,4)[]"},
		{"postgres", "timestamp(3) with time zone"}, {"postgres", `"Odd Mood"`}, {"postgres", `app."a;b"[]`}, {"postgres", "geometry(Point,4326)"}, {"mysql", "enum('a','b;c','o''k')"}, {"mysql", `enum('a\'; b')`}, {"mysql", "decimal(10,2) unsigned zerofill"},
		{"mysql", "varchar(80) COLLATE latin1_bin"}, {"mssql", "[dbo].[My Type]"}, {"clickhouse", "Enum8('a' = 1, 'b' = 2)"}} {
		if err := checkType(x[0], "c", x[1]); err != nil {
			t.Errorf("%v: %v", x, err)
		}
	}
	for _, x := range [][2]string{{"postgres", ""}, {"postgres", "int); DROP TABLE x;--"}, {"postgres", "1int"}, {"postgres", "varchar("}, {"postgres", "a;b"}, {"postgres", "int -- c"}, {"postgres", "int, DROP COLUMN b"}, {"postgres", "int) (b"},
		{"postgres", "enum('a"}, {"postgres", `x'a\'; DROP TABLE y'`}, {"mysql", "int # c"}, {"mysql", "int /* c"}} {
		if checkType(x[0], "c", x[1]) == nil {
			t.Errorf("%v should be refused", x)
		}
	}
}

func TestStructurePlanUsesLiveDefinition(t *testing.T) {
	e, rf := richEnv(t, nil)
	p := "/api/sessions/" + e.open()
	e.ok("POST", p+"/structure/plan", map[string]any{
		"old": map[string]any{"Schema": "public", "Name": "t1", "Columns": t1Cols(t, rf)},
		"new": map[string]any{"Schema": "public", "Name": "t1", "Columns": []map[string]any{{"Name": "id", "Type": "int"}}},
	})
	if rf.old == nil || len(rf.old.Columns) != 2 || rf.old.Columns[1].OrigName != "name" || len(rf.old.PrimaryKey) != 1 {
		t.Fatalf("old def was not loaded server-side: %+v", rf.old)
	}
	if code, _ := e.call("POST", p+"/structure/plan", map[string]any{"new": map[string]any{"Name": "n", "Columns": []map[string]any{{"Name": "a", "Type": "int); DROP TABLE x;--"}}}}, "tok"); code != 400 {
		t.Fatalf("bad type: %d", code)
	}
}

// t1Cols is t1's columns, as a client that has just loaded them sends them.
func t1Cols(t *testing.T, rf *richFake) (out []map[string]any) {
	t.Helper()
	cols, err := rf.Columns(context.Background(), db.ObjRef{Schema: "public", Name: "t1", Kind: db.KindTable})
	if err != nil || len(cols) < 2 {
		t.Fatalf("columns: %v %v", err, cols)
	}
	for _, c := range cols {
		out = append(out, map[string]any{"Name": c.Name, "Type": c.Type, "Nullable": c.Nullable, "Default": c.Default, "HasDef": c.HasDef, "PK": c.PK, "Extra": c.Extra})
	}
	return out
}

// #79: a draft that predates a change to the table is refused: planned against the live table, the column it never saw would be dropped.
func TestStructurePlanRefusesAnOutdatedDraft(t *testing.T) {
	e, rf := richEnv(t, nil)
	p := "/api/sessions/" + e.open()
	cols := t1Cols(t, rf)
	extra := append(slices.Clone(cols), map[string]any{"Name": "old_col", "Type": "int"})
	retyped := append([]map[string]any{{"Name": cols[0]["Name"], "Type": "bigserial"}}, cols[1:]...)
	for what, old := range map[string]map[string]any{
		"is new":  {"Columns": cols[:1]},
		"is gone": {"Columns": extra},
		"is now":  {"Columns": retyped},
	} {
		old["Schema"], old["Name"] = "public", "t1"
		code, body := e.call("POST", p+"/structure/plan", map[string]any{"old": old, "new": map[string]any{"Schema": "public", "Name": "t1", "Columns": append(slices.Clone(cols[:1]), map[string]any{"Name": "added", "Type": "int"})}}, "tok")
		if msg := fmt.Sprint(body["error"]); code != 400 || !strings.Contains(msg, what) || !strings.Contains(msg, "Reload") {
			t.Errorf("%s: %d %s", what, code, body)
		}
	}
	live := &db.TableDef{Columns: []db.Column{{Name: "a", Type: "int"}}, Indexes: []db.Index{{Name: "ix"}}, ForeignKeys: []db.ForeignKey{{Name: "fk"}}}
	for _, c := range []struct {
		old  *db.TableDef
		want string
	}{
		{nil, ""}, {&db.TableDef{Name: "t"}, ""}, {live, ""},
		{&db.TableDef{Columns: live.Columns, ForeignKeys: live.ForeignKeys}, "index ix is new"},
		{&db.TableDef{Columns: live.Columns, Indexes: live.Indexes}, "foreign key fk is new"},
	} {
		if got := db.ChangedSince(c.old, live); got != c.want {
			t.Errorf("changedSince(%+v) = %q, want %q", c.old, got, c.want)
		}
	}
}

// P1-044/045/046: client-written defaults, FK actions and index expressions cannot carry a second statement.
func TestCheckTableDefRefusesInjection(t *testing.T) {
	ok := &db.TableDef{Name: "t", Columns: []db.Column{{Name: "a", Type: "text", Default: "'x;y'"}}}
	if err := checkTableDef("postgres", ok, nil); err != nil {
		t.Fatalf("a ; in a string literal is data: %v", err)
	}
	for _, d := range []*db.TableDef{
		{Name: "t", Columns: []db.Column{{Name: "a", Type: "int); DROP TABLE u; --"}}},
		{Name: "t", Columns: []db.Column{{Name: "a", Type: "int", Default: "0; DROP TABLE u"}}},
		{Name: "t", Columns: []db.Column{{Name: "a", Type: "int"}}, ForeignKeys: []db.ForeignKey{{OnDelete: "CASCADE; DROP TABLE u; --"}}},
		{Name: "t", Columns: []db.Column{{Name: "a", Type: "int"}}, Indexes: []db.Index{{Name: "i", Columns: []string{"a); DROP TABLE u; --"}}}},
		{Name: "t", Columns: []db.Column{{Name: "a", Type: "int", Default: "0, DROP COLUMN b"}}},
	} {
		if checkTableDef("postgres", d, nil) == nil {
			t.Errorf("accepted %+v", d)
		}
	}
}
