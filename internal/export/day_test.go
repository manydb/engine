package export

import (
	"bytes"
	"testing"
	"time"

	"manydb/internal/db"
)

// A DATE is shown as the day alone, but a file with a type for times still gets a time.
func TestDayKeepsItsTypeInParquet(t *testing.T) {
	at := time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)
	file := func(v any) []byte {
		var b bytes.Buffer
		res := &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "d", Type: "date"}}, Rows: [][]any{{v}}}
		if err := Write(&b, res, Options{Format: "parquet", Table: "t"}); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	if !bytes.Equal(file(db.Day(at)), file(at)) || bytes.Equal(file("2020-01-02"), file(at)) {
		t.Error("a day is not written as a time")
	}
}
