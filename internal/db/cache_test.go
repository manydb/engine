package db

import (
	"strings"
	"testing"
)

func TestCacheChange(t *testing.T) {
	const node, session = "PER NODE CACHE ", "PER SESSION CACHE "
	for _, c := range [][3]string{
		{"", "CACHE 1", ""}, {"", "CACHE 4", "CACHE 4"}, {"START WITH 1 CACHE 4 CYCLE", "CYCLE", "CACHE 1"}, {"CACHE 4", "CACHE 5", "CACHE 5"},
		{"", node + "7", node + "7"}, {node + "7", "", node + "1"}, {node + "7", node + "8", node + "8"}, {node + "7", session + "7", node + "1, " + session + "7"},
		{session + "5", "CACHE 1", session + "1, " + node + "1"}, {session + "5", node + "7", session + "1, " + node + "7"}, {session + "5", session + "6", session + "6"},
		{"CACHE 7", node + "7", ""}, {session + "7", "CACHE 7", ""}, {node + "7", "CACHE 8", "CACHE 8"}, {session + "7", "CACHE 8", session + "1, CACHE 8"},
	} {
		if got := strings.Join(CacheChange(c[0], c[1]), ", "); got != c[2] {
			t.Errorf("%q to %q: %q, want %q", c[0], c[1], got, c[2])
		}
	}
	if got := PlainCache(`CREATE SEQUENCE "PER NODE CACHE 3" START WITH 1 PER NODE CACHE 4`); got != `CREATE SEQUENCE "PER NODE CACHE 3" START WITH 1 CACHE 4` {
		t.Error(got)
	}
}
