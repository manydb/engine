package web

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
)

func TestFoldsAndSplit(t *testing.T) {
	e := newEnv(t, "alert1")
	if code, _ := e.call("PUT", "/api/state/folds?key=c1/tab1", []int{1, 3}, "tok"); code != 200 {
		t.Fatalf("put: %d", code)
	}
	if got := e.s.o.State.Folds("c1/tab1"); len(got) != 2 || got[1] != 3 {
		t.Fatalf("folds: %v", got)
	}
	if code, _ := e.call("GET", "/api/state/folds", nil, "tok"); code != 400 {
		t.Fatalf("key required: %d", code)
	}
}

func TestSplitOffsetsAreUTF16AndLinear(t *testing.T) {
	e := newEnv(t, "")
	split := func(text string) (out [][2]int) {
		r := e.post("/api/split", map[string]string{"text": text, "dialect": "postgres"})
		if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	text := "select 'é😀';\nselect 2; select '日本'"
	u := utf16.Encode([]rune(text))
	var got []string
	for _, o := range split(text) {
		got = append(got, string(utf16.Decode(u[o[0]:o[1]])))
	}
	if len(got) != 3 || !strings.Contains(got[0], "'é😀'") || !strings.Contains(got[1], "select 2") || !strings.Contains(got[2], "'日本'") {
		t.Fatalf("%q", got)
	}
	start := time.Now()
	if n := len(split(strings.Repeat("insert into t values (1);\n", 20000))); n != 20000 {
		t.Fatalf("%d statements", n)
	}
	if d := time.Since(start); d > 5*time.Second { // it took half a minute when each offset was counted from the start
		t.Errorf("20,000 statements took %s", d)
	}
}
