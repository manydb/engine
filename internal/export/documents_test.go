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
	if res.Rows[4][0] != "5" {
		t.Error("the result was changed")
	}
}
