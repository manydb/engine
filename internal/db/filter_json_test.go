package db

import (
	"reflect"
	"slices"
	"testing"
)

// A value is compared with a JSON column as JSON; text searches and every other column are filtered as before.
func TestJSONFilters(t *testing.T) {
	cols := []Column{{Name: "j", Type: "json"}, {Name: "b", Type: "jsonb"}, {Name: "a", Type: "json[]"}, {Name: "s", Type: "text"}}
	for _, c := range []struct {
		dialect, col, op, val, want string
		args                        []any
	}{
		{"mysql", "j", "=", `{"a": 1}`, "`j` = CAST(? AS JSON)", []any{`{"a": 1}`}},
		{"mysql", "j", "<>", "abc", "`j` <> CAST(? AS JSON)", []any{`"abc"`}},
		{"mysql", "j", ">", "5", "`j` > CAST(? AS JSON)", []any{"5"}},
		{"mysql", "j", "IN", `'{"a": 1, "b": 2}', 5`, "(`j` = CAST(? AS JSON) OR `j` = CAST(? AS JSON))", []any{`{"a": 1, "b": 2}`, "5"}},
		{"mysql", "j", "NOT IN", "1, 2", "(`j` <> CAST(? AS JSON) AND `j` <> CAST(? AS JSON))", []any{"1", "2"}},
		{"mysql", "j", "BETWEEN", "1 AND 2", "(`j` >= CAST(? AS JSON) AND `j` <= CAST(? AS JSON))", []any{"1", "2"}},
		{"mysql", "j", "NOT BETWEEN", "1 AND 2", "(`j` < CAST(? AS JSON) OR `j` > CAST(? AS JSON))", []any{"1", "2"}},
		{"mysql", "j", "Contains", "5", "`j` LIKE ?", []any{"%5%"}},
		{"mysql", "j", "IS NULL", "", "`j` IS NULL", nil},
		{"mysql", "s", "=", "5", "`s` = ?", []any{"5"}},
		{"mysql", AnyColumn, "=", "5", "(CAST(`j` AS CHAR) = ? OR CAST(`s` AS CHAR) = ?)", []any{"5", "5"}},
		{"postgres", "j", "=", `{"a": 1}`, `CAST("j" AS jsonb) = $1`, []any{`{"a": 1}`}},
		{"postgres", "j", "NOT IN", `1, 'a'`, `CAST("j" AS jsonb) NOT IN ($1, $2)`, []any{"1", `"a"`}},
		{"postgres", "b", "=", `{"a": 1}`, `"b" = $1`, []any{`{"a": 1}`}},
		{"postgres", "b", "=", `{"a": 1`, `"b" = $1`, []any{`"{\"a\": 1"`}},
		{"postgres", "a", "=", `{}`, `CAST("a" AS TEXT) = $1`, []any{`{}`}},
		{"postgres", "j", "Contains", "5", `CAST("j" AS TEXT) ILIKE $1`, []any{"%5%"}},
		{"postgres", AnyColumn, "=", "5", `(CAST("j" AS TEXT) = $1 OR CAST("s" AS TEXT) = $2)`, []any{"5", "5"}},
	} {
		d, _ := DialectFor(c.dialect)
		got, args, err := FilterSet{Filters: []Filter{{Column: c.col, Op: c.op, Value: c.val, Enabled: true}}}.Where(d.WithColumns(cols), []string{"j", "s"}, 1)
		if err != nil || got != c.want || !reflect.DeepEqual(args, c.args) {
			t.Errorf("%s %q %s %s: %s %q %v, want %s %q", c.dialect, c.col, c.op, c.val, got, args, err, c.want, c.args)
		}
	}
	w, err := WhereText(MySQL.WithColumns([]Column{{Name: "j", Type: "json", JSONText: true}}), FilterSet{Filters: []Filter{{Column: "j", Op: "=", Value: "5", Enabled: true}}}, nil)
	if err != nil || w != "`j` = '5'" { // MariaDB
		t.Errorf("shown as %s, %v", w, err)
	}
	fs := FilterSet{Filters: []Filter{{Column: "j", Op: "BETWEEN", Value: "1", Enabled: true}}}
	if _, _, err := fs.Where(MySQL.WithColumns(cols), nil, 1); err == nil {
		t.Error("BETWEEN with one value")
	}
}

