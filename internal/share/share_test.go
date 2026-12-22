package share

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

var ctx = context.Background()

func write(t *testing.T, p, text string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func sh(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// team makes a bare repository on disk and two clones of it: ours and a colleague's.
func team(t *testing.T, seed bool) (bare, ours, theirs string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	t.Setenv("XDG_DATA_HOME", filepath.Join(dir, "data"))
	cfg := filepath.Join(dir, "gitconfig")
	write(t, cfg, "[user]\nname = T\nemail = t@example.com\n[init]\ndefaultBranch = main\n[commit]\ngpgsign = false\n")
	t.Setenv("GIT_CONFIG_GLOBAL", cfg)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	bare, ours, theirs = filepath.Join(dir, "team.git"), filepath.Join(dir, "ours"), filepath.Join(dir, "theirs")
	sh(t, dir, "init", "-q", "--bare", bare)
	sh(t, dir, "clone", "-q", bare, theirs)
	if seed {
		write(t, filepath.Join(theirs, "a.sql"), "-- name: A\nSELECT 1")
		sh(t, theirs, "add", ".")
		sh(t, theirs, "commit", "-qm", "first")
		sh(t, theirs, "push", "-q", "-u", "origin", "main")
	}
	sh(t, dir, "clone", "-q", bare, ours)
	return
}

func folder(p string) Folder { return Folders([]string{p})[0] }

func push(t *testing.T, dir string) (Preview, string, error) {
	t.Helper()
	p, err := PreviewPush(ctx, folder(dir))
	if err != nil {
		return p, "", err
	}
	said, err := Push(ctx, folder(dir), p.Message, p.Token)
	return p, said, err
}

func wantErr(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("want an error with %q, got %v", want, err)
	}
}

func TestWriteStaysInTheFolder(t *testing.T) {
	dir, out := t.TempDir(), t.TempDir()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	for _, bad := range []string{"../x.sql", "a/../../x.sql", "/x.sql", "a//x.sql", "", ".", ".git/hooks/x.sql", "a/.hidden.sql", "a\\b.sql", "a\nb.sql"} {
		if err := Write(dir, bad, []byte("x"), true); err == nil {
			t.Errorf("wrote %q", bad)
		}
	}
	if err := Write(dir, "reports/x.sql", []byte("one"), false); err != nil {
		t.Fatal(err)
	}
	if err := Write(dir, "reports/x.sql", []byte("two"), false); err != ErrExists {
		t.Errorf("%v", err)
	}
	if err := Write(dir, "reports/x.sql", []byte("two"), true); err != nil {
		t.Error(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "reports", "x.sql")); string(b) != "two" {
		t.Errorf("%q", b)
	}
	if es, _ := os.ReadDir(filepath.Join(dir, "reports")); len(es) != 1 {
		t.Errorf("left behind: %v", es)
	}
	wantErr(t, Write(filepath.Join(dir, "missing"), "x.sql", nil, true), "does not exist")
	if runtime.GOOS == "windows" {
		return
	}
	os.Symlink(out, filepath.Join(dir, "boards"))
	write(t, filepath.Join(out, "secret"), "keep")
	os.Symlink(filepath.Join(out, "secret"), filepath.Join(dir, "link.sql"))
	os.MkdirAll(filepath.Join(dir, ".git"), 0o755)
	os.Symlink(".git", filepath.Join(dir, "sneaky"))
	for _, rel := range []string{"boards/x.toml", "link.sql", "sneaky/x.sql"} {
		if err := Write(dir, rel, []byte("x"), true); err == nil {
			t.Errorf("wrote through the link %s", rel)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(out, "secret")); string(b) != "keep" {
		t.Error("a file outside changed")
	}
	if Inside(dir, filepath.Join(dir, "link.sql")) || !Inside(dir, filepath.Join(dir, "reports", "x.sql")) {
		t.Error("Inside")
	}
}

func TestPublishPushAndPull(t *testing.T) {
	bare, ours, theirs := team(t, true)
	if err := Write(ours, "reports/new query.sql", []byte("-- name: new query\nSELECT 2\n"), false); err != nil {
		t.Fatal(err)
	}
	if err := Write(ours, "a.sql", []byte("-- name: A\nSELECT 10"), true); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(ours, ".DS_Store"), "junk")
	st := Look(ctx, folder(ours))
	if !st.Git || st.Branch != "main" || len(st.Files) != 2 || st.Stop != "" || !strings.Contains(st.Summary, "2 published files to push") {
		t.Fatalf("%+v", st)
	}
	p, said, err := push(t, ours)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"new file reports/new query.sql\n+-- name: new query\n+SELECT 2\n", "changed a.sql\n@@", "-SELECT 1", "+SELECT 10"} {
		if !strings.Contains(p.Diff, want) {
			t.Errorf("the preview lacks %q:\n%s", want, p.Diff)
		}
	}
	if p.Message != "Share a, new query" || !strings.HasPrefix(said, "pushed 2 files to ") {
		t.Errorf("%q %q", p.Message, said)
	}
	if got := sh(t, bare, "show", "--format=%s", "--name-only", "main"); got != "Share a, new query\n\na.sql\nreports/new query.sql" {
		t.Errorf("the server got:\n%s", got)
	}
	if _, _, err := push(t, ours); err == nil || !strings.Contains(err.Error(), "nothing to push") {
		t.Errorf("%v", err)
	}
	changed, err := Pull(ctx, folder(theirs))
	if err != nil || strings.Join(changed, ",") != "a.sql,reports/new query.sql" {
		t.Errorf("%v %v", changed, err)
	}
	if changed, err := Pull(ctx, folder(theirs)); err != nil || len(changed) != 0 {
		t.Errorf("up to date: %v %v", changed, err)
	}
}

