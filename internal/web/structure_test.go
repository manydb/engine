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

func TestValidColumnType(t *testing.T) {
	for _, ok := range []string{"int", "varchar(255)", "numeric( 10 , 2 )", "double precision", "text[]", "_int4"} {
		if !validColumnType(ok) {
			t.Errorf("%q should be valid", ok)
		}
	}
	for _, bad := range []string{"", "int); DROP TABLE x;--", "text default 'a'", "1int", "varchar(", "int(a)", "a;b", "int -- c"} {
		if validColumnType(bad) {
			t.Errorf("%q should be rejected", bad)
		}
	}
}

func TestStructurePlanUsesLiveDefinition(t *testing.T) {
	e, rf := richEnv(t, nil)
	p := "/api/sessions/" + e.open()
	// the client's copy has no primary key; t1 really has one, on id (fake Columns)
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

// t1Cols is t1's columns by name and type, as a client that has just loaded them sends them.
func t1Cols(t *testing.T, rf *richFake) (out []map[string]any) {
	t.Helper()
	cols, err := rf.Columns(context.Background(), db.ObjRef{Schema: "public", Name: "t1", Kind: db.KindTable})
	if err != nil || len(cols) < 2 {
		t.Fatalf("columns: %v %v", err, cols)
	}
	for _, c := range cols {
		out = append(out, map[string]any{"Name": c.Name, "Type": c.Type})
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
		if got := changedSince(c.old, live); got != c.want {
			t.Errorf("changedSince(%+v) = %q, want %q", c.old, got, c.want)
		}
	}
}

// P1-044/045/046: client-written defaults, FK actions and index expressions cannot carry a second statement.
func TestCheckTableDefRefusesInjection(t *testing.T) {
	ok := &db.TableDef{Name: "t", Columns: []db.Column{{Name: "a", Type: "text", Default: "'x;y'"}}}
	if err := checkTableDef(ok); err != nil {
		t.Fatalf("a ; in a string literal is data: %v", err)
	}
	for _, d := range []*db.TableDef{
		{Name: "t", Columns: []db.Column{{Name: "a", Type: "int); DROP TABLE u; --"}}},
		{Name: "t", Columns: []db.Column{{Name: "a", Type: "int", Default: "0; DROP TABLE u"}}},
		{Name: "t", Columns: []db.Column{{Name: "a", Type: "int"}}, ForeignKeys: []db.ForeignKey{{OnDelete: "CASCADE; DROP TABLE u; --"}}},
		{Name: "t", Columns: []db.Column{{Name: "a", Type: "int"}}, Indexes: []db.Index{{Name: "i", Columns: []string{"a); DROP TABLE u; --"}}}},
	} {
		if checkTableDef(d) == nil {
			t.Errorf("accepted %+v", d)
		}
	}
}
