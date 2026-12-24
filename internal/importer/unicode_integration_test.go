package importer

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/export"
	"manydb/internal/querybuild"
)

// #926: what the program writes out for the user means the same as what it sent: the preview of an edit run again, the
// query of the builder and an export as SQL, for text that is in no code page.
func TestIntegrationUnicodeTextOnSQLServer(t *testing.T) {
	s, _ := openURL(t, "MANYDB_TEST_URL_MSSQL", "sqlserver://sa:Manydb_1234@127.0.0.1:51433/master")
	ctx := context.Background()
	const v, table = "Ünï 日本語 🙂", "qa_fix_big_unicode"
	const ddl = "CREATE TABLE " + table + " (id int PRIMARY KEY, name nvarchar(50))"
	query(t, s, "DROP TABLE IF EXISTS "+table)
	defer s.Exec(ctx, "DROP TABLE IF EXISTS "+table, 0)
	query(t, s, ddl)
	query(t, s, "INSERT INTO "+table+" VALUES (1, 'x'), (2, 'y')")
	ref := db.ObjRef{Schema: s.CurrentSchema(), Name: table, Kind: db.KindTable}
	name := func(step string) {
		t.Helper()
		if r := query(t, s, "SELECT name FROM "+table+" WHERE id = 1"); len(r.Rows) != 1 || r.Rows[0][0] != v {
			t.Errorf("%s: %q", step, r.Rows)
		}
	}
	st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: int64(1)}}, Set: []db.KeyVal{{Col: "name", Val: v}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	name("the edit")
	query(t, s, "UPDATE "+table+" SET name = 'x'")
	query(t, s, st[0].Display)
	name("the preview, run again")

	text, _, err := querybuild.SQL("mssql", querybuild.Query{Tables: []querybuild.Table{{Schema: ref.Schema, Name: table, Alias: "t"}}, Groups: []querybuild.Group{{Filters: []querybuild.Filter{{Table: "t", Name: "name", Op: "=", Value: v}}}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r := query(t, s, text); len(r.Rows) != 1 {
		t.Errorf("%s: %v", text, r.Rows)
	}

	var b bytes.Buffer
	if err := export.Table(ctx, s, ref, db.FilterSet{}, export.Options{Format: "sql", Dialect: "mssql"}, &b, nil); err != nil {
		t.Fatal(err)
	}
	query(t, s, "DROP TABLE "+table)
	query(t, s, ddl)
	if err := Run(ctx, s, strings.NewReader(b.String()), Options{Source: "sql", Driver: "mssql"}, nil); err != nil {
		t.Fatalf("%v\n%s", err, b.String())
	}
	name("the export, loaded into an empty table")
}
