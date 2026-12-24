package db

import (
	"math"
	"strings"
	"testing"
)

func TestBigQueryLiteral(t *testing.T) {
	const rec = "ARRAY<STRUCT<k STRING, v ARRAY<INT64>, d DATE, my col JSON>>"
	const full = "ARRAY<STRUCT<`k` STRING, `v` ARRAY<INT64>, `d` DATE, `my col` JSON>>"
	const one = "STRUCT<`k` STRING, `v` ARRAY<INT64>, `d` DATE, `my col` JSON>"
	for _, c := range []struct {
		typ  string
		v    any
		want string // "" = the plain literal does
	}{
		{"ARRAY<INT64>", `[1,9007199254740993]`, "ARRAY<INT64>[1, 9007199254740993]"},
		{"ARRAY<INT64>", `[]`, "ARRAY<INT64>[]"},
		{"array<float64>", `[1,2.5,"NaN","-Infinity"]`, "ARRAY<FLOAT64>[1, 2.5, CAST('NaN' AS FLOAT64), CAST('-Inf' AS FLOAT64)]"},
		{"ARRAY<BYTES>", `["AP8="]`, "ARRAY<BYTES>[FROM_BASE64('AP8=')]"},
		{rec, `[{"K":"it's","v":[7],"d":"2024-01-02","my col":{"b":1,"a":null}}]`, full + "[" + one + `('it\'s', ARRAY<INT64>[7], DATE '2024-01-02', JSON '{"b":1,"a":null}')]`},
		{rec, `[{"k":null}]`, full + "[" + one + "(CAST(NULL AS STRING), CAST(NULL AS ARRAY<INT64>), CAST(NULL AS DATE), CAST(NULL AS JSON))]"},
		{"STRUCT<a STRUCT<b BOOL, n NUMERIC>, t TIMESTAMP>", `{"a":{"b":true,"n":"1.50"},"t":"2024-01-02T03:04:05Z"}`, "STRUCT<`a` STRUCT<`b` BOOL, `n` NUMERIC>, `t` TIMESTAMP>(STRUCT<`b` BOOL, `n` NUMERIC>(TRUE, NUMERIC '1.50'), TIMESTAMP '2024-01-02T03:04:05Z')"},
		{"json", `{"a":"x\ny"}`, `JSON '{"a":"x\\ny"}'`},
		{"numeric", "1.50", "NUMERIC '1.50'"},
		{"FLOAT64", math.NaN(), "CAST('NaN' AS FLOAT64)"},
		{"FLOAT64", 1.5, ""}, {"STRING", "[1]", ""}, {"DATE", "2024-01-02", ""}, {"ARRAY<INT64>", nil, ""}, {"ARRAY<INT64>", Null, ""},
	} {
		got, ok, err := BigQueryLiteral(c.typ, c.v)
		if err != nil || got != c.want || ok != (c.want != "") {
			t.Errorf("%s %v:\ngot  %s (%v %v)\nwant %s", c.typ, c.v, got, ok, err, c.want)
		}
	}
	for _, c := range [][3]string{
		{"ARRAY<INT64>", `[1); DROP TABLE t; --`, "JSON text"},
		{"ARRAY<INT64>", `[1.5]`, "not INT64"},
		{"ARRAY<INT64>", `{"a":1}`, "is not ARRAY<INT64>"},
		{"STRUCT<x INT64>", `{"x":1,"y":2}`, `no field "y"`},
		{"STRUCT<x STRING>", `{"x":5}`, "x: 5 is not STRING"},
		{"STRUCT<x BOOL>", `{"x":"1"}`, "is not BOOL"},
	} {
		if got, ok, err := BigQueryLiteral(c[0], c[1]); ok || err == nil || !strings.Contains(err.Error(), c[2]) {
			t.Errorf("%s %s: %q %v", c[0], c[1], got, err)
		}
	}
}
