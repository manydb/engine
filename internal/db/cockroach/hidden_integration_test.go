package cockroach

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/export"
	"manydb/internal/importer"
)

// #979: SELECT * leaves a NOT VISIBLE column out: so do the grid and an export that was not asked for it, but not the
// structure, the create script and a copy. The key that the server gives a table without one is in none of them.
func TestIntegrationNotVisibleColumns(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	const hidden = `secret INT8 NOT VISIBLE DEFAULT 5, "G en" INT8 NOT VISIBLE AS (secret * 2) STORED, v INT4 AS (secret * 3) VIRTUAL NOT VISIBLE, must STRING NOT VISIBLE NOT NULL DEFAULT 'x'`
	for name, c := range map[string]struct{ cols, list, star string }{
		"a key":        {"id INT8 PRIMARY KEY, a STRING, " + hidden, "id,a,secret*,G en*,v*,must*", "id,a"},
		"no key":       {"id INT8, a STRING", "id,a", "id,a"},
		"both":         {"id INT8, a STRING, " + hidden, "id,a,secret*,G en*,v*,must*", "id,a"},
		"a rowid":      {"id INT8, a STRING, rowid STRING, " + hidden, "id,a,rowid,secret*,G en*,v*,must*", "id,a,rowid"}, // the server's is rowid_1
		"hidden rowid": {"id INT8 PRIMARY KEY, a STRING, rowid STRING NOT VISIBLE, n INT8 NOT VISIBLE GENERATED ALWAYS AS IDENTITY, " + hidden, "id,a,rowid*,n*,secret*,G en*,v*,must*", "id,a"},
	} {
		t.Run(name, func(t *testing.T) {
			n := tempName()
			ref, cp := db.ObjRef{Schema: "public", Name: n, Kind: db.KindTable}, n+"_copy"
			run := func(q string) [][]any {
				t.Helper()
				r, err := s.Exec(ctx, strings.ReplaceAll(q, "$t", n), 0)
				if err != nil {
					t.Fatalf("%s: %v", q, err)
				}
				return r.Rows
			}
			t.Cleanup(func() { s.Exec(ctx, "DROP TABLE IF EXISTS "+n+", "+cp, 0) })
			run("CREATE TABLE $t (" + c.cols + ")")
			has := strings.Contains(c.cols, "secret")
			if run("INSERT INTO $t (id, a) VALUES (1, 'x'), (2, 'y')"); has {
				run("UPDATE $t SET secret = 42, must = 'm' WHERE id = 1")
			}
			show := func() string { return run("SELECT create_statement FROM [SHOW CREATE TABLE $t]")[0][0].(string) }
			columns := func() []db.Column {
				t.Helper()
				cols, err := s.Columns(ctx, ref)
				if err != nil {
					t.Fatal(err)
				}
				return cols
			}
			cols, before := columns(), show()
			var list, names []string
			for _, x := range cols {
				mark := ""
				if x.Invisible != strings.HasSuffix(x.Extra, "NOT VISIBLE") {
					t.Errorf("%+v", x)
				} else if x.Invisible {
					mark = "*"
				}
				list, names = append(list, x.Name+mark), append(names, `"`+x.Name+`"`)
			}
			if got := strings.Join(list, ","); got != c.list {
				t.Fatalf("columns %s", got)
			}
			all := func() string { return fmt.Sprint(run("SELECT " + strings.Join(names, ", ") + " FROM $t ORDER BY id")) }
			rows := all()

			ddl, err := s.DDL(ctx, ref)
			if err != nil {
				t.Fatal(err)
			}
			run("DROP TABLE $t")
			run(ddl)
			if got := show(); got != before {
				t.Errorf("the create script\n%s\nmakes\n%s\nwant\n%s", ddl, got, before)
			}
			run("DROP TABLE $t") // the planner's
			d := &db.TableDef{Schema: "public", Name: n, Columns: cols}
			for _, x := range cols {
				if x.PK {
					d.PrimaryKey = append(d.PrimaryKey, x.Name)
				}
			}
			st, err := s.PlanTable(nil, d)
			if err == nil {
				err = s.Apply(ctx, st)
			}
			if err != nil {
				t.Fatal(err, st)
			}
			if got := columns(); len(got) != len(cols) || !slices.EqualFunc(got, cols, func(a, b db.Column) bool { return a.Extra == b.Extra && a.Default == b.Default }) {
				t.Errorf("%+v", got)
			}
			run("DROP TABLE $t")
			run("CREATE TABLE $t (" + c.cols + ")")
			if run("INSERT INTO $t (id, a) VALUES (1, 'x'), (2, 'y')"); has {
				run("UPDATE $t SET secret = 42, must = 'm' WHERE id = 1")
			}
			rows = all()

			file := func(o export.Options) string {
				t.Helper()
				var b bytes.Buffer
				if err := export.Table(ctx, s, ref, db.FilterSet{}, o, &b, nil); err != nil {
					t.Fatal(err)
				}
				return b.String()
			}
			if got := file(export.Options{Format: "csv"}); !strings.HasPrefix(got, c.star+"\n") || strings.Contains(got, "42") {
				t.Errorf("csv: %s", got)
			}
			if got := file(export.Options{Format: "csv", Invisible: true}); !strings.HasPrefix(got, strings.ReplaceAll(c.list, "*", "")+"\n") || strings.Contains(got, "42") != has {
				t.Errorf("csv with them: %s", got)
			}
			if got := file(export.Options{Format: "sql", Dialect: "postgres"}); strings.HasPrefix(got, "-- INVISIBLE columns, not in this file: ") != has || strings.Contains(got, ", 42") {
				t.Errorf("sql: %s", got)
			}
			text := file(export.Options{Format: "sql", Dialect: "postgres", Invisible: true, Structure: true, DDL: ddl})
			run("DROP TABLE $t")
			if err := importer.Run(ctx, s, strings.NewReader(text), importer.Options{Source: "sql", Table: ref, Driver: "cockroachdb"}, nil); err != nil {
				t.Fatalf("%v\n%s", err, text)
			}
			if got := all(); got != rows || show() != before {
				t.Errorf("imported %s, want %s\n%s", got, rows, show())
			}

			st, err = s.PlanAdmin(db.OpClone, ref, map[string]string{"new_name": cp, "with_data": "true"})
			if err == nil {
				err = s.Apply(ctx, st)
			}
			if err != nil {
				t.Fatal(err, st)
			}
			if got := fmt.Sprint(run("SELECT " + strings.Join(names, ", ") + " FROM " + cp + " ORDER BY id")); got != rows {
				t.Errorf("the clone has %s, want %s", got, rows)
			}
			if !has {
				return
			}

			change := func(edit func(*db.Column)) string {
				t.Helper()
				old := &db.TableDef{Schema: "public", Name: n, Columns: columns(), Indexes: must(s.Indexes(ctx, ref))}
				for i := range old.Columns {
					old.Columns[i].OrigName, old.Columns[i].Invisible = old.Columns[i].Name, false // the browser sends no flag
				}
				for _, ix := range old.Indexes {
					if ix.Primary {
						old.PrimaryKey = ix.Columns
					}
				}
				nw := *old
				nw.Columns = slices.Clone(old.Columns)
				for i := range nw.Columns {
					edit(&nw.Columns[i])
				}
				st, err := s.PlanTable(old, &nw)
				if err == nil {
					err = s.Apply(ctx, st)
				}
				if err != nil {
					t.Fatal(err, st)
				}
				return show()
			}
			if got, want := change(func(c *db.Column) {
				if c.Name == "secret" {
					c.Extra = ""
				}
			}), strings.Replace(before, "secret INT8 NOT VISIBLE", "secret INT8", 1); got != want {
				t.Errorf("shown:\n%s", got)
			}
			if got := change(func(c *db.Column) {
				if c.Name == "secret" {
					c.Extra = "not visible"
				}
			}); got != before {
				t.Errorf("hidden again:\n%s", got)
			}
			got := change(func(c *db.Column) { // rebuilds the table
				if c.Name == "a" {
					c.Type = "STRING(20)"
				}
			})
			if got = strings.ReplaceAll(got, "_manydb_rebuild_pkey", "_pkey"); got != strings.Replace(before, "a STRING NULL", "a STRING(20) NULL", 1) || all() != rows {
				t.Errorf("rebuilt:\n%s\n%s, want %s", got, all(), rows)
			}
		})
	}
}
