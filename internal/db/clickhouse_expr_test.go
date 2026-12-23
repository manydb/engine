package db

import "testing"

func TestClickHouseContainer(t *testing.T) {
	for _, c := range [][3]string{
		{"array(string)", `["a","b'c\\"]`, `['a', 'b''c\\']`}, {"map(string, array(uint64))", `{"b":[18446744073709551615],"a":[]}`, `map('a', [], 'b', [18446744073709551615])`},
		{"tuple(uint8, string)", `[1,"x"]`, `tuple(1, 'x')`}, {"array(nullable(bool))", `[true,null]`, `[TRUE, NULL]`},
		{"tuple(a uint8)", `{"a":1}`, ""}, {"array(tuple(uint8, string))", `[[1,"x"]]`, ""}, {"string", `["a"]`, ""}, {"array(string)", "not json", ""},
	} {
		if got, ok := ClickHouseContainer(c[0], c[1]); got != c[2] || ok != (c[2] != "") {
			t.Errorf("%s %s: %s %v", c[0], c[1], got, ok)
		}
	}
}
