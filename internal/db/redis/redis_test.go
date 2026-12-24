package redis

import (
	"crypto/tls"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	goredis "github.com/redis/go-redis/v9"

	"manydb/internal/config"
	"manydb/internal/db"
)

func TestParseQuoteRoundTrip(t *testing.T) {
	cases := []struct {
		line string
		want []string
	}{
		{`SET k v`, []string{"SET", "k", "v"}},
		{`  SET   "a b"  'c "d" \n' `, []string{"SET", "a b", `c "d" \n`}},
		{`SET k "q\"uo\\te\n\x41\xff"`, []string{"SET", "k", "q\"uo\\te\nA\xff"}},
		{`GET ""`, []string{"GET", ""}},
		{``, nil},
	}
	for _, c := range cases {
		got, err := parseCommand(c.line)
		if err != nil || !reflect.DeepEqual(got, c.want) {
			t.Errorf("parseCommand(%q) = %q, %v; want %q", c.line, got, err, c.want)
		}
	}
	for _, bad := range []string{`SET "x`, `SET 'x`, `SET "x"y`} {
		if _, err := parseCommand(bad); err == nil {
			t.Errorf("parseCommand(%q) should fail", bad)
		}
	}
	args := []string{"SET", "key with space", "", "O'Neil \"q\" \\ \n\t", "héllo ✓", "bin\x00\xff\x01", "plain:key-1.2"}
	back, err := parseCommand(formatCommand(args...))
	if err != nil || !reflect.DeepEqual(back, args) {
		t.Errorf("round trip = %q, %v", back, err)
	}
	if got := quoteArg("plain:key"); got != "plain:key" {
		t.Errorf("plain key was quoted: %s", got)
	}
}

func TestTLSConfig(t *testing.T) {
	for mode, want := range map[string]bool{"": false, "prefer": false, "disable": false, "require": true, "verify-ca": true, "verify-full": true, "verify-identity": true} {
		cfg, err := tlsConfig(config.Connection{SSLMode: mode}, "h")
		if err != nil || (cfg != nil) != want {
			t.Errorf("mode %q: cfg=%v err=%v", mode, cfg, err)
		}
	}
	if _, err := tlsConfig(config.Connection{SSLMode: "bogus"}, "h"); err == nil {
		t.Error("bogus mode accepted")
	}
	cfg, _ := tlsConfig(config.Connection{SSLMode: "require"}, "h")
	if !cfg.InsecureSkipVerify {
		t.Error("require should not verify")
	}
	cfg, _ = tlsConfig(config.Connection{SSLMode: "verify-full"}, "h")
	if cfg.InsecureSkipVerify || cfg.ServerName != "h" || cfg.MinVersion < tls.VersionTLS12 {
		t.Errorf("verify-full config wrong: %+v", cfg)
	}
	if _, err := tlsConfig(config.Connection{SSLMode: "require", SSLCA: "/nonexistent"}, "h"); err == nil {
		t.Error("missing CA accepted")
	}
}

func TestBuildOptions(t *testing.T) {
	o, err := buildOptions(config.Connection{Host: "h", Database: "3", User: "u", Password: "p"}, nil)
	if err != nil || o.Addr != "h:6379" || o.DB != 3 || o.Username != "u" || o.PoolSize != 8 {
		t.Errorf("opts = %+v, %v", o, err)
	}
	if _, err := buildOptions(config.Connection{Host: "h", Database: "x"}, nil); err == nil {
		t.Error("bad db accepted")
	}
	if _, err := buildOptions(config.Connection{Host: "h", Bootstrap: []string{`SET "x`}}, nil); err == nil {
		t.Error("bad bootstrap accepted")
	}
	// SELECT picks the session's db, so the db shown is the db used and it can be changed later
	o, err = buildOptions(config.Connection{Host: "h", Database: "3", Bootstrap: []string{"select 5"}}, nil)
	if err != nil || o.DB != 5 || o.OnConnect == nil || o.OnConnect(t.Context(), nil) != nil {
		t.Errorf("SELECT in bootstrap: db %d, %v", o.DB, err)
	}
	if _, err := buildOptions(config.Connection{Host: "h", Bootstrap: []string{"SELECT x"}}, nil); err == nil {
		t.Error("SELECT x accepted")
	}
}

