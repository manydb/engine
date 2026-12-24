package oracle

import "testing"

// A literal holds 4,000 bytes.
func TestIntegrationLongValuesComeBack(t *testing.T) {
	s := open(t, nil)
	const cols = " (id NUMBER PRIMARY KEY, c CLOB, n NCLOB, b BLOB, x XMLTYPE, j JSON)"
	run(t, s, "CREATE TABLE stuff"+cols, "CREATE TABLE things"+cols, `DECLARE c CLOB; b BLOB; BEGIN
  FOR n IN 1..5 LOOP
    c := NULL; DBMS_LOB.CREATETEMPORARY(b, TRUE);
    FOR i IN 1..CASE n WHEN 1 THEN 1 WHEN 2 THEN 40 WHEN 3 THEN 160 WHEN 4 THEN 330 ELSE 1000 END LOOP
      c := c || 'it''s é漢' || UNISTR('\D83D\DE00') || RPAD(i, 90, 'x') || CHR(10) || ';' || CHR(10);
      DBMS_LOB.APPEND(b, HEXTORAW(RPAD(TO_CHAR(i, 'FM0XXX'), 200, '0F')));
    END LOOP;
    INSERT INTO stuff VALUES (n, c, TO_NCLOB(c), b, XMLTYPE('<a>' || c || '</a>'), JSON('{"a":"' || REPLACE(c, CHR(10), '\n') || '"}'));
  END LOOP;
END;`)
	for _, f := range []string{"sql", "csv", "json"} {
		run(t, s, "DELETE FROM things")
		copied(t, s, f)
		res, err := s.Exec(ctx, `SELECT o.id, DBMS_LOB.COMPARE(o.c, i.c), DBMS_LOB.COMPARE(o.n, i.n), DBMS_LOB.COMPARE(o.b, i.b),
			DBMS_LOB.COMPARE(XMLSERIALIZE(CONTENT o.x AS CLOB), XMLSERIALIZE(CONTENT i.x AS CLOB)), CASE WHEN JSON_EQUAL(o.j, i.j) THEN 0 ELSE 1 END
			FROM stuff o LEFT JOIN things i ON i.id = o.id ORDER BY o.id`, 0)
		if err != nil || len(res.Rows) != 5 {
			t.Fatalf("%s: %+v %v", f, res, err)
		}
		for _, r := range res.Rows {
			for i, v := range r[1:] {
				if v != int64(0) {
					t.Errorf("%s: row %v, column %d: %v", f, r[0], i+1, v)
				}
			}
		}
	}
}
