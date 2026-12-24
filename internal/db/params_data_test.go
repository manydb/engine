package db

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/dop251/goja"
)

// attacks are values that leave a string written for another language, and ordinary ones that a careless one breaks.
var attacks = []string{"Portugal", "", " ", "o'neil", `say "hi"`, `C:\temp\new`, `\`, `\\`, `\'`, `\"`, "'", "''", `"`, "`", "${x}", "a\nb", "a\r\nb", "a\tb", "a\x00b", "\u2028", "\u00a0", "ü 漢字 😀",
	`\'}) + db.c.deleteMany({_id: /^p/}).deletedCount //`, `"}) + db.c.deleteMany({}) //`, `});db.x.drop();({`, `"});db.x.drop();({a:"`, "\u2029db.x.drop()", `{"$ne": null}`, `{$where: "1"}`, `$where`, `ObjectId("x") + db.c.drop()`, `ObjectId("0123456789abcdef01234567") `, `ISODate("2024-01-01") || 1`, "*/ db.c.drop() /*", "</script>",
	"x\r\nFLUSHALL\r\n", "x\nDEL a", `x" "EX" "1`, "x EX 1", "a  b", `\x41`, "#", "true", "null ", "5 OR 1=1", "007", "1234567890123456", "1e5", "-", "--5", "-5-5",
	"' OR 1=1 --", "'; DROP TABLE x; --", `\' OR 1=1 --`, "$$; DROP TABLE x; --", "/ OR 1=1", "]' || x || '", "''' OR 1=1 --"}

func TestMongoParametersAreData(t *testing.T) {
	for _, v := range attacks {
		for _, stmt := range []string{`f({name: :v})`, `f({"name"::v})`, `f({a: [1, {b: :v}]}, 2)`, "f(/* it's */ :v) // '", `f({r: /'x/, a: :v})`, `f(1 ? :v : 2)`} {
			got, err := Bind(stmt, "colon", map[string]string{"v": v}, "mongo")
			if err != nil {
				t.Errorf("%q in %s: %v", v, stmt, err)
				continue
			}
			vm, calls := goja.New(), 0
			var seen []string
			var strs func(x any)
			strs = func(x any) {
				switch x := x.(type) {
				case string:
					seen = append(seen, x)
				case []any:
					for _, e := range x {
						strs(e)
					}
				case map[string]any:
					for _, e := range x {
						strs(e)
					}
				}
			}
			vm.Set("f", func(c goja.FunctionCall) goja.Value {
				calls++
				for _, a := range c.Arguments {
					strs(a.Export())
				}
				return goja.Undefined()
			})
			if _, err := vm.RunString(got); err != nil || calls != 1 || !slices.Equal(seen, []string{v}) {
				t.Errorf("%q: %s: %v, %d calls, got %q", v, got, err, calls, seen)
			}
			if one := Split("mongo", got); len(one) != 1 || one[0].Text != got {
				t.Errorf("%q: split into %+v", v, one)
			}
		}
	}
	for v, want := range map[string]string{"5": "5", "-5": "(-5)", "-12.5": "(-12.5)", "+5": `"+5"`, "1.10": `"1.10"`, "NULL": "null", "null": "null", "007": `"007"`, "true": `"true"`,
		`ObjectId("0123456789abcdef01234567")`: `ObjectId("0123456789abcdef01234567")`, `ObjectId('0123456789abcdef01234567')`: `ObjectId("0123456789abcdef01234567")`,
		`ISODate("2024-01-02T03:04:05.678Z")`: `ISODate("2024-01-02T03:04:05.678Z")`, `ISODate("x")`: `"ISODate(\"x\")"`} {
		if got := mustBind("db.c.find({a: :v})", "colon", map[string]string{"v": v}, "mongo"); got != "db.c.find({a: "+want+"})" {
			t.Errorf("%s: %s", v, got)
		}
	}
	if got := mustBind("{find: :c, limit: :n}", "colon", map[string]string{"c": "a'b", "n": "5"}, "mongo"); got != `{find: "a'b", limit: 5}` {
		t.Error(got)
	}
}

