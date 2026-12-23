package db

import (
	"reflect"
	"testing"
)

// The text a binary cell shows is compared as its bytes; every other value and column is filtered as before.
func TestBinaryFilters(t *testing.T) {
	cols := []Column{{Name: "id", Type: "BINARY(16)"}, {Name: "n", Type: "VARCHAR(20)"}}
	ab := []byte{0xab, 0xcd}
	for _, c := range []struct {
		dialect, col, op, val, want string
		args                        []any
	}{
		{"mysql", "id", "=", `\xABcd`, "`id` = ?", []any{ab}},
		{"mysql", "id", "<>", `\xabcd`, "`id` <> ?", []any{ab}},
		{"mysql", "id", "IN", `\xabcd, x`, "`id` IN (?, ?)", []any{ab, "x"}},
		{"mysql", "id", "BETWEEN", `\xabcd AND \xabcd`, "`id` BETWEEN ? AND ?", []any{ab, ab}},
		{"mysql", "id", "=", `\xabc`, "`id` = ?", []any{`\xabc`}}, // not whole bytes: no cell shows that
		{"mysql", "id", "Has prefix", `\xabcd`, "`id` LIKE ?", []any{`\\xabcd%`}},
		{"mysql", "n", "=", `\xabcd`, "`n` = ?", []any{`\xabcd`}},
		{"mysql", AnyColumn, "=", `\xabcd`, "(CAST(`id` AS CHAR) = ? OR CAST(`n` AS CHAR) = ?)", []any{`\xabcd`, `\xabcd`}},
		{"mssql", "id", "=", `\xabcd`, "[id] = @p1", []any{ab}},
		{"oracle", "id", "=", `\xabcd`, `"id" = :1`, []any{ab}},
		{"postgres", "id", "=", `\xabcd`, `"id" = $1`, []any{`\xabcd`}}, // reads the text as bytes itself
		{"sqlite", "id", "=", `\xabcd`, `"id" IN (?, ?)`, []any{`\xabcd`, ab}},
		{"sqlite", "n", "<>", `\xabcd`, `"n" NOT IN (?, ?)`, []any{`\xabcd`, ab}}, // bytes in a text column
		{"sqlite", "n", "IN", `a, \xabcd`, `"n" IN (?, ?, ?)`, []any{"a", `\xabcd`, ab}},
		{"sqlite", "id", ">", `\xabcd`, `"id" > ?`, []any{ab}},
		{"sqlite", "n", "=", "a", `"n" = ?`, []any{"a"}},
		{"sqlite", AnyColumn, "=", `\xabcd`, `(CAST("id" AS TEXT) = ? OR CAST("n" AS TEXT) = ?)`, []any{`\xabcd`, `\xabcd`}},
	} {
		d, _ := DialectFor(c.dialect)
		got, args, err := FilterSet{Filters: []Filter{{Column: c.col, Op: c.op, Value: c.val, Enabled: true}}}.Where(d.WithColumns(cols), []string{"id", "n"}, 1)
		if err != nil || got != c.want || !reflect.DeepEqual(args, c.args) {
			t.Errorf("%s %q %s %s: %s %v %v, want %s %v", c.dialect, c.col, c.op, c.val, got, args, err, c.want, c.args)
		}
	}
	fs := FilterSet{Filters: []Filter{{Column: "id", Op: "=", Value: `\xabcd`, Enabled: true}}}
	if got, err := WhereText(MySQL.WithColumns(cols), fs, nil); err != nil || got != "`id` = X'abcd'" {
		t.Errorf("shown as %s, %v", got, err)
	}
	if st, err := BulkUpdate(MySQL.WithColumns(cols), ObjRef{Name: "t"}, fs, []KeyVal{{Col: "n", Val: "x"}}, nil); err != nil || !reflect.DeepEqual(st.Args, []any{"x", ab}) {
		t.Errorf("bulk update %+v, %v", st, err)
	}
}
