package db_test

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/clickhouse"
	_ "manydb/internal/db/duckdb"
	_ "manydb/internal/db/mongo"
	_ "manydb/internal/db/redis"
	_ "manydb/internal/db/sqlite"
)

func openFor(t *testing.T, driver, url string) db.Session {
	t.Helper()
	c := config.Connection{Name: "t", Driver: driver, Database: filepath.Join(t.TempDir(), "t.db")}
	if url != "" {
		if os.Getenv("MANYDB_INTEGRATION") != "1" {
			t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
		}
		if u := os.Getenv("MANYDB_TEST_URL_" + strings.ToUpper(driver)); u != "" {
			url = u
		}
		var err error
		if c, err = config.ParseURL(url); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := exec.LookPath("duckdb"); driver == config.DuckDB && err != nil {
		t.Skip("the duckdb command-line tool is not installed")
	}
	d, err := db.Lookup(c.Driver)
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Open(context.Background(), c, nil)
	if err != nil {
		if url == "" { // no server that could be down
			t.Fatal(err)
		}
		t.Skip(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// A value that is stored through a parameter reads back as it was typed: whole from a text column, as the same number from
// a number column.
func TestParameterRoundTrip(t *testing.T) {
	texts := []string{"+4915112345", "+5", "007", "-007", "+007", "-0", "0", "5", "-5", "3.5", "1.10", "3.50", "1.0", "-1.10", "0.5", "0.00001", "0.000986", "0.000000123", "99999999.123456", "1e3", "1E-3", ".5", "5.", "1,000", "1,000.50", "999999999999999", "9223372036854775807", "12345678901234567890123", "NaN", "Infinity", "-Infinity", "true", "FALSE", "2026-01-31", " 5 "}
	numbers := map[string]string{"+5": "5", "007": "7", "-007": "-7", "1.10": "1.1", "3.5": "3.5", "3.50": "3.5", "-1.10": "-1.1", "0.5": "0.5", "-5": "-5", "1.0": "1", "0": "0"}
	ctx, name := context.Background(), fmt.Sprintf("qa_params_%d", rand.IntN(1e9))
	for _, e := range []struct{ driver, url, ddl string }{
		{config.SQLite, "", "(i INTEGER, t TEXT, n NUMERIC)"},
		{config.DuckDB, "", "(i INTEGER, t VARCHAR, n DECIMAL(12,4))"},
		{config.Postgres, "postgresql://manydb:manydb@127.0.0.1:55432/manydb", "(i integer, t text, n numeric)"},
		{config.MySQL, "mysql://manydb:manydb@127.0.0.1:53306/manydb", "(i integer, t text, n decimal(12,4))"},
		{config.ClickHouse, "clickhouse://manydb:manydb@127.0.0.1:59000/manydb", "(i Int32, t String, n Decimal(12,4)) ENGINE = MergeTree ORDER BY i"},
	} {
		t.Run(e.driver, func(t *testing.T) {
			s := openFor(t, e.driver, e.url)
			run := func(q string, vals map[string]string) [][]any {
				t.Helper()
				q, err := db.Bind(q, "colon", vals, s.Caps().Lexer())
				if err != nil {
					t.Fatal(err)
				}
				r, err := s.Exec(ctx, q, 0)
				if err != nil {
					t.Fatalf("%s: %v", q, err)
				}
				return r.Rows
			}
			run("CREATE TABLE "+name+" "+e.ddl, nil)
			defer s.Exec(ctx, "DROP TABLE "+name, 0)
			for i, v := range texts {
				n := "0"
				if _, ok := numbers[v]; ok {
					n = v
				}
				run("INSERT INTO "+name+" (i, t, n) VALUES (:i, :v, :n)", map[string]string{"i": fmt.Sprint(i), "v": v, "n": n})
			}
			for i, r := range run("SELECT t, n FROM "+name+" ORDER BY i", nil) {
				if got := db.FormatValue(r[0]); got != texts[i] {
					t.Errorf("%q in a text column reads %q", texts[i], got)
				}
				n := db.FormatValue(r[1])
				if strings.Contains(n, ".") {
					n = strings.TrimSuffix(strings.TrimRight(n, "0"), ".")
				}
				if want, ok := numbers[texts[i]]; ok && n != want {
					t.Errorf("%q in a number column reads %q", texts[i], n)
				}
			}
			found := []string{"+4915112345", "007"} // and is found again
			if e.driver == config.SQLite || e.driver == config.ClickHouse || e.driver == config.Postgres {
				found = append(found, "1.10")
			}
			if e.driver == config.Postgres {
				found = append(found, "3.5", "5", "-5")
			}
			for _, v := range found {
				if r := run("SELECT t FROM "+name+" WHERE t = :v", map[string]string{"v": v}); len(r) != 1 || db.FormatValue(r[0][0]) != v {
					t.Errorf("t = %s finds %v", v, r)
				}
			}
			if r := run("SELECT count(*) FROM "+name+" WHERE n = :v", map[string]string{"v": "3.5"}); db.FormatValue(r[0][0]) != "2" {
				t.Errorf("n = 3.5: %v", r)
			}
			if r := run("SELECT count(*) FROM (SELECT SUM(n) AS s FROM "+name+" WHERE t IN ('1.10', '3.50')) q WHERE s * 1 > :v", map[string]string{"v": "4.50"}); db.FormatValue(r[0][0]) != "1" {
				t.Errorf("1.10 + 3.50 > 4.50: %v", r)
			}
		})
	}
	t.Run("mongodb", func(t *testing.T) {
		s := openFor(t, "mongodb", "mongodb://manydb:manydb@127.0.0.1:57017/manydb?authSource=admin")
		defer s.Exec(ctx, "db."+name+".drop()", 0)
		for _, v := range texts {
			b, err := db.Bind("db."+name+".insertOne({t: :v})", "colon", map[string]string{"v": v}, "mongo")
			if err == nil {
				_, err = s.Exec(ctx, b, 0)
			}
			if err != nil {
				t.Fatalf("%s: %v", b, err)
			}
			b, _ = db.Bind("db."+name+".find({t: :v}, {_id: 0, t: 1})", "colon", map[string]string{"v": v}, "mongo")
			if r, err := s.Exec(ctx, b, 0); err != nil || len(r.Rows) != 1 || db.FormatValue(r.Rows[0][0]) != v {
				t.Errorf("%s: %+v %v", b, r, err)
			}
		}
	})
	t.Run("redis", func(t *testing.T) {
		s := openFor(t, "redis", "redis://:manydb@127.0.0.1:56379/0")
		defer s.Exec(ctx, "DEL "+name, 0)
		for _, v := range texts {
			b, err := db.Bind("SET "+name+" :v", "colon", map[string]string{"v": v}, "redis")
			if err == nil {
				_, err = s.Exec(ctx, b, 0)
			}
			if err != nil {
				t.Fatalf("%s: %v", b, err)
			}
			if r, err := s.Exec(ctx, "GET "+name, 0); err != nil || db.FormatValue(r.Rows[0][len(r.Rows[0])-1]) != v {
				t.Errorf("%s: %+v %v", b, r, err)
			}
		}
	})
}
