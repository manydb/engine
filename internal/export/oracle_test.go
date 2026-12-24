package export

import (
	"bytes"
	"strings"
	"testing"

	"manydb/internal/db"
)

// A BFILE is written as the driver spells it, and an ANYDATA, which SQL has no literal for, is refused instead of left out.
func TestOracleTypesWithoutLiterals(t *testing.T) {
	res := &db.Result{Columns: []db.ResultColumn{{Name: "F", Type: "BFILE"}, {Name: "A", Type: "ANYDATA"}}, Rows: [][]any{{"BFILENAME('D', 'f')", nil}}}
	o := Options{Format: "sql", Table: "T", Dialect: "oracle"}
	var b bytes.Buffer
	if err := Write(&b, res, o); err != nil || b.String() != `INSERT INTO "T" ("F", "A") VALUES (BFILENAME('D', 'f'), NULL);`+"\n" {
		t.Errorf("%s %v", b.String(), err)
	}
	res.Rows[0][1] = "ANYDATA SYS.NUMBER"
	if err := Write(&b, res, o); err == nil || !strings.Contains(err.Error(), "column 2") {
		t.Errorf("%v", err)
	}
}
