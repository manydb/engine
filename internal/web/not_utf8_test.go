package web

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/clickhouse"
)

// JSON holds only Unicode, SQLite and ClickHouse any bytes in a text: the browser gets such a text as \x and hex digits, and what it
// sends back is the bytes again (engine#1128).
func TestTextThatIsNotUTF8IsStoredAsItWas(t *testing.T) {
	conns := map[string]config.Connection{"sqlite": {Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "t.db")}}
	if u := os.Getenv("MANYDB_TEST_URL_CLICKHOUSE"); os.Getenv("MANYDB_INTEGRATION") != "" && u != "" {
		c, err := config.ParseURL(u)
		if err != nil {
			t.Fatal(err)
		}
		conns["clickhouse"] = c
	}
	for name, conn := range conns {
		t.Run(name, func(t *testing.T) {
			e, _ := realEnv(t, conn)
			p := "/api/sessions/" + e.open()
			exec := func(q string) map[string]any {
				t.Helper()
				r := e.ok("POST", p+"/exec", map[string]any{"text": q})["results"].([]any)[0].(map[string]any)
				if r["error"] != nil {
					t.Fatalf("%s: %v", q, r["error"])
				}
				return r
			}
			schema := "main"
			if name == "sqlite" {
				exec("CREATE TABLE qa8_notutf8 (id INTEGER PRIMARY KEY, n TEXT, s TEXT)")
				exec(`INSERT INTO qa8_notutf8 VALUES (1, 'x', CAST(X'61ff62' AS TEXT)), (2, 'x', '\x00ff'), (3, 'x', ''), (4, 'x', NULL)`)
			} else {
				schema = fmt.Sprint(exec("SELECT currentDatabase()")["cells"].([]any)[0].([]any)[0])
				exec("DROP TABLE IF EXISTS qa8_notutf8")
				exec("CREATE TABLE qa8_notutf8 (id Int64, n Nullable(String), s Nullable(String)) ENGINE = MergeTree ORDER BY id SETTINGS allow_nullable_key = 1")
				defer exec("DROP TABLE qa8_notutf8")
				exec(`INSERT INTO qa8_notutf8 VALUES (1, 'x', unhex('61ff62')), (2, 'x', '\\x00ff'), (3, 'x', ''), (4, 'x', NULL)`)
			}
			load := func() map[string]any {
				t.Helper()
				return e.ok("POST", p+"/rows", map[string]any{"ref": map[string]string{"Schema": schema, "Name": "qa8_notutf8", "Kind": "table"}, "sort": []any{map[string]any{"Column": "id"}}})
			}
			save := func(body map[string]any) (int, map[string]any) {
				t.Helper()
				body["resultId"] = load()["resultId"]
				code, pl := e.call("POST", p+"/plan", body, "tok")
				if code != 200 {
					return code, pl
				}
				if s := fmt.Sprint(pl["statements"]); strings.Contains(s, "\ufffd") {
					t.Errorf("the preview is not what is stored: %s", s)
				}
				return e.call("POST", p+"/apply", map[string]any{"planId": pl["planId"], "confirmed": true}, "tok")
			}
			hex := func(id int) string {
				t.Helper()
				return fmt.Sprint(exec(fmt.Sprintf("SELECT n, CASE WHEN s IS NULL THEN 'null' ELSE hex(s) END FROM qa8_notutf8 WHERE id = %d", id))["cells"])
			}
			for from, r := range map[string]map[string]any{"table": load(), "query": exec("SELECT * FROM qa8_notutf8 ORDER BY id")} {
				if got := fmt.Sprint(r["cells"].([]any)[0], r["cells"].([]any)[1], r["notText"]); got != `[1 x \x61ff62] [2 x \x00ff] map[0:[2]]` {
					t.Errorf("%s: %s", from, got)
				}
			}
			// Filter by this cell and Follow foreign key send what the page shows of the cell (engine#1144)
			for op, want := range map[string]string{"=": "[[1 x \\x61ff62]]", "<>": `[[2 x \x00ff] [3 x ]]`, "IN": "[[1 x \\x61ff62]]"} {
				r := e.ok("POST", p+"/rows", map[string]any{"ref": map[string]string{"Schema": schema, "Name": "qa8_notutf8", "Kind": "table"}, "sort": []any{map[string]any{"Column": "id"}},
					"filters": map[string]any{"Filters": []any{map[string]any{"Column": "s", "Op": op, "Value": load()["cells"].([]any)[0].([]any)[2], "Enabled": true}}}})
				if got := fmt.Sprint(r["cells"]); got != want {
					t.Errorf("%s: %s, want %s", op, got, want)
				}
			}
			if name == "clickhouse" { // a text of a fixed length, shorter than what its cell shows
				exec("DROP TABLE IF EXISTS qa10_notutf8_fixed")
				exec("CREATE TABLE qa10_notutf8_fixed (id Int64, f FixedString(3), l LowCardinality(Nullable(String))) ENGINE = MergeTree ORDER BY id")
				defer exec("DROP TABLE qa10_notutf8_fixed")
				exec("INSERT INTO qa10_notutf8_fixed VALUES (1, unhex('61ff62'), unhex('61ff62')), (2, 'abc', 'abc')")
				for _, col := range []string{"f", "l"} {
					for op, want := range map[string]string{"=": "[[1]]", "<>": "[[2]]", "IN": "[[1]]", "NOT IN": "[[2]]"} {
						r := e.ok("POST", p+"/rows", map[string]any{"ref": map[string]string{"Schema": schema, "Name": "qa10_notutf8_fixed", "Kind": "table"}, "columns": []string{"id"},
							"filters": map[string]any{"Filters": []any{map[string]any{"Column": col, "Op": op, "Value": `\x61ff62`, "Enabled": true}}}})
						if got := fmt.Sprint(r["cells"]); got != want {
							t.Errorf("%s %s: %s, want %s", col, op, got, want)
						}
					}
				}
			}
			set := func(id, s any) map[string]any { return map[string]any{"id": id, "n": "x", "s": s} }
			null := map[string]string{"$": "null"}
			// a copy as a page before this change sends it, with the row it is of; the last one was loaded from the engine of before
			if code, out := save(map[string]any{"inserts": []any{set("11", `\x61ff62`), set("12", `\x00ff`), set("13", ""), set("14", null), set("15", "a\ufffdb")}, "from": []int{0, 1, 2, 3, 0}}); code != 200 {
				t.Fatal(out)
			}
			// the paste of a copied row: there is no row to look at
			if code, out := save(map[string]any{"inserts": []any{set("21", map[string]string{"$text": "61ff62"}), set("22", `\x00ff`)}}); code != 200 {
				t.Fatal(out)
			}
			// the same from a page that knows neither, as the web build before this change: what it shows is the cell it shows it for
			if code, out := save(map[string]any{"inserts": []any{set("31", `\x61ff62`), set("32", `\x00ff`), set("33", `\x61fe`)}}); code != 200 {
				t.Fatal(out)
			}
			if code, out := save(map[string]any{"inserts": []any{set("34", "a\ufffdb")}}); code != 400 || !strings.Contains(fmt.Sprint(out["error"]), "not UTF-8") {
				t.Errorf("the shown text was taken for the value: %d %v", code, out)
			}
			up := func(set map[string]any) (int, map[string]any) {
				return save(map[string]any{"updates": []any{map[string]any{"row": 0, "key": map[string]string{"id": "1"}, "set": set}}})
			}
			if code, out := up(map[string]any{"n": "y"}); code != 200 {
				t.Fatal(out)
			}
			for id, want := range map[int]string{1: "[[y 61FF62]]", 11: "[[x 61FF62]]", 12: "[[x 5C7830306666]]", 13: "[[x ]]", 14: "[[x null]]", 15: "[[x 61FF62]]", 21: "[[x 61FF62]]", 22: "[[x 5C7830306666]]", 31: "[[x 61FF62]]", 32: "[[x 5C7830306666]]", 33: "[[x 5C7836316665]]"} {
				if got := hex(id); got != want {
					t.Errorf("row %d: %s, want %s", id, got, want)
				}
			}
			if code, out := up(map[string]any{"s": "a\ufffdb"}); code != 400 || !strings.Contains(fmt.Sprint(out["error"]), "not UTF-8") {
				t.Errorf("the shown text was taken for the value: %d %v", code, out)
			}
			for _, x := range [][2]string{{`\x61ff63`, "[[y 61FF63]]"}, {`\x6162`, "[[y 6162]]"}} {
				if code, out := up(map[string]any{"s": x[0]}); code != 200 || hex(1) != x[1] {
					t.Errorf("%s typed: %v %s", x[0], out, hex(1))
				}
			}
			if name == "sqlite" {
				if got := fmt.Sprint(exec("SELECT DISTINCT typeof(s) FROM qa8_notutf8 WHERE s IS NOT NULL")["cells"]); got != "[[text]]" {
					t.Errorf("stored as %s", got)
				}
			}
		})
	}
}

