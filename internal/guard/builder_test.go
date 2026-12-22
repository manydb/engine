package guard

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/sqlite"
	"manydb/internal/querybuild"
)

// What the query builder writes keeps masked columns masked: under an alias, in an aggregate and on a later page.
func TestBuiltQueriesStayMasked(t *testing.T) {
	ctx := context.Background()
	c := config.Connection{Name: "m", Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "m.db"), Mask: []string{"users.email"}}
	d, _ := db.Lookup(c.Driver)
	raw, err := d.Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, s := range []string{"CREATE TABLE users (id integer PRIMARY KEY, email text)", "INSERT INTO users VALUES (1, 'a@x.io'), (2, 'b@x.io')"} {
		if _, err := raw.Exec(ctx, s, 0); err != nil {
			t.Fatal(err)
		}
	}
	s, err := Wrap(raw, c, Options{})
	if err != nil {
		t.Fatal(err)
	}
	q := querybuild.Query{Tables: []querybuild.Table{{Name: "users", Alias: "u"}}, Columns: []querybuild.Column{
		{Table: "u", Name: "id", As: "nr"}, {Table: "u", Name: "email", As: "contact"}, {Table: "u", Name: "email", Agg: "max"}, {Table: "u", Name: "*", Agg: "count"}}}
	text, _, err := querybuild.SQL("sqlite", q, nil)
	if err != nil {
		t.Fatal(err)
	}
	page, ok := db.PageStatement("sqlite", text, 1, 1)
	if !ok {
		t.Fatal("the statement cannot be paged")
	}
	for _, stmt := range []string{text, page} {
		r, err := s.Exec(ctx, stmt, 10)
		if err != nil {
			t.Fatal(err)
		}
		row := r.Rows[0]
		if row[1] != Masked || row[2] != Masked || row[0] == Masked || fmt.Sprint(row[3]) != "1" || strings.Contains(fmt.Sprint(r.Rows), "x.io") {
			t.Errorf("%s\n%v", stmt, r.Rows)
		}
	}
}