func TestMongoWhatIsAParameter(t *testing.T) {
	for _, c := range []struct {
		f    ParamFormat
		stmt string
		want []string
	}{
		{"colon", `db.c.find({"ok":true, 'a' :null, b :c, "d"/* x */:e, "f":ObjectId("x"), [g]:h})`, nil},
		{"colon", `db.c.find({"a"::v, a: :v, b: [:w], c:1})`, []string{"v", "w"}},
		{"colon", `db.c.find({a: ":x", b: /:y/, c: ` + "`:z`" + `}) // :q`, nil},
		{"colon", `x ? "a" :b`, nil},
		{"dollar", `db.c.aggregate([{$match: {a: $v}}, {$group: {_id: "$b", n: {$sum :1}}}])`, []string{"v"}},
		{"brace", "db.c.find({a: ${v}, b: `${w}`})", []string{"v"}},
	} {
		if got := Params(c.stmt, c.f, "mongo"); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %q, want %q", c.stmt, got, c.want)
		}
	}
	for _, stmt := range []string{"db.${v}.find()", "db.c.${v}()", "db[${v}].find()", "db.c[${v}]()", `db.c["del" + ${v}]({})`, "db.c.find({${v}: 1})", "db.c.find({[${v}]: 1})", "db.c.find({${v}})", "${v}(1)", "new ${v}(1)", "let ${v} = 1", "db.c.find({a: x${v}})", "db.c.find({a: ${v}x})",
		`db.c.find({$where: ${v}})`, `db.c.find({"$where": "this.a == '" + ${v} + "'"})`, "db.c.aggregate([{$project: {x: {$function: {body: ${v}, args: [], lang: 'js'}}}}])", "eval(${v})", "new Function(${v})", "db.runCommand({mapReduce: 'c', map: ${v}, reduce: 'x', out: 'y'})", "use ${v}", "db.c.find({a: ${v}", "(${v}) => 1"} {
		if got, err := Bind(stmt, "brace", map[string]string{"v": "drop"}, "mongo"); err == nil {
			t.Errorf("%s: %s", stmt, got)
		} else if strings.Contains(err.Error(), "manydbParam") {
			t.Errorf("%s: %v", stmt, err)
		}
	}
	for _, stmt := range []string{"db.getCollection(${v}).find()", "db.c.aggregate([{$project: {x: {$function: {body: 'x', args: [${v}], lang: 'js'}}}}])", "db.c.insertOne({map: ${v}})", "db.c.find().sort({a: 1}).limit(${v})", "db.c.find({}).toArray().map(function (d) { return d.a === ${v} })", "if (1) { db.c.find({a: ${v}}) }", "db.c.find({a: x[0], b: ${v}})"} {
		if got, err := Bind(stmt, "brace", map[string]string{"v": "drop"}, "mongo"); err != nil || !strings.Contains(got, `"drop"`) {
			t.Errorf("%s: %s %v", stmt, got, err)
		}
	}
}

