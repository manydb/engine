package db

import (
	"reflect"
	"strings"
	"testing"
)

func TestSplitElasticsearch(t *testing.T) {
	in := "GET /_cat/indices\n\nPOST /a/_search\n{\n  \"query\": {\"match\": {\"t\": \"x; GET /b\\n\"}}\n}\n# note\nSELECT ';' FROM a;\nPOST /_bulk\n{\"index\":{}}\n{\"a\":1}\nDELETE /b; SELECT 1\nPUT /c\n{broken\nGET /d"
	want := []string{"GET /_cat/indices", "POST /a/_search\n{\n  \"query\": {\"match\": {\"t\": \"x; GET /b\\n\"}}\n}", "# note\nSELECT ';' FROM a", "POST /_bulk\n{\"index\":{}}\n{\"a\":1}",
		"DELETE /b", "SELECT 1", "PUT /c\n{broken", "GET /d"}
	got := Split("elasticsearch", in)
	if all := texts("elasticsearch", in); !reflect.DeepEqual(all, want) {
		t.Errorf("%q", all)
	}
	for _, s := range got {
		if in[s.Start:s.End] != s.Text {
			t.Errorf("range %d-%d is %q, not %q", s.Start, s.End, in[s.Start:s.End], s.Text)
		}
	}
	if a, b, ok := StatementRangeAt("elasticsearch", in, strings.Index(in, "match")); !ok || !strings.HasPrefix(strings.TrimSpace(in[a:b]), "POST /a/_search") {
		t.Errorf("the request under the cursor: %q", in[a:b])
	}
	if p := Params("POST /a/_search\n{\"a\":true,\"b\":\":name\"}", "colon", "elasticsearch"); len(p) != 0 {
		t.Errorf("JSON has no parameters: %v", p)
	}
}

func TestReadOnlyHTTPDialects(t *testing.T) {
	for _, c := range []struct {
		dialect, stmt string
		want          bool
	}{
		{"elasticsearch", "GET /people/_search\n{}", true}, {"elasticsearch", "POST /people/_search?size=1\n{}", true}, {"elasticsearch", "post /_msearch\n{}\n{}", true},
		{"elasticsearch", "POST /_sql\n{\"query\":\"SELECT 1\"}", true}, {"elasticsearch", "HEAD /people", true}, {"elasticsearch", "SELECT * FROM people", true},
		{"elasticsearch", "# hi\nSHOW TABLES", true}, {"elasticsearch", "", true},
		{"elasticsearch", "POST /people/_doc/_search\n{}", false}, // stores a document called _search
		{"elasticsearch", "POST /people/_doc\n{}", false}, {"elasticsearch", "PUT /people", false}, {"elasticsearch", "DELETE /people", false},
		{"elasticsearch", "POST /people/_delete_by_query\n{}", false}, {"elasticsearch", "POST /people/_update_by_query", false}, {"elasticsearch", "POST /_reindex\n{}", false},
		{"elasticsearch", "POST /people/%5fdoc/_search\n{}", false}, {"elasticsearch", "POST /a/../b/_search\n{}", false}, {"elasticsearch", "POST //people/_search\n{}", false},
		{"elasticsearch", "GET /people/_refresh", false}, {"elasticsearch", "GET /a\nDELETE /a", false}, {"elasticsearch", "POST /_plugins/_sql\n{\"query\":\"DELETE FROM a\"}", false},
		{"elasticsearch", "POST /_scripts/painless/_execute\n{}", false}, {"elasticsearch", "DELETE FROM people", false}, {"elasticsearch", "SELECT 1; DELETE FROM a", false},
		{"athena", "SELECT 1", true}, {"athena", "WITH a AS (SELECT 1) SELECT * FROM a", true}, {"athena", "SHOW PARTITIONS t", true}, {"athena", "EXPLAIN SELECT 1", true},
		{"athena", "INSERT INTO t SELECT 1", false}, {"athena", "UNLOAD (SELECT 1) TO 's3://x'", false}, {"athena", "MSCK REPAIR TABLE t", false}, {"athena", "CREATE TABLE x AS SELECT 1", false},
		{"athena", "VACUUM t", false}, {"athena", "EXECUTE p", false}, {"athena", "SELECT /* /* */ 1; DROP TABLE t -- */", false}, // comments do not nest in Trino
		{"influxql", "SELECT * FROM a", true}, {"influxql", "SHOW DATABASES", true}, {"influxql", "SELECT * INTO b FROM a", false}, {"influxql", "INSERT a v=1", false},
		{"influxql", `SELECT * FROM a WHERE c =~ /x; DROP/`, true}, {"influxql", `SELECT 'it\'s; DROP' FROM a`, true}, {"influxql", `SELECT 6 / 2; DROP MEASUREMENT a /`, false},
		{"influxql", "DROP SERIES FROM a", false}, {"influxql", "KILL QUERY 3", false}, {"influxql", "CREATE CONTINUOUS QUERY q ON d BEGIN SELECT 1 END", false},
		{"influxsql", "SELECT * FROM a", true}, {"influxsql", "INSERT a v=1", false},
	} {
		if got := IsReadOnly(c.dialect, c.stmt); got != c.want {
			t.Errorf("%s: IsReadOnly(%q) = %v", c.dialect, c.stmt, got)
		}
	}
}

