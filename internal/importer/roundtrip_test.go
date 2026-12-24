package importer

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/clickhouse"
	_ "manydb/internal/db/cockroach"
	_ "manydb/internal/db/duckdb"
	_ "manydb/internal/db/mariadb"
	_ "manydb/internal/db/mssql"
	_ "manydb/internal/db/mysql"
	_ "manydb/internal/db/oracle"
	_ "manydb/internal/db/postgres"
	_ "manydb/internal/db/sqlite"
	"manydb/internal/export"
)

// trip is a table with one column of every type that has a spelling of its own, and rows for it.
type trip struct {
	name, env, url string
	ddl            string // T stands for the table
	fill           []string
	check          string // the values as the server itself describes them, for what a driver would smooth over
}

var trips = []trip{
	{"sqlite", "", "",
		`CREATE TABLE T (id INTEGER PRIMARY KEY, txt TEXT, bin BLOB, dt DATETIME, d DATE, tz DATETIME, n DECIMAL(10,2), f REAL, g TEXT GENERATED ALWAYS AS (txt || '!') STORED, v INTEGER AS (id * 2) VIRTUAL)`,
		[]string{`INSERT INTO T (id,txt,bin,dt,d,tz,n,f) VALUES (1, 'it''s \ é', X'00ff27', '2024-01-02 03:04:05', '2024-01-02', '2024-01-02 03:04:05+05:30', 1.5, -0.25), (2, NULL, NULL, NULL, NULL, NULL, NULL, NULL), (3, '', X'', '2024-01-02 03:04:05.123', '1999-12-31 23:59:58', '2024-01-02 03:04:05.5-02:00', 0, 1e300)`},
		`SELECT id, typeof(bin), quote(bin), quote(dt || ''), quote(d || ''), quote(tz || ''), g, v FROM T ORDER BY id`},
	{"duckdb", "", "",
		`CREATE TABLE T (id INTEGER PRIMARY KEY, txt VARCHAR, bin BLOB, ts TIMESTAMP, d DATE, n DECIMAL(10,2), f DOUBLE)`,
		[]string{`INSERT INTO T VALUES (1, 'it''s \ é', from_hex('00ff27'), '2024-01-02 03:04:05.123456', '2024-01-02', -1.50, -0.25), (2, NULL, NULL, NULL, NULL, NULL, NULL)`},
		`SELECT id, hex(bin), ts::VARCHAR, d::VARCHAR FROM T ORDER BY id`},
	{"postgres", "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb",
		`CREATE TABLE T (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, txt text, bin bytea, ts timestamp, tz timestamptz, d date, n numeric(10,2), f float8, ok bool, j json, a int[], g text GENERATED ALWAYS AS (upper(txt)) STORED)`,
		[]string{`INSERT INTO T (txt,bin,ts,tz,d,n,f,ok,j,a) VALUES ('it''s \ é', '\x00ff27', '2024-01-02 03:04:05.123456', '2024-01-02 03:04:05+05:30', '2024-01-02', -1.50, -0.25, true, '{"k":[1]}', '{1,NULL}')`, `INSERT INTO T (txt) VALUES (NULL)`, `INSERT INTO T (txt, bin) VALUES ('', '')`},
		`SELECT id, encode(bin, 'hex'), ts::text, d::text, g FROM T ORDER BY id`},
	{"mysql", "MANYDB_TEST_URL_MYSQL", "mysql://manydb:manydb@127.0.0.1:53306/manydb",
		`CREATE TABLE T (id int AUTO_INCREMENT PRIMARY KEY, txt text, bin varbinary(9), bl blob, dt datetime(6), ts timestamp NULL, d date, t time, n decimal(10,2), f double, b bit(9), j json, y year, g varchar(99) GENERATED ALWAYS AS (upper(left(txt, 9))) STORED, v int AS (year(d)) VIRTUAL)`,
		[]string{`INSERT INTO T (txt,bin,bl,dt,ts,d,t,n,f,b,j,y) VALUES ('it''s \\ é', X'00ff27', X'00ff27', '2024-01-02 03:04:05.123456', '2024-01-02 03:04:05', '2024-01-02', '-12:30:00', -1.50, -0.25, b'101', '{"k": [1]}', 2024)`, `INSERT INTO T (txt) VALUES (NULL)`, `INSERT INTO T (txt, bin) VALUES ('', '')`},
		`SELECT id, HEX(bin), HEX(bl), CAST(dt AS CHAR), CAST(ts AS CHAR), CAST(d AS CHAR), b + 0, g, v FROM T ORDER BY id`},
	{"mariadb", "MANYDB_TEST_URL_MARIADB", "mariadb://manydb:manydb@127.0.0.1:53307/manydb",
		`CREATE TABLE T (id int AUTO_INCREMENT PRIMARY KEY, txt text, bin varbinary(9), dt datetime(6), d date, n decimal(10,2), f double, u uuid, g varchar(99) GENERATED ALWAYS AS (upper(left(txt, 9))) STORED)`,
		[]string{`INSERT INTO T (txt,bin,dt,d,n,f,u) VALUES ('it''s \\ é', X'00ff27', '2024-01-02 03:04:05.123456', '2024-01-02', -1.50, -0.25, '6f9619ff-8b86-d011-b42d-00c04fc964ff')`, `INSERT INTO T (txt) VALUES (NULL)`},
		`SELECT id, HEX(bin), CAST(dt AS CHAR), CAST(d AS CHAR), g FROM T ORDER BY id`},
	{"mysql geometry", "MANYDB_TEST_URL_MYSQL", "mysql://manydb:manydb@127.0.0.1:53306/manydb",
		`CREATE TABLE T (id int PRIMARY KEY, p point SRID 4326, g geometry, txt text)`,
		[]string{`INSERT INTO T VALUES (1, ST_GeomFromText('POINT(52.5 13.4)', 4326), ST_GeomFromText('POINT(1234567.5 -2)'), NULL)`, `INSERT INTO T VALUES (2, NULL, ST_GeomFromText('POLYGON((0 0,4 0,4 4,0 0),(1 1,2 1,2 2,1 1))', 3857), NULL)`, `INSERT INTO T VALUES (3, NULL, ST_GeomFromText('GEOMETRYCOLLECTION(POINT(1 2),MULTIPOINT(1 2,3 4))'), NULL)`},
		`SELECT id, HEX(p), HEX(g) FROM T ORDER BY id`},
	{"mariadb geometry", "MANYDB_TEST_URL_MARIADB", "mariadb://manydb:manydb@127.0.0.1:53307/manydb",
		`CREATE TABLE T (id int PRIMARY KEY, p point, g geometry, txt text)`,
		[]string{`INSERT INTO T VALUES (1, ST_GeomFromText('POINT(52.5 13.4)', 4326), ST_GeomFromText('POINT(1234567.5 -2)'), NULL)`, `INSERT INTO T VALUES (2, NULL, ST_GeomFromText('POLYGON((0 0,4 0,4 4,0 0),(1 1,2 1,2 2,1 1))', 3857), NULL)`, `INSERT INTO T VALUES (3, NULL, ST_GeomFromText('GEOMETRYCOLLECTION(POINT(1 2),MULTIPOINT(1 2,3 4))'), NULL)`},
		`SELECT id, HEX(p), HEX(g) FROM T ORDER BY id`},
	{"cockroach geometry", "MANYDB_TEST_URL_COCKROACH", "cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable",
		`CREATE TABLE T (id int PRIMARY KEY, p geometry(point,4326), g geometry, gg geography, txt text)`,
		[]string{`INSERT INTO T VALUES (1, 'SRID=4326;POINT(1.5 2.5)', 'POINT ZM (1 2 3 4)', 'POINT(10 20)', NULL), (2, NULL, 'SRID=3857;POINT M (1 2 3)', 'SRID=4326;LINESTRING(0 0,1 1)', NULL), (3, NULL, 'GEOMETRYCOLLECTION(POINT EMPTY,MULTIPOINT((1 2),(3 4)))', NULL, NULL)`},
		`SELECT id, encode(ST_AsEWKB(p), 'hex'), encode(ST_AsEWKB(g), 'hex'), encode(ST_AsEWKB(gg), 'hex') FROM T ORDER BY id`},
	{"mssql", "MANYDB_TEST_URL_MSSQL", "sqlserver://sa:Manydb_1234@127.0.0.1:51433/master",
		`CREATE TABLE T (id int IDENTITY(1,1) PRIMARY KEY, txt nvarchar(max), bin varbinary(9), dt datetime, dt2 datetime2, d date, dto datetimeoffset, n decimal(10,2), f float, b bit, g AS (upper(txt)), rv rowversion)`,
		[]string{`INSERT INTO T (txt,bin,dt,dt2,d,dto,n,f,b) VALUES (N'it''s \ é 日本', 0x00ff27, '2024-01-02T03:04:05.123', '2024-01-02 03:04:05.1234567', '2024-01-02', '2024-01-02 03:04:05.1234567 +05:30', -1.50, -0.25, 1)`, `INSERT INTO T (txt) VALUES (NULL)`},
		`SELECT id, CONVERT(varchar(40), bin, 1), CONVERT(varchar(40), dt, 126), CONVERT(varchar(40), dt2, 126), CONVERT(varchar(40), d, 126), CONVERT(varchar(40), dto, 126), g FROM T ORDER BY id`},
	{"clickhouse", "MANYDB_TEST_URL_CLICKHOUSE", "clickhouse://manydb:manydb@127.0.0.1:59000/manydb",
		`CREATE TABLE T (id Int64, txt String, dt DateTime, d64 DateTime64(3), d Date, n Decimal(10,2), f Float64, a Array(String), mp Map(String, UInt8), tp Tuple(UInt8, String), fs FixedString(5), nf Nullable(FixedString(5)), fa Array(FixedString(3)), m UInt64 MATERIALIZED id * 2) ENGINE = MergeTree ORDER BY id`,
		[]string{`INSERT INTO T (id,txt,dt,d64,d,n,f,a,mp,tp) VALUES (1, 'it''s \\ é', '2024-01-02 03:04:05', '2024-01-02 03:04:05.123', '2024-01-02', -1.50, -0.25, ['a', 'b''c'], {'k':1}, (1, 'x'))`,
			// the server fills a shorter FixedString up with NULs
			`INSERT INTO T (id,fs,nf,fa) VALUES (2, 'abc', 'é', ['x', 'abc']), (3, 'abcde', NULL, []), (4, '', ' a ', ['']), (5, '=1', '0', ['1']), (6, 'a\\0b', '''\\', [])`},
		`SELECT id, txt, toString(dt), toString(d64), toString(d), toString(a), toString(mp), toString(tp), hex(fs), hex(nf), arrayMap(x -> hex(x), fa), m FROM T ORDER BY id`},
	{"oracle", "MANYDB_TEST_URL_ORACLE", "oracle://manydb:manydb@127.0.0.1:51521/FREEPDB1",
		`CREATE TABLE T (id number GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY, txt varchar2(99), bin raw(9), d date, ts timestamp(6), tz timestamp(6) with time zone, n number(10,2), f binary_double)`,
		[]string{`INSERT INTO T (txt,bin,d,ts,tz,n,f) VALUES ('it''s \ é', HEXTORAW('00ff27'), TIMESTAMP '2024-01-02 03:04:05', TIMESTAMP '2024-01-02 03:04:05.123456', TIMESTAMP '2024-01-02 03:04:05.123456 +05:30', -1.50, -0.25)`, `INSERT INTO T (txt) VALUES (NULL)`},
		`SELECT id, RAWTOHEX(bin), TO_CHAR(d, 'YYYY-MM-DD HH24:MI:SS'), TO_CHAR(ts, 'YYYY-MM-DD HH24:MI:SS.FF6'), TO_CHAR(tz, 'YYYY-MM-DD HH24:MI:SS.FF6 TZH:TZM') FROM T ORDER BY id`},
}

