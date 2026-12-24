package ui

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
	"manydb/internal/store"
)

// TestHistorySearchReadsTheWholeHistory: the filter looked at the newest 500 entries only and said "Nothing matches" for a
// statement the history has, and the browser finds.
func TestHistorySearchReadsTheWholeHistory(t *testing.T) {
	h := newHarness(t, nil)
	h.a.d.NoTimers = true // a search starts at once
	h.connect()
	w := h.a.ws()
	var es []store.HistoryEntry
	at := time.Now().Add(-time.Hour)
	for i := range 1200 {
		es = append(es, store.HistoryEntry{ID: fmt.Sprintf("h%d", i), Time: at.Add(time.Duration(i) * time.Second), SQL: fmt.Sprintf("SELECT %d AS n", i)})
	}
	if n, err := h.a.d.Hist.AppendAll(w.conn.Name, es); err != nil || n != len(es) {
		t.Fatal(n, err)
	}
	listed := func() (out []string) {
		h.screen()
		for _, r := range w.sb.rows() {
			out = append(out, r.h.SQL)
		}
		return out
	}
	h.press("ctrl+h", "3")
	if l := listed(); len(l) != 500 || l[0] != "SELECT 1199 AS n" {
		t.Fatalf("%d entries, first %q", len(l), l[0])
	}
	h.want("newest 500 listed")
	h.press("/")
	h.typeText("select 12 ")
	if l := listed(); len(l) != 1 || l[0] != "SELECT 12 AS n" {
		t.Fatalf("found %q", l)
	}
	h.wantNot("Nothing matches")
	h.press("esc", "/")
	h.typeText("as n")
	if l := listed(); len(l) != 500 || l[499] != "SELECT 700 AS n" {
		t.Fatalf("%d matches, last %q", len(l), l[len(l)-1])
	}
	h.want("newest 500 matches")
	h.typeText("o")
	h.want("Nothing matches")
	h.press("esc")
	h.want("newest 500 listed")

	// a found old entry opens like a listed one
	h.press("/")
	h.typeText("select 34 ")
	h.press("enter", "enter")
	if q, ok := w.tab().(*queryTab); !ok || q.ed.Text() != "SELECT 34 AS n" {
		t.Fatalf("Enter on the found entry opened %q", w.tab().Title())
	}
}

// TestHistorySearchWhileTyping: until the file has been read the list shows what it has, and an answer to an earlier text
// is dropped.
func TestHistorySearchWhileTyping(t *testing.T) {
	h := newHarness(t, nil)
	h.a.d.NoTimers = true // a search starts at once
	h.connect()
	w := h.a.ws()
	var es []store.HistoryEntry
	for i := range 700 {
		es = append(es, store.HistoryEntry{ID: fmt.Sprintf("h%d", i), Time: time.Now().Add(time.Duration(i-700) * time.Second), SQL: fmt.Sprintf("select %d as n", i)})
	}
	if _, err := h.a.d.Hist.AppendAll(w.conn.Name, es); err != nil {
		t.Fatal(err)
	}
	h.press("ctrl+h", "3")
	s := w.sb
	s.q.Set("select 1")
	first := s.findInList()
	h.want("searching…")
	h.wantNot("Nothing matches")
	s.q.Set("select 15")
	second := s.findInList()
	h.pump(first)
	if !s.past.busy || s.past.hits != nil {
		t.Fatal("the answer to the earlier text was taken")
	}
	h.pump(second)
	if n := len(s.rows()); s.past.busy || n != 11 { // 15, 150 to 159
		t.Fatalf("busy %v, %d rows", s.past.busy, n)
	}
	// the cursor stays on its entry when the rest of the matches comes in
	h.press("esc")
	if _, err := h.a.d.Hist.AppendAll(w.conn.Name, []store.HistoryEntry{{ID: "new", Time: time.Now(), SQL: "select 6 -- from the browser"}}); err != nil {
		t.Fatal(err)
	}
	s.q.Set("select 6")
	late := s.findInList()
	s.sel = 3
	on, _ := s.current()
	h.pump(late)
	if r, _ := s.current(); r.h.ID != on.h.ID || !strings.Contains(s.rows()[0].h.SQL, "browser") {
		t.Fatalf("the cursor went from %q to %q", on.h.SQL, r.h.SQL)
	}
}

// TestHistorySearchFollowsAReload: a list read again (an import does it) must not leave the filter on the old answer.
func TestHistorySearchFollowsAReload(t *testing.T) {
	h := newHarness(t, nil)
	h.a.d.NoTimers = true
	h.connect()
	w := h.a.ws()
	h.press("ctrl+h", "3", "/")
	h.typeText("needle")
	h.want("Nothing matches")
	if _, err := h.a.d.Hist.AppendAll(w.conn.Name, []store.HistoryEntry{{ID: "x", Time: time.Now(), SQL: "select 'needle'"}}); err != nil {
		t.Fatal(err)
	}
	late := w.sb.findInHistory() // the same text: nothing to do
	if late != nil {
		t.Fatal("the same text is searched twice")
	}
	h.pump(w.sb.readHistory())
	h.wantNot("Nothing matches")
	if n := len(w.sb.rows()); n != 1 || w.sb.past.busy {
		t.Fatalf("%d rows, busy %v", n, w.sb.past.busy)
	}
}

// #916: the open History tab follows what runs; it said "Nothing run yet".
func TestOpenHistoryFollows(t *testing.T) {
	h := newHarness(t, nil)
	h.a.d.NoTimers = true
	h.connect()
	w := h.a.ws()
	at := time.Now().Add(-time.Hour)
	for i := range 3 {
		h.a.d.Hist.Append(w.conn.Name, store.HistoryEntry{Time: at.Add(time.Duration(i) * time.Second), SQL: fmt.Sprintf("SELECT %d AS n", i)})
	}
	listed := func(want ...string) {
		t.Helper()
		h.screen()
		var got []string
		for _, r := range w.sb.rows() {
			got = append(got, r.h.SQL)
		}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Fatalf("listed %q, want %q", got, want)
		}
	}
	h.press("ctrl+h", "3", "down")
	listed("SELECT 2 AS n", "SELECT 1 AS n", "SELECT 0 AS n")
	h.pump(w.execute([]db.Statement{{Text: "delete from a"}, {Text: "delete from b"}}, nil))
	listed("delete from b", "delete from a", "SELECT 2 AS n", "SELECT 1 AS n", "SELECT 0 AS n")
	if got := w.sb.rows()[w.sb.sel].h.SQL; got != "SELECT 1 AS n" {
		t.Errorf("the cursor went to %q", got)
	}
	h.press("/")
	h.typeText("delete")
	listed("delete from b", "delete from a")
	h.pump(w.execute([]db.Statement{{Text: "delete from c"}}, nil))
	listed("delete from c", "delete from b", "delete from a")
}
