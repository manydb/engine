package ui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/board"
	"manydb/internal/config"
	"manydb/internal/menus"
)

// sharedRepo makes a clone of an empty bare repository on disk.
func sharedRepo(t *testing.T) (bare, team string) {
	t.Helper()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "gitconfig")
	os.WriteFile(cfg, []byte("[user]\nname = T\nemail = t@example.com\n[init]\ndefaultBranch = main\n"), 0o644)
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	bare, team = filepath.Join(dir, "team.git"), filepath.Join(dir, "team")
	sharedGit(t, "init", "-q", "--bare", bare)
	sharedGit(t, "clone", "-q", bare, team)
	return bare, team
}

func sharedGit(t *testing.T, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", args...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestPublishAndPushFromTheTerminal(t *testing.T) {
	boardsDir(t)
	bare, team := sharedRepo(t)
	h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Queries.SharedDirs = []string{team} })
	t.Cleanup(func() { board.SetSharedDirs(nil) })
	h.connect()
	w := h.a.ws()
	q, err := h.a.d.Queries.Save("reports", "daily", nil, "select 1")
	if err != nil {
		t.Fatal(err)
	}
	w.sb.queryMenu(q)
	h.pickLabel("Publish to a shared folder…")
	h.want("Publish daily")
	h.press("enter")
	if b, err := os.ReadFile(filepath.Join(team, "reports", "daily.sql")); err != nil || !strings.Contains(string(b), "select 1") {
		t.Fatalf("%q %v", b, err)
	}
	w.publishQuery(q) // again: only after a yes
	h.press("enter")
	h.want("Replace it for everyone?")
	h.press("esc")

	// a shared query offers no change to the shared folder
	shared, err := h.a.d.Queries.Read(filepath.ToSlash(filepath.Join(team, "reports", "daily.sql")))
	if err != nil {
		t.Fatal(err)
	}
	w.sb.queryMenu(shared)
	for _, l := range h.menuLabels() {
		if l == menus.SidebarQuery[4].Label && menus.SidebarQuery[4].Action == "publish" {
			t.Errorf("a shared query offers %q", l)
		}
	}
	h.press("esc")

	nb := board.Board{Name: "Sales", Panels: []board.Panel{{Title: "n", Kind: "number", Query: "select 1"}}}
	if err := nb.Save(); err != nil {
		t.Fatal(err)
	}
	h.run("metrics")
	h.press("p")
	h.want("Publish board Sales")
	h.press("enter")
	h.press("esc")
	h.run("metrics")
	h.want("team/Sales")
	h.press("down", "e")
	h.want("read-only")
	h.press("x")
	if _, err := os.Stat(filepath.Join(team, "boards", "Sales.toml")); err != nil {
		t.Error("a shared board was deleted")
	}
	h.press("d")
	if _, err := os.Stat(filepath.Join(board.Dir(), "Sales copy.toml")); err != nil {
		t.Error(err)
	}
	h.press("esc")

	h.run("shared_folders")
	h.want("2 published files to push")
	h.press("u")
	h.want("Push team?")
	h.want("new      boards/Sales.toml")
	if out, _ := exec.Command("git", "-C", bare, "rev-parse", "--verify", "-q", "main").Output(); len(out) != 0 {
		t.Fatal("the preview pushed")
	}
	h.press("c")
	setField(t, h, "message", "our first queries")
	h.press("enter")
	if got := sharedGit(t, "-C", bare, "show", "--format=%s", "--name-only", "main"); got != "our first queries\n\nboards/Sales.toml\nreports/daily.sql" {
		t.Errorf("the server got %q", got)
	}
	h.want("nothing to push") // in the list, which is still open (#861)
	h.wantNot("files to push")

	// a stop is a dialog that says what to do
	os.WriteFile(filepath.Join(team, "reports", "daily.sql"), []byte("edited by hand"), 0o644)
	for len(h.a.overlays) > 0 {
		h.press("esc")
	}
	h.run("shared_folders")
	h.press("p")
	h.want("Pull stopped: team")
	h.want("did not publish")
}

func TestSharedFoldersNotConfigured(t *testing.T) {
	boardsDir(t)
	h := newHarness(t, nil)
	h.connect()
	h.run("shared_folders")
	h.want("no shared folders")
}

func TestPublishNotebookFromTheTerminal(t *testing.T) {
	boardsDir(t)
	team := t.TempDir()
	h := newHarness(t, func(_ *config.Connection, c *config.Config) { c.Queries.SharedDirs = []string{team} })
	t.Cleanup(func() { board.SetSharedDirs(nil) })
	h.connect()
	h.run("new_query_tab")
	h.queryTab().ed.SetText("-- the note\nselect 1;\nselect 2;")
	h.run("publish_notebook")
	setField(t, h, "name", "weekly")
	h.press("enter")
	b, err := os.ReadFile(filepath.Join(team, "notebooks", "weekly.sql"))
	if err != nil || !strings.HasSuffix(string(b), "-- the note\nselect 1;\nselect 2;") {
		t.Errorf("%q %v", b, err)
	}
}
