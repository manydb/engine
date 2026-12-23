package clickhouse

import (
	"testing"

	"manydb/internal/db"
)

func TestRestOfKey(t *testing.T) {
	by := func(desc bool, cols ...string) (out []db.Sort) {
		for _, c := range cols {
			out = append(out, db.Sort{Column: c, Desc: desc})
		}
		return
	}
	for _, c := range []struct {
		key  string
		sort []db.Sort
		rest string
		ok   bool
	}{
		{"g, toDate(ts, 'a,b'), `x,y`", by(false, "g"), ", toDate(ts, 'a,b'), `x,y`", true}, {"g, id", by(true, "g"), ", id DESC", true}, {"g, id", by(false, "g", "id"), "", true},
		{"`a b`, id", by(false, "a b"), ", id", true}, {"g, id", by(false, "id"), "", false}, {"g", by(false, "g", "id"), "", false}, {"toDate(ts)", by(false, "ts"), "", false},
		{"g, id DESC", by(false, "g"), "", false}, {"g, id", append(by(false, "g"), by(true, "id")...), "", false}, {"", by(false, "g"), "", false},
	} {
		if rest, ok := restOfKey(c.key, c.sort); ok != c.ok || ok && rest != c.rest {
			t.Errorf("%s by %v: %q %v", c.key, c.sort, rest, ok)
		}
	}
}
