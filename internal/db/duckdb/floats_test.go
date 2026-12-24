package duckdb

import (
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"strconv"
	"strings"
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
	want := []any{int64(1), 0.1, 0.10000000149011612, `[0.1,3.4e38,"NaN",null,1.0,16777216.0,1e-7]`, `{"x, \"y\"<":0.1,"d":0.10000000149011612,"i":1,"n":[{"f":[0.2,0.3]}]}`, `{"a \"<":0.1}`, `{"0.1":0.1}`, `{"num":0.7}`, `["FLOAT"]`}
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
	// what a cell shows and what the filter makes of the value on the server are the same text, whatever the number
	rnd, nums := rand.New(rand.NewPCG(991, 1)), []string{}
	for len(nums) < 600 {
		if f := math.Float32frombits(rnd.Uint32()); f == f && !math.IsInf(float64(f), 0) {
			nums = append(nums, strconv.FormatFloat(float64(f), 'e', -1, 32), fmt.Sprint(rnd.IntN(1<<24)), strconv.FormatFloat(math.Pow10(rnd.IntN(60)-30), 'e', -1, 32))
		}
	}
	do("CREATE TABLE many (l FLOAT[])")
	do("INSERT INTO many VALUES (['" + strings.Join(nums, "', '") + "']), ([1])")
	r, err = s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "many"}})
	if err != nil {
		t.Fatal(err)
	}
	q := db.RowQuery{ObjRef: db.ObjRef{Name: "many"}, Filters: db.FilterSet{Filters: []db.Filter{{Column: "l", Op: "Not contains", Value: fmt.Sprint(r.Rows[0][0]), Enabled: true}}}}
	if got, err := s.Rows(ctx, q); err != nil || len(got.Rows) != 1 || got.Rows[0][0] != "[1.0]" {
		t.Errorf("a list of many numbers: %v, %+v", err, got)
	}
}