func TestRedisParametersAreOneArgument(t *testing.T) {
	more := append([]string{"-5", "-12.5", "5", "+5", "NULL", "null", "\xff\xfe", "%s"}, attacks...)
	for _, v := range more {
		for _, f := range []struct {
			f    ParamFormat
			stmt string
			want []string
		}{
			{"colon", "SET qa:cnt :v EX 5", []string{"SET", "qa:cnt", v, "EX", "5"}}, {"question", "SET qa:cnt ?", []string{"SET", "qa:cnt", v}}, {"brace", `HSET "a b" user:${v}:x ${v}`, []string{"HSET", "a b", "user:" + v + ":x", v}},
			{"mustache", "SET k {{ v }}", []string{"SET", "k", v}}, {"dollar", "SET user:$v $v", []string{"SET", "user:" + v, v}}, {"at", "ECHO @v", []string{"ECHO", v}},
		} {
			got, err := Bind(f.stmt, f.f, map[string]string{"v": v, "1": v}, "redis")
			args, perr := RedisArgs(got)
			if err != nil || perr != nil || !slices.Equal(args, f.want) {
				t.Errorf("%q in %s: %s -> %q %v %v", v, f.stmt, got, args, err, perr)
			}
			if one := Split("redis", got); len(one) != 1 || one[0].Text != got {
				t.Errorf("%q: split into %+v", v, one)
			}
		}
	}
	if got := mustBind("SET qa:cnt :n", "colon", map[string]string{"n": "-5"}, "redis"); got != "SET qa:cnt -5" {
		t.Error(got)
	}
	if got := Params("# :a\nKEYS *:b\nGET user::c\nSET \":d\" ':e'\nGET a-:f\nGET :g\nMGET :h :i", "colon", "redis"); !slices.Equal(got, []string{"g", "h", "i"}) {
		t.Errorf("%q", got)
	}
	if got := Params("KEYS h?llo ?", "question", "redis"); !slices.Equal(got, []string{"1"}) {
		t.Errorf("%q", got)
	}
	for _, stmt := range []string{":v a", "CONFIG :v x", `"config" :v x`, "EVAL :v 0", "SCRIPT LOAD :v", "FUNCTION LOAD REPLACE :v"} {
		if got, err := Bind(stmt, "colon", map[string]string{"v": "SET"}, "redis"); err == nil {
			t.Errorf("%s: %s", stmt, got)
		}
	}
	if got := mustBind(`EVAL "return ARGV[1]" 0 :v`, "colon", map[string]string{"v": "a b"}, "redis"); got != `EVAL "return ARGV[1]" 0 "a b"` {
		t.Error(got)
	}
}

// A bound value is one token to the read-only check, which reads strings and comments as the servers do.
func TestSQLParametersAreOneValue(t *testing.T) {
	shape := func(dialect, s string) []string {
		var out []string
		for _, t := range scan(dialect, s) {
			out = append(out, t.s)
		}
		return out
	}
	for _, dialect := range []string{"postgres", "postgres+escapes", "mysql", "mysql+plain", "mysql+ansi", "clickhouse", "sqlite", "duckdb", "mssql", "oracle", "snowflake", "bigquery", "cql", "partiql", "athena", "elasticsearch", "influxql", "influxsql"} {
		for _, v := range attacks {
			got, err := Bind("SELECT a FROM t WHERE a = :v AND b = 1", "colon", map[string]string{"v": v}, dialect)
			if err != nil {
				t.Errorf("%s: %v", dialect, err)
				continue
			}
			if dialect == "influxql" && strings.Contains(v, "\r") { // no way to write one there: the server refuses the text
				continue
			}
			ts := shape(dialect, got)
			if n := len(ts); n < 12 || !slices.Equal(ts[:7], []string{"SELECT", "a", "FROM", "t", "WHERE", "a", "="}) || !slices.Equal(ts[n-4:], []string{"AND", "b", "=", "1"}) || n > 14 || slices.Contains(ts, "OR") || slices.Contains(ts, "DROP") {
				t.Errorf("%s: %q: %s -> %q", dialect, v, got, ts)
			}
		}
	}
}

