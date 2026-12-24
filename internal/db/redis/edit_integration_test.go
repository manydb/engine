package redis

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	goredis "github.com/redis/go-redis/v9"

	"manydb/internal/db"
)

// Edits as the grid sends them, read back with the raw client.
func TestGridEditsKeepOtherData(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	l := tmpKey(t, s, "list")
	run(t, s, "RPUSH "+l+" a b c d e f")
	rowsOf(t, s, db.RowQuery{ObjRef: ref(l)})
	apply(t, s, db.Change{Kind: db.Delete, ObjRef: ref(l), Key: kv("index", int64(1))}, db.Change{Kind: db.Delete, ObjRef: ref(l), Key: kv("index", int64(3))},
		db.Change{Kind: db.Update, ObjRef: ref(l), Key: kv("index", int64(4)), Set: kv("value", "E")})
	if got := s.c().LRange(ctx, l, 0, -1).Val(); !reflect.DeepEqual(got, []string{"a", "c", "E", "f"}) {
		t.Errorf("two deletes and an edit left %v", got)
	}
	rowsOf(t, s, db.RowQuery{ObjRef: ref(l)})
	s.c().LPush(ctx, l, "new")
	if _, err := s.Plan([]db.Change{{Kind: db.Delete, ObjRef: ref(l), Key: kv("index", int64(1))}}); err == nil {
		t.Error("an edit by index was planned after another client pushed at the head")
	}

	// the only element of a key with a TTL is renamed
	h, st, z := tmpKey(t, s, "hash"), tmpKey(t, s, "set"), tmpKey(t, s, "zset")
	run(t, s, "HSET "+h+" f v")
	run(t, s, "SADD "+st+" f")
	run(t, s, "ZADD "+z+" 1.5 f")
	for k, col := range map[string]string{h: "field", st: "member", z: "member"} {
		run(t, s, "EXPIRE "+k+" 5000")
		apply(t, s, db.Change{Kind: db.Update, ObjRef: ref(k), Key: kv(col, "f"), Set: kv(col, "g")})
		if d := s.c().TTL(ctx, k).Val(); d <= 0 {
			t.Errorf("%s lost its TTL: %v", k, d)
		}
		if r := rowsOf(t, s, db.RowQuery{ObjRef: ref(k)}); len(r) != 1 || r[0][0] != "g" {
			t.Errorf("%s = %v", k, r)
		}
	}

	// bytes that are not text: the key, a field and a value
	b := tmpKey(t, s, "bin") + "\xff\xfe"
	t.Cleanup(func() { s.c().Del(ctx, b) })
	s.c().HSet(ctx, b, "f\xff", "v\xfe", "text", `\x41`)
	objs, err := s.Objects(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	name := ""
	for _, o := range objs {
		if realKey(o.Name) == b {
			name = o.Name
		}
	}
	if !utf8.ValidString(name) || len(rowsOf(t, s, db.RowQuery{ObjRef: ref(name)})) != 2 {
		t.Fatalf("the binary key is listed as %q", name)
	}
	apply(t, s, db.Change{Kind: db.Update, ObjRef: ref(name), Key: kv("field", []byte("f\xff")), Set: kv("value", `\x76fd`)},
		db.Change{Kind: db.Update, ObjRef: ref(name), Key: kv("field", "text"), Set: kv("value", `\x42`)})
	if got := s.c().HGetAll(ctx, b).Val(); !reflect.DeepEqual(got, map[string]string{"f\xff": "v\xfd", "text": `\x42`}) {
		t.Errorf("binary hash = %q", got)
	}
	s.c().ZAdd(ctx, z, goredis.Z{Score: math.Inf(-1), Member: "low"})
	if r, err := s.Rows(ctx, db.RowQuery{ObjRef: ref(z)}); err != nil || r.Docs[0] != `{"member":"low","score":"-Inf"}` {
		t.Errorf("document of an infinite score: %v %v", r, err)
	}
}

// A commit brought a key back whose TTL had run out, or an element that another client had removed: as one field, without a TTL.
func TestEditOfAGoneRow(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	str, h, l, st, z := tmpKey(t, s, "str"), tmpKey(t, s, "hash"), tmpKey(t, s, "list"), tmpKey(t, s, "set"), tmpKey(t, s, "zset")
	seed := func() {
		s.c().Del(ctx, str, h, l, st, z)
		run(t, s, "SET "+str+" v")
		run(t, s, "HSET "+h+" user 7 cart abc")
		run(t, s, "RPUSH "+l+" a b")
		run(t, s, "SADD "+st+" e f")
		run(t, s, "ZADD "+z+" 1 e 2 f")
		rowsOf(t, s, db.RowQuery{ObjRef: ref(l)})
	}
	for name, c := range map[string]struct {
		ch  db.Change
		one string // removes the row and leaves its key
	}{
		"string":       {db.Change{Kind: db.Update, ObjRef: ref(str), Key: kv("value", "v"), Set: kv("value", "w")}, ""},
		"drop string":  {db.Change{Kind: db.Delete, ObjRef: ref(str), Key: kv("value", "v")}, ""},
		"hash":         {db.Change{Kind: db.Update, ObjRef: ref(h), Key: kv("field", "user"), Set: kv("value", "8")}, "HDEL " + h + " user"},
		"rename field": {db.Change{Kind: db.Update, ObjRef: ref(h), Key: kv("field", "user"), Set: kv("field", "uid")}, "HDEL " + h + " user"},
		"drop field":   {db.Change{Kind: db.Delete, ObjRef: ref(h), Key: kv("field", "user")}, "HDEL " + h + " user"},
		"list":         {db.Change{Kind: db.Update, ObjRef: ref(l), Key: kv("index", int64(1)), Set: kv("value", "B")}, "RPOP " + l},
		"set":          {db.Change{Kind: db.Update, ObjRef: ref(st), Key: kv("member", "e"), Set: kv("member", "g")}, "SREM " + st + " e"},
		"score":        {db.Change{Kind: db.Update, ObjRef: ref(z), Key: kv("member", "e"), Set: kv("score", "9")}, "ZREM " + z + " e"},
		"drop member":  {db.Change{Kind: db.Delete, ObjRef: ref(z), Key: kv("member", "e")}, "ZREM " + z + " e"},
	} {
		key := c.ch.Name
		for _, remove := range []string{"PEXPIRE " + key + " 1", c.one} {
			if remove == "" {
				continue
			}
			lose := func() string {
				run(t, s, remove)
				time.Sleep(5 * time.Millisecond)
				return s.c().Dump(ctx, key).Val()
			}
			seed()
			left := lose()
			if _, err := s.Plan([]db.Change{c.ch}); err == nil || c.ch.Name != l && !errors.Is(err, db.ErrRowGone) {
				t.Errorf("%s, %s before the plan: %v", name, remove, err)
			}
			seed()
			other := db.Change{Kind: db.Insert, ObjRef: ref(tmpKey(t, s, "other")), Set: kv("value", "x")} // nothing of the commit is sent
			stmts, err := s.Plan([]db.Change{other, c.ch})
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			lose()
			if err := s.Apply(ctx, stmts); !errors.Is(err, db.ErrRowGone) || !strings.Contains(err.Error(), "nothing was applied") {
				t.Errorf("%s, %s before the commit: %v", name, remove, err)
			}
			if got := s.c().Dump(ctx, key).Val(); got != left || s.c().Exists(ctx, other.Name).Val() != 0 {
				t.Errorf("%s, %s: the commit wrote", name, remove)
			}
		}
	}
}

// Two keys that used to be listed under one name: dropping either one must remove that one.
func TestKeysThatLookAlike(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	base := tmpKey(t, s, "alike")
	bin, text := base+"\xff", quoteArg(base+"\xff") // the second is the text the first is shown as
	t.Cleanup(func() { s.c().Del(ctx, bin, text) })
	s.c().Set(ctx, bin, "binary", 0)
	s.c().Set(ctx, text, "text", 0)
	objs, err := s.Objects(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]string{}
	for _, o := range objs {
		if k := realKey(o.Name); k == bin || k == text {
			names[k] = o.Name
		}
	}
	if len(names) != 2 {
		t.Fatalf("listed as %q", names)
	}
	if r := rowsOf(t, s, db.RowQuery{ObjRef: ref(names[text])}); r[0][0] != "text" {
		t.Errorf("opening %s shows %v", names[text], r)
	}
	st, err := s.PlanAdmin(db.OpDropObject, ref(names[text]), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	if s.c().Exists(ctx, bin).Val() != 1 || s.c().Exists(ctx, text).Val() != 0 {
		t.Errorf("%s removed the other key", st[0].Text)
	}
}

// EXEC goes on after a command that fails, so the changes after it are saved as well.
func TestFailedCommitNamesTheSavedChanges(t *testing.T) {
	s := open(t)
	k := tmpKey(t, s, "half")
	run(t, s, "ZADD "+k+" 1 a")
	ins := func(m, score string) db.Change {
		return db.Change{Kind: db.Insert, ObjRef: ref(k), Set: []db.KeyVal{{Col: "member", Val: m}, {Col: "score", Val: score}}}
	}
	st, err := s.Plan([]db.Change{ins("b", "2"), ins("c", "oops"), ins("d", "4")})
	if err != nil {
		t.Fatal(err)
	}
	if saved := db.SavedChanges(st, s.Apply(context.Background(), st)); !slices.Equal(saved, []bool{true, false, true}) {
		t.Errorf("saved %v", saved)
	}
}

// Replacing every element in one commit emptied the key on the way, which took its TTL.
func TestReplacingEveryElementKeepsTheTTL(t *testing.T) {
	s := open(t)
	row := func(p ...any) (out []db.KeyVal) {
		for i := 0; i < len(p); i += 2 {
			out = append(out, db.KeyVal{Col: p[i].(string), Val: p[i+1]})
		}
		return out
	}
	for _, c := range []struct {
		typ, fill string
		key, set  []db.KeyVal
		read      string
	}{
		{"string", "SET %s a", row("value", "a"), row("value", "b"), "GET %s"},
		{"hash", "HSET %s a 1", row("field", "a"), row("field", "b", "value", "2"), "HGET %s b"},
		{"set", "SADD %s a", row("member", "a"), row("member", "b"), "SRANDMEMBER %s"},
		{"zset", "ZADD %s 1 a", row("member", "a"), row("member", "b", "score", "2"), "ZSCORE %s b"},
		{"list", "RPUSH %s a", row("index", int64(0)), row("value", "b"), "LINDEX %s 0"},
		{"same member", "SADD %s b", row("member", "b"), row("member", "b"), "SRANDMEMBER %s"},
	} {
		k := tmpKey(t, s, "ttl")
		run(t, s, fmt.Sprintf(c.fill, k))
		run(t, s, "EXPIRE "+k+" 5000")
		plan := []db.Change{{Kind: db.Delete, ObjRef: ref(k), Key: c.key}, {Kind: db.Insert, ObjRef: ref(k), Set: c.set}}
		sent := apply(t, s, plan...)
		if ttl := s.c().TTL(context.Background(), k).Val(); ttl <= 0 {
			t.Errorf("%s: the TTL is %v after %q", c.typ, ttl, sent)
		}
		if got := fmt.Sprint(run(t, s, fmt.Sprintf(c.read, k)).Rows); got != "[[b]]" && got != "[[2]]" {
			t.Errorf("%s: holds %s after %q", c.typ, got, sent)
		}

		s.c().Del(context.Background(), k)
		run(t, s, fmt.Sprintf(c.fill, k))
		rowsOf(t, s, db.RowQuery{ObjRef: ref(k)}) // a list is checked against what the grid loaded
		st, err := s.Plan(plan)
		if err != nil {
			t.Fatal(err)
		}
		s.c().Del(context.Background(), k) // it expires between the preview and the commit
		if err := s.Apply(context.Background(), st); err == nil || s.c().Exists(context.Background(), k).Val() != 0 {
			t.Errorf("%s: a key that is gone came back: %v", c.typ, err)
		}
	}
}
