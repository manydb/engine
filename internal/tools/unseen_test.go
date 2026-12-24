package tools

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

func rowsOf(cols string, rows ...[]any) *db.Result {
	r := &db.Result{Rows: rows}
	for _, c := range strings.Fields(cols) {
		r.Columns = append(r.Columns, db.ResultColumn{Name: c})
	}
	return r
}

// Masked values of both sides are the same placeholder: that is not "the same", and it must not be written.
func TestDataDiffSaysWhatIsMasked(t *testing.T) {
	const m = db.Masked
	for _, c := range []struct {
		name     string
		dialect  string
		from, to *db.Result
		changes  int
		left     Unseen
	}{
		{"only the masked column can differ", "postgres", rowsOf("id email a", []any{1, m, 1}), rowsOf("id email a", []any{1, m, 1}), 0, Unseen{Columns: []string{"email"}}},
		{"NULL everywhere is compared", "postgres", rowsOf("id email", []any{1, nil}), rowsOf("id email", []any{1, nil}), 0, Unseen{}},
		{"NULL can be copied", "postgres", rowsOf("id email", []any{1, m}), rowsOf("id email", []any{1, nil}), 1, Unseen{}},
		{"a value over NULL cannot", "postgres", rowsOf("id email a", []any{1, nil, 1}), rowsOf("id email a", []any{1, m, 2}), 1, Unseen{Columns: []string{"email"}, Differ: []string{"email"}}},
		{"no insert with a placeholder, and then no delete", "postgres", rowsOf("id email a", []any{1, m, 1}, []any{2, m, 1}), rowsOf("id email a", []any{1, m, 2}, []any{3, m, 1}), 1, Unseen{Columns: []string{"email"}, Rows: 1, Kept: 1}},
		{"a field of a Redis hash", "redis", rowsOf("field value", []any{"email", m}, []any{"a", "1"}), rowsOf("field value", []any{"email", m}, []any{"a", "2"}), 1, Unseen{Columns: []string{"email"}}},
		{"documents", "mongo", docs(`{"id":1,"email":"` + m + `","p":{"email":"` + m + `","k":1}}`), docs(`{"id":1,"email":"` + m + `","p":{"email":"` + m + `","k":2},"n":1}`), 1, Unseen{Columns: []string{"email", "p.email"}, Differ: []string{"p"}}},
		{"a new document", "mongo", docs(`{"id":1}`), docs(`{"id":2,"l":[{"email":"` + m + `"}]}`), 0, Unseen{Columns: []string{"l.email"}, Rows: 1, Kept: 1}},
	} {
		got, left, err := DataDiffChecked(c.from, c.to, []string{map[bool]string{true: "field", false: "id"}[c.dialect == "redis"]}, c.dialect, nil)
		if err != nil || len(got) != c.changes || !reflect.DeepEqual(left, c.left) {
			t.Errorf("%s: %d changes, left %+v, %v", c.name, len(got), left, err)
		}
		for _, ch := range got {
			if slices.ContainsFunc(ch.Set, func(kv db.KeyVal) bool { return db.HoldsMasked(kv.Val) }) {
				t.Errorf("%s: writes the placeholder: %+v", c.name, ch)
			}
		}
	}
	for _, d := range []string{"postgres", "mongo"} { // the rows would be matched by the placeholder
		side := rowsOf("id email", []any{1, m})
		side.Docs = []string{`{"id":1,"email":"` + m + `"}`}
		if _, _, err := DataDiffChecked(side, side, []string{"email"}, d, nil); err == nil || !strings.Contains(err.Error(), "email is masked") {
			t.Errorf("%s: %v", d, err)
		}
	}
	if _, _, err := DataDiffChecked(rowsOf("email", []any{m}), rowsOf("email", []any{m}), nil, "postgres", nil); err == nil {
		t.Error("a table without a key was matched by its masked column")
	}
	want := []string{"Not compared, because masked on this connection: email. The tables may differ there.",
		"Not in the plan: 1 row that only b has, because masked values cannot be copied. So 2 rows that only a has will not be deleted either."}
	if got := (Unseen{Columns: []string{"email"}, Rows: 1, Kept: 2}).Notes("a", "b"); !slices.Equal(got, want) {
		t.Errorf("%q", got)
	}
}
