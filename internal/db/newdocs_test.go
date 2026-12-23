package db

import (
	"slices"
	"testing"
)

func TestNewDocs(t *testing.T) {
	res := &Result{Rows: [][]any{{"1"}, {"2"}, {"3"}}, Docs: []string{"a", "b", "c"}}
	if got := NewDocs(res, NewRows([][]any{{"2"}}, res.Rows, []int{0}, true)); !slices.Equal(got, []string{"a", "c"}) {
		t.Errorf("%q", got)
	}
	if got := NewDocs(&Result{Rows: res.Rows}, res.Rows); got != nil {
		t.Errorf("an engine without documents: %q", got)
	}
}
