package importer

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/guard"
)

// dumpSession is a session on MANYDB_TEST_URL_MYSQL (MySQL or MariaDB) and a prefix for the names of a test's tables.
func dumpSession(t *testing.T) (db.Session, string) {
	return dumpSessionOn(t, "MANYDB_TEST_URL_MYSQL", "mysql://manydb:manydb@127.0.0.1:53306/manydb")
}

func dumpSessionOn(t *testing.T, env, url string) (db.Session, string) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
	}
	if v := os.Getenv(env); v != "" {
		url = v
	}
	conn, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.Lookup(conn.Driver)
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Open(context.Background(), conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	conn.Mask = []string{"*.secret"} // the wrapper of a connection with masked columns must pass the pin on
	if s, err = guard.Wrap(s, conn, guard.Options{}); err != nil {
		t.Fatal(err)
	}
	pre := fmt.Sprintf("dump_%d", rand.IntN(1e9))
	t.Cleanup(func() {
		s.Exec(context.Background(), "DROP TABLE IF EXISTS "+pre+"_c, "+pre+"_p", 0)
		s.Close()
	})
	return s, pre
}

func ask(t *testing.T, s db.Session, q string) string {
	t.Helper()
	r, err := s.Exec(context.Background(), q, 1)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(r.Rows[0]...)
}

// A dump that puts nothing back: its settings must hold for all of it and for nothing else.
func dump(pre string) string {
	return strings.ReplaceAll(`SET foreign_key_checks = 0;
SET autocommit = 0;
CREATE TABLE P_c (id int PRIMARY KEY, p int, FOREIGN KEY (p) REFERENCES P_p (id));
INSERT INTO P_c VALUES (1, 99);
INSERT INTO P_c VALUES (2, 99);
CREATE TABLE P_p (id int PRIMARY KEY);
USE information_schema;
`, "P_", pre+"_")
}

func TestIntegrationDumpKeepsItsSettingsToItself(t *testing.T) {
	s, pre := dumpSession(t)
	state := "SELECT CONCAT_WS(' ', @@foreign_key_checks, @@autocommit, DATABASE())"
	want := ask(t, s, state)
	busy := make(chan error, 1)
	err := Run(context.Background(), s, strings.NewReader(dump(pre)), Options{Source: "sql", Batch: 4}, func(p Progress) {
		if p.Err != nil {
			return
		}
		if got := ask(t, s, state); got != want {
			t.Errorf("another tab during the import: %s, want %s", got, want)
		}
		if p.Batches == 1 { // the import must not depend on which pooled connection is free
			go func() {
				_, err := s.Exec(context.Background(), "SELECT SLEEP(1)", 1)
				busy <- err
			}()
			time.Sleep(200 * time.Millisecond)
		}
	})
	if err != nil {
		t.Errorf("import: %v", err)
	}
	if err := <-busy; err != nil {
		t.Error(err)
	}
	if got := ask(t, s, state); got != want {
		t.Errorf("after the import: %s, want %s", got, want)
	}
	if n := ask(t, s, "SELECT COUNT(*) FROM "+pre+"_c"); n != "2" { // autocommit = 0 without a COMMIT: the import said it was done
		t.Errorf("%s rows, want 2", n)
	}
}

func TestIntegrationCancelledDumpLeavesNoSetting(t *testing.T) {
	s, pre := dumpSession(t)
	state := "SELECT CONCAT_WS(' ', @@foreign_key_checks, @@autocommit, DATABASE())"
	want := ask(t, s, state)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := Run(ctx, s, strings.NewReader(dump(pre)), Options{Source: "sql", Batch: 4}, func(Progress) { cancel() })
	if !errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
	if got := ask(t, s, state); got != want {
		t.Errorf("after the cancelled import: %s, want %s", got, want)
	}
	if n := ask(t, s, "SELECT COUNT(*) FROM "+pre+"_c"); n != "1" { // the batch before the cancel stays, as the message says
		t.Errorf("%s rows, want 1", n)
	}
}

// pg_dump empties the search_path; a dump of another tool sets one and leaves it.
func TestIntegrationPostgresDumpKeepsItsSettingsToItself(t *testing.T) {
	s, pre := dumpSessionOn(t, "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb")
	t.Cleanup(func() { s.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+pre+" CASCADE", 0) })
	state := "SELECT current_setting('search_path') || ' ' || current_setting('session_replication_role')"
	want := ask(t, s, state)
	file := strings.ReplaceAll(`CREATE SCHEMA P; SET search_path = P; SET session_replication_role = replica;
CREATE TABLE a (x int);
INSERT INTO a VALUES (1);
INSERT INTO a VALUES ((current_setting('session_replication_role') = 'replica')::int);
`, "P;", pre+";")
	busy := make(chan error, 1)
	err := Run(context.Background(), s, strings.NewReader(file), Options{Source: "sql", Batch: 4}, func(p Progress) {
		if p.Err != nil || p.Batches != 1 {
			return
		}
		if got := ask(t, s, state); got != want {
			t.Errorf("another tab during the import: %s, want %s", got, want)
		}
		go func() { // the import must not depend on which pooled connection is free
			_, err := s.Exec(context.Background(), "SELECT pg_sleep(1)", 1)
			busy <- err
		}()
		time.Sleep(200 * time.Millisecond)
	})
	if err != nil {
		t.Errorf("import: %v", err)
	}
	if err := <-busy; err != nil {
		t.Error(err)
	}
	if got := ask(t, s, state); got != want {
		t.Errorf("after the import: %s, want %s", got, want)
	}
	if n := ask(t, s, "SELECT sum(x) FROM "+pre+".a"); n != "2" {
		t.Errorf("sum %s, want 2", n)
	}
}

