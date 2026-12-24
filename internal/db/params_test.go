package db

import (
	"reflect"
	"strings"
	"testing"
)

func TestParams(t *testing.T) {
	for _, c := range []struct {
		f    ParamFormat
		sql  string
		want []string
	}{
		{"colon", "select a::int, :id, :name, :id, ':no' -- :c\n/* :d */", []string{"id", "name"}},
		{"dollar", "select $1, $a, $$x$$, $b, $a", []string{"a", "b"}},
		{"at", "select @a, @@v, '@s', @b", []string{"a", "b"}},
		{"brace", "select ${a}, ${ b }, ${a b}, '${s}'", []string{"a", "b"}},
		{"mustache", "select {{a}}, {{ b }}, {{a}}", []string{"a", "b"}},
		{"question", "select ?, '?', ?", []string{"1", "2"}},
	} {
		if got := Params(c.sql, c.f, ""); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v want %v", c.f, got, c.want)
		}
	}
}

func TestBind(t *testing.T) {
	v := map[string]string{"a": "5", "b": "it's", "c": "null", "d": `x\y`, "1": "z"}
	if got, want := mustBind("x=:a and y=:b and z=:c and ':a' and w=:d and q=:zz::int", "colon", v, "postgres"), `x='5' and y='it''s' and z=null and ':a' and w='x\y' and q=:zz::int`; got != want {
		t.Error(got)
	}
	if got, want := mustBind("w=:d", "colon", v, "mysql"), `w='x\\y'`; got != want {
		t.Error(got)
	}
	if got, want := mustBind("a=? and {{a}}", "question", v, "postgres"), "a='z' and {{a}}"; got != want {
		t.Error(got)
	}
	if got, want := mustBind("a={{ a }} b=${b}", "mustache", v, "postgres"), "a='5' b=${b}"; got != want {
		t.Error(got)
	}
}

func TestParamsScanEdges(t *testing.T) {
	if got := Params(`select 'it\'s :a', :b`, "colon", "mysql"); !reflect.DeepEqual(got, []string{"b"}) {
		t.Errorf("backslash: %v", got)
	}
	if got := Params(`select arr[i:j], a$b, user@host, :naïve`, "colon", ""); !reflect.DeepEqual(got, []string{"naïve"}) {
		t.Errorf("word: %v", got)
	}
	if got := mustBind("a=:a b=:b c=:c", "colon", map[string]string{"a": "007", "b": "1234567890123456", "c": "1.5"}, ""); got != "a='007' b='1234567890123456' c=1.5" {
		t.Error(got)
	}
}

func TestBindNegative(t *testing.T) {
	if got := mustBind("a -:n", "colon", map[string]string{"n": "-5"}, "postgres"); got != "a -(-5)" {
		t.Error(got)
	}
}

func TestBindBackslashDialects(t *testing.T) {
	v := map[string]string{"p": "it's \\' OR 1=1\n"}
	for d, want := range map[string]string{
		"bigquery":  `SELECT 'it\'s \\\' OR 1=1\n'`,
		"snowflake": `SELECT 'it''s \\'' OR 1=1` + "\n'",
		"postgres":  `SELECT 'it''s \'' OR 1=1` + "\n'",
	} {
		if got := mustBind("SELECT :p", "colon", v, d); got != want {
			t.Errorf("%s: %s", d, got)
		}
	}
	if got := Params(`SELECT 'it\'s :x' || :y`, "colon", "bigquery"); len(got) != 1 || got[0] != "y" {
		t.Errorf("a parameter inside a string: %q", got)
	}
	bq, _ := DialectFor("bigquery")
	if got := bq.Literal("it's\n\\"); got != `'it\'s\n\\'` {
		t.Errorf("literal %s", got)
	}
}

func mustBind(sql string, f ParamFormat, vals map[string]string, dialect string) string {
	out, err := Bind(sql, f, vals, dialect)
	if err != nil {
		return "error: " + err.Error()
	}
	return out
}

