package share

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"manydb/internal/proc"
)

// gitTimeout bounds one git command, so a stalled remote or a hook cannot hang the app.
var gitTimeout = 90 * time.Second

var gitMu sync.Mutex // one pull or push at a time in this process; git's own index lock covers other processes

// Change is a published file that is not committed yet.
type Change struct {
	Path string `json:"path"` // in the shared folder
	New  bool   `json:"new"`
}

// Status is a shared folder as it is on disk; nothing is fetched to make it.
type Status struct {
	Folder
	Git     bool     `json:"git"`
	Branch  string   `json:"branch"`
	Remote  string   `json:"remote"` // where a push goes, without a login in it
	Files   []Change `json:"files"`
	Commits []string `json:"commits"` // made by manydb and not pushed yet
	Behind  int      `json:"behind"`  // commits on the server since the last fetch
	Stop    string   `json:"stop"`    // why pull and push would stop, and what to do ("" = they can run)
	Summary string   `json:"summary"`
}

type repo struct {
	Status
	prefix   string            // the shared folder in the checkout: "" or "team/"
	remote   string            // "origin"
	merge    string            // "refs/heads/main"
	hashes   map[string]string // what the files held when they were shown
	upstream bool              // the remote branch is known here
	head     string            // "" = no commit yet
	ahead    []string
	foreign  int // commits not pushed that manydb did not make
}

// Look reports the state of a shared folder.
func Look(ctx context.Context, f Folder) Status {
	r, err := look(ctx, f)
	if err != nil {
		r.Stop = err.Error()
	}
	switch {
	case r.Stop != "" && !r.Git:
		r.Summary = r.Stop
	case !r.Git:
		r.Summary = "not a git checkout: files are shared as they are saved"
	default:
		var parts []string
		if r.Stop != "" { // first: a narrow list cuts the end
			parts = append(parts, "stopped: "+r.Stop)
		}
		if n := len(r.Files); n > 0 {
			parts = append(parts, plural(n, "published file")+" to push")
		}
		if n := len(r.Commits); n > 0 {
			parts = append(parts, plural(n, "commit")+" to push")
		}
		if r.Behind > 0 {
			parts = append(parts, plural(r.Behind, "new commit")+" to pull")
		}
		if len(parts) == 0 {
			parts = append(parts, "nothing to push")
		}
		if r.Branch != "" {
			parts = append(parts, "branch "+r.Branch)
		}
		r.Summary = strings.Join(parts, " · ")
	}
	return r.Status
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return strconv.Itoa(n) + " " + what + "s"
}

// look reads the checkout. An error is a reason to stop, with what to do.
func look(ctx context.Context, f Folder) (*repo, error) {
	r := &repo{Status: Status{Folder: f, Files: []Change{}, Commits: []string{}}}
	if st, err := os.Stat(f.Path); err != nil || !st.IsDir() {
		return r, fmt.Errorf("the folder %s does not exist: create or clone it first", f.Path)
	}
	git := func(args ...string) (string, error) { return run(ctx, f.Path, args...) }
	inside, err := git("rev-parse", "--is-inside-work-tree")
	if err != nil {
		if strings.Contains(err.Error(), "not a git repository") {
			return r, nil
		}
		return r, err
	}
	r.Git = true
	if inside != "true" {
		return r, fmt.Errorf("%s is not a checkout: clone it and point shared_dirs at the clone", f.Path)
	}
	if r.prefix, err = git("rev-parse", "--show-prefix"); err != nil {
		return r, err
	}
	for _, x := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD", "rebase-merge", "rebase-apply"} {
		p, err := git("rev-parse", "--git-path", x)
		if err != nil {
			return r, err
		}
		if !filepath.IsAbs(p) {
			p = filepath.Join(f.Path, p)
		}
		if _, err := os.Stat(p); err == nil {
			return r, fmt.Errorf("a merge or rebase is not finished: finish or abort it with git in %s", f.Path)
		}
	}
	if r.Branch, err = git("symbolic-ref", "--short", "-q", "HEAD"); err != nil {
		return r, fmt.Errorf("no branch is checked out: run git -C %s switch BRANCH", quote(f.Path))
	}
	r.head, _ = git("rev-parse", "-q", "--verify", "HEAD")
	if err := r.changes(git); err != nil {
		return r, err
	}
	r.remote, _ = git("config", "--get", "branch."+r.Branch+".remote")
	r.merge, _ = git("config", "--get", "branch."+r.Branch+".merge")
	if r.remote == "" || r.remote == "." || strings.HasPrefix(r.remote, "-") || !strings.HasPrefix(r.merge, "refs/heads/") {
		return r, fmt.Errorf("the branch %s follows no remote branch: run git -C %s push -u origin %s once", r.Branch, quote(f.Path), r.Branch)
	}
	url, _ := git("remote", "get-url", "--push", r.remote)
	r.Remote = strings.TrimSpace(url + " " + strings.TrimPrefix(r.merge, "refs/heads/"))
	_, err = git("rev-parse", "-q", "--verify", "@{upstream}")
	r.upstream = err == nil
	return r, r.compare(git)
}

