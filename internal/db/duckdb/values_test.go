package duckdb

import (
	"bytes"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/export"
)

const oddTable = `(id INTEGER PRIMARY KEY, bl BLOB, tags VARCHAR[], j JSON, st STRUCT("K v" VARCHAR, n DECIMAL(20,4), d DATE, b BLOB), m MAP(VARCHAR, INTEGER),
	mi MAP(INTEGER, VARCHAR), u UNION(num INTEGER, str VARCHAR), arr INTEGER[3], dbl DOUBLE[], hu HUGEINT[], nn STRUCT(a STRUCT(b VARCHAR[])[]), bi BIT[], tz TIMESTAMPTZ[], e ENUM('A', 'b')[])`

const oddRows = `(1, '\xE9cafe'::BLOB, ['a
b', 'c\n', 'q"''\t'], '"5"', {'K v': 'x
y', 'n': 1.5, 'd': '2020-01-02', 'b': '\xE9a\x5C'::BLOB}, MAP{'k': 1, 'a
b': 2}, MAP{1: 'x', 2: 'y'}, union_value(str := 'z'), [1, 2, 3], [1.5, 'nan'::DOUBLE, 'inf'::DOUBLE, NULL], [170141183460469231731687303715884105727], {'a': [{'b': ['p
q']}]}, ['0101'::BIT], ['2020-01-02 03:04:05+00'], ['A', 'b']),
	(2, '\x89PNG'::BLOB, ['x'], 'null', NULL, NULL, NULL, union_value(num := 3), NULL, NULL, NULL, NULL, NULL, NULL, NULL),
	(3, '\x5CxE9 "\x27'::BLOB, [], '"it''s"', NULL, MAP{}, NULL, NULL, NULL, [], NULL, NULL, NULL, NULL, NULL),
	(4, ''::BLOB, NULL, '{"a" : 1.10, "n": 12345678901234567890123}', NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL),
	(5, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL)`

func openOdd(t *testing.T) (db.Session, func(string) *db.Result) {
	s := open(t, false)
	do := func(q string) *db.Result {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatalf("%.80s: %v", q, err)
		}
		return r
	}
	do("CREATE TABLE odd " + oddTable)
	do("INSERT INTO odd VALUES " + oddRows)
	return s, do
}

// same says how many rows the two tables do not share.
const same = `SELECT count(*) AS n FROM ((FROM odd EXCEPT FROM %[1]s) UNION ALL (FROM %[1]s EXCEPT FROM odd))`

func TestValuesOfOddTypes(t *testing.T) {
	s, do := openOdd(t)
	r, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "odd"}})
	if err != nil || len(r.Rows) != 5 {
		t.Fatalf("%+v %v", r, err)
	}
	if r.Columns[1].Type != "BLOB" || r.Columns[3].Type != "JSON" {
		t.Errorf("types %+v", r.Columns)
	}
	for i, want := range [][2]any{{[]byte("\xe9cafe"), `"5"`}, {[]byte("\x89PNG"), "null"}, {[]byte("\\xE9 \"'"), `"it's"`}, {[]byte{}, `{"a" : 1.10, "n": 12345678901234567890123}`}, {nil, nil}} {
		if got := [2]any{r.Rows[i][1], r.Rows[i][3]}; !reflect.DeepEqual(got, want) {
			t.Errorf("row %d: %#v, want %#v", i+1, got, want)
		}
	}
	if r := do(`SELECT bl, j, ['1'::JSON, NULL] AS l FROM odd WHERE id = 1`); !reflect.DeepEqual(r.Rows, [][]any{{[]byte("\xe9cafe"), `"5"`, "[1,null]"}}) {
		t.Errorf("in the editor %#v", r.Rows)
	}
	for _, f := range []db.Filter{{Column: "bl", Op: "=", Value: `\xe963616665`}, {Column: "bl", Op: "IN", Value: `x, \xe963616665`}, {Column: "j", Op: "=", Value: `"5"`}} {
		f.Enabled = true
		if r, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "odd"}, Filters: db.FilterSet{Filters: []db.Filter{f}}}); err != nil || len(r.Rows) != 1 || r.Rows[0][0] != int64(1) {
			t.Errorf("filter %+v: %+v %v", f, r, err)
		}
	}
}

