package redis

import (
	"context"
	"math"
	"reflect"
	"testing"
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
