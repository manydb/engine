package postgres

import (
	"fmt"
	"testing"

	"manydb/internal/db"
)

func TestStructureOfAFileIsSentApart(t *testing.T) {
	for _, c := range []struct {
		want  string
		stmts []string
	}{
		{"[1]", []string{"INSERT 1"}},
		{"[2 2 1]", []string{"DROP TABLE IF EXISTS t", "-- t\n/* x */ create table t (p int references p (id))", "INSERT INTO t VALUES (1)", "INSERT INTO t VALUES (2)", "ALTER TABLE t ADD FOREIGN KEY (p) REFERENCES p (id)"}},
		{"[2]", []string{"-- CREATE\nSET a = 1", "INSERT INTO t VALUES ('CREATE')"}},
	} {
		var in []db.Statement
		for _, s := range c.stmts {
			in = append(in, db.Statement{Text: s})
		}
		var got []int
		for _, p := range crdbStructureApart(in) {
			got = append(got, len(p))
		}
		if fmt.Sprint(got) != c.want {
			t.Errorf("%q: %v, want %s", c.stmts, got, c.want)
		}
	}
}
