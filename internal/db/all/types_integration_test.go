package all

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"

	_ "manydb/internal/db/clickhouse"
	_ "manydb/internal/db/duckdb"
	_ "manydb/internal/db/mariadb"
	_ "manydb/internal/db/mssql"
	_ "manydb/internal/db/mysql"
	_ "manydb/internal/db/oracle"
	_ "manydb/internal/db/postgres"
	_ "manydb/internal/db/redshift"
	_ "manydb/internal/db/sqlite"
	_ "manydb/internal/db/vertica"
)

// The structure editor offers a type only when the engine has it, and a new table starts with a key that holds more
// than a few thousand rows. SQL Server, Oracle, Redshift and Vertica are tried when MANYDB_TEST_URL_MSSQL / _ORACLE / _REDSHIFT / _VERTICA name a server.
func TestOfferedTypesExist(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1")
	}
	for env, url := range map[string]string{
		"POSTGRES": "postgresql://manydb:manydb@127.0.0.1:55432/manydb", "COCKROACH": "cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable",
		"MYSQL": "mysql://manydb:manydb@127.0.0.1:53306/manydb", "MARIADB": "mariadb://manydb:manydb@127.0.0.1:53307/manydb",
		"CLICKHOUSE": "clickhouse://manydb:manydb@127.0.0.1:59000/manydb", "SQLITE": "sqlite://" + t.TempDir() + "/t.db", "DUCKDB": "duckdb://" + t.TempDir() + "/t.duckdb",
		"MSSQL": "", "ORACLE": "", "REDSHIFT": "", "VERTICA": "",
	} {
		if v := os.Getenv("MANYDB_TEST_URL_" + env); v != "" {
			url = v
		}
		if url == "" {
			continue
		}
		t.Run(env, func(t *testing.T) {
			ctx := context.Background()
			c, err := config.ParseURL(url)
			if err != nil {
				t.Fatal(err)
			}
			d, err := db.Lookup(c.Driver)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := exec.LookPath("duckdb"); c.Driver == config.DuckDB && err != nil {
				t.Skip("the duckdb command-line tool is not installed")
			}
			s, err := d.Open(ctx, c, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			types := db.DataTypesOf(s)
			for i, typ := range types {
				if env == "CLICKHOUSE" && typ == "JSON" {
					continue // from ClickHouse 25.3 on; the test server is 24.8, which wants a setting for it
				}
				ref := db.ObjRef{Schema: s.CurrentSchema(), Name: fmt.Sprintf("manydb_test_types_%d", rand.Intn(1e9)), Kind: db.KindTable}
				def := &db.TableDef{Schema: ref.Schema, Name: ref.Name, Columns: []db.Column{{Name: "id", Type: types[0]}, {Name: "c", Type: typ, Nullable: true}}, PrimaryKey: []string{"id"}}
				if i == 0 { // as a new table starts
					def.Columns = def.Columns[:1]
				}
				st, err := s.PlanTable(nil, def)
				if err == nil {
					err = s.Apply(ctx, st)
				}
				if err != nil {
					t.Errorf("%s: %v", typ, err)
					continue
				}
				if st, err = s.PlanAdmin(db.OpDropObject, ref, nil); err == nil {
					err = s.Apply(ctx, st)
				}
				if err != nil {
					t.Errorf("drop %s: %v", typ, err)
				}
			}
		})
	}
}
