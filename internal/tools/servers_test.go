package tools

import (
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/mariadb"
	_ "manydb/internal/db/mssql"
	_ "manydb/internal/db/mysql"
	_ "manydb/internal/db/postgres"
	_ "manydb/internal/db/sqlite"
)

// engines are the servers the tools are tried on, with a table of every common column type, none of them NULL.
// SQLite always runs; the others need MANYDB_INTEGRATION=1.
var engines = []struct{ name, env, url, types string }{
	{"sqlite", "", "", `id INTEGER PRIMARY KEY, a VARCHAR(3) NOT NULL, b BOOLEAN NOT NULL, c DECIMAL(3,2) NOT NULL, d DATETIME NOT NULL, e BLOB NOT NULL, f TEXT NOT NULL, g TEXT GENERATED ALWAYS AS (f || '!') STORED, h NOT NULL`},
	{"postgres", "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb", `id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, a varchar(3) NOT NULL, b char(2) NOT NULL,
		c numeric(3,2) NOT NULL, d int[] NOT NULL, e inet NOT NULL, f bit NOT NULL, g point NOT NULL, h oid NOT NULL, i text GENERATED ALWAYS AS (a || '!') STORED,
		j bit(5) NOT NULL, k varbit(3) NOT NULL, l cidr NOT NULL, m macaddr NOT NULL, n time NOT NULL, o timetz NOT NULL, p date NOT NULL, q timestamptz NOT NULL, r int4range NOT NULL,
		s money NOT NULL, t xml NOT NULL, u tsvector NOT NULL, v bytea NOT NULL, w interval NOT NULL, x box NOT NULL, y polygon NOT NULL, z circle NOT NULL, aa line NOT NULL, ab lseg NOT NULL,
		ac path NOT NULL, ad numeric NOT NULL, ae numeric(20,12) NOT NULL, af smallint NOT NULL, ag "char" NOT NULL, ah uuid NOT NULL, ai jsonb NOT NULL, aj real NOT NULL, ak bool NOT NULL,
		al smallserial, am numeric(4) NOT NULL, an pg_lsn, ao pg_lsn NOT NULL DEFAULT '0/0', ap macaddr8 NOT NULL, aq text[] NOT NULL, ar name NOT NULL`},
	{"mysql", "MANYDB_TEST_URL_MYSQL", "mysql://manydb:manydb@127.0.0.1:53306/manydb", `id int AUTO_INCREMENT PRIMARY KEY, a varchar(3) NOT NULL, b enum('it''s','b') NOT NULL, c set('x','y') NOT NULL, d year NOT NULL,
		e bit(1) NOT NULL, f bit(9) NOT NULL, g decimal(3,2) NOT NULL, h point NOT NULL, i varchar(9) AS (concat(a, '!')) STORED, j char(1) NOT NULL, k time NOT NULL, l tinyint(1) NOT NULL,
		m double NOT NULL, n json NOT NULL, o binary(4) NOT NULL, p varbinary(3) NOT NULL, q blob NOT NULL, r date NOT NULL, s timestamp NOT NULL, t geometry NOT NULL, u polygon NOT NULL,
		v linestring NOT NULL, w tinyint unsigned NOT NULL, x decimal(20,12) NOT NULL, y multipoint, z float(7,4) NOT NULL`},
	{"mariadb", "MANYDB_TEST_URL_MARIADB", "mariadb://manydb:manydb@127.0.0.1:53307/manydb", `id int AUTO_INCREMENT PRIMARY KEY, a varchar(3) NOT NULL, b enum('it''s','b') NOT NULL, d year NOT NULL, e bit(3) NOT NULL,
		f uuid NOT NULL, g inet4 NOT NULL, h inet6 NOT NULL, i varchar(9) AS (concat(a, '!')) STORED, j point NOT NULL, k decimal(3,2) NOT NULL`},
	{"mssql", "MANYDB_TEST_URL_MSSQL", "sqlserver://sa:Manydb_1234@127.0.0.1:51433/master", `id int IDENTITY(1,1) PRIMARY KEY, a varchar(3) NOT NULL, b bit NOT NULL, c decimal(3,2) NOT NULL, d uniqueidentifier NOT NULL, e varbinary(3) NOT NULL,
		f datetime NOT NULL, g time NOT NULL, h datetimeoffset NOT NULL, i AS (a + '!'), j nchar(2) NOT NULL, k money NOT NULL, l smallmoney NOT NULL, m xml NOT NULL, n rowversion, o float(53) NOT NULL, p smalldatetime NOT NULL, q geography, r nvarchar(max) NOT NULL`},
}

