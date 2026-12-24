package store

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAppendAllDeterministicAndIdempotent(t *testing.T) {
	h := &History{Dir: t.TempDir()}
	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	es := []HistoryEntry{{Time: ts, SQL: "select 1"}, {Time: ts, SQL: "select 2"}, {Time: ts, SQL: "select 1"}}
	if n, err := h.AppendAll("c", es); err != nil || n != 2 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if n, err := h.AppendAll("c", es); err != nil || n != 0 { // retry: nothing new
		t.Fatalf("retry n=%d err=%v", n, err)
	}
	got, _ := h.List("c", "", 0)
	if len(got) != 2 {
		t.Fatalf("want 2 unique entries, got %d", len(got))
	}
}

// Exporting the history and importing it back into the same connection adds nothing, whichever path wrote it.
func TestAppendAllMatchesAppendIDs(t *testing.T) {
	h := &History{Dir: t.TempDir()}
	base := time.Date(2024, 1, 2, 3, 4, 5, 123456789, time.UTC)
	for i := 0; i < 3; i++ {
		if err := h.Append("c", HistoryEntry{Time: base.Add(time.Duration(i) * time.Second), SQL: "select " + string(rune('1'+i)), Source: "editor"}); err != nil {
			t.Fatal(err)
		}
	}
	exported, _ := h.List("c", "", 0) // newest first, as ExportHistory writes it
	if n, err := h.AppendAll("c", exported); err != nil || n != 0 {
		t.Fatalf("re-import added %d (%v)", n, err)
	}
	// an older file whose IDs are not ours still dedupes on content
	old := make([]HistoryEntry, len(exported))
	for i, e := range exported {
		e.ID = "legacy-" + e.ID
		old[i] = e
	}
	if n, _ := h.AppendAll("c", old); n != 0 {
		t.Errorf("content dedupe failed, added %d", n)
	}
	// a non-empty incoming ID is kept
	if n, _ := h.AppendAll("c", []HistoryEntry{{ID: "mine", Time: base.Add(time.Hour), SQL: "select 9"}}); n != 1 {
		t.Fatal("new entry not written")
	}
	got, _ := h.List("c", "select 9", 0)
	if len(got) != 1 || got[0].ID != "mine" {
		t.Errorf("incoming ID lost: %+v", got)
	}
}

func TestAppendAllStoresOldestFirstSoTrimKeepsNewest(t *testing.T) {
	h := &History{Dir: t.TempDir()}
	base := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	var es []HistoryEntry // newest first, like an export
	for i := maxEntries + 500; i > 0; i-- {
		es = append(es, HistoryEntry{Time: base.Add(time.Duration(i) * time.Minute), SQL: "select " + strings.Repeat("x", 800) + string(rune(i))})
	}
	if n, err := h.AppendAll("c", es); err != nil || n != len(es) {
		t.Fatalf("n=%d err=%v", n, err)
	}
	got, _ := h.List("c", "", 1)
	if len(got) != 1 || !got[0].Time.Equal(base.Add(time.Duration(maxEntries+500)*time.Minute)) {
		t.Errorf("newest entry is not first in List: %+v", got)
	}
	// an import older than what is stored is interleaved by time, not appended after the newest
	h2 := &History{Dir: t.TempDir()}
	h2.Append("c", HistoryEntry{Time: base.Add(48 * time.Hour), SQL: "newer"})
	h2.AppendAll("c", []HistoryEntry{{Time: base, SQL: "older"}})
	all, _ := h2.List("c", "", 0)
	if len(all) != 2 || all[0].SQL != "newer" || all[1].SQL != "older" {
		t.Errorf("order: %+v", all)
	}
}

func TestEntryIDCoversAllFields(t *testing.T) {
	h := &History{Dir: t.TempDir()}
	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	long := strings.Repeat("a", maxSQLBytes+10)
	es := []HistoryEntry{
		{Time: ts, SQL: "update t set a=1", Original: "1"},
		{Time: ts, SQL: "update t set a=1", Original: "2"},
		{Time: ts, SQL: "update t set a=1", Original: "2", Database: "other"},
		{Time: ts, SQL: "update t set a=1", Original: "2", Database: "other", Duration: time.Second},
		{Time: ts, SQL: long + "x"},
		{Time: ts, SQL: long + "y"},
	}
	if n, err := h.AppendAll("c", es); err != nil || n != len(es) {
		t.Fatalf("n=%d err=%v, entries collapsed", n, err)
	}
}

