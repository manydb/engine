package oracle

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
	"manydb/internal/export"
)

// A statement that is run once reaches the server once, whatever has to be converted for the driver: its functions may change data.
func TestIntegrationAQueryRunsOnce(t *testing.T) {
	s := open(t, nil)
	drop := func() {
		for _, q := range []string{"DROP VIEW manydb_calling", "DROP FUNCTION manydb_list", "DROP FUNCTION manydb_any", "DROP FUNCTION manydb_doc", "DROP FUNCTION manydb_called", "DROP TABLE manydb_calls PURGE", "DROP TYPE manydb_nums FORCE", "DROP SEQUENCE manydb_once"} {
			s.Exec(ctx, q, 0)
		}
	}
	drop()
	defer drop()
	const calls = " IS PRAGMA AUTONOMOUS_TRANSACTION; BEGIN INSERT INTO manydb_calls VALUES (1); COMMIT; RETURN "
	run(t, s, "CREATE TABLE manydb_calls (n NUMBER)", "CREATE TYPE manydb_nums AS VARRAY(5) OF NUMBER", "CREATE SEQUENCE manydb_once",
		"CREATE FUNCTION manydb_called(n NUMBER) RETURN NUMBER"+calls+"n; END;", "CREATE FUNCTION manydb_list(n NUMBER) RETURN manydb_nums"+calls+"manydb_nums(n, 2); END;",
		"CREATE FUNCTION manydb_any(n NUMBER) RETURN SYS.ANYDATA"+calls+"SYS.ANYDATA.CONVERTNUMBER(n); END;", `CREATE FUNCTION manydb_doc(n NUMBER) RETURN CLOB`+calls+`'{"a":1}'; END;`,
		"CREATE TABLE stuff (id NUMBER PRIMARY KEY, j JSON, c CLOB CHECK (c IS JSON), b BLOB CHECK (b IS JSON), v VECTOR, l manydb_nums, i INTERVAL DAY TO SECOND)",
		`INSERT INTO stuff SELECT LEVEL, JSON('{"a":1}'), '{"a":1}', UTL_RAW.CAST_TO_RAW('{"a":1}'), '[1,2]', manydb_nums(1, 2), INTERVAL '1' DAY FROM dual CONNECT BY LEVEL <= 3`,
		"CREATE VIEW manydb_calling AS SELECT id, manydb_called(id) AS f, c, b, i FROM stuff")
	called := func(name string, want int, f func() error) {
		t.Helper()
		run(t, s, "DELETE FROM manydb_calls")
		if err := f(); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if got := count(t, s, "manydb_calls"); got != int64(want) {
			t.Errorf("%s: called %v times, want %d", name, got, want)
		}
	}
	for text, want := range map[string]int{
		"SELECT manydb_called(1) FROM dual":                                            1,
		"SELECT manydb_called(1), JSON('{}') FROM dual":                                1,
		"SELECT manydb_called(1), INTERVAL '1' DAY FROM dual":                          1,
		"SELECT manydb_called(id), j, c, b, v, l, i FROM stuff":                        3,
		"SELECT manydb_called(id) AS f, j FROM stuff ORDER BY f DESC":                  3,
		"SELECT manydb_called(id), v FROM stuff WHERE id = 1 FOR UPDATE":               0, // refused before it runs
		"SELECT manydb_called(id), j, c FROM stuff WHERE id = 1 FOR UPDATE":            1,
		"SELECT manydb_once.NEXTVAL, manydb_called(1), j FROM stuff WHERE id = 1":      1,
		"SELECT manydb_list(1) FROM dual":                                              1,
		"SELECT manydb_list(id), id FROM stuff":                                        3,
		"SELECT manydb_any(1) FROM dual":                                               1,
		"SELECT manydb_doc(1) FROM dual":                                               1,
		"SELECT TO_BLOB(HEXTORAW('00')), manydb_doc(1) AS a, manydb_list(1) FROM dual": 2,
		"WITH a AS (SELECT /*+ MATERIALIZE */ manydb_called(id) AS f FROM stuff) SELECT x.f, JSON('{}') FROM a x JOIN a y ON x.f = y.f": 3,
	} {
		called(text, want, func() error {
			short, cancel := context.WithTimeout(ctx, 30*time.Second)
			defer cancel()
			_, err := s.Exec(short, text, 0)
			if want == 0 && err != nil && strings.Contains(err.Error(), "column V of type VECTOR in this statement: leave it out, or select it as JSON_SERIALIZE(FROM_VECTOR(V RETURNING CLOB) RETURNING CLOB)") {
				return nil
			}
			return err
		})
	}
	if res, err := s.Exec(ctx, "SELECT manydb_once.NEXTVAL FROM dual", 0); err != nil || res.Rows[0][0] != int64(2) {
		t.Errorf("the sequence went on by itself: %+v %v", res, err)
	}
	view := db.ObjRef{Schema: s.CurrentSchema(), Name: "MANYDB_CALLING", Kind: db.KindView}
	called("browse", 3, func() error { _, err := s.Rows(ctx, db.RowQuery{ObjRef: view, Limit: 10}); return err })
	called("export", 3, func() error {
		return export.Table(ctx, s, view, db.FilterSet{}, export.Options{Format: "csv"}, &bytes.Buffer{}, nil)
	})
}

