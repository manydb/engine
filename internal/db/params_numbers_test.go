package db

import (
	"strings"
	"testing"
)

var paramDialects = []string{"postgres", "mysql", "mariadb", "sqlite", "clickhouse", "duckdb", "mssql", "oracle", "snowflake", "bigquery", "cql", "partiql", "athena", "elasticsearch", "influxql", "influxsql", "mongo", "redis"}

// Which values go in as numbers: "all" = every engine, "exact" = those that keep the digits of a number, "" = none.
var numberValues = map[string]string{
	"0": "all", "5": "all", "-5": "all", "4915112345": "all", "999999999999999": "all", "3.5": "all", "-12.25": "all",
	"1.10": "exact", "3.50": "exact", "1.0": "exact", "-1.10": "exact", "0.00001": "exact", "99999999.123456": "exact",
	"+4915112345": "", "+5": "", "+1.5": "", "007": "", "+007": "", "-007": "", "00.5": "", "-0": "", "-0.0": "", "1e3": "", "1E-3": "", ".5": "", "5.": "",
	"1,000": "", "1,000.50": "", "1.000.000": "", "1 000": "", "1_000": "", "0x1F": "", " 5": "", "5 ": "", "--5": "", "1234567890123456": "", "12345678901234567890123": "", "٣": "",
	"NaN": "", "Infinity": "", "-Infinity": "", "true": "", "false": "", "TRUE": "", "2026-01-31": "", "2026-01-31 10:00:00": "", "10:30": "",
}

func TestParameterKeepsItsCharacters(t *testing.T) {
	for _, dialect := range paramDialects {
		stmt := "INSERT INTO t (a) VALUES (:v)"
		switch dialect {
		case "mongo":
			stmt = "db.t.insertOne({a: :v})"
		case "redis":
			stmt = "SET a :v"
		case "influxql":
			stmt = "SELECT a FROM t WHERE a = :v"
		}
		for v, class := range numberValues {
			number := class == "all" || class == "exact" && !looseNumbers[dialect]
			got := mustBind(stmt, "colon", map[string]string{"v": v}, dialect)
			front, back, _ := strings.Cut(stmt, ":v")
			lit := strings.TrimSuffix(strings.TrimPrefix(got, front), back)
			var want string
			d, _ := DialectFor(dialect)
			switch {
			case dialect == "redis":
				want = RedisArg(v)
			case number && v[0] == '-' && dialect != "cql":
				want = "(" + v + ")"
			case number:
				want = v
			case dialect == "mongo":
				want = `"` + v + `"`
			case dialect == "influxql":
				want = InfluxString(v)
			default:
				want = d.Literal(v)
			}
			if dialect == "mssql" && v == "٣" {
				want = "N" + want
			}
			if lit != want {
				t.Errorf("%s: %s becomes %s, want %s", dialect, v, lit, want)
			}
		}
	}
	for v, want := range map[string]string{"0.5": "'0.5'", "-0.5": "'-0.5'", "10.5": "10.5"} { // TO_CHAR(0.5) is .5
		if got := mustBind(":v", "colon", map[string]string{"v": v}, "oracle"); got != want {
			t.Errorf("oracle: %s becomes %s", v, got)
		}
	}
}

