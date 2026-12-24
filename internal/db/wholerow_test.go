package db

import (
	"reflect"
	"slices"
	"testing"
)

func TestWholeRows(t *testing.T) {
	full := &Result{Columns: []ResultColumn{{Name: "id"}, {Name: "hid"}, {Name: "v"}}, Rows: [][]any{
		{int64(1), "a", nil}, {int64(2), "b", "NULL"}, {int64(3), "c", "x"}, {int64(3), "d", "x"}, {int64(4), "e", "y"}, {int64(4), "e", "y"}}}
	rows := [][]any{{"NULL", int64(2), nil}, {nil, int64(1), nil}, {nil, int64(2), nil}, {"x", int64(3), nil}, {"y", int64(4), nil}, {"x", int64(9), nil}}
	// 2 has the word NULL and not a NULL; the two rows 3 differ in hid; the two rows 4 are the same; 9 is gone
	if got := WholeRows([]string{"v", "id", "no such field"}, rows, full); !reflect.DeepEqual(got, []int{1, 0, -1, -1, 5, -1}) {
		t.Errorf("%v", got)
	}
}

func TestEqualFilter(t *testing.T) {
	for _, c := range []struct {
		dialect string
		v       any
		want    Filter
	}{
		{"postgres", int64(7), Filter{Column: RawColumn, Value: `"k" = 7`, Enabled: true}},
		{"mysql", []byte{1, 255}, Filter{Column: RawColumn, Value: "`k` = X'01ff'", Enabled: true}},
		{"postgres", "7", Filter{Column: "k", Op: "=", Value: "7", Enabled: true}},
		{"partiql", int64(7), Filter{Column: "k", Op: "=", Value: "7", Enabled: true}}, // DynamoDB's raw condition is no SQL
	} {
		if got := EqualFilter(c.dialect, KeyVal{Col: "k", Val: c.v}); got != c.want {
			t.Errorf("%s: %+v", c.dialect, got)
		}
	}
}

// #902: SELECT * leaves an INVISIBLE column out, so a whole row is read by name.
func TestWholeColumns(t *testing.T) {
	cols := []Column{{Name: "id"}, {Name: "secret"}}
	if got := WholeColumns(cols); got != nil {
		t.Errorf("%v", got)
	}
	cols[1].Invisible = true
	if got := WholeColumns(cols); !slices.Equal(got, []string{"id", "secret"}) {
		t.Errorf("%v", got)
	}
	// #1095: ClickHouse computes these again, and an EPHEMERAL one cannot be read
	cols = append(cols, Column{Name: "m", Extra: "MATERIALIZED id * 2", Invisible: true}, Column{Name: "e", Extra: "EPHEMERAL 0", Invisible: true})
	if got := WholeColumns(cols); !slices.Equal(got, []string{"id", "secret"}) {
		t.Errorf("%v", got)
	}
	if got := WholeColumns(cols[2:]); got != nil {
		t.Errorf("%v", got)
	}
}
