package mysql

import (
	"testing"

	"manydb/internal/db"
)

func TestTie(t *testing.T) {
	for typ, want := range map[string]string{
		"int": "`c`", "decimal(10,2)": "`c`", "datetime(6)": "`c`", "varchar(255)": "CAST(`c` AS BINARY)", "char(3)": "CAST(`c` AS BINARY)",
		"varchar(256)": "", "text": "", "json": "", "LONGBLOB": "", "point": "", "enum('a','b')": "`c`",
	} {
		if got := tie(db.Column{Name: "c", Type: typ}); got != want {
			t.Errorf("%s: %q, want %q", typ, got, want)
		}
	}
}
