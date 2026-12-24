package export

import (
	"strings"
	"testing"

	"manydb/internal/db"
)

func TestBigQueryNested(t *testing.T) {
	res := &db.Result{Columns: []db.ResultColumn{{Name: "id", Type: "INT64"}, {Name: "a", Type: "ARRAY<INT64>"}, {Name: "s", Type: "STRUCT<x INT64, Y STRING>"}, {Name: "j", Type: "JSON"}, {Name: "m", Type: "NUMERIC"}},
		Rows: [][]any{{int64(1), "[1,2]", `{"x":5,"Y":"it's"}`, `{"q":[1]}`, "1.50"}, {int64(2), "[]", nil, nil, nil}}}
	for format, want := range map[Format]string{
		"json": "[\n  {\"id\": 1, \"a\": [1,2], \"s\": {\"x\":5,\"Y\":\"it's\"}, \"j\": {\"q\":[1]}, \"m\": \"1.50\"},\n  {\"id\": 2, \"a\": [], \"s\": null, \"j\": null, \"m\": null}\n]\n",
		"sql": "INSERT INTO `t` (`id`, `a`, `s`, `j`, `m`) VALUES (1, ARRAY<INT64>[1, 2], STRUCT<`x` INT64, `y` STRING>(5, 'it\\'s'), JSON '{\"q\":[1]}', NUMERIC '1.50');\n" +
			"INSERT INTO `t` (`id`, `a`, `s`, `j`, `m`) VALUES (2, ARRAY<INT64>[], NULL, NULL, NULL);\n",
	} {
		var b strings.Builder
		if err := Write(&b, res, Options{Format: format, Dialect: "bigquery", Table: "t"}); err != nil || b.String() != want {
			t.Errorf("%s: %v\n%s\nwant\n%s", format, err, b.String(), want)
		}
	}
}
