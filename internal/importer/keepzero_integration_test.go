package importer

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/export"
)

// watched keeps the connection of an import open behind it, to look at what the import left there.
type watched struct {
	db.Session
	pin db.Session
}

type stays struct{ db.Session }

func (stays) Close() error { return nil }

func (w *watched) Pin(ctx context.Context) (s db.Session, err error) {
	w.pin, err = w.Session.(db.Pinner).Pin(ctx)
	return stays{w.pin}, err
}

// TestIntegrationImportKeepsZero: a 0 of the file is a 0 in an AUTO_INCREMENT column, a NULL asks for the next number (#1122).
func TestIntegrationImportKeepsZero(t *testing.T) {
	ctx := context.Background()
	for _, e := range [][3]string{{"mysql", "MANYDB_TEST_URL_MYSQL", "mysql://manydb:manydb@127.0.0.1:53306/manydb"}, {"mariadb", "MANYDB_TEST_URL_MARIADB", "mariadb://manydb:manydb@127.0.0.1:53307/manydb"}} {
		t.Run(e[0], func(t *testing.T) {
			s, driver := openURL(t, e[1], e[2])
			name := fmt.Sprintf("qa8_f_csv0_%d", rand.IntN(1e9))
			query(t, s, "CREATE DATABASE "+name)
			t.Cleanup(func() { s.Exec(ctx, "DROP DATABASE "+name, 0) })
			if err := s.UseDatabase(ctx, name); err != nil {
				t.Fatal(err)
			}
			mode := fmt.Sprint(query(t, s, "SELECT @@SESSION.sql_mode, NULL").Rows)
			table := func(rows string) {
				t.Helper()
				query(t, s, "DROP TABLE IF EXISTS t")
				query(t, s, "CREATE TABLE t (id int AUTO_INCREMENT PRIMARY KEY, n int UNIQUE)")
				if rows != "" {
					query(t, s, "INSERT INTO t VALUES "+rows)
					query(t, s, "UPDATE t SET id = 0 WHERE id = 77")
				}
			}
			// load returns the rows of the table after the import, what it noted and its error
			load := func(in string, o Options) (rows, note string, err error) {
				t.Helper()
				o.Table, o.Driver, o.Header = db.ObjRef{Name: "t", Kind: db.KindTable}, driver, true
				o.Note = func(n string) { note += n + "." }
				w := &watched{Session: s}
				err = Run(ctx, w, strings.NewReader(in), o, nil)
				defer w.pin.Close()
				if got := fmt.Sprint(query(t, w.pin, "SELECT @@SESSION.sql_mode, @manydb_sql_mode").Rows); got != mode {
					t.Errorf("the import's connection has %s, want %s", got, mode)
				}
				return fmt.Sprint(query(t, s, "SELECT id, n FROM t ORDER BY id").Rows), note, err
			}
			const noted = "0 in column id is kept as 0."
			for _, format := range []string{"csv", "json", "parquet"} {
				table("(77, 10), (1, 11), (5, 15)")
				var file bytes.Buffer
				if err := export.Table(ctx, s, db.ObjRef{Name: "t", Kind: db.KindTable}, db.FilterSet{}, export.Options{Format: export.Format(format), Dialect: s.Caps().Lexer()}, &file, nil); err != nil {
					t.Fatal(err)
				}
				table("")
				if rows, note, err := load(file.String(), Options{Source: Source(format)}); err != nil || rows != "[[0 10] [1 11] [5 15]]" || note != noted {
					t.Errorf("%s: %s %q %v", format, rows, note, err)
				}
				query(t, s, "INSERT INTO t (n) VALUES (99)")
				if got := fmt.Sprint(query(t, s, "SELECT id FROM t WHERE n = 99").Rows); got != "[[6]]" {
					t.Errorf("%s: the next number is %s", format, got)
				}
			}
			for _, c := range []struct {
				name, has, in string
				o             Options
				rows, note    string
				fails         []string
			}{
				{name: "an empty key", in: "id,n\n,1\n7,2\n,3\n", o: Options{EmptyIsNull: true}, rows: "[[1 1] [7 2] [8 3]]"},
				// the servers count the 0 as a number they gave
				{name: "a key that is null_as, and a 0", in: "id,n\n-,1\n0,2\n-,3\n", o: Options{NullAs: "-"}, rows: "[[0 2] [1 1] [3 3]]", note: noted},
				{name: "a 0 in another column", in: "id,n\n3,0\n", rows: "[[3 0]]"},
				{name: "no key in the file", in: "n\n0\n", rows: "[[1 0]]"},
				{name: "the 0 is there", has: "(77, 10)", in: "id,n\n4,4\n0,2\n5,5\n", rows: "[[0 10]]", note: noted, fails: []string{"row 2: ", "('0', '2')", "Duplicate entry '0'", "0 in column id is kept as 0", "rolled back"}},
				{name: "a later row fails", in: "id,n\n0,4\n2,2\n3,2\n", rows: "[]", note: noted, fails: []string{"row 3: ", "Duplicate entry '2'"}},
				{name: "a failure without a 0", in: "id,n\n1,4\n2,4\n", rows: "[]", fails: []string{"rows 1-2: statement 2"}},
				{name: "update", has: "(77, 10), (1, 11)", in: "id,n\n0,20\n1,21\n2,22\n", o: Options{OnConflict: "update"}, rows: "[[0 20] [1 21] [2 22]]", note: noted},
				{name: "replace", has: "(77, 10)", in: "id,n\n0,20\n", o: Options{OnConflict: "replace"}, rows: "[[0 20]]", note: noted},
			} {
				table(c.has)
				c.o.Source = "csv"
				rows, note, err := load(c.in, c.o)
				if rows != c.rows || note != c.note || (err != nil) != (c.fails != nil) {
					t.Errorf("%s: %s %q %v", c.name, rows, note, err)
				}
				for _, w := range c.fails {
					if err != nil && !strings.Contains(err.Error(), w) {
						t.Errorf("%s: no %q in %v", c.name, w, err)
					}
				}
			}
			// many rows around it still go in several to a statement
			table("")
			if _, note, err := load(lines("id,n", 1200, func(i int) string { return fmt.Sprintf("%d,%d", i-1, i-1) }), Options{Source: "csv"}); err != nil || note != noted {
				t.Errorf("%q %v", note, err)
			}
			if got := fmt.Sprint(query(t, s, "SELECT COUNT(*), MIN(id), MAX(id), SUM(id = n) FROM t").Rows); got != "[[1200 0 1199 1200]]" {
				t.Errorf("1200 rows: %s", got)
			}
		})
	}
}
