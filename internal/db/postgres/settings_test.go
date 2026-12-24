package postgres

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

func TestSequenceChange(t *testing.T) {
	for _, c := range [][3]string{
		{"", "", ""}, {"", "INCREMENT BY 7 START WITH 5", "INCREMENT BY 7, START WITH 5"}, {"INCREMENT BY 7 CYCLE", "", "INCREMENT BY 1, NO CYCLE"},
		{"INCREMENT BY -1 START WITH -1 MINVALUE -9 MAXVALUE -1", "CACHE 4", "INCREMENT BY 1, MINVALUE 1, NO MAXVALUE, START WITH 1, CACHE 4"},
	} {
		if got, _ := sequenceChange(c[0], c[1]); strings.Join(got, ", ") != c[2] {
			t.Errorf("%q to %q: %q", c[0], c[1], got)
		}
	}
}

// The parts that have no statement are named by themselves, and the rest is planned once they are kept.
func TestSettingsLeftOut(t *testing.T) {
	engine := "postgres"
	table := func(is map[string]string, keep ...string) *db.TableDef {
		k := map[string]bool{}
		for _, x := range keep {
			k[x] = true
		}
		return &db.TableDef{Schema: "s", Name: "t", Exact: true, Keep: k, Columns: []db.Column{{Name: "id", OrigName: "id", Type: "integer", Nullable: true}}, Settings: &db.TableSettings{Engine: engine, Is: is}}
	}
	is := map[string]string{"COMMENT": "it's", "ACCESS METHOD": "columnar", "WITH fillfactor": "70", "STATISTICS gone": "3"}
	for _, crdb := range []bool{false, true} {
		s, want, sts := &session{crdb: crdb}, []string{"ACCESS METHOD"}, []string{`COMMENT ON TABLE "s"."t" IS 'it''s'`, `ALTER TABLE "s"."t" SET (fillfactor = '70')`}
		if crdb {
			engine = "cockroach"
			want, sts = []string{"ACCESS METHOD", "STATISTICS gone", "WITH fillfactor"}, sts[:1]
		}
		_, err := s.PlanTable(table(nil), table(is))
		var left db.LeftOut
		if errors.As(err, &left); len(left) != len(want) {
			t.Fatalf("crdb %v: %v", crdb, err)
		}
		for i, p := range left {
			if p.Part != want[i] {
				t.Errorf("crdb %v: %q, want %q", crdb, p, want[i])
			}
		}
		out, err := s.PlanTable(table(nil, want...), table(is, want...))
		if crdb {
			out = slices.DeleteFunc(out, func(st db.Statement) bool { return strings.Contains(st.Text, "schema_locked") })
		}
		if err != nil || len(out) != len(sts) || !slices.EqualFunc(out, sts, func(st db.Statement, w string) bool { return strings.HasPrefix(st.Text, w) }) {
			t.Errorf("crdb %v: %v %v", crdb, out, err)
		}
	}
	// a new table that is read on the other of the two gets only what both have
	for _, crdb := range []bool{false, true} {
		o := table(map[string]string{"COMMENT": "c", "UNLOGGED": "on", "WITH ttl": "on"})
		o.Settings.Engine = map[bool]string{true: "postgres", false: "cockroach"}[crdb]
		if out, err := (&session{crdb: crdb}).PlanTable(nil, o); err != nil || len(out) != 2 || out[0].Text != "CREATE TABLE \"s\".\"t\" (\n  \"id\" integer\n)" {
			t.Errorf("crdb %v: %v %v", crdb, out, err)
		}
	}
	// a form does not know the settings: they stay
	form := table(nil)
	form.Exact, form.Settings = false, nil
	if out, err := (&session{}).PlanTable(table(is), form); err != nil || len(out) > 0 {
		t.Error(out, err)
	}
}
