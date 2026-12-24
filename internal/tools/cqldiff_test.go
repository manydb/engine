package tools

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

// #801: a data diff asked Cassandra for an order it does not have. What is written has to name rows and partitions as CQL does.
func TestCQLDiff(t *testing.T) {
	cols := []db.Column{{Name: "p", PK: true, Extra: "partition key"}, {Name: "c", PK: true, Extra: "clustering asc"}, {Name: "s", Extra: "static"}, {Name: "v"}}
	show := func(cs []db.Change) (out []string) {
		pairs := func(kv []db.KeyVal) string {
			var s []string
			for _, x := range kv {
				s = append(s, fmt.Sprintf("%s=%v", x.Col, x.Val))
			}
			return strings.Join(s, ",")
		}
		for _, c := range cs {
			out = append(out, map[db.ChangeKind]string{db.Insert: "insert", db.Update: "update", db.Delete: "delete"}[c.Kind]+" "+strings.TrimSpace(pairs(c.Key)+" "+pairs(c.Set)))
		}
		return out
	}
	for _, c := range []struct {
		name     string
		from, to [][]any
		want     []string
		err      string
	}{
		{"any order", [][]any{{1, 1, "s", "a"}, {2, 1, nil, "b"}}, [][]any{{2, 1, nil, "b"}, {1, 1, "s", "a"}}, nil, ""},
		{"the deletes go last", [][]any{{1, 1, nil, "a"}, {1, 2, nil, "b"}}, [][]any{{1, 1, nil, "x"}, {1, 3, nil, "c"}}, []string{"update p=1,c=1 v=x", "insert p=1,c=3,v=c", "delete p=1,c=2"}, ""},
		{"a static value is written once", [][]any{{1, 1, "s", "a"}, {1, 2, "s", "b"}}, [][]any{{1, 1, "z", "a"}, {1, 2, "z", "b"}}, []string{"update p=1 s=z"}, ""},
		{"a new partition", nil, [][]any{{1, 1, "s", "a"}, {2, 1, nil, "a"}}, []string{"insert p=1,s=s", "insert p=1,c=1,v=a", "insert p=2,c=1,v=a"}, ""},
		{"only static values", [][]any{{1, nil, "s", nil}}, [][]any{{1, 1, nil, "a"}, {2, nil, "t", nil}}, []string{"update p=1 s=<nil>", "insert p=2,s=t", "insert p=1,c=1,v=a"}, ""},
		{"a partition that goes takes its static values along", [][]any{{1, 1, "s", "a"}, {1, 2, "s", "b"}, {2, 1, nil, "a"}, {3, nil, "s", nil}}, nil, []string{"delete p=1", "delete p=3", "delete p=2,c=1"}, ""},
		{"a row that keeps only its key", [][]any{{1, 1, nil, "a"}}, [][]any{{1, 1, nil, nil}}, []string{"update p=1,c=1 v=<nil>", "insert p=1,c=1"}, ""},
		{"no key", nil, [][]any{{1, nil, "s", "a"}}, nil, "no value for the primary key column c"},
	} {
		got, _, err := DataDiffChecked(rowsOf("p c s v", c.from...), rowsOf("p c s v", c.to...), []string{"p", "c"}, "cql", cols)
		if !slices.Equal(show(got), c.want) || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: %v\ngot  %q\nwant %q", c.name, err, show(got), c.want)
		}
	}
	one := rowsOf("p c s v", []any{1, 1, nil, 5})
	for name, err := range map[string]error{
		"another key":  errOf(DataDiffChecked(one, one, []string{"v"}, "cql", cols)),
		"missing key":  errOf(DataDiffChecked(rowsOf("p v", []any{1, 5}), rowsOf("p v", []any{1, 5}), []string{"p", "c"}, "cql", cols)),
		"counter":      errOf(DataDiffChecked(one, rowsOf("p c s v", []any{1, 1, nil, 6}), []string{"p", "c"}, "cql", append(slices.Clone(cols[:3]), db.Column{Name: "v", Type: "counter"}))),
		"several rows": errOf(DataDiffChecked(rowsOf("p c v", []any{1, 1, 1}, []any{1, 1, 2}), rowsOf("p c v"), []string{"p", "c"}, "cql", slices.Delete(slices.Clone(cols), 2, 3))),
	} {
		if err == nil {
			t.Errorf("%s: not refused", name)
		}
	}
	if DiffSort("cql", []string{"p"}) != nil || len(DiffSort("postgres", []string{"p", "c"})) != 2 {
		t.Error("the order the tables are read in")
	}
}

func errOf(_ []db.Change, _ Unseen, err error) error { return err }
