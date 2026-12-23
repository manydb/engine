package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/share"
)

// Query is a saved query ("favorite"): a plain .sql file whose first lines may be
//
//	-- name: Recent orders
//	-- keywords: ro, recent
type Query struct {
	Path     string // relative to the store root, slash separated
	Folder   string
	Name     string
	Keywords []string
	SQL      string
	Shared   bool      // from a [queries] shared_dirs folder: read-only, Path is absolute
	Modified time.Time // shortcut: Created is not tracked (no portable birth time), SortQueries "created" uses Modified too
}

type Queries struct {
	Root   string
	shared []string

	mu    sync.Mutex
	files map[string]queryFile // what List last read, by folder and path: a file is read again only after it changed
	reads int                  // files List has read (tests)
}

// queryFile is a parsed query file with the file state it was read at.
type queryFile struct {
	info fs.FileInfo
	q    Query
}

// forget makes the next List read the file at p again; with "" every file. The writes of this process call it, so
// a change that keeps the size and lands in the same clock tick as the last one is never missed.
func (s *Queries) forget(p string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if p == "" {
		s.files = nil
		return
	}
	for _, root := range append([]string{s.Root}, s.shared...) {
		delete(s.files, root+"\x00"+p)
	}
}

// AddDir lists the .sql files under path beside the main folder, read-only but for Publish ([queries] shared_dirs).
// $VAR / ${VAR} are expanded as in the other path settings; a relative path or "~" is made absolute, since shared
// queries are addressed by absolute path.
func (s *Queries) AddDir(path string) {
	path = os.ExpandEnv(path)
	if path == "~" || strings.HasPrefix(path, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, path[1:])
		}
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	s.shared = append(s.shared, path)
}

// SharedDirs are the shared folders, as absolute paths.
func (s *Queries) SharedDirs() []string {
	if s == nil {
		return nil
	}
	return slices.Clone(s.shared)
}

// sharedAbs reports whether p is an absolute path inside one of the shared folders.
func (s *Queries) sharedAbs(p string) bool {
	for _, d := range s.shared {
		if r, err := filepath.Rel(d, p); err == nil && filepath.IsAbs(p) && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// insideShared reports whether p, with its links followed, is still in a shared folder (or is not there at all).
func (s *Queries) insideShared(p string) bool {
	if _, err := os.Stat(p); err != nil {
		return true // the read reports it
	}
	return slices.ContainsFunc(s.shared, func(d string) bool { return share.Inside(d, p) })
}

// SortQueries orders qs by "name", "created" or "modified" (newest first); folders stay grouped.
func SortQueries(qs []Query, by string) {
	sort.SliceStable(qs, func(i, j int) bool {
		a, b := qs[i], qs[j]
		if a.Folder != b.Folder {
			return a.Folder < b.Folder
		}
		if by == "created" || by == "modified" {
			if !a.Modified.Equal(b.Modified) {
				return a.Modified.After(b.Modified)
			}
		}
		return strings.ToLower(a.Name) < strings.ToLower(b.Name)
	})
}

// SQLText is the text of the .sql file at path, whose bytes are b, without a byte order mark. A file that is not UTF-8 is an error: every other
// letter in it would be replaced, on the screen, in what is run and in what is saved.
func SQLText(path string, b []byte) (string, error) {
	if !utf8.Valid(b) {
		return "", fmt.Errorf("%s is not UTF-8 text: convert it to UTF-8 to open it", filepath.Base(path))
	}
	return strings.TrimPrefix(string(b), db.BOM), nil
}

// ImportSQLFile reads a .sql file as a query: its `-- name:` header, else the file name. Save it to keep it.
func ImportSQLFile(path string) (Query, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return Query{}, err
	}
	text, err := SQLText(path, b)
	if err != nil {
		return Query{}, err
	}
	q := parse(filepath.Base(path), text)
	q.Path = "" // not in a store yet
	return q, nil
}

func header(name string, keywords []string) string {
	s := "-- name: " + name + "\n"
	if len(keywords) > 0 {
		s += "-- keywords: " + strings.Join(keywords, ", ") + "\n"
	}
	return s
}

func parse(path, raw string) Query {
	q := Query{Path: filepath.ToSlash(path), Folder: filepath.ToSlash(filepath.Dir(path))}
	if q.Folder == "." {
		q.Folder = ""
	}
	q.Name = strings.TrimSuffix(filepath.Base(path), ".sql")
	rest := strings.TrimPrefix(raw, db.BOM)
	for {
		line, after, found := strings.Cut(rest, "\n")
		l := strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(strings.ToLower(l), "-- name:"):
			q.Name = strings.TrimSpace(l[len("-- name:"):])
		case strings.HasPrefix(strings.ToLower(l), "-- keywords:"):
			for _, k := range strings.Split(l[len("-- keywords:"):], ",") {
				if k = strings.TrimSpace(k); k != "" {
					q.Keywords = append(q.Keywords, k)
				}
			}
		default:
			q.SQL = rest
			return q
		}
		if !found {
			return q
		}
		rest = after
	}
}

