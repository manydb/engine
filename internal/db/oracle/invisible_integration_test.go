package oracle

import (
	"bytes"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/export"
	"manydb/internal/importer"
)

// SELECT * leaves an INVISIBLE column out: so do the grid and an export that was not asked for it, but not the structure.
func TestIntegrationInvisibleColumns(t *testing.T) {
	s := open(t, nil)
	run(t, s, "CREATE TABLE stuff (id NUMBER PRIMARY KEY, secret NUMBER INVISIBLE DEFAULT 7 NOT NULL, x XMLTYPE, dbl INVISIBLE AS (id * 2), gone NUMBER, name VARCHAR2(9))",
		"INSERT INTO stuff (id, secret, x, name) VALUES (1, 42, XMLTYPE('<a/>'), 'n')", "CREATE INDEX stuff_up ON stuff (UPPER(name))", "ALTER TABLE stuff SET UNUSED COLUMN gone")
	ref := db.ObjRef{Schema: s.CurrentSchema(), Name: "STUFF", Kind: db.KindTable}
	cols, err := s.Columns(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	var list []string
	for _, c := range cols {
		list = append(list, c.Name+":"+c.Extra)
		if c.Invisible != strings.HasSuffix(c.Extra, "INVISIBLE") {
			t.Errorf("%+v", c)
		}
	}
	if got := strings.Join(list, ", "); got != `ID:, X:, NAME:, SECRET:INVISIBLE, DBL:GENERATED ALWAYS AS ("ID"*2) VIRTUAL INVISIBLE` {
		t.Errorf("columns: %s", got)
	}
	res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref})
	if err != nil || len(res.Columns) != 3 {
		t.Errorf("browse: %+v %v", res, err)
	}
	if res, err = s.Rows(ctx, db.RowQuery{ObjRef: ref, Columns: []string{"SECRET"}}); err != nil || res.Rows[0][0] != int64(42) {
		t.Errorf("asked for: %+v %v", res, err)
	}
	def, err := s.DDL(ctx, ref)
	if err != nil || strings.Count(def, "INVISIBLE") != 2 {
		t.Errorf("%s %v", def, err)
	}
	file := func(o export.Options) string {
		t.Helper()
		var b bytes.Buffer
		if err := export.Table(ctx, s, ref, db.FilterSet{}, o, &b, nil); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	if got := file(export.Options{Format: "csv"}); !strings.HasPrefix(got, "ID,X,NAME\n") {
		t.Errorf("csv: %s", got)
	}
	if got := file(export.Options{Format: "csv", Invisible: true}); !strings.HasPrefix(got, "ID,X,NAME,SECRET,DBL\n") || !strings.Contains(got, ",42,2") {
		t.Errorf("csv with them: %s", got)
	}
	if got := file(export.Options{Format: "sql", Dialect: "oracle"}); !strings.HasPrefix(got, "-- INVISIBLE columns, not in this file: SECRET, DBL\n") || strings.Contains(got, "42") {
		t.Errorf("sql: %s", got)
	}
	text := file(export.Options{Format: "sql", Dialect: "oracle", Invisible: true, Structure: true, DDL: def})
	run(t, s, "DROP TABLE stuff PURGE")
	if err := importer.Run(ctx, s, strings.NewReader(text), importer.Options{Source: "sql", Table: ref, Driver: "oracle"}, nil); err != nil {
		t.Fatalf("%v\n%s", err, text)
	}
	if res, err := s.Exec(ctx, "SELECT secret, dbl FROM stuff", 0); err != nil || res.Rows[0][0] != int64(42) || res.Rows[0][1] != int64(2) {
		t.Errorf("%+v %v", res, err)
	}
	if res, err := s.Exec(ctx, "SELECT * FROM stuff", 0); err != nil || len(res.Columns) != 3 {
		t.Errorf("the copy shows them: %+v %v", res, err)
	}
	// the catalog's CREATE TABLE, for an account without DBMS_METADATA
	run(t, s, "DROP TABLE stuff PURGE")
	d := &db.TableDef{Schema: ref.Schema, Name: "STUFF", Columns: cols, PrimaryKey: []string{"ID"}}
	st, err := s.PlanTable(nil, d)
	if err == nil {
		err = s.Apply(ctx, st)
	}
	if err != nil {
		t.Errorf("%v", err)
	}
	if got, err := s.Columns(ctx, ref); err != nil || len(got) != 5 || !got[3].Invisible || got[3].Default != "7" {
		t.Errorf("%+v %v", got, err)
	}
}