func TestSplitInfluxQL(t *testing.T) {
	got := texts("influxql", `SELECT * FROM a WHERE c =~ /x;\/y/; INSERT a,t=b s="x;y" 1; SELECT 'a\';b'`)
	if want := []string{`SELECT * FROM a WHERE c =~ /x;\/y/`, `INSERT a,t=b s="x;y" 1`, `SELECT 'a\';b'`}; !reflect.DeepEqual(got, want) {
		t.Errorf("%q", got)
	}
	if got := InfluxString("a'b\\\n"); got != `'a\'b\\\n'` {
		t.Error(got)
	}
	if got := InfluxQuote(`a"b`); got != `"a\"b"` {
		t.Error(got)
	}
}

func TestLimitStatement(t *testing.T) {
	for _, c := range []struct {
		dialect, in, want string
	}{
		{"athena", "SELECT 1; ", "SELECT 1\nLIMIT 5"}, {"athena", "SELECT 1 -- x", "SELECT 1 -- x\nLIMIT 5"}, {"athena", "SELECT * FROM (SELECT 1 LIMIT 2)", "SELECT * FROM (SELECT 1 LIMIT 2)\nLIMIT 5"},
		{"athena", "SELECT 1 LIMIT 2", ""}, {"athena", "SELECT 1 FETCH FIRST ROW ONLY", ""}, {"athena", "SHOW TABLES", ""}, {"athena", "INSERT INTO t SELECT 1", ""},
		{"influxql", "SELECT * FROM a SLIMIT 1", ""}, {"influxql", "SELECT * FROM a tz('UTC')", ""}, {"influxql", "SELECT * FROM a", "SELECT * FROM a\nLIMIT 5"},
	} {
		got, ok := LimitStatement(c.dialect, c.in, 5)
		if ok != (c.want != "") || ok && got != c.want {
			t.Errorf("%s %q: %q %v", c.dialect, c.in, got, ok)
		}
	}
}

func TestSplitLineProtocol(t *testing.T) {
	for _, d := range []string{"influxql", "influxsql"} {
		in := "SELECT 1;\nINSERT air,city=O'Hare note=\"a;b -- c\",x=\"q\\\";\" ;\nINSERT air--b v=1; SELECT 'x;y'"
		want := []string{"SELECT 1", "INSERT air,city=O'Hare note=\"a;b -- c\",x=\"q\\\";\"", "INSERT air--b v=1", "SELECT 'x;y'"}
		if got := texts(d, in); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %q", d, got)
		}
	}
	if got := texts("influxsql", "INSERT INTO air VALUES ('a;b'); SELECT 1"); len(got) != 2 {
		t.Errorf("an SQL INSERT keeps SQL's quotes: %q", got)
	}
}

func TestHoldsMasked(t *testing.T) {
	for v, want := range map[any]bool{Masked: true, `{"a":[{"b":"` + Masked + `"}]}`: true, ` ["` + Masked + `"]`: true, `{"a":"\u2022\u2022\u2022\u2022\u2022\u2022"}`: true, "{a," + Masked + "}": true,
		RowID{ID: Masked}: true, `{"a":1}`: false, "see " + Masked: false, nil: false, Null: false, int64(3): false} {
		if got := HoldsMasked(v); got != want {
			t.Errorf("%v: %v", v, got)
		}
	}
	if got := NewRows([][]any{{`{"k":"` + Masked + `"}`, "x"}}, [][]any{{`{"k":"` + Masked + `"}`, "y"}}, []int{0}, false); len(got) != 1 {
		t.Errorf("a masked key tells no rows apart: %v", got)
	}
}

func TestRowID(t *testing.T) {
	d, _ := DialectFor("elasticsearch")
	if v := (RowID{ID: "it's", Version: 3}); FormatValue(v) != "it's" || d.Literal(v) != "'it''s'" {
		t.Errorf("%s %s", FormatValue(v), d.Literal(v))
	}
}

func TestAthenaPassthroughQuery(t *testing.T) {
	for q, want := range map[string]bool{`SELECT * FROM TABLE("pg"."system"."query"(query => 'DELETE FROM t'))`: true, "SELECT 'system.query(' FROM t": false, "SELECT * FROM system.queries": false} {
		if got := EscapesReadOnly("athena", q) != ""; got != want {
			t.Errorf("%s: %v", q, got)
		}
	}
	if IsReadOnly("athena", "USING EXTERNAL FUNCTION f(x INT) RETURNS INT LAMBDA 'x' SELECT f(1)") {
		t.Error("a Lambda function can do anything")
	}
}