func TestListItem(t *testing.T) {
	for v, want := range map[string]string{"abc": "abc", "it's": "it's", `{"a": 1}`: `{"a": 1}`, "a, b": "'a, b'", `"abc"`: `'"abc"'`, "'x', y": "'''x'', y'", " a": "' a'"} {
		if got := ListItem(v); got != want || !slices.Equal(SplitList(got), []string{v}) {
			t.Errorf("%s: %s, read back as %q", v, got, SplitList(got))
		}
	}
}

// MySQL counts text that is no number as 0 next to a number: true and false are sent as 1 and 0, other text is refused.
func TestMySQLNumberFilters(t *testing.T) {
	d := MySQL.WithColumns([]Column{{Name: "v", Type: "tinyint(1)"}, {Name: "b", Type: "bit(1)"}, {Name: "n", Type: "decimal(6,2) unsigned"}, {Name: "s", Type: "varchar(9)"}, {Name: "p", Type: "point"}})
	for _, c := range []struct {
		col, op, val, want string
		args               []any
	}{
		{"v", "=", "true", "`v` = ?", []any{uint64(1)}},
		{"v", "<>", "False", "`v` <> ?", []any{uint64(0)}},
		{"v", "IN", "true, 0", "`v` IN (?, ?)", []any{uint64(1), "0"}},
		{"v", "=", "2", "`v` = ?", []any{"2"}},
		{"b", "NOT IN", "true", "`b` NOT IN (?)", []any{uint64(1)}},
		{"b", "=", "b'101'", "`b` = ?", []any{uint64(5)}},
		{"n", ">", " -.5e1", "`n` > ?", []any{" -.5e1"}},
		{"n", "BETWEEN", "1 AND 2.", "`n` BETWEEN ? AND ?", []any{"1", "2."}},
		{"n", "Contains", "x", "`n` LIKE ?", []any{"%x%"}},
		{"n", "IS NOT NULL", "", "`n` IS NOT NULL", nil},
		{"s", "=", "true", "`s` = ?", []any{"true"}},
		{"p", "=", "x", "`p` = ?", []any{"x"}},
		{AnyColumn, ">", "x", "(`n` > ? OR `s` > ?)", []any{"x", "x"}},
	} {
		got, args, err := FilterSet{Filters: []Filter{{Column: c.col, Op: c.op, Value: c.val, Enabled: true}}}.Where(d, []string{"n", "s"}, 1)
		if err != nil || got != c.want || !reflect.DeepEqual(args, c.args) {
			t.Errorf("%q %s %s: %s %v %v, want %s %v", c.col, c.op, c.val, got, args, err, c.want, c.args)
		}
	}
	for _, c := range [][3]string{{"n", "=", "x"}, {"n", "=", "true"}, {"n", "=", ""}, {"v", "=", "yes"}, {"b", "<>", "x"}, {"n", "IN", "1, 5a"}, {"n", "BETWEEN", "1 AND x"}} {
		if w, _, err := (FilterSet{Filters: []Filter{{Column: c[0], Op: c[1], Value: c[2], Enabled: true}}}).Where(d, nil, 1); err == nil {
			t.Errorf("%v: %s", c, w)
		}
	}
}

// PostgreSQL has no order for json: BuildSelect sorts such a column by its text, and every other one as it is.
func TestSortByText(t *testing.T) {
	d := PG.WithColumns([]Column{{Name: "j", Type: "json"}, {Name: "a", Type: "json[]"}, {Name: "b", Type: "jsonb"}, {Name: "n", Type: "integer"}})
	got, _, err := BuildSelect(d, RowQuery{ObjRef: ObjRef{Name: "t"}, Sort: []Sort{{Column: "j", Desc: true}, {Column: "a"}, {Column: "b"}, {Column: "n", Desc: true}}, Key: []string{"id"}, Limit: 5}, nil)
	if want := `SELECT * FROM "t" ORDER BY CAST("j" AS TEXT) DESC, CAST("a" AS TEXT), "b", "n" DESC, "id" DESC LIMIT 5`; err != nil || got != want {
		t.Errorf("%s %v, want %s", got, err, want)
	}
}
