package db

import (
	"reflect"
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
