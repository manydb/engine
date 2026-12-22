package store

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
)

func TestHistory(t *testing.T) {
	h := &History{Dir: t.TempDir()}
	for i, q := range []string{"select 1", "UPDATE t SET a=1", "select 2"} {
		if err := h.Append("Acme Prod/1", HistoryEntry{SQL: q, Source: "editor", Time: time.Unix(int64(1000+i), 0)}); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := h.List("Acme Prod/1", "", 0)
	if len(got) != 3 || got[0].SQL != "select 2" || got[2].SQL != "select 1" {
		t.Fatalf("order: %+v", got)
	}
	if got, _ = h.List("Acme Prod/1", "UPDATE", 0); len(got) != 1 {
		t.Errorf("search: %+v", got)
	}
	if got, _ = h.List("Acme Prod/1", "", 2); len(got) != 2 {
		t.Errorf("limit: %+v", got)
	}
	all, _ := h.List("Acme Prod/1", "", 0)
	if err := h.Delete("Acme Prod/1", all[1].ID); err != nil {
		t.Fatal(err)
	}
	if got, _ = h.List("Acme Prod/1", "", 0); len(got) != 2 || got[1].SQL != "select 1" {
		t.Errorf("after delete: %+v", got)
	}
	if st, _ := os.Stat(h.path("Acme Prod/1")); st.Mode().Perm() != 0o600 {
		t.Errorf("perms %v", st.Mode().Perm())
	}
	h.Clear("Acme Prod/1")
	if got, _ = h.List("Acme Prod/1", "", 0); len(got) != 0 {
		t.Error("clear")
	}
	if err := h.Clear("never-existed"); err != nil {
		t.Errorf("clearing nothing must not fail: %v", err)
	}
}

func TestHistoryTornLine(t *testing.T) {
	h := &History{Dir: t.TempDir()}
	h.Append("c", HistoryEntry{SQL: "select 1"})
	f, _ := os.OpenFile(h.path("c"), os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`{"id":"x","sql":"tor`)
	f.Close()
	if got, err := h.List("c", "", 0); err != nil || len(got) != 1 {
		t.Errorf("%+v %v", got, err)
	}
}

func TestQueries(t *testing.T) {
	s := &Queries{Root: filepath.Join(t.TempDir(), "q")}
	q, err := s.Save("reports", "Recent orders", []string{"ro", "recent"}, "SELECT * FROM orders;\n")
	if err != nil || q.Path != "reports/Recent_orders.sql" || q.Name != "Recent orders" || len(q.Keywords) != 2 || q.SQL != "SELECT * FROM orders;\n" {
		t.Fatalf("%+v %v", q, err)
	}
	if _, err := s.Save("", "plain", nil, "select 1"); err != nil {
		t.Fatal(err)
	}
	list, _ := s.List()
	if len(list) != 2 || list[0].Name != "plain" || list[1].Folder != "reports" {
		t.Fatalf("%+v", list)
	}
	if Keywords(list)["ro"].Name != "Recent orders" {
		t.Error("keyword lookup")
	}
	if err := s.Update(q.Path, "SELECT 2"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.Read(q.Path); got.SQL != "SELECT 2" || got.Name != "Recent orders" || len(got.Keywords) != 2 {
		t.Errorf("update lost header: %+v", got)
	}
	if err := s.Move(q.Path, "archive"); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Read("archive/Recent_orders.sql"); err != nil || got.Folder != "archive" {
		t.Errorf("%+v %v", got, err)
	}
	if err := s.Delete("archive/Recent_orders.sql"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"../x.sql", "/etc/passwd", ".."} {
		if _, err := s.Read(bad); err == nil || !strings.Contains(err.Error(), "invalid") {
			t.Errorf("path %q must be rejected, got %v", bad, err)
		}
	}
	if _, err := s.Save("../escape", "x", nil, ""); err == nil {
		t.Error("folder escape must be rejected")
	}
	if _, err := s.Save("", "  ", nil, ""); err == nil {
		t.Error("empty name")
	}
	// a "/" in the name is a folder separator
	if q, err := s.Save("", "webtest/orders by status", nil, "SELECT 1"); err != nil || q.Path != "webtest/orders_by_status.sql" || q.Folder != "webtest" || q.Name != "orders by status" {
		t.Errorf("folder in name: %+v %v", q, err)
	}
	for _, bad := range []string{"../x/y", "/etc/y", "a/../../y", "a/"} {
		if _, err := s.Save("", bad, nil, ""); err == nil {
			t.Errorf("name %q must be rejected", bad)
		}
	}
	if got, _ := (&Queries{Root: filepath.Join(t.TempDir(), "none")}).List(); len(got) != 0 {
		t.Error("missing root lists empty")
	}
}

func TestState(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "state.json")
	s, err := LoadState(p)
	if err != nil {
		t.Fatal(err)
	}
	k := TableKey("c", "d", "t")
	ts := TableState{Hidden: []string{"x"}, Sort: []db.Sort{{Column: "id", Desc: true}},
		Filters: db.FilterSet{Filters: []db.Filter{{Column: "a", Op: "=", Value: "1", Enabled: true}}}}
	if err := s.SetTable(k, ts); err != nil {
		t.Fatal(err)
	}
	if on, _ := s.TogglePin("c", "public.orders"); !on {
		t.Error("pin")
	}
	if on, _ := s.TogglePin("c", "public.orders"); on {
		t.Error("unpin")
	}
	for _, it := range []string{"a", "b", "a", "c"} {
		s.Touch("c", it)
	}
	s.SetLastSession([]Workspace{{"c", "d"}})
	s.SetRowLimit("c", 500)
	again, err := LoadState(p)
	if err != nil {
		t.Fatal(err)
	}
	if got := again.Table(k); len(got.Hidden) != 1 || got.Sort[0].Column != "id" || !got.Filters.Filters[0].Enabled {
		t.Errorf("%+v", got)
	}
	if r := again.Recent("c"); strings.Join(r, ",") != "c,a,b" {
		t.Errorf("recent %v", r)
	}
	if again.RowLimit("c", 100) != 500 || again.RowLimit("other", 100) != 100 || len(again.Pinned("c")) != 0 || len(again.LastSession()) != 1 {
		t.Error("misc")
	}
	// the copy handed out must not alias the saved state
	cp := again.Table(k)
	cp.Filters.Filters[0].Value = "mutated"
	cp.Hidden[0] = "mutated"
	if again.Table(k).Filters.Filters[0].Value == "mutated" || again.Table(k).Hidden[0] == "mutated" {
		t.Error("Table() must return a copy")
	}
}

func TestCorruptStateIsMovedAsideNotFatal(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.json")
	os.WriteFile(p, []byte("{broken"), 0o600)
	s, err := LoadState(p)
	if err != nil || s.Recovered == "" {
		t.Fatalf("corrupt state must start fresh with a notice: %v %q", err, s.Recovered)
	}
	if _, err := os.Stat(p + ".corrupt"); err != nil {
		t.Error("the bad file is kept for inspection")
	}
	if err := s.SetRowLimit("c", 5); err != nil {
		t.Fatal(err)
	}
	if again, _ := LoadState(p); again.RowLimit("c", 0) != 5 {
		t.Error("the fresh state is usable")
	}
}

func TestHistoryIsBounded(t *testing.T) {
	h := &History{Dir: t.TempDir()}
	big := strings.Repeat("x", 300) // ~ 400 bytes a line: 5000 lines is ~2 MB, well over the 1 MB floor
	// the trim fires by file size, so "twice the cap" is approximate: write well past it, not 10 past it
	total := maxEntries*2 + maxEntries/2
	for i := 0; i < total; i++ {
		if err := h.Append("c", HistoryEntry{SQL: fmt.Sprintf("%d %s", i, big)}); err != nil {
			t.Fatal(err)
		}
	}
	all, _ := h.List("c", "", 0)
	if len(all) > maxEntries*2 || len(all) < maxEntries/2 { // trimmed back to the cap whenever it reaches twice the cap
		t.Fatalf("history must stay between %d and %d entries, got %d", maxEntries/2, maxEntries*2, len(all))
	}
	if !strings.HasPrefix(all[0].SQL, fmt.Sprint(total-1)+" ") {
		t.Errorf("the newest entry survives: %q", all[0].SQL[:10])
	}
}

func TestStateMergesWritesFromAnotherProcess(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.json")
	a, _ := LoadState(p)
	b, _ := LoadState(p)
	if _, err := a.TogglePin("c", "public.users"); err != nil {
		t.Fatal(err)
	}
	if err := b.Touch("c", "public.orders"); err != nil { // b's snapshot predates a's pin
		t.Fatal(err)
	}
	r, _ := LoadState(p)
	if len(r.Pinned("c")) != 1 || len(r.Recent("c")) != 1 {
		t.Errorf("pin %v recent %v: a write from one process must not drop the other's", r.Pinned("c"), r.Recent("c"))
	}
}

func TestHistoryAppendAfterTornLineKeepsNewEntry(t *testing.T) {
	h := &History{Dir: t.TempDir()}
	h.Append("c", HistoryEntry{SQL: "select 1"})
	f, _ := os.OpenFile(h.path("c"), os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString(`{"id":"x","sql":"tor`)
	f.Close()
	h.Append("c", HistoryEntry{SQL: "select AFTER"})
	if got, _ := h.List("c", "AFTER", 0); len(got) != 1 {
		t.Errorf("the entry appended after a torn line was lost: %+v", got)
	}
}

func TestQueriesSaveRefusesNameCollision(t *testing.T) {
	s := &Queries{Root: t.TempDir()}
	if _, err := s.Save("", "a b", nil, "select 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Save("", "a?b", nil, "select 2"); err == nil {
		t.Error("a different query with the same file name must not overwrite")
	}
	if _, err := s.Save("", "a b", nil, "select 3"); err != nil {
		t.Errorf("re-saving the same query overwrites: %v", err)
	}
}

func TestQueriesRejectInjectionAndRootDelete(t *testing.T) {
	s := &Queries{Root: filepath.Join(t.TempDir(), "q")}
	if _, err := s.Save("", "a\nDROP TABLE t;", nil, "select 1"); err == nil {
		t.Error("a name with a line break must be refused")
	}
	if _, err := s.Save("", "ok", []string{"x\ny"}, "select 1"); err == nil {
		t.Error("keywords with a line break must be refused")
	}
	s.Save("", "keep", nil, "select 1")
	for _, p := range []string{"", ".", "a/.."} {
		if err := s.Delete(p); err == nil {
			t.Errorf("Delete(%q) must not remove the root", p)
		}
	}
	if got, _ := s.List(); len(got) != 1 {
		t.Errorf("queries lost: %v", got)
	}
}

func TestQueriesSaveIfAbsent(t *testing.T) {
	s := &Queries{Root: t.TempDir()}
	if _, err := s.SaveIfAbsent("", "daily", nil, "select 1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SaveIfAbsent("", "daily", nil, "select 2"); !errors.Is(err, ErrExists) {
		t.Errorf("want ErrExists, got %v", err)
	}
	if q, _ := s.Read("daily.sql"); !strings.Contains(q.SQL, "select 1") {
		t.Errorf("the file must be untouched: %q", q.SQL)
	}
}

func TestStateM678(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.json")
	s, _ := LoadState(p)
	s.SetBackupOptions("c", map[string]string{"gzip": "1"})
	s.AddRecentFile("a", 2)
	s.AddRecentFile("b", 2)
	s.AddRecentFile("a", 2)
	s.AddRecentFile("c", 2)
	s.SetConnectionSort("tag")
	s.SetGroups("c", []ItemGroup{{"G", []string{"public.t"}}})
	s, _ = LoadState(p)
	if s.BackupOptions("c")["gzip"] != "1" || strings.Join(s.RecentFiles(), ",") != "c,a" || s.ConnectionSort() != "tag" || s.Groups("c")[0].Items[0] != "public.t" {
		t.Fatalf("%v %v %v %v", s.BackupOptions("c"), s.RecentFiles(), s.ConnectionSort(), s.Groups("c"))
	}
	s.AddRecentFile("x", 0)
	if len(s.RecentFiles()) != 0 {
		t.Fatal("max 0 should forget")
	}
}

func TestHistoryFileNamesAreDistinct(t *testing.T) {
	h := &History{Dir: t.TempDir()}
	if h.path("a b") == h.path("a_b") || h.path("c") != filepath.Join(h.Dir, "c.jsonl") {
		t.Fatalf("%s %s", h.path("a b"), h.path("a_b"))
	}
	os.WriteFile(filepath.Join(h.Dir, "a_b.jsonl"), []byte("x\n"), 0o600) // a file from before the encoding is adopted at startup, not by path()
	if _, err := os.Stat(h.path("a b")); err == nil {
		t.Error("path() must be pure")
	}
	h.MigrateLegacy([]string{"a b"})
	if _, err := os.Stat(h.path("a b")); err != nil {
		t.Error("legacy file not adopted")
	}
}

func TestSharedQueryReadNeedsSQLSuffix(t *testing.T) {
	shared := t.TempDir()
	os.WriteFile(filepath.Join(shared, ".env"), []byte("SECRET=1"), 0o600)
	s := &Queries{Root: t.TempDir()}
	s.AddDir(shared)
	if _, err := s.Read(filepath.Join(shared, ".env")); err == nil {
		t.Fatal("a non-.sql file under a shared dir was read")
	}
}

func TestChats(t *testing.T) {
	c := &Chats{Dir: t.TempDir()}
	ch := c.New("my conn")
	long := strings.Repeat("é", 80)
	ch.Messages = []ChatMessage{{Role: "user", Content: long, At: time.Now()}, {Role: "assistant", Content: "Use an INDEX", At: time.Now()}}
	if err := c.Save("my conn", ch); err != nil {
		t.Fatal(err)
	}
	if len([]rune(ch.Title)) != 60 {
		t.Fatalf("title %d", len([]rune(ch.Title)))
	}
	ch2 := c.New("my conn")
	ch2.Messages = []ChatMessage{{Role: "user", Content: "hello"}}
	c.Save("my conn", ch2)
	got, err := c.Load("my conn", ch.ID)
	if err != nil || len(got.Messages) != 2 || got.Messages[1].Content != "Use an INDEX" {
		t.Fatalf("%v %+v", err, got)
	}
	if l, _ := c.List("my conn"); len(l) != 2 || l[0].ID != ch2.ID || l[0].Count != 1 {
		t.Fatalf("list %+v", l)
	}
	if s := c.Search("my conn", "index"); len(s) != 1 || s[0].ID != ch.ID {
		t.Fatalf("search %+v", s)
	}
	if s := c.Search("my conn", "HELLO"); len(s) != 1 || s[0].ID != ch2.ID {
		t.Fatalf("title search %+v", s)
	}
	os.WriteFile(filepath.Join(c.dir("my conn"), "bad.json"), []byte("{nope"), 0o600)
	if l, _ := c.List("my conn"); len(l) != 2 {
		t.Fatalf("bad file not skipped: %+v", l)
	}
	if _, err := c.Load("my conn", "../x"); err == nil {
		t.Error("path id accepted")
	}
	if err := c.Delete("my conn", ch.ID); err != nil {
		t.Fatal(err)
	}
	if l, _ := c.List("my conn"); len(l) != 1 {
		t.Fatal(l)
	}
	if l, _ := c.List("other"); len(l) != 0 {
		t.Fatal(l)
	}
}

func TestStateLastConnectedAndDiagramColors(t *testing.T) {
	p := filepath.Join(t.TempDir(), "state.json")
	s, _ := LoadState(p)
	if err := s.TouchConnected("a"); err != nil {
		t.Fatal(err)
	}
	s.SetDiagramColors("a", map[string]string{"public.t": "red"})
	s2, _ := LoadState(p)
	if s2.LastConnected()["a"].IsZero() || s2.DiagramColors("a")["public.t"] != "red" {
		t.Fatal("not persisted")
	}
	s2.SetDiagramColors("a", nil)
	if len(s2.DiagramColors("a")) != 0 {
		t.Fatal("not cleared")
	}
}

func TestRevealArgv(t *testing.T) {
	if a := revealCmd("darwin", "/x/y.sql"); strings.Join(a, " ") != "open -R /x/y.sql" {
		t.Error(a)
	}
	if a := revealCmd("linux", "/x/y.sql"); strings.Join(a, " ") != "xdg-open /x" {
		t.Error(a)
	}
	if a := revealCmd("windows", `C:\y.sql`); a[1] != `/select,C:\y.sql` {
		t.Error(a)
	}
	var got []string
	revealRun = func(a []string) error { got = a; return nil }
	defer func() { revealRun = func(a []string) error { return exec.Command(a[0], a[1:]...).Start() } }()
	if Reveal("/x/y") != nil || len(got) == 0 || Reveal("") == nil {
		t.Error("reveal")
	}
}

func TestMoveDoesNotReplaceAnotherQuery(t *testing.T) {
	s := &Queries{Root: t.TempDir()}
	for _, f := range []string{"", "x"} {
		if _, err := s.Save(f, "a", nil, "select '"+f+"'"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Move("a.sql", "x"); !errors.Is(err, ErrExists) {
		t.Fatalf("want ErrExists, got %v", err)
	}
	if qs, _ := s.List(); len(qs) != 2 || qs[0].SQL != "select ''" || qs[1].SQL != "select 'x'" {
		t.Fatalf("%+v", qs)
	}
	if err := s.Move("a.sql", ""); err != nil { // where it already is
		t.Fatal(err)
	}
}

func TestListSkipsWhatCannotBeRead(t *testing.T) {
	s, shared := &Queries{Root: t.TempDir()}, t.TempDir()
	s.AddDir(shared)
	if _, err := s.Save("", "good", nil, "select 1"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(shared, "team.sql"), []byte("select 2"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{s.Root, shared} {
		if err := os.Symlink(filepath.Join(d, "gone"), filepath.Join(d, "dangling.sql")); err != nil {
			t.Skip(err)
		}
	}
	if qs, err := s.List(); err != nil || len(qs) != 2 {
		t.Fatalf("%v %+v", err, qs)
	}
}
