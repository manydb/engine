package importer

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
	_ "manydb/internal/db/cockroach"
	"manydb/internal/export"
)

// parquetTrips are tables with the types that a Parquet file has a type for. check is what DuckDB, a reader that is not
// ours, says of the file: every column's type and then its value in the first row.
var parquetTrips = []trip{
	{"sqlite", "", "",
		`CREATE TABLE T (id INTEGER PRIMARY KEY, dt DATETIME, d DATE, tm TIME, n DECIMAL(10,2), f REAL, txt TEXT, bin BLOB)`,
		[]string{`INSERT INTO T VALUES (1, '2024-01-02 03:04:05.123', '2024-01-02', '03:04:05', 1.25, 1.5, 'é', X'00ff')`, `INSERT INTO T (id) VALUES (2)`},
		`id BIGINT 1|dt TIMESTAMP 2024-01-02 03:04:05.123|d DATE 2024-01-02|tm TIME 03:04:05|n DOUBLE 1.25|f DOUBLE 1.5|txt VARCHAR é|bin BLOB \x00\xFF`},
	{"duckdb", "", "",
		`CREATE TABLE T (id INTEGER PRIMARY KEY, ts TIMESTAMP, tz TIMESTAMPTZ, tns TIMESTAMP_NS, d DATE, tm TIME, ttz TIMETZ, n DECIMAL(10,2), small DECIMAL(4,1), big DECIMAL(38,10), h HUGEINT, ub UBIGINT, u UUID, iv INTERVAL, l INTEGER[], s STRUCT(a INTEGER), j JSON, ok BOOLEAN)`,
		[]string{`INSERT INTO T VALUES (1, '2024-01-02 03:04:05.123456', '2024-01-02 03:04:05.5+05:30', '2024-01-02 03:04:05.123456789', '2024-01-02', '03:04:05.5', '03:04:05+02', -1.50, -0.5, -1234567890123456789012345678.0123456789, -12345678901234567890123, 18446744073709551615, '6f9619ff-8b86-d011-b42d-00c04fc964ff', INTERVAL 1 DAY, [1, 2], {'a': 1}, '{"a": 1}', true), (2, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL)`},
		`id BIGINT 1|ts TIMESTAMP 2024-01-02 03:04:05.123456|tz TIMESTAMP WITH TIME ZONE 2024-01-01 16:34:05.5-05|tns TIMESTAMP_NS 2024-01-02 03:04:05.123456789|d DATE 2024-01-02|tm TIME 03:04:05.5|ttz VARCHAR 03:04:05+02|n DECIMAL(10,2) -1.50|small DECIMAL(4,1) -0.5|big DECIMAL(38,10) -1234567890123456789012345678.0123456789|h DECIMAL(38,0) -12345678901234567890123|ub UBIGINT 18446744073709551615|u UUID 6f9619ff-8b86-d011-b42d-00c04fc964ff|iv VARCHAR 1 day|l JSON [1,2]|s JSON {"a":1}|j JSON {"a": 1}|ok BOOLEAN true`},
	{"postgres", "MANYDB_TEST_URL_POSTGRES", "postgresql://manydb:manydb@127.0.0.1:55432/manydb",
		`CREATE TABLE T (id int PRIMARY KEY, ts timestamp, tz timestamptz, ts3 timestamp(3), d date, tm time, ttz timetz, n numeric(10,2), nn numeric, big numeric(38,0), m money, u uuid, a int[], j json, jb jsonb, b bytea, inf date, nan numeric(10,2), late time)`,
		[]string{`INSERT INTO T VALUES (1, '2024-01-02 03:04:05.123456', '2024-01-02 03:04:05.5+05:30', '2024-01-02 03:04:05.123', '2024-01-02', '03:04:05.5', '03:04:05+02', -1.50, 123456.789, -99999999999999999999999999999999999999, '$1,234.50', '6f9619ff-8b86-d011-b42d-00c04fc964ff', '{1,2}', '{"a":1}', '{"a": 1}', '\x00ff', '2024-01-02', 1, '03:04')`,
			`INSERT INTO T (id, inf, nan, late) VALUES (2, 'infinity', 'NaN', '24:00')`, `INSERT INTO T (id, d, tz) VALUES (3, '0001-01-01', '9999-12-31 00:00+00')`},
		`id BIGINT 1|ts TIMESTAMP 2024-01-02 03:04:05.123456|tz TIMESTAMP WITH TIME ZONE 2024-01-01 16:34:05.5-05|ts3 TIMESTAMP 2024-01-02 03:04:05.123|d DATE 2024-01-02|tm TIME 03:04:05.5|ttz VARCHAR 03:04:05+02|n DECIMAL(10,2) -1.50|nn DECIMAL(38,3) 123456.789|big DECIMAL(38,0) -99999999999999999999999999999999999999|m VARCHAR $1,234.50|u UUID 6f9619ff-8b86-d011-b42d-00c04fc964ff|a VARCHAR {1,2}|j JSON {"a":1}|jb JSON {"a": 1}|b BLOB \x00\xFF|inf VARCHAR 2024-01-02|nan VARCHAR 1.00|late VARCHAR 03:04:00`},
	{"cockroachdb", "MANYDB_TEST_URL_COCKROACH", "cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable",
		`CREATE TABLE T (id int PRIMARY KEY, ts timestamp, tz timestamptz, d date, tm time, n numeric(10,2), u uuid, jb jsonb, b bytes)`,
		[]string{`INSERT INTO T VALUES (1, '2024-01-02 03:04:05.123456', '2024-01-02 03:04:05.5+05:30', '2024-01-02', '03:04:05.5', -1.50, '6f9619ff-8b86-d011-b42d-00c04fc964ff', '{"a": 1}', b'\x00\xff')`, `INSERT INTO T (id) VALUES (2)`},
		`id BIGINT 1|ts TIMESTAMP 2024-01-02 03:04:05.123456|tz TIMESTAMP WITH TIME ZONE 2024-01-01 16:34:05.5-05|d DATE 2024-01-02|tm TIME 03:04:05.5|n DECIMAL(10,2) -1.50|u UUID 6f9619ff-8b86-d011-b42d-00c04fc964ff|jb JSON {"a": 1}|b BLOB \x00\xFF`},
	{"mysql", "MANYDB_TEST_URL_MYSQL", "mysql://manydb:manydb@127.0.0.1:53306/manydb",
		`CREATE TABLE T (id int PRIMARY KEY, dt datetime(6), ts timestamp NULL, d date, t time, tm time(6), n decimal(10,2), un decimal(20,2) unsigned, bu bigint unsigned, b bit(9), j json, y year, bin varbinary(3))`,
		[]string{`INSERT INTO T VALUES (1, '2024-01-02 03:04:05.123456', '2024-01-02 03:04:05', '2024-01-02', '-12:30:00', '03:04:05.5', -1.50, 2.50, 18446744073709551615, b'101', '{"k": [1]}', 2024, X'00ff01')`, `INSERT INTO T (id) VALUES (2)`},
		`id BIGINT 1|dt TIMESTAMP 2024-01-02 03:04:05.123456|ts TIMESTAMP 2024-01-02 03:04:05|d DATE 2024-01-02|t VARCHAR -12:30:00|tm TIME 03:04:05.5|n DECIMAL(10,2) -1.50|un DECIMAL(20,2) 2.50|bu UBIGINT 18446744073709551615|b UBIGINT 5|j JSON {"k": [1]}|y BIGINT 2024|bin BLOB \x00\xFF\x01`},
	{"mariadb", "MANYDB_TEST_URL_MARIADB", "mariadb://manydb:manydb@127.0.0.1:53307/manydb",
		`CREATE TABLE T (id int PRIMARY KEY, dt datetime(6), d date, z date, t time, n decimal(10,2), u uuid)`,
		[]string{`INSERT INTO T VALUES (1, '2024-01-02 03:04:05.123456', '2024-01-02', '2024-01-02', '10:30:00', -1.50, '6f9619ff-8b86-d011-b42d-00c04fc964ff')`, `SET STATEMENT sql_mode='' FOR INSERT INTO T (id, z) VALUES (2, '0000-00-00')`},
		`id BIGINT 1|dt TIMESTAMP 2024-01-02 03:04:05.123456|d DATE 2024-01-02|z VARCHAR 2024-01-02|t TIME 10:30:00|n DECIMAL(10,2) -1.50|u UUID 6f9619ff-8b86-d011-b42d-00c04fc964ff`},
	{"clickhouse", "MANYDB_TEST_URL_CLICKHOUSE", "clickhouse://manydb:manydb@127.0.0.1:59000/manydb",
		`CREATE TABLE T (id Int64, dt DateTime, dtz DateTime('Asia/Tokyo'), d64 DateTime64(3), d9 DateTime64(9, 'Asia/Tokyo'), nz Nullable(DateTime64(3, 'America/New_York')), d Date, n Decimal(10,2), nn Nullable(Decimal(38,5)), u UUID, u64 UInt64, u8 UInt8, i128 Int128, a Array(String), mp Map(String, UInt8), raw String) ENGINE = MergeTree ORDER BY id`,
		[]string{`INSERT INTO T VALUES (1, '2024-01-02 03:04:05', '2024-01-02 03:04:05', '2024-01-02 03:04:05.123', '2024-01-02 03:04:05.123456789', '2024-07-02 03:04:05.5', '2024-01-02', -1.50, 2.5, '6f9619ff-8b86-d011-b42d-00c04fc964ff', 18446744073709551615, 7, -5, ['a'], {'k': 1}, unhex('61ff62')), (2, 0, 0, 0, 0, NULL, 0, 0, NULL, '6f9619ff-8b86-d011-b42d-00c04fc964ff', 0, 0, 0, [], {}, 'é')`},
		`id BIGINT 1|dt TIMESTAMP WITH TIME ZONE 2024-01-01 22:04:05-05|dtz TIMESTAMP WITH TIME ZONE 2024-01-01 13:04:05-05|d64 TIMESTAMP WITH TIME ZONE 2024-01-01 22:04:05.123-05|d9 TIMESTAMPTZ_NS 2024-01-01 13:04:05.123456789-05|nz TIMESTAMP WITH TIME ZONE 2024-07-02 03:04:05.5-04|d DATE 2024-01-02|n DECIMAL(10,2) -1.50|nn DECIMAL(38,5) 2.50000|u UUID 6f9619ff-8b86-d011-b42d-00c04fc964ff|u64 UBIGINT 18446744073709551615|u8 UBIGINT 7|i128 DECIMAL(38,0) -5|a JSON ["a"]|mp JSON {"k":1}|raw BLOB a\xFFb`},
	{"mssql", "MANYDB_TEST_URL_MSSQL", "sqlserver://sa:Manydb_1234@127.0.0.1:51433/master",
		`CREATE TABLE T (id int PRIMARY KEY, dt datetime, dt2 datetime2(6), dt7 datetime2, d date, dto datetimeoffset, tm time(3), n decimal(10,2), m money, u uniqueidentifier, bin varbinary(9))`,
		[]string{`INSERT INTO T VALUES (1, '2024-01-02T03:04:05.123', '2024-01-02 03:04:05.123456', '2024-01-02 03:04:05.1234567', '2024-01-02', '2024-01-02 03:04:05.5 +00:00', '03:04:05.5', -1.50, 1.25, '6f9619ff-8b86-d011-b42d-00c04fc964ff', 0x00ff)`, `INSERT INTO T (id) VALUES (2)`},
		`id BIGINT 1|dt TIMESTAMP 2024-01-02 03:04:05.123|dt2 TIMESTAMP 2024-01-02 03:04:05.123456|dt7 TIMESTAMP_NS 2024-01-02 03:04:05.1234567|d DATE 2024-01-02|dto TIMESTAMP WITH TIME ZONE 2024-01-01 22:04:05.5-05|tm TIME 03:04:05.5|n DECIMAL(10,2) -1.50|m DECIMAL(38,2) 1.25|u UUID 6f9619ff-8b86-d011-b42d-00c04fc964ff|bin BLOB \x00\xFF`},
	{"oracle", "MANYDB_TEST_URL_ORACLE", "oracle://manydb:manydb@127.0.0.1:51521/FREEPDB1",
		`CREATE TABLE T (id number PRIMARY KEY, d date, ts timestamp(6), tz timestamp(6) with time zone, n number(10,2), nn number, bin raw(9))`,
		[]string{`INSERT INTO T VALUES (1, TIMESTAMP '2024-01-02 03:04:05', TIMESTAMP '2024-01-02 03:04:05.123456', TIMESTAMP '2024-01-02 03:04:05.500000 +00:00', -1.50, 1.125, HEXTORAW('00ff'))`, `INSERT INTO T (id) VALUES (2)`},
		`ID BIGINT 1|D TIMESTAMP 2024-01-02 03:04:05|TS TIMESTAMP 2024-01-02 03:04:05.123456|TZ TIMESTAMP WITH TIME ZONE 2024-01-01 22:04:05.5-05|N DECIMAL(10,2) -1.50|NN DECIMAL(38,3) 1.125|BIN BLOB \x00\xFF`},
}