// changes sorts what git status lists in the shared folder: files manydb published, and anything else, which stops.
func (r *repo) changes(git func(...string) (string, error)) error {
	out, err := git("status", "--porcelain", "-z", "--no-renames", "--untracked-files=all", "--", ".")
	if err != nil {
		return err
	}
	l := readLedger()
	var other []string
	for _, e := range strings.Split(out, "\x00") {
		if len(e) < 4 {
			continue
		}
		xy, rel := e[:2], strings.TrimPrefix(e[3:], r.prefix)
		if strings.Contains(xy, "U") || xy == "AA" || xy == "DD" {
			return fmt.Errorf("%s has a conflict: resolve it with git in %s", rel, r.Path)
		}
		p := filepath.Join(r.Path, filepath.FromSlash(rel))
		if st, err := os.Lstat(p); err == nil && st.Mode().IsRegular() {
			if b, err := os.ReadFile(p); err == nil && l.Files[key(r.Path, rel)] == sum(b) {
				r.Files = append(r.Files, Change{Path: rel, New: xy == "??" || xy[0] == 'A'})
				continue
			}
		}
		if ext := path.Ext(rel); xy == "??" && ext != ".sql" && ext != ".toml" { // a stray .DS_Store is no reason to stop: it is never committed
			continue
		}
		other = append(other, rel) // shortcut: a deleted or renamed shared file is git's to commit; manydb has no "unpublish"
	}
	if len(other) > 0 {
		names := strings.Join(other[:min(len(other), 5)], ", ")
		if len(other) > 5 {
			names += fmt.Sprintf(" and %d more", len(other)-5)
		}
		return fmt.Errorf("the folder has changes manydb did not publish (%s): commit or discard them with git in %s", names, r.Path)
	}
	return nil
}

// compare counts the commits on each side of the branch.
func (r *repo) compare(git func(...string) (string, error)) error {
	r.ahead, r.Commits, r.foreign, r.Behind = nil, []string{}, 0, 0
	if r.head == "" {
		if r.upstream {
			return fmt.Errorf("the branch %s has no commit here but has some on the server: run git -C %s pull", r.Branch, quote(r.Path))
		}
		return nil
	}
	span := "HEAD"
	if r.upstream {
		span = "@{upstream}..HEAD"
		n, err := git("rev-list", "--count", "HEAD..@{upstream}")
		if err != nil {
			return err
		}
		r.Behind, _ = strconv.Atoi(n)
	}
	out, err := git("log", "--format=%H %s", span)
	if err != nil {
		return err
	}
	mine := readLedger().Commits
	for _, line := range strings.Split(out, "\n") {
		hash, subject, _ := strings.Cut(line, " ")
		if hash == "" {
			continue
		}
		r.ahead = append(r.ahead, hash)
		if slices.Contains(mine, hash) {
			r.Commits = append(r.Commits, subject)
		} else {
			r.foreign++
		}
	}
	return nil
}

