package db

import "testing"

func TestRedisArg(t *testing.T) {
	for in, want := range map[string]string{"user:1.x-y": "user:1.x-y", `a b"c\`: `"a b\"c\\"`, "it's": `"it's"`, "emoji:😀": `"emoji:😀"`, "a\n\x01": `"a\n\x01"`, "": `""`, "\xff": `"\xff"`, "ä": `"ä"`} {
		if got := RedisArg(in); got != want {
			t.Errorf("%q: %s, want %s", in, got, want)
		}
	}
	if got := RedisKeyArg(`"\xff"`); got != `"\xff"` {
		t.Errorf("a name that is written as an argument: %s", got)
	}
}
