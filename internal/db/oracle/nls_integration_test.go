package oracle

import (
	"fmt"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// What the grid saves, finds, imports and exports is the same after any ALTER SESSION SET NLS_...
func TestIntegrationNLSSettings(t *testing.T) {
	for _, nls := range [][]string{nil, {"ALTER SESSION SET NLS_DATE_FORMAT = 'YYYY-DD-MM HH24:MI:SS'"}, {"ALTER SESSION SET NLS_DATE_FORMAT = 'DD-MON-RR'", "ALTER SESSION SET NLS_TIMESTAMP_FORMAT = 'DD-MON-RR HH.MI.SSXFF AM'", "ALTER SESSION SET NLS_TIMESTAMP_TZ_FORMAT = 'DD-MON-RR HH.MI.SSXFF AM TZR'"},
		{"ALTER SESSION SET NLS_DATE_FORMAT = 'MM/DD/YYYY'", "ALTER SESSION SET NLS_NUMERIC_CHARACTERS = ',.'"}, {"ALTER SESSION SET NLS_TERRITORY = 'GERMANY'", "ALTER SESSION SET NLS_LANGUAGE = 'GERMAN'"}} {
		s := open(t, func(c *config.Connection) { c.Bootstrap = nls })
		const cols = " (id NUMBER PRIMARY KEY, d DATE, n NUMBER(10,2), t TIMESTAMP(9), z TIMESTAMP(9) WITH TIME ZONE, l TIMESTAMP(6) WITH LOCAL TIME ZONE, b BINARY_DOUBLE, f BINARY_FLOAT, i INTERVAL DAY(2) TO SECOND(9))"
		run(t, s, "CREATE TABLE stuff"+cols, "CREATE TABLE things"+cols)
		ref := db.ObjRef{Schema: s.CurrentSchema(), Name: "STUFF", Kind: db.KindTable}
		apply := func(what string, c db.Change) {
			t.Helper()
			c.ObjRef = ref
			st, err := s.Plan([]db.Change{c})
			if err == nil {
				err = s.Apply(ctx, st)
			}
			if err != nil {
				t.Errorf("%v: %s: %v", nls, what, err)
			}
		}
		row := []db.KeyVal{{Col: "D", Val: "2024-03-04 05:06:07"}, {Col: "N", Val: "1.5"}, {Col: "T", Val: "2024-03-04 05:06:07.123456789"}, {Col: "Z", Val: "2024-03-04 05:06:07 -03:00"},
			{Col: "L", Val: "2024-03-04 05:06:07.5"}, {Col: "B", Val: "0.1"}, {Col: "F", Val: "0.1"}, {Col: "I", Val: "+01 02:03:04.123456789"}}
		apply("insert", db.Change{Kind: db.Insert, Set: append([]db.KeyVal{{Col: "ID", Val: "1"}}, row...)})
		apply("insert", db.Change{Kind: db.Insert, Set: []db.KeyVal{{Col: "ID", Val: "2"}}})
		apply("update", db.Change{Kind: db.Update, Key: []db.KeyVal{{Col: "ID", Val: int64(2)}}, Set: row})
		check := func(tbl string, want int64) {
			t.Helper()
			if n := count(t, s, tbl+` WHERE d = TO_DATE('20240304050607', 'YYYYMMDDHH24MISS') AND n = 3/2 AND t = TIMESTAMP '2024-03-04 05:06:07.123456789' AND z = TIMESTAMP '2024-03-04 05:06:07.0 -03:00'
				AND l = TIMESTAMP '2024-03-04 05:06:07.5' AND b = 0.1d AND f = 0.1f AND i = INTERVAL '1 02:03:04.123456789' DAY TO SECOND(9)`); n != want {
				res, _ := s.Exec(ctx, "SELECT * FROM "+tbl, 0)
				t.Errorf("%v: %s: %v rows are right: %+v", nls, tbl, n, res.Rows)
			}
		}
		check("stuff", 2)
		run(t, s, "CREATE TABLE copy1 (id NUMBER PRIMARY KEY, n NUMBER)")
		for i, n := range []string{"0.1", "-0.005", "123456789.012345", "999999999999.999", "1.5e3", "2.5E-7", "0.0", "1234567890123456789.123456789", "-.5"} {
			num := db.ObjRef{Schema: ref.Schema, Name: "COPY1", Kind: db.KindTable}
			st, err := s.Plan([]db.Change{{Kind: db.Insert, ObjRef: num, Set: []db.KeyVal{{Col: "ID", Val: int64(i)}, {Col: "N", Val: n}}}})
			if err == nil {
				err = s.Apply(ctx, st)
			}
			if got := count(t, s, fmt.Sprintf("copy1 WHERE id = %d AND n = %s", i, n)); err != nil || got != int64(1) {
				t.Errorf("%v: %s is stored as another number: %v", nls, n, err)
			}
		}
		res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Sort: []db.Sort{{Column: "ID"}}})
		if err != nil {
			t.Fatal(err)
		}
		for i, c := range res.Columns {
			shown := db.FormatValue(res.Rows[0][i])
			for op, val := range map[string]string{"=": shown, "IN": db.ListItem(shown), ">=": shown, "BETWEEN": shown + " AND " + shown, "Contains": shown[:min(4, len(shown))], "<>": shown} {
				if op == "Contains" && strings.HasPrefix(c.Type, "BINARY") { // Oracle writes .10000000000000001
					val = "1"
				}
				want := 2
				if op == "<>" {
					want = 0
				}
				if c.Name == "ID" {
					if want = 1; op == ">=" {
						want = 2
					}
				}
				got, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Filters: db.FilterSet{Filters: []db.Filter{{Column: c.Name, Op: op, Value: val, Enabled: true}}}})
				if err != nil || len(got.Rows) != want {
					t.Errorf("%v: %s %s %s: %+v %v", nls, c.Name, op, val, got, err)
				}
			}
		}
		if got, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Filters: db.FilterSet{Filters: []db.Filter{{Column: db.AnyColumn, Op: "Contains", Value: "2024-03-04 05", Enabled: true}}}}); err != nil || len(got.Rows) != 2 {
			t.Errorf("%v: any column: %+v %v", nls, got, err)
		}
		for _, f := range []string{"sql", "csv"} {
			run(t, s, "DELETE FROM things")
			copied(t, s, f)
			check("things", 2)
		}
		bulk, err := db.TypeValues("oracle", map[string]string{"D": "DATE"}, []db.KeyVal{{Col: "D", Val: "2025-01-02"}})
		if err != nil {
			t.Fatal(err)
		}
		st, err := db.BulkUpdate(dialect, ref, db.FilterSet{Filters: []db.Filter{{Column: "ID", Op: "=", Value: "2", Enabled: true}}}, bulk, nil)
		if err == nil {
			err = s.Apply(ctx, []db.Statement{st})
		}
		if n := count(t, s, "stuff WHERE d = DATE '2025-01-02'"); err != nil || n != int64(1) {
			t.Errorf("%v: bulk update: %v %v", nls, n, err)
		}
		run(t, s, "ALTER TABLE stuff DROP PRIMARY KEY")
		var key []db.KeyVal
		for i, c := range res.Columns {
			key = append(key, db.KeyVal{Col: c.Name, Val: res.Rows[0][i]})
		}
		s.Columns(ctx, ref)
		apply("delete by every value", db.Change{Kind: db.Delete, Key: key})
		if n := count(t, s, "stuff"); n != int64(1) {
			t.Errorf("%v: %v rows left", nls, n)
		}
	}
}
