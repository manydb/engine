package importer

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// counting is a session that counts the statements it is given.
type counting struct {
	db.Session
	n *int
}

func (c counting) Pin(ctx context.Context) (db.Session, error) {
	p, err := c.Session.(db.Pinner).Pin(ctx)
	return counting{p, c.n}, err
}

func (c counting) Apply(ctx context.Context, stmts []db.Statement) error {
	*c.n += len(stmts)
	return c.Session.Apply(ctx, stmts)
}

func openSQLite(t testing.TB) db.Session {
	d, err := db.Lookup(config.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Open(context.Background(), config.Connection{Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "t.db")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// TestManyRowsToAStatement: an import does not send a statement for every row (#333).
func TestManyRowsToAStatement(t *testing.T) {
	s, n := openSQLite(t), 0
	query(t, s, "CREATE TABLE t (id INTEGER PRIMARY KEY, v TEXT)")
	var b strings.Builder
	b.WriteString("id,v\n")
	for i := range 1000 {
		fmt.Fprintf(&b, "%d,v%d\n", i, i)
	}
	o := Options{Source: "csv", Header: true, Table: db.ObjRef{Name: "t"}, Driver: config.SQLite}
	if err := Run(context.Background(), counting{s, &n}, strings.NewReader(b.String()), o, nil); err != nil {
		t.Fatal(err)
	}
	if got := db.FormatValue(query(t, s, "SELECT COUNT(*) || ' ' || SUM(v = 'v' || id) FROM t").Rows[0][0]); got != "1000 1000" {
		t.Errorf("rows and right rows: %s", got)
	}
	if n > 20 {
		t.Errorf("%d statements for 1000 rows", n)
	}
}

// lines is a csv file of n rows; row(i) counts from 1.
func lines(header string, n int, row func(i int) string) string {
	var b strings.Builder
	b.WriteString(header + "\n")
	for i := 1; i <= n; i++ {
		b.WriteString(row(i) + "\n")
	}
	return b.String()
}

// BenchmarkImport loads 100,000 rows of 10 columns; MANYDB_BENCH_URL names a server, without it the table is SQLite's.
func BenchmarkImport(b *testing.B) {
	conn := config.Connection{Driver: config.SQLite, Database: filepath.Join(b.TempDir(), "t.db")}
	if url := os.Getenv("MANYDB_BENCH_URL"); url != "" {
		var err error
		if conn, err = config.ParseURL(url); err != nil {
			b.Fatal(err)
		}
	}
	d, err := db.Lookup(conn.Driver)
	if err != nil {
		b.Fatal(err)
	}
	s, err := d.Open(context.Background(), conn, nil)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	const rows = 100_000
	in := lines("id,name,email,city,n,price,ok,day,note,code", rows, func(i int) string {
		return fmt.Sprintf("%d,Name %d,user%d@example.com,City %d,%d,%d.25,%d,2024-01-%02d,a note about row %d,C%06d", i, i, i, i%500, i*7, i%1000, i%2, i%28+1, i, i)
	})
	o := Options{Source: "csv", Header: true, Driver: conn.Driver, Table: db.ObjRef{Schema: s.CurrentSchema(), Name: "many_bench", Kind: db.KindTable}}
	defer s.Exec(context.Background(), "DROP TABLE many_bench", 0)
	for range b.N {
		b.StopTimer()
		s.Exec(context.Background(), "DROP TABLE many_bench", 0)
		if _, err := s.Exec(context.Background(), "CREATE TABLE many_bench (id int PRIMARY KEY, name varchar(50), email varchar(80), city varchar(50), n int, price decimal(10,2), ok int, day date, note varchar(200), code varchar(10))", 0); err != nil {
			b.Fatal(err)
		}
		b.StartTimer()
		if err := Run(context.Background(), s, strings.NewReader(in), o, nil); err != nil {
			b.Fatal(err)
		}
	}
	b.ReportMetric(rows*float64(b.N)/b.Elapsed().Seconds(), "rows/s")
}
