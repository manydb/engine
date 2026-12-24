package sqlfmt

import (
	"strings"
	"testing"
)

// one line, keywords in capitals: what Beautify does to the words, without its layout
func beautified(in, dialect string) string {
	return strings.Join(strings.Fields(Beautify(in, Options{Width: 2, Uppercase: true, Dialect: dialect})), " ")
}

func TestTextThatIsNoSQLStays(t *testing.T) {
	for _, c := range [][2]string{
		{"mongo", "db.bf.deleteMany({order: {$ne: 8}})"}, {"mongo", "db.bf.find({order: /a--b/})"}, {"mongo", "// all of them\ndb.bf.find({_id: 1})"},
		{"redis", "DEL qa:a\nGET qa:b"}, {"redis", `HSET qa:b order 5 from "x  y"`},
		{"influxql", "INSERT m,c=x  v=1"}, {"elasticsearch", "POST /i/_search\n{\"from\":  1}"},
	} {
		if got := Beautify(c[1], Options{Width: 2, Uppercase: true, Dialect: c[0]}); got != c[1] {
			t.Errorf("%s: %q", c[0], got)
		}
		if got := Uglify(c[1], c[0]); got != c[1] {
			t.Errorf("%s: uglify %q", c[0], got)
		}
	}
}

func TestLiteralsOfEachEngineStay(t *testing.T) {
	for _, c := range []struct{ dialect, in, want string }{
		{"influxql", "SELECT a FROM m WHERE s =~ /a  b/", "SELECT a FROM m WHERE s =~ /a  b/"},
		{"influxql", "SELECT a/2 FROM m", "SELECT a / 2 FROM m"},
		{"bigquery", `SELECT r'a\d'  AS x, b"q  r", rb"x", '''it's  '''`, `SELECT r'a\d' AS x, b"q  r", rb"x", '''it's  '''`},
		{"bigquery", `SELECT 'it\'s  a', 1`, `SELECT 'it\'s  a', 1`},
		{"snowflake", "SELECT $$it's  a$$,  src:name", "SELECT $$it's  a$$, src:name"},
		{"snowflake", "SELECT 1 // it's\n, 2", "SELECT 1, 2"},
		{"cql", "SELECT a FROM t // it's\nWHERE a = 1", "SELECT a FROM t WHERE a = 1"},
		{"mssql", "SELECT  * FROM #t WHERE a<@b", "SELECT * FROM #t WHERE a < @b"},
		{"clickhouse", "SELECT {id:UInt32},  1", "SELECT {id:UInt32}, 1"},
		{"mysql", "GRANT ALL ON x.* TO 'u'@'h',  u@h", "GRANT ALL ON x.* TO 'u'@'h', u@h"},
		{"mysql+plain", `SELECT 'a\',  'b  c'`, `SELECT 'a\', 'b  c'`},
		{"postgres", "SELECT a /* /* */  ' */,  1", "SELECT a /* /* */  ' */, 1"},
		{"postgres", "SELECT 'a'\n  'b',  1", "SELECT 'a'\n  'b', 1"},
	} {
		if got := Uglify(c.in, c.dialect); got != c.want {
			t.Errorf("%s %q\n got %q\nwant %q", c.dialect, c.in, got, c.want)
		}
	}
}

// #877: PostgreSQL reads a run of operator characters as one operator, and extensions add their own.
func TestOperatorsStayWhole(t *testing.T) {
	for _, op := range strings.Fields("^@ @-@ ## ?-| ?# #= %# <?> <#> <-> <=> <+> <~> <%> ?- ?|| <<| |&> &<| @> <@ #> #>> #- ? ?| ?& @? @@ @@@ -> ->> || ~* !~* !~~* ~>=~ <<= && |/ =ANY") {
		for _, d := range []string{"postgres", "duckdb"} {
			in := "SELECT a  " + op + " 'b'  FROM t"
			for _, got := range []string{Uglify(in, d), Beautify(in, Options{Width: 2, Uppercase: true, Dialect: d})} {
				if !strings.Contains(got, "a "+op+" '") && op != "=ANY" || strings.Contains(got, "  F") {
					t.Errorf("%s %s: %q", d, op, got)
				}
			}
			if len(op) > 1 && op != "=ANY" && op != "<?>" && sameMeaning(d, in, strings.Replace(in, op, op[:1]+" "+op[1:], 1)) {
				t.Errorf("%s: %s may be split", d, op)
			}
		}
	}
	for in, want := range map[string]string{
		"SELECT a <#> b,  c ^@ 'x'":           "SELECT a <#> b, c ^@ 'x'",
		"SELECT a<#>b,  c^@'x'":               "SELECT a<#>b,  c^@'x'", // left alone, not cut
		"SELECT a FROM t WHERE a=?  AND b>=?": "SELECT a FROM t WHERE a = ? AND b >= ?",
		"SELECT a <#>/* x */ b,  1":           "SELECT a <#> /* x */ b, 1",
	} {
		if got := Uglify(in, "postgres"); got != want {
			t.Errorf("%q\n got %q\nwant %q", in, got, want)
		}
	}
}

