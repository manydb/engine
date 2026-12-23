package dynamodb

import (
	"context"
	"sort"
	"strings"
	"testing"

	"manydb/internal/db"
)

// An attribute can hold a number in one item and a string in the next; a filter finds both, as the grid shows both alike.
func TestFiltersOnListsMixedAndQuotedValues(t *testing.T) {
	s := open(t)
	name := tempTable(t, s, false)
	for id, set := range map[string][2]string{
		"a": {`3`, `["x1",7]`}, "b": {`"3"`, `["7"]`}, "c": {`"34"`, `["it's"]`}, "d": {`true`, `[]`},
	} {
		apply(t, s, db.Change{Kind: db.Insert, ObjRef: ref(name), Set: []db.KeyVal{{Col: "id", Val: db.JSONValue(`"` + id + `"`)},
			{Col: "mix", Val: db.JSONValue(set[0])}, {Col: "l", Val: db.JSONValue(set[1])}, {Col: "q", Val: db.JSONValue(`"it's ` + id + `"`)}, {Col: "m", Val: db.JSONValue(`{"k":1}`)}}})
	}
	find := func(col, op, val string) (string, error) {
		r, err := s.Rows(context.Background(), db.RowQuery{ObjRef: ref(name), Limit: 100, Filters: db.FilterSet{Filters: []db.Filter{{Column: col, Op: op, Value: val, Enabled: true}}}})
		if err != nil {
			return "", err
		}
		at := -1
		for i, c := range r.Columns {
			if c.Name == "id" {
				at = i
			}
		}
		var ids []string
		for _, row := range r.Rows {
			ids = append(ids, db.FormatValue(row[at]))
		}
		sort.Strings(ids)
		return strings.Join(ids, ""), nil
	}
	for _, c := range [][4]string{
		{"l", "Contains", "x1", "a"}, {"l", "Contains", "7", "ab"}, {"l", "Not contains", "7", "cd"}, {"l", "Contains", "it's", "c"},
		{"mix", "=", "3", "ab"}, {"mix", "<>", "3", "cd"}, {"mix", "IN", "3, 34", "abc"}, {"mix", "NOT IN", "3", "cd"},
		{"mix", "Contains", "3", "bc"}, {"mix", "Has prefix", "3", "bc"},
		{"q", "IN", "'it''s a', 'it''s b'", "ab"}, {"q", "BETWEEN", "it's a AND it's b", "ab"}, {"id", "=", "a", "a"},
	} {
		if got, err := find(c[0], c[1], c[2]); err != nil || got != c[3] {
			t.Errorf("%s %s %s: %q %v, want %q", c[0], c[1], c[2], got, err, c[3])
		}
	}
	if _, err := find("m", "Contains", "k"); err == nil || strings.Contains(err.Error(), "only support Contains") {
		t.Errorf("Contains on a map: %v", err)
	}
}
