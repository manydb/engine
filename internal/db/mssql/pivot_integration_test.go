package mssql

import (
	"fmt"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/guard"
)

// PIVOT and UNPIVOT make columns of values and values of columns: a masked column must not come out under another name.
func TestIntegrationPivotKeepsMask(t *testing.T) {
	raw := open(t, nil)
	s, err := guard.Wrap(raw, config.Connection{Name: "c", Mask: []string{"email"}}, guard.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"CREATE TABLE u (id int, name varchar(20), email varchar(20))", "INSERT INTO u VALUES (1, 'Ann', 'ann@x.io'), (2, 'Bob', 'bob@x.io')"} {
		if _, err := raw.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	for stmt, shown := range map[string]bool{
		"SELECT * FROM (SELECT id, email FROM u) t PIVOT (MAX(email) FOR id IN ([1], [2])) p":                  false,
		"SELECT * FROM u PIVOT (MAX(email) FOR id IN ([1], [2])) p":                                            false,
		"SELECT [1] AS x FROM (SELECT id, email AS e FROM u) t PIVOT (MAX(e) FOR id IN ([1], [2])) p":          false,
		"SELECT * FROM u UNPIVOT (v FOR n IN (name, email)) p":                                                 false,
		"WITH q AS (SELECT id, email FROM u) SELECT v FROM q UNPIVOT (v FOR n IN ([email])) p":                 false,
		"SELECT 1 AS one; SELECT * FROM (SELECT id, email FROM u) t PIVOT (MAX(email) FOR id IN ([1], [2])) p": false,
		"SELECT * FROM (SELECT id, name FROM u) t PIVOT (MAX(name) FOR id IN ([1], [2])) p":                    true,
		"WITH q(a, n, b) AS (SELECT * FROM u) SELECT [1] FROM q PIVOT (MAX(b) FOR a IN ([1])) p":               false, // #962
		"SELECT * FROM (SELECT * FROM u) t(a, n, b) PIVOT (MAX(b) FOR a IN ([1])) p":                           false,
		"SELECT * FROM (SELECT id, name FROM u) t(a, n) PIVOT (MAX(n) FOR a IN ([1])) p":                       true,
		"SELECT * FROM (SELECT * FROM u) t PIVOT (MAX(name) FOR id IN ([1], [2])) p":                           true, // keeps email as a column, masked by its name
		"SELECT v FROM (SELECT name FROM u) t UNPIVOT (v FOR n IN (name)) p":                                   true,
	} {
		r, err := s.Exec(ctx, stmt, 0)
		if err != nil {
			t.Errorf("%s: %v", stmt, err)
			continue
		}
		text := fmt.Sprint(r.Columns, r.Rows)
		for _, m := range r.More {
			text += fmt.Sprint(m.Columns, m.Rows)
		}
		if strings.Contains(text, "@x.io") {
			t.Errorf("%s shows an address: %s", stmt, text)
		}
		if shown != strings.Contains(text, "Ann") {
			t.Errorf("%s: names shown %v, want %v: %s", stmt, !shown, shown, text)
		}
	}
}