// each opens every engine's session with its table made and filled; the servers need MANYDB_INTEGRATION=1.
func each(t *testing.T, run func(t *testing.T, s db.Session, driver string, ref db.ObjRef, c trip, on func(string) string)) {
	for _, c := range trips {
		t.Run(c.name, func(t *testing.T) {
			conn := config.Connection{Driver: c.name, Database: filepath.Join(t.TempDir(), "t.db")}
			if _, err := exec.LookPath("duckdb"); c.name == config.DuckDB && err != nil {
				t.Skip("the duckdb command-line tool is not installed")
			}
			if c.url != "" {
				if os.Getenv("MANYDB_INTEGRATION") != "1" {
					t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
				}
				url := os.Getenv(c.env)
				if url == "" {
					url = c.url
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
				if c.url == "" { // no server that could be down
					t.Fatal(err)
				}
				t.Skipf("%s: %v", c.name, err)
			}
			defer s.Close()
			tbl := fmt.Sprintf("trip_%d", rand.IntN(1e9))
			if c.name == "oracle" { // how it stores a name without quotes
				tbl = strings.ToUpper(tbl)
			}
			on := func(q string) string {
				return strings.NewReplacer("TABLE T ", "TABLE "+tbl+" ", "INTO T ", "INTO "+tbl+" ", "FROM T ", "FROM "+tbl+" ").Replace(q)
			}
			defer s.Exec(context.Background(), "DROP TABLE "+tbl, 0)
			for _, q := range append([]string{c.ddl}, c.fill...) {
				query(t, s, on(q))
			}
			run(t, s, conn.Driver, db.ObjRef{Schema: s.CurrentSchema(), Name: tbl, Kind: db.KindTable}, c, on)
		})
	}
}

func query(t *testing.T, s db.Session, q string) *db.Result {
	t.Helper()
	res, err := s.Exec(context.Background(), q, 0)
	if err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return res
}

// content is the table as the driver reads it and as the server describes it.
func content(t *testing.T, s db.Session, ref db.ObjRef, check string) string {
	t.Helper()
	res, err := s.Rows(context.Background(), db.RowQuery{ObjRef: ref, Sort: []db.Sort{{Column: map[bool]string{true: "ID", false: "id"}[ref.Name == strings.ToUpper(ref.Name)]}}})
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, r := range res.Rows {
		for i, v := range r {
			if res.Columns[i].Name != "rv" { // a rowversion is new after every write
				fmt.Fprintf(&b, "%s=%T:%s ", res.Columns[i].Name, v, db.FormatValue(v))
			}
		}
		b.WriteString("\n")
	}
	for _, r := range query(t, s, check).Rows {
		for _, v := range r {
			b.WriteString(db.FormatValue(v) + "|")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// TestSQLRoundTrip: a table exported as SQL and imported again holds what it held.
func TestSQLRoundTrip(t *testing.T) {
	each(t, func(t *testing.T, s db.Session, driver string, ref db.ObjRef, c trip, on func(string) string) {
		ctx := context.Background()
		before := content(t, s, ref, on(c.check))
		var b bytes.Buffer
		if err := export.Table(ctx, s, ref, db.FilterSet{}, export.Options{Format: "sql", Dialect: s.Caps().Dialect}, &b, nil); err != nil {
			t.Fatal(err)
		}
		query(t, s, on("DROP TABLE T "))
		query(t, s, on(c.ddl))
		// one statement a batch, so nothing may depend on the statement before it
		if err := Run(ctx, s, strings.NewReader(b.String()), Options{Source: "sql", Driver: driver, Batch: 1}, nil); err != nil {
			t.Fatalf("%v\n%s", err, b.String())
		}
		if after := content(t, s, ref, on(c.check)); after != before {
			t.Errorf("before\n%s\nafter\n%s\nfile\n%s", before, after, b.String())
		}
	})
}

// TestTextRoundTrip: the same through CSV with a decimal comma, and through JSON.
func TestTextRoundTrip(t *testing.T) {
	each(t, func(t *testing.T, s db.Session, driver string, ref db.ObjRef, c trip, on func(string) string) {
		ctx := context.Background()
		before := content(t, s, ref, on(c.check))
		comma := config.CSV{Delimiter: ";", Decimal: ",", NullAs: `\N`}
		for _, f := range []string{"csv", "json"} {
			var b bytes.Buffer
			if err := export.Table(ctx, s, ref, db.FilterSet{}, export.Options{Format: export.Format(f), CSV: comma, Dialect: s.Caps().Dialect}, &b, nil); err != nil {
				t.Fatal(err)
			}
			query(t, s, on("DROP TABLE T "))
			query(t, s, on(c.ddl))
			if err := Run(ctx, s, bytes.NewReader(b.Bytes()), Options{Source: Source(f), CSV: comma, Header: true, Table: ref, Driver: driver}, nil); err != nil {
				t.Fatalf("%s: %v\n%s", f, err, b.String())
			}
			if after := content(t, s, ref, on(c.check)); after != before {
				t.Errorf("%s: before\n%s\nafter\n%s\nfile\n%s", f, before, after, b.String())
			}
		}
	})
}

// emptyTrips are tables with NULL, empty and one byte in text and binary columns, with and without NOT NULL.
var emptyTrips = []trip{
	{"sqlite", "", "", `CREATE TABLE T (id INTEGER PRIMARY KEY, t TEXT, tn TEXT NOT NULL, b BLOB, bn BLOB NOT NULL)`,
		[]string{`INSERT INTO T VALUES (1, NULL, '', NULL, X''), (2, '', 'x', X'', X'00'), (3, 'x', '', X'41', X'')`},
		`SELECT id, quote(t), quote(tn), quote(b), quote(bn) FROM T ORDER BY id`},
	{"duckdb", "", "", `CREATE TABLE T (id INTEGER PRIMARY KEY, t VARCHAR, tn VARCHAR NOT NULL, b BLOB, bn BLOB NOT NULL)`,
		[]string{`INSERT INTO T VALUES (1, NULL, '', NULL, ''::BLOB), (2, '', 'x', ''::BLOB, from_hex('00')), (3, 'x', '', from_hex('41'), ''::BLOB)`},
		`SELECT id, t IS NULL, length(t), length(tn), b IS NULL, hex(b), hex(bn) FROM T ORDER BY id`},
	{"postgres", "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb", `CREATE TABLE T (id int PRIMARY KEY, t text, tn text NOT NULL, b bytea, bn bytea NOT NULL)`,
		[]string{`INSERT INTO T VALUES (1, NULL, '', NULL, ''), (2, '', 'x', '', '\x00'), (3, 'x', '', '\x41', '')`},
		`SELECT id, t IS NULL, length(t), length(tn), b IS NULL, encode(b, 'hex'), encode(bn, 'hex') FROM T ORDER BY id`},
	{"mysql", "MANYDB_TEST_URL_MYSQL", "mysql://manydb:manydb@127.0.0.1:53306/manydb", `CREATE TABLE T (id int PRIMARY KEY, t text, tn text NOT NULL, b varbinary(9), bn blob NOT NULL)`,
		[]string{`INSERT INTO T VALUES (1, NULL, '', NULL, X''), (2, '', 'x', X'', X'00'), (3, 'x', '', X'41', X'')`},
		`SELECT id, t IS NULL, length(t), length(tn), b IS NULL, HEX(b), HEX(bn) FROM T ORDER BY id`},
	{"mariadb", "MANYDB_TEST_URL_MARIADB", "mariadb://manydb:manydb@127.0.0.1:53307/manydb", `CREATE TABLE T (id int PRIMARY KEY, t text, tn text NOT NULL, b varbinary(9), bn blob NOT NULL)`,
		[]string{`INSERT INTO T VALUES (1, NULL, '', NULL, X''), (2, '', 'x', X'', X'00'), (3, 'x', '', X'41', X'')`},
		`SELECT id, t IS NULL, length(t), length(tn), b IS NULL, HEX(b), HEX(bn) FROM T ORDER BY id`},
	{"clickhouse", "MANYDB_TEST_URL_CLICKHOUSE", "clickhouse://manydb:manydb@127.0.0.1:59000/manydb", `CREATE TABLE T (id Int64, t Nullable(String), tn String, b Nullable(String), bn String) ENGINE = MergeTree ORDER BY id`,
		[]string{`INSERT INTO T VALUES (1, NULL, '', NULL, ''), (2, '', 'x', '', unhex('01')), (3, 'x', '', 'A', '')`},
		`SELECT id, t IS NULL, length(t), length(tn), b IS NULL, hex(b), hex(bn) FROM T ORDER BY id`},
	{"mssql", "MANYDB_TEST_URL_MSSQL", "sqlserver://sa:Manydb_1234@127.0.0.1:51433/master", `CREATE TABLE T (id int PRIMARY KEY, t varchar(9), tn varchar(9) NOT NULL, b varbinary(9), bn varbinary(9) NOT NULL)`,
		[]string{`INSERT INTO T VALUES (1, NULL, '', NULL, 0x), (2, '', 'x', 0x, 0x00), (3, 'x', '', 0x41, 0x)`},
		`SELECT id, datalength(t), datalength(tn), datalength(b), CONVERT(varchar(40), b, 1), CONVERT(varchar(40), bn, 1) FROM T ORDER BY id`},
}

// TestEmptyIsNotNull: an empty text and an empty binary value are not NULL after an export and an import, and a NOT NULL
// column takes its own.
func TestEmptyIsNotNull(t *testing.T) {
	was := trips
	trips = emptyTrips
	defer func() { trips = was }()
	each(t, func(t *testing.T, s db.Session, driver string, ref db.ObjRef, c trip, on func(string) string) {
		ctx := context.Background()
		before := content(t, s, ref, on(c.check))
		o := config.CSV{NullAs: `\N`}
		for _, f := range []string{"parquet", "json", "csv"} {
			var b bytes.Buffer
			if err := export.Table(ctx, s, ref, db.FilterSet{}, export.Options{Format: export.Format(f), CSV: o, Dialect: s.Caps().Dialect}, &b, nil); err != nil {
				t.Fatal(err)
			}
			query(t, s, on("DROP TABLE T "))
			query(t, s, on(c.ddl))
			if err := Run(ctx, s, bytes.NewReader(b.Bytes()), Options{Source: Source(f), CSV: o, Header: true, Table: ref, Driver: driver}, nil); err != nil {
				t.Errorf("%s: %v", f, err)
				query(t, s, on("DROP TABLE T "))
				query(t, s, on(c.ddl))
				for _, q := range c.fill {
					query(t, s, on(q))
				}
				continue
			}
			if after := content(t, s, ref, on(c.check)); after != before {
				t.Errorf("%s: before\n%s\nafter\n%s", f, before, after)
			}
		}
	})
}

// TestEveryRowIsExported: tables without a unique key, or with columns the engine cannot sort by, keep all their
// rows across the pages of an export (#63, #76).
func TestEveryRowIsExported(t *testing.T) {
	ddl := map[string][2]string{
		"sqlite": {"CREATE TABLE T (id INTEGER, n INTEGER)", "INSERT INTO T WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 3500) SELECT i / 1500, i FROM c"},
		"postgres": {"CREATE TABLE T (id int, j json, x xml, p point, js json[])",
			"INSERT INTO T SELECT 1, json_build_object('n', i), '<a/>', point(i, 1), ARRAY['1'::json] FROM generate_series(1, 3500) i"},
		"clickhouse": {"CREATE TABLE T (id Int64, n Int64, m Map(String, Int64)) ENGINE = MergeTree ORDER BY id", "INSERT INTO T SELECT intDiv(number, 1500), number, map('n', number) FROM numbers(3500)"},
		"mssql": {"CREATE TABLE T (id int, n int, x xml, t text)",
			"WITH c(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 3500) INSERT INTO T SELECT 1, i, '<a/>', 'x' FROM c OPTION (MAXRECURSION 0)"},
	}
	each(t, func(t *testing.T, s db.Session, _ string, ref db.ObjRef, c trip, on func(string) string) {
		q, ok := ddl[c.name]
		if !ok {
			t.Skip("nothing special about its keys")
		}
		query(t, s, on("DROP TABLE T "))
		query(t, s, on(q[0]))
		query(t, s, on(q[1]))
		var b bytes.Buffer
		if err := export.Table(context.Background(), s, ref, db.FilterSet{}, export.Options{Format: "csv", NoHeader: true, Dialect: s.Caps().Dialect}, &b, nil); err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for _, l := range strings.Split(strings.TrimSpace(b.String()), "\n") {
			seen[l] = true
		}
		if len(seen) != 3500 {
			t.Errorf("%d different rows in the file, want 3500", len(seen))
		}
	})
}

// TestImportIsOneTransaction: a bad row in a later batch leaves nothing behind, a table the import made included.
func TestImportIsOneTransaction(t *testing.T) {
	each(t, func(t *testing.T, s db.Session, driver string, ref db.ObjRef, c trip, on func(string) string) {
		if c.name == "duckdb" || c.name == "clickhouse" || c.name == "oracle" {
			t.Skip("each batch is on its own here, and Oracle commits CREATE TABLE (its rows: TestIntegrationImport)")
		}
		count := func() string { return db.FormatValue(query(t, s, on("SELECT COUNT(*) FROM T ")).Rows[0][0]) }
		before := count()
		o := Options{Source: "csv", Header: true, Table: ref, Driver: driver, Batch: 1}
		err := Run(context.Background(), s, strings.NewReader("id,txt\n77,a\n78,b\n77,c\n"), o, nil)
		if err == nil || !strings.Contains(err.Error(), "rolled back, no rows were imported") || count() != before {
			t.Errorf("%v; %s rows, want %s", err, count(), before)
		}
		if err := Run(context.Background(), s, strings.NewReader("id,txt\n77,a\n78,b\n"), o, nil); err != nil {
			t.Error(err)
		}
		if c.name == "mysql" || c.name == "mariadb" {
			return // they commit CREATE TABLE
		}
		query(t, s, on("DROP TABLE T "))
		o.CreateTable, o.ColumnTypes = true, map[string]string{"n": "int"}
		if err := Run(context.Background(), s, strings.NewReader("n\n1\n2\n"), o, nil); err != nil || count() != "2" {
			t.Errorf("new table: %v", err)
		}
	})
}
