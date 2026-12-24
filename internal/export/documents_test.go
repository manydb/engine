package export

import (
	"strings"
	"testing"

	"manydb/internal/db"
)

func TestDocumentsExportWhole(t *testing.T) {
	for _, dialect := range []string{"mongo", "partiql", "elasticsearch"} {
		documentsExportWhole(t, dialect)
	}
}

func documentsExportWhole(t *testing.T, dialect string) {
	res := &db.Result{Columns: []db.ResultColumn{{Name: "_id", Type: "objectId"}, {Name: "n", Type: "int64"}}, Rows: [][]any{{"507f1f77bcf86cd799439011", nil}, {"x", int64(2)}},
		Docs: []string{`{"_id":{"$oid":"507f1f77bcf86cd799439011"}}`, `{"_id":"x","n":2}`}}
	var b strings.Builder
	if err := Write(&b, res, Options{Format: "json", Dialect: dialect}); err != nil {
		t.Fatal(err)
	}
	if want := "[\n  " + res.Docs[0] + ",\n  " + res.Docs[1] + "\n]\n"; b.String() != want {
		t.Errorf("got %s want %s", b.String(), want)
	}
	b.Reset()
	if err := Write(&b, res, Options{Format: "json", Dialect: dialect, Columns: []string{"n"}}); err != nil || strings.Contains(b.String(), "$oid") {
		t.Errorf("a chosen column list writes only those: %s %v", b.String(), err)
	}
}

// A text _id that would be read as something else is in quotes in the file of a collection, not in that of a query.
func TestTextIDsAreQuoted(t *testing.T) {
	res := &db.Result{Columns: []db.ResultColumn{{Name: "_id", Type: "mixed"}}, Rows: [][]any{{"507f1f77bcf86cd799439011"}, {"507f1f77bcf86cd799439011"}, {"SKU"}, {int64(5)}, {"5"}},
		Docs: []string{`{"_id":{"$oid":"507f1f77bcf86cd799439011"}}`, `{"n":1,"_id":"507f1f77bcf86cd799439011"}`, `{"_id":"SKU"}`, `{"_id":5}`, `{"_id":"5"}`}}
	for table, want := range map[bool]string{
		true:  "_id\n507f1f77bcf86cd799439011\n\"\"\"507f1f77bcf86cd799439011\"\"\"\nSKU\n5\n\"\"\"5\"\"\"\n",
		false: "_id\n507f1f77bcf86cd799439011\n507f1f77bcf86cd799439011\nSKU\n5\n5\n"} {
		var b strings.Builder
		if err := Write(&b, res, Options{Format: "csv", Dialect: "mongo", table: table}); err != nil || b.String() != want {
			t.Errorf("%v: %q %v, want %q", table, b.String(), err, want)
		}
	}
	// the document under a masked cell does not get into a file in its place
	hidden := &db.Result{Columns: []db.ResultColumn{{Name: "card"}}, Rows: [][]any{{db.Masked}, {int64(7)}}, Docs: []string{`{"card":"4111-secret"}`, `{"card":7}`}}
	for _, r := range docCells(hidden, "mongo").Rows[:1] {
		if r[0] != db.Masked {
			t.Errorf("a masked cell became %v", r[0])
		}
	}
	if res.Rows[4][0] != "5" {
		t.Error("the result was changed")
	}
}

// engine#1129: the note names every field with a text that is not UTF-8, also one that no document of the first page has.
func TestDocumentsNoteNotUTF8(t *testing.T) {
	page := func(name string, v any, doc string) *db.Result {
		return &db.Result{Columns: []db.ResultColumn{{Name: "_id", Type: "int32"}, {Name: name}}, Rows: [][]any{{int64(1), v}}, Docs: []string{doc}}
	}
	const in = `{"s":"\u005c\u0078ff"}`
	for format, want := range map[Format]string{
		"json":    `Written as \x and hex digits, because the text is not UTF-8: a (1 value), b (1 value), top (1 value)`,
		"csv":     `Written as \x and hex digits, because the text is not UTF-8: a (1 value)`, // a table's columns are known before (see spool)
		"parquet": `Written as \x and hex digits, because the text is not UTF-8: a (1 value)`,
	} {
		var notes []string
		var b strings.Builder
		s, err := open(&b, Options{Format: format, Dialect: "mongo", Note: func(n string) { notes = append(notes, n) }})
		if err != nil {
			t.Fatal(err)
		}
		for _, res := range []*db.Result{page("a", in, `{"_id":1,"a":`+in+`}`), page("b", in, `{"_id":1,"b":`+in+`}`), page("top", "\xff", `{"_id":1,"top":"\u005c\u0078ff"}`)} {
			if format == "parquet" {
				res = docCells(res, "mongo")
			}
			if err := s.add(res); err != nil {
				t.Fatal(err)
			}
		}
		if err := s.finish(); err != nil {
			t.Fatal(err)
		}
		if strings.Join(notes, "|") != want {
			t.Errorf("%s: %q", format, notes)
		}
	}
}
