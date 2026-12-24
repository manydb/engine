package oracle

import (
	"bytes"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/export"
)

// The SQL editor, a cursor and an export of a result read JSON through the user's own SELECT.
func TestIntegrationLongJSONInAQuery(t *testing.T) {
	s := open(t, nil)
	run(t, s, "CREATE TABLE stuff (id NUMBER, j JSON, c CLOB CHECK (c IS JSON), b BLOB CHECK (b IS JSON))", `DECLARE c CLOB; b BLOB; o1 INTEGER; o2 INTEGER; l INTEGER; w INTEGER; BEGIN
  FOR n IN 1..3 LOOP
    c := NULL;
    FOR i IN 1..CASE n WHEN 1 THEN 1 WHEN 2 THEN 400 ELSE 5000 END LOOP c := c || 'é' || RPAD('a', 98, 'b'); END LOOP;
    c := '{ "a" : "' || c || '" }';
    o1 := 1; o2 := 1; l := 0; DBMS_LOB.CREATETEMPORARY(b, TRUE);
    DBMS_LOB.CONVERTTOBLOB(b, c, DBMS_LOB.LOBMAXSIZE, o1, o2, NLS_CHARSET_ID('AL32UTF8'), l, w);
    INSERT INTO stuff VALUES (n, JSON(c), c, b);
  END LOOP;
END;`)
	doc := func(n int64, blank bool) string {
		text := strings.Repeat("é"+"a"+strings.Repeat("b", 97), map[int64]int{1: 1, 2: 400, 3: 5000}[n])
		if blank {
			return `{ "a" : "` + text + `" }`
		}
		return `{"a":"` + text + `"}`
	}
	check := func(name string, cols []string, rows [][]any) {
		t.Helper()
		if len(rows) != 3 {
			t.Errorf("%s: %d rows", name, len(rows))
		}
		for _, r := range rows {
			for i, c := range cols[1:] {
				want := doc(r[0].(int64), c != "J")
				if got := db.FormatValue(r[i+1]); got != want {
					t.Errorf("%s: row %v, %s: %d bytes %.40q, want %d", name, r[0], c, len(got), got, len(want))
				}
			}
		}
	}
	for _, text := range []string{"SELECT id, j, c, b FROM stuff ORDER BY id DESC", "SELECT id, c FROM stuff", "SELECT id, b FROM stuff", "SELECT id, j, j FROM stuff; ",
		"WITH a AS (SELECT id, j FROM stuff) SELECT * FROM a -- the end"} {
		res, err := s.Exec(ctx, text, 0)
		if err != nil {
			t.Errorf("%s: %v", text, err)
			continue
		}
		cols := make([]string, len(res.Columns))
		for i, c := range res.Columns {
			cols[i] = c.Name
		}
		check(text, cols, res.Rows)
		for i, c := range res.Columns[1:] {
			if want := map[string]string{"J": "JSON", "C": "CLOB", "B": "JSON"}[cols[i+1]]; c.Type != want {
				t.Errorf("%s: %s is shown as %s", text, c.Name, c.Type)
			}
		}
		if strings.Contains(text, "DESC") && res.Rows[0][0] != int64(3) {
			t.Errorf("the order: %v", res.Rows[0][0])
		}
		var file bytes.Buffer
		if err := export.Write(&file, res, export.Options{Format: "json"}); err != nil || file.Len() < 500_000 {
			t.Errorf("export: %d bytes, %v", file.Len(), err)
		}
	}
	res, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Schema: s.CurrentSchema(), Name: "STUFF"}, Columns: []string{"ID", "J", "C", "B"}})
	if err != nil {
		t.Fatal(err)
	}
	check("browse", []string{"ID", "J", "C", "B"}, res.Rows)
	if res, err := s.Exec(ctx, "SELECT id, j FROM stuff WHERE id = 1 FOR UPDATE", 0); err != nil || res.Rows[0][1] != doc(1, false) {
		t.Errorf("FOR UPDATE, short: %+v %v", res, err)
	}
	if _, err := s.Exec(ctx, "SELECT id, j FROM stuff WHERE id = 2 FOR UPDATE", 0); err == nil || !strings.Contains(err.Error(), "first 32 KB of the value in column J") {
		t.Errorf("FOR UPDATE, cut: %v", err)
	}
	run(t, s, "CREATE SEQUENCE manydb_whole") // NEXTVAL stands in no subquery
	defer s.Exec(ctx, "DROP SEQUENCE manydb_whole", 0)
	for _, c := range []string{"j", "c", "b"} {
		if _, err := s.Exec(ctx, "SELECT manydb_whole.NEXTVAL, "+c+" FROM stuff WHERE id = 3", 0); err == nil || !strings.Contains(err.Error(), "first 32 KB of the value in column "+strings.ToUpper(c)) {
			t.Errorf("NEXTVAL and %s, cut: %v", c, err)
		}
	}
	for v, want := range map[string]string{"INTERVAL '1 02:03:04.123456789' DAY TO SECOND(9)": "+01 02:03:04.123456789", "INTERVAL '-1 02:03:04.5' DAY TO SECOND(6)": "-01 02:03:04.500000"} {
		if res, err := s.Exec(ctx, "SELECT "+v+" AS i FROM dual", 0); err != nil || res.Rows[0][0] != want || res.Columns[0].Type != "INTERVAL DAY TO SECOND" || res.Columns[0].Name != "I" {
			t.Errorf("%s: %+v %v", v, res, err)
		}
	}
	run(t, s, "CREATE OR REPLACE FUNCTION manydb_says RETURN NUMBER IS BEGIN DBMS_OUTPUT.PUT_LINE('said'); RETURN 1; END;")
	defer s.Exec(ctx, "DROP FUNCTION manydb_says", 0)
	if res, err := s.Exec(ctx, "SELECT manydb_says(), j FROM stuff WHERE id = 1", 0); err != nil || strings.Count(res.Message, "said") != 1 {
		t.Errorf("printed twice: %+v %v", res, err)
	}
}
