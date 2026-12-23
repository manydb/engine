package redis

import (
	"context"
	"strings"
	"testing"

	"manydb/internal/db"
)

func TestStreamEntryJSON(t *testing.T) {
	for want, kv := range map[string][]string{
		`{"b":"<1>","a":["1","2"]}`: {"b", "<1>", "a", "1", "a", "2"},
		`{"b":"\\xff"}`:             {"b", "\xff"},
		`{}`:                        nil,
	} {
		if got := (streamEntry{kv: kv}).json(); got != want {
			t.Errorf("%q: %s, want %s", kv, got, want)
		}
	}
	if got := rowDoc("stream", []string{"id", "fields"}, []any{"1-1", `{"b":"<1>"}`}); got != `{"fields":{"b":"<1>"},"id":"1-1"}` {
		t.Error(got)
	}
}

func TestStreamKeepsRepeatedFields(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	key := tmpKey(t, s, "stream")
	if err := s.c().Do(ctx, "XADD", key, "1-1", "a", "1", "b", "\xff", "a", "2").Err(); err != nil {
		t.Fatal(err)
	}
	if got := rowsOf(t, s, db.RowQuery{ObjRef: ref(key)}); len(got) != 1 || got[0][1] != `{"a":["1","2"],"b":"\\xff"}` {
		t.Errorf("%v", got)
	}
	script, err := s.Script(ctx, db.ScriptCreate, ref(key))
	if err != nil || !strings.HasSuffix(script, ` 1-1 a 1 b "\xff" a 2`) {
		t.Errorf("%q %v", script, err)
	}
}

func TestReplyKeepsBytes(t *testing.T) {
	res := &db.Result{}
	render(res, map[any]any{"\xff": []any{"a<b", "\xfe", map[any]any{"\xfd": int64(1)}}}, 0)
	if k, ok := res.Rows[0][0].([]byte); !ok || string(k) != "\xff" {
		t.Errorf("key %#v", res.Rows[0][0])
	}
	if got := res.Rows[0][1]; got != `["a<b","\\xfe",{"\\xfd":1}]` {
		t.Errorf("value %s", got)
	}
}