func TestCommitOfAndLoggedRows(t *testing.T) {
	h := &History{Dir: t.TempDir()}
	h.Append("c", HistoryEntry{SQL: "one", Source: "gui", Original: `{"v":1}`, Commit: "a"})
	h.Append("c", HistoryEntry{SQL: "two", Source: "gui", Commit: "a"})
	h.Append("c", HistoryEntry{SQL: "alone", Source: "gui"})
	h.Append("c", HistoryEntry{SQL: "huge", Source: "gui", Original: strings.Repeat("x", MaxOriginalBytes+1)})
	es, err := h.List("c", "", 0)
	if err != nil || len(es) != 4 || es[0].Original != "" {
		t.Fatalf("rows too large to log are dropped whole: %d %v", len(es), err)
	}
	for i, want := range []string{"huge", "alone", "one", "one"} {
		if e, err := h.CommitOf("c", es[i].ID); err != nil || e.SQL != want {
			t.Errorf("%s: got %q %v", es[i].SQL, e.SQL, err)
		}
	}
	if _, err := h.CommitOf("c", "nope"); err == nil {
		t.Error("unknown id accepted")
	}
}

// A history that is full of long statements is not written again for every short one that is added.
func TestFullHistoryIsNotRewrittenForEachEntry(t *testing.T) {
	h := &History{Dir: t.TempDir()}
	long := make([]HistoryEntry, maxEntries)
	for i := range long {
		long[i] = HistoryEntry{Time: time.Unix(int64(i), 0), SQL: fmt.Sprintf("select %d -- %s", i, strings.Repeat("x", 1600))}
	}
	if _, err := h.AppendAll("c", long); err != nil {
		t.Fatal(err)
	}
	file := func() os.FileInfo {
		st, err := os.Stat(h.path("c"))
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	rewrites, was := 0, file()
	for i := range 2*trimSlack + 10 {
		if err := h.Append("c", HistoryEntry{SQL: fmt.Sprintf("select %d", i)}); err != nil {
			t.Fatal(err)
		}
		now := file()
		if !os.SameFile(was, now) {
			rewrites++
		}
		was = now
	}
	if rewrites != 1 && rewrites != 2 {
		t.Errorf("the file was written again %d times for %d entries, want a trim every %d", rewrites, 2*trimSlack+10, trimSlack)
	}
	if all, _ := h.List("c", "", 0); len(all) < maxEntries || len(all) > maxEntries+trimSlack || all[0].SQL != fmt.Sprintf("select %d", 2*trimSlack+9) {
		t.Errorf("%d entries, the newest %q", len(all), all[0].SQL)
	}
}

// Two programs that fill the same history past its limit both trim it, and neither loses what the other wrote.
func TestTwoProgramsTrimOneHistory(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	const each = maxEntries // together well past the limit
	for p := range 2 {
		wg.Go(func() {
			h := &History{Dir: dir}
			for i := range each {
				if err := h.Append("c", HistoryEntry{SQL: fmt.Sprintf("p%d %d", p, i), Partial: true}); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	all, err := (&History{Dir: dir}).List("c", "", 0)
	if err != nil || len(all) < maxEntries || len(all) > maxEntries+trimSlack {
		t.Fatalf("%d entries, %v", len(all), err)
	}
	next := map[string]int{"p0": each - 1, "p1": each - 1}
	for _, e := range all { // newest first: each program's entries are there without a gap
		p, n, _ := strings.Cut(e.SQL, " ")
		if n != fmt.Sprint(next[p]) || !e.Partial {
			t.Fatalf("%q (partial %v), want number %d of %s", e.SQL, e.Partial, next[p], p)
		}
		next[p]--
	}
}

// Entries with many logged rows pass the size of the file before their number does.
func TestHistoryIsCutToHalfItsSize(t *testing.T) {
	h := &History{Dir: t.TempDir()}
	rows := strings.Repeat("<", 60<<10) // six bytes each in the file
	for i := range 100 {
		if err := h.Append("c", HistoryEntry{SQL: fmt.Sprint(i), Original: rows}); err != nil {
			t.Fatal(err)
		}
		if st, err := os.Stat(h.path("c")); err != nil || st.Size() > maxFileSize {
			t.Fatalf("after %d entries: %v, %v", i+1, st.Size(), err)
		}
	}
	all, _ := h.List("c", "", 0)
	if len(all) < 20 || all[0].SQL != "99" || all[len(all)-1].SQL != fmt.Sprint(100-len(all)) {
		t.Errorf("%d entries", len(all))
	}
}
