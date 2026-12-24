package mssql

import (
	"fmt"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/guard"
)

// OUTPUT answers with the rows a write touched, FOR JSON and FOR XML with rows as one text: a masked value must come out of neither.
func TestIntegrationOutputAndFoldedRowsKeepMask(t *testing.T) {
	raw := open(t, nil)
	s, err := guard.Wrap(raw, config.Connection{Name: "c", Mask: []string{"email"}}, guard.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"CREATE TABLE u (id int, name varchar(20), email varchar(20), a int)", "INSERT INTO u VALUES (1, 'Ann', 'ann@x.io', 1), (2, 'Bob', 'bob@x.io', 2)"} {
		if _, err := raw.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		stmt string
		name bool // a name shows
	}{
		{"UPDATE u SET a = 8 OUTPUT deleted.email WHERE id = 1", false},
		{"UPDATE u SET a = 8 OUTPUT deleted.name n, deleted.email z WHERE id = 1", true},
		{"UPDATE u SET a = 8 OUTPUT deleted.name n, UPPER(deleted.email) + '!' FROM u WHERE id = 1", true},
		{"UPDATE u SET a = 8 OUTPUT inserted.*, inserted.email + '!', deleted.* WHERE id = 1", true},
		{"INSERT INTO u (id, email, name) OUTPUT inserted.email AS n2, inserted.name VALUES (3, 'cy@x.io', 'Ann')", true},
		{"INSERT INTO u (id, email, name) OUTPUT inserted.email n2, inserted.name n SELECT 4, 'dee@x.io', 'Ann'", true},
		{"DELETE FROM u OUTPUT deleted.email + '!', deleted.name WHERE id = 3", true},
		{"DELETE u OUTPUT CASE WHEN 1 = 1 THEN deleted.email ELSE '' END, deleted.name WHERE id = 4 UPDATE u SET a = 1, name = name", true},
		{"MERGE u AS t USING (SELECT 1 id) AS s ON t.id = s.id WHEN MATCHED THEN UPDATE SET a = 8 OUTPUT inserted.email nm, inserted.name n, $action act;", true},
		{"SELECT id, email AS n, name FROM u FOR JSON PATH", false},
		{"SELECT * FROM u FOR JSON AUTO", false},
		{"SELECT * FROM u FOR XML RAW", false},
		{"SELECT (SELECT u.* FROM u FOR JSON PATH) j", false},
		{"SELECT 1 AS one; SELECT email FROM u FOR XML PATH('')", false},
		{"SELECT id, name, a * 2 b FROM u FOR JSON PATH", true},
		{"SELECT name, count(*) c FROM u GROUP BY name FOR XML PATH('p')", true},
	} {
		r, err := s.Exec(ctx, c.stmt, 0)
		if err != nil {
			t.Errorf("%s: %v", c.stmt, err)
			continue
		}
		text := fmt.Sprint(r.Columns, r.Rows)
		for _, m := range r.More {
			text += fmt.Sprint(m.Columns, m.Rows)
		}
		if strings.Contains(strings.ToLower(text), "@x.io") {
			t.Errorf("%s shows an address: %s", c.stmt, text)
		}
		if c.name != strings.Contains(text, "Ann") {
			t.Errorf("%s: names shown %v, want %v: %s", c.stmt, !c.name, c.name, text)
		}
	}
}