// sqliteDump is what sqlite3 .dump writes: the child table can come before its parent.
const sqliteDump = `PRAGMA foreign_keys=OFF;
BEGIN TRANSACTION;
CREATE TABLE c (id INTEGER PRIMARY KEY AUTOINCREMENT, p INTEGER REFERENCES p(id));
INSERT INTO c VALUES(1,7);
INSERT INTO c VALUES(2,7);
CREATE TABLE p (id INTEGER PRIMARY KEY);
INSERT INTO p VALUES(7);
CREATE TABLE IF NOT EXISTS "f_rowid"(rowid INTEGER PRIMARY KEY,nodeno);
CREATE TABLE IF NOT EXISTS "f_node"(nodeno INTEGER PRIMARY KEY,data);
INSERT INTO f_node VALUES(1,zeroblob(820));
CREATE TABLE IF NOT EXISTS "f_parent"(nodeno INTEGER PRIMARY KEY,parentnode);
DELETE FROM sqlite_sequence;
INSERT INTO sqlite_sequence VALUES('c',2);
PRAGMA writable_schema=ON;
INSERT INTO sqlite_schema(type,name,tbl_name,rootpage,sql)VALUES('table','f','f',0,'CREATE VIRTUAL TABLE f USING rtree(id,a,b)');
PRAGMA writable_schema=OFF;
CREATE TRIGGER tr AFTER INSERT ON p BEGIN DELETE FROM c WHERE p = new.id; END;
COMMIT;
`

