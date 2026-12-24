package web

import (
	"bytes"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"manydb/internal/db"
)

// The browser shows a geometry as db.GeomText writes it: the text comes beside the cells, which keep the bytes (engine#949).
func TestResultHasTextsOfGeometries(t *testing.T) {
	pt := []byte("\x01\x01\x00\x00\x00\x00\x00\x00\x00\x00\x00\xf0\x3f\x00\x00\x00\x00\x00\x00\x00\x40")
	line := append([]byte("\x01\x02\x00\x00\x00\x10\x27\x00\x00"), bytes.Repeat([]byte("\x9a\x99\x99\x99\x99\x99\xb9\x3f"), 20000)...)
	const hex = "0101000020E6100000000000000000F03F0000000000000040"
	res := &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "id", Type: "INTEGER"}, {Name: "b", Type: "BLOB"}, {Name: "g", Type: "geometry"}, {Name: "t", Type: "text"}},
		Rows: [][]any{{int64(1), pt, hex, hex}, {int64(2), []byte("other"), nil, "x"}, {int64(3), line, nil, nil}}}
	out := toJSON(res, "", nil)
	if want := (map[int]string{1: "POINT(1 2)", 2: "SRID=4326;POINT(1 2)"}); !reflect.DeepEqual(out.Shown[0], want) {
		t.Errorf("row 0: %v", out.Shown[0])
	}
	if s := out.Shown[2][1]; len(out.Shown) != 2 || len(s) > 3000 || !strings.HasSuffix(s, "…") {
		t.Errorf("%d rows, the long one %.40q", len(out.Shown), s)
	}
	if _, err := db.EditedValue(out.Shown[2][1], line, "BLOB", "sqlite"); err == nil {
		t.Error("the start of a long geometry was taken for all of it")
	}
	if p := out.Shown.part(2, 100); len(p) != 1 || p[0][1] == "" {
		t.Errorf("part: %v", p)
	}
	var got struct {
		Cells [][]*string
		Shown map[string]map[string]string
	}
	var b bytes.Buffer
	stream := out
	stream.Cells, stream.rows = nil, res.Rows // a page of a table
	if err := encodeJSON(&b, stream); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b.Bytes(), &got); err != nil || got.Shown["0"]["1"] != "POINT(1 2)" || !strings.HasPrefix(*got.Cells[0][1], `\x0101`) {
		t.Errorf("%v %v", got.Shown["0"], err)
	}
}
