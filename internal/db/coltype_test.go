package db

import (
	"strings"
	"testing"
)

func TestCheckType(t *testing.T) {
	for d, good := range map[string][]string{
		"postgres": {"int", "varchar(255)", "numeric( 10 , 2 )", "double precision", "text[]", "_int4", "int[][]", "numeric(12,4)[]", `app."a;b"[]`, "int[3]", "app.mood", `app."My Mood"`, `"char"`, `text COLLATE "de-x-icu"`,
			"timestamp(3) with time zone", "timestamp without time zone", "interval day to second(3)", "geometry(Point,4326)", "bit varying(5)"},
		"mysql": {"int unsigned", "point REF_SYSTEM_ID=4326", "decimal(10,2) unsigned zerofill", "enum('a','b;''c')", "set('a', 'b')", "varchar(20) COLLATE utf8mb4_bin", "varchar(9) character set latin1 collate latin1_bin", `enum('C:\\','x\ny','größe')`},
		"clickhouse": {"LowCardinality(Nullable(String))", "Enum8('x' = -1, 'y' = 2)", "Map(String, Array(UInt8))", "DateTime64(3, 'Asia/Tokyo')", "Tuple(a UInt64, comment String)", "Nested(key UInt8, value String)",
			"SimpleAggregateFunction(sum, UInt64)", "AggregateFunction(quantiles(0.5, 0.9), UInt64)", `Enum8('it\'s' = 1, 'b' = 2)`, `Enum8('it''s' = 1)`, `Enum8('a\nb' = 1, '\\' = 2, '' = 3, '--;' = 4, ')' = 5)`, "Tuple(a UInt8, `b c` String)", "Tuple(`b\\`c` String, `d'` UInt8)"},
		"bigquery":  {"STRUCT<a INT64, b ARRAY<STRING>>", "ARRAY<STRUCT<key STRING, default INT64>>", "NUMERIC(10, 2)", "STRING COLLATE 'und:ci'", "STRUCT<`a b` STRING(5)>"},
		"oracle":    {"INTERVAL DAY(2) TO SECOND(6)", "TIMESTAMP(6) WITH LOCAL TIME ZONE", "VARCHAR2(20 CHAR)", "NUMBER(9,-2)", "NUMBER(*,2)", "NUMBER(*)", "LONG RAW", `"APP"."My Type"`},
		"mssql":     {"nvarchar(max)", "datetimeoffset(7)", "decimal(9,2)", "varchar(9) COLLATE Latin1_General_CI_AS"},
		"duckdb":    {"STRUCT(a INTEGER, b VARCHAR)", "UNION(num INTEGER, str VARCHAR)", "MAP(VARCHAR, INTEGER)", "ENUM('a', 'it''s')", `STRUCT("a b" INTEGER)`},
		"snowflake": {"VARCHAR(16777216) COLLATE 'en-ci'", "NUMBER(38,0)"},
		"cql":       {"frozen<map<text, int>>", "vector<float, 3>"},
	} {
		for _, s := range append(good, DefaultTypes(d)...) {
			if err := CheckType(d, s); err != nil {
				t.Errorf("%s: %s: %v", d, s, err)
			}
		}
	}
	for _, d := range typeDialects { // whatever the server is
		for _, s := range []string{"", " ", "1int", "(int)", "varchar(", "int)", "int(1>", "a;b", "int -- c", "int -1", "int(1--1)", "int(1/*)", "int(*/)", "int(1*2)", "int *", "int(1) # c", "int, DROP COLUMN x", "int(1;2)", "int = 1",
			"text default 'a'", "int default 5", "int not null", "int CHECK (a <> 5)", "int REFERENCES users (id) ON DELETE CASCADE", "int GENERATED ALWAYS AS (b) STORED", "int DEFAULT (now())", "int DROP TABLE x",
			"enum('a", `enum('a\')`, "enum('a\nb')", "enum('a\x00b')", "char(N'a')", "x(q'a')", "x(r'a')", "x('a' 'b')", `int("a" "b")`, `"a" 'x'`, `app."My`, `"a""b"`, "int 'a'", "int COLLATE 'a", "int COLLATE 'a' 'b'", "int COLLATE 'a', x int",
			"int[1,2]", "int[a]", "int['a']", "int[", "int]", "`int`", "int `a`", "x(`a)", "x(``)", "int$1", "int@x", "int\tunsigned", "größe", "int {a}", "int(1) /*! x */", `x('a'\)`, `int\`,
		} {
			if CheckType(d, s) == nil {
				t.Errorf("%s: %q accepted", d, s)
			}
		}
	}
	// text that is a string to one server, and the end of one with code behind it to another
	for _, c := range [][2]string{{"postgres", `enum('a\'b')`}, {"mssql", `x('a\'b')`}, {"sqlite", `x('a\'b')`}, {"oracle", `x('a\'b')`}, {"mysql", `enum('a\'b')`}, {"mysql", `enum('中\\')`}, {"bigquery", `x('a''b')`}, {"bigquery", `x('''a''')`}, {"bigquery", `x('a''''b')`},
		{"postgres", `x('a\', 'b')`}, {"clickhouse", `x('a\', 'b')`}, {"postgres", "x(`a` int)"}, {"mssql", "x(`a` int)"}, {"bigquery", "x(`a``b` int)"}, {"clickhouse", "x(`a\\` int)"},
	} {
		if CheckType(c[0], c[1]) == nil {
			t.Errorf("%s: %q accepted", c[0], c[1])
		}
	}
}

var typeDialects = []string{"postgres", "mysql", "clickhouse", "sqlite", "duckdb", "mssql", "oracle", "snowflake", "bigquery", "cql"}

func TestCheckFragment(t *testing.T) {
	for _, c := range [][2]string{{"postgres", "'a;b'"}, {"postgres", "nextval('s'::regclass)"}, {"postgres", `E'it\'s; x'`}, {"mssql", "(getdate())"}, {"mssql", "[a;b] + 1"}, {"mysql", "CURRENT_TIMESTAMP"}, {"oracle", "q'[a;b]'"}, {"bigquery", "'''a;b'''"}, {"sqlite", ""},
		{"mssql", "NEXT VALUE FOR dbo.seq"}, {"mssql", "(next value for [dbo].[a;b])"}, {"mssql", "NEXT VALUE FOR s OVER (ORDER BY a)"},
		{"postgres", "ARRAY[1, 2]"}, {"postgres", "$$a, 'b$$"}, {"postgres", "coalesce(a, '-- /*')"}, {"mysql+plain", `'\'`}, {"mysql", "COMMENT 'a, b'"}, {"postgres", "INCLUDE (a, b) WITH (fillfactor=70)"}} {
		if err := CheckFragment(c[0], c[1]); err != nil {
			t.Errorf("%s %s: %v", c[0], c[1], err)
		}
	}
	for _, c := range [][2]string{{"postgres", "0; x"}, {"postgres", "0) x (0"}, {"postgres", "'a"}, {"postgres", "(0"}, {"mysql", "0 -- "}, {"mysql", "0 #"}, {"oracle", "0 /*"}, {"mssql", "0 DROP TABLE x"}, {"mssql", "0 EXEC p"},
		{"mssql", "NEXT VALUE FOR s DROP TABLE x"}, {"mssql", "NEXT VALUE FOR s EXEC p"}, {"mssql", "NEXT VALUE FOR s; x"},
		{"postgres", "0, x"}, {"postgres", `E'\'', x b`}, {"postgres", "$$'$$, x b"}, {"postgres", "ARRAY[1, x"}, {"postgres", "(1]"}, {"postgres", "0 /* x */"}, {"mysql", "0 /*! x */"}, {"mysql", "0 # x\n"}, {"mysql+plain", `'\', x b, y ''`}, {"postgres+escapes", `'\'', x b`}} {
		if CheckFragment(c[0], c[1]) == nil {
			t.Errorf("%s %q accepted", c[0], c[1])
		}
	}
	if IsReadOnly("mssql", "SELECT NEXT VALUE FOR s") {
		t.Error("a query that takes a number out of a sequence writes")
	}
}

func FuzzCheckType(f *testing.F) {
	for _, s := range []string{"enum('a','b')", `Enum8('it\'s' = 1, '\\' = 2)`, "Tuple(`a b` String)", "STRING COLLATE 'und:ci'", "NUMBER(*,2)", `app."My Mood"`, "STRUCT<a ARRAY<INT64>>", "int[3]"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		for _, d := range typeDialects {
			if CheckType(d, s) != nil {
				continue
			}
			readers := []string{d}
			if d == "mysql" { // with NO_BACKSLASH_ESCAPES it reads strings like SQLite
				readers = append(readers, "sqlite")
			}
			for _, r := range readers { // wherever it is written, the statement around it stays one and goes on behind it
				if n := len(Split(r, "CREATE TABLE t (a "+s+", b int); SELECT 1")); n != 2 {
					t.Errorf("%s as %s: %q makes %d statements", d, r, s, n)
				}
				up := upper(scan(r, "a "+s+" , MARK"))
				if n := len(up); n < 4 || up[n-1] != "MARK" || up[n-2] != "," || strings.Count(strings.Join(up, " "), "(") != strings.Count(strings.Join(up, " "), ")") {
					t.Errorf("%s as %s: %q swallows what follows: %q", d, r, s, up)
				}
			}
		}
	})
}
