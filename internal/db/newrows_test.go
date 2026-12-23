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
		{"no key: a re-run", rows(1, 2), rows(1, 2, 3), nil, true, rows(3)},
		{"no key: a re-run in another order", rows(1, 2, 2), rows(2, 3, 2, 2, 1), nil, true, rows(3, 2)},
		{"no key: a shorter re-run", rows(1, 2), rows(1), nil, true, nil},
		{"a masked key", rows(Masked), rows(Masked), []int{0}, false, rows(Masked)},
		{"a key with NULLs", rows(nil, 1), rows(nil, 1, 2), []int{0}, true, rows(2)},
		{"values that would run together", [][]any{{"a", "bc"}}, [][]any{{"ab", "c"}}, []int{0, 1}, false, [][]any{{"ab", "c"}}},
	} {
		if got, _ := (Grown{}).NewRows(c.old, c.fresh, c.key, c.rerun); fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// A second run without a key brings the rows in another order: what is on screen already comes on one of its later pages.
func TestNewRowsAfterAnotherRun(t *testing.T) {
	var g Grown
	shown := [][]any{{1}, {2}, {2}}
	for _, p := range []struct {
		fresh [][]any
		rerun bool
		want  string
	}{{[][]any{{5}, {2}, {4}, {3}}, true, "[[5] [4] [3]]"}, {[][]any{{1}, {6}}, false, "[[6]]"}, {[][]any{{2}, {2}, {7}}, false, "[[2] [7]]"}, {[][]any{{1}}, false, "[[1]]"}} {
		var got [][]any
		got, g = g.NewRows(shown, p.fresh, nil, p.rerun)
		if fmt.Sprint(got) != p.want {
			t.Fatalf("%v: %v, want %s", p.fresh, got, p.want)
		}
		shown = append(shown, got...)
	}
}

func TestStartsWith(t *testing.T) {
	r := func(ids ...any) (out [][]any) {
		for _, id := range ids {
			out = append(out, []any{id})
		}
		return out
	}
	for _, c := range []struct {
		rows, old [][]any
		want      bool
	}{{r(1, 2, 3), r(1, 2), true}, {r(1), nil, true}, {r(2, 1, 3), r(1, 2), false}, {r(1), r(1, 2), false}, {r(nil), r(""), false}} {
		if got := StartsWith(c.rows, c.old); got != c.want {
			t.Errorf("%v starts with %v: %v", c.rows, c.old, got)
		}
	}
}
