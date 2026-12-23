package ui

import (
	"context"
	"testing"

	_ "manydb/internal/db/redis"
)

// Two elements of a list deleted in one commit from the terminal grid: the other elements stay.
func TestE2ERedisList(t *testing.T) {
	h := newRealHarness(t, "MANYDB_TEST_URL_REDIS", "redis://:manydb@127.0.0.1:56379/0")
	h.press("enter")
	if h.a.ws() == nil {
		t.Fatalf("connect failed:\n%s", h.screen())
	}
	sess := h.a.ws().sess
	const key = "manydb_e2e_list"
	run := func(cmd string) []string {
		t.Helper()
		r, err := sess.Exec(context.Background(), cmd, 0)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, row := range r.Rows {
			s, _ := row[len(row)-1].(string)
			out = append(out, s)
		}
		return out
	}
	run("DEL " + key)
	t.Cleanup(func() { sess.Exec(context.Background(), "DEL "+key, 0) })
	run("RPUSH " + key + " a b c d e f")
	h.prefix("r")
	h.prefix("alt+h")
	h.press("/")
	h.typeText(key)
	h.press("enter", "enter")
	h.want("│f")
	g := h.a.ws().tab().(*tableTab).grid
	for _, i := range []int{1, 3} {
		g.GoRow(i, false)
		h.prefix("delete")
	}
	h.prefix("s")
	h.want("committed 4 statement")
	if got := run("LRANGE " + key + " 0 -1"); len(got) != 4 || got[0]+got[1]+got[2]+got[3] != "acef" {
		t.Fatalf("list after the commit: %v\n%s", got, h.screen())
	}
}
