package db

import (
	"reflect"
	"strings"
	"testing"
)

// Oracle: the blanks a CHAR is filled up with do not count, and every other column is filtered as before.
func TestOracleCharFilters(t *testing.T) {
	ora, _ := DialectFor("oracle")
	cols := []Column{{Name: "C", Type: "CHAR(5)"}, {Name: "N", Type: "NCHAR(5)"}, {Name: "V", Type: "VARCHAR2(5)"}, {Name: "NV", Type: "NVARCHAR2(5)"}}
	where := func(d Dialect, col, op, val string) (string, []any) {
		t.Helper()
		w, args, err := FilterSet{Filters: []Filter{{Column: col, Op: op, Value: val, Enabled: true}}}.Where(d, []string{"C", "V"}, 1)
		if err != nil {
			t.Fatal(err)
		}
		return w, args
	}
	d := ora.WithColumns(cols)
	for _, c := range []struct{ col, op, val, want string }{
		{"C", "=", "ab", `"C" = CAST(:1 AS CHAR(2000))`},
		{"C", "<>", "ab", `"C" <> CAST(:1 AS CHAR(2000))`},
		{"N", "=", "ab", `"N" = CAST(:1 AS NCHAR(1000))`},
		{"C", "IN", "ab, c", `"C" IN (CAST(:1 AS CHAR(2000)), CAST(:2 AS CHAR(2000)))`},
		{"C", "NOT IN", "ab, c", `"C" NOT IN (CAST(:1 AS CHAR(2000)), CAST(:2 AS CHAR(2000)))`},
		{"C", "<=", "ab", `"C" <= CAST(:1 AS CHAR(2000))`},
		{"C", "BETWEEN", "ab AND b", `"C" BETWEEN CAST(:1 AS CHAR(2000)) AND CAST(:2 AS CHAR(2000))`},
		{"C", "=", strings.Repeat("a", 2001), `"C" = :1`}, // the cast would cut it to a value that a CHAR(2000) can hold
		{"N", "=", strings.Repeat("漢", 1000), `"N" = CAST(:1 AS NCHAR(1000))`},
		{"N", "=", strings.Repeat("漢", 1001), `"N" = :1`},
		{"C", "Has suffix", "ab", `RTRIM(TO_CHAR("C")) LIKE :1 ESCAPE '\'`},
		{"C", "Has suffix", "b ", `TO_CHAR("C") LIKE :1 ESCAPE '\'`}, // typed blanks are looked for as they are stored
		{"C", "Contains", "ab", `TO_CHAR("C") LIKE :1 ESCAPE '\'`},
		{"C", "IS NULL", "", `"C" IS NULL`},
		{AnyColumn, "=", "ab", `("C" = CAST(:1 AS CHAR(2000)) OR TO_CHAR("V") = :2)`},
		{AnyColumn, "Has suffix", "ab", `(RTRIM(TO_CHAR("C")) LIKE :1 ESCAPE '\' OR TO_CHAR("V") LIKE :2 ESCAPE '\')`},
	} {
		if got, _ := where(d, c.col, c.op, c.val); got != c.want {
			t.Errorf("%s %s %.10q: %s, want %s", c.col, c.op, c.val, got, c.want)
		}
	}
	for _, op := range Operators("oracle") {
		for _, col := range []string{"V", "NV"} {
			got, args := where(d, col, op, "a and b")
			want, wantArgs := where(ora, col, op, "a and b")
			if got != want || !reflect.DeepEqual(args, wantArgs) {
				t.Errorf("%s %s changed: %s %v, was %s %v", col, op, got, args, want, wantArgs)
			}
		}
	}
	if got, _ := where(PG.WithColumns(cols), "C", "=", "ab"); got != `"C" = $1` {
		t.Errorf("PostgreSQL compares a char itself: %s", got)
	}
}
