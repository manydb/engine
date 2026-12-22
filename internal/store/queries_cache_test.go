package store

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// List opens a query file only when the file changed, whoever changed it, and never hands out its own copy.
func TestListReadsAFileOnlyWhenItChanged(t *testing.T) {
	s := &Queries{Root: t.TempDir()}
	const n = 20
	for i := 0; i < n; i++ {
		if _, err := s.Save("reports", fmt.Sprintf("q%02d", i), []string{fmt.Sprintf("k%02d", i)}, "select 1"); err != nil {
			t.Fatal(err)
		}
	}
	list := func(step string, wantReads int) []Query {
		t.Helper()
		qs, err := s.List()
		if err != nil {
			t.Fatalf("%s: %v", step, err)
		}
		if s.reads != wantReads {
			t.Fatalf("%s: %d files read so far, want %d", step, s.reads, wantReads)
		}
		return qs
	}
	first := list("first list", n)
	again := list("nothing changed", n)
	if !reflect.DeepEqual(first, again) {
		t.Fatalf("the second list differs:\n%+v\n%+v", first, again)
	}
	again[0].Keywords[0] = "scribbled" // the caller's copy
	if qs := list("after a caller changed its copy", n); qs[0].Keywords[0] != "k00" {
		t.Fatalf("a caller's change reached the next list: %v", qs[0].Keywords)
	}

	// this process rewrites a query with text of the same length, at once: only that file is read again
	if err := s.Update(first[3].Path, "select 2"); err != nil {
		t.Fatal(err)
	}
	if qs := list("after Update", n+1); qs[3].SQL != "select 2" {
		t.Fatalf("after Update: %q", qs[3].SQL)
	}
	if _, err := s.Save("reports", "q05", []string{"new"}, "select 5"); err != nil {
		t.Fatal(err)
	}
	if qs := list("after Save over a query", n+2); !reflect.DeepEqual(qs[5].Keywords, []string{"new"}) || qs[5].SQL != "select 5" {
		t.Fatalf("after Save: %+v", qs[5])
	}

	// another program replaces a file (new size), then rewrites one in place with the same size and a later time
	p7 := filepath.Join(s.Root, "reports", "q07.sql")
	if err := os.WriteFile(p7, []byte("-- name: q07\n-- keywords: outside\nselect 77"), 0o600); err != nil {
		t.Fatal(err)
	}
	if qs := list("after a write from outside", n+3); !reflect.DeepEqual(qs[7].Keywords, []string{"outside"}) || qs[7].SQL != "select 77" {
		t.Fatalf("after a write from outside: %+v", qs[7])
	}
	if err := os.WriteFile(p7, []byte("-- name: q07\n-- keywords: outside\nselect 78"), 0o600); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(p7, later, later); err != nil {
		t.Fatal(err)
	}
	if qs := list("after a same-size write with a new time", n+4); qs[7].SQL != "select 78" {
		t.Fatalf("after a same-size write: %q", qs[7].SQL)
	}

	// a file that another program removed leaves the list, and comes back as a new file when it is written again
	if err := os.Remove(p7); err != nil {
		t.Fatal(err)
	}
	if qs := list("after a removal from outside", n+4); len(qs) != n-1 {
		t.Fatalf("%d queries after a removal, want %d", len(qs), n-1)
	}
	if err := os.WriteFile(p7, []byte("select 7"), 0o600); err != nil {
		t.Fatal(err)
	}
	if qs := list("after the file came back", n+5); len(qs) != n || qs[7].SQL != "select 7" {
		t.Fatalf("after the file came back: %d queries, %+v", len(qs), qs[7])
	}

	// moving and deleting through the store
	if err := s.Move(first[0].Path, "archive"); err != nil {
		t.Fatal(err)
	}
	qs, err := s.List()
	if err != nil || len(qs) != n || qs[0].Folder != "archive" || qs[0].Name != "q00" {
		t.Fatalf("after Move: %v %d %+v", err, len(qs), qs[0])
	}
	if err := s.Delete(qs[0].Path); err != nil {
		t.Fatal(err)
	}
	if qs, err := s.List(); err != nil || len(qs) != n-1 || qs[0].Name != "q01" {
		t.Fatalf("after Delete: %v %d", err, len(qs))
	}
}

// A linked query file is read again when the file it points to changes: the link itself stays as it was.
func TestListFollowsALinkedFile(t *testing.T) {
	s := &Queries{Root: t.TempDir()}
	target := filepath.Join(t.TempDir(), "real.sql")
	if err := os.WriteFile(target, []byte("select 1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(s.Root, "linked.sql")); err != nil {
		t.Skip("no symbolic links here:", err)
	}
	if qs, err := s.List(); err != nil || len(qs) != 1 || qs[0].SQL != "select 1" {
		t.Fatalf("first list: %v %+v", err, qs)
	}
	if err := os.WriteFile(target, []byte("select 22"), 0o600); err != nil {
		t.Fatal(err)
	}
	if qs, err := s.List(); err != nil || len(qs) != 1 || qs[0].SQL != "select 22" {
		t.Fatalf("after the target changed: %v %+v", err, qs)
	}
}

// One iteration lists 200 saved queries that did not change, which is what every key in the SQL editor does.
func BenchmarkListUnchanged(b *testing.B) {
	s := &Queries{Root: b.TempDir()}
	for i := 0; i < 200; i++ {
		if _, err := s.Save(fmt.Sprintf("folder%d", i%10), fmt.Sprintf("query %d", i), []string{fmt.Sprintf("kw%d", i)}, "select * from customers where id = 1"); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := s.List(); err != nil {
		b.Fatal(err)
	}
	s.reads = 0
	b.ReportAllocs()
	for b.Loop() {
		if qs, err := s.List(); err != nil || len(qs) != 200 {
			b.Fatal(err, len(qs))
		}
	}
	b.ReportMetric(float64(s.reads)/float64(b.N), "files-read/op")
}