func sqliteSession(t *testing.T, path string) db.Session {
	d, err := db.Lookup("sqlite")
	if err != nil {
		t.Fatal(err)
	}
	conn := config.Connection{Driver: "sqlite", Database: path, Mask: []string{"*.secret"}}
	s, err := d.Open(context.Background(), conn, nil)
	if err != nil {
		t.Fatal(err)
	}
	if s, err = guard.Wrap(s, conn, guard.Options{}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestSQLiteDump(t *testing.T) {
	for _, path := range []string{filepath.Join(t.TempDir(), "a.db"), ":memory:"} {
		for _, batch := range []int{1, 2, 3, 500} {
			s := sqliteSession(t, path)
			ask(t, s, "SELECT 1")
			for _, x := range []string{"c", "p", "f"} {
				s.Exec(context.Background(), "DROP TABLE IF EXISTS "+x, 0)
			}
			if err := Run(context.Background(), s, strings.NewReader(sqliteDump), Options{Source: "sql", Batch: batch}, nil); err != nil {
				t.Fatalf("%s, batch %d: %v", path, batch, err)
			}
			if got := ask(t, s, "SELECT (SELECT count(*) FROM c) || (SELECT count(*) FROM p) || (SELECT seq FROM sqlite_sequence) || (SELECT count(*) FROM sqlite_schema WHERE name = 'tr')"); got != "2121" {
				t.Errorf("%s, batch %d: %s, want 2121", path, batch, got)
			}
			if got := ask(t, s, "SELECT count(*) FROM f"); got != "0" { // the dump wrote it into sqlite_schema
				t.Errorf("%s, batch %d: %s rows in the virtual table", path, batch, got)
			}
			if got := ask(t, s, "PRAGMA foreign_keys"); got != "1" {
				t.Errorf("%s, batch %d: the dump left foreign_keys = %s", path, batch, got)
			}
		}
	}
}

func TestDumpOneStatementStays(t *testing.T) {
	s := sqliteSession(t, filepath.Join(t.TempDir(), "a.db"))
	err := Run(context.Background(), s, strings.NewReader("CREATE TABLE c (x int NOT NULL); INSERT INTO c VALUES (NULL);"), Options{Source: "sql", Batch: 1}, func(Progress) {})
	if err == nil || !strings.HasSuffix(err.Error(), "(1 statement before the failure was committed and stays)") {
		t.Fatal(err)
	}
}

// The file's own transaction can be longer than a batch: what it takes back is gone, and not counted.
func TestDumpTransactions(t *testing.T) {
	for _, e := range []struct{ name, env, url, begin string }{
		{"sqlite", "", "", "BEGIN IMMEDIATE"},
		{"postgres", "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb", "BEGIN"},
		{"mysql", "MANYDB_TEST_URL_MYSQL", "mysql://manydb:manydb@127.0.0.1:53306/manydb", "START TRANSACTION"},
		{"mssql", "MANYDB_TEST_URL_MSSQL", "sqlserver://sa:Manydb_1234@127.0.0.1:51433/master", "BEGIN TRANSACTION"},
	} {
		t.Run(e.name, func(t *testing.T) {
			var s db.Session
			pre := "a"
			if e.url == "" {
				s = sqliteSession(t, filepath.Join(t.TempDir(), "a.db"))
			} else {
				s, pre = dumpSessionOn(t, e.env, e.url)
			}
			const head = "-- a comment\nCREATE TABLE P_c (x int NOT NULL); INSERT INTO P_c VALUES (0); "
			const four = "B; INSERT INTO P_c VALUES (1); INSERT INTO P_c VALUES (2); INSERT INTO P_c VALUES (3); INSERT INTO P_c VALUES (4); "
			for _, c := range []struct {
				name, file string
				rows       string
				count      int64
				msg        string // "" = no error
			}{
				{"commit", head + four + "COMMIT; INSERT INTO P_c VALUES (5);", "6", 9, ""},
				{"rollback", head + four + "ROLLBACK;", "1", 2, ""},
				{"after a rollback", head + four + "ROLLBACK; INSERT INTO P_c VALUES (5); INSERT INTO P_c VALUES (6);", "3", 4, ""},
				{"error inside", head + four + "INSERT INTO P_c VALUES (NULL); COMMIT;", "1", 2, "its transaction was rolled back; 2 statements before it were committed and stay"},
				{"error after", head + four + "COMMIT; INSERT INTO P_c VALUES (NULL);", "5", 8, "8 statements before the failure were committed and stay"},
				{"no commit", head + four, "1", 2, "without a COMMIT (its transaction was rolled back; 2 statements"},
			} {
				for _, batch := range []int{1, 3, 500} {
					s.Exec(context.Background(), "DROP TABLE IF EXISTS "+pre+"_c", 0)
					var last Progress
					err := Run(context.Background(), s, strings.NewReader(strings.NewReplacer("P_", pre+"_", "B;", e.begin+";").Replace(c.file)), Options{Source: "sql", Batch: batch}, func(p Progress) { last = p })
					if (err == nil) != (c.msg == "") || err != nil && !strings.Contains(err.Error(), c.msg) {
						t.Errorf("%s, batch %d: %v, want %q", c.name, batch, err, c.msg)
					}
					if got := ask(t, s, "SELECT count(*) FROM "+pre+"_c"); got != c.rows {
						t.Errorf("%s, batch %d: %s rows, want %s", c.name, batch, got, c.rows)
					}
					if last.Rows != c.count {
						t.Errorf("%s, batch %d: %d statements counted, want %d", c.name, batch, last.Rows, c.count)
					}
				}
			}
		})
	}
}

// testdata/pg_dump_inserts.sql is an unedited file of pg_dump 16 --inserts: \restrict lines, and values that look like them.
func TestIntegrationPgDumpFile(t *testing.T) {
	file, err := os.ReadFile("testdata/pg_dump_inserts.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, batch := range []int{1, 7, 500} {
		s, _ := dumpSessionOn(t, "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb")
		drop := func() { s.Exec(context.Background(), "DROP SCHEMA IF EXISTS dumped CASCADE", 0) }
		drop()
		err := Run(context.Background(), s, strings.NewReader(string(file)), Options{Source: "sql", Batch: batch}, nil)
		if err != nil {
			t.Fatalf("batch %d: %v", batch, err)
		}
		if got := ask(t, s, `SELECT string_agg(body, '|' ORDER BY id) || '|' || dumped.f() || '|' || (SELECT count(*) FROM dumped.child) FROM dumped.note`); got != "plain|a line\n\\restrict inside\n\\connect too|back\\slash; it's|x\\y|1" {
			t.Errorf("batch %d: %q", batch, got)
		}
		drop()
	}
}

func TestPsqlCommandsInAFile(t *testing.T) {
	f := &fake{dialect: "postgres"}
	err := Run(context.Background(), f, strings.NewReader("\\restrict a1\nSELECT 1;\n\\connect other\nSELECT 2;"), Options{Source: "sql"}, nil)
	if err == nil || !strings.Contains(err.Error(), `\connect is a command of the psql program`) || len(f.applied) != 1 || len(f.applied[0]) != 1 || f.applied[0][0].Text != "SELECT 1" {
		t.Errorf("%v %+v", err, f.applied)
	}
	f = &fake{dialect: "mysql"} // no psql there: the server judges
	if err := Run(context.Background(), f, strings.NewReader("\\restrict a1\nSELECT 1;"), Options{Source: "sql"}, nil); err != nil || !strings.HasPrefix(f.applied[0][0].Text, `\restrict`) {
		t.Errorf("%v %+v", err, f.applied)
	}
	if _, rows, err := Preview(strings.NewReader("\\restrict a1\n\nSELECT 1;\n\\unrestrict a1\n"), Options{Source: "sql"}, 5); err != nil || len(rows) != 1 || rows[0][0] != "SELECT 1" {
		t.Errorf("preview: %q %v", rows, err)
	}
}
