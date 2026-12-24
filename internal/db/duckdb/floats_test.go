package duckdb

import (
	"fmt"
	"reflect"
	"testing"

	"manydb/internal/db"
)

// A FLOAT is shown with the digits that name it, also inside another value, and still finds its row.
func TestFloats(t *testing.T) {
	s := open(t, false)
	do := func(q string) *db.Result {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}
	do(`CREATE TABLE fl (id INTEGER PRIMARY KEY, a FLOAT, d DOUBLE, l FLOAT[], s STRUCT("x, ""y""<" FLOAT, d DOUBLE, i INTEGER, n STRUCT(f FLOAT[2])[]), m MAP(VARCHAR, FLOAT), mk MAP(FLOAT, DOUBLE), u UNION(num FLOAT, str VARCHAR), e ENUM('FLOAT', 'b')[])`)
	do(`INSERT INTO fl VALUES (1, 0.1, 0.1::FLOAT, [0.1, 3.4e38, 'nan', NULL, 1, 16777216, 1e-7], {'x, "y"<': 0.1, d: 0.1::FLOAT, i: 1, n: [{f: [0.2, 0.3]}]}, MAP{'a "<': 0.1::FLOAT}, MAP{0.1::FLOAT: 0.1}, 0.7::FLOAT, ['FLOAT']), (2, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL)`)
	want := []any{int64(1), 0.1, 0.10000000149011612, `[0.1,3.4e+38,"NaN",null,1.0,16777216.0,1e-7]`, `{"x, \"y\"<":0.1,"d":0.10000000149011612,"i":1,"n":[{"f":[0.2,0.3]}]}`, `{"a \"<":0.1}`, `{"0.1":0.1}`, `{"num":0.7}`, `["FLOAT"]`}
	r, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "fl"}})
	if err != nil || len(r.Rows) != 2 {
		t.Fatalf("%+v %v", r, err)
	}
	for name, got := range map[string][]any{"table": r.Rows[0], "editor": do("SELECT * FROM fl").Rows[0]} {
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s\n got %#v\nwant %#v", name, got, want)
		}
	}
	if !reflect.DeepEqual(r.Rows[1][1:], make([]any, 8)) {
		t.Errorf("%#v", r.Rows[1])
	}
	for i, c := range r.Columns[1:6] { // the shown values find the row
		q := db.RowQuery{ObjRef: db.ObjRef{Name: "fl"}, Filters: db.FilterSet{Filters: []db.Filter{{Column: c.Name, Op: "=", Value: fmt.Sprint(want[i+1]), Enabled: true}}}}
		if got, err := s.Rows(ctx, q); err != nil || len(got.Rows) != 1 {
			t.Errorf("filter %s: %v %+v", c.Name, err, got)
		}
	}
}
