package web

import (
	"fmt"
	"io"
	"manydb/internal/config"
	"manydb/internal/db"
	"path/filepath"
	"strings"
	"testing"
)

func TestFormatParamsChart(t *testing.T) {
	e := newEnvCfg(t, "", func(c *config.Config) { c.Editor.QueryParams = true })
	id := e.open()
	f := e.ok("POST", "/api/format", map[string]any{"text": "select a,b from t where x=1", "mode": "beautify"})
	if !strings.Contains(f["text"].(string), "\n") {
		t.Fatalf("beautify: %v", f)
	}
	if u := e.ok("POST", "/api/format", map[string]any{"text": "select a\n  from t", "mode": "uglify"}); strings.Contains(u["text"].(string), "\n") {
		t.Fatalf("uglify: %v", u)
	}
	// parameters: asked for first, then bound
	code, out := e.call("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "select :n"}, "tok")
	if code != 422 || out["params"].([]any)[0] != "n" {
		t.Fatalf("want the parameter names: %d %v", code, out)
	}
	e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "select :n", "vars": map[string]string{"n": "5"}})
	if got := e.fake.execs[len(e.fake.execs)-1]; got != "select 5" {
		t.Fatalf("bound statement: %q", got)
	}
	c := e.ok("POST", "/api/chart", map[string]any{"Stmt": "-- piechart\nselect", "Columns": []string{"k", "n"}, "Cells": [][]any{{"a", "1"}, {"b", "5"}}})
	if c["kind"] != "pie" || c["labels"].([]any)[0] != "b" {
		t.Fatalf("chart: %v", c)
	}
}

func TestChartSeries(t *testing.T) {
	e := newEnv(t, "")
	s := func(v string) *string { return &v }
	r := e.ok("POST", "/api/chart", map[string]any{"Stmt": "-- barchart x: k, y: a, b", "Columns": []string{"k", "a", "b"},
		"Cells": [][]*string{{s("x"), s("1"), s("2")}, {s("y"), s("3"), s("4")}}})
	series := r["series"].([]any)
	if len(series) != 2 || series[1].(map[string]any)["name"] != "b" {
		t.Fatalf("series = %v", r)
	}
}

func TestParamFormatOverrideAndCurrentStatement(t *testing.T) {
	e := newEnv(t, "")
	id := e.open()
	text := "select :a; select ${b} from t"
	r := e.ok("POST", "/api/params", map[string]any{"text": text, "dialect": "postgres", "paramFormat": "brace"})
	if p := r["params"].([]any); len(p) != 1 || p[0] != "b" {
		t.Fatalf("brace params = %v", p)
	}
	r = e.ok("POST", "/api/params", map[string]any{"text": text, "dialect": "postgres", "paramFormat": "colon", "current": true, "offset": 3})
	if p := r["params"].([]any); len(p) != 1 || p[0] != "a" {
		t.Fatalf("params of the first statement = %v", p)
	}
	// strings are read as the session reads them: without backslash escapes the first one ends at the \'
	e.fake.capsFn = func() db.Capabilities { return db.Capabilities{Dialect: "mysql", Editor: "sql", Strings: db.LexPlain} }
	r = e.ok("POST", "/api/params", map[string]any{"text": `select 'a\', :x, 'b'`, "dialect": "mysql", "session": id})
	if p := r["params"].([]any); len(p) != 1 || p[0] != "x" {
		t.Fatalf("params of a session without backslash escapes = %v", p)
	}
	e.fake.capsFn = nil
	code, out := e.call("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "select ${b}", "paramFormat": "brace"}, "tok")
	if code != 422 || out["params"].([]any)[0] != "b" {
		t.Fatalf("exec with an overriding format: %d %v", code, out)
	}
	e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "select ${b}", "paramFormat": "brace", "vars": map[string]string{"b": "1"}})
	if last := e.fake.execs[len(e.fake.execs)-1]; last != "select 1" {
		t.Fatalf("ran %q", last)
	}
}

// A page remembers by the text of a statement what it was run with, so the answer has it.
func TestParamsNameTheStatements(t *testing.T) {
	e := newEnv(t, "")
	for _, c := range []struct{ text, format, want string }{
		{"select ?; select 1;\n select ?, ? ;", "question", "[map[params:[1] statement:select ?] map[params:[2 3] statement:select ?, ?]]"},
		{"select :a, :b; select :b", "colon", "[map[params:[a b] statement:select :a, :b] map[params:[b] statement:select :b]]"},
		{"select ? ;\n", "colon", "[map[params:[] statement:select ?]]"},
	} {
		r := e.ok("POST", "/api/params", map[string]any{"text": c.text, "dialect": "postgres", "paramFormat": c.format})
		if got := fmt.Sprint(r["statements"]); got != c.want {
			t.Errorf("%q: %s, want %s", c.text, got, c.want)
		}
	}
}

