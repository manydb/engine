package commitlog

import (
	"context"
	"math/rand/v2"
	"os"
	osexec "os/exec"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/cockroach"
	_ "manydb/internal/db/duckdb"
	_ "manydb/internal/db/mariadb"
	_ "manydb/internal/db/mssql"
	_ "manydb/internal/db/mysql"
	_ "manydb/internal/db/oracle"
	_ "manydb/internal/db/postgres"
)

// TestUndoOnServers edits, inserts and deletes rows of a table with an always-generated key and one column of every
// awkward type, undoes it, and expects the table to read exactly as before.
func TestUndoOnServers(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
	}
	for _, c := range []struct {
		name, env, url string
		ddl            string
		insert         []string // of rows 1 and 2
		id, txt        string
		newKey         any // nil: the key cannot be given
	}{
		{"postgres", "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb",
			`CREATE TABLE T (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, txt text, n numeric(30,10), f float8, b bool, by bytea, ts timestamp, tz timestamptz, d date, j jsonb, a int[], u uuid, iv interval, up text GENERATED ALWAYS AS (upper(txt)) STORED)`,
			[]string{`INSERT INTO T (txt,n,f,b,by,ts,tz,d,j,a,u,iv) VALUES ('it''s \ NULL', 12345678901234567890.0123456789, 0.1, true, '\x00ff', '2026-01-02 03:04:05.678901', '2026-01-02 03:04:05.678901+05:30', '2026-01-02', '{"k": [1, null]}', '{1,NULL,3}', '6f9619ff-8b86-d011-b42d-00c04fc964ff', '1 day 02:03:04')`, `INSERT INTO T (txt) VALUES (NULL)`},
			"id", "txt", nil},
		{"mysql", "MANYDB_TEST_URL_MYSQL", "mysql://manydb:manydb@127.0.0.1:53306/manydb",
			`CREATE TABLE T (id binary(16) PRIMARY KEY, txt text, n decimal(30,10), f double, b bit(9), by1 varbinary(9), ts timestamp(6) NULL, dt datetime(6), d date, j json, e enum('x','y'), ub bigint unsigned, g point, hid int INVISIBLE, up varchar(99) GENERATED ALWAYS AS (upper(e)) STORED)`,
			[]string{`INSERT INTO T (id,txt,n,f,b,by1,ts,dt,d,j,e,ub,g,hid) VALUES (X'000102030405060708090a0b0c0d0eff', 'it''s \\ NULL', 12345678901234567890.0123456789, 0.1, b'101', X'00ff', '2026-01-02 03:04:05.678901', '2026-01-02 03:04:05.678901', '2026-01-02', '{"k": [1, null]}', 'y', 18446744073709551615, ST_GeomFromText('POINT(1 2)'), 7)`, `INSERT INTO T (id) VALUES (X'000102030405060708090a0b0c0d0e00')`},
			"id", "txt", []byte("0123456789abcdef")},
		{"mssql", "MANYDB_TEST_URL_MSSQL", "sqlserver://sa:Manydb_1234@127.0.0.1:51433/master",
			`CREATE TABLE T (id int IDENTITY(1,1) PRIMARY KEY, txt nvarchar(max), n decimal(30,10), f float, b bit, by1 varbinary(9), dt datetime2, d date, dto datetimeoffset, u uniqueidentifier, up AS (upper(txt)), rv rowversion)`,
			[]string{`INSERT INTO T (txt,n,f,b,by1,dt,d,dto,u) VALUES (N'it''s \ NULL é', 12345678901234567890.0123456789, 0.1, 1, 0x00ff, '2026-01-02 03:04:05.6789012', '2026-01-02', '2026-01-02 03:04:05.6789012 +05:30', '6f9619ff-8b86-d011-b42d-00c04fc964ff')`, `INSERT INTO T (txt) VALUES (NULL)`},
			"id", "txt", nil},
		{"oracle", "MANYDB_TEST_URL_ORACLE", "oracle://manydb:manydb@127.0.0.1:51521/FREEPDB1",
			`CREATE TABLE T (ID NUMBER PRIMARY KEY, TXT VARCHAR2(99), N NUMBER(30,10), F BINARY_DOUBLE, BY1 RAW(9), DT DATE, TS TIMESTAMP(6), UP VARCHAR2(99) GENERATED ALWAYS AS (UPPER(TXT)) VIRTUAL)`,
			[]string{`INSERT INTO T (ID,TXT,N,F,BY1,DT,TS) VALUES (1, 'it''s \ NULL', 12345678901234567890.0123456789, 0.1, HEXTORAW('00ff'), DATE '2026-01-02', TIMESTAMP '2026-01-02 03:04:05.678901')`, `INSERT INTO T (ID) VALUES (2)`},
			"ID", "TXT", "77"},
		{"oracle identity", "MANYDB_TEST_URL_ORACLE", "oracle://manydb:manydb@127.0.0.1:51521/FREEPDB1",
			`CREATE TABLE T (ID NUMBER GENERATED ALWAYS AS IDENTITY PRIMARY KEY, TXT VARCHAR2(99))`,
			[]string{`INSERT INTO T (TXT) VALUES ('x')`, `INSERT INTO T (TXT) VALUES (NULL)`}, "ID", "TXT", nil},
		{"mariadb", "MANYDB_TEST_URL_MARIADB", "mariadb://manydb:manydb@127.0.0.1:53307/manydb",
			`CREATE TABLE T (id uuid PRIMARY KEY, txt text, n decimal(30,10), b bit(9), by1 varbinary(9), ts timestamp(6) NULL, j json, hid int INVISIBLE, up varchar(99) GENERATED ALWAYS AS (upper(left(txt, 9))) STORED)`,
			[]string{`INSERT INTO T (id,txt,n,b,by1,ts,j,hid) VALUES ('6f9619ff-8b86-d011-b42d-00c04fc964ff', 'it''s \\ NULL', 12345678901234567890.0123456789, b'101', X'00ff', '2026-01-02 03:04:05.678901', '{"k": [1, null]}', 7)`, `INSERT INTO T (id) VALUES ('00000000-0000-0000-0000-000000000001')`},
			"id", "txt", "00000000-0000-0000-0000-000000000009"},
		{"cockroach", "MANYDB_TEST_URL_COCKROACH", "cockroachdb://root@127.0.0.1:56257/defaultdb?sslmode=disable",
			`CREATE TABLE T (id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY, txt text, n numeric(30,10), by bytea, tz timestamptz, j jsonb, a int[], u uuid, hid int NOT VISIBLE, up text AS (upper(txt)) STORED)`,
			[]string{`INSERT INTO T (txt,n,by,tz,j,a,u,hid) VALUES ('it''s \ NULL', 12345678901234567890.0123456789, '\x00ff', '2026-01-02 03:04:05.678901+05:30', '{"k": [1, null]}', '{1,NULL,3}', '6f9619ff-8b86-d011-b42d-00c04fc964ff', 7)`, `INSERT INTO T (txt) VALUES (NULL)`},
			"id", "txt", nil},
		{"duckdb", "MANYDB_TEST_URL_DUCKDB", "", // a file: always there
			`CREATE TABLE T (id BLOB PRIMARY KEY, txt VARCHAR, n DECIMAL(30,10), f DOUBLE, b BOOLEAN, ts TIMESTAMP, d DATE)`,
			[]string{`INSERT INTO T VALUES ('\x00\xFF'::BLOB, 'it''s \ NULL', 12345678901234567890.0123456789, 0.1, true, '2026-01-02 03:04:05.678901', '2026-01-02')`, `INSERT INTO T (id) VALUES ('\x01'::BLOB)`},
			"id", "txt", []byte{7}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			url := os.Getenv(c.env)
			if url == "" {
				url = c.url
			}
			conn := config.Connection{Driver: config.DuckDB, Database: t.TempDir() + "/t.duckdb"}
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
			ctx, cancel := context.WithTimeout(bg, 30*time.Second)
			defer cancel()
			s, err := d.Open(ctx, conn, nil)
			if err != nil {
				if url == "" { // no server that could be down
					t.Fatal(err)
				}
				t.Skipf("%s: %v", c.name, err)
			}
			defer s.Close()
			tbl := "undo_it_" + string(rune('a'+rand.IntN(26))) + string(rune('a'+rand.IntN(26))) + string(rune('a'+rand.IntN(26)))
			if strings.HasPrefix(c.name, "oracle") {
				tbl = strings.ToUpper(tbl)
			}
			on := func(q string) string {
				return strings.NewReplacer("TABLE T ", "TABLE "+tbl+" ", "INTO T ", "INTO "+tbl+" ").Replace(q)
			}
			exec(t, s, on(c.ddl))
			defer s.Exec(bg, "DROP TABLE "+tbl, 0)
			for _, q := range c.insert {
				exec(t, s, on(q))
			}
			ref := db.ObjRef{Schema: s.CurrentSchema(), Name: tbl}
			cols, err := s.Columns(ctx, ref) // the first look at the catalog of a server that just started can outlast readTimeout
			if err != nil {
				t.Fatal(err)
			}
			read := func() *db.Result {
				res, err := s.Rows(bg, db.RowQuery{ObjRef: ref, Columns: db.WholeColumns(cols), Key: []string{c.id}})
				if err != nil {
					t.Fatal(err)
				}
				return res
			}
			text := func(res *db.Result) string { // a rowversion is new after every write
				var b strings.Builder
				for _, r := range res.Rows {
					for i, v := range r {
						if res.Columns[i].Name != "rv" {
							j, _ := value{v}.MarshalJSON()
							b.WriteString(res.Columns[i].Name + "=" + string(j) + "\n")
						}
					}
				}
				return b.String()
			}
			res := read()
			before := text(res)
			// every writable column of a row set to NULL, then put back by the undo
			id := func(i int) any { return res.Rows[i][0] }
			full := 0
			if res.Rows[0][1] == nil {
				full = 1
			}
			var set []db.KeyVal
			for _, col := range res.Columns[1:] {
				if col.Name != "up" && col.Name != "UP" && col.Name != "rv" {
					set = append(set, db.KeyVal{Col: col.Name, Val: db.Null})
				}
			}
			e := commit(t, s, change(db.Update, tbl, key(c.id, id(full)), set), change(db.Delete, tbl, key(c.id, id(1-full)), nil))
			if now := read(); len(now.Rows) != 1 || now.Rows[0][1] != nil {
				t.Fatalf("the commit did not go through: %v", now.Rows)
			}
			if c.name == "oracle identity" {
				undoErr(t, s, e, "always generates")
				return
			}
			if w, _ := undoOK(t, s, e); strings.Contains(w, "since the commit") {
				t.Errorf("false conflict: %s", w)
			}
			if got := text(read()); got != before {
				t.Errorf("after undoing an update and a delete:\n%s\nwant\n%s", got, before)
			}
			// the row with every type deleted and inserted again; a given key, when the table takes one, inserted and removed
			cs := []db.Change{change(db.Delete, tbl, key(c.id, id(full)), nil)}
			if c.newKey != nil {
				cs = append(cs, change(db.Insert, tbl, nil, key(c.id, c.newKey, c.txt, "new")))
			}
			undoOK(t, s, commit(t, s, cs...))
			if got := text(read()); got != before {
				t.Errorf("after undoing a delete of the full row:\n%s\nwant\n%s", got, before)
			}
		})
	}
}
