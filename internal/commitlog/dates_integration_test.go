package commitlog

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	osexec "os/exec"
	"regexp"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// TestUndoByDateKeys: rows whose key is a date or a time are found again, those of the first and the last years as well (#1053).
func TestUndoByDateKeys(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
	}
	type keys map[string][]string // type -> values
	pg := keys{
		"date":         {"0044-03-15 BC", "0001-01-01", "1969-12-31", "2026-03-08", "9999-12-31", "10000-02-29", "5874897-12-31", "infinity", "-infinity"},
		"timestamp":    {"0044-03-15 01:02:03 BC", "0001-01-01 00:00:00", "0001-01-01 00:00:00.000001", "1969-12-31 23:59:59.999999", "2026-03-08 00:00:00", "2026-03-08 02:30:00", "9999-12-31 23:59:59.999999", "294276-12-31 23:59:59.999999", "infinity"},
		"timestamptz":  {"0044-03-15 01:02:03+00 BC", "0001-01-01 00:00:00+00", "2026-03-08 02:30:00+00", "294276-12-31 23:59:59+00", "-infinity"},
		"time":         {"00:00:00", "23:59:59.999999", "24:00:00"},
		"timetz":       {"00:00:00+05:30", "23:59:59.999999-08"},
		"interval":     {"-1 day", "1 mon 00:00:01"},
		"date[]":       {"{2026-01-02,NULL}", "{0001-01-01}"},
		"timestamp(0)": {"2026-03-08 02:30:00"},
	}
	crdb := keys{"date": pg["date"], "timestamp": {"0001-01-01 00:00:00", "0001-01-01 00:00:00.000001", "1969-12-31 23:59:59.999999", "2026-03-08 02:30:00", "9999-12-31 23:59:59.999999", "294276-12-31 23:59:59.999"},
		"timestamptz": {"0001-01-01 00:00:00+00", "2026-03-08 02:30:00+00"}, "time": pg["time"]}
	my := keys{"date": {"0001-01-01", "1000-01-01", "1969-12-31", "2026-03-08", "9999-12-31"}, "datetime(6)": {"0001-01-01 00:00:00", "0001-01-01 00:00:00.000001", "2026-03-08 00:00:00", "2026-03-08 02:30:00", "9999-12-31 23:59:59.999999"},
		"timestamp(6)": {"1970-01-02 00:00:01", "2026-06-08 02:30:00", "2038-01-10 03:14:07.999999"}, "time(6)": {"-838:59:59", "00:00:00", "838:59:59"}, "year": {"0000", "1901", "2155"}}
	duck := keys{"DATE": {"0044-03-15 (BC)", "0001-01-01", "2026-03-08", "9999-12-31", "10000-01-01", "infinity"}, "TIMESTAMP": {"0001-01-01 00:00:00", "1969-12-31 23:59:59.999999", "2026-03-08 02:30:00", "infinity"},
		"TIMESTAMP_S": {"2026-03-08 02:30:00"}, "TIMESTAMP_NS": {"2026-03-08 02:30:00.123456789"}, "TIMESTAMPTZ": {"0001-01-01 00:00:00+00", "2026-03-08 02:30:00+00"}, "TIME": {"00:00:00", "23:59:59.999999"}}
	for _, c := range []struct {
		name, env, url, text string
		keys                 keys
	}{
		{"postgres", "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb", "text", pg},
		{"cockroach", "MANYDB_TEST_URL_COCKROACH", "cockroachdb://root@127.0.0.1:56257/defaultdb?sslmode=disable", "text", crdb},
		{"mysql", "MANYDB_TEST_URL_MYSQL", "mysql://manydb:manydb@127.0.0.1:53306/manydb", "char", my},
		{"mariadb", "MANYDB_TEST_URL_MARIADB", "mariadb://manydb:manydb@127.0.0.1:53307/manydb", "char", my},
		{"mssql", "MANYDB_TEST_URL_MSSQL", "sqlserver://sa:Manydb_1234@127.0.0.1:51433/master", "varchar(50)", keys{"date": {"0001-01-01", "2026-03-08", "9999-12-31"}, "datetime2": {"0001-01-01 00:00:00", "9999-12-31 23:59:59.9999999"}, "datetime": {"1753-01-01 00:00:00", "2026-03-08 02:30:00.123"}, "time": {"00:00:00", "23:59:59.9999999"}}},
		{"duckdb", "MANYDB_TEST_URL_DUCKDB", "", "VARCHAR", duck},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			conn := config.Connection{Driver: config.DuckDB, Database: t.TempDir() + "/t.duckdb"}
			url := os.Getenv(c.env)
			if url == "" {
				url = c.url
			}
			if url != "" {
				var err error
				if conn, err = config.ParseURL(url); err != nil {
					t.Fatal(err)
				}
			} else if _, err := osexec.LookPath("duckdb"); err != nil {
				t.Skip("the duckdb command-line tool is not installed")
			}
			d, err := db.Lookup(conn.Driver)
			if err != nil {
				t.Fatal(err)
			}
			s, err := d.Open(bg, conn, nil)
			if err != nil {
				if url == "" { // no server that could be down
					t.Fatal(err)
				}
				t.Skipf("%s: %v", c.name, err)
			}
			defer s.Close()
			slow, rounds := c.name == "duckdb" || c.name == "cockroach", 2 // a process for every statement; a second for every catalog read
			if slow {
				rounds = 1
			}
			for typ, values := range c.keys {
				for _, two := range []bool{true, false}[:rounds] { // as a part of the key, and as the whole of it
					t.Run(fmt.Sprintf("%s %v", typ, two), func(t *testing.T) { undoByKey(t, s, typ, c.text, values, two, slow) })
				}
			}
		})
	}
}