func TestPushToAnEmptyRepositoryFromASubfolder(t *testing.T) {
	bare, ours, _ := team(t, false)
	sub := filepath.Join(ours, "queries")
	os.MkdirAll(sub, 0o755)
	if err := Write(sub, "boards/Sales.toml", []byte("Name = \"Sales\"\n"), false); err != nil {
		t.Fatal(err)
	}
	if _, _, err := push(t, sub); err != nil {
		t.Fatal(err)
	}
	if got := sh(t, bare, "ls-tree", "-r", "--name-only", "main"); got != "queries/boards/Sales.toml" {
		t.Errorf("%s", got)
	}
}

func TestPushCommitsOnlyWhatWasPublishedAndShown(t *testing.T) {
	bare, ours, _ := team(t, true)
	before := sh(t, bare, "rev-parse", "main")
	Write(ours, "b.sql", []byte("SELECT 2"), false)
	p, err := PreviewPush(ctx, folder(ours))
	if err != nil {
		t.Fatal(err)
	}
	Write(ours, "b.sql", []byte("DROP TABLE x"), true)
	_, err = Push(ctx, folder(ours), "m", p.Token)
	wantErr(t, err, "changed since you looked")
	_, err = Push(ctx, folder(ours), "m", "")
	wantErr(t, err, "changed since you looked")

	// a query edited by hand, or put there by hand, is not manydb's to commit
	write(t, filepath.Join(ours, "a.sql"), "SELECT 'half done'")
	_, err = PreviewPush(ctx, folder(ours))
	wantErr(t, err, "changes manydb did not publish (a.sql)")
	_, err = Pull(ctx, folder(ours))
	wantErr(t, err, "changes manydb did not publish")
	if st := Look(ctx, folder(ours)); !strings.Contains(st.Stop, "a.sql") {
		t.Errorf("%+v", st)
	}
	sh(t, ours, "checkout", "-q", "a.sql")
	write(t, filepath.Join(ours, "connections.toml"), "[[connection]]\npassword = \"s3cret\"\n")
	_, err = PreviewPush(ctx, folder(ours))
	wantErr(t, err, "connections.toml")
	os.Remove(filepath.Join(ours, "connections.toml"))

	// a commit of the user's own would go out with the branch
	write(t, filepath.Join(ours, "own.txt"), "x")
	sh(t, ours, "add", "own.txt")
	sh(t, ours, "commit", "-qm", "own work")
	_, err = PreviewPush(ctx, folder(ours))
	wantErr(t, err, "1 commit manydb did not make")
	if sh(t, bare, "rev-parse", "main") != before {
		t.Error("something reached the server")
	}
}

