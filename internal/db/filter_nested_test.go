package db

import (
	"fmt"
	"strings"
	"testing"
)

// Cells show arrays, maps, structs and the like as JSON, and a filter compares with that (#693). What the servers make of these
// conditions is in internal/tools (TestFilterByShownValue).
func TestNestedFilters(t *testing.T) {
	cols := func(typ string) []Column { return []Column{{Name: "c", Type: typ}} }
	duck, _ := DialectFor("duckdb")
	xs := "concat('[', arrayStringConcat(arrayMap(x1 -> if(isValidUTF8(toString(x1)), replaceAll(toJSONString(toString(x1)), '\\\\/', '/'), concat('\"\\\\u005c\\\\u0078', lower(hex(toString(x1))), '\"')), `c`), ','), ']')"
	for _, c := range []struct {
		d             Dialect
		cols          []Column
		op, val, want string
	}{
		{ClickHouse, cols("Array(String)"), "=", ` [ "a","b" ]`, xs + ` = ? [["a","b"]]`},
		{ClickHouse, cols("Array(String)"), "NOT IN", `'["a","b"]', ['c']`, "(" + xs + " <> ? AND `c` <> ?) [[\"a\",\"b\"] ['c']]"},
		{ClickHouse, cols("Array(String)"), "Contains", `["a"]`, xs + ` LIKE ? [%["a"]%]`},
		{ClickHouse, cols("Array(String)"), ">", `["it's"]`, "`c` > ['it''s'] []"},
		{ClickHouse, cols("Map(String, Int32)"), "<", `{}`, "c: values of type Map(String, Int32) have no order"},
		{ClickHouse, cols("Array(Variant(Int8, String))"), "Contains", "a", "c: the text of a column of type Array(Variant(Int8, String)) cannot be searched"},
		{ClickHouse, []Column{{Name: "c", Type: "Tuple(`a b` Int8)", ServerText: true}}, "=", "(1)", "toString(`c`) = ? [(1)]"},
		{ClickHouse, []Column{{Name: "c", Type: "Nested(a Tuple(Int8))", ServerText: true}}, "Contains", "(1)", "toString(`c`) LIKE ? [%(1)%]"},
		{ClickHouse, cols("Nullable(Decimal(9, 2))"), "Contains", "1.50", "toDecimalString(`c`, 2) LIKE ? [%1.50%]"},
		{ClickHouse, cols("String"), "=", `["a"]`, "`c` = ? [[\"a\"]]"},
		{duck, cols("MAP(VARCHAR, INTEGER)"), "=", `{"a":1}`, `"c" = CAST(CAST($1 AS JSON) AS MAP(VARCHAR, INTEGER)) [{"a":1}]`},
		{duck, cols("VARCHAR[]"), "=", `[a]`, `"c" = $1 [[a]]`},
		{duck, cols("BIT[]"), "=", `["101"]`, `CAST(to_json("c") AS VARCHAR) = $1 [["101"]]`},
		{duck, cols("INTEGER[2]"), "Not contains", `[1,2]`, `CAST(to_json("c") AS VARCHAR) NOT ILIKE $1 ESCAPE '\' [%[1,2]%]`},
		{PG, []Column{{Name: "c", Type: "app.pt", Composite: true}}, "=", "(1,a)", `CAST("c" AS TEXT) = $1 [(1,a)]`},
		{PG, cols("xml"), "IN", "<a/>, <b/>", `CAST("c" AS TEXT) IN ($1, $2) [<a/> <b/>]`},
		{PG, cols("point"), ">=", "(0,0)", "c: values of type point have no order"},
		{PG, cols("box"), "<", "(1,1),(0,0)", `"c" < $1 [(1,1),(0,0)]`},
		{PG, cols("xid"), "=", "5", `"c" = $1 [5]`},
		{MySQL, cols("bit(10)"), "Contains", "68", "CAST(`c` + 0 AS CHAR) LIKE ? [%68%]"},
	} {
		w, args, err := FilterSet{Filters: []Filter{{Column: "c", Op: c.op, Value: c.val, Enabled: true}}}.Where(c.d.WithColumns(c.cols), nil, 1)
		got := fmt.Sprint(w, " ", args)
		if err != nil {
			got = err.Error()
		}
		if got != c.want && !(err != nil && strings.HasPrefix(got, c.want)) {
			t.Errorf("%s %s %s %s:\n got %s\nwant %s", c.d.Name, c.cols[0].Type, c.op, c.val, got, c.want)
		}
	}
}

func TestClickHouseTypeParts(t *testing.T) {
	for typ, want := range map[string]string{
		"Map(String, Array(Decimal(9, 2)))":     "Map [String Array(Decimal(9, 2))]",
		"Array(Enum8('x,)' = 1, '\\'(' = 2))":   "Array [Enum8('x,)' = 1, '\\'(' = 2)]",
		"Tuple(`a, (b` Int8, c Nullable(Int8))": "Tuple [`a, (b` Int8 c Nullable(Int8)]",
		"String":                                "String []",
	} {
		if name, args := chType(typ); fmt.Sprint(name, " ", args) != want {
			t.Errorf("%s: %s %q", typ, name, args)
		}
	}
	for f, want := range map[string]string{"`a, \\`b` Int8": "a, `b|Int8|true", "c Nullable(Int8)": "c|Nullable(Int8)|true", "Decimal(9, 2)": "|Decimal(9, 2)|false", "Int8": "|Int8|false"} {
		if n, typ, named := chField(f); fmt.Sprintf("%s|%s|%v", n, typ, named) != want {
			t.Errorf("%s: %q %q %v", f, n, typ, named)
		}
	}
}
