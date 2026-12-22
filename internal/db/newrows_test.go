package db

import (
	"fmt"
	"testing"
)

func TestNewRows(t *testing.T) {
	rows := func(ids ...any) (out [][]any) {
		for _, id := range ids {
			out = append(out, []any{id, "x"})
		}
		return out
	}
	for _, c := range []struct {
		name       string
		old, fresh [][]any
		key        []int
		rerun      bool
		want       [][]any
	}{
		{"a page", rows(1, 2), rows(3, 4), []int{0}, false, rows(3, 4)},
		{"a page that repeats a row", rows(1, 2), rows(2, 3), []int{0}, false, rows(3)},
		{"a re-run", rows(1, 2), rows(1, 2, 3, 4), []int{0}, true, rows(3, 4)},
		{"a re-run with moved, new and deleted rows", rows(1, 2), rows(0, 2, 3, 4), []int{0}, true, rows(0, 3, 4)},
		{"no key: a page", rows(1, 2), rows(2, 3), nil, false, rows(2, 3)},
		{"no key: a re-run", rows(1, 2), rows(0, 2, 3), nil, true, rows(3)},
		{"no key: a shorter re-run", rows(1, 2), rows(1), nil, true, nil},
		{"a masked key", rows(Masked), rows(Masked), []int{0}, false, rows(Masked)},
		{"a key with NULLs", rows(nil, 1), rows(nil, 1, 2), []int{0}, true, rows(2)},
		{"values that would run together", [][]any{{"a", "bc"}}, [][]any{{"ab", "c"}}, []int{0, 1}, false, [][]any{{"ab", "c"}}},
	} {
		if got := NewRows(c.old, c.fresh, c.key, c.rerun); fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