// fetch updates what is known of the server and compares again.
func (r *repo) fetch(ctx context.Context) error {
	git := func(args ...string) (string, error) { return run(ctx, r.Path, args...) }
	if _, err := git("fetch", "--quiet", "--no-tags", "--no-recurse-submodules", r.remote); err != nil {
		return err
	}
	_, err := git("rev-parse", "-q", "--verify", "@{upstream}")
	r.upstream = err == nil
	return r.compare(git)
}

func (r *repo) diverged() error {
	return fmt.Errorf("there are new commits both here and on the server, and manydb does not merge: run git -C %s pull --rebase, resolve what it reports, then push", quote(r.Path))
}

// ready is look for a pull or push: anything in the way is an error.
func ready(ctx context.Context, f Folder) (*repo, error) {
	r, err := look(ctx, f)
	if err != nil {
		return nil, err
	}
	if !r.Git {
		return nil, fmt.Errorf("%s is not a git checkout: there is nothing to pull or push", f.Path)
	}
	return r, nil
}

// Pull fetches and moves the branch forward to the server's commit. It never merges: when both sides have commits, or
// a file that waits to be pushed changed on the server too, it stops. It returns the files that changed.
func Pull(ctx context.Context, f Folder) ([]string, error) {
	gitMu.Lock()
	defer gitMu.Unlock()
	r, err := ready(ctx, f)
	if err != nil {
		return nil, err
	}
	if err := r.fetch(ctx); err != nil {
		return nil, err
	}
	if r.Behind == 0 {
		return []string{}, nil
	}
	if len(r.ahead) > 0 {
		return nil, r.diverged()
	}
	if _, err := run(ctx, f.Path, "merge", "--ff-only", "--no-autostash", "--quiet", "@{upstream}"); err != nil {
		if strings.Contains(err.Error(), "would be overwritten") {
			return nil, fmt.Errorf("a file that is not pushed yet also changed on the server, and manydb does not merge: put it back with git in %s (git restore FILE, or delete it when it is new), pull, then publish it again.\n%w", f.Path, err)
		}
		return nil, err
	}
	out, err := run(ctx, f.Path, "diff", "--name-only", "--relative", "-z", r.head, "HEAD")
	if err != nil {
		return nil, err
	}
	changed := []string{}
	for _, p := range strings.Split(out, "\x00") {
		if p != "" {
			changed = append(changed, p)
		}
	}
	return changed, nil
}

// Preview is what a push would send.
type Preview struct {
	Status
	Diff    string `json:"diff"`
	Message string `json:"message"` // a suggestion
	Token   string `json:"token"`   // names exactly this content: Push refuses anything else
}

const maxDiff = 64 << 10

// PreviewPush fetches and shows what Push would commit and send. It changes nothing in the folder.
func PreviewPush(ctx context.Context, f Folder) (Preview, error) {
	gitMu.Lock()
	defer gitMu.Unlock()
	r, err := pushable(ctx, f)
	if err != nil {
		return Preview{}, err
	}
	return r.preview(ctx)
}

func pushable(ctx context.Context, f Folder) (*repo, error) {
	r, err := ready(ctx, f)
	if err != nil {
		return nil, err
	}
	if err := r.fetch(ctx); err != nil {
		return nil, err
	}
	switch {
	case r.foreign > 0:
		return nil, fmt.Errorf("the branch %s has %s manydb did not make, and a push would send them too: push them with git in %s first", r.Branch, plural(r.foreign, "commit"), f.Path)
	case r.Behind > 0 && len(r.ahead) > 0:
		return nil, r.diverged()
	case r.Behind > 0:
		return nil, fmt.Errorf("the server has %s: pull first, then push", plural(r.Behind, "newer commit"))
	case len(r.Files) == 0 && len(r.ahead) == 0:
		return nil, fmt.Errorf("nothing to push: publish something into %s first", f.Name)
	}
	return r, nil
}

func (r *repo) paths() []string {
	var out []string
	for _, c := range r.Files {
		out = append(out, c.Path)
	}
	return out
}

