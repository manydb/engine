package store

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// queryNames is what the list shows: folder, name, file name.
func queryNames(t *testing.T, s *Queries) []string {
	t.Helper()
	l, err := s.List()
	if err != nil {
		t.Fatal(err)
	}
	out := []string{}
	for _, q := range l {
		out = append(out, q.Folder+"|"+q.Name+"|"+filepath.Base(filepath.FromSlash(q.Path)))
	}
	return out
}

func TestRenameToTheSameFile(t *testing.T) {
	for _, c := range []struct{ from, to, file string }{
		{"top: customers", "top customers", "top_customers.sql"},
		{"Kunden größe", "Kunden Größe", "Kunden_Gr_e.sql"},
		{"sales per day", "Sales per day", "Sales_per_day.sql"},
		{"a b", "c d", "c_d.sql"},
	} {
		s := &Queries{Root: t.TempDir()}
		old, err := s.Save("r", c.from, []string{"kw"}, "select 1")
		if err != nil {
			t.Fatal(err)
		}
		q, err := s.Rename(old.Path, old.Folder, c.to)
		if err != nil {
			t.Errorf("%q to %q: %v", c.from, c.to, err)
			continue
		}
		if l := queryNames(t, s); len(l) != 1 || l[0] != "r|"+c.to+"|"+c.file {
			t.Errorf("%q to %q: %v", c.from, c.to, l)
		}
		if got, err := s.Read(q.Path); err != nil || got.Name != c.to || got.SQL != "select 1" || len(got.Keywords) != 1 {
			t.Errorf("%q to %q: %+v %v", c.from, c.to, got, err)
		}
	}
}

// Another query is never replaced, on either kind of disk, nor is the file a link points to.
func TestRenameKeepsOtherQueries(t *testing.T) {
	s := &Queries{Root: t.TempDir()}
	s.Save("", "one", nil, "select 1")
	s.Save("", "two", nil, "select 2")
	if _, err := s.Rename("one.sql", "", "two"); !errors.Is(err, ErrExists) {
		t.Fatalf("onto another query: %v", err)
	}
	if err := os.Symlink("two.sql", filepath.Join(s.Root, "link.sql")); err == nil {
		if _, err := s.Rename("link.sql", "", "two"); !errors.Is(err, ErrExists) {
			t.Fatalf("a link onto its file: %v", err)
		}
	}
	if _, err := s.Rename("one.sql", "", " "); err == nil {
		t.Fatal("no name")
	}
	if q, err := s.Read("one.sql"); err != nil || q.SQL != "select 1" {
		t.Fatalf("%+v %v", q, err)
	}
	if q, err := s.Read("two.sql"); err != nil || q.SQL != "select 2" {
		t.Fatalf("%+v %v", q, err)
	}
	if q, err := s.Rename("one.sql", "", "reports/uno"); err != nil || q.Path != "reports/uno.sql" { // a folder in the name, as when it is saved
		t.Fatalf("%+v %v", q, err)
	}
}

func TestUpdateFromKeepsAChangeMadeElsewhere(t *testing.T) {
	s := &Queries{Root: t.TempDir()}
	s.Save("", "daily", []string{"kw"}, "select 1")
	if err := s.UpdateFrom("daily.sql", "select 1", "select 10"); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(s.Root, "daily.sql")
	os.WriteFile(p, []byte("-- name: daily\nselect 'theirs'\r\n"), 0o600)
	if err := s.UpdateFrom("daily.sql", "select 10", "select 100"); !errors.Is(err, ErrChanged) {
		t.Fatalf("over another text: %v", err)
	}
	if q, _ := s.Read("daily.sql"); q.SQL != "select 'theirs'\r\n" {
		t.Fatalf("%q", q.SQL)
	}
	if err := s.UpdateFrom("daily.sql", "select 'theirs'\n", "-- name: mine\nselect 2"); err != nil { // an editor has no \r
		t.Fatal(err)
	}
	if err := s.UpdateFrom("daily.sql", "-- name: mine\nselect 2", "select 3"); err != nil { // a header typed on top is not a change
		t.Fatal(err)
	}
	if err := s.UpdateFrom("daily.sql", "gone", "select 3"); err != nil { // the same text already
		t.Fatal(err)
	}
}
