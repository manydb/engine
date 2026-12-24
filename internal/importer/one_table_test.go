package importer

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/cockroach"
	"manydb/internal/export"
)

// TestStructureFileKeepsToOneTable: an SQL file with DROP, CREATE and INSERT is about one table, whichever schema or database is
// open: a table of the same name there keeps its rows (#891).
func TestStructureFileKeepsToOneTable(t *testing.T) {
	const schema, database = "SCHEMA ", "DATABASE "
	fk := []string{"CREATE TABLE P (id int PRIMARY KEY)", "CREATE TABLE T (id int PRIMARY KEY, p int, FOREIGN KEY (p) REFERENCES P (id))", "CREATE INDEX T_i ON T (p)", "INSERT INTO P VALUES (%d)", "INSERT INTO T VALUES (%d, %[1]d), (%[1]d0, NULL)"}
	for _, c := range []struct {
		name, url, place string
		make             []string
	}{
		{"postgres", "postgresql://manydb:manydb@127.0.0.1:55432/manydb", schema, append([]string{"CREATE SEQUENCE Q"}, append(fk[:1:1], append([]string{"CREATE TABLE T (id serial PRIMARY KEY, p int REFERENCES P (id), q int DEFAULT nextval('Q'))"}, "CREATE INDEX T_i ON T (p)", "INSERT INTO P VALUES (%d)", "INSERT INTO T (id, p) VALUES (%d, %[1]d), (%[1]d0, NULL)")...)...)},
		{"cockroachdb", "cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable", schema, fk},
		{"mysql", "mysql://root:root@127.0.0.1:53306/manydb", database, fk},
		{"mariadb", "mariadb://root:root@127.0.0.1:53307/manydb", database, append([]string{"CREATE SEQUENCE Q"}, append(fk[:1:1], append([]string{"CREATE TABLE T (id int PRIMARY KEY, p int, q int DEFAULT nextval(Q), FOREIGN KEY (p) REFERENCES P (id))"}, "INSERT INTO P VALUES (%d)", "INSERT INTO T (id, p) VALUES (%d, %[1]d), (%[1]d0, NULL)")...)...)},
		{"clickhouse", "clickhouse://manydb:manydb@127.0.0.1:59000/manydb", database, []string{"CREATE TABLE T (id Int64, p Int64) ENGINE = MergeTree ORDER BY id", "INSERT INTO T VALUES (%d, 1), (%[1]d0, 2)"}},
		{"duckdb", "", schema, fk},
		{"mssql", "sqlserver://sa:Manydb_1234@127.0.0.1:51433/master", schema, fk},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			var s db.Session
			if c.url != "" {
				s, _ = openURL(t, "MANYDB_TEST_URL_"+strings.ToUpper(strings.TrimSuffix(c.name, "db")), c.url)
			} else {
				if _, err := exec.LookPath("duckdb"); err != nil {
					t.Skip("the duckdb command-line tool is not installed")
				}
				d, _ := db.Lookup(config.DuckDB)
				var err error
				if s, err = d.Open(ctx, config.Connection{Driver: config.DuckDB, Database: filepath.Join(t.TempDir(), "t.db")}, nil); err != nil {
					t.Fatal(err)
				}
				defer s.Close()
			}
			batch := 0
			if c.name == "cockroachdb" { // a table with a foreign key takes no rows before the transaction that made it ends
				batch = 1
			}
			name := fmt.Sprintf("qa_one_%d", rand.IntN(1e9))
			run := func(q string) *db.Result {
				t.Helper()
				return query(t, s, q)
			}
			q := func(place, text string) string { // T, P, Q in a schema or database
				for _, x := range []string{"T", "P", "Q"} {
					for _, before := range []string{"TABLE ", "INTO ", "FROM ", "ON ", "REFERENCES ", "SEQUENCE ", "nextval(", "nextval('"} {
						for _, after := range []string{" ", ")", "'", ""} {
							if after != "" || strings.HasSuffix(text, before+x) {
								text = strings.ReplaceAll(text, before+x+after, before+place+"."+name+strings.ToLower(x)+after)
							}
						}
					}
				}
				return strings.ReplaceAll(text, "T_i", name+"_i")
			}
			here := s.CurrentSchema()
			if c.place == database {
				here = s.CurrentDatabase()
			}
			there := name + "s"
			run("CREATE " + c.place + there)
			t.Cleanup(func() {
				for _, p := range []string{there, here} {
					for _, x := range []string{"TABLE T", "TABLE P", "SEQUENCE Q"} {
						s.Exec(ctx, q(p, "DROP "+x), 0)
					}
				}
				s.Exec(ctx, "DROP "+c.place+there, 0)
			})
			for i, p := range []string{there, here} {
				for _, x := range c.make {
					if strings.Contains(x, "%") {
						x = fmt.Sprintf(x, 3+i)
					}
					run(q(p, x))
				}
			}
			rows := func(place string) string { return fmt.Sprint(run(q(place, "SELECT * FROM T ORDER BY id")).Rows) }
			want, other := rows(there), rows(here)
			if want == other {
				t.Fatal("the two tables hold the same")
			}
			ref := db.ObjRef{Schema: there, Name: name + "t", Kind: db.KindTable}
			files := map[string]string{}
			write := func(ref db.ObjRef, page bool) string {
				t.Helper()
				o, err := export.ForTable(ctx, s, ref, export.Options{Format: "sql", Dialect: s.Caps().Lexer(), Structure: true, Drop: true})
				if err != nil {
					t.Fatal(err)
				}
				var b bytes.Buffer
				if page {
					res, rerr := s.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 10})
					if rerr != nil {
						t.Fatal(rerr)
					}
					err = export.Write(&b, res, o)
				} else {
					err = export.Table(ctx, s, ref, db.FilterSet{}, o, &b, nil)
				}
				if err != nil {
					t.Fatal(err)
				}
				return b.String()
			}
			files["table"], files["page"] = write(ref, false), write(ref, true)
			for _, kind := range []string{"table", "page"} {
				for _, empty := range []bool{true, false} { // the table is gone, or still there
					if empty {
						run(q(there, "DROP TABLE T"))
					}
					if err := Run(ctx, s, strings.NewReader(files[kind]), Options{Source: "sql", Driver: c.name, Batch: batch}, nil); err != nil {
						t.Fatalf("%s: %v\n%s", kind, err, files[kind])
					}
					if got := rows(there); got != want {
						t.Errorf("%s: %s, want %s\n%s", kind, got, want, files[kind])
					}
					if got := rows(here); got != other {
						t.Errorf("%s: the other table holds %s, it had %s\n%s", kind, got, other, files[kind])
					}
				}
			}
			if s.Caps().ForeignKeys {
				fks, err := s.ForeignKeys(ctx, ref)
				if err != nil || len(fks) != 1 || fks[0].RefTable != name+"p" || fks[0].RefSchema != there && fks[0].RefSchema != "" {
					t.Errorf("foreign key: %+v %v", fks, err)
				}
			}
			// the table of the open schema or database, loaded where the other one is open
			mine := write(db.ObjRef{Schema: map[bool]string{true: here}[c.place == schema], Name: ref.Name, Kind: db.KindTable}, false)
			if n := strings.Count(mine, there); n > 0 {
				t.Errorf("the file of the open table names the other one:\n%s", mine)
			}
			if c.name == "mysql" || c.name == "mariadb" { // names no database at all: it is for whichever is open
				if strings.Contains(mine, "`"+here+"`") {
					t.Errorf("a part of the file names the database:\n%s", mine)
				}
				return
			}
			if c.place == database {
				if err := s.UseDatabase(ctx, there); err != nil {
					t.Fatal(err)
				}
				defer s.UseDatabase(ctx, here)
			} else if set, ok := s.(db.SchemaSetter); ok {
				if err := set.SetSchema(ctx, there); err != nil {
					t.Fatal(err)
				}
				defer set.SetSchema(ctx, here)
			}
			if err := Run(ctx, s, strings.NewReader(mine), Options{Source: "sql", Driver: c.name, Batch: batch}, nil); err != nil {
				t.Fatalf("%v\n%s", err, mine)
			}
			if a, b := rows(there), rows(here); a != want || b != other {
				t.Errorf("loaded elsewhere: %s and %s, want %s and %s\n%s", a, b, want, other, mine)
			}
		})
	}
}
