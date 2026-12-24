package oracle

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// #701: an edit of a key or an index that Oracle refuses leaves them as they were, though it commits each statement. The tables
// are its own: open() sets up those of the other tests.
func TestIntegrationRefusedStructureEdit(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
	}
	c, err := config.ParseURL(testURL())
	if err != nil {
		t.Fatal(err)
	}
	s, err := (drv{}).Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	const f, p, o = "QA_FIX_FK_F", "QA_FIX_FK_P", "QA_FIX_FK_O"
	drop := func() {
		for _, x := range []string{f, p, o} {
			s.Exec(ctx, "DROP TABLE "+x+" CASCADE CONSTRAINTS PURGE", 0)
		}
	}
	drop()
	t.Cleanup(func() { drop(); s.Close() })
	for _, x := range []string{"CREATE TABLE " + p + " (ID NUMBER PRIMARY KEY)", "INSERT INTO " + p + " VALUES (1)", "INSERT INTO " + p + " VALUES (2)", "CREATE TABLE " + o + " (ID NUMBER PRIMARY KEY)", "INSERT INTO " + o + " VALUES (1)",
		"CREATE TABLE " + f + " (ID NUMBER CONSTRAINT QA_FIX_FK_PK PRIMARY KEY, PID NUMBER CONSTRAINT QA_FIX_FK_K REFERENCES " + p + " ON DELETE CASCADE, A NUMBER, SAME NUMBER NOT NULL)",
		"CREATE UNIQUE INDEX QA_FIX_FK_U ON " + f + " (A)", "INSERT INTO " + f + " VALUES (1, 1, 1, 7)", "INSERT INTO " + f + " VALUES (2, 2, 2, 7)"} {
		if _, err := s.Exec(ctx, x, 0); err != nil {
			t.Fatalf("%s: %v", x, err)
		}
	}
	ref := db.ObjRef{Name: f, Kind: db.KindTable}
	def := func() *db.TableDef {
		d := &db.TableDef{Name: f}
		if d.Columns, err = s.Columns(ctx, ref); err != nil {
			t.Fatal(err)
		}
		for i := range d.Columns {
			d.Columns[i].OrigName = d.Columns[i].Name
		}
		d.Indexes, _ = s.Indexes(ctx, ref)
		d.ForeignKeys, _ = s.ForeignKeys(ctx, ref)
		return d
	}
	state := func() string {
		d := def()
		names := []string{}
		for _, c := range d.Columns {
			names = append(names, fmt.Sprint(c.Name, " ", c.Type, " ", c.Nullable, " ", c.PK))
		}
		slices.SortFunc(d.Indexes, func(a, b db.Index) int { return strings.Compare(a.Name, b.Name) })
		return fmt.Sprintf("%v\n%+v\n%+v", names, d.Indexes, d.ForeignKeys)
	}
	for name, change := range map[string]func(d *db.TableDef){
		"another table": func(d *db.TableDef) { d.ForeignKeys[0].RefTable = o },
		"a renamed column, a rule and a bad index": func(d *db.TableDef) {
			d.Columns[1].Name, d.ForeignKeys[0].OnDelete = "PARENT", "SET NULL"
			d.Indexes[slices.IndexFunc(d.Indexes, func(x db.Index) bool { return x.Name == "QA_FIX_FK_U" })].Columns = []string{"SAME"}
		},
		"primary key": func(d *db.TableDef) { d.PrimaryKey = []string{"SAME"} },
	} {
		n, before := def(), state()
		change(n)
		st, err := s.PlanTable(def(), n)
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Apply(ctx, st); err == nil || db.MayBePartial(s, st, err) || state() != before {
			t.Errorf("%s: %v\nbefore %s\nafter %s", name, err, before, state())
		} else {
			t.Logf("%s: %v", name, err)
		}
	}
	n := def()
	n.ForeignKeys[0].OnDelete = "SET NULL"
	st, err := s.PlanTable(def(), n)
	if err == nil {
		err = s.Apply(ctx, st)
	}
	if got := def().ForeignKeys; err != nil || len(got) != 1 || got[0].OnDelete != "SET NULL" {
		t.Errorf("a change it takes: %v %+v", err, got)
	}
}
