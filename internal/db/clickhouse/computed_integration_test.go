package clickhouse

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

// #1095: SELECT * leaves MATERIALIZED and ALIAS columns out: so do the grid and an export that was not asked for them, which says
// so. An EPHEMERAL one cannot be read at all. Neither an INSERT nor an edit of another cell names any of them.
func TestComputedColumns(t *testing.T) {
	s, ctx := open(t), context.Background()
	n := tmpTable(t, s, "id UInt32, a String, d String DEFAULT concat(a, '-', e), m UInt32 MATERIALIZED id * 2 COMMENT 'twice', al UInt32 ALIAS id * 3, e String EPHEMERAL, e2 UInt8 EPHEMERAL 3, z UInt8 DEFAULT 7")
	ref := db.ObjRef{Name: n, Kind: db.KindTable}
	run := func(q string) string {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return fmt.Sprint(r.Rows)
	}
	all := func() string { return run("SELECT id, a, d, m, al, z FROM " + n + " ORDER BY id") }
	run("INSERT INTO " + n + " (id, a, e) VALUES (1, 'x', 'one'), (2, 'y', 'two')")
	rows, def := all(), run("SHOW CREATE TABLE "+n)
	if rows != "[[1 x x-one 2 3 7] [2 y y-two 4 6 7]]" {
		t.Fatal(rows)
	}
	cols, err := s.Columns(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	var hidden []string
	for _, c := range cols {
		if c.Invisible {
			hidden = append(hidden, c.Name)
		}
	}
	if got := strings.Join(hidden, ","); got != "m,al,e,e2" || db.WholeColumns(cols) != nil {
		t.Errorf("hidden: %s, whole %v", got, db.WholeColumns(cols))
	}

	ddl, err := s.DDL(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	file := func(f export.Format, asked bool) (text, note string) {
		t.Helper()
		var b bytes.Buffer
		o := export.Options{Format: f, Dialect: "clickhouse", Invisible: asked, Structure: f == "sql", DDL: ddl, Note: func(x string) { note += x }}
		if err := export.Table(ctx, s, ref, db.FilterSet{}, o, &b, nil); err != nil {
			t.Fatalf("%s %v: %v", f, asked, err)
		}
		return b.String(), note
	}
	const said = "MATERIALIZED and ALIAS columns, not in the file: m, al"
	files := map[string]string{}
	for _, f := range export.Formats {
		for _, asked := range []bool{false, true} {
			text, note := file(export.Format(f), asked)
			files[fmt.Sprint(f, asked)] = text
			if want := !asked || f == "sql"; (note == said) != want || !want && note != "" { // an INSERT cannot set them
				t.Errorf("%s %v: note %q", f, asked, note)
			}
		}
	}
	if got := files["csvfalse"]; got != "id,a,d,z\n1,x,x-one,7\n2,y,y-two,7\n" {
		t.Errorf("csv: %s", got)
	}
	if got := files["csvtrue"]; got != "id,a,d,m,al,z\n1,x,x-one,2,3,7\n2,y,y-two,4,6,7\n" {
		t.Errorf("csv with them: %s", got)
	}

	for name, source := range map[string]importer.Source{"csvtrue": "csv", "jsontrue": "json", "parquettrue": "parquet", "sqlfalse": "sql", "sqltrue": "sql"} {
		if source == "sql" {
			run("DROP TABLE " + n + " SYNC")
		} else {
			run("TRUNCATE TABLE " + n)
		}
		if err := importer.Run(ctx, s, strings.NewReader(files[name]), importer.Options{Source: source, Header: true, Table: ref, Driver: "clickhouse"}, nil); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := all(); got != rows || run("SHOW CREATE TABLE "+n) != def {
			t.Errorf("%s: imported %s, want %s", name, got, rows)
		}
	}

	// the "Any column" filter does not look into them, and an EPHEMERAL one was an error there
	for text, want := range map[string]int{"y-two": 1, "6": 0} {
		res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 10, Filters: db.FilterSet{Filters: []db.Filter{{Column: db.AnyColumn, Op: "=", Value: text, Enabled: true}}}})
		if err != nil || len(res.Rows) != want {
			t.Errorf("any column = %s: %v %v", text, res, err)
		}
	}

	res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 10})
	if err != nil || len(res.Rows) != 2 {
		t.Fatal(res, err)
	}
	key := make([]db.KeyVal, len(res.Columns)) // as both UIs address a row: by all that the grid has
	for i, c := range res.Columns {
		key[i] = db.KeyVal{Col: c.Name, Val: res.Rows[0][i]}
	}
	st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: key, Set: []db.KeyVal{{Col: "a", Val: "new"}}}})
	if err == nil {
		err = s.Apply(ctx, st)
	}
	if err != nil || slices.ContainsFunc(st, func(x db.Statement) bool { return strings.Contains(x.Text, "`m`") }) {
		t.Fatal(err, st)
	}
	if got := all(); got != "[[1 new x-one 2 3 7] [2 y y-two 4 6 7]]" {
		t.Errorf("edited: %s", got)
	}
}
