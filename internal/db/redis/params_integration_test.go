package redis

import (
	"context"
	"testing"

	"manydb/internal/db"
)

// The value of a parameter is one argument, whatever it holds.
func TestIntegrationParametersAreOneArgument(t *testing.T) {
	s := open(t)
	k, other := tmpKey(t, s, "p"), tmpKey(t, s, "other")
	run(t, s, "SET "+other+" kept")
	bind := func(stmt, v string) string {
		out, err := db.Bind(stmt, "colon", map[string]string{"v": v}, s.Caps().Lexer())
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, v := range []string{"-5", "-12.5", "5", "o'neil", `say "hi"`, `C:\temp\new`, "a  b", "x EX 1", `x" EX "1`, "x\r\nDEL " + other + "\r\n", "x\nDEL " + other, "NULL", "007", "", `\x41`, "ü 漢字 😀", "a\x00b\xff"} {
		run(t, s, bind("SET "+k+" :v", v))
		run(t, s, bind("HSET "+k+"2 f :v", v))
		if got, err := s.c().Get(context.Background(), k).Result(); err != nil || got != v {
			t.Errorf("%q: stored %q %v", v, got, err)
		}
		if got, err := s.c().HGet(context.Background(), k+"2", "f").Result(); err != nil || got != v {
			t.Errorf("%q: stored in the hash %q %v", v, got, err)
		}
	}
	run(t, s, "SET "+k+" 10")
	run(t, s, bind("INCRBY "+k+" :v", "-5"))
	if got := s.c().Get(context.Background(), k).Val(); got != "5" {
		t.Errorf("10 and -5 make %s", got)
	}
	if got := s.c().Get(context.Background(), other).Val(); got != "kept" {
		t.Errorf("the other key holds %q", got)
	}
}
