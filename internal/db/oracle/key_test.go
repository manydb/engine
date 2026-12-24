package oracle

import (
	"testing"

	"manydb/internal/db"
)

func TestKeyedValues(t *testing.T) {
	where := func(typ string, v any) string {
		t.Helper()
		st, err := db.PlanSQL(dialect, []db.Change{{Kind: db.Delete, ObjRef: db.ObjRef{Name: "T"}, Key: []db.KeyVal{{Col: "K", Val: keyed(typ, `"K"`, v)}}}})
		if err != nil {
			t.Fatal(err)
		}
		return st[0].Text[len(`DELETE FROM "T" WHERE `):] + " | " + st[0].Display[len(`DELETE FROM "T" WHERE `):]
	}
	for _, c := range []struct {
		typ  string
		v    any
		want string
	}{
		{"CLOB", "it's", `DBMS_LOB.COMPARE("K", TO_CLOB(:1)) = 0 | DBMS_LOB.COMPARE("K", TO_CLOB('it''s')) = 0`},
		{"BLOB", []byte{0, 255}, `DBMS_LOB.COMPARE("K", TO_BLOB(:1)) = 0 | DBMS_LOB.COMPARE("K", TO_BLOB(HEXTORAW('00ff'))) = 0`},
		{"JSON", "{}", `JSON_EQUAL("K", :1) | JSON_EQUAL("K", '{}')`},
		{"XMLTYPE", "<a/>", `DBMS_LOB.COMPARE(XMLSERIALIZE(CONTENT "K" AS CLOB), TO_CLOB(:1)) = 0 | DBMS_LOB.COMPARE(XMLSERIALIZE(CONTENT "K" AS CLOB), TO_CLOB('<a/>')) = 0`},
		{"NCLOB", nil, `("K" IS NULL OR DBMS_LOB.GETLENGTH("K") = 0) | ("K" IS NULL OR DBMS_LOB.GETLENGTH("K") = 0)`}, // an empty one is read as NULL
		{"XMLTYPE", nil, `"K" IS NULL | "K" IS NULL`},
		{"VARCHAR2(9)", "x", `"K" = :1 | "K" = 'x'`},
	} {
		if got := where(c.typ, c.v); got != c.want {
			t.Errorf("%s: %s, want %s", c.typ, got, c.want)
		}
	}
	if v := bound("TIMESTAMP(9) WITH TIME ZONE", "2024-05-06 07:08:09.123456789 -03:00"); v != db.Expr("TIMESTAMP '2024-05-06 07:08:09.123456789 -03:00'") {
		t.Errorf("%v", v)
	}
}
