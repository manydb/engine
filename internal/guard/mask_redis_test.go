package guard

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/redis"
)

func rows(cols string, cells ...any) *db.Result {
	res := &db.Result{HasRows: true}
	for _, c := range strings.Fields(cols) {
		res.Columns = append(res.Columns, db.ResultColumn{Name: c})
	}
	for i := 0; i < len(cells); i += len(res.Columns) {
		res.Rows = append(res.Rows, append([]any{}, cells[i:i+len(res.Columns)]...))
	}
	return res
}

// Replies as both protocols give them: RESP3 has maps, RESP2 has lists.
func TestRedisRepliesAreMasked(t *testing.T) {
	rules, _ := ParseRules([]string{"users.email"})
	const x = Masked
	for _, c := range []struct {
		stmt      string
		in        *db.Result
		want      []any // the last column
		wholeNote bool
	}{
		{"HGET u email", rows("value", "a@b.c"), []any{x}, false},
		{"HGET u EMAIL", rows("value", "a@b.c"), []any{x}, false},
		{"HGET u name", rows("value", "Ann"), []any{"Ann"}, false},
		{"HGET u profile", rows("value", `{"email":"a@b.c","n":1}`), []any{`{"email":"` + x + `","n":1}`}, false},
		{"HMGET u name email", rows("index value", 0, "Ann", 1, "a@b.c"), []any{"Ann", x}, false},
		{"HMGET u name email", rows("index value", 0, "Ann", 1, nil), []any{"Ann", nil}, false},
		{"HINCRBY u email 1", rows("value", int64(5)), []any{x}, false},
		{"HGETALL u", rows("key value", "email", "a@b.c", "name", "Ann"), []any{x, "Ann"}, false},
		{"HGETALL u", rows("index value", 0, "email", 1, "a@b.c", 2, "name", 3, "Ann"), []any{"email", x, "name", "Ann"}, false},
		{"HVALS u", rows("index value", 0, "a@b.c", 1, "Ann"), []any{x, x}, true},
		{"HSCAN u 0", rows("index value", 0, "0", 1, `["email","a@b.c","name","Ann"]`), []any{"0", `["email","` + x + `","name","Ann"]`}, false},
		{"HRANDFIELD u 2", rows("index value", 0, "email", 1, "name"), []any{"email", "name"}, false},
		{"HRANDFIELD u 2 WITHVALUES", rows("index value", 0, `["email","a@b.c"]`, 1, `["name","Ann"]`), []any{`["email","` + x + `"]`, `["name","Ann"]`}, false},
		{"HRANDFIELD u 2 WITHVALUES", rows("index value", 0, "email", 1, "a@b.c"), []any{"email", x}, false},
		{"HGETDEL u FIELDS 2 name email", rows("index value", 0, "Ann", 1, "a@b.c"), []any{"Ann", x}, false},
		{"SORT ids GET # GET u:*->email", rows("index value", 0, "1", 1, "a@b.c", 2, "2", 3, "b@b.c"), []any{"1", x, "2", x}, false},
		{"XRANGE s - +", rows("index value", 0, `["1-0",["email","a@b.c","name","Ann"]]`), []any{`["1-0",["email","` + x + `","name","Ann"]]`}, false},
		{"XREAD STREAMS s 0", rows("key value", "s", `[["1-0",["email","a@b.c"]]]`), []any{`[["1-0",["email","` + x + `"]]]`}, false},
		{"XREAD STREAMS 1-1 0", rows("index value", 0, `["1-1",[["1-0",["email","a@b.c"]]]]`), []any{`["1-1",[["1-0",["email","` + x + `"]]]]`}, false},
		{"XINFO STREAM s", rows("key value", "length", int64(1), "first-entry", `["1-0",["email","a@b.c"]]`), []any{int64(1), `["1-0",["email","` + x + `"]]`}, false},
		{"XAUTOCLAIM s g c 0 0", rows("index value", 0, "0-0", 1, `[["1-0",["email","a@b.c"]]]`, 2, "[]"), []any{"0-0", `[["1-0",["email","` + x + `"]]]`, "[]"}, false},
		{"EVAL_RO 'return redis.call(\"HGET\", KEYS[1], \"email\")' 1 u", rows("value", "a@b.c"), []any{x}, true},
		{"EVAL x 0", rows("key value", "a@b.c", int64(1)), []any{x}, true},
		{"DUMP u", rows("value", []byte("\x04\x05a@b.c")), []any{x}, true},
		{"SLOWLOG GET", rows("index value", 0, `[1,2,3,["HSET","u","email","a@b.c"]]`), []any{x}, true},
		{"JSON.GET d $.email", rows("value", `["a@b.c"]`), []any{x}, true},
		{"JSON.GET d", rows("value", `{"email":"a@b.c"}`), []any{`{"email":"` + x + `"}`}, false},
		{"GET d", rows("value", `{"email":"a@b.c"}`), []any{`{"email":"` + x + `"}`}, false},
		{"GET d", rows("value", `{ "name": "<Ann>" }`), []any{`{ "name": "<Ann>" }`}, false},
		{"SSCAN d 0", rows("index value", 0, "0", 1, `["{\"email\":\"a@b.c\"}"]`), []any{"0", `["{\"email\":\"` + x + `\"}"]`}, false},
		{"LRANGE l 0 -1", rows("index value", 0, "email", 1, "a"), []any{"email", "a"}, false},
	} {
		s := &session{Session: &stub{caps: db.Capabilities{Dialect: "redis"}}, rules: rules}
		s.mask(ctx, c.stmt, c.in)
		for i, r := range c.in.Rows {
			if fmt.Sprint(r[len(r)-1]) != fmt.Sprint(c.want[i]) {
				t.Errorf("%s: row %d is %v, want %v", c.stmt, i, r[len(r)-1], c.want[i])
			}
		}
		if noted := strings.Contains(c.in.Message, "not shown"); noted != c.wholeNote {
			t.Errorf("%s: message %q", c.stmt, c.in.Message)
		}
		if strings.Contains(fmt.Sprint(c.in.Rows), "a@b.c") {
			t.Errorf("%s: %v", c.stmt, c.in.Rows)
		}
	}
}

