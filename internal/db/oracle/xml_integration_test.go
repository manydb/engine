package oracle

import (
	"bytes"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/export"
	"manydb/internal/importer"
)

// run executes statements that must work.
func run(t *testing.T, s db.Session, stmts ...string) {
	t.Helper()
	for _, q := range stmts {
		if _, err := s.Exec(ctx, q, 0); err != nil {
			t.Fatalf("%.200s: %v", q, err)
		}
	}
}

// copied exports STUFF in a format and imports the file into THINGS, an empty table of the same structure.
func copied(t *testing.T, s db.Session, format string) string {
	t.Helper()
	var file bytes.Buffer
	from, to := db.ObjRef{Schema: s.CurrentSchema(), Name: "STUFF", Kind: db.KindTable}, db.ObjRef{Schema: s.CurrentSchema(), Name: "THINGS", Kind: db.KindTable}
	if err := export.Table(ctx, s, from, db.FilterSet{}, export.Options{Format: export.Format(format), Dialect: "oracle", Table: "STUFF"}, &file, nil); err != nil {
		t.Fatalf("%s export: %v", format, err)
	}
	text := strings.ReplaceAll(file.String(), `."STUFF"`, `."THINGS"`)
	if err := importer.Run(ctx, s, strings.NewReader(text), importer.Options{Source: importer.Source(format), Header: true, EmptyIsNull: true, Table: to, Driver: "oracle"}, nil); err != nil {
		msg := err.Error()
		t.Errorf("%s import: %.200s ... %s", format, msg, msg[max(0, len(msg)-300):]) // the statement is in it
	}
	return text
}

// Oracle calls XMLTYPE and nested table columns virtual: they were taken for computed ones and left out.
func TestIntegrationXMLIsNotComputed(t *testing.T) {
	s := open(t, nil)
	defer s.Exec(ctx, "DROP TYPE manydb_tags FORCE", 0)
	run(t, s, "CREATE OR REPLACE TYPE manydb_tags AS TABLE OF VARCHAR2(20)", "CREATE TABLE stuff (id NUMBER, x XMLTYPE DEFAULT XMLTYPE('<d/>'), v AS (id * 2), t manydb_tags) NESTED TABLE t STORE AS stuff_tags")
	cols, err := s.Columns(ctx, db.ObjRef{Schema: s.CurrentSchema(), Name: "STUFF"})
	if err != nil || len(cols) != 4 {
		t.Fatalf("%+v %v", cols, err)
	}
	for _, c := range cols {
		if c.Generated() != (c.Name == "V") {
			t.Errorf("%s: %q", c.Name, c.Extra)
		}
	}
	if !strings.Contains(cols[1].Default, "<d/>") {
		t.Errorf("the default of X: %+v", cols[1])
	}
	run(t, s, "DROP TABLE stuff PURGE", "CREATE TABLE stuff (id NUMBER PRIMARY KEY, x XMLTYPE, v VARCHAR2(20))", "INSERT INTO stuff VALUES (1, XMLTYPE('<a>it''s &amp; é</a>'), 'q')", "INSERT INTO stuff VALUES (2, NULL, 'r')",
		"CREATE TABLE things (id NUMBER PRIMARY KEY, x XMLTYPE, v VARCHAR2(20))")
	for _, f := range []string{"sql", "csv", "json"} {
		run(t, s, "DELETE FROM things")
		text := copied(t, s, f)
		res, err := s.Exec(ctx, "SELECT COUNT(CASE WHEN XMLCAST(x AS VARCHAR2(99)) = 'it''s & é' THEN 1 END), COUNT(*) FROM things", 0)
		if err != nil || res.Rows[0][0] != int64(1) || res.Rows[0][1] != int64(2) {
			t.Errorf("%s: %+v %v\n%s", f, res, err, text)
		}
	}
}

// go-ora shows these as its own fields and as NULL.
func TestIntegrationFileAndAnyColumns(t *testing.T) {
	s := open(t, nil)
	const cols = " (id NUMBER, f BFILE, a SYS.ANYDATA)"
	run(t, s, "CREATE TABLE stuff"+cols, "CREATE TABLE things"+cols, "INSERT INTO stuff VALUES (1, BFILENAME('DIR', 'it''s'), NULL)", "INSERT INTO stuff VALUES (2, NULL, NULL)")
	if text := copied(t, s, "sql"); !strings.Contains(text, "(1, BFILENAME('DIR', 'it''s'), NULL)") || count(t, s, "things WHERE f IS NOT NULL") != int64(1) {
		t.Errorf("%s", text)
	}
	run(t, s, "INSERT INTO stuff VALUES (3, NULL, SYS.ANYDATA.CONVERTNUMBER(1))")
	ref := db.ObjRef{Schema: s.CurrentSchema(), Name: "STUFF"}
	res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Sort: []db.Sort{{Column: "ID"}}})
	if err != nil || res.Rows[2][2] != "ANYDATA SYS.NUMBER" || res.Rows[0][2] != nil || res.Columns[1].Type != "BFILE" || res.Columns[2].Type != "ANYDATA" {
		t.Errorf("%+v %v", res, err)
	}
	if err := export.Table(ctx, s, ref, db.FilterSet{}, export.Options{Format: "sql", Dialect: "oracle"}, &bytes.Buffer{}, nil); err == nil || !strings.Contains(err.Error(), "leave the column out") {
		t.Errorf("an ANYDATA in a SQL export: %v", err)
	}
}