// Where only a number can stand, a value is one, with the digits as typed.
func TestParameterBesideAnOperator(t *testing.T) {
	for _, c := range [][3]string{
		{"postgres", "SELECT price * :v", "SELECT price * 1.50"}, {"clickhouse", "SELECT :v * price", "SELECT 1.50 * price"}, {"sqlite", "SELECT price + :v", "SELECT price + 1.50"}, {"mysql", "SELECT :v/2", "SELECT 1.50/2"},
		{"postgres", "SELECT price * :w", "SELECT price * 5"}, {"mssql", "SELECT name + :w", "SELECT name + '+5'"}, {"postgres", "SELECT price * :z", "SELECT price * '007'"},
		{"sqlite", "SELECT :v -- c", "SELECT '1.50' -- c"}, {"sqlite", "SELECT :v->'a'", "SELECT '1.50'->'a'"},
		{"sqlite", "SELECT a FROM t WHERE price > :v", "SELECT a FROM t WHERE price > '1.50'"}, // the column says how to read it
		{"sqlite", "SELECT a FROM t WHERE t.price > :v", "SELECT a FROM t WHERE t.price > '1.50'"},
		{"sqlite", `SELECT a FROM t WHERE a = 1 AND "price" > :v`, `SELECT a FROM t WHERE a = 1 AND "price" > '1.50'`},
		{"sqlite", "SELECT a FROM t GROUP BY a HAVING SUM(price) >= :v", "SELECT a FROM t GROUP BY a HAVING SUM(price) >= 1.50"},
		{"sqlite", "SELECT a FROM t WHERE round(t.price, 2) = :v", "SELECT a FROM t WHERE round(t.price, 2) = 1.50"},
		{"sqlite", "SELECT a FROM t WHERE price * t.n <> :v", "SELECT a FROM t WHERE price * t.n <> 1.50"},
		{"sqlite", "SELECT a FROM t WHERE (price / 100) < :v", "SELECT a FROM t WHERE (price / 100) < 1.50"},
		{"sqlite", "SELECT a FROM t WHERE sum(price) BETWEEN :v AND :v", "SELECT a FROM t WHERE sum(price) BETWEEN 1.50 AND 1.50"},
		{"sqlite", "SELECT a FROM t WHERE price BETWEEN :v AND :v", "SELECT a FROM t WHERE price BETWEEN '1.50' AND '1.50'"},
		{"sqlite", "SELECT a FROM t WHERE lower(version) = :v", "SELECT a FROM t WHERE lower(version) = '1.50'"},
		{"sqlite", "SELECT a FROM t WHERE (version) = :v AND :v", "SELECT a FROM t WHERE (version) = '1.50' AND '1.50'"},
		{"sqlite", "= :v", "= '1.50'"}, {"sqlite", ") = :v", ") = '1.50'"}, {"sqlite", "BETWEEN :v AND :v", "BETWEEN '1.50' AND '1.50'"}, {"sqlite", "AND :v", "AND '1.50'"}, {"sqlite", "UPDATE t SET version = :v WHERE price * 2 = :v", "UPDATE t SET version = '1.50' WHERE price * 2 = 1.50"},
	} {
		if got := mustBind(c[1], "colon", map[string]string{"v": "1.50", "w": "+5", "z": "007"}, c[0]); got != c[2] {
			t.Errorf("%s: %s, want %s", c[0], got, c[2])
		}
	}
}

// PostgreSQL has no text = integer: beside = the literal is left without a type.
func TestParameterTakesTheTypeOfTheColumn(t *testing.T) {
	for in, want := range map[string]string{
		"SELECT * FROM t WHERE txt = :v": "SELECT * FROM t WHERE txt = '42'", "SELECT * FROM t WHERE :v = txt": "SELECT * FROM t WHERE '42' = txt",
		"SELECT * FROM t WHERE txt <> :v": "SELECT * FROM t WHERE txt <> '42'", "SELECT * FROM t WHERE txt != :v": "SELECT * FROM t WHERE txt != '42'",
		"SELECT * FROM t WHERE txt IN (:v, :v)": "SELECT * FROM t WHERE txt IN ('42', '42')", "UPDATE t SET txt = :v": "UPDATE t SET txt = '42'",
		"SELECT * FROM t WHERE a > :v": "SELECT * FROM t WHERE a > 42", "SELECT * FROM t WHERE a >= :v": "SELECT * FROM t WHERE a >= 42", "SELECT * FROM t WHERE a <= :v": "SELECT * FROM t WHERE a <= 42",
		"SELECT f(a => :v)": "SELECT f(a => 42)", "SELECT f(a := :v)": "SELECT f(a := 42)", "SELECT f(:v, :v)": "SELECT f(42, 42)", "SELECT a = :v + 1": "SELECT a = 42 + 1",
		"SELECT j -> :v": "SELECT j -> 42", "SELECT a LIMIT :v": "SELECT a LIMIT 42", "SELECT a WHERE b IN (SELECT :v)": "SELECT a WHERE b IN (SELECT 42)",
	} {
		if got := mustBind(in, "colon", map[string]string{"v": "42"}, "postgres"); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
	if got := mustBind("a = :v", "colon", map[string]string{"v": "-1.10"}, "postgres+escapes"); got != "a = '-1.10'" {
		t.Error(got)
	}
}