// The rows of a key, as the grid and the Json and Tree views of both UIs get them.
func TestRedisRowsAreMasked(t *testing.T) {
	rules, _ := ParseRules([]string{"user:*.email"})
	page := func(cols string, cells ...any) *db.Result {
		res := rows(cols, cells...)
		res.Docs = []string{`{"field":"email","value":"a@b.c"}`, `{"field":"name","value":"Ann"}`, `{"field":"doc","value":"{\"email\":\"a@b.c\"}"}`}
		return res
	}
	hash := func() *db.Result {
		return page("field value", "email", "a@b.c", "name", "Ann", "doc", `{"email":"a@b.c"}`)
	}
	const x = Masked
	for key, hidden := range map[string]bool{"user:1": true, "user:a/b": true, "order:1": false, `"user:\xff"`: true} {
		s := &session{Session: &stub{caps: db.Capabilities{Dialect: "redis"}, res: hash()}, rules: rules}
		res, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: key}})
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprint(res.Rows, res.Docs); strings.Contains(got, "a@b.c") == hidden || !strings.Contains(got, "Ann") {
			t.Errorf("%s: %s", key, got)
		}
		s = &session{Session: &stub{caps: db.Capabilities{Dialect: "redis"}, res: page("value", "a@b.c", "Ann", `{"email":"a@b.c"}`)}, rules: rules}
		if res, _ = s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: key}}); strings.Contains(fmt.Sprint(res.Rows), "a@b.c") == hidden {
			t.Errorf("%s, value alone: %v", key, res.Rows)
		}
	}
}

func TestRedisScriptsAndRenamesDoNotShowMaskedValues(t *testing.T) {
	rules, _ := ParseRules([]string{"email"})
	for script, shows := range map[string]bool{
		`HSET u name Ann email a@b.c`:       true,
		"HSET u name Ann\nEXPIRE u 10":      false,
		`HSET u name email`:                 false,
		`XADD s 1-0 name Ann`:               false,
		`XADD s 1-0 email a@b.c`:            true,
		`SET d "{\"email\":\"a@b.c\"}"`:     true,
		`JSON.SET d $ "{\"email\":\"a\"}"`:  true,
		`SADD m a@b.c`:                      false,
		`RPUSH l one "{\"email\":\"a@b\"}"`: true,
		``:                                  false,
	} {
		if got := redisScriptShows(rules, "u", script); got != shows {
			t.Errorf("%s: %v", script, got)
		}
	}
	change := func(field string, set ...db.KeyVal) db.Change {
		return db.Change{ObjRef: db.ObjRef{Name: "u"}, Kind: db.Update, Key: []db.KeyVal{{Col: "field", Val: field}}, Set: set}
	}
	if err := refuseRedisRename(rules, change("email", db.KeyVal{Col: "field", Val: "mail"})); err == nil {
		t.Error("a masked field was renamed")
	}
	for _, c := range []db.Change{change("name", db.KeyVal{Col: "field", Val: "n"}), change("email", db.KeyVal{Col: "value", Val: "new"}),
		change("email", db.KeyVal{Col: "field", Val: "mail"}, db.KeyVal{Col: "value", Val: "new"})} {
		if err := refuseRedisRename(rules, c); err != nil {
			t.Error(err)
		}
	}
}