// Positional parameters are counted through the statements of a run, names are shared.
func TestRunParams(t *testing.T) {
	stmts := func(d, text string) []Stmt { return Split(d, text) }
	for _, c := range []struct {
		dialect, text string
		f             ParamFormat
		groups        string
		vals          map[string]string
		want          string
	}{
		{"postgres", "-- one\ninsert into t values (1, ?);\nselect '?';\ninsert into t\n values (?, ?)", "question", "insert into t values (1, ?): 1|insert into t values (?, ?): 2 3", map[string]string{"1": "a", "2": "b", "3": "c"}, "insert into t values (1, 'a')|select '?'|insert into t\n values ('b', 'c')"},
		{"postgres", "select ?, ?", "question", ": 1 2", map[string]string{"1": "a", "2": "b"}, "select 'a', 'b'"},
		{"postgres", "select :a, :b; select :b, :c", "colon", ": a b c", map[string]string{"a": "x", "b": "y", "c": "z"}, "select 'x', 'y'|select 'y', 'z'"},
		{"redis", "SET a ?\nSET b ?", "question", "SET a ?: 1|SET b ?: 2", map[string]string{"1": "x", "2": "y"}, `SET a x|SET b y`},
		{"mongo", "db.a.find({x: ?}); db.b.find({x: ?})", "question", "db.a.find({x: ?}): 1|db.b.find({x: ?}): 2", map[string]string{"1": "x", "2": "y"}, `db.a.find({x: "x"})|db.b.find({x: "y"})`},
		{"postgres", "select 1; select 2", "question", "", nil, "select 1|select 2"},
	} {
		var groups, bound []string
		in := stmts(c.dialect, c.text)
		for _, g := range RunParams(in, c.f, c.dialect) {
			groups = append(groups, g.Statement+": "+strings.Join(g.Names, " "))
		}
		if got := strings.Join(groups, "|"); got != c.groups {
			t.Errorf("%s: groups %q, want %q", c.text, got, c.groups)
		}
		out, err := BindRun(in, c.f, c.vals, c.dialect, ParamTypes{})
		if err != nil {
			t.Errorf("%s: %v", c.text, err)
		}
		for _, s := range out {
			bound = append(bound, strings.TrimSpace(strings.TrimPrefix(s.Text, "-- one\n")))
		}
		if got := strings.Join(bound, "|"); got != c.want {
			t.Errorf("%s: bound %q, want %q", c.text, got, c.want)
		}
	}
	// the message names the parameter as the dialog does
	if _, err := BindRun(Split("redis", "GET ?\n? a"), "question", map[string]string{"1": "a", "2": "b"}, "redis", ParamTypes{}); err == nil || !strings.Contains(err.Error(), "parameter 2") {
		t.Errorf("err = %v", err)
	}
}