// A key can be such a text too, and the marks go with the parts that a result is sent in.
func TestNotUTF8KeyAndMarks(t *testing.T) {
	c := &cached{ref: db.ObjRef{Name: "t"}, cols: []db.Column{{Name: "k", Type: "TEXT", PK: true}, {Name: "v", Type: "TEXT"}},
		res: &db.Result{Columns: []db.ResultColumn{{Name: "k"}, {Name: "v"}}, Rows: [][]any{{"a\xff", "x"}}}}
	var req editReq
	if err := json.Unmarshal([]byte(`{"updates":[{"row":0,"key":{"k":"\\x61ff"},"set":{"v":"y"}}]}`), &req); err != nil {
		t.Fatal(err)
	}
	if ch, err := buildChanges(c, req); err != nil || ch[0].Key[0].Val != "a\xff" {
		t.Errorf("%v %v", ch, err)
	}
	for _, bad := range []string{`{"$text":"6"}`, `{"$text":"xy"}`} {
		if new(Val).UnmarshalJSON([]byte(bad)) == nil {
			t.Errorf("%s was accepted", bad)
		}
	}
	if _, _, err := shownText(func() []any { return []any{"a\xff", `\x61ff`} }, `\x61ff`); err == nil {
		t.Error("one text for two values was accepted")
	}
	m := notTextOf([][]any{{"a", nil}, {[]byte{0xff}, "\xff"}, {"\xfe", "\xff"}})
	if want := (cellMarks{1: {1}, 2: {0, 1}}); !reflect.DeepEqual(m, want) || !reflect.DeepEqual(m.part(2, 100), cellMarks{0: {0, 1}}) || len(m.part(0, 1)) != 0 {
		t.Errorf("%v", m)
	}
	var b bytes.Buffer
	if err := encodeJSON(&b, resultJSON{rows: [][]any{{"a\xff"}}, NotText: cellMarks{0: {0}}}); err != nil || !strings.Contains(b.String(), `"notText":{"0":[0]}`) || !strings.Contains(b.String(), `[["\\x61ff"]]`) {
		t.Errorf("%s %v", b.String(), err)
	}
}

