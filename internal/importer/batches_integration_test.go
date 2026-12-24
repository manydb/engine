package importer

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

func openURL(t *testing.T, env, url string) (db.Session, string) {
	t.Helper()
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1")
	}
	if u := os.Getenv(env); u != "" {
		url = u
	}
	c, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.Lookup(c.Driver)
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Open(context.Background(), c, nil)
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, c.Driver
}

// TestIntegrationClickHouseImportWritesFewParts: a data part for every row is what the server cannot keep up with (#604).
func TestIntegrationClickHouseImportWritesFewParts(t *testing.T) {
	s, driver := openURL(t, "MANYDB_TEST_URL_CLICKHOUSE", "clickhouse://manydb:manydb@127.0.0.1:59000/manydb")
	name := fmt.Sprintf("import_parts_%d", rand.IntN(1e9))
	query(t, s, "CREATE TABLE "+name+" (id Int32, name String, email String, amount Decimal(12,2), note String, created DateTime) ENGINE = MergeTree ORDER BY id")
	defer s.Exec(context.Background(), "DROP TABLE "+name, 0)
	row := func(i int) string {
		return fmt.Sprintf(`%d,Name %d,user%d@example.com,%d.25,"a note, about row %d",2024-01-02 03:04:05`, i, i, i, i%1000, i)
	}
	o := Options{Source: "csv", Header: true, Driver: driver, Table: db.ObjRef{Name: name}}
	header := "id,name,email,amount,note,created"
	start := time.Now()
	if err := Run(context.Background(), s, strings.NewReader(lines(header, 10_000, row)), o, nil); err != nil {
		t.Fatal(err)
	}
	took := time.Since(start)
	query(t, s, "SYSTEM FLUSH LOGS")
	parts := db.FormatValue(query(t, s, "SELECT count() FROM system.part_log WHERE event_type = 'NewPart' AND table = '"+name+"'").Rows[0][0])
	t.Logf("10,000 rows: %s, %s parts", took, parts)
	if parts != "1" {
		t.Errorf("%s data parts for 10,000 rows", parts)
	}
	if got := db.FormatValue(query(t, s, "SELECT countIf(name = concat('Name ', toString(id)) AND note = concat('a note, about row ', toString(id))) FROM "+name).Rows[0][0]); got != "10000" {
		t.Errorf("%s right rows", got)
	}
	err := Run(context.Background(), s, strings.NewReader(lines(header, 10_300, failing(10_201, "10201,bad,x,abc,n,2024-01-02 03:04:05", "%d,n,x,1,n,2024-01-02 03:04:05"))), o, nil)
	for _, w := range []string{"rows 10001-10300", "statement 201 of 300", "'abc'", "processed 10000 rows"} {
		if err == nil || !strings.Contains(err.Error(), w) {
			t.Errorf("no %q in %v", w, err)
		}
	}
	if got := db.FormatValue(query(t, s, "SELECT count() FROM "+name).Rows[0][0]); got != "20000" { // as the message says
		t.Errorf("%s rows after the failed import", got)
	}
}
