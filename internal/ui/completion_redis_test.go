package ui

import (
	"strings"
	"testing"
)

func TestRedisCompletionTakesTheWholeKey(t *testing.T) {
	h := cutRedis(t)
	h.run("new_query_tab")
	h.typeText("GET user:1")
	h.press("tab")
	q := h.queryTab()
	if got := strings.TrimSpace(q.ed.Text()); got != "GET user:1:name" {
		t.Errorf("%q", got)
	}
	q.ed.Replace("")
	h.typeText("GET far:o") // only the server knows it; it needs quotes
	var texts []string
	for _, c := range q.ed.ac.items {
		texts = append(texts, c.Text)
	}
	if !q.ed.ac.open || len(texts) < 2 { // far:Off, far:o"ne two
		t.Fatalf("offered %q", texts)
	}
	h.typeText(`"`)
	q.ed.Replace("")
	h.typeText(`DEL "far:o`)
	for i, c := range q.ed.ac.items {
		if c.Text == `far:o"ne two` {
			q.ed.ac.sel = i
			q.ed.acceptComplete()
		}
	}
	if got := strings.TrimSpace(q.ed.Text()); got != `DEL "far:o\"ne two"` {
		t.Errorf("%q", got)
	}
}