func (r *repo) preview(ctx context.Context) (Preview, error) {
	var diff, id strings.Builder
	r.hashes = map[string]string{}
	fmt.Fprintln(&id, r.head, r.remote, r.merge, r.ahead)
	var names []string
	for _, c := range r.Files {
		b, err := os.ReadFile(filepath.Join(r.Path, filepath.FromSlash(c.Path)))
		if err != nil {
			return Preview{}, err
		}
		r.hashes[c.Path] = sum(b)
		fmt.Fprintf(&id, "%q %s\n", c.Path, sum(b))
		names = append(names, strings.TrimSuffix(path.Base(c.Path), path.Ext(c.Path)))
		if c.New {
			fmt.Fprintf(&diff, "new file %s\n", c.Path)
			for _, l := range strings.Split(strings.TrimSuffix(string(b), "\n"), "\n") {
				diff.WriteString("+" + l + "\n")
			}
		} else {
			d, err := run(ctx, r.Path, "diff", "--no-color", "--no-ext-diff", "--no-textconv", "HEAD", "--", c.Path)
			if err != nil {
				return Preview{}, err
			}
			_, d, _ = strings.Cut(d, "\n@@") // the header repeats the name
			fmt.Fprintf(&diff, "changed %s\n@@%s\n", c.Path, d)
		}
	}
	p := Preview{Status: r.Status, Diff: diff.String(), Token: sum([]byte(id.String()))}
	if len(p.Diff) > maxDiff {
		p.Diff = strings.ToValidUTF8(p.Diff[:maxDiff], "") + "\n… (cut: open the files to see the rest)"
	}
	if len(names) > 3 {
		names = append(names[:3], fmt.Sprintf("%d more", len(r.Files)-3))
	}
	if len(names) > 0 {
		p.Message = "Share " + strings.Join(names, ", ")
	}
	return p, nil
}

// Push commits the files the preview with this token showed, and only those, and pushes the branch. It returns a
// sentence about what was sent.
func Push(ctx context.Context, f Folder, message, token string) (string, error) {
	gitMu.Lock()
	defer gitMu.Unlock()
	r, err := pushable(ctx, f)
	if err != nil {
		return "", err
	}
	p, err := r.preview(ctx)
	if err != nil {
		return "", err
	}
	if token == "" || p.Token != token {
		return "", fmt.Errorf("the folder changed since you looked: look at what will be pushed again")
	}
	git := func(args ...string) (string, error) { return run(ctx, f.Path, args...) }
	if files := r.paths(); len(files) > 0 {
		if strings.TrimSpace(message) == "" {
			return "", fmt.Errorf("a commit needs a message")
		}
		if _, err := git(append([]string{"add", "--"}, files...)...); err != nil {
			return "", err
		}
		// --only: what the user staged for a commit of their own stays staged and out of this one
		if _, err := git(append([]string{"commit", "--quiet", "--only", "-m", strings.TrimSpace(message), "--"}, files...)...); err != nil {
			if r.head != "" {
				git(append([]string{"reset", "--quiet", "--"}, files...)...)
			} else {
				git(append([]string{"rm", "--quiet", "--cached", "--"}, files...)...)
			}
			return "", fmt.Errorf("nothing was committed or pushed.\n%w", err)
		}
		head, err := git("rev-parse", "HEAD")
		if err != nil {
			return "", err
		}
		out, err := git("show", "--format=", "--name-only", "-z", "--no-renames", head)
		if err != nil {
			return "", err
		}
		for _, x := range strings.Split(strings.Trim(out, "\x00\n"), "\x00") { // a commit hook can add files of its own
			if !slices.Contains(files, strings.TrimPrefix(x, r.prefix)) {
				return "", fmt.Errorf("a commit hook added %s to the commit, so it was not pushed: check it with git in %s", x, f.Path)
			}
		}
		for _, x := range files { // or rewrite one
			if b, err := os.ReadFile(filepath.Join(f.Path, filepath.FromSlash(x))); err != nil || sum(b) != r.hashes[x] {
				return "", fmt.Errorf("%s changed while it was committed (a commit hook?), so it was not pushed: check it with git in %s", x, f.Path)
			}
		}
		if err := remember(func(l *ledger) { l.Commits = append(l.Commits, head) }); err != nil {
			return "", err
		}
	}
	if _, err := git("push", "--quiet", "--no-follow-tags", r.remote, "HEAD:"+r.merge); err != nil { // no + and no --force: the server refuses what is not on top of its own
		if strings.Contains(err.Error(), "rejected") {
			return "", fmt.Errorf("the server refused the push; the commit is kept here. If someone else pushed meanwhile, run git -C %s pull --rebase, then push.\n%w", quote(f.Path), err)
		}
		return "", fmt.Errorf("the push failed; the commit is kept here and goes with the next push.\n%w", err)
	}
	if n := len(r.Files); n > 0 {
		return fmt.Sprintf("pushed %s to %s", plural(n, "file"), r.Remote), nil
	}
	return fmt.Sprintf("pushed %s to %s", plural(len(r.ahead), "commit"), r.Remote), nil
}