// What the tokens cannot say is left as it was typed.
func TestAStatementThatWouldChangeStays(t *testing.T) {
	for _, c := range [][2]string{
		{"mssql", "SELECT 1\nGO\nSELECT 2"}, {"oracle", "SELECT 1 FROM dual\n/\nSELECT 2 FROM dual"}, {"postgres", "SELECT ARRAY['a]b',  'c  d']"},
	} {
		if got := Beautify(c[1], Options{Width: 2, Uppercase: true, Dialect: c[0]}); got != c[1] {
			t.Errorf("%s: %q", c[0], got)
		}
	}
	for _, c := range [][3]string{
		{"mysql", "a--b", "a - - b"}, {"postgres", "for share", "FOR SHARE"}, {"postgres", "select 1;; select 2;", "SELECT 1; SELECT 2"}, {"postgres", "a=:b", "a = :b"}, {"mysql", "like'x'", "LIKE 'x'"},
	} {
		if !sameMeaning(c[0], c[1], c[2]) {
			t.Errorf("%s: %q and %q are the same", c[0], c[1], c[2])
		}
	}
	for _, c := range [][3]string{
		{"postgres", "a--b", "a - - b"}, {"postgres", "select 'a  b'", "select 'a b'"}, {"postgres", "select a", "select A"}, {"postgres", "e'a'", "e 'a'"}, {"postgres", "a < = b", "a <= b"}, {"postgres", "a : : b", "a :: b"}, {"mysql", "'u'@'h'", "'u' @ 'h'"},
		{"postgres", "select 1; delete from t", "select 1 delete from t"}, {"mysql", "select 1 /*! + 1 */", "select 1"}, {"postgres", "a 'x' 'y'", "a 'x''y'"}, {"mssql", "#t", "# t"},
	} {
		if sameMeaning(c[0], c[1], c[2]) {
			t.Errorf("%s: %q and %q are not the same", c[0], c[1], c[2])
		}
	}
}

// ClickHouse, InfluxQL, PartiQL and Elasticsearch tell a column left from LEFT, and take most of these words for one.
func TestNamesKeepTheirCase(t *testing.T) {
	for _, c := range [][3]string{
		{"clickhouse", "select left, offset, end from t where values = 1 and t.order > 2 order by set desc", "SELECT left, offset, end FROM t WHERE values = 1 AND t.order > 2 ORDER BY set DESC"},
		{"clickhouse", "select a as left, sum(b) as end from order.t group by left", "SELECT a AS left, sum(b) AS end FROM order.t GROUP BY left"},
		{"clickhouse", "insert into t (order, left) values (1, null)", "INSERT INTO t (order, left) VALUES (1, NULL)"},
		{"clickhouse", "alter table t drop column end", "alter table t drop column end"},
		{"influxql", "select left, over from m where do = 'x' and time > 5 limit 3", "SELECT left, over FROM m WHERE do = 'x' AND time > 5 LIMIT 3"},
		{"mysql", "select left(a, 2), right (b, 1) from t", "SELECT left(a, 2), right(b, 1) FROM t"},
		{"postgres", "select distinct on (a) a, case when b is not null then 1 else null end, count(*) * 2 from t where not exists (select 1) and c not in (1) and d not between 1 and 2 union all select 1, 2, 3 for update",
			"SELECT DISTINCT ON (a) a, CASE WHEN b IS NOT NULL THEN 1 ELSE NULL END, count(*) * 2 FROM t WHERE NOT EXISTS ( SELECT 1 ) AND c NOT IN (1) AND d NOT BETWEEN 1 AND 2 UNION ALL SELECT 1, 2, 3 FOR UPDATE"},
		{"postgres", "with a as (select 1), b as materialized (select 2) insert into t select * from a cross join b on conflict (x) do nothing returning *",
			"WITH a AS ( SELECT 1 ), b AS materialized( SELECT 2 ) INSERT INTO t SELECT * FROM a CROSS JOIN b ON CONFLICT (x) DO NOTHING RETURNING *"},
		{"postgres", "select sum(x) over (partition by a order by b desc, c asc) from (values (1)) v full outer join w using (x) offset 2", "SELECT sum(x) OVER (PARTITION BY a ORDER BY b DESC, c ASC) FROM (VALUES (1)) v FULL OUTER JOIN w USING (x) OFFSET 2"},
	} {
		if got := beautified(c[1], c[0]); got != c[2] {
			t.Errorf("%s\n got %s\nwant %s", c[1], got, c[2])
		}
	}
}