func TestRender(t *testing.T) {
	var r db.Result
	render(&r, "OK", 0)
	if r.HasRows || r.Message != "OK" {
		t.Errorf("OK: %+v", r)
	}
	r = db.Result{}
	render(&r, []any{"a", int64(2), []any{"x", "y"}, nil}, 3)
	if !r.HasRows || !r.Truncated || len(r.Rows) != 3 || r.Rows[2][1] != `["x","y"]` || r.Rows[1][1] != int64(2) {
		t.Errorf("array: %+v", r)
	}
	r = db.Result{}
	render(&r, map[any]any{"b": "2", "a": "1"}, 0)
	if r.Rows[0][0] != "a" || r.Rows[1][1] != "2" {
		t.Errorf("map: %+v", r)
	}
	// rows past the limit are never built (P1-56)
	big := make([]any, 10000)
	bigMap := map[any]any{}
	for i := range big {
		big[i] = []any{"nested", i}
		bigMap[i] = "v"
	}
	r = db.Result{}
	render(&r, big, 5)
	if len(r.Rows) != 5 || cap(r.Rows) > 16 || !r.Truncated {
		t.Errorf("big array: len %d cap %d truncated %v", len(r.Rows), cap(r.Rows), r.Truncated)
	}
	r = db.Result{}
	render(&r, bigMap, 5)
	if len(r.Rows) != 5 || cap(r.Rows) > 16 || !r.Truncated || r.Rows[0][0] != "0" {
		t.Errorf("big map: len %d cap %d truncated %v %v", len(r.Rows), cap(r.Rows), r.Truncated, r.Rows[0])
	}
	r = db.Result{}
	render(&r, int64(7), 0)
	if !r.HasRows || r.Rows[0][0] != int64(7) {
		t.Errorf("int: %+v", r)
	}
}

func TestFilterAndSort(t *testing.T) {
	names := []string{"field", "value"}
	rows := func() [][]any {
		return [][]any{{"name", "Ann"}, {"email", "ann@x.io"}, {"age", "31"}, {"n", "5"}}
	}
	f := func(col, op, val string) db.FilterSet {
		return db.FilterSet{Filters: []db.Filter{{Column: col, Op: op, Value: val, Enabled: true}}}
	}
	for _, c := range []struct {
		fs   db.FilterSet
		want int
	}{
		{f("field", "=", "name"), 1},
		{f("field", "Not contains", "a"), 1},
		{f("value", "Has suffix", ".io"), 1},
		{f(db.AnyColumn, "Has prefix", "ann"), 1},
		{f(db.AnyColumn, "Not contains", "nn"), 2}, // no column contains it
		{f("field", "LIKE", "n%"), 2},
		{f("field", "LIKE", "_ge"), 1},
		{f("field", "LIKE", `100\%`), 0},
		{db.FilterSet{Or: true, Filters: []db.Filter{{Column: "field", Op: "=", Value: "age", Enabled: true}, {Column: "field", Op: "=", Value: "n", Enabled: true}}}, 2},
		{db.FilterSet{Filters: []db.Filter{{Column: "field", Op: "=", Value: "age", Enabled: false}}}, 4},
	} {
		got, err := filterRows(rows(), names, c.fs)
		if err != nil || len(got) != c.want {
			t.Errorf("%+v: got %d rows, err %v; want %d", c.fs, len(got), err, c.want)
		}
	}
	for _, fs := range []db.FilterSet{f("field", "IS NULL", ""), f("nope", "=", "x"), f(db.RawColumn, "", "1=1")} {
		if _, err := filterRows(rows(), names, fs); err == nil {
			t.Errorf("%+v should fail", fs)
		}
	}
	r := [][]any{{"a", "10"}, {"b", "9"}, {"c", "100"}}
	_ = sortRows(r, names, []db.Sort{{Column: "value"}})
	if r[0][1] != "9" || r[2][1] != "100" {
		t.Errorf("numeric sort: %v", r)
	}
}

