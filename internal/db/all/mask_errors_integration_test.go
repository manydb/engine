package all

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/guard"
)

// #961: no engine shows a masked value in the text of an error or in what a statement prints, and a wrong name is still told.
func TestIntegrationErrorsKeepMask(t *testing.T) {
	const from = " FROM (SELECT 'ann@x.io' AS email) u"
	for _, c := range []struct {
		name, url     string
		quotes, typos []string // statements whose answer holds the address; whose error is about a name
	}{
		{"postgres", "postgresql://manydb:manydb@127.0.0.1:55432/manydb", []string{"SELECT email::int" + from, "SELECT email::regclass" + from,
			"DO $$ BEGIN RAISE NOTICE '%', (SELECT email" + from + "); END $$", "DO $$ BEGIN RAISE EXCEPTION '%', (SELECT email" + from + ") USING ERRCODE = '42601'; END $$"}, []string{"SELECT emial, email" + from}},
		{"mysql", "mysql://manydb:manydb@127.0.0.1:53306/manydb", []string{"SELECT uuid_to_bin(email)" + from}, []string{"SELECT emial, email" + from}},
		{"mariadb", "mariadb://manydb:manydb@127.0.0.1:53307/manydb", []string{"BEGIN NOT ATOMIC DECLARE e varchar(99); SELECT email INTO e" + from + "; SIGNAL SQLSTATE '45000' SET MYSQL_ERRNO = 1054, MESSAGE_TEXT = e; END"}, []string{"SELECT emial, email" + from}},
		{"clickhouse", "clickhouse://manydb:manydb@127.0.0.1:59000/manydb", []string{"SELECT toInt32(email)" + from}, []string{"SELECT emial, email" + from}},
		{"sqlite", "", []string{"SELECT json_extract('{}', email)" + from}, []string{"SELECT emial, email" + from}},
		{"duckdb", "", []string{"SELECT email::int" + from}, []string{"SELECT emial, email" + from}},
	} {
		t.Run(c.name, func(t *testing.T) {
			conn := config.Connection{Name: "t", Driver: c.name, Database: t.TempDir() + "/t.db"}
			if c.url != "" {
				if os.Getenv("MANYDB_INTEGRATION") != "1" {
					t.Skip("set MANYDB_INTEGRATION=1")
				}
				var err error
				if conn, err = config.ParseURL(c.url); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := exec.LookPath("duckdb"); c.name == config.DuckDB && err != nil {
				t.Skip("the duckdb command-line tool is not installed")
			}
			d, err := db.Lookup(conn.Driver)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := d.Open(context.Background(), conn, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			conn.Mask = []string{"email"}
			s, err := guard.Wrap(raw, conn, guard.Options{})
			if err != nil {
				t.Fatal(err)
			}
			said := func(s db.Session, stmt string) string {
				r, err := s.Exec(context.Background(), stmt, 10)
				if err != nil {
					return err.Error()
				}
				return r.Message
			}
			for _, stmt := range c.quotes {
				if got := said(raw, stmt); !strings.Contains(got, "ann@x") {
					t.Errorf("%s: without a mask the server says %q: the test proves nothing", stmt, got)
				}
				if got := said(s, stmt); strings.Contains(got, "ann@") || !strings.Contains(got, "masked column email") {
					t.Errorf("%s: %q", stmt, got)
				}
			}
			for _, stmt := range c.typos {
				if got := said(s, stmt); !strings.Contains(got, "emial") {
					t.Errorf("%s: %q, without a mask %q", stmt, got, said(raw, stmt))
				}
			}
		})
	}
}
