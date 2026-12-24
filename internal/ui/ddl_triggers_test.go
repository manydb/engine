package ui

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/mariadb"
	_ "manydb/internal/db/mysql"
	_ "manydb/internal/db/postgres"
	_ "manydb/internal/db/sqlite"
)

// #900: the text of the DDL view is a script that runs where the table and what its triggers call do not exist.
func TestDDLWithTriggersRuns(t *testing.T) {
	mysql := []string{"CREATE TABLE T (id int PRIMARY KEY, n int)", "CREATE TRIGGER T_1 BEFORE INSERT ON T FOR EACH ROW BEGIN SET NEW.n = 1;\n-- why\nSET NEW.n = NEW.n + 1; END", "CREATE TRIGGER T_2 BEFORE UPDATE ON T FOR EACH ROW SET NEW.n = 3"}
	for _, c := range []struct {
		driver, url string
		make        []string
		gone        string
	}{
		{config.SQLite, "", []string{"CREATE TABLE T (id INTEGER PRIMARY KEY, n INT)", "CREATE TABLE T_log (id INT)", "CREATE TRIGGER T_1 AFTER INSERT ON T BEGIN\n  INSERT INTO T_log VALUES (NEW.id);\n  DELETE FROM T_log WHERE id < 0;\nEND", "CREATE TRIGGER T_2 AFTER DELETE ON T WHEN OLD.id > 5 BEGIN DELETE FROM T_log; END"}, "DROP TABLE T_log"},
		{config.Postgres, "postgresql://manydb:manydb@127.0.0.1:55432/manydb", []string{"CREATE TABLE T (id int PRIMARY KEY, n int)", "CREATE FUNCTION T_f() RETURNS trigger LANGUAGE plpgsql AS 'BEGIN RETURN NEW; END'", "CREATE TRIGGER T_1 BEFORE INSERT ON T FOR EACH ROW EXECUTE FUNCTION T_f()", "CREATE CONSTRAINT TRIGGER T_2 AFTER UPDATE OF n ON T DEFERRABLE FOR EACH ROW WHEN (NEW.n > 1) EXECUTE FUNCTION T_f('a\nb')"}, "DROP FUNCTION T_f()"},
		{config.MySQL, "mysql://manydb:manydb@127.0.0.1:53306/manydb", mysql, ""},
		{config.MariaDB, "mariadb://manydb:manydb@127.0.0.1:53307/manydb", mysql, ""},
	} {
		t.Run(c.driver, func(t *testing.T) {
			ctx, conn := context.Background(), config.Connection{Driver: c.driver, Database: filepath.Join(t.TempDir(), "t.db")}
			if c.url != "" {
				if os.Getenv("MANYDB_INTEGRATION") != "1" {
					t.Skip("set MANYDB_INTEGRATION=1")
				}
				var err error
				if conn, err = config.ParseURL(c.url); err != nil {
					t.Fatal(err)
				}
			}
			d, err := db.Lookup(conn.Driver)
			if err != nil {
				t.Fatal(err)
			}
			s, err := d.Open(ctx, conn, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			name := fmt.Sprintf("qa_ddl_%d", rand.IntN(1e9))
			defer func() {
				s.Exec(ctx, "DROP TABLE IF EXISTS "+name, 0)
				if c.gone != "" {
					s.Exec(ctx, strings.ReplaceAll(c.gone, "T_", name+"_"), 0)
				}
			}()
			run := func(q string) {
				t.Helper()
				if _, err := s.Exec(ctx, q, 0); err != nil {
					t.Fatalf("%v\n%s", err, q)
				}
			}
			for _, q := range c.make {
				run(strings.NewReplacer("T_", name+"_", "TABLE T ", "TABLE "+name+" ", "ON T ", "ON "+name+" ").Replace(q))
			}
			ref := db.ObjRef{Schema: s.CurrentSchema(), Name: name, Kind: db.KindTable}
			tab := &tableTab{}
			if tab.loaded.trgs, err = s.Triggers(ctx, ref); err != nil || len(tab.loaded.trgs) != 2 {
				t.Fatalf("%+v %v", tab.loaded.trgs, err)
			}
			if tab.ddlBase, err = s.DDL(ctx, ref); err != nil {
				t.Fatal(err)
			}
			tab.composeDDL()
			run("DROP TABLE " + name)
			if c.gone != "" {
				run(strings.ReplaceAll(c.gone, "T_", name+"_"))
			}
			for _, st := range db.Split(s.Caps().Lexer(), tab.ddl) {
				run(st.Text)
			}
			if _, err := s.Rows(ctx, db.RowQuery{ObjRef: ref}); err != nil {
				t.Errorf("the table was not made: %v\n%s", err, tab.ddl)
			}
			if n := strings.Count(tab.ddl, name+"_2"); n != 1 {
				t.Errorf("the second trigger is there %d times:\n%s", n, tab.ddl)
			}
			if c.driver == config.SQLite { // its script makes the triggers too
				if got, _ := s.Triggers(ctx, ref); len(got) != 2 {
					t.Errorf("made again it has %+v", got)
				}
			}
		})
	}
}
