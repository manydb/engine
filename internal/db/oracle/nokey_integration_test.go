package oracle

import (
	"strconv"
	"strings"
	"testing"

	"manydb/internal/db"
)

// A row without a key is found by all its values, those of a type without = too, and so does the filter bar.
func TestIntegrationRowWithoutAKeyByEveryType(t *testing.T) {
	s := open(t, nil)
	long := func(n int) string {
		return `(SELECT XMLCAST(XMLAGG(XMLELEMENT(e, RPAD('é''s', 1000, 'x'))) AS CLOB) FROM dual CONNECT BY LEVEL <= ` + strconv.Itoa(n) + `)`
	}
	for _, c := range []struct{ typ, value, other string }{ // the last row of the table holds NULL, and so it shows an empty LOB
		{"CLOB", "'some ''clob'''", "'x'"}, {"CLOB", "EMPTY_CLOB()", "'x'"}, {"CLOB", long(3), "'x'"}, {"CLOB", long(5), "'x'"}, {"CLOB", long(30), "'x'"}, {"CLOB", long(100), "'x'"},
		{"NCLOB", "N'漢é'", "'x'"}, {"NCLOB", "TO_NCLOB(" + long(40) + ")", "'x'"},
		{"BLOB", "HEXTORAW('00FF10')", "HEXTORAW('00')"}, {"BLOB", "EMPTY_BLOB()", "HEXTORAW('00')"}, {"BLOB", "TO_BLOB(UTL_RAW.CAST_TO_RAW(RPAD('x', 2000, 'y')))", "HEXTORAW('00')"},
		{"JSON", `'{"b":[1,"x"],"a":1.50}'`, "'1'"}, {"JSON", `'"text"'`, "'1'"},
		{"XMLTYPE", "XMLTYPE('<a><b>1</b></a>')", "XMLTYPE('<a/>')"}, {"XMLTYPE", "XMLTYPE('<a>' || " + long(40) + " || '</a>')", "XMLTYPE('<a/>')"},
		{"TIMESTAMP(9)", "TIMESTAMP '2024-05-06 07:08:09.123456789'", "SYSTIMESTAMP"}, {"TIMESTAMP(9) WITH TIME ZONE", "TIMESTAMP '2024-05-06 07:08:09.123456789 -03:00'", "SYSTIMESTAMP"},
		{"TIMESTAMP(9) WITH LOCAL TIME ZONE", "TIMESTAMP '2024-05-06 07:08:09.123456789 -03:00'", "SYSTIMESTAMP"},
		{"BOOLEAN", "TRUE", "FALSE"}, {"INTERVAL DAY(2) TO SECOND(9)", "INTERVAL '1 02:03:04.123456789' DAY TO SECOND(9)", "INTERVAL '1' DAY"}, {"INTERVAL DAY(2) TO SECOND(6)", "INTERVAL '-1 02:03:04.5' DAY TO SECOND", "INTERVAL '1' DAY"},
		{"INTERVAL YEAR(4) TO MONTH", "INTERVAL '1000-3' YEAR(4) TO MONTH", "INTERVAL '1' YEAR"}, {"ROWID", "'AAAACPAABAAAAShAAA'", "'AAAACPAABAAAAShAAB'"}, {"UROWID", "'AAAACPAABAAAAShAAA'", "'AAAACPAABAAAAShAAB'"},
	} {
		name, null := c.typ+" "+c.value, "'old'"
		if strings.HasPrefix(c.value, "EMPTY") { // shown as NULL: the rows would be the same
			null = "'null'"
		}
		s.Exec(ctx, "DROP TABLE stuff PURGE", 0)
		run(t, s, "CREATE TABLE stuff (k "+c.typ+", v VARCHAR2(9))", "INSERT INTO stuff SELECT "+c.value+", 'old' FROM dual", "INSERT INTO stuff VALUES ("+c.other+", 'old')", "INSERT INTO stuff VALUES (NULL, "+null+")")
		ref := db.ObjRef{Schema: s.CurrentSchema(), Name: "STUFF", Kind: db.KindTable}
		res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref})
		if err != nil || len(res.Rows) != 3 {
			t.Errorf("%s: %+v %v", name, res, err)
			continue
		}
		shown := db.FormatValue(res.Rows[0][0])
		if len(shown) < 3000 {
			for op, want := range map[string]int{"=": 1, "<>": 1, "IN": 1, "NOT IN": 1} {
				v := shown
				if strings.HasSuffix(op, "IN") {
					v = db.ListItem(shown)
				}
				if res.Rows[0][0] == nil {
					continue
				}
				f := db.FilterSet{Filters: []db.Filter{{Column: "K", Op: op, Value: v, Enabled: true}}}
				got, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Filters: f})
				if err != nil || len(got.Rows) != want {
					t.Errorf("%s: filter %s %q: %+v %v", name, op, v, got, err)
				}
			}
		}
		key := []db.KeyVal{{Col: "K", Val: res.Rows[0][0]}, {Col: "V", Val: "old"}}
		st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: key, Set: []db.KeyVal{{Col: "V", Val: "new"}}}})
		if err == nil {
			err = s.Apply(ctx, st)
		}
		if err != nil {
			msg := err.Error()
			t.Errorf("%.60s: shown as %.60q: %s", name, shown, msg[max(0, len(msg)-300):])
			continue
		}
		key[1].Val = "new"
		if st, err = s.Plan([]db.Change{{Kind: db.Delete, ObjRef: ref, Key: key}}); err == nil {
			err = s.Apply(ctx, st)
		}
		if n := count(t, s, "stuff WHERE v IN ('old', 'null')"); err != nil || n != int64(2) || count(t, s, "stuff") != int64(2) {
			t.Errorf("%s: %v others left, %v", name, n, err)
		}
	}
}