// The commands against a real server: no way of reading a hash or a stream shows the masked field, and the others do show.
func TestRedisMasksOnTheRealServer(t *testing.T) {
	url := os.Getenv("MANYDB_TEST_URL_REDIS")
	if os.Getenv("MANYDB_INTEGRATION") == "" {
		t.Skip("set MANYDB_INTEGRATION=1 and start the containers")
	}
	if url == "" {
		url = "redis://:manydb@127.0.0.1:56379"
	}
	c, err := config.ParseURL(url)
	if err != nil {
		t.Fatal(err)
	}
	drv, err := db.Lookup(c.Driver)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := drv.Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	const p, secret = "qa_fix_mcp:mask:", "a@b.c"
	keys := p + "u " + p + "s " + p + "ids " + p + "d"
	defer raw.Exec(ctx, "DEL "+keys, 0)
	for _, stmt := range []string{"DEL " + keys, "HSET " + p + "u email a@b.c name Ann", "XADD " + p + "s 1-0 email a@b.c name Ann", "RPUSH " + p + "ids u",
		"XGROUP CREATE " + p + "s g 0", "SET " + p + `d "{\"email\":\"a@b.c\",\"name\":\"Ann\"}"`} {
		if _, err := raw.Exec(ctx, stmt, 0); err != nil {
			t.Fatal(stmt, err)
		}
	}
	c.Mask = []string{"email"}
	s, err := Wrap(raw, c, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{"HGET u email", "HMGET u name email", "HGETALL u", "HVALS u", "HSCAN u 0", "HRANDFIELD u", "HRANDFIELD u 5 WITHVALUES", "DUMP u",
		"SORT ids BY nosort GET # GET " + p + "*->email GET " + p + "*->name", "XRANGE s - +", "XREVRANGE s + -", "XREAD STREAMS s 0", "XREADGROUP GROUP g c STREAMS s >",
		"XCLAIM s g c 0 1-0", "XAUTOCLAIM s g c 0 0", "XINFO STREAM s", "XINFO STREAM s FULL", "GET d", "MGET d d", "GETRANGE d 0 -1",
		`EVAL_RO "return redis.call('HGET', KEYS[1], 'email')" 1 u`, `EVAL_RO "return redis.call('HGETALL', KEYS[1])" 1 u`} {
		full := regexp.MustCompile(` (u|s|d|ids)\b`).ReplaceAllString(stmt, " "+p+"$1")
		open, err := raw.Exec(ctx, full, 0)
		if err != nil {
			t.Fatal(stmt, err)
		}
		if strings.HasPrefix(stmt, "XREADGROUP") { // the first read took the entry
			raw.Exec(ctx, "XGROUP SETID "+p+"s g 0", 0)
		}
		res, err := s.Exec(ctx, full, 0)
		if err != nil {
			t.Fatal(stmt, err)
		}
		got := fmt.Sprintf("%s", res.Rows)
		if strings.Contains(got, secret) || len(res.Rows) != len(open.Rows) || len(res.Rows) == 0 {
			t.Errorf("%s: %s", stmt, got)
		}
		if whole := strings.Contains(res.Message, "not shown"); !whole && strings.Contains(fmt.Sprintf("%s", open.Rows), "Ann") && !strings.Contains(got, "Ann") {
			t.Errorf("%s hides too much: %s", stmt, got)
		}
		t.Logf("%-60.60s %s", stmt, got)
	}
	for _, key := range []string{"u", "s", "d"} {
		ref := db.ObjRef{Name: p + key}
		res, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		if got := fmt.Sprintf("%s %s", res.Rows, res.Docs); strings.Contains(got, secret) || !strings.Contains(got, "Ann") {
			t.Errorf("rows of %s: %s", key, got)
		}
		if text, err := s.Script(ctx, db.ScriptCreate, ref); err == nil || text != "" {
			t.Errorf("script of %s: %s", key, text)
		}
	}
	if _, err := s.Script(ctx, db.ScriptCreate, db.ObjRef{Name: p + "ids"}); err != nil {
		t.Error(err)
	}
}
