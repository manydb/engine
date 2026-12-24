package oracle

import (
	"testing"

	"manydb/internal/db"
)

// TO_CHAR holds 4,000 bytes: one longer value in the table was enough for a filter to fail.
func TestIntegrationFiltersLookThroughLongValues(t *testing.T) {
	s := open(t, nil)
	run(t, s, "CREATE TABLE stuff (id NUMBER PRIMARY KEY, c CLOB, n NCLOB, b BLOB, x XMLTYPE, j JSON, r ROWID, w NVARCHAR2(2000))", `DECLARE c CLOB; BEGIN
  FOR i IN 1..500 LOOP c := c || RPAD('é', 1000, 'x'); END LOOP;
  c := 'start' || c || '100% needle';
  INSERT INTO stuff VALUES (1, c, TO_NCLOB(c), TO_BLOB(UTL_RAW.CAST_TO_RAW('start needle')), XMLTYPE('<a>' || c || '</a>'), JSON('{"a":"' || c || '"}'), 'AAAACPAABAAAAShAAA', RPAD(N'漢', 1990, N'漢') || N'needle');
  INSERT INTO stuff VALUES (2, 'short', 'short', TO_BLOB(HEXTORAW('00')), XMLTYPE('<b/>'), JSON('"short"'), NULL, 'short');
  INSERT INTO stuff (id) VALUES (3);
END;`)
	ref := db.ObjRef{Schema: s.CurrentSchema(), Name: "STUFF"}
	for _, c := range []struct {
		col, op, val string
		want         int64 // the sum of the ids found
	}{
		{"C", "Contains", "needle", 1}, {"C", "Contains", "0% n", 1}, {"C", "Contains", "0_ n", 0}, {"C", "Not contains", "needle", 2}, {"C", "Has prefix", "start", 1}, {"C", "Has suffix", "needle", 1}, {"C", "LIKE", "st%needle", 1},
		{"C", "=", "short", 2}, {"C", "<>", "short", 1}, {"C", "<", "sta", 2}, {"C", ">=", "sta", 1}, {"C", "IN", "short, x", 2}, {"C", "NOT IN", "short, x", 1}, {"C", "BETWEEN", "a AND short", 2}, {"C", "NOT BETWEEN", "a AND short", 1}, {"C", "IS NULL", "", 3}, {"C", "IS NOT NULL", "", 3},
		{"N", "Contains", "needle", 1}, {"N", "Not contains", "needle", 2}, {"N", "Has prefix", "start", 1}, {"N", "Has suffix", "needle", 1}, {"N", "LIKE", "st%needle", 1}, {"N", "=", "short", 2}, {"N", "<>", "short", 1}, {"N", "BETWEEN", "a AND short", 2},
		{"B", "Contains", "needle", 1}, {"X", "Contains", "needle", 1}, {"J", "Contains", "needle", 1}, {"R", "Contains", "ShAAA", 1}, {"W", "Contains", "needle", 1},
		{db.AnyColumn, "Contains", "needle", 1}, {db.AnyColumn, "Not contains", "needle", 5}, {db.AnyColumn, "=", "short", 2}, {db.AnyColumn, "<>", "short", 4}, {db.AnyColumn, "IN", "short, 3", 5}, {db.AnyColumn, "NOT IN", "short, 3", 1},
	} {
		q := db.RowQuery{ObjRef: ref, Columns: []string{"ID"}, Filters: db.FilterSet{Filters: []db.Filter{{Column: c.col, Op: c.op, Value: c.val, Enabled: true}}}}
		res, err := s.Rows(ctx, q)
		if err != nil {
			t.Errorf("%q %s %s: %v", c.col, c.op, c.val, err)
			continue
		}
		var got int64
		for _, r := range res.Rows {
			got += r[0].(int64)
		}
		if n, err := s.Count(ctx, q, false); err != nil || n.N != int64(len(res.Rows)) || got != c.want {
			t.Errorf("%q %s %s: rows %v, want the ids to add up to %d; count %+v %v", c.col, c.op, c.val, res.Rows, c.want, n, err)
		}
	}
}