func quote(p string) string {
	if strings.ContainsAny(p, " '\"$`\\") {
		return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'"
	}
	return p
}

var (
	urlLogin = regexp.MustCompile(`(://)[^/@\s]*@`)
	noLogin  = regexp.MustCompile(`(?i)could not read (Username|Password)|terminal prompts disabled|Permission denied \(|Authentication failed|Host key verification failed`)
)

// run runs the user's git in dir with a list of arguments and no terminal: whatever would ask for a login fails
// instead. The error is git's own text, without a login that a remote URL holds.
func run(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", append([]string{"--literal-pathspecs", "--no-pager", "-c", "log.showSignature=false"}, args...)...)
	cmd.Dir = dir
	for _, e := range os.Environ() { // set when manydb was started from a hook: they point git at another repository
		switch k, _, _ := strings.Cut(e, "="); k {
		case "GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_PREFIX", "GIT_COMMON_DIR", "GIT_OBJECT_DIRECTORY", "GIT_NAMESPACE":
		default:
			cmd.Env = append(cmd.Env, e)
		}
	}
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0", "LC_ALL=C", "SSH_ASKPASS_REQUIRE=never")
	if args[0] == "fetch" || args[0] == "push" {
		cmd.Env = append(cmd.Env, "GIT_SSH_COMMAND="+sshCommand(ctx, dir)+" -oBatchMode=yes")
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr, cmd.WaitDelay = &out, &errb, 2*time.Second
	detach(cmd)
	err := proc.Exited(cmd.Run())
	text := strings.TrimRight(out.String(), "\n")
	if slices.Contains(args, "get-url") {
		text = urlLogin.ReplaceAllString(text, "$1")
	}
	if err == nil {
		return text, nil
	}
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return "", errors.New("git is not installed (or not on the PATH)")
	case ctx.Err() == context.DeadlineExceeded:
		return "", fmt.Errorf("git %s timed out", args[0])
	case ctx.Err() != nil:
		return "", ctx.Err()
	}
	msg := strings.TrimSpace(errb.String())
	if msg == "" {
		msg = strings.TrimSpace(out.String())
	}
	if msg == "" {
		msg = err.Error()
	}
	if len(msg) > 2000 {
		msg = strings.ToValidUTF8(msg[:2000], "") + "…"
	}
	msg = "git " + args[0] + ": " + urlLogin.ReplaceAllString(msg, "$1")
	if noLogin.MatchString(msg) {
		msg += "\nmanydb never asks for a git login: sign in once in a terminal (git -C " + quote(dir) + " fetch), with a credential helper or an SSH agent that remembers it."
	}
	return text, errors.New(msg)
}

// sshCommand is the ssh git would run here, so BatchMode can be added to it without losing the user's own.
func sshCommand(ctx context.Context, dir string) string {
	if s := os.Getenv("GIT_SSH_COMMAND"); s != "" {
		return s
	}
	if s, err := run(ctx, dir, "config", "--get", "core.sshCommand"); err == nil && s != "" {
		return s
	}
	return "ssh"
}
