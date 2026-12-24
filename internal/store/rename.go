package store

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"manydb/internal/config"
)

// Kept is what manydb remembers under a connection's name: its state, history and chats, the schedules and MCP tokens of the config file,
// and the metrics boards and migration files of the data folder. A nil store and an empty path are left out.
type Kept struct {
	State  *State
	Hist   *History
	Chats  *Chats
	Config string // config.toml
	Data   string // the data folder
}

// ListChanged is called after the list of connections before was saved as after. What a renamed connection had goes
// with it, and a connection that is new in the list starts empty: what a deleted one of its name left is put aside.
func (k Kept) ListChanged(before, after []config.Connection) error {
	from, to, added := namesChanged(before, after)
	var errs []error
	if to != "" {
		if err := errors.Join(k.rename(from, to), k.renameFiles(from, to, after)); err != nil {
			errs = append(errs, fmt.Errorf("%s was renamed to %s, but not everything it had came along: %w", from, to, err))
		}
	}
	for _, n := range added {
		if err := errors.Join(k.putAside(n), k.migrationsAside(n, after), k.renameInTokens([2]string{n, Aside(n)})); err != nil {
			errs = append(errs, fmt.Errorf("%s was saved, but it has what an earlier connection of that name left: %w", n, err))
		}
	}
	return errors.Join(errs...)
}

// Renamed is the old and the new name when after is before with one connection renamed in its place, else "" and "".
func Renamed(before, after []config.Connection) (from, to string) {
	from, to, _ = namesChanged(before, after)
	return from, to
}

func namesChanged(before, after []config.Connection) (from, to string, added []string) {
	has := func(l []config.Connection, name string) bool {
		return slices.ContainsFunc(l, func(c config.Connection) bool { return c.Name == name })
	}
	at := 0
	for i, c := range after {
		if !has(before, c.Name) {
			at, added = i, append(added, c.Name)
		}
	}
	if len(added) == 1 && len(before) == len(after) && !has(after, before[at].Name) {
		return before[at].Name, added[0], nil
	}
	return "", "", added
}

// Adopt gives a connection that is opened for the first time as to what is stored under from, its name in an older version.
func (k Kept) Adopt(from, to string) error {
	if k.State == nil {
		return nil
	}
	used := k.State.LastConnected()
	if _, ok := used[to]; ok || from == to {
		return nil
	}
	if _, ok := used[from]; !ok {
		return nil
	}
	return k.rename(from, to)
}

// Aside is a name no connection has, for what belongs to a deleted connection called name.
func Aside(name string) string { return name + time.Now().Format("~20060102-150405.000") }

// renameInTokens makes the MCP tokens that are limited to a connection follow it. One that was limited to a deleted
// connection may not use a new one of its name: nobody allowed that.
func (k Kept) renameInTokens(names ...[2]string) error {
	if k.Config == "" {
		return nil
	}
	return config.RenameInTokens(k.Config, names...)
}

// putAside keeps what is stored under name under a name no connection has.
func (k Kept) putAside(name string) error {
	aside := Aside(name)
	var errs []error
	if k.State != nil {
		errs = append(errs, k.State.rename(name, aside))
	}
	// On a disk that ignores case the file may be the one of a connection whose name differs only in case.
	if k.Hist != nil && exactly(k.Hist.path(name)) {
		errs = append(errs, k.Hist.rename(name, aside))
	}
	if k.Chats != nil && exactly(k.Chats.dir(name)) {
		errs = append(errs, k.Chats.rename(name, aside))
	}
	return errors.Join(errs...)
}

func (k Kept) rename(from, to string) error {
	if err := k.putAside(to); err != nil { // of a deleted connection: not to be mixed with this one's
		return err
	}
	var errs []error
	if k.State != nil {
		errs = append(errs, k.State.rename(from, to))
	}
	if k.Hist != nil {
		errs = append(errs, k.Hist.rename(from, to))
	}
	if k.Chats != nil {
		errs = append(errs, k.Chats.rename(from, to))
	}
	return errors.Join(errs...)
}

// renameFiles changes the name in the schedules, the MCP tokens and in the user's own boards, and moves the migration files.
func (k Kept) renameFiles(from, to string, after []config.Connection) error {
	var errs []error
	if k.Config != "" {
		errs = append(errs, config.RenameInSchedules(k.Config, from, to), k.renameInTokens([2]string{to, Aside(to)}, [2]string{from, to}))
	}
	if k.Data == "" {
		return errors.Join(errs...)
	}
	boards, _ := filepath.Glob(filepath.Join(k.Data, "boards", "*.toml"))
	for _, p := range boards {
		if err := config.RenameInBoard(p, from, to); err != nil {
			errs = append(errs, err)
		}
	}
	a, b := k.migrations(from), k.migrations(to)
	if _, err := os.Stat(a); a == b || err != nil {
		return errors.Join(errs...)
	}
	for _, c := range after { // two names can share a folder: a.b and a_b
		if d := k.migrations(c.Name); c.Name != to && (d == a || d == b) {
			return errors.Join(append(errs, fmt.Errorf("the migration files stay in %s: the connection %s uses %s too", a, c.Name, d))...)
		}
	}
	return errors.Join(append(errs, k.migrationsAside(to, after), moveFile(a, b))...)
}

