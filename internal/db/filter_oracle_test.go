package db

import (
	"fmt"
	"testing"
)

// Oracle compares no CLOB, BLOB, JSON or XMLTYPE with an operator, and text only with six digits of a second.
func TestOracleComparedFilters(t *testing.T) {
	ora, _ := DialectFor("oracle")
	d := ora.WithColumns([]Column{{Name: "C", Type: "CLOB"}, {Name: "B", Type: "BLOB"}, {Name: "J", Type: "JSON"}, {Name: "X", Type: "XMLTYPE"}, {Name: "T", Type: "TIMESTAMP(9)"}, {Name: "D", Type: "DATE"}, {Name: "Z", Type: "TIMESTAMP(6) WITH TIME ZONE"}, {Name: "M", Type: "NUMBER(10,2)"}, {Name: "F", Type: "BINARY_DOUBLE"}, {Name: "V", Type: "VARCHAR2(9)"}, {Name: "N", Type: "NCLOB"}, {Name: "R", Type: "ROWID"}, {Name: "E", Type: "VECTOR"}})
	const fine = "2024-05-06 07:08:09.123456789"
	for _, c := range []struct{ col, op, val, want string }{
		{"C", "=", "a", `DBMS_LOB.COMPARE("C", TO_CLOB(:1)) = 0 [a]`},
		{"C", "<>", "a", `DBMS_LOB.COMPARE("C", TO_CLOB(:1)) <> 0 [a]`},
		{"C", "IN", "a, b", `(DBMS_LOB.COMPARE("C", TO_CLOB(:1)) = 0 OR DBMS_LOB.COMPARE("C", TO_CLOB(:2)) = 0) [a b]`},
		{"C", "NOT IN", "a, b", `(DBMS_LOB.COMPARE("C", TO_CLOB(:1)) <> 0 AND DBMS_LOB.COMPARE("C", TO_CLOB(:2)) <> 0) [a b]`},
		{"C", "BETWEEN", "a AND b", `(DBMS_LOB.COMPARE("C", TO_CLOB(:1)) >= 0 AND DBMS_LOB.COMPARE("C", TO_CLOB(:2)) <= 0) [a b]`},
		{"C", "NOT BETWEEN", "a AND b", `(DBMS_LOB.COMPARE("C", TO_CLOB(:1)) < 0 OR DBMS_LOB.COMPARE("C", TO_CLOB(:2)) > 0) [a b]`},
		{"C", "IS NULL", "", `"C" IS NULL []`},
		{"C", "Contains", "a", `"C" LIKE :1 ESCAPE '\' [%a%]`},
		{"C", "Not contains", "a", `"C" NOT LIKE :1 ESCAPE '\' [%a%]`},
		{"C", "LIKE", "a%", `"C" LIKE :1 [a%]`},
		{"N", "Has prefix", "a", `"N" LIKE :1 ESCAPE '\' [a%]`},
		{"N", "Has suffix", "a", `"N" LIKE :1 ESCAPE '\' [%a]`},
		{"V", "Contains", "a", `TO_CHAR("V") LIKE :1 ESCAPE '\' [%a%]`},
		{"B", "Contains", "a", `TO_CLOB("B") LIKE :1 ESCAPE '\' [%a%]`},
		{"J", "Contains", "a", `JSON_SERIALIZE("J" RETURNING CLOB) LIKE :1 ESCAPE '\' [%a%]`},
		{"X", "Contains", "a", `XMLSERIALIZE(CONTENT "X" AS CLOB) LIKE :1 ESCAPE '\' [%a%]`},
		{"R", "Contains", "a", `CAST("R" AS VARCHAR2(4000)) LIKE :1 ESCAPE '\' [%a%]`},
		{"B", "=", `\x00ff`, `DBMS_LOB.COMPARE("B", TO_BLOB(:1)) = 0 [[0 255]]`},
		{"X", "=", "<a/>", `DBMS_LOB.COMPARE(XMLSERIALIZE(CONTENT "X" AS CLOB), TO_CLOB(:1)) = 0 [<a/>]`},
		{"E", "=", "[1]", `DBMS_LOB.COMPARE(FROM_VECTOR("E" RETURNING CLOB), TO_CLOB(:1)) = 0 [[1]]`},
		{"J", "=", "[1]", `JSON_EQUAL("J", :1) [[1]]`},
		{"J", "<>", "word", `("J" IS NOT NULL AND NOT JSON_EQUAL("J", :1)) ["word"]`},
		{"J", "<", "1", `"J" < :1 [1]`},
		{"T", "=", fine, `"T" = TO_TIMESTAMP(:1, 'YYYY-MM-DD HH24:MI:SS.FF9') [` + fine + `]`},
		{"T", "BETWEEN", "2024-01-01 AND " + fine, `"T" BETWEEN TO_TIMESTAMP(:1, 'YYYY-MM-DD HH24:MI:SS.FF9') AND TO_TIMESTAMP(:2, 'YYYY-MM-DD HH24:MI:SS.FF9') [2024-01-01 ` + fine + `]`},
		{"T", "=", "2024-05-06 07:08:09.1234567' OR 1 = 1 --", `"T" = TO_TIMESTAMP(:1, 'YYYY-MM-DD HH24:MI:SS.FF9') [2024-05-06 07:08:09.1234567' OR 1 = 1 --]`},
		{"D", "=", "2024-03-04", `"D" = TO_DATE(:1, 'YYYY-MM-DD HH24:MI:SS') [2024-03-04]`},
		{"D", "Contains", "2024-03", `TO_CHAR("D", 'YYYY-MM-DD HH24:MI:SS') LIKE :1 ESCAPE '\' [%2024-03%]`},
		{"Z", ">", "2024-03-04 01:02:03 -03:00", `"Z" > TO_TIMESTAMP_TZ(:1, 'YYYY-MM-DD HH24:MI:SS.FF9 TZH:TZM') [2024-03-04 01:02:03.0 -03:00]`},
		{"M", "IN", "1.5, 2, -3e2", `"M" IN (1.5, :1, -3e2) [2]`},
		{"M", "=", "1.5 OR 1 = 1", `"M" = :1 [1.5 OR 1 = 1]`},
		{"M", "Contains", "1.5", `TO_CHAR("M", 'TM9', 'NLS_NUMERIC_CHARACTERS=''.,''') LIKE :1 ESCAPE '\' [%1.5%]`},
		{"F", "<", "1.5", `"F" < 1.5d []`},
		{"V", "=", fine, `"V" = :1 [` + fine + `]`},
	} {
		w, args, err := FilterSet{Filters: []Filter{{Column: c.col, Op: c.op, Value: c.val, Enabled: true}}}.Where(d, nil, 1)
		if got := fmt.Sprint(w, " ", args); err != nil || got != c.want {
			t.Errorf("%s %s %s: %s %v, want %s", c.col, c.op, c.val, got, err, c.want)
		}
	}
}

// TO_CHAR fails on a CLOB of more than 4,000 bytes: an Any-column filter compares the whole value.
func TestOracleAnyColumnFilters(t *testing.T) {
	ora, _ := DialectFor("oracle")
	d := ora.WithColumns([]Column{{Name: "C", Type: "CLOB"}, {Name: "J", Type: "JSON"}, {Name: "V", Type: "VARCHAR2(9)"}})
	for op, want := range map[string]string{
		"=":        `(DBMS_LOB.COMPARE("C", TO_CLOB(:1)) = 0 OR JSON_EQUAL("J", :2) OR TO_CHAR("V") = :3)`,
		"Contains": `("C" LIKE :1 ESCAPE '\' OR JSON_SERIALIZE("J" RETURNING CLOB) LIKE :2 ESCAPE '\' OR TO_CHAR("V") LIKE :3 ESCAPE '\')`,
	} {
		if got, _, err := (FilterSet{Filters: []Filter{{Column: AnyColumn, Op: op, Value: "a", Enabled: true}}}).Where(d, []string{"C", "J", "V"}, 1); err != nil || got != want {
			t.Errorf("%s: %s %v", op, got, err)
		}
	}
}