// safe keeps a user-typed name from escaping Root.
func (s *Queries) abs(rel string) (string, error) {
	clean := filepath.Clean(filepath.FromSlash(rel))
	if filepath.IsAbs(clean) || clean == ".." || clean == "." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid query path %q", rel)
	}
	return filepath.Join(s.Root, clean), nil
}

func fileName(name string) string {
	return unsafeName.ReplaceAllString(strings.TrimSpace(name), "_") + ".sql"
}

// ErrExists is what SaveIfAbsent returns when the query's file is already there.
var ErrExists = errors.New("exists")

// Save writes (or overwrites) a query and returns it. folder may be "" or "a/b".
func (s *Queries) Save(folder, name string, keywords []string, sql string) (Query, error) {
	return s.save(folder, name, keywords, sql, true)
}

// SaveIfAbsent is Save that returns ErrExists instead of replacing a file (imports, "save as").
func (s *Queries) SaveIfAbsent(folder, name string, keywords []string, sql string) (Query, error) {
	return s.save(folder, name, keywords, sql, false)
}

// Publish writes a query into the shared folder dir, one of SharedDirs. An existing file is share.ErrExists unless
// overwrite is set.
func (s *Queries) Publish(dir, folder, name string, keywords []string, sql string, overwrite bool) (Query, error) {
	if !slices.Contains(s.shared, dir) {
		return Query{}, fmt.Errorf("%q is not one of the shared folders", dir)
	}
	folder, name, err := splitName(folder, name, keywords)
	if err != nil {
		return Query{}, err
	}
	head := header(name, keywords)
	if q := parse("x.sql", sql); q.SQL != sql { // it starts with a "-- name:" of its own (a notebook's heading): the blank line keeps it in the text
		head += "\n"
	}
	rel := path.Join(strings.Trim(filepath.ToSlash(folder), "/ "), fileName(name))
	defer s.forget(filepath.Join(dir, filepath.FromSlash(rel)))
	if err := share.Write(dir, rel, []byte(head+sql), overwrite); err != nil {
		return Query{}, err
	}
	return s.Read(filepath.ToSlash(filepath.Join(dir, filepath.FromSlash(rel))))
}

// splitName checks a query's name and moves the folders typed in it into folder: "reports/by status" is "by status"
// in the folder reports (below folder, if one is given).
func splitName(folder, name string, keywords []string) (string, string, error) {
	if strings.TrimSpace(name) == "" {
		return "", "", errors.New("a saved query needs a name")
	}
	if strings.ContainsAny(name+strings.Join(keywords, ","), "\r\n") { // a newline would end the "-- name:" comment and leave live SQL
		return "", "", errors.New("a query name and its keywords cannot contain a line break")
	}
	if i := strings.LastIndex(name, "/"); i >= 0 {
		dir, base := name[:i], name[i+1:]
		if strings.HasPrefix(name, "/") || slices.Contains(strings.Split(dir, "/"), "..") {
			return "", "", fmt.Errorf("invalid query folder %q", dir)
		}
		if strings.TrimSpace(base) == "" {
			return "", "", errors.New("a saved query needs a name")
		}
		folder, name = path.Join(folder, dir), base
	}
	return folder, name, nil
}

func (s *Queries) save(folder, name string, keywords []string, sql string, overwrite bool) (Query, error) {
	folder, name, err := splitName(folder, name, keywords)
	if err != nil {
		return Query{}, err
	}
	rel := filepath.Join(filepath.FromSlash(folder), fileName(name))
	p, err := s.abs(rel)
	if err != nil {
		return Query{}, err
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return Query{}, err
	}
	if !overwrite { // create-exclusive, so two tabs saving the same new name cannot both succeed
		unlock, err := config.LockFile(p)
		if err != nil {
			return Query{}, err
		}
		defer unlock()
		if _, err := os.Stat(p); err == nil {
			return Query{}, ErrExists
		}
		f, err := os.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			return Query{}, ErrExists
		}
		if err != nil {
			return Query{}, err
		}
		f.Close()
	} else if b, err := os.ReadFile(p); err == nil { // same file name, different query: refuse instead of clobbering
		if old := parse(rel, string(b)); old.Name != strings.TrimSpace(name) && old.Name != name {
			return Query{}, fmt.Errorf("a different saved query %q already uses the file name %s", old.Name, filepath.Base(p))
		}
	}
	defer s.forget(p)
	if err := config.WriteFileAtomic(p, []byte(header(name, keywords)+sql)); err != nil {
		if !overwrite {
			os.Remove(p) // the empty placeholder
		}
		return Query{}, err
	}
	return parse(rel, header(name, keywords)+sql), nil
}