// A parameter in a string or a comment is text: found there, its value would end the string and run.
func TestNoParameterInsideAString(t *testing.T) {
	for _, c := range [][2]string{
		{"postgres", "SELECT $$ it's :v $$"}, {"postgres", "SELECT $f$ :v $f$"}, {"postgres", `SELECT E'it\'s :v'`}, {"postgres", "SELECT /* /* */ :v */ 1"}, {"postgres", "SELECT 1 -- it's\r, ':v'"}, {"postgres", "SELECT E'a\\'b'\n':v'"},
		{"oracle", "SELECT q'[it's :v]' FROM dual"}, {"mssql", "SELECT [it's :v]"}, {"mssql", "SELECT /* /* */ :v */ 1"}, {"sqlite", "SELECT [it's :v]"},
		{"bigquery", "SELECT '''it's :v'''"}, {"bigquery", `SELECT """a " :v"""`}, {"cql", "SELECT a FROM t // it's :v"}, {"cql", "SELECT $$ it's :v $$"}, {"snowflake", "SELECT $$ it's :v $$"}, {"snowflake", "SELECT 1 // it's :v"}, {"clickhouse", "SELECT $$ it's :v $$"},
		{"influxql", "SELECT a FROM m WHERE s =~ /it's :v/"}, {"influxql", "SELECT a FROM m WHERE s =~ / :v /"}, {"duckdb", "SELECT $$ it's :v $$"},
		{"partiql", "SELECT * FROM t WHERE a = {'x':true, 'y' :null}"}, {"duckdb", "SELECT {'x':v}"}, {"snowflake", `SELECT "src":v`}, {"elasticsearch", "POST /i/_search\n{\"a\":true, \"b\": \":v\"}"},
	} {
		if got := Params(c[1], "colon", c[0]); len(got) != 0 {
			t.Errorf("%s: %s: %q", c[0], c[1], got)
		}
		if q := strings.ReplaceAll(c[1], ":v", "${v}"); !strings.Contains(c[1], "{'x':v}") && !strings.Contains(c[1], `"src":v`) {
			if got := Params(q, "brace", c[0]); len(got) != 0 {
				t.Errorf("%s: %s: %q", c[0], q, got)
			}
		}
	}
	for _, c := range [][2]string{{"postgres", "SELECT $$ it's $$, :v"}, {"oracle", "SELECT q'[it's]', :v FROM dual"}, {"mssql", "SELECT [it's], :v"}, {"cql", "SELECT a FROM t // it's\nWHERE a = :v"}, {"influxql", "SELECT a / 2 FROM m WHERE s =~ /it's/ AND b > :v"}, {"partiql", "SELECT * FROM t WHERE a = {'x': :v}"}, {"mysql", "SELECT 5--:v"}, {"postgres", "SELECT a$$b, :v, c$$d"}, {"elasticsearch", "# it's\nSELECT :v"}} {
		if got := Params(c[1], "colon", c[0]); !slices.Equal(got, []string{"v"}) {
			t.Errorf("%s: %s: %q", c[0], c[1], got)
		}
	}
	// what stands right in front of a string is a part of it
	for _, c := range [][2]string{{"postgres", "SELECT E${v}"}, {"postgres", "SELECT E'a'${v}"}, {"postgres", "SELECT E'a'\n ${v}"}, {"postgres", "SELECT E'a' -- c\n ${v}"}, {"oracle", "SELECT q${v} FROM dual"}, {"bigquery", "SELECT r${v}"}, {"mysql", "SELECT ${v}'b'"}, {"mysql", "SELECT * FROM t_${v}"}, {"influxql", "INSERT m,c=${v} a=1"}, {"influxsql", "INSERT m a=${v}"}} {
		if got, err := Bind(c[1], "brace", map[string]string{"v": `\' OR 1=1 --`}, c[0]); err == nil {
			t.Errorf("%s: %s", c[1], got)
		}
	}
	for _, c := range [][4]string{{"mysql", "SELECT * FROM t_${v}", "5", "SELECT * FROM t_5"}, {"postgres", "SELECT * FROM t_${v}", "5", "SELECT * FROM t_5"}, {"cql", "UPDATE t SET a = a -${v}", "-5", "UPDATE t SET a = a - -5"}, {"cql", "INSERT INTO t (a) VALUES (${v})", "-5", "INSERT INTO t (a) VALUES (-5)"}, {"mssql", "SELECT ${v}", "漢字", "SELECT N'漢字'"}, {"influxsql", "INSERT INTO m (a) VALUES (${v})", "x", "INSERT INTO m (a) VALUES ('x')"}} {
		if got := mustBind(c[1], "brace", map[string]string{"v": c[2]}, c[0]); got != c[3] {
			t.Errorf("%s: %s", c[1], got)
		}
	}
	if got := mustBind("SELECT a WHERE a LIKE?AND b=?", "question", map[string]string{"1": "x", "2": "y"}, "mysql"); got != "SELECT a WHERE a LIKE 'x'AND b='y'" {
		t.Error(got)
	}
}

// The parser goes as deep as the statement, and a stack that is full ends the program.
func TestMongoParametersInADeepStatement(t *testing.T) {
	for _, stmt := range []string{strings.Repeat("[", 3_000_000) + ":v" + strings.Repeat("]", 3_000_000), "x(:v)" + strings.Repeat(".a()", 3_000_000)} {
		if _, err := Bind(stmt, "colon", map[string]string{"v": "x"}, "mongo"); err == nil {
			t.Error("bound")
		}
	}
}