func TestPlanChanges(t *testing.T) {
	types := map[string]string{"s": "string", "h": "hash", "l": "list", "st": "set", "z": "zset", "x": "stream", "new": "none"}
	reads := map[string]string{"HGET h old": "val", "HEXISTS h new": "0", "HEXISTS h taken": "1", "ZSCORE z a": "7", "ZSCORE z taken": "1", "LINDEX l 1": "second", "SISMEMBER st taken": "1", "HGET h bin": "\xff\x00", "HGET h txt": `\x41`,
		"HGET h f": "v0", "SISMEMBER st a": "1", "GET s": "a"}
	lk := lookup{
		typ: func(k string) (string, error) { return types[k], nil },
		do: func(a ...string) (string, error) {
			if v, ok := reads[strings.Join(a, " ")]; ok {
				return v, nil
			}
			switch a[0] {
			case "ZSCORE", "HGET":
				return "", goredis.Nil
			case "HEXISTS", "SISMEMBER":
				return "0", nil
			}
			return "", errors.New("nil")
		},
	}
	kv := func(c string, v any) []db.KeyVal { return []db.KeyVal{{Col: c, Val: v}} }
	both := func(a, b []db.KeyVal) []db.KeyVal { return append(append([]db.KeyVal{}, a...), b...) }
	ref := func(n string) db.ObjRef { return db.ObjRef{Name: n, Kind: db.KindTable} }
	ok := []struct {
		c    db.Change
		want []string
	}{
		{db.Change{Kind: db.Update, ObjRef: ref("s"), Key: kv("value", "a"), Set: kv("value", "b c")}, []string{`SET s "b c" KEEPTTL`}},
		{db.Change{Kind: db.Update, ObjRef: ref("s"), Set: kv("value", db.Empty)}, []string{`SET s "" KEEPTTL`}},
		{db.Change{Kind: db.Delete, ObjRef: ref("s")}, []string{`DEL s`}},
		{db.Change{Kind: db.Update, ObjRef: ref("h"), Key: kv("field", "f"), Set: kv("value", "v")}, []string{`HSET h f v`}},
		{db.Change{Kind: db.Update, ObjRef: ref("h"), Key: kv("field", "old"), Set: kv("field", "new")}, []string{`HSET h new val`, `HDEL h old`}},
		{db.Change{Kind: db.Insert, ObjRef: ref("h"), Set: both(kv("field", "f2"), kv("value", db.Empty))}, []string{`HSET h f2 ""`}},
		{db.Change{Kind: db.Delete, ObjRef: ref("h"), Key: kv("field", "f")}, []string{`HDEL h f`}},
		{db.Change{Kind: db.Update, ObjRef: ref("l"), Key: both(kv("index", int64(1)), kv("value", "x")), Set: kv("value", "y")}, []string{`LSET l 1 y`}},
		{db.Change{Kind: db.Insert, ObjRef: ref("l"), Set: kv("value", "y")}, []string{`RPUSH l y`}},
		// list deletes go by index through a unique marker (checked separately below): LREM by value hits duplicates
		{db.Change{Kind: db.Update, ObjRef: ref("st"), Key: kv("member", "a"), Set: kv("member", "b")}, []string{`SADD st b`, `SREM st a`}},
		{db.Change{Kind: db.Insert, ObjRef: ref("st"), Set: kv("member", "a")}, []string{`SADD st a`}},
		{db.Change{Kind: db.Update, ObjRef: ref("z"), Key: kv("member", "a"), Set: kv("score", 5.5)}, []string{`ZADD z 5.5 a`}},
		{db.Change{Kind: db.Update, ObjRef: ref("z"), Key: kv("member", "a"), Set: kv("member", "b")}, []string{`ZADD z 7 b`, `ZREM z a`}},
		{db.Change{Kind: db.Insert, ObjRef: ref("z"), Set: both(kv("member", "m"), kv("score", "3"))}, []string{`ZADD z 3 m`}},
		{db.Change{Kind: db.Delete, ObjRef: ref("z"), Key: kv("member", "a")}, []string{`ZREM z a`}},
		{db.Change{Kind: db.Insert, ObjRef: ref("new"), Set: both(kv("field", "f"), kv("value", "v"))}, []string{`HSET new f v`}},
		{db.Change{Kind: db.Update, ObjRef: ref("h"), Key: kv("field", "bin"), Set: kv("value", `\xfe01`)}, []string{`HSET h bin "\xfe\x01"`}},
		{db.Change{Kind: db.Update, ObjRef: ref("h"), Key: kv("field", "txt"), Set: kv("value", `\x4142`)}, []string{`HSET h txt "\\x4142"`}},
		{db.Change{Kind: db.Update, ObjRef: ref("s"), Key: kv("value", []byte{0xff}), Set: kv("value", `\x41`)}, []string{`SET s A KEEPTTL`}},
		{db.Change{Kind: db.Insert, ObjRef: ref("st"), Set: kv("member", `\xff00`)}, []string{`SADD st "\xff\x00"`}},
		{db.Change{Kind: db.Insert, ObjRef: ref("st"), Set: kv("member", `\x41`)}, []string{`SADD st "\\x41"`}},
	}
	for _, c := range ok {
		got, err := planChanges(lk, []db.Change{c.c})
		var texts []string
		for _, s := range got {
			texts = append(texts, s.Text)
			if _, err := parseCommand(s.Text); err != nil {
				t.Errorf("%q does not parse: %v", s.Text, err)
			}
		}
		if err != nil || !reflect.DeepEqual(texts, c.want) {
			t.Errorf("%+v = %q, %v; want %q", c.c, texts, err, c.want)
		}
	}
	for _, c := range []db.Change{{Kind: db.Delete, ObjRef: ref("l"), Key: kv("index", int64(1))}, {Kind: db.Delete, ObjRef: ref("l"), Key: both(kv("index", int64(1)), kv("value", "q"))}} {
		got, err := planChanges(lk, []db.Change{c})
		if err != nil || len(got) != 2 {
			t.Fatalf("list delete: %v %v", got, err)
		}
		set, rem := strings.Fields(got[0].Text), strings.Fields(got[1].Text)
		if set[0] != "LSET" || set[2] != "1" || rem[0] != "LREM" || rem[2] != "1" || set[3] != rem[3] || !strings.HasPrefix(set[3], "__manydb_deleted_") {
			t.Errorf("list delete must overwrite the index with a marker then remove the marker: %v", got)
		}
	}
	for _, c := range []db.Change{
		{Kind: db.Update, ObjRef: ref("s"), Set: kv("value", db.Null)},
		{Kind: db.Update, ObjRef: ref("h"), Key: kv("field", "f"), Set: kv("value", nil)},
		{Kind: db.Update, ObjRef: ref("x"), Key: kv("id", "1"), Set: kv("fields", "{}")},
		{Kind: db.Update, ObjRef: ref("l"), Key: kv("index", "1"), Set: kv("index", "2")},
		{Kind: db.Update, ObjRef: ref("h"), Key: kv("field", "f")},
		{Kind: db.Update, ObjRef: ref("h"), Key: kv("field", "old"), Set: kv("field", "taken")},
		{Kind: db.Update, ObjRef: ref("z"), Key: kv("member", "a"), Set: kv("member", "taken")},
		{Kind: db.Update, ObjRef: ref("st"), Key: kv("member", "a"), Set: kv("member", "taken")},
		{Kind: db.Insert, ObjRef: ref("h"), Set: both(kv("field", "taken"), kv("value", "x"))},
		{Kind: db.Insert, ObjRef: ref("z"), Set: both(kv("member", "taken"), kv("score", "2"))},
		{Kind: db.Insert, ObjRef: ref("s"), Set: kv("value", "x")},
		{Kind: db.Update, ObjRef: ref("new"), Key: kv("value", "a"), Set: kv("value", "b")}, // the key expired
		{Kind: db.Delete, ObjRef: ref("new"), Key: kv("field", "f")},
		{Kind: db.Update, ObjRef: ref("h"), Key: kv("field", "gone"), Set: kv("value", "b")},
		{Kind: db.Update, ObjRef: ref("st"), Key: kv("member", "gone"), Set: kv("member", "b")},
		{Kind: db.Update, ObjRef: ref("z"), Key: kv("member", "gone"), Set: kv("score", 1)},
	} {
		if _, err := planChanges(lk, []db.Change{c}); err == nil {
			t.Errorf("%+v should fail", c)
		}
	}
}

