package mariadb

import (
	"context"
	"fmt"
	"testing"

	"manydb/internal/db"
)

// MariaDB keeps JSON as text and has no CAST(… AS JSON): a filter compares the text its cells show.
func TestIntegrationJSONFilter(t *testing.T) {
	s, ctx := open(t), context.Background()
	name := temp(t, s, "TABLE")
	exec(t, s, "CREATE TABLE "+q(name)+" (id int PRIMARY KEY, j JSON)")
	exec(t, s, "INSERT INTO "+q(name)+` VALUES (1, '{"a": 1}'), (2, '"abc"'), (3, '5'), (4, '{"a": 1, "b": 2}'), (5, NULL)`)
	for _, c := range []struct{ op, val, want string }{
		{"=", `{"a": 1}`, "[1]"}, {"<>", `{"a": 1}`, "[2 3 4]"}, {"IN", `'{"a": 1, "b": 2}', 5`, "[3 4]"}, {"NOT IN", "5", "[1 2 4]"}, {"=", `"abc"`, "[2]"}, {"Contains", "abc", "[2]"},
	} {
		res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref(name), Sort: []db.Sort{{Column: "id"}}, Limit: 50, Filters: db.FilterSet{Filters: []db.Filter{{Column: "j", Op: c.op, Value: c.val, Enabled: true}}}})
		if err != nil {
			t.Errorf("%s %s: %v", c.op, c.val, err)
			continue
		}
		got := []any{}
		for _, r := range res.Rows {
			got = append(got, r[0])
		}
		if fmt.Sprint(got) != c.want {
			t.Errorf("%s %s: rows %v, want %s", c.op, c.val, got, c.want)
		}
	}
}