func TestStagedFilesOutsideTheFolderStayOut(t *testing.T) {
	bare, ours, _ := team(t, true)
	sub := filepath.Join(ours, "sql")
	os.MkdirAll(sub, 0o755)
	write(t, filepath.Join(ours, "app.go"), "package app")
	sh(t, ours, "add", "app.go")
	Write(sub, "q.sql", []byte("SELECT 1"), false)
	if _, _, err := push(t, sub); err != nil {
		t.Fatal(err)
	}
	if got := sh(t, bare, "show", "--format=", "--name-only", "main"); got != "sql/q.sql" {
		t.Errorf("%s", got)
	}
	if got := sh(t, ours, "diff", "--cached", "--name-only"); got != "app.go" {
		t.Errorf("staged now: %q", got)
	}
}

func TestStopsInsteadOfMerging(t *testing.T) {
	bare, ours, theirs := team(t, true)
	theirPush := func(text string) {
		write(t, filepath.Join(theirs, "a.sql"), text)
		sh(t, theirs, "commit", "-qam", "theirs")
		sh(t, theirs, "push", "-q")
	}
	theirPush("SELECT 'theirs'")
	Write(ours, "b.sql", []byte("SELECT 2"), false)
	_, err := PreviewPush(ctx, folder(ours))
	wantErr(t, err, "pull first")
	if got := sh(t, ours, "status", "--porcelain"); got != "?? b.sql" {
		t.Errorf("the preview changed the folder: %s", got)
	}
	if _, err := Pull(ctx, folder(ours)); err != nil { // a new file of ours is not in the way
		t.Fatal(err)
	}

	// the same file changed on both sides
	Write(ours, "a.sql", []byte("SELECT 'ours'"), true)
	theirPush("SELECT 'theirs 2'")
	_, err = Pull(ctx, folder(ours))
	wantErr(t, err, "manydb does not merge")
	if b, _ := os.ReadFile(filepath.Join(ours, "a.sql")); string(b) != "SELECT 'ours'" {
		t.Errorf("our file was touched: %s", b)
	}
	sh(t, ours, "restore", "a.sql")
	if _, err := Pull(ctx, folder(ours)); err != nil {
		t.Fatal(err)
	}

	// the server refuses the push: the commit stays, nothing is forced
	hook := filepath.Join(bare, "hooks", "pre-receive")
	write(t, hook, "#!/bin/sh\necho no >&2\nexit 1\n")
	os.Chmod(hook, 0o755)
	server := sh(t, bare, "rev-parse", "main")
	_, _, err = push(t, ours)
	wantErr(t, err, "the commit is kept here")
	if sh(t, bare, "rev-parse", "main") != server {
		t.Error("the server moved")
	}
	if st := Look(ctx, folder(ours)); len(st.Commits) != 1 || st.Commits[0] != "Share b" {
		t.Errorf("%+v", st)
	}
	os.Remove(hook)
	theirPush("SELECT 'theirs 3'")
	_, _, err = push(t, ours)
	wantErr(t, err, "commits both here and on the server")
	_, err = Pull(ctx, folder(ours))
	wantErr(t, err, "pull --rebase")

	// a rebase that stopped in a conflict
	os.MkdirAll(filepath.Join(ours, ".git", "rebase-merge"), 0o755)
	_, err = Pull(ctx, folder(ours))
	wantErr(t, err, "not finished")
	os.Remove(filepath.Join(ours, ".git", "rebase-merge"))
}

