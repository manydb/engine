package clickhouse

import (
	"context"
	"testing"

	"manydb/internal/db"
)

// #777: whatever a column holds, its table opens and shows what is there, the value finds its row, and a row with it can be
// edited, the value itself too. The client fails on some of these, and takes others for something else without a word.
func TestNestedColumns(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	for _, c := range []struct{ typ, val, want string }{
		{"Array(Tuple(Int32, Tuple(String, Nullable(String))))", "[(1, ('a', NULL))]", "[(1,('a',NULL))]"},
		{"Tuple(Int32, Tuple(String, Int8))", "(1, ('it\\'s', 2))", `(1,('it\'s',2))`},
		{"Tuple(a Int32, b Tuple(Int8, Int8))", "(1, (2, 3))", "(1,(2,3))"},
		{"Tuple(a Int32, b Tuple(c Int8, d Int8))", "(1, (2, 3))", `{"a":1,"b":{"c":2,"d":3}}`},
		{"Tuple(Int32, Array(Tuple(Int8, String)))", "(1, [(2, 'x'), (3, 'y')])", "(1,[(2,'x'),(3,'y')])"},
		{"Tuple(a Int32, b Array(Array(Tuple(c Int8))))", "(1, [[tuple(2)], [tuple(3), tuple(4)]])", "(1,[[(2)],[(3),(4)]])"},
		{"Tuple(a LowCardinality(Nullable(String)), b Int8)", "(NULL, 1)", "(NULL,1)"},
		{"Tuple(a Int256, b Nullable(Int256))", "(5, NULL)", `{"a":5,"b":null}`},
		{"Tuple(Int256, Int8)", "(5, 1)", "(5,1)"},
		{"Tuple(a Nullable(DateTime), b Int8)", "('2024-05-06 07:08:09', 1)", `{"a":"2024-05-06 07:08:09","b":1}`},
		{"Array(Nullable(Date))", "['2024-05-06', NULL]", `["2024-05-06",null]`},
		{"Map(String, Tuple(Int8, Tuple(Int8, String)))", "map('a', (1, (2, 'x')))", "{'a':(1,(2,'x'))}"},
		{"Map(String, Tuple(a Int8, b Nullable(Int8)))", "map('a', (1, NULL))", `{"a":{"a":1,"b":null}}`},
		{"Tuple(Int8, Array(Nullable(Int8)))", "(1, [2, NULL])", "[1,[2,null]]"},
		{"Map(String, Tuple(Int8, String))", "map('a', (1, 'x'))", `{"a":[1,"x"]}`},
		{"Map(String, Int256)", "map('a', 5)", "{'a':5}"}, // the client panicked
		{"Map(String, Nullable(Int256))", "map('a', NULL)", `{"a":null}`},
	} {
		n := tmpTable(t, s, "id UInt32, c "+c.typ+", s String")
		if _, err := s.Exec(ctx, "INSERT INTO "+n+" SELECT 1, "+c.val+", 'old'", 0); err != nil {
			t.Fatalf("%s: %v", c.typ, err)
		}
		ref := db.ObjRef{Name: n, Kind: db.KindTable}
		res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 5})
		if err != nil || res.Rows[0][1] != c.want {
			t.Errorf("%s: %+v %v, want %s", c.typ, res, err, c.want)
			continue
		}
		for _, op := range []string{"=", "Contains"} {
			res, err = s.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 5, Filters: db.FilterSet{Filters: []db.Filter{{Column: "c", Op: op, Value: c.want, Enabled: true}}}})
			if err != nil || len(res.Rows) != 1 {
				t.Errorf("%s %s: %+v %v", c.typ, op, res, err)
			}
		}
		if err := editFirst(t, s, n, db.KeyVal{Col: "s", Val: "new"}); err != nil {
			t.Errorf("%s: %v", c.typ, err)
		}
		if c.want[0] == '{' { // the server reads no text as a map, or as a tuple with names
			continue
		}
		if err := editFirst(t, s, n, db.KeyVal{Col: "c", Val: c.want}); err != nil {
			t.Errorf("%s: its own text is refused: %v", c.typ, err)
		}
		if res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 5}); err != nil || res.Rows[0][1] != c.want || res.Rows[0][2] != "new" {
			t.Errorf("%s after the edits: %+v %v", c.typ, res, err)
		}
	}
}

// A row with a Dynamic, a Variant or a JSON is found by what it shows, and by nothing else: = takes every JSON for the same.
func TestDynamicColumns(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	const allow = " SETTINGS allow_experimental_json_type = 1, allow_experimental_dynamic_type = 1, allow_experimental_variant_type = 1"
	n := tmpName()
	if _, err := s.Exec(ctx, "CREATE TABLE "+n+" (id UInt32, d Dynamic, v Variant(String, Tuple(Int8, Tuple(Int8))), j JSON, s String) ENGINE = MergeTree ORDER BY id"+allow, 0); err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { s.Exec(ctx, "DROP TABLE "+n, 0) })
	for _, vals := range []string{`tuple(1, tuple(2)), 'it''s', '{"a":1,"b":{"c":"x/y"}}'`, `NULL, NULL, '{"a":2}'`, `NULL, NULL, '{"a":3}'`} {
		if _, err := s.Exec(ctx, "INSERT INTO "+n+allow+" SELECT 1, "+vals+", 'old'", 0); err != nil {
			t.Fatal(err)
		}
	}
	ref := db.ObjRef{Name: n, Kind: db.KindTable}
	res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 5})
	if err != nil || len(res.Rows) != 3 {
		t.Fatalf("%+v %v", res, err)
	}
	for _, r := range res.Rows {
		if r[3] == `{"a":1,"b":{"c":"x/y"}}` && (r[1] != "(1,(2))" || r[2] != "it's") || r[3] == `{"a":2}` && (r[1] != nil || r[2] != nil) {
			t.Errorf("%v", r)
		}
		var key []db.KeyVal
		for i, c := range res.Columns {
			key = append(key, db.KeyVal{Col: c.Name, Val: r[i]})
		}
		st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: key, Set: []db.KeyVal{{Col: "s", Val: r[3]}}}})
		if err == nil {
			err = s.Apply(ctx, st)
		}
		if err != nil {
			t.Errorf("%v", err)
		}
	}
	res, err = s.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range res.Rows {
		if r[4] != r[3] {
			t.Errorf("the edit of another row came here: %v", r)
		}
	}
}