var dayRe = regexp.MustCompile(`\{"d":"([^"]*)"\}`)

func undoByKey(t *testing.T, s db.Session, typ, text string, values []string, two, once bool) {
	tbl := fmt.Sprintf("undo_dates_%x", rand.Uint32())
	pk := "k"
	if two {
		pk = "n, k"
	}
	exec(t, s, fmt.Sprintf("CREATE TABLE %s (k %s NOT NULL, n int NOT NULL, c %s NULL, v varchar(20), PRIMARY KEY (%s))", tbl, typ, typ, pk))
	defer s.Exec(bg, "DROP TABLE "+tbl, 0)
	for i, v := range values {
		exec(t, s, fmt.Sprintf("INSERT INTO %s (k, n, c, v) VALUES ('%s', %d, '%s', 'old')", tbl, v, i, v))
	}
	dump := func() string {
		res, err := s.Exec(context.Background(), fmt.Sprintf("SELECT CAST(k AS %s), n, CAST(c AS %s), v FROM %s ORDER BY n", text, text, tbl), 0)
		if err != nil {
			t.Fatal(err)
		}
		return strings.ReplaceAll(fmt.Sprint(res.Rows), "] [", "]\n[")
	}
	before := dump()
	res, err := s.Rows(bg, db.RowQuery{ObjRef: db.ObjRef{Schema: s.CurrentSchema(), Name: tbl}, Sort: []db.Sort{{Column: "n"}}})
	if err != nil {
		t.Fatal(err)
	}
	shifts := 4
	if once {
		shifts = 1
	}
	for shift := range shifts { // every row is changed in each of the four ways, once with a log as it is written now and once with an older one
		var changes []db.Change
		for i, r := range res.Rows {
			id := key("k", r[0])
			if two {
				id = key("k", r[0], "n", r[1])
			}
			switch (i + shift) % 4 {
			case 0:
				changes = append(changes, change(db.Update, tbl, id, key("v", "new", "c", db.Null)))
			case 1:
				changes = append(changes, change(db.Delete, tbl, id, nil))
			case 2: // another row with the same date
				changes = append(changes, change(db.Delete, tbl, id, nil), change(db.Insert, tbl, nil, key("k", r[0], "n", int64(50+i), "v", "again")))
			case 3:
				changes = append(changes, change(db.Update, tbl, id, key("n", int64(70+i))))
			}
		}
		for _, older := range []bool{false, true} {
			e := commit(t, s, changes...)
			if dump() == before {
				t.Fatal("the commit did nothing")
			}
			if older {
				e.Original = dayRe.ReplaceAllString(e.Original, `{"t":"${1}T00:00:00Z"}`)
			}
			cs, warn, err := Undo(bg, s, e)
			if err != nil {
				t.Fatalf("%v\n%s", err, e.Original)
			}
			if w := strings.Join(warn, "\n"); w != "" && !strings.HasPrefix(w, "Only the rows deleted") {
				t.Errorf("older %v: %s", older, w)
			}
			commit(t, s, cs...)
			if got := dump(); got != before {
				t.Fatalf("older %v, undone:\n%s\nwant\n%s", older, got, before)
			}
		}
	}
}
