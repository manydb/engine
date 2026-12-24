package tools

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/mssql"
	_ "manydb/internal/db/mysql"
	_ "manydb/internal/db/postgres"
	_ "manydb/internal/db/sqlite"
)

// TestDataDiffLeavesOutComputedColumns: the changes can be applied to a table with generated and identity columns, and
// make it equal. SQLite always runs; the servers need MANYDB_INTEGRATION=1.
func TestDataDiffLeavesOutComputedColumns(t *testing.T) {
	for _, e := range []struct{ name, env, url, cols string }{
		{"sqlite", "", "", "id INTEGER PRIMARY KEY, t VARCHAR(9), g VARCHAR(9) GENERATED ALWAYS AS (upper(t)) STORED"},
		{"postgres", "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb", "id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, t text, g text GENERATED ALWAYS AS (upper(t)) STORED"},
		{"mysql", "MANYDB_TEST_URL_MYSQL", "mysql://manydb:manydb@127.0.0.1:53306/manydb", "id int AUTO_INCREMENT PRIMARY KEY, t varchar(9), g varchar(9) AS (upper(t)) STORED"},
		{"mssql", "MANYDB_TEST_URL_MSSQL", "sqlserver://sa:Manydb_1234@127.0.0.1:51433/master", "id int IDENTITY(1,1) PRIMARY KEY, t varchar(9), g AS (upper(t)), rv rowversion"},
	} {
		t.Run(e.name, func(t *testing.T) {
			conn := config.Connection{Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "t.db")}
			if e.url != "" {
				if os.Getenv("MANYDB_INTEGRATION") != "1" {
					t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
				}
				url := os.Getenv(e.env)
				if url == "" {
					url = e.url
				}
				var err error
				if conn, err = config.ParseURL(url); err != nil {
					t.Fatal(err)
				}
			}
			d, err := db.Lookup(conn.Driver)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			s, err := d.Open(ctx, conn, nil)
			if err != nil {
				t.Skipf("%s: %v", e.name, err)
			}
			defer s.Close()
			run := func(q string) *db.Result {
				t.Helper()
				r, err := s.Exec(ctx, q, 0)
				if err != nil {
					t.Fatalf("%s: %v", q, err)
				}
				return r
			}
			a := fmt.Sprintf("diff_%d", rand.IntN(1e9))
			b := a + "_b"
			defer s.Exec(context.Background(), "DROP TABLE "+a, 0)
			defer s.Exec(context.Background(), "DROP TABLE "+b, 0)
			for _, tbl := range []string{a, b} {
				run("CREATE TABLE " + tbl + " (" + e.cols + ")")
			}
			run("INSERT INTO " + a + " (t) VALUES ('old')")
			for _, v := range []string{"new", "gone", "last"} {
				run("INSERT INTO " + b + " (t) VALUES ('" + v + "')")
			}
			run("DELETE FROM " + b + " WHERE t = 'gone'") // so the ids 1 and 3 have to be kept
			ref := db.ObjRef{Schema: s.CurrentSchema(), Name: a, Kind: db.KindTable}
			cols, err := s.Columns(ctx, ref)
			if err != nil {
				t.Fatal(err)
			}
			changes, _, err := DataDiffChecked(run("SELECT * FROM "+a), run("SELECT * FROM "+b), []string{"id"}, s.Caps().Dialect, cols)
			if err != nil {
				t.Fatal(err)
			}
			for i := range changes {
				changes[i].ObjRef = ref
			}
			st, err := s.Plan(changes)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Apply(ctx, st); err != nil {
				t.Fatal(err)
			}
			if got := fmt.Sprint(run("SELECT id, t, g FROM " + a + " ORDER BY id").Rows); got != "[[1 new NEW] [3 last LAST]]" {
				t.Error(got)
			}
		})
	}
}
