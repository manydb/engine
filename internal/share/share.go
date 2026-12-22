// Package share publishes saved queries, notebooks and metrics boards into the shared folders ([queries]
// shared_dirs) and exchanges a folder that is a git checkout with its remote. Nothing here runs by itself: every
// call answers a person who asked for it.
//
// What it will not do: write outside the folder, commit a file manydb did not publish, force a push, or resolve a
// conflict. In all of these it stops and says what to do.
package share

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"manydb/internal/config"
)

// The subfolders of a shared folder; queries are anywhere in it.
const (
	BoardsDir    = "boards"
	NotebooksDir = "notebooks"
)

// ErrExists is what Write returns when the file is already there and overwrite is off.
var ErrExists = errors.New("the shared folder already has a file with this name")

// Folder is one shared folder.
type Folder struct {
	Path string `json:"path"`
	Name string `json:"name"`
}

// Folders names the shared folders at paths.
func Folders(paths []string) []Folder {
	out := make([]Folder, 0, len(paths))
	for _, p := range paths {
		out = append(out, Folder{Path: p, Name: filepath.Base(p)})
	}
	return out
}

// Inside reports whether p, with its links followed, is still in dir. A folder that others write to can hold a link
// to a file of yours.
func Inside(dir, p string) bool {
	d, err1 := filepath.EvalSymlinks(dir)
	r, err2 := filepath.EvalSymlinks(p)
	if err1 != nil || err2 != nil {
		return false
	}
	rel, err := filepath.Rel(d, r)
	return err == nil && filepath.IsLocal(rel)
}

// Write puts a published file at rel (slash separated) in the shared folder dir and remembers it as one manydb
// made, which is what Push may commit.
func Write(dir, rel string, data []byte, overwrite bool) error {
	if !filepath.IsLocal(filepath.FromSlash(rel)) || path.Clean(rel) != rel || strings.ContainsAny(rel, "\\\x00\r\n") {
		return fmt.Errorf("invalid path %q in a shared folder", rel)
	}
	parts := strings.Split(rel, "/")
	for _, p := range parts {
		if strings.HasPrefix(p, ".") { // .git above all
			return fmt.Errorf("invalid path %q in a shared folder: a name cannot start with a dot", rel)
		}
	}
	root, err := os.OpenRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("the shared folder %s does not exist: create or clone it first", dir)
	}
	if err != nil {
		return err
	}
	defer root.Close()
	for i := 1; i < len(parts); i++ { // os.Root stops a link that leaves the folder; one into .git must not work either
		sub := filepath.Join(parts[:i]...)
		if st, err := root.Lstat(sub); err == nil && !st.IsDir() {
			return fmt.Errorf("%s in the shared folder is a link or a file, not a folder", sub)
		}
		if err := root.Mkdir(sub, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	name := filepath.FromSlash(rel)
	st, err := root.Lstat(name)
	switch {
	case err == nil && !st.Mode().IsRegular():
		return fmt.Errorf("%s in the shared folder is a link or a folder: it is not replaced", rel)
	case err == nil && !overwrite:
		return ErrExists
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return err
	}
	id := make([]byte, 6)
	rand.Read(id)
	tmp := filepath.Join(filepath.Dir(name), "."+hex.EncodeToString(id)+".tmp")
	if err := root.WriteFile(tmp, data, 0o644); err != nil { // not 0600: the folder is for the team
		root.Remove(tmp)
		return err
	}
	if err := root.Rename(tmp, name); err != nil {
		root.Remove(tmp)
		return err
	}
	return remember(func(l *ledger) { l.Files[key(dir, rel)] = sum(data) })
}

// ledger is what manydb put into shared folders: the files it published (path -> hash of the content) and the commits
// it made that may still wait for a push. It is kept in the data folder, not in the shared one.
type ledger struct {
	Files   map[string]string `json:"files"`
	Commits []string          `json:"commits"`
}

func ledgerPath() string { return filepath.Join(config.DataDir(), "shared.json") }

func readLedger() ledger {
	var l ledger
	if b, err := os.ReadFile(ledgerPath()); err == nil {
		json.Unmarshal(b, &l) // unreadable: nothing counts as published, so nothing is committed
	}
	if l.Files == nil {
		l.Files = map[string]string{}
	}
	return l
}

func remember(edit func(*ledger)) error {
	if err := os.MkdirAll(config.DataDir(), 0o700); err != nil {
		return err
	}
	unlock, err := config.LockFile(ledgerPath())
	if err != nil {
		return err
	}
	defer unlock()
	l := readLedger()
	edit(&l)
	if n := len(l.Commits); n > 200 {
		l.Commits = slices.Clone(l.Commits[n-200:])
	}
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(ledgerPath(), b)
}

func key(dir, rel string) string {
	if d, err := filepath.EvalSymlinks(dir); err == nil {
		dir = d
	}
	return filepath.ToSlash(filepath.Join(dir, filepath.FromSlash(rel)))
}

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