// Saving every cell with the text it shows changes nothing.
func TestSaveOddTypes(t *testing.T) {
	s, do := openOdd(t)
	do("CREATE TABLE twin AS SELECT * FROM odd")
	ref := db.ObjRef{Name: "twin"}
	r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Sort: []db.Sort{{Column: "id"}}})
	if err != nil {
		t.Fatal(err)
	}
	save := func(id, col, val any) error {
		st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: id}}, Set: []db.KeyVal{{Col: col.(string), Val: val}}}})
		if err != nil {
			return err
		}
		return s.Apply(ctx, st)
	}
	for _, row := range r.Rows {
		for i, c := range r.Columns {
			if i == 0 || row[i] == nil {
				continue
			}
			val, err := db.EditedValue(db.FormatValue(row[i]), row[i], c.Type, "duckdb")
			if err == nil {
				err = save(row[0], c.Name, val)
			}
			if err != nil {
				t.Errorf("row %v, %s: %v", row[0], c.Name, err)
			}
		}
	}
	if r := do(fmt.Sprintf(same, "twin")); r.Rows[0][0] != int64(0) {
		t.Errorf("%v rows changed: %v", r.Rows[0][0], do("SELECT * FROM twin").Rows)
	}
	for _, c := range []struct{ col, val, look, want string }{
		{"tags", `["a\nb","d"]`, "tags = ['a' || chr(10) || 'b', 'd']", "true"},
		{"tags", `[p, q]`, "tags = ['p', 'q']", "true"}, // DuckDB's own spelling
		{"m", `{"k":7}`, "m['k'] = 7", "true"},
		{"u", `{"num":8}`, "union_tag(u)::VARCHAR || u.num", "num8"},
		{"u", `plain`, "union_tag(u)::VARCHAR || u.str", "strplain"},
		{"j", `null`, "j::VARCHAR", "null"},
	} {
		if err := save(int64(1), c.col, c.val); err != nil {
			t.Errorf("%s = %s: %v", c.col, c.val, err)
		} else if r := do("SELECT " + c.look + " AS v FROM twin WHERE id = 1"); db.FormatValue(r.Rows[0][0]) != c.want {
			t.Errorf("%s = %s: %v, want %s", c.col, c.val, r.Rows[0][0], c.want)
		}
	}
	key := []db.KeyVal{{Col: "bl", Val: []byte("\x89PNG")}, {Col: "tags", Val: `["x"]`}, {Col: "j", Val: "null"}} // a table without a primary key
	st, err := s.Plan([]db.Change{{Kind: db.Delete, ObjRef: ref, Key: key}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	if r := do("SELECT list(id ORDER BY id) AS l FROM twin"); r.Rows[0][0] != "[1,3,4,5]" {
		t.Errorf("deleted by its values: left %v", r.Rows[0][0])
	}
}

// An SQL export puts the same values into a second table.
func TestExportOddTypes(t *testing.T) {
	s, do := openOdd(t)
	do("CREATE TABLE copy " + oddTable)
	var b bytes.Buffer
	if err := export.Table(ctx, s, db.ObjRef{Name: "odd"}, db.FilterSet{}, export.Options{Format: "sql", Dialect: "duckdb", Table: "copy"}, &b, nil); err != nil {
		t.Fatal(err)
	}
	for _, st := range db.Split("duckdb", b.String()) {
		do(st.Text)
	}
	if r := do(fmt.Sprintf(same, "copy")); r.Rows[0][0] != int64(0) {
		t.Errorf("%v rows differ:\n%s", r.Rows[0][0], b.String())
	}
	b.Reset()
	if err := export.Table(ctx, s, db.ObjRef{Name: "odd"}, db.FilterSet{}, export.Options{Format: "json", Dialect: "duckdb", Columns: []string{"id", "j"}}, &b, nil); err != nil || !strings.Contains(b.String(), `"j": "5"`) {
		t.Errorf("JSON export %v\n%s", err, b.String())
	}
}
