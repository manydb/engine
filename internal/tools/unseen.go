package tools

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"manydb/internal/db"
)

// Unseen is what a data diff cannot answer or copy, because the connection masks it: both sides read as the placeholder there.
type Unseen struct {
	Columns []string // columns, or fields inside a document, with masked values that were not compared
	Differ  []string // of columns that differ for certain (one side is NULL, or something else inside the value differs)
	Rows    int      // rows that only the second table has: an INSERT would write the placeholder
	Kept    int      // rows that only the first table has, not deleted because of Rows: the one may replace the other
}

func (u *Unseen) add(list *[]string, names ...string) {
	for _, n := range names {
		if !slices.Contains(*list, n) {
			*list = append(*list, n)
		}
	}
}

// Notes says it in sentences, the same in both UIs. from and to are the names of the tables.
func (u Unseen) Notes(from, to string) (out []string) {
	if len(u.Columns) > 0 {
		out = append(out, "Not compared, because masked on this connection: "+strings.Join(u.Columns, ", ")+". The tables may differ there.")
	}
	if len(u.Differ) > 0 {
		out = append(out, "Not in the plan: a difference in "+strings.Join(u.Differ, ", ")+", because masked values cannot be copied.")
	}
	rows := func(n int) string {
		if n == 1 {
			return "1 row"
		}
		return fmt.Sprint(n, " rows")
	}
	if u.Rows > 0 {
		s := "Not in the plan: " + rows(u.Rows) + " that only " + to + " has, because masked values cannot be copied."
		if u.Kept > 0 {
			s += " So " + rows(u.Kept) + " that only " + from + " has will not be deleted either."
		}
		out = append(out, s)
	}
	return out
}

// settle leaves the deletes out when a row could not be added: with another key it may be the same row.
func (u *Unseen) settle(changes []db.Change) []db.Change {
	if u.Rows == 0 {
		return changes
	}
	return slices.DeleteFunc(changes, func(c db.Change) bool {
		if c.Kind == db.Delete {
			u.Kept++
		}
		return c.Kind == db.Delete
	})
}

func errMaskedKey(col string) error {
	return fmt.Errorf("column %s is masked on this connection, so rows cannot be matched by it: name key columns that are not masked", col)
}

// maskedIn names what is masked in v, a cell or the JSON of a field, the value of name: name itself, or the fields inside a document. nil: nothing is.
func maskedIn(name string, v any) (out []string) {
	t, ok := v.(string)
	if !ok || !strings.Contains(t, db.Masked) || !db.HoldsMasked(db.DocValue(t)) {
		return nil
	}
	var doc any
	if t == db.Masked || json.Unmarshal([]byte(t), &doc) != nil {
		return []string{name}
	}
	var walk func(at string, v any)
	walk = func(at string, v any) {
		switch x := v.(type) {
		case string:
			if x == db.Masked && !slices.Contains(out, at) {
				out = append(out, at)
			}
		case []any:
			for _, e := range x {
				walk(at, e)
			}
		case map[string]any:
			for k, e := range x {
				walk(at+"."+k, e)
			}
		}
	}
	walk(name, doc)
	slices.Sort(out)
	return out
}