// The SQL editor shows what the grid shows, and asking for the columns' types ends no transaction.
func TestIntegrationTypesInTheEditor(t *testing.T) {
	s := open(t, nil)
	drop := func() {
		s.Exec(ctx, "DROP TABLE stuff PURGE", 0)
		for _, n := range []string{"manydb_line", "manydb_pt", "manydb_nums"} {
			s.Exec(ctx, "DROP TYPE "+n+" FORCE", 0)
		}
	}
	drop()
	defer drop()
	run(t, s, "CREATE TYPE manydb_pt AS OBJECT (a NUMBER, b VARCHAR2(20))", "CREATE TYPE manydb_nums AS VARRAY(5) OF NUMBER", "CREATE TYPE manydb_line AS OBJECT (p manydb_pt)",
		"CREATE TABLE stuff (id NUMBER PRIMARY KEY, v VECTOR, p manydb_pt, n manydb_nums, l manydb_line, x XMLTYPE, a SYS.ANYDATA, c NCLOB, b BLOB)",
		"INSERT INTO stuff VALUES (1, '[1.25,2]', manydb_pt(1, 'é'), manydb_nums(1, 2), manydb_line(manydb_pt(1, 'x')), XMLTYPE('<a/>'), SYS.ANYDATA.CONVERTNUMBER(1), N'ж', HEXTORAW('00FF'))", "INSERT INTO stuff (id) VALUES (2)")
	grid, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Schema: s.CurrentSchema(), Name: "STUFF"}, Sort: []db.Sort{{Column: "ID"}}})
	if err != nil {
		t.Fatal(err)
	}
	const all = "SELECT * FROM stuff ORDER BY id"
	res, err := s.Exec(ctx, all, 0)
	if err != nil {
		t.Fatal(err)
	}
	for i, c := range res.Columns {
		if c.Name != grid.Columns[i].Name || c.Type != grid.Columns[i].Type && c.Name != "C" {
			t.Errorf("%+v, in the grid %+v", c, grid.Columns[i])
		}
		for r := range res.Rows {
			if a, b := db.FormatValue(res.Rows[r][i]), db.FormatValue(grid.Rows[r][i]); a != b || r == 1 && i > 0 && a != "NULL" {
				t.Errorf("%s: %s, in the grid %s", c.Name, a, b)
			}
		}
	}
	if db.FormatValue(res.Rows[0][3]) != "[1,2]" || db.FormatValue(res.Rows[0][1]) != "[1.25E+000,2.0E+000]" {
		t.Errorf("%+v", res.Rows[0])
	}
	long := "SELECT s.*, '" + strings.Repeat("é", 1500) + "' AS a, '" + strings.Repeat("x", 3000) + "' AS b, id AS id FROM stuff s ORDER BY s.id" // over 4,000 bytes
	if res, err := s.Exec(ctx, long, 0); err != nil || len(res.Columns) != 12 || res.Rows[0][11] != int64(1) || db.FormatValue(res.Rows[0][3]) != "[1,2]" {
		t.Errorf("a long query: %v", err)
	}
	for text, want := range map[string]string{
		"SELECT nosuch, v FROM stuff":                 "ORA-00904",
		"SELECT l FROM stuff WHERE id = 1 FOR UPDATE": "column L of type MANYDB_LINE in this statement: leave it out (",
		"SELECT n FROM stuff WHERE id = 1 FOR UPDATE": "or select it as JSON_OBJECT('v' VALUE N RETURNING CLOB)",
		"SELECT x FROM stuff WHERE id = 2 FOR UPDATE": "a NULL in column X, an XMLTYPE: select it as XMLSERIALIZE(CONTENT X AS CLOB)",
	} {
		if _, err := s.Exec(ctx, text, 0); err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "ORA-06512") {
			t.Errorf("%s: %v", text, err)
		}
	}
	// what the errors advise is taken
	if res, err := s.Exec(ctx, "SELECT JSON_SERIALIZE(FROM_VECTOR(V RETURNING CLOB) RETURNING CLOB), JSON_OBJECT('v' VALUE N RETURNING CLOB), XMLSERIALIZE(CONTENT X AS CLOB), SYS.ANYDATA.GETTYPENAME(A) FROM stuff WHERE id = 1 FOR UPDATE", 0); err != nil || db.FormatValue(res.Rows[0][1]) != `{"v":[1,2]}` || res.Rows[0][3] != "SYS.NUMBER" {
		t.Errorf("%+v %v", res, err)
	}
	p, err := s.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, text := range []string{all, "SELECT id FROM stuff WHERE id = 1 FOR UPDATE", all, all} {
		if _, err := p.Exec(ctx, text, 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.Exec(ctx, "SELECT id FROM stuff WHERE id = 1 FOR UPDATE NOWAIT", 0); err == nil || !strings.Contains(err.Error(), "ORA-00054") {
		t.Errorf("the pinned connection lost its lock: %v", err)
	}
}

// An account that may not use DBMS_SQL runs its queries as they are, and is not asked again on that connection.
func TestIntegrationWithoutDescribe(t *testing.T) {
	whole := describeQuery
	defer func() { describeQuery = whole }()
	describeQuery = strings.ReplaceAll(describeQuery, "DBMS_SQL.", "manydb_no_such_package.")
	s := open(t, nil)
	defer s.Exec(ctx, "DROP FUNCTION manydb_fine", 0)
	run(t, s, "CREATE OR REPLACE FUNCTION manydb_fine(n NUMBER) RETURN NUMBER IS BEGIN RETURN n; END;", "CREATE TABLE stuff (id NUMBER, j JSON, x XMLTYPE)", "INSERT INTO stuff VALUES (1, JSON('{\"a\":1}'), NULL)")
	if res, err := s.Exec(ctx, "SELECT id, j FROM stuff", 0); err != nil || res.Rows[0][1] != `{"a":1}` || res.Columns[1].Type != "JSON" {
		t.Errorf("%+v %v", res, err)
	}
	if _, err := s.Exec(ctx, "SELECT x FROM stuff", 0); err == nil || !strings.Contains(err.Error(), "convert the columns of unusual types, an XMLTYPE as") {
		t.Errorf("%v", err)
	}
	for q, blind := range map[string]bool{describeQuery: true, whole: false} { // the second fails for the function that the user's query calls wrongly
		c, err := &conn{}, sqlbase.Base(s).B.(*sqlbase.SQLBackend).DB.QueryRowContext(ctx, q, "SELECT manydb_fine() FROM dual").Scan(new(string))
		if err == nil {
			t.Fatal("no error")
		}
		if c.unable(err); c.blind != blind {
			t.Errorf("not asked again: %v, want %v: %v", c.blind, blind, err)
		}
	}
}
