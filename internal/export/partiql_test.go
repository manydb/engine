package export

import (
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

func items(docs ...string) *db.Result {
	r := &db.Result{Columns: []db.ResultColumn{{Name: "id", Type: "S"}, {Name: "v", Type: "mixed"}}, Docs: docs, HasRows: true}
	for range docs {
		r.Rows = append(r.Rows, []any{"x", "y"})
	}
	return r
}

func TestPartiQLInserts(t *testing.T) {
	o := Options{Format: "sql", Dialect: "partiql", Table: `a"b`}
	var b strings.Builder
	if err := Write(&b, items(`{"id":"it's","v":5}`, `{"v":"5","id":"2","new":{"l":[1.50,null,true,{"$ss":["a","b"]},{"$ns":[1,2]}],"$ns":"x","e":{}}}`), o); err != nil {
		t.Fatal(err)
	}
	want := `INSERT INTO "a""b" VALUE {'id': 'it''s', 'v': 5};
INSERT INTO "a""b" VALUE {'id': '2', 'new': {'$ns': 'x', 'e': {}, 'l': [1.50, NULL, true, <<'a', 'b'>>, <<1, 2>>]}, 'v': '5'};
`
	if b.String() != want {
		t.Errorf("got\n%swant\n%s", b.String(), want)
	}
	if n := len(db.Split("partiql", b.String())); n != 2 {
		t.Errorf("the file splits into %d statements", n)
	}
	b.Reset()
	o.Columns = []string{"id"}
	if err := Write(&b, items(`{"id":"1","v":5}`), o); err != nil || b.String() != `INSERT INTO "a""b" VALUE {'id': '1'};`+"\n" {
		t.Errorf("one column: %s %v", b.String(), err)
	}
	o.Columns = nil
	noDocs := items(`{}`)
	noDocs.Docs = nil
	for want, r := range map[string]*db.Result{
		"item 2: attribute v: attribute deep: PartiQL cannot write binary data": items(`{"id":"1"}`, `{"id":"2","v":{"deep":{"$binary":"AA=="}}}`),
		"attribute v: PartiQL cannot write binary data":                         items(`{"id":"1","v":{"$bs":["AA=="]}}`),
		"DynamoDB takes 8192":                items(`{"id":"1","v":"` + strings.Repeat("é", 8192) + `"}`),
		"types of these items are not known": noDocs,
	} {
		if err := Write(&b, r, o); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want %q", err, want)
		}
	}
	for _, o := range []Options{{Structure: true}, {Drop: true}} {
		o.Format, o.Dialect = "sql", "partiql"
		if err := Write(&b, items(), o); err == nil || !strings.Contains(err.Error(), "rows only") {
			t.Errorf("%+v: %v", o, err)
		}
	}
}

func TestFormatsOfAnEngine(t *testing.T) {
	for _, d := range noInsert {
		if slices.Contains(FormatsFor(d), "sql") || !slices.Contains(FormatsFor(d), "json") {
			t.Errorf("%s: %v", d, FormatsFor(d))
		}
		var b strings.Builder
		if err := Write(&b, items(), Options{Format: "sql", Dialect: d}); err == nil || b.Len() > 0 {
			t.Errorf("%s: an SQL file was written: %v %s", d, err, b.String())
		}
	}
	for _, d := range []string{"postgres", "partiql", "cql", "athena"} {
		if !slices.Equal(FormatsFor(d), Formats) {
			t.Errorf("%s: %v", d, FormatsFor(d))
		}
	}
}

// A small export that fails has written nothing, so its caller can still answer with the error.
func TestFailedExportWritesNothingYet(t *testing.T) {
	var b strings.Builder
	if err := Write(&b, items(`{"id":"1"}`, `{"id":"2","v":{"$binary":"AA=="}}`), Options{Format: "sql", Dialect: "partiql", Table: "t"}); err == nil || b.Len() > 0 {
		t.Errorf("%v, wrote %q", err, b.String())
	}
}