func onEngines(t *testing.T, run func(t *testing.T, s db.Session, table, types string)) {
	for _, e := range engines {
		t.Run(e.name, func(t *testing.T) {
			conn := config.Connection{Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "t.db")}
			if e.url != "" {
				if os.Getenv("MANYDB_INTEGRATION") != "1" {
					t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
				}
				url := os.Getenv(e.env)
				if url == "" {
					url = e.url
				}
				var err error
				if conn, err = config.ParseURL(url); err != nil {
					t.Fatal(err)
				}
			}
			d, err := db.Lookup(conn.Driver)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			s, err := d.Open(ctx, conn, nil)
			if err != nil {
				t.Skipf("%s: %v", e.name, err)
			}
			defer s.Close()
			table := fmt.Sprintf("tools_%d", rand.IntN(1e9))
			defer func() {
				for _, suffix := range []string{"", "_c"} {
					s.Exec(context.Background(), "DROP TABLE "+table+suffix, 0)
				}
			}()
			run(t, s, table, e.types)
		})
	}
}

func exec(t *testing.T, s db.Session, q string) *db.Result {
	t.Helper()
	res, err := s.Exec(context.Background(), q, 0)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return res
}

func apply(t *testing.T, s db.Session, changes []db.Change, ref db.ObjRef) {
	t.Helper()
	for i := range changes {
		changes[i].ObjRef = ref
	}
	st, err := s.Plan(changes)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(context.Background(), st); err != nil {
		t.Fatal(err)
	}
}

// TestFakeRowsOnServers fills a table of every common type and clones it with its rows (#75, #91).
func TestFakeRowsOnServers(t *testing.T) {
	onEngines(t, func(t *testing.T, s db.Session, table, types string) {
		ctx := context.Background()
		exec(t, s, "CREATE TABLE "+table+" ("+types+")")
		ref := db.ObjRef{Schema: s.CurrentSchema(), Name: table, Kind: db.KindTable}
		cols, err := s.Columns(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		apply(t, s, fakeRows(s.Caps().Dialect, cols, 200, 7), ref)
		count := func(name string) string {
			return db.FormatValue(exec(t, s, "SELECT COUNT(*) FROM "+name).Rows[0][0])
		}
		if n := count(table); n != "200" {
			t.Errorf("%s rows", n)
		}
		st, err := s.PlanAdmin(db.OpClone, ref, map[string]string{"new_name": table + "_c", "with_data": "true"})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Apply(ctx, st); err != nil {
			t.Fatalf("clone: %v", err)
		}
		if n := count(table + "_c"); n != "200" {
			t.Errorf("the clone has %s rows", n)
		}
	})
}

// TestDataDiffMovesAUniqueValue: the target's row 1 holds the value the source has on row 2 (#81).
func TestDataDiffMovesAUniqueValue(t *testing.T) {
	onEngines(t, func(t *testing.T, s db.Session, table, _ string) {
		exec(t, s, "CREATE TABLE "+table+" (id INTEGER PRIMARY KEY, mail VARCHAR(20) UNIQUE)")
		exec(t, s, "INSERT INTO "+table+" VALUES (1, 'a@x')")
		ref := db.ObjRef{Schema: s.CurrentSchema(), Name: table, Kind: db.KindTable}
		read := func() *db.Result { return exec(t, s, "SELECT id, mail FROM "+table+" ORDER BY id") }
		want := &db.Result{Columns: read().Columns, Rows: [][]any{{int64(2), "a@x"}}}
		apply(t, s, DataDiff(read(), want, []string{"id"}), ref)
		if got := fmt.Sprint(read().Rows); got != "[[2 a@x]]" {
			t.Error(got)
		}
	})
}

func TestFakeRowsSkipAndFit(t *testing.T) {
	cols := []db.Column{{Name: "id", Type: "bigint", Extra: "GENERATED ALWAYS AS IDENTITY"}, {Name: "g", Type: "text", Extra: "GENERATED ALWAYS AS (a) STORED"},
		{Name: "a", Type: "character varying(3)"}, {Name: "mood", Type: "mood", Nullable: true}, {Name: "m2", Type: "mood", HasDef: true}, {Name: "n", Type: "numeric(3,2)"}}
	for _, r := range fakeRows("postgres", cols, 50, 1) {
		if len(r.Set) != 3 || r.Set[0].Col != "a" || len(r.Set[0].Val.(string)) > 3 || r.Set[1].Val != db.Null || r.Set[2].Val.(float64) >= 10 {
			t.Fatalf("%+v", r.Set)
		}
	}
	for _, r := range fakeRows("mysql", []db.Column{{Name: "e", Type: "enum('It''s','B') COLLATE utf8mb4_bin"}, {Name: "b", Type: "bit(1)"}}, 50, 1) {
		if v := r.Set[0].Val.(string); v != "It's" && v != "B" || r.Set[1].Val.(int64) > 1 {
			t.Fatalf("%+v", r.Set)
		}
	}
	for _, r := range fakeRows("clickhouse", []db.Column{{Name: "a", Type: "Nullable(FixedString(4))"}, {Name: "b", Type: "Int8"}, {Name: "c", Type: "UInt8", PK: true}}, 50, 1) {
		if len(strings.TrimSpace(r.Set[0].Val.(string))) != 4 || r.Set[1].Val.(int64) > 127 || r.Set[2].Val.(int64) > 127 {
			t.Fatalf("%+v", r.Set)
		}
	}
}