// A key goes with its last element, and its TTL with it: what a plan removes goes after what it adds.
func TestPlanReplacesWithoutEmptyingTheKey(t *testing.T) {
	kv := func(p ...string) (out []db.KeyVal) {
		for i := 0; i < len(p); i += 2 {
			out = append(out, db.KeyVal{Col: p[i], Val: p[i+1]})
		}
		return out
	}
	for _, c := range []struct {
		typ      string
		key, set [][]db.KeyVal
		want     []string
	}{
		{"set", [][]db.KeyVal{kv("member", "a")}, [][]db.KeyVal{kv("member", "b")}, []string{"SADD k b", "SREM k a"}},
		{"hash", [][]db.KeyVal{kv("field", "a")}, [][]db.KeyVal{kv("field", "b", "value", "1")}, []string{"HSET k b 1", "HDEL k a"}},
		{"zset", [][]db.KeyVal{kv("member", "a")}, [][]db.KeyVal{kv("member", "b", "score", "1")}, []string{"ZADD k 1 b", "ZREM k a"}},
		{"string", [][]db.KeyVal{kv("value", "a")}, [][]db.KeyVal{kv("value", "b")}, []string{"SET k b KEEPTTL"}},
		// the removal of a name that is written again would take the new one away
		{"set", [][]db.KeyVal{kv("member", "a"), kv("member", "c")}, [][]db.KeyVal{kv("member", "a")}, []string{"SADD k a", "SREM k c"}},
		{"hash", [][]db.KeyVal{kv("field", "a")}, [][]db.KeyVal{kv("field", "a", "value", "2")}, []string{"HSET k a 2"}},
		{"zset", [][]db.KeyVal{kv("member", "a")}, [][]db.KeyVal{kv("member", "a", "score", "2")}, []string{"ZADD k 2 a"}},
	} {
		lk := lookup{typ: func(string) (string, error) { return c.typ, nil }, do: func(a ...string) (string, error) {
			if a[0] == "ZSCORE" && a[2] == "b" {
				return "", goredis.Nil
			}
			if a[len(a)-1] == "b" {
				return "0", nil
			}
			return "1", nil
		}}
		var changes []db.Change
		for _, k := range c.key {
			changes = append(changes, db.Change{Kind: db.Delete, ObjRef: db.ObjRef{Name: "k"}, Key: k})
		}
		for _, v := range c.set {
			changes = append(changes, db.Change{Kind: db.Insert, ObjRef: db.ObjRef{Name: "k"}, Set: v})
		}
		got, err := planChanges(lk, changes)
		var texts []string
		checks := 0
		for _, s := range got {
			texts = append(texts, s.Text)
			if s.Check != nil && s.Check.Args[0].(*check).row {
				checks++
			}
		}
		if err != nil || !reflect.DeepEqual(texts, c.want) {
			t.Errorf("%s: %q, %v; want %q", c.typ, texts, err, c.want)
		}
		if checks != len(c.key) {
			t.Errorf("%s: %d of %d removed rows are checked before the commit", c.typ, checks, len(c.key))
		}
	}
}

