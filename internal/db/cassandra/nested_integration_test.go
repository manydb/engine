package cassandra

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"manydb/internal/db"
)

// Maps with keys that are no Go map keys, and a NULL in a tuple inside another value: read as toJson() writes them, and the
// same after they were written back.
func TestIntegrationNestedMapKeysAndTupleNulls(t *testing.T) {
	s := open(t)
	cols := map[string]string{ // type -> value
		"map<inet, text>": `{'1.2.3.4': 'x', '10.0.0.1': 'y'}`, "map<blob, text>": `{0xcafe: 'x', 0x: 'y'}`, "map<frozen<list<int>>, text>": `{[1, 2]: 'x'}`,
		"map<frozen<set<text>>, text>": `{{'a"b', 'c'}: 'x'}`, "map<frozen<tuple<bigint, text>>, text>": `{(9007199254740993, null): 'x'}`,
		"map<frozen<qa_case>, text>": `{{street: 's', "Zip Code": null}: 'x'}`, "map<text, frozen<map<inet, text>>>": `{'a': {'1.2.3.4': 'x'}}`,
		"map<frozen<map<blob, int>>, int>": `{{0x01: 1}: 2}`, "list<frozen<tuple<int, text>>>": `[(2, null), (null, 'x')]`,
		"frozen<tuple<int, frozen<tuple<int, text>>>>": `(1, (null, 'x'))`, "map<uuid, text>": `{123e4567-e89b-12d3-a456-426614174000: 'x'}`,
		"vector<frozen<tuple<int, text>>, 2>": `[(1, null), (2, 'b')]`,
	}
	def, ins, vals, sel := "k int PRIMARY KEY", "k", "1", "k"
	for typ, v := range cols {
		c := fmt.Sprintf("c%d", strings.Count(def, ", c"))
		def, ins, vals, sel = def+", "+c+" "+typ, ins+", "+c, vals+", "+v, sel+", toJson("+c+") AS "+c
	}
	qaTables(t, s, []string{"qa_nested"}, `CREATE TYPE qa_case (street text, "Zip Code" int)`, "CREATE TABLE qa_nested ("+def+")", "INSERT INTO qa_nested ("+ins+") VALUES ("+vals+")", "INSERT INTO qa_nested (k) VALUES (2)")
	server := func() map[string]any {
		r := exec(t, s, "SELECT "+sel+" FROM qa_nested WHERE k = 1")
		out := map[string]any{}
		for i, c := range r.Columns {
			out[c.Name] = r.Rows[0][i]
		}
		return out
	}
	same := func(a, b any) bool { // the server writes a space after a comma, and the fields of a user type in their own order
		var x, y any
		json.Unmarshal([]byte(strings.ReplaceAll(fmt.Sprint(a), " ", "")), &x)
		json.Unmarshal([]byte(strings.ReplaceAll(fmt.Sprint(b), " ", "")), &y)
		return x != nil && reflect.DeepEqual(x, y)
	}
	before := server()
	r, err := s.Rows(context.Background(), db.RowQuery{ObjRef: ref("qa_nested")})
	if err != nil || len(r.Rows) != 2 {
		t.Fatalf("%v %v", r, err)
	}
	var set []db.KeyVal
	for _, row := range r.Rows {
		for i, c := range r.Columns[1:] {
			v := row[i+1]
			if row[0] == int64(2) {
				if v != nil {
					t.Errorf("%s: NULL reads as %v", c.Type, v)
				}
				continue
			}
			set = append(set, db.KeyVal{Col: c.Name, Val: v})
			if !strings.Contains(c.Type, "qa_case") && !same(v, before[c.Name]) {
				t.Errorf("%s: %v, the server has %v", c.Type, v, before[c.Name])
			}
		}
	}
	if err := save(t, s, db.Change{Kind: db.Update, ObjRef: ref("qa_nested"), Key: []db.KeyVal{{Col: "k", Val: int64(1)}}, Set: set}); err != nil {
		t.Fatal(err)
	}
	for i, v := range server() {
		if v != before[i] {
			t.Errorf("written back: %v, was %v", v, before[i])
		}
	}
	n := 0
	if err := s.StreamRows(context.Background(), db.RowQuery{ObjRef: ref("qa_nested")}, func(p *db.Result) error { n += len(p.Rows); return nil }); err != nil || n != 2 {
		t.Errorf("stream: %d rows, %v", n, err)
	}
}

func TestIntegrationNestedMapAsKey(t *testing.T) {
	s := open(t)
	qaTables(t, s, []string{"qa_nestedkey"}, "CREATE TABLE qa_nestedkey (k frozen<map<inet, text>>, c frozen<map<frozen<tuple<bigint, text>>, int>>, v text, PRIMARY KEY (k, c))",
		`INSERT INTO qa_nestedkey (k, c, v) VALUES ({'1.2.3.4': 'x'}, {(9007199254740993, null): 1}, 'old')`)
	row := exec(t, s, "SELECT * FROM qa_nestedkey").Rows[0]
	if err := save(t, s, db.Change{Kind: db.Update, ObjRef: ref("qa_nestedkey"), Key: []db.KeyVal{{Col: "k", Val: row[0]}, {Col: "c", Val: row[1]}}, Set: []db.KeyVal{{Col: "v", Val: "new"}}}); err != nil {
		t.Fatal(err)
	}
	if rows := exec(t, s, "SELECT * FROM qa_nestedkey").Rows; len(rows) != 1 || rows[0][2] != "new" {
		t.Errorf("%v", rows)
	}
}
