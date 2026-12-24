package tools

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/cassandra"
)

// After the plan ran, FROM holds the rows of TO and a second diff is empty: for a simple key, for clustering and static columns
// with partitions that have nothing else, and for a plan that is too long for one batch.
func TestCQLDiffOnServer(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
	}
	ctx := context.Background()
	url := os.Getenv("MANYDB_TEST_URL_CASSANDRA")
	if url == "" {
		url = "cassandra://manydb:manydb@127.0.0.1:59042"
	}
	conn, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.Lookup(conn.Driver)
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Open(ctx, conn, nil)
	if err != nil {
		t.Skip(err)
	}
	defer s.Close()
	const space = "manydb_it_cqldiff"
	if _, err = s.Exec(ctx, "CREATE KEYSPACE IF NOT EXISTS "+space+" WITH replication = {'class': 'SimpleStrategy', 'replication_factor': 1}", 0); err != nil {
		t.Fatal(err)
	}
	defer s.Exec(ctx, "DROP KEYSPACE "+space, 0)
	if err = s.UseDatabase(ctx, space); err != nil {
		t.Fatal(err)
	}
	many := func(table string, from, to int) (out string) {
		for i := from; i < to; i++ {
			out += fmt.Sprintf("INSERT INTO %s (id, v, m, d) VALUES (%d, 'v%d', {'a': %d}, 1.50); ", table, i, i%7, i)
		}
		return out
	}
	for name, c := range map[string]struct{ columns, from, to string }{
		"simple key": {"(id int PRIMARY KEY, v text, m map<text, int>, d decimal)", many("%[1]s", 0, 90) + "INSERT INTO %[1]s (id, v) VALUES (500, 'x');", many("%[1]s", 30, 160) + "INSERT INTO %[1]s (id) VALUES (500);"},
		"static": {"(p text, c timestamp, s text STATIC, z int STATIC, v blob, PRIMARY KEY (p, c))",
			`INSERT INTO %[1]s (p, c, s, z, v) VALUES ('both', 1, 'old', 1, 0x01); INSERT INTO %[1]s (p, c, v) VALUES ('both', 2, 0x02); INSERT INTO %[1]s (p, s) VALUES ('fill', 'gone'); INSERT INTO %[1]s (p, c, s) VALUES ('from', 1, 's'); INSERT INTO %[1]s (p, z) VALUES ('from only static', 1); UPDATE %[1]s SET v = 0x05 WHERE p = 'made by update' AND c = 1;`,
			`INSERT INTO %[1]s (p, c, s, v) VALUES ('both', 1, 'new', 0x01); INSERT INTO %[1]s (p, c, v) VALUES ('both', 3, 0x03); INSERT INTO %[1]s (p, c, v) VALUES ('fill', 1, 0x01); INSERT INTO %[1]s (p, c, s, v) VALUES ('to', 1, 't', 0x00); INSERT INTO %[1]s (p, z) VALUES ('to only static', 7); INSERT INTO %[1]s (p, c) VALUES ('made by update', 1);`},
	} {
		t.Run(name, func(t *testing.T) {
			from := fmt.Sprintf("diff_%d", rand.IntN(1e9))
			to := from + "_to"
			defer func() {
				s.Exec(ctx, "DROP TABLE IF EXISTS "+from, 0)
				s.Exec(ctx, "DROP TABLE IF EXISTS "+to, 0)
			}()
			for table, fill := range map[string]string{from: c.from, to: c.to} {
				for _, st := range db.Split("cql", "CREATE TABLE "+table+" "+c.columns+"; "+fmt.Sprintf(fill, table)) {
					if _, err := s.Exec(ctx, st.Text, 0); err != nil {
						t.Fatalf("%s: %v", st.Text, err)
					}
				}
			}
			diff := func() ([]db.Change, string, string) {
				ref := func(n string) db.ObjRef { return db.ObjRef{Name: n, Kind: db.KindTable} }
				fc, err := s.Columns(ctx, ref(from))
				if err != nil {
					t.Fatal(err)
				}
				tc, err := s.Columns(ctx, ref(to))
				if err != nil {
					t.Fatal(err)
				}
				key, cols, err := DiffColumns("cql", fc, tc, nil)
				if err != nil {
					t.Fatal(err)
				}
				read := func(n string) (*db.Result, string) {
					r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref(n), Sort: DiffSort("cql", key), Columns: cols, Limit: 1000})
					if err != nil {
						t.Fatal(err)
					}
					return r, fmt.Sprint(r.Rows)
				}
				a, x := read(from)
				b, y := read(to)
				changes, _, err := DataDiffChecked(a, b, key, "cql", fc)
				if err != nil {
					t.Fatal(err)
				}
				for i := range changes {
					changes[i].ObjRef = ref(from)
				}
				return changes, x, y
			}
			changes, _, _ := diff()
			stmts, err := s.Plan(changes)
			if err != nil {
				t.Fatal(err)
			}
			if del := slices.IndexFunc(stmts, func(st db.Statement) bool { return strings.HasPrefix(st.Text, "DELETE") }); del < 1 || slices.ContainsFunc(stmts[del:], func(st db.Statement) bool { return !strings.HasPrefix(st.Text, "DELETE") }) {
				t.Errorf("deletes do not go last: %d", del)
			}
			if len(stmts) < 30 {
				for _, st := range stmts {
					t.Log(st.Shown())
				}
			}
			if err := s.Apply(ctx, stmts); err != nil {
				t.Fatal(err)
			}
			if again, x, y := diff(); len(again) != 0 || x != y {
				t.Errorf("still %+v\n%s\n%s", again, x, y)
			}
		})
	}
}
