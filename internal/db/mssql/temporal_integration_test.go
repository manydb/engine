package mssql

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
	"manydb/internal/export"
	"manydb/internal/importer"
	"manydb/internal/tools"
)

// #980: the server fills the period columns of a temporal table and refuses a value for them, HIDDEN or not; SELECT * leaves the
// HIDDEN ones out.
func TestIntegrationTemporalTables(t *testing.T) {
	s := open(t, nil)
	run := func(text string) {
		t.Helper()
		if _, err := s.Exec(ctx, text, 0); err != nil {
			t.Fatalf("%s: %v", text, err)
		}
	}
	run(`CREATE TABLE hid (id int PRIMARY KEY, name nvarchar(20) NULL, twice AS (id * 2), vf datetime2(3) GENERATED ALWAYS AS ROW START HIDDEN CONSTRAINT df_vf DEFAULT SYSUTCDATETIME() NOT NULL,
		vt datetime2(3) GENERATED ALWAYS AS ROW END HIDDEN NOT NULL, PERIOD FOR SYSTEM_TIME (vf, vt)) WITH (SYSTEM_VERSIONING = ON (HISTORY_TABLE = dbo.hid_old, HISTORY_RETENTION_PERIOD = 6 MONTHS))`)
	run(`CREATE TABLE seen (id int PRIMARY KEY, name nvarchar(20) NULL, vf datetime2 GENERATED ALWAYS AS ROW START NOT NULL, vt datetime2 GENERATED ALWAYS AS ROW END NOT NULL,
		PERIOD FOR SYSTEM_TIME (vf, vt)) WITH (SYSTEM_VERSIONING = ON (HISTORY_TABLE = dbo.seen_old))`)
	shape := func(cols []db.Column) string {
		var out []string
		for _, c := range cols {
			out = append(out, c.Name+":"+c.Extra)
			if c.Invisible != strings.HasSuffix(c.Extra, "HIDDEN") || c.Generated() != (c.Extra != "") {
				t.Errorf("%+v", c)
			}
		}
		return strings.Join(out, ", ")
	}
	for _, c := range [][2]string{
		{"hid", "id:, name:, twice:AS ([id]*(2)), vf:GENERATED ALWAYS AS ROW START HIDDEN, vt:GENERATED ALWAYS AS ROW END HIDDEN"},
		{"seen", "id:, name:, vf:GENERATED ALWAYS AS ROW START, vt:GENERATED ALWAYS AS ROW END"},
		{"hid_old", "id:, name:, twice:, vf:, vt:, more:"},
	} {
		name, want := c[0], c[1]
		t.Run(name, func(t *testing.T) {
			ref := db.ObjRef{Schema: "dbo", Name: name, Kind: db.KindTable}
			cols, err := s.Columns(ctx, ref)
			if err != nil || shape(cols) != want {
				t.Errorf("%v %s", err, shape(cols))
			}
			def, err := s.DDL(ctx, ref)
			if err != nil {
				t.Error(err)
			}
			if name == "hid_old" {
				if !strings.HasPrefix(def, "-- History table of [dbo].[hid]: ") {
					t.Error("the DDL does not say what it is")
				}
				run("UPDATE hid SET name = N'y' WHERE id = 1")
				st, err := s.Plan([]db.Change{{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "id", Val: int64(5)}}}})
				if err == nil {
					err = s.Apply(ctx, st)
				}
				if err == nil {
					t.Error("a history table took a row")
				}
				return
			}
			apply := func(what string, changes ...db.Change) {
				t.Helper()
				st, err := s.Plan(changes)
				if err == nil {
					err = s.Apply(ctx, st)
				}
				if err != nil {
					t.Errorf("%s: %v %v", what, err, st)
				}
			}
			key := func(id int64) []db.KeyVal { return []db.KeyVal{{Col: "id", Val: id}} }
			set := func(kv ...any) (out []db.KeyVal) {
				for i := 0; i < len(kv); i += 2 {
					out = append(out, db.KeyVal{Col: kv[i].(string), Val: kv[i+1]})
				}
				return out
			}
			apply("insert", db.Change{Kind: db.Insert, ObjRef: ref, Set: set("id", int64(1), "name", "a")}, db.Change{Kind: db.Insert, ObjRef: ref, Set: set("id", int64(2), "name", "b")})
			apply("update", db.Change{Kind: db.Update, ObjRef: ref, Key: key(1), Set: set("name", "x")})
			whole := db.RowQuery{ObjRef: ref, Columns: db.WholeColumns(cols), AsStored: true}
			res, err := s.Rows(ctx, whole)
			if err != nil || len(res.Rows) != 2 || len(res.Columns) != len(cols) {
				t.Fatalf("%+v %v", res, err)
			}

			// data diff: the other side differs in the name and in the period
			other := *res
			other.Rows = [][]any{slices.Clone(res.Rows[0]), slices.Clone(res.Rows[1])}
			other.Rows[0][1], other.Rows[1][0] = "from the diff", int64(3)
			for _, r := range other.Rows {
				r[len(r)-2] = "2001-01-01 00:00:00"
			}
			changes, _, err := tools.DataDiffChecked(res, &other, []string{"id"}, "mssql", cols)
			if err != nil {
				t.Fatal(err)
			}
			for i := range changes {
				changes[i].ObjRef = ref
			}
			apply("data diff", changes...)

			file := func(o export.Options) string {
				t.Helper()
				var b bytes.Buffer
				if err := export.Table(ctx, s, ref, db.FilterSet{}, o, &b, nil); err != nil {
					t.Fatal(err)
				}
				return b.String()
			}
			csv, all := file(export.Options{Format: "csv"}), file(export.Options{Format: "csv", Invisible: true})
			if hidden := name == "hid"; strings.Contains(strings.SplitN(csv, "\n", 2)[0], "vf") == hidden || !strings.Contains(all, "vf,vt\n") {
				t.Errorf("csv:\n%s\nwith them:\n%s", csv, all)
			}
			for _, inv := range []bool{false, true} {
				text := file(export.Options{Format: "sql", Dialect: "mssql", Invisible: inv, Structure: true, Drop: true, DDL: def})
				if strings.HasPrefix(text, "-- INVISIBLE columns, not in this file: vf, vt\n") != (name == "hid") {
					t.Errorf("the first line: %s", text)
				}
				if err := importer.Run(ctx, s, strings.NewReader(text), importer.Options{Source: "sql", Table: ref, Driver: "mssql"}, nil); err != nil {
					t.Fatalf("%v\n%s", err, text)
				}
				if again, err := s.DDL(ctx, ref); err != nil || again != def {
					t.Errorf("%v\n%s", err, again)
				}
			}
			run("DELETE FROM " + name)
			if err := importer.Run(ctx, s, strings.NewReader(all), importer.Options{Source: "csv", Table: ref, Driver: "mssql", Header: true}, nil); err != nil {
				t.Errorf("import: %v", err)
			}
			if n, err := s.Count(ctx, db.RowQuery{ObjRef: ref}, false); err != nil || n.N != 2 {
				t.Errorf("%+v %v", n, err)
			}

			// the structure: a new column, and a type that changes
			old, err := sqlbase.Base(s).TableDef(ctx, ref)
			if err != nil {
				t.Fatal(err)
			}
			for i := range old.Columns {
				old.Columns[i].OrigName = old.Columns[i].Name
			}
			next := *old
			next.Columns = append(slices.Clone(old.Columns), db.Column{Name: "more", Type: "int", Nullable: true})
			next.Columns[1].Type = "nvarchar(40)"
			st, err := s.PlanTable(old, &next)
			if err == nil {
				err = s.Apply(ctx, st)
			}
			if err != nil {
				t.Errorf("structure: %v %v", err, st)
			}
		})
	}
	// a ledger table has such columns too
	run("CREATE TABLE led (id int PRIMARY KEY, name nvarchar(20)) WITH (SYSTEM_VERSIONING = ON (HISTORY_TABLE = dbo.led_old), LEDGER = ON)")
	run("CREATE TABLE log (id int PRIMARY KEY) WITH (LEDGER = ON (APPEND_ONLY = ON))")
	for _, name := range []string{"led", "log"} {
		ref := db.ObjRef{Schema: "dbo", Name: name, Kind: db.KindTable}
		cols, err := s.Columns(ctx, ref)
		if err != nil || !cols[len(cols)-1].Invisible || !cols[len(cols)-1].Generated() {
			t.Errorf("%+v %v", cols, err)
		}
		def, err := s.DDL(ctx, ref)
		if err != nil {
			t.Error(err)
		}
		run(strings.NewReplacer("[led]", "[led2]", "[led_old]", "[led2_old]", "[log]", "[log2]").Replace(def))
	}
	objs, err := s.Objects(ctx, "dbo")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range objs {
		if old := strings.HasSuffix(o.Name, "_old"); o.Kind == db.KindTable && strings.HasPrefix(o.Detail, "history, ~") != old {
			t.Errorf("%+v", o)
		}
	}
}

// The server's own objects are read from sys.all_columns, which has to know the columns that this file is about too.
func TestIntegrationSystemObjects(t *testing.T) {
	s := open(t, nil)
	for schema, view := range map[string]string{"sys": "objects", "INFORMATION_SCHEMA": "TABLES"} {
		objs, err := s.Objects(ctx, schema)
		if err != nil || !slices.ContainsFunc(objs, func(o db.Object) bool { return o.Name == view }) {
			t.Errorf("%s: %d objects, %v", schema, len(objs), err)
		}
		cols, err := s.Columns(ctx, db.ObjRef{Schema: schema, Name: view, Kind: db.KindView})
		if err != nil || len(cols) == 0 || cols[0].Invisible || cols[0].Extra != "" {
			t.Errorf("%s.%s: %+v %v", schema, view, cols, err)
		}
	}
}