// Each delete moved the later elements, so the second one of a commit hit the wrong element.
func TestListRemovalsComeLast(t *testing.T) {
	lk := lookup{typ: func(string) (string, error) { return "list", nil }, do: func(...string) (string, error) { return "v", nil }}
	ref := db.ObjRef{Name: "l", Kind: db.KindTable}
	at := func(i int64) []db.KeyVal { return []db.KeyVal{{Col: "index", Val: i}} }
	got, err := planChanges(lk, []db.Change{{Kind: db.Delete, ObjRef: ref, Key: at(1)}, {Kind: db.Delete, ObjRef: ref, Key: at(3)},
		{Kind: db.Update, ObjRef: ref, Key: at(4), Set: []db.KeyVal{{Col: "value", Val: "E"}}}})
	if err != nil {
		t.Fatal(err)
	}
	var shape []string
	for _, s := range got {
		f := strings.Fields(s.Text)
		shape = append(shape, f[0]+" "+f[2])
	}
	if want := []string{"LSET 1", "LSET 3", "LSET 4", "LREM 1", "LREM 1"}; !reflect.DeepEqual(shape, want) {
		t.Errorf("plan = %q, want %q", shape, want)
	}
	was := func(v any) []db.KeyVal { return []db.KeyVal{{Col: "index", Val: int64(3)}, {Col: "value", Val: v}} }
	lk.loaded = func(_, i, v string) (bool, bool) { return i == "3" && v == "v3", i == "3" }
	for name, c := range map[string]struct {
		was []db.KeyVal
		now string
		ok  bool
	}{
		"as loaded":                    {was("v3"), "v3", true},
		"another element":              {was("v3"), "v2", false},
		"another one, read since":      {was("old"), "v3", false}, // a second tab read the list again
		"bytes":                        {was([]byte("v\xff")), "v\xff", true},
		"masked, read by this session": {was(db.Masked), "v3", true},
		"masked, another one":          {was(db.Masked), "v2", false},
		"without the row, as read":     {nil, "v3", true},
		"without the row, another one": {nil, "v2", false},
	} {
		lk.do = func(...string) (string, error) { return c.now, nil }
		if _, err := planChanges(lk, []db.Change{{Kind: db.Delete, ObjRef: ref, Key: at(3), Was: c.was}}); (err == nil) != c.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := planChanges(lk, []db.Change{{Kind: db.Delete, ObjRef: ref, Key: at(4)}}); err == nil {
		t.Error("an element that nobody knows was planned: the session is another one since a reconnect")
	}
}

func TestKeyNames(t *testing.T) {
	seen := map[string]string{}
	for _, k := range []string{"a", `"quoted"`, "k\xff\x00 \"x", "", "\xff", `"\xff"`, `"\"\\xff\""`, "\xfe:a", `"`, "a \"b\"", `\xff`} {
		n := keyName(k)
		if other, dup := seen[n]; dup {
			t.Errorf("keys %q and %q are both shown as %s", k, other, n)
		}
		seen[n] = k
		if !utf8.ValidString(n) || realKey(n) != k {
			t.Errorf("key %q shows as %s, which reads as %q", k, n, realKey(n))
		}
	}
}

func TestPlanAdmin(t *testing.T) {
	s := &session{db: 2}
	ref := db.ObjRef{Name: "a b"}
	one := func(op db.AdminOp, opts map[string]string, r db.ObjRef) string {
		st, err := s.PlanAdmin(op, r, opts)
		if err != nil {
			return "ERR " + err.Error()
		}
		return st[0].Text
	}
	for got, want := range map[string]string{
		one(db.OpDropObject, nil, ref):                                                `DEL "a b"`,
		one(db.OpTruncate, nil, ref):                                                  `DEL "a b"`,
		one(db.OpRenameObject, map[string]string{"new_name": "n"}, ref):               `RENAME "a b" n`,
		one(db.OpClone, map[string]string{"new_name": "n", "with_data": "true"}, ref): `COPY "a b" n`,
		one(db.OpDropDatabase, nil, db.ObjRef{Name: "2"}):                             `FLUSHDB`,
	} {
		if got != want {
			t.Errorf("got %s want %s", got, want)
		}
	}
	for _, got := range []string{
		one(db.OpClone, map[string]string{"new_name": "n"}, ref),
		one(db.OpDropDatabase, nil, db.ObjRef{Name: "3"}),
		one(db.OpCreateDatabase, nil, ref),
		one(db.OpRenameDatabase, nil, ref),
	} {
		if !strings.HasPrefix(got, "ERR") {
			t.Errorf("expected error, got %s", got)
		}
	}
	if _, err := s.PlanTable(nil, nil); err == nil {
		t.Error("PlanTable should fail")
	}
	if c := s.Caps(); !c.NoNewDB || c.NoDatabases {
		t.Errorf("a db index is emptied, not created: %+v", c)
	}
}

func TestParseClientList(t *testing.T) {
	ps := parseClientList("id=3 addr=127.0.0.1:5000 laddr=x name=tui age=12 idle=0 db=1 cmd=client|list user=default\nid=4 addr=a:1 age=0 db=0 cmd=get user=u\n")
	if len(ps) != 2 || ps[0].ID != "3" || ps[0].Elapsed.Seconds() != 12 || ps[0].State != "127.0.0.1:5000 tui" || ps[0].Query != "client|list" || ps[1].User != "u" {
		t.Errorf("%+v", ps)
	}
}

func TestStreamFromIgnoresStaleMarks(t *testing.T) {
	s := &session{}
	s.markStream("k", streamMark{0, "-", "a|"}, streamMark{10, "(1-0", "a|"})
	if from, pos := s.streamFrom("k", 15, "a|"); from != "(1-0" || pos != 10 {
		t.Errorf("fresh mark: %q %d", from, pos)
	}
	if from, pos := s.streamFrom("k", 15, "b|5-0"); from != "-" || pos != 0 {
		t.Errorf("stale mark used: %q %d", from, pos)
	}
}

// The filter bar offers an operator only when the driver accepts it (both UIs read db.Operators).
func TestFilterOperatorsOfferedAreAccepted(t *testing.T) {
	offered := db.Operators("redis")
	for _, op := range offered {
		if _, err := match(op, "abc", "a"); err != nil {
			t.Errorf("offered operator %q is rejected: %v", op, err)
		}
	}
	for _, op := range db.Operators("postgres") {
		if _, err := match(op, "abc", "a"); err != nil && slices.Contains(offered, op) {
			t.Errorf("%q is offered but rejected", op)
		}
	}
	for _, op := range []string{"<", ">", "<=", ">=", "IN", "NOT IN", "IS NULL", "IS NOT NULL", "BETWEEN", "NOT BETWEEN"} {
		if slices.Contains(offered, op) {
			t.Errorf("%q must not be offered for redis", op)
		}
	}
}

// Redis refuses such a score only when the command runs, and then still runs the ZREM of the member that was to be renamed.
func TestScoreText(t *testing.T) {
	for _, ok := range []string{"0", "-0", "2.75", ".5", "5.", "-1e3", "+7", "inf", "-Inf", "+inf", "infinity", "0e5", "0.000"} {
		if err := scoreText(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	for _, bad := range []string{"", " ", "2,75", "abc", "NaN", "1e400", "-1e400", "1e-400", "1 ", " 1", "1_000", "0x10", "1\x00", "--1"} {
		if scoreText(bad) == nil {
			t.Errorf("%q was taken", bad)
		}
	}
}

// A command that the server refuses when it is queued (no memory, a replica, a missing right) discards the whole commit. The
// error said only that, and not why.
func TestCommitRefusedWhenQueuedSaysWhy(t *testing.T) {
	for _, why := range []string{"OOM command not allowed when used memory > 'maxmemory'.", "READONLY You can't write against a read only replica.", "NOPERM User u has no permissions to run the 'srem' command"} {
		s, err := driver{}.Open(t.Context(), fakeServer(t, func(cmd string) string {
			switch cmd {
			case "TYPE":
				return "+set\r\n"
			case "SADD":
				return "+QUEUED\r\n"
			case "SREM":
				return "-" + why + "\r\n"
			case "EXEC":
				return "-EXECABORT Transaction discarded because of previous errors.\r\n"
			}
			return okReply(cmd)
		}), nil)
		if err != nil {
			t.Fatal(err)
		}
		stmts := []db.Statement{{Text: "SADD k b", Change: 1}, {Text: "SREM k a", Change: 1}}
		err = s.Apply(t.Context(), stmts)
		if err == nil || !strings.Contains(err.Error(), "statement 2 (SREM k a): "+why) || !strings.Contains(err.Error(), "nothing was applied") || db.MayBePartial(s, stmts, err) || db.OutcomeUnknown(err) {
			t.Errorf("%s: %v", why, err)
		}
		s.Close()
	}
}

// A key that has become one of another type since it was loaded: the edit of one field was planned as one of the whole key.
func TestPlanKeepsTheTypeTheEditWasMadeFor(t *testing.T) {
	kv := func(p ...any) (out []db.KeyVal) {
		for i := 0; i < len(p); i += 2 {
			out = append(out, db.KeyVal{Col: p[i].(string), Val: p[i+1]})
		}
		return out
	}
	types := map[string]struct {
		cols []string
		key  []db.KeyVal
		set  []db.KeyVal
	}{
		"string": {[]string{"value"}, kv("value", "v"), kv("value", "w")},
		"hash":   {[]string{"field", "value"}, kv("field", "a"), kv("value", "w")},
		"list":   {[]string{"index", "value"}, kv("index", int64(0)), kv("value", "w")},
		"set":    {[]string{"member"}, kv("member", "a"), kv("member", "n")},
		"zset":   {[]string{"member", "score"}, kv("member", "a"), kv("score", "5")},
	}
	for made, c := range types {
		for now := range types {
			lk := lookup{typ: func(string) (string, error) { return now, nil }, do: func(a ...string) (string, error) {
				if a[len(a)-1] == "n" {
					return "", goredis.Nil
				}
				return "1", nil
			}}
			for kind, ch := range map[string]db.Change{"update": {Kind: db.Update, Key: c.key, Set: c.set}, "delete": {Kind: db.Delete, Key: c.key}, "insert": {Kind: db.Insert, Set: c.set}} {
				ch.ObjRef, ch.Cols = db.ObjRef{Name: "k"}, c.cols
				st, err := planChanges(lk, []db.Change{ch})
				if made != now && (err == nil || !strings.Contains(err.Error(), "is now a "+now+", not a "+made)) {
					t.Errorf("%s of a %s, a %s now: %v, %v", kind, made, now, st, err)
				} else if made == now && kind != "insert" && err != nil {
					t.Errorf("%s of a %s: %v", kind, made, err)
				}
				if ch.Cols = nil; made != now && kind != "insert" && !(c.key[0].Col == "member" && (now == "set" || now == "zset")) { // both have a member
					if st, err := planChanges(lk, []db.Change{ch}); err == nil {
						t.Errorf("%s of a %s without the columns, a %s now: %v", kind, made, now, st)
					}
				}
			}
		}
	}
}
