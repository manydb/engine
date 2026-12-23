package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"manydb/internal/config"
)

// savedQueries puts n saved queries with a keyword each into the harness's store and opens a SQL editor.
func savedQueries(tb testing.TB, n int) (*harness, *queryTab) {
	h := newHarness(tb, func(_ *config.Connection, c *config.Config) {})
	h.a.d.NoTimers = true
	h.connect()
	for i := 0; i < n; i++ {
		if _, err := h.a.d.Queries.Save(fmt.Sprintf("folder%d", i%10), fmt.Sprintf("query %d", i), []string{fmt.Sprintf("kw%d", i)}, "select * from customers where id = 1"); err != nil {
			tb.Fatal(err)
		}
	}
	h.prefix("e")
	q := h.queryTab()
	q.ed.SetText("select * from cus")
	q.ed.cur = pos{0, len("select * from cus")}
	return h, q
}

// One iteration is what the editor asks after a typed character: the candidates for the word at the cursor, with 200
// saved queries on disk.
func BenchmarkCompleteWithSavedQueries(b *testing.B) {
	_, q := savedQueries(b, 200)
	b.ReportAllocs()
	for b.Loop() {
		if len(q.complete("cus")) == 0 {
			b.Fatal("no candidates")
		}
	}
}

// Completion offers the keywords of the saved queries from a list that is read off the UI loop (App.staleQueries): a query
// saved, changed or removed since, here or by another program, is offered or gone at a key two seconds later.
func TestCompletionFollowsTheSavedQueries(t *testing.T) {
	h, q := savedQueries(t, 3)
	offered := func(word string) string {
		h.a.queriesAt = time.Time{} // two seconds later
		h.pump(h.a.staleQueries())
		for _, c := range q.complete(word) {
			if c.Kind == "saved" && c.Text == word {
				return c.Insert
			}
		}
		return ""
	}
	if offered("kw1") == "" {
		t.Fatal("the keyword of a saved query is not offered")
	}
	nq, err := h.a.d.Queries.Save("", "fresh", []string{"freshkw"}, "select 1")
	if err != nil {
		t.Fatal(err)
	}
	if got := offered("freshkw"); got != "select 1" {
		t.Fatalf("a query saved just now: %q", got)
	}
	if err := h.a.d.Queries.Update(nq.Path, "select 2"); err != nil {
		t.Fatal(err)
	}
	if got := offered("freshkw"); got != "select 2" {
		t.Fatalf("after its text changed: %q", got)
	}
	if err := h.a.d.Queries.Delete(nq.Path); err != nil {
		t.Fatal(err)
	}
	if got := offered("freshkw"); got != "" {
		t.Fatalf("a deleted query is still offered: %q", got)
	}
	if err := os.WriteFile(filepath.Join(h.a.d.Queries.Root, "outside.sql"), []byte("-- keywords: outkw\nselect 3"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := offered("outkw"); got != "select 3" {
		t.Fatalf("a file another program wrote: %q", got)
	}
}