func (s *Queries) Read(path string) (Query, error) {
	shared := s.sharedAbs(filepath.FromSlash(path))
	p := filepath.FromSlash(path)
	if !shared {
		var err error
		if p, err = s.abs(path); err != nil {
			return Query{}, err
		}
	}
	if shared && !s.insideShared(p) {
		return Query{}, fmt.Errorf("%s is a link out of the shared folder", path)
	}
	if shared && !strings.HasSuffix(p, ".sql") { // a shared directory is the user's own tree: only .sql files leave it
		return Query{}, fmt.Errorf("%s is not a .sql file", path)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return Query{}, err
	}
	q := parse(path, string(b))
	q.Shared = shared
	return q, nil
}

// ErrChanged is what UpdateFrom returns when the query's file no longer holds the text the caller goes on from.
var ErrChanged = errors.New("it was changed somewhere else since it was opened")

// Update rewrites the SQL of an existing query in place, keeping name and keywords.
func (s *Queries) Update(path, sql string) error { return s.update(path, sql, nil) }

// UpdateFrom is Update for a caller that read or wrote was last (editor auto-save): another text in the file is not replaced.
func (s *Queries) UpdateFrom(path, was, sql string) error { return s.update(path, sql, &was) }

func (s *Queries) update(path, sql string, was *string) error {
	p, err := s.abs(path)
	if err != nil {
		if s.sharedAbs(filepath.FromSlash(path)) {
			return errors.New("shared queries are read-only")
		}
		return err
	}
	unlock, err := config.LockFile(p) // read the header and rewrite as one step: the other UI may be saving too
	if err != nil {
		return err
	}
	defer unlock()
	q, err := s.Read(path)
	if err != nil {
		return err
	}
	if was != nil {
		read := func(sql string) string { // as it is read back: a "-- name:" on top becomes part of the header
			return strings.ReplaceAll(parse(path, header(q.Name, q.Keywords)+sql).SQL, "\r\n", "\n") // an editor has only \n
		}
		if now := strings.ReplaceAll(q.SQL, "\r\n", "\n"); now != read(*was) && now != read(sql) {
			return ErrChanged
		}
	}
	defer s.forget(p)
	return config.WriteFileAtomic(p, []byte(header(q.Name, q.Keywords)+sql))
}

func (s *Queries) Delete(path string) error {
	p, err := s.abs(path)
	if err != nil {
		return err
	}
	defer s.forget("")
	return os.RemoveAll(p) // also removes a folder
}

// Rename gives the query at p another name, in folder; its keywords and SQL stay. ErrExists when another query has the
// file of that name.
func (s *Queries) Rename(p, folder, name string) (Query, error) {
	q, err := s.Read(p)
	if err != nil {
		return Query{}, err
	}
	if q.Shared {
		return Query{}, errors.New("shared queries are read-only")
	}
	folder, name, err = splitName(folder, name, nil)
	if err != nil {
		return Query{}, err
	}
	from, err := s.abs(p)
	if err != nil {
		return Query{}, err
	}
	rel := filepath.Join(filepath.FromSlash(folder), fileName(name))
	to, err := s.abs(rel)
	if err != nil {
		return Query{}, err
	}
	if sameFile(from, to) { // its own file: "top: customers" to "top customers", or another case on a disk that ignores it
		unlock, err := config.LockFile(from)
		if err != nil {
			return Query{}, err
		}
		defer unlock()
		if q, err = s.Read(p); err != nil { // the other UI may have saved it meanwhile
			return Query{}, err
		}
		defer s.forget("")
		text := header(name, q.Keywords) + q.SQL
		if err := config.WriteFileAtomic(from, []byte(text)); err != nil {
			return Query{}, err
		}
		if err := os.Rename(from, to); err != nil {
			return Query{}, err
		}
		return parse(rel, text), nil
	}
	nq, err := s.SaveIfAbsent(folder, name, q.Keywords, q.SQL) // shortcut: not atomic, a crash before the delete leaves both files
	if err != nil {
		return Query{}, err
	}
	if err := s.Delete(p); err != nil { // the old file stays: take the new one back, so a retry does not hit ErrExists
		s.Delete(nq.Path)
		return Query{}, err
	}
	return nq, nil
}

