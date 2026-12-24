package db

import (
	"fmt"
	"testing"
)

// Oracle compares no CLOB, BLOB, JSON or XMLTYPE with an operator, and text only with six digits of a second.
func TestOracleComparedFilters(t *testing.T) {
	ora, _ := DialectFor("oracle")
	d := ora.WithColumns([]Column{{Name: "C", Type: "CLOB"}, {Name: "B", Type: "BLOB"}, {Name: "J", Type: "JSON"}, {Name: "X", Type: "XMLTYPE"}, {Name: "E", Type: "VECTOR"}, {Name: "T", Type: "TIMESTAMP(9)"}, {Name: "V", Type: "VARCHAR2(9)"}})
	const fine = "2024-05-06 07:08:09.123456789"
	for _, c := range []struct{ col, op, val, want string }{
		{"C", "=", "a", `DBMS_LOB.COMPARE("C", TO_CLOB(:1)) = 0 [a]`},
		{"C", "<>", "a", `DBMS_LOB.COMPARE("C", TO_CLOB(:1)) <> 0 [a]`},
		{"C", "IN", "a, b", `(DBMS_LOB.COMPARE("C", TO_CLOB(:1)) = 0 OR DBMS_LOB.COMPARE("C", TO_CLOB(:2)) = 0) [a b]`},
		{"C", "NOT IN", "a, b", `(DBMS_LOB.COMPARE("C", TO_CLOB(:1)) <> 0 AND DBMS_LOB.COMPARE("C", TO_CLOB(:2)) <> 0) [a b]`},
		{"C", "BETWEEN", "a AND b", `(DBMS_LOB.COMPARE("C", TO_CLOB(:1)) >= 0 AND DBMS_LOB.COMPARE("C", TO_CLOB(:2)) <= 0) [a b]`},
		{"C", "NOT BETWEEN", "a AND b", `(DBMS_LOB.COMPARE("C", TO_CLOB(:1)) < 0 OR DBMS_LOB.COMPARE("C", TO_CLOB(:2)) > 0) [a b]`},
		{"C", "IS NULL", "", `"C" IS NULL []`},
		{"C", "Contains", "a", `TO_CHAR("C") LIKE :1 ESCAPE '\' [%a%]`},
		{"B", "=", `\x00ff`, `DBMS_LOB.COMPARE("B", TO_BLOB(:1)) = 0 [[0 255]]`},
		{"X", "=", "<a/>", `DBMS_LOB.COMPARE(XMLSERIALIZE(CONTENT "X" AS CLOB), TO_CLOB(:1)) = 0 [<a/>]`},
		{"E", "=", "[1]", `DBMS_LOB.COMPARE(FROM_VECTOR("E" RETURNING CLOB), TO_CLOB(:1)) = 0 [[1]]`},
		{"J", "=", "[1]", `JSON_EQUAL("J", :1) [[1]]`},
		{"J", "<>", "word", `("J" IS NOT NULL AND NOT JSON_EQUAL("J", :1)) ["word"]`},
		{"J", "<", "1", `"J" < :1 [1]`},
		{"T", "=", fine, `"T" = TIMESTAMP '` + fine + `' []`},
		{"T", "BETWEEN", "2024-01-01 AND " + fine, `"T" BETWEEN :1 AND TIMESTAMP '` + fine + `' [2024-01-01]`},
		{"T", "=", "2024-05-06 07:08:09.1234567' OR 1 = 1 --", `"T" = :1 [2024-05-06 07:08:09.1234567' OR 1 = 1 --]`},
		{"V", "=", fine, `"V" = :1 [` + fine + `]`},
	} {
		w, args, err := FilterSet{Filters: []Filter{{Column: c.col, Op: c.op, Value: c.val, Enabled: true}}}.Where(d, nil, 1)
		if got := fmt.Sprint(w, " ", args); err != nil || got != c.want {
			t.Errorf("%s %s %s: %s %v, want %s", c.col, c.op, c.val, got, err, c.want)
		}
	}
}
