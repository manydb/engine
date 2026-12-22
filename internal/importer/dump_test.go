package importer

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/guard"
)

// dumpSession is a session on MANYDB_TEST_URL_MYSQL (MySQL or MariaDB) and a prefix for the names of a test's tables.
func dumpSession(t *testing.T) (db.Session, string) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
	}
	url := os.Getenv("MANYDB_TEST_URL_MYSQL")
	if url == "" {
		url = "mysql://manydb:manydb@127.0.0.1:53306/manydb"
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
