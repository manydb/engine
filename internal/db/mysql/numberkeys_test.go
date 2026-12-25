package mysql

import (
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

// A plan without a server: KeyedBy says that a foreign key points to the column (#1146).
func TestNumbersApart(t *testing.T) {
	def := func(extra string) *db.TableDef {
		return &db.TableDef{Schema: "s", Name: "t", PrimaryKey: []string{"id"}, KeyedBy: []string{"ID"},
			Columns: []db.Column{{Name: "id", OrigName: "id", Type: "int", Extra: extra}, {Name: "n", OrigName: "n", Type: "int", Nullable: true}}}
	}
	plan := func(maria bool, change func(d *db.TableDef)) (alters int, sts []db.Statement) {
		t.Helper()
		s := &session{maria: maria}
		s.caps.KeepZero = true
		d := def("auto_increment")
		change(d)
		sts, err := s.PlanTable(def(""), d)
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range sts {
			if strings.HasPrefix(st.Text, "ALTER") {
				alters++
			}
		}
		return alters, sts
	}
	none, wider := func(*db.TableDef) {}, func(d *db.TableDef) { d.Columns[1].Type = "bigint" }
	n, sts := plan(false, none)
	if n != 1 || len(sts) != 5 || sts[0].Text != db.KeysOff || sts[1].Text != db.KeepZero || sts[3].Text != db.KeepZeroEnd || sts[4].Text != db.KeysOn || db.CanTakeBack(sts) {
		t.Errorf("%d %v", n, sts)
	}
	if n, sts = plan(false, wider); n != 2 || strings.Contains(sts[2].Text, "bigint") || sts[2].Undo == "" || !strings.Contains(sts[5].Text, "bigint") {
		t.Errorf("%d %v", n, sts)
	}
	if got := withModes(sts[2].Undo); len(got) != 3 || got[0] != db.KeysOff || strings.Contains(got[1], "auto_increment") || got[2] != db.KeysOn {
		t.Errorf("%q", got)
	}
	if got := withModes(db.KeysOff + ";\n" + db.KeepZero + ";\nALTER;\n" + db.KeepZeroEnd + ";\n" + db.KeysOn); !slices.Equal(got, []string{db.KeysOff, db.KeepZero, "ALTER", db.KeepZeroEnd, db.KeysOn}) {
		t.Errorf("%q", got)
	}
	if n, sts = plan(true, wider); n != 1 || strings.Contains(sts[0].Text, "key_checks") { // MariaDB takes it as it is
		t.Errorf("%d %v", n, sts)
	}
	if n, sts = plan(false, func(d *db.TableDef) { d.Columns[0].Type = "bigint" }); n != 1 { // refused with its type, as a whole
		t.Errorf("%d %v", n, sts)
	}
}