// engine#1148: SQLite takes a text that reads like binary data in a BLOB column, and binary data in any other. The page is told which cells are
// such a text, and says what a copied cell is.
func TestTextThatReadsLikeBytes(t *testing.T) {
	e, _ := realEnv(t, config.Connection{Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "t.db")})
	p := "/api/sessions/" + e.open()
	exec := func(q string) map[string]any {
		t.Helper()
		r := e.ok("POST", p+"/exec", map[string]any{"text": q})["results"].([]any)[0].(map[string]any)
		if r["error"] != nil {
			t.Fatalf("%s: %v", q, r["error"])
		}
		return r
	}
	exec("CREATE TABLE m (id INTEGER PRIMARY KEY, b BLOB, s TEXT)")
	exec(`INSERT INTO m VALUES (1, '\x00ff', X'00ff'), (2, X'00ff', '\x00ff'), (3, 'x', NULL)`)
	load := e.ok("POST", p+"/rows", map[string]any{"ref": map[string]string{"Schema": "main", "Name": "m", "Kind": "table"}, "sort": []any{map[string]any{"Column": "id"}}})
	for from, r := range map[string]map[string]any{"table": load, "query": exec("SELECT * FROM m ORDER BY id")} {
		if got := fmt.Sprint(r["isText"], r["notText"]); got != "map[0:[1] 1:[2]] <nil>" {
			t.Errorf("%s: %s", from, got)
		}
	}
	text, data := map[string]string{"$text": "5c7830306666"}, map[string]string{"$bytes": "00ff"}
	pl := e.ok("POST", p+"/plan", map[string]any{"resultId": load["resultId"], "updates": []any{map[string]any{"row": 2, "key": map[string]string{"id": "3"}, "set": map[string]any{"b": text, "s": data}}},
		"inserts": []any{map[string]any{"id": "11", "b": text, "s": data}, map[string]any{"id": "12", "b": data, "s": text}, map[string]any{"id": "13", "b": `\x00ff`, "s": `\x00ff`}}})
	e.ok("POST", p+"/apply", map[string]any{"planId": pl["planId"], "confirmed": true})
	want := "[[3 text 5C7830306666 blob 00FF] [11 text 5C7830306666 blob 00FF] [12 blob 00FF text 5C7830306666] [13 blob 00FF text 5C7830306666]]"
	if got := fmt.Sprint(exec("SELECT id, typeof(b), hex(b), typeof(s), hex(s) FROM m WHERE id > 2 ORDER BY id")["cells"]); got != want {
		t.Errorf("stored %s", got)
	}
	if new(Val).UnmarshalJSON([]byte(`{"$bytes":"6"}`)) == nil {
		t.Error("half a byte was accepted")
	}
}