func TestAKeptCommitGoesWithTheNextPush(t *testing.T) {
	bare, ours, _ := team(t, true)
	hook := filepath.Join(bare, "hooks", "pre-receive")
	write(t, hook, "#!/bin/sh\nexit 1\n")
	os.Chmod(hook, 0o755)
	Write(ours, "b.sql", []byte("SELECT 2"), false)
	if _, _, err := push(t, ours); err == nil {
		t.Fatal("pushed")
	}
	os.Remove(hook)
	if p, said, err := push(t, ours); err != nil || len(p.Commits) != 1 || !strings.HasPrefix(said, "pushed 1 commit") {
		t.Errorf("%+v %q %v", p, said, err)
	}
	if got := sh(t, bare, "log", "--format=%s", "-1", "main"); got != "Share b" {
		t.Errorf("%s", got)
	}
}

func TestCommitHooks(t *testing.T) {
	bare, ours, _ := team(t, true)
	server := sh(t, bare, "rev-parse", "main")
	hook := filepath.Join(ours, ".git", "hooks", "pre-commit")
	Write(ours, "b.sql", []byte("SELECT 2"), false)
	write(t, hook, "#!/bin/sh\necho lint says no >&2\nexit 1\n")
	os.Chmod(hook, 0o755)
	_, _, err := push(t, ours)
	wantErr(t, err, "lint says no")
	if got := sh(t, ours, "status", "--porcelain"); got != "?? b.sql" {
		t.Errorf("after a refused commit: %q", got)
	}
	write(t, hook, "#!/bin/sh\necho x > extra.txt; git add extra.txt\n")
	_, _, err = push(t, ours)
	wantErr(t, err, "a commit hook added extra.txt")
	if sh(t, bare, "rev-parse", "main") != server {
		t.Error("pushed what was not shown")
	}
}

func TestFoldersThatCannotBeExchanged(t *testing.T) {
	_, ours, _ := team(t, true)
	plain := t.TempDir()
	if st := Look(ctx, folder(plain)); st.Git || st.Stop != "" || !strings.Contains(st.Summary, "not a git checkout") {
		t.Errorf("%+v", st)
	}
	_, err := Pull(ctx, folder(plain))
	wantErr(t, err, "not a git checkout")
	if st := Look(ctx, folder(filepath.Join(plain, "gone"))); !strings.Contains(st.Stop, "does not exist") {
		t.Errorf("%+v", st)
	}
	sh(t, ours, "checkout", "-q", "-b", "side")
	_, err = Pull(ctx, folder(ours))
	wantErr(t, err, "follows no remote branch")
	sh(t, ours, "checkout", "-q", "--detach")
	_, err = Pull(ctx, folder(ours))
	wantErr(t, err, "no branch is checked out")
	sh(t, ours, "checkout", "-q", "main")
	sh(t, ours, "remote", "set-url", "origin", "https://user:t0ken@127.0.0.1:1/x.git")
	_, err = Pull(ctx, folder(ours))
	if err == nil || strings.Contains(err.Error(), "t0ken") {
		t.Errorf("%v", err)
	}
	if st := Look(ctx, folder(ours)); strings.Contains(st.Remote, "t0ken") || !strings.Contains(st.Remote, "127.0.0.1") {
		t.Errorf("%+v", st)
	}
}

func TestGitCannotHangOrAsk(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a POSIX script")
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GIT_DIR", "/elsewhere")
	fake := filepath.Join(bin, "git")
	write(t, fake, "#!/bin/sh\n[ -z \"$GIT_DIR\" ] && [ \"$GIT_TERMINAL_PROMPT\" = 0 ] && ! (: < /dev/tty) 2>/dev/null && echo fine\n")
	os.Chmod(fake, 0o755)
	if out, err := run(ctx, bin, "status"); err != nil || out != "fine" {
		t.Errorf("%q %v", out, err)
	}
	write(t, fake, "#!/bin/sh\nsleep 30 & wait\n")
	old := gitTimeout
	gitTimeout = 200 * time.Millisecond
	defer func() { gitTimeout = old }()
	start := time.Now()
	_, err := run(ctx, bin, "status")
	wantErr(t, err, "timed out")
	if time.Since(start) > 5*time.Second {
		t.Error("it hung")
	}
}