// A parameter in a place that takes no value stops the whole run, before its first statement.
func TestParamWithoutAPlace(t *testing.T) {
	e := newEnv(t, "")
	id := e.open()
	e.fake.capsFn = func() db.Capabilities { return db.Capabilities{Dialect: "mongo", Editor: "mongo"} }
	before := len(e.fake.execs)
	code, out := e.call("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "db.a.find({x: :v}); db.a[:v]({})", "confirmed": true, "vars": map[string]string{"v": "drop"}}, "tok")
	if msg, _ := out["error"].(string); code != 400 || !strings.Contains(msg, "parameter v") || len(e.fake.execs) != before {
		t.Fatalf("%d %v, ran %q", code, out, e.fake.execs[before:])
	}
	e.ok("POST", "/api/sessions/"+id+"/exec", map[string]any{"text": "db.a.find({x: :v})", "vars": map[string]string{"v": `o'neil"`}})
	if last := e.fake.execs[len(e.fake.execs)-1]; last != `db.a.find({x: "o'neil\""})` {
		t.Fatalf("ran %s", last)
	}
}

// Another case or blank in JavaScript or in a Redis command is another statement.
func TestFormatIsForSQL(t *testing.T) {
	e := newEnv(t, "")
	id := e.open()
	for _, d := range []string{"mongo", "redis"} {
		for _, mode := range []string{"beautify", "uglify"} {
			if code, out := e.call("POST", "/api/format", map[string]any{"text": "db.a.deleteMany({order: 1})", "mode": mode, "dialect": d}, "tok"); code != 400 || !strings.Contains(out["error"].(string), "SQL editors only") {
				t.Errorf("%s %s: %d %v", d, mode, code, out)
			}
		}
	}
	e.fake.capsFn = func() db.Capabilities { return db.Capabilities{Dialect: "mysql", Editor: "sql", Strings: db.LexPlain} }
	if u := e.ok("POST", "/api/format", map[string]any{"text": `select 'a\',  'b  c'`, "mode": "uglify", "dialect": "mysql", "session": id}); u["text"] != `select 'a\', 'b  c'` {
		t.Errorf("a session without backslash escapes: %v", u)
	}
}

// Every ? of a run has its own value. The answer says which statement each belongs to.
func TestPositionalParamsOfSeveralStatements(t *testing.T) {
	e := newEnvCfg(t, "", func(c *config.Config) { c.Editor.ParamFormat = "question" })
	id := e.open()
	const text = "select 21, ?; select 22, ?"
	for _, path := range []string{"/api/params", "/api/sessions/" + id + "/exec"} {
		_, r := e.call("POST", path, map[string]any{"text": text, "dialect": "postgres", "session": id, "paramFormat": "question"}, "tok")
		by, _ := r["byStatement"].([]any)
		if fmt.Sprint(r["params"]) != "[1 2]" || len(by) != 2 || fmt.Sprint(by[1]) != "map[params:[2] statement:select 22, ?]" {
			t.Fatalf("%s: %v", path, r)
		}
	}
	exec := func(more map[string]any) (int, map[string]any) {
		more["text"], more["paramFormat"] = text, "question"
		return e.call("POST", "/api/sessions/"+id+"/exec", more, "tok")
	}
	before := len(e.fake.execs)
	if code, out := exec(map[string]any{"vars": map[string]string{"1": "a", "2": "b"}}); code != 200 || strings.Join(e.fake.execs[before:], "|") != "select 21, 'a'|select 22, 'b'" {
		t.Fatalf("%d %v ran %q", code, out, e.fake.execs[before:])
	}
	before = len(e.fake.execs)
	if code, out := exec(map[string]any{"current": true, "offset": 20, "vars": map[string]string{"1": "a", "2": "b"}}); code != 400 || len(e.fake.execs) != before {
		t.Fatalf("a value with no parameter must not be dropped: %d %v", code, out)
	}
	if code, out := exec(map[string]any{"current": true, "offset": 20, "vars": map[string]string{"1": "b"}}); code != 200 || e.fake.execs[len(e.fake.execs)-1] != "select 22, 'b'" {
		t.Fatalf("%d %v", code, out)
	}
}

// With query_params off, a statement refused because of a parameter says how to run it with values, on every way a run is answered.
func TestRefusedParameterSaysHowToRun(t *testing.T) {
	e, _ := realEnv(t, config.Connection{Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "a.db")})
	path := "/api/sessions/" + e.open() + "/exec"
	run := func(sql string) string {
		res := e.ok("POST", path, map[string]any{"text": sql})["results"].([]any)
		r := res[len(res)-1].(map[string]any)
		return fmt.Sprint(r["error"], r["message"])
	}
	const hint = "\n:a was sent as it is written. C-d M-v asks for its value and runs the statement with it; [editor] query_params = true asks on every run."
	if got := run("select 1; select :a"); !strings.HasPrefix(got, `missing named argument "a"`+hint) {
		t.Errorf("%q", got)
	}
	if got := run(strings.Repeat("select 1; ", summarizeOver) + "select :a"); !strings.Contains(got, hint) {
		t.Errorf("summary: %q", got)
	}
	if resp, _ := io.ReadAll(e.post(path+"/stream", map[string]any{"text": "select :a"}).Body); !strings.Contains(string(resp), "C-d M-v asks for its value") {
		t.Errorf("stream: %s", resp)
	}
	if got := run("select * from nosuch where a = :a"); strings.Contains(got, "sent as it is written") {
		t.Errorf("a missing table: %q", got)
	}
}