// The colons a dialect has itself are no parameters, and those beside them still are.
func TestColonsThatAreNoParameters(t *testing.T) {
	casts := []string{`'2024-01-01'::date`, `'{"a":1}'::jsonb -> 'a'`, `"Col"::text`, `'x' ::text`, `'x':: text`, `a::text`, `a ::text`, `(1)::int`, `f(x) ::int`, `a[1]::int`, `'1'::text::int`, `a::numeric(10, 2)::text`, `(a::int)::text`, `0:::INT8`, `'1':::string`, `x ::: int`, `mod(a, 4:::INT8)::int`, `'a':::STRING::BYTES`, `ARRAY[1:::INT8, 2:::INT8]:::INT8[]`, `/* c */ 'x'/* c */::text`, `t."Col"::text`, `ARRAY['a','b']::text[]`}
	none := map[string][]string{
		"postgres":   {`a[1:2]`, `a[i:j]`, `a[(i):j]`, `a[: i]`, `a[b[1]:j]`, `x'00'::bytea`, `e'a\'b'::text`, `$$x$$::text`, `'12:30:45'::time`, `':a'::text`, `"a:b"::text`, `'$.a ? (@ == ":x")'::jsonpath`, `a->'b'::text`},
		"duckdb":     {`a[1:2]`, `a[(i):j]`, `{'a':b, 'c' :d}`, `{a:b}`},
		"clickhouse": {`x ? a :b`, `x ? 1 :b`, `x ? f(a) :b`, `x ? 'a' :b`, `x ? y ? 1 :b :c`, `x?a:b`, `map('a':b)`, `{'a':b}`},
		"snowflake":  {`src:a.b`, `src:a::int`, `src[0]:name`, `src['k']:name::text`, `"Src":name`, `parse_json(x):name`},
		"mssql":      {`geography::Parse('x')`, `(1)::x`},
		"mysql":      {`@a:=1`, `@a := b`, `@a:=b`, `'12:30'`, `lbl:LOOP`},
		"oracle":     {`x:=y`, `x := y`, `:new.id`, `:OLD.id`, `:new . id`, `<<lbl>> y`, `TIME '12:30:45'`},
		"partiql":    {`{'a':b}`, `{'a' :b}`},
		"cql":        {`{'a':b}`, `'12:30'`},
		"influxql":   {`"f"::field`, `f::tag`},
		"bigquery":   {`'a:b'`, `r'a:b'`},
		"sqlite":     {`':a'`, `"a:b"`, `[a :b]`},
	}
	for _, d := range []string{"postgres", "postgres+escapes", "postgres+redshift", "postgres+cockroach", "duckdb", "clickhouse", "snowflake", "elasticsearch", ""} {
		none[d] = append(none[d], casts...)
	}
	for d, list := range none {
		for _, s := range list {
			if got := Params("select "+s+", 1", "colon", d); len(got) > 0 {
				t.Errorf("%s: %s: takes %q for parameters", d, s, got)
			}
			if got := Params("select "+s+", :v, "+s, "colon", d); !reflect.DeepEqual(got, []string{"v"}) {
				t.Errorf("%s: %s with :v beside it: %q", d, s, got)
			}
		}
	}
	for _, c := range []struct {
		dialect, sql string
		want         []string
	}{
		{"postgres", `select :v::int, (:a)::text, a[:i], a[:i::int], a[1: :j], 'x'::text || :b, f(x) = :c, '1'::int+:d`, []string{"v", "a", "i", "j", "b", "c", "d"}},
		{"postgres", `select distinct on (a) :v from t`, []string{"v"}},
		{"postgres", `select 1:::int + :n::int + :m:::int`, []string{"n", "m"}},
		{"clickhouse", `select x ? :a : :b, x ? f(:c) :d, x ? y AND :e : 1, 'a'::String = :g`, []string{"a", "b", "c", "e", "g"}},
		{"clickhouse", `select * from t where a = 1 and b in (:v) limit :n`, []string{"v", "n"}},
		{"mysql", `select @a:=:v, @b := :w`, []string{"v", "w"}},
		{"oracle", `begin x := :v; y:=:w; z(:new, :old.id); end;`, []string{"v", "w", "new"}},
		{"partiql", `{'a'::v, 'b': :w}`, []string{"v", "w"}},
		{"cql", `{'a'::v, 'b': :w}`, []string{"v", "w"}},
		{"snowflake", `select src:a = :v, src[0]:b::int = :w`, []string{"v", "w"}},
	} {
		if got := Params(c.sql, "colon", c.dialect); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %s: %q, want %q", c.dialect, c.sql, got, c.want)
		}
	}
}

// PostgreSQL's ?, ?| and ?& ask whether a document has a key: with a value on both sides they are no positional parameter.
func TestQuestionMarksOfJSONB(t *testing.T) {
	for sql, want := range map[string]int{
		`d ? 'a'`: 0, `d ?| array['a', 'b']`: 0, `d ?& '{a,b}'`: 0, `(d -> 'x') ? E'a'`: 0, `"d" ?| ARRAY[?, ?]`: 2, `d ? ?`: 1, `d @? '$.a'`: 0, `d ? ('a')`: 0,
		`x = ? and d ? 'k' and y = ?`: 2, `x in (?, ?) limit ? offset ?`: 4, `x between ? and ?`: 2, `x = ?||'%'`: 1, `x = ?|4`: 1, `x like?`: 1, `d -> ? ? 'a'`: 1, `x = ? -- 'a'`: 1,
	} {
		if got := len(Params("select * from t where "+sql, "question", "postgres")); got != want {
			t.Errorf("%s: %d parameters, want %d", sql, got, want)
		}
	}
	if got := mustBind("d ? 'k' and x = ? and d ?| array[?]", "question", map[string]string{"1": "a", "2": "b"}, "postgres"); got != "d ? 'k' and x = 'a' and d ?| array['b']" {
		t.Error(got)
	}
	if got := Params("select x ? 'a' : 'b'", "question", "clickhouse"); len(got) != 1 {
		t.Errorf("only PostgreSQL has the operator: %q", got)
	}
}