// sameFile reports whether a and b are one file under one name but for its case. Two names of one file through a link
// are not: renaming the one onto the other would lose it.
func sameFile(a, b string) bool {
	if a == b {
		return true
	}
	sa, errA := os.Lstat(a)
	sb, errB := os.Lstat(b)
	return errA == nil && errB == nil && strings.EqualFold(a, b) && os.SameFile(sa, sb)
}

// Move puts a query into folder. A query of the same file name there is not replaced: the error is ErrExists.
func (s *Queries) Move(path, folder string) error {
	from, err := s.abs(path)
	if err != nil {
		return err
	}
	to, err := s.abs(filepath.Join(filepath.FromSlash(folder), filepath.Base(path)))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(to), 0o700); err != nil {
		return err
	}
	if to == from {
		return nil
	}
	unlock, err := config.LockFile(to) // as SaveIfAbsent: nobody creates the file between the look and the rename
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := os.Lstat(to); err == nil {
		return fmt.Errorf("a query with the file name %s already %w in that folder", filepath.Base(to), ErrExists)
	}
	defer s.forget("")
	return os.Rename(from, to)
}

func (s *Queries) MkFolder(folder string) error {
	p, err := s.abs(folder)
	if err != nil {
		return err
	}
	return os.MkdirAll(p, 0o700)
}

// List returns every saved query, folders first-class via Folder, sorted by folder then name. A file or folder that
// cannot be read (a dangling link, no permission, just deleted) is left out: it must not hide the others.
// It is called on every key of the SQL editor (completion offers the keywords), so a file is opened only when its
// size, modification time or identity changed since the last List; the folders themselves are walked every time.
func (s *Queries) List() ([]Query, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Query
	seen := make(map[string]queryFile, len(s.files))
	defer func() { s.files = seen }() // files that are gone leave the cache with it
	walk := func(root string, shared bool) error {
		return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				if p != root || errors.Is(err, os.ErrNotExist) {
					return nil
				}
				return err
			}
			if d.IsDir() && d.Name() == ".git" {
				return filepath.SkipDir
			}
			if d.IsDir() || !strings.HasSuffix(p, ".sql") {
				return nil
			}
			if shared && d.Type()&fs.ModeSymlink != 0 && !share.Inside(root, p) { // what a teammate pushed must not show a file of yours
				return nil
			}
			info, ierr := d.Info()
			state := info // what tells a changed file: of the file a link points to, not of the link
			if ierr == nil && !info.Mode().IsRegular() {
				if state, err = os.Stat(p); err != nil {
					state = nil
				}
			}
			key := root + "\x00" + p
			was, ok := s.files[key]
			if !ok || state == nil || was.info.Size() != state.Size() || !was.info.ModTime().Equal(state.ModTime()) || !os.SameFile(was.info, state) {
				b, err := os.ReadFile(p)
				if err != nil {
					return nil
				}
				s.reads++
				rel, _ := filepath.Rel(root, p)
				q := parse(rel, string(b))
				if shared { // read-only: addressed by absolute path, grouped under the folder's own name
					q.Path, q.Shared = filepath.ToSlash(p), true
					q.Folder = strings.Trim(filepath.ToSlash(filepath.Join(filepath.Base(root), filepath.Dir(rel))), "./")
				}
				was = queryFile{info: state, q: q}
			}
			if state != nil {
				seen[key] = was
			}
			q := was.q
			q.Keywords = slices.Clone(q.Keywords) // the caller's own: the kept copy stays as it was read
			if ierr == nil {
				q.Modified = info.ModTime()
			}
			out = append(out, q)
			return nil
		})
	}
	err := walk(s.Root, false)
	for _, d := range s.shared {
		if err == nil {
			err = walk(d, true)
		}
	}
	SortQueries(out, "name")
	return out, err
}

// Keywords maps each bound keyword to its query, for autocomplete expansion.
func Keywords(qs []Query) map[string]Query {
	m := map[string]Query{}
	for _, q := range qs {
		for _, k := range q.Keywords {
			m[k] = q
		}
	}
	return m
}

// Owns reports whether the absolute path p lies in the queries folder or a shared folder.
func (s *Queries) Owns(p string) bool {
	if !filepath.IsAbs(p) {
		return false
	}
	if r, err := filepath.Rel(s.Root, p); err == nil && r != ".." && !strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return true
	}
	return s.sharedAbs(p)
}
