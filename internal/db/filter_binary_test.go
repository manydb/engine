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

// SQLite: a number in a column without a type is compared as a number, and text there as before.
func TestLooseFilters(t *testing.T) {
	d, _ := DialectFor("sqlite")
	d = d.WithColumns([]Column{{Name: "x"}, {Name: "n", Type: "INTEGER"}, {Name: "s", Type: "TEXT"}, {Name: "f", Type: "BOOLEAN"}})
	for _, c := range []struct {
		col, op, val, want string
		args               []any
	}{
		{"x", "=", "5", `"x" IN (?, ?)`, []any{"5", int64(5)}},
		{"x", "<>", "1.5", `"x" NOT IN (?, ?)`, []any{"1.5", 1.5}},
		{"x", "IN", "a, 5", `"x" IN (?, ?, ?)`, []any{"a", "5", int64(5)}},
		{"x", ">", "5", `CASE WHEN typeof("x") IN ('integer', 'real') THEN "x" > ? ELSE "x" > ? END`, []any{int64(5), "5"}},
		{"x", "BETWEEN", "1 AND 5", `CASE WHEN typeof("x") IN ('integer', 'real') THEN "x" BETWEEN ? AND ? ELSE "x" BETWEEN ? AND ? END`, []any{int64(1), int64(5), "1", "5"}},
		{"x", "BETWEEN", "1 AND b", `"x" BETWEEN ? AND ?`, []any{"1", "b"}},
		{"x", ">", "a", `"x" > ?`, []any{"a"}},
		{"x", "=", " 5", `"x" = ?`, []any{" 5"}},
		{"x", "Contains", "5", `"x" LIKE ? ESCAPE '\'`, []any{"%5%"}},
		{"n", "=", "5", `"n" = ?`, []any{"5"}},
		{"n", ">", "5", `"n" > ?`, []any{"5"}},
		{"s", "IN", "5, 6", `"s" IN (?, ?)`, []any{"5", "6"}},
		{"f", "=", "true", `"f" IN (?, ?)`, []any{"true", int64(1)}},
		{"f", "<>", "False", `"f" NOT IN (?, ?)`, []any{"False", int64(0)}},
		{"f", "=", "1", `"f" = ?`, []any{"1"}},
		{"f", ">", "false", `CASE WHEN typeof("f") IN ('integer', 'real') THEN "f" > ? ELSE "f" > ? END`, []any{int64(0), "false"}},
		{"f", ">", "0", `"f" > ?`, []any{"0"}},
		{"n", "=", "true", `"n" = ?`, []any{"true"}},
		{AnyColumn, "=", "5", `(CAST("x" AS TEXT) = ? OR CAST("n" AS TEXT) = ?)`, []any{"5", "5"}},
		{AnyColumn, "<", "5", `(CASE WHEN typeof("x") IN ('integer', 'real') THEN "x" < ? ELSE "x" < ? END OR "n" < ?)`, []any{int64(5), "5", "5"}},
	} {
		got, args, err := FilterSet{Filters: []Filter{{Column: c.col, Op: c.op, Value: c.val, Enabled: true}}}.Where(d, []string{"x", "n"}, 1)
		if err != nil || got != c.want || !reflect.DeepEqual(args, c.args) {
			t.Errorf("%q %s %s: %s %v %v, want %s %v", c.col, c.op, c.val, got, args, err, c.want, c.args)
		}
	}
	if _, _, err := (FilterSet{Filters: []Filter{{Column: "x", Op: "BETWEEN", Value: "1", Enabled: true}}}).Where(d, nil, 1); err == nil {
		t.Error("BETWEEN with one value")
	}
	w, err := WhereText(d, FilterSet{Filters: []Filter{{Column: "x", Op: ">", Value: "5", Enabled: true}}}, nil)
	if want := `CASE WHEN typeof("x") IN ('integer', 'real') THEN "x" > 5 ELSE "x" > '5' END`; err != nil || w != want {
		t.Errorf("shown as %s, %v", w, err)
	}
}
