package web

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"manydb/internal/db"
)

// #731: a page sends the start of a large binary value when it is asked to, and the start is never written in place of the value.
func TestLargeBinaryCellsAreCutWhenAsked(t *testing.T) {
	e := newEnv(t, "")
	id, sp := e.open(), ""
	sp = "/api/sessions/" + id
	photo := bytes.Repeat([]byte{0xab, 0xcd}, 50_000)
	e.fake.photo = photo
	page := func(table string, cut bool) map[string]any {
		return e.ok("POST", sp+"/rows", map[string]any{"ref": map[string]any{"name": table, "kind": "table"}, "cutCells": cut})
	}
	cell := func(m map[string]any) string { return m["cells"].([]any)[2].([]any)[1].(string) }
	whole := db.FormatValue(photo)
	if r := page("t1", false); cell(r) != whole || r["cutId"] != nil {
		t.Errorf("a client that does not ask got %d characters, cutId %v", len(cell(r)), r["cutId"])
	}
	r := page("t1", true)
	cut := cell(r)
	if !isCut(cut) || !strings.HasPrefix(whole, cut[:2+2*cutBytes]) || !strings.HasSuffix(cut, "… (100000 bytes)") || r["cutId"] != r["resultId"] || r["resultId"] == nil {
		t.Fatalf("cut to %.40q…, %v %v", cut, r["cutId"], r["resultId"])
	}
	if c := r["cells"].([]any)[0].([]any)[1]; c != "ann" {
		t.Errorf("a small value: %v", c)
	}
	got := e.ok("POST", fmt.Sprintf("%s/results/%s/cells", sp, r["cutId"]), map[string]any{"cells": [][]int{{2, 1}, {0, 1}, {1, 1}}})["cells"].([]any)
	if len(got) != 3 || got[0].([]any)[0] != whole || got[1].([]any)[0] != "ann" || got[2].([]any)[0] != nil {
		t.Errorf("the whole values: %.200v", got)
	}
	for _, at := range [][]int{{3, 0}, {0, 2}, {-1, 0}, {0, -1}} {
		if code, _ := e.call("POST", fmt.Sprintf("%s/results/%s/cells", sp, r["cutId"]), map[string]any{"cells": [][]int{at}}, "tok"); code != 400 {
			t.Errorf("cell %v: %d", at, code)
		}
	}
	plan := func(body map[string]any) (int, map[string]any) {
		body["resultId"] = r["resultId"]
		return e.call("POST", sp+"/plan", body, "tok")
	}
	set := map[string]any{"name": cut}
	for name, body := range map[string]map[string]any{
		"the same row":        {"updates": []any{map[string]any{"row": 2, "set": set}}},
		"another row":         {"updates": []any{map[string]any{"row": 0, "set": set}}},
		"a new row":           {"inserts": []any{set}},
		"a copy of another":   {"inserts": []any{set}, "from": []int{0}},
		"a copy of no row":    {"inserts": []any{set}, "from": []int{-1}},
		"another large value": {"inserts": []any{map[string]any{"name": strings.Replace(cut, "abcd", "abce", 1)}}, "from": []int{2}},
	} {
		if code, m := plan(body); code != 400 || !strings.Contains(fmt.Sprint(m["error"]), "only the start") {
			t.Errorf("%s: %d %.200v", name, code, m)
		}
	}
	if code, m := plan(map[string]any{"inserts": []any{set}, "from": []int{2}}); code != 200 || !reflect.DeepEqual(e.fake.changes[0].Set[0].Val, photo) {
		t.Errorf("a copy of the row itself is written whole: %d %v", code, m)
	}
}

func TestCutCells(t *testing.T) {
	large, line := bytes.Repeat([]byte{7}, largeCell+1), []byte{1, 2, 0, 0, 0}
	line = binary.LittleEndian.AppendUint32(line, 1000)
	line = append(line, make([]byte, 16_000)...)
	rows := [][]any{{large, large[:largeCell], "x"}, {nil, line, strings.Repeat("y", 100_000)}, {large, large, nil}}
	out, cut := cutCells(rows, []bool{true, false, false})
	if !cut || !reflect.DeepEqual(out[0], rows[0]) || !reflect.DeepEqual(out[1], rows[1]) || out[2][1] != cutText(large) || !reflect.DeepEqual(out[2][0], large) {
		t.Error("a key, a small value, a geometry or a text was cut, or a large value was not")
	}
	if !reflect.DeepEqual(rows[2][1], large) {
		t.Error("the kept rows were changed")
	}
	if out, cut := cutCells(rows[:2], []bool{true}); cut || &out[0] != &rows[0] {
		t.Error("nothing to cut")
	}
}

// A page that cannot be edited is kept for its large values only.
func TestCutCellsOfAReadOnlyPage(t *testing.T) {
	if _, err := buildChanges(&cached{res: &db.Result{Columns: []db.ResultColumn{{Name: "a"}}}}, editReq{Inserts: []map[string]Val{{"a": {"1"}}}}); err == nil {
		t.Error("a result kept for its values can be edited")
	}
	e := newEnv(t, "")
	id := e.open()
	e.fake.photo = bytes.Repeat([]byte{1}, 20_000)
	r := e.ok("POST", "/api/sessions/"+id+"/rows", map[string]any{"ref": map[string]any{"name": "t1", "kind": "view"}, "cutCells": true})
	if r["resultId"] != nil || r["cutId"] == nil || r["editable"] == true {
		t.Fatalf("result %v, cut %v, editable %v", r["resultId"], r["cutId"], r["editable"])
	}
	got := e.ok("POST", fmt.Sprintf("/api/sessions/%s/results/%s/cells", id, r["cutId"]), map[string]any{"cells": [][]int{{2, 1}}})["cells"].([]any)
	if got[0].([]any)[0] != db.FormatValue(e.fake.photo) {
		t.Errorf("%.100v", got)
	}
}