// asDuckDB reads a file with the DuckDB command-line tool, in the time zone of New York.
func asDuckDB(t *testing.T, file, sql string) []map[string]any {
	t.Helper()
	cmd := exec.Command("duckdb", "-json", "-no-init")
	cmd.Stdin = strings.NewReader("SET TimeZone = 'America/New_York'; " + strings.ReplaceAll(sql, "FILE", "read_parquet('"+file+"')"))
	raw, err := cmd.Output()
	if err != nil {
		t.Fatalf("duckdb: %v %s", err, raw)
	}
	var out []map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("%v: %s", err, raw)
	}
	return out
}

// TestParquetTypesRoundTrip: the file has the type of the column, the value in it is the same in every time zone, and the
// import gives the table back.
func TestParquetTypesRoundTrip(t *testing.T) {
	if _, err := exec.LookPath("duckdb"); err != nil {
		t.Skip("the duckdb command-line tool is not installed")
	}
	was, local := trips, time.Local
	trips = parquetTrips
	defer func() { trips, time.Local = was, local }()
	for _, zone := range []string{"America/New_York", "Asia/Kolkata", "UTC"} {
		t.Setenv("TZ", zone)
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		time.Local = loc
		each(t, func(t *testing.T, s db.Session, driver string, ref db.ObjRef, c trip, on func(string) string) {
			ctx := context.Background()
			all := on("SELECT * FROM T ORDER BY id")
			before := content(t, s, ref, all)
			name := filepath.Join(t.TempDir(), "t.parquet")
			f, err := os.Create(name)
			if err != nil {
				t.Fatal(err)
			}
			if err := export.Table(ctx, s, ref, db.FilterSet{}, export.Options{Format: "parquet", Dialect: s.Caps().Lexer()}, f, nil); err != nil {
				t.Fatal(err)
			}
			f.Close()
			var got []string
			row := asDuckDB(t, name, "SELECT COLUMNS(*)::VARCHAR FROM FILE ORDER BY 1 LIMIT 1")[0]
			for _, d := range asDuckDB(t, name, "DESCRIBE SELECT * FROM FILE") {
				got = append(got, fmt.Sprintf("%s %s %v", d["column_name"], d["column_type"], row[d["column_name"].(string)]))
			}
			if want := strings.Split(c.check, "|"); strings.Join(got, "|") != c.check {
				for i := range min(len(got), len(want)) {
					if got[i] != want[i] {
						t.Errorf("%s: in the file %s, want %s", zone, got[i], want[i])
					}
				}
			}
			query(t, s, on("DROP TABLE T "))
			query(t, s, on(c.ddl))
			if f, err = os.Open(name); err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			if err := Run(ctx, s, f, Options{Source: "parquet", Table: ref, Driver: driver}, nil); err != nil {
				t.Fatal(err)
			}
			if after := content(t, s, ref, all); after != before {
				t.Errorf("%s: before\n%s\nafter\n%s", zone, before, after)
			}
		})
	}
}