// migrations is the folder of a connection's migration files when [general] migrations_dir does not name one for all.
func (k Kept) migrations(name string) string {
	return filepath.Join(k.Data, "migrations", filepath.Base(config.MigrationsDirFor("", name)))
}

// migrationsAside puts the migration files that a deleted connection called name left out of the way of a new one.
func (k Kept) migrationsAside(name string, after []config.Connection) error {
	if k.Data == "" {
		return nil
	}
	p := k.migrations(name)
	if !exactly(p) || slices.ContainsFunc(after, func(c config.Connection) bool { return c.Name != name && k.migrations(c.Name) == p }) {
		return nil
	}
	return moveFile(p, p+time.Now().Format("~20060102-150405.000"))
}

// exactly reports whether p is there under exactly this name, also on a disk that ignores case.
func exactly(p string) bool {
	es, _ := os.ReadDir(filepath.Dir(p))
	return slices.ContainsFunc(es, func(e os.DirEntry) bool { return e.Name() == filepath.Base(p) })
}

// moveFile renames a to b; no a is fine. It never replaces another b.
func moveFile(a, b string) error {
	sa, err := os.Stat(a)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if sb, err := os.Stat(b); err == nil && !os.SameFile(sa, sb) { // the same: only the case changes
		return fmt.Errorf("%s is already there", b)
	}
	return os.Rename(a, b)
}

func (h *History) rename(from, to string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	a, b := h.path(from), h.path(to)
	if _, err := os.Stat(a); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	locks := []string{a, b}
	slices.Sort(locks) // two processes that rename the other way round must not wait for each other
	if strings.EqualFold(a, b) {
		locks = locks[:1] // may be one file: a second lock on it would wait for the first
	}
	for _, p := range locks {
		unlock, err := config.LockFile(p)
		if err != nil {
			return err
		}
		defer unlock()
	}
	return moveFile(a, b)
}

func (c *Chats) rename(from, to string) error {
	for _, n := range []string{from, to} {
		if _, err := c.file(n, "x"); err != nil { // a name that cannot have chats
			return nil
		}
	}
	return moveFile(c.dir(from), c.dir(to))
}

// renamed is one entry of stateFile.Renames. A deleted connection whose name was taken by a new one is in it too, with the
// name its things were put aside under.
type renamed struct {
	N        int64 // counts up over all entries
	From, To string
}

// keptRenames is how many renames are remembered.
const keptRenames = 200

// NameNow is what the connection is called now that was called name when the renames up to seen were known, and how many
// are known now. The name alone does not say it: a new connection may have taken it.
func (s *State) NameNow(name string, seen int64) (now string, known int64) {
	if s == nil {
		return name, seen
	}
	defer s.read()()
	known = seen
	for _, r := range s.d.Renames {
		if r.N <= seen {
			continue
		}
		if r.From == name {
			name = r.To
		}
		known = r.N
	}
	return name, known
}

// rename moves everything stored under the connection from to the name to, in one write.
func (s *State) rename(from, to string) error {
	return s.do(func(d *stateFile) {
		n := int64(1)
		if l := len(d.Renames); l > 0 {
			n = d.Renames[l-1].N + 1
		}
		d.Renames = append(d.Renames, renamed{N: n, From: from, To: to})
		d.Renames = d.Renames[max(0, len(d.Renames)-keptRenames):]
		moveKey(d.Pinned, from, to)
		moveKey(d.Recent, from, to)
		moveKey(d.RowLimit, from, to)
		moveKey(d.Tabs, from, to)
		moveKey(d.Backup, from, to)
		moveKey(d.Groups, from, to)
		moveKey(d.LastConnected, from, to)
		moveKey(d.DiagramColors, from, to)
		for k := range maps.Clone(d.Tables) {
			if rest, ok := strings.CutPrefix(k, from+"\x00"); ok {
				moveKey(d.Tables, k, to+"\x00"+rest)
			}
		}
		for k := range maps.Clone(d.Folds) {
			// the key of a tab ("conn/tab3"), not the path of a saved query
			if n, ok := strings.CutPrefix(k, from+"/tab"); ok && n != "" && strings.Trim(n, "0123456789") == "" {
				moveKey(d.Folds, k, to+"/tab"+n)
			}
		}
		for i := range d.Last {
			if d.Last[i].Connection == from {
				d.Last[i].Connection = to
			}
		}
	})
}

func moveKey[V any](m map[string]V, from, to string) {
	if v, ok := m[from]; ok {
		delete(m, from)
		m[to] = v
	}
}
