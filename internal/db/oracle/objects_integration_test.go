package oracle

import (
	"bytes"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/export"
)

// go-ora decodes no value of a user's type and no VECTOR: a table with such a column did not open.
func TestIntegrationColumnsOfUserTypes(t *testing.T) {
	s := open(t, nil)
	types := []string{"manydb_line", "manydb_pt", "manydb_nums", "manydb_tags", "manydb_open"}
	drop := func() {
		s.Exec(ctx, "DROP TABLE stuff PURGE", 0)
		for _, n := range types {
			s.Exec(ctx, "DROP TYPE "+n+" FORCE", 0)
		}
	}
	drop()
	defer drop()
	run(t, s, "CREATE TYPE manydb_pt AS OBJECT (a NUMBER, b VARCHAR2(20), d DATE)", "CREATE TYPE manydb_nums AS VARRAY(5) OF NUMBER", "CREATE TYPE manydb_tags AS TABLE OF VARCHAR2(20)",
		"CREATE TYPE manydb_line AS OBJECT (p manydb_pt, q manydb_pt)", "CREATE TYPE manydb_open AS OBJECT (a NUMBER) NOT FINAL",
		"CREATE TABLE stuff (id NUMBER PRIMARY KEY, p manydb_pt, n manydb_nums, t manydb_tags, l manydb_line, o manydb_open, v VECTOR, w VECTOR(3, FLOAT32), x XMLTYPE) NESTED TABLE t STORE AS stuff_tags",
		`INSERT INTO stuff VALUES (1, manydb_pt(1.5, 'it''s "é"', DATE '2024-05-06'), manydb_nums(1, NULL, 3), manydb_tags('a', 'b'), manydb_line(manydb_pt(1, 'x', NULL), NULL), manydb_open(1), '[1,2.5]', '[1,2,3]', XMLTYPE('<a/>'))`,
		"INSERT INTO stuff (id) VALUES (2)", "INSERT INTO stuff (id, p, n, t) VALUES (3, manydb_pt(NULL, NULL, NULL), manydb_nums(), manydb_tags())")
	ref := db.ObjRef{Schema: s.CurrentSchema(), Name: "STUFF", Kind: db.KindTable}
	res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 10, Sort: []db.Sort{{Column: "ID"}}})
	if err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"1", `{"A":1.5,"B":"it's \"é\"","D":"2024-05-06T00:00:00"}`, "[1,null,3]", `["a","b"]`, "MANYDB.MANYDB_LINE (not shown)", "MANYDB.MANYDB_OPEN (not shown)", "[1.0E+000,2.5E+000]", "[1.0E+000,2.0E+000,3.0E+000]", "<a/>"} {
		if got := strings.TrimSpace(db.FormatValue(res.Rows[0][i])); got != want {
			t.Errorf("%s: %s, want %s", res.Columns[i].Name, got, want)
		}
		if i > 0 && res.Rows[1][i] != nil {
			t.Errorf("%s: %v for NULL", res.Columns[i].Name, res.Rows[1][i])
		}
	}
	if res.Rows[2][2] != "[]" || res.Rows[2][3] != "[]" || res.Rows[2][1] != `{"A":null,"B":null,"D":null}` || res.Columns[1].Type != "MANYDB_PT" || res.Columns[6].Type != "VECTOR" {
		t.Errorf("%+v", res)
	}
	table := func(f string, cols ...string) (string, error) {
		var file bytes.Buffer
		err := export.Table(ctx, s, ref, db.FilterSet{}, export.Options{Format: export.Format(f), Dialect: "oracle", Columns: cols}, &file, nil)
		return file.String(), err
	}
	if text, err := table("csv"); err != nil || !strings.Contains(text, "MANYDB.MANYDB_LINE (not shown)") {
		t.Errorf("csv: %s %v", text, err)
	}
	if _, err := table("sql"); err == nil || !strings.Contains(err.Error(), "column P is of type MANYDB_PT, whose values cannot be written as SQL: leave the column out") {
		t.Errorf("sql: %v", err)
	}
	if text, err := table("sql", "ID", "V", "X"); err != nil || !strings.Contains(text, "[1.0E+000,2.5E+000]") {
		t.Errorf("sql without them: %s %v", text, err)
	}
	set := func(col string, v any) error {
		st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "ID", Val: int64(1)}}, Set: []db.KeyVal{{Col: col, Val: v}}}})
		if err == nil {
			err = s.Apply(ctx, st)
		}
		return err
	}
	if err := set("P", "{}"); err == nil || !strings.Contains(err.Error(), "column P is of type MANYDB_PT") {
		t.Errorf("an object was edited: %v", err)
	}
	long := "[" + strings.Repeat("1.25,", 9999) + "2]"
	for _, err := range []error{set("P", nil), set("X", "<b/>"), set("W", "[4,5,6]"), set("V", long)} {
		if err != nil {
			t.Error(err)
		}
	}
	if count(t, s, "stuff WHERE id = 1 AND p IS NULL AND VECTOR_DIMENSION_COUNT(v) = 10000") != int64(1) {
		t.Error("the edits are not there")
	}
	for _, f := range []db.Filter{{Column: "W", Op: "=", Value: "[4.0E+000,5.0E+000,6.0E+000]"}, {Column: db.AnyColumn, Op: "Contains", Value: "1"}, {Column: "N", Op: "IS NOT NULL"}} {
		f.Enabled = true
		if res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Filters: db.FilterSet{Filters: []db.Filter{f}}}); err != nil || len(res.Rows) == 0 || res.Rows[0][0] != int64(1) {
			t.Errorf("%+v: %+v %v", f, res, err)
		}
	}
	run(t, s, "ALTER TABLE stuff DROP PRIMARY KEY")
	if _, err := s.Plan([]db.Change{{Kind: db.Delete, ObjRef: ref, Key: []db.KeyVal{{Col: "ID", Val: int64(3)}, {Col: "N", Val: "[]"}}}}); err == nil || !strings.Contains(err.Error(), "cannot be compared") {
		t.Errorf("a row is found by a value that cannot be compared: %v", err)
	}
	run(t, s, "DROP TABLE stuff PURGE", "CREATE TABLE stuff (id NUMBER, v VECTOR)", "INSERT INTO stuff VALUES (1, '[1,2]')")
	if err := set("V", long); err != nil {
		t.Error(err)
	}
	run(t, s, "CREATE TABLE things (id NUMBER, v VECTOR)")
	copied(t, s, "sql")
	if count(t, s, "things WHERE VECTOR_DIMENSION_COUNT(v) = 10000") != int64(1) {
		t.Error("a long VECTOR was not copied")
	}
}
