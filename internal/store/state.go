package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

// TableState is remembered per connection/database/table.
type TableState struct {
	ColWidths map[string]int `json:"widths,omitempty"`
	Hidden    []string       `json:"hidden,omitempty"`
	Filters   db.FilterSet   `json:"filters,omitempty"`
	ShowBar   bool           `json:"show_filters,omitempty"`
	Sort      []db.Sort      `json:"sort,omitempty"`
	SortNone  bool           `json:"sort_none,omitempty"` // the user removed the sort: [table] default_sort must not come back
}

type Workspace struct {
	Connection string `json:"connection"`
	Database   string `json:"database"`
}

type stateFile struct {
	Tables   map[string]TableState        `json:"tables,omitempty"`
	Pinned   map[string][]string          `json:"pinned,omitempty"` // conn -> "schema.name"
	Recent   map[string][]string          `json:"recent,omitempty"`
	Last     []Workspace                  `json:"last_session,omitempty"`
	RowLimit map[string]int               `json:"row_limit,omitempty"`      // conn -> editor row limit
	Folds    map[string][]int             `json:"folds,omitempty"`          // editor key (saved query path or conn/tab) -> folded statement indexes
	Tabs     map[string][]OpenTab         `json:"open_tabs,omitempty"`      // conn -> tabs restored on reconnect ([editor] auto_save_tabs)
	Backup   map[string]map[string]string `json:"backup_options,omitempty"` // conn -> last backup dialog options
	Files    []string                     `json:"recent_files,omitempty"`
	Sort     string                       `json:"connection_sort,omitempty"`
	Groups   map[string][]ItemGroup       `json:"groups,omitempty"` // conn -> custom sidebar groups
	// LastConnected is conn -> time of the last successful connect (sort "recent").
	LastConnected map[string]time.Time `json:"last_connected,omitempty"`
	// DiagramColors is conn -> "schema.table" -> colour override in the terminal ER diagram.
	DiagramColors map[string]map[string]string `json:"diagram_colors,omitempty"`
	// PaneSizes are the terminal panes the user dragged to a size: sidebar and detail in columns, console in rows.
	PaneSizes map[string]int `json:"pane_sizes,omitempty"`
	// Renames are the last changes of the name that a connection's things are stored under, oldest first: another program
	// that has the connection open follows them.
	Renames []renamed `json:"renames,omitempty"`
}

// OpenTab is one tab to restore: Kind "sql" (Text is the editor content) or "table" (Name is the object).
type OpenTab struct {
	Kind string `json:"kind"`
	Name string `json:"name,omitempty"`
	Text string `json:"text,omitempty"`
	// SavedAs is the saved query (its path) a "sql" tab edits, so auto-save keeps writing to it after a restore.
	SavedAs string `json:"saved_as,omitempty"`
	// Database is where a "table" tab was open: the next connect may land on another one, with a table of the same name.
	Database string `json:"database,omitempty"`
}

// State is the JSON file with everything the UI remembers between runs.
type State struct {
	Path      string
	Recovered string // set when a corrupt file was moved aside at load
	mu        sync.Mutex
	d         stateFile
	seen      os.FileInfo // the file d was read from or written to
}

func LoadState(path string) (*State, error) {
	s := &State{Path: path}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if len(bytes.TrimSpace(b)) == 0 { // a crash or a full disk left it empty: there is nothing to keep for inspection
		return s, nil
	}
	if s.d, err = parseState(b); err != nil {
		// Keep the unreadable file for inspection and start fresh instead of refusing to launch.
		bad := path + ".corrupt"
		if _, statErr := os.Lstat(bad); statErr == nil { // an earlier one may be the only copy of somebody's tabs
			bad += time.Now().Format("-20060102-150405")
		}
		if renameErr := os.Rename(path, bad); renameErr != nil {
			return nil, fmt.Errorf("%s is not valid JSON (%v) and could not be moved aside: %w", path, err, renameErr)
		}
		s.d = stateFile{}
		s.Recovered = fmt.Sprintf("%s was not valid JSON and was moved to %s", path, bad)
	}
	return s, nil
}

// parseState reads the file. A key of another shape (written by another version) is left out, the others still count.
func parseState(b []byte) (stateFile, error) {
	var d stateFile
	err := json.Unmarshal(b, &d)
	var shape *json.UnmarshalTypeError
	if errors.As(err, &shape) && bytes.HasPrefix(bytes.TrimSpace(b), []byte("{")) {
		err = nil
	}
	return d, err
}

// read locks s for reading and first takes over what another manydb process (terminal or web) wrote since: tabs restored
// from an old copy would be saved over its newer ones.
func (s *State) read() (unlock func()) {
	s.mu.Lock()
	if st, err := os.Stat(s.Path); err == nil && !s.isSeen(st) {
		if b, err := os.ReadFile(s.Path); err == nil {
			if d, err := parseState(b); err == nil {
				s.d = d
			}
			s.seen = st
		}
	}
	return s.mu.Unlock
}

func (s *State) isSeen(st os.FileInfo) bool {
	return s.seen != nil && os.SameFile(s.seen, st) && s.seen.ModTime().Equal(st.ModTime()) && s.seen.Size() == st.Size()
}

// do mutates under the lock and saves atomically.
func (s *State) do(f func(*stateFile)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return err
	}
	unlock, err := config.LockFile(s.Path) // another process (TUI/web) may have written since we loaded
	if err != nil {
		return err
	}
	defer unlock()
	var raw map[string]json.RawMessage // keys this build does not know (written by another version) are kept
	if b, err := os.ReadFile(s.Path); err == nil {
		if cur, err := parseState(b); err == nil {
			s.d = cur
		}
		_ = json.Unmarshal(b, &raw) // also when a known key changed shape in another version: the other keys still survive
	} else if !errors.Is(err, os.ErrNotExist) { // unreadable right now: writing would drop everything this build does not know
		return err
	}
	f(&s.d)
	b, err := json.Marshal(s.d)
	if err != nil {
		return err
	}
	if len(raw) > 0 {
		var mine map[string]json.RawMessage
		if json.Unmarshal(b, &mine) != nil {
			return errors.New("state: cannot merge")
		}
		t := reflect.TypeOf(stateFile{})
		for i := 0; i < t.NumField(); i++ { // drop the keys we own, then lay ours over what is left
			delete(raw, strings.Split(t.Field(i).Tag.Get("json"), ",")[0])
		}
		for k, v := range mine {
			raw[k] = v
		}
		if b, err = json.Marshal(raw); err != nil {
			return err
		}
	}
	var out bytes.Buffer
	if err := json.Indent(&out, b, "", " "); err != nil {
		return err
	}
	if err := config.WriteFileAtomic(s.Path, out.Bytes()); err != nil {
		return err
	}
	s.seen, _ = os.Stat(s.Path)
	return nil
}

func TableKey(conn, database, table string) string { return conn + "\x00" + database + "\x00" + table }

// Table returns a copy: callers edit filters in place, which must not leak into the saved state
// until SetTable is called.
func (s *State) Table(key string) TableState {
	defer s.read()()
	t := s.d.Tables[key]
	t.Hidden = append([]string(nil), t.Hidden...)
	t.Sort = append([]db.Sort(nil), t.Sort...)
	t.Filters.Filters = append([]db.Filter(nil), t.Filters.Filters...)
	if t.ColWidths != nil {
		w := make(map[string]int, len(t.ColWidths))
		for k, v := range t.ColWidths {
			w[k] = v
		}
		t.ColWidths = w
	}
	return t
}

func (s *State) SetTable(key string, t TableState) error {
	return s.do(func(d *stateFile) {
		if d.Tables == nil {
			d.Tables = map[string]TableState{}
		}
		d.Tables[key] = t
	})
}

func (s *State) Pinned(conn string) []string {
	defer s.read()()
	return append([]string(nil), s.d.Pinned[conn]...)
}

// TogglePin pins or unpins an item and reports whether it is now pinned.
func (s *State) TogglePin(conn, item string) (pinned bool, err error) {
	err = s.do(func(d *stateFile) {
		if d.Pinned == nil {
			d.Pinned = map[string][]string{}
		}
		list := d.Pinned[conn]
		for i, it := range list {
			if it == item {
				d.Pinned[conn] = append(list[:i:i], list[i+1:]...)
				return
			}
		}
		d.Pinned[conn] = append(list, item)
		pinned = true
	})
	return
}

func (s *State) Recent(conn string) []string {
	defer s.read()()
	return append([]string(nil), s.d.Recent[conn]...)
}

// Touch moves item to the front of the recent list (max 10).
func (s *State) Touch(conn, item string) error {
	return s.do(func(d *stateFile) {
		if d.Recent == nil {
			d.Recent = map[string][]string{}
		}
		out := []string{item}
		for _, it := range d.Recent[conn] {
			if it != item && len(out) < 10 {
				out = append(out, it)
			}
		}
		d.Recent[conn] = out
	})
}

func (s *State) LastSession() []Workspace {
	defer s.read()()
	return append([]Workspace(nil), s.d.Last...)
}

func (s *State) SetLastSession(w []Workspace) error { return s.do(func(d *stateFile) { d.Last = w }) }

func (s *State) RowLimit(conn string, def int) int {
	defer s.read()()
	if n, ok := s.d.RowLimit[conn]; ok {
		return n
	}
	return def
}

func (s *State) SetRowLimit(conn string, n int) error {
	return s.do(func(d *stateFile) {
		if d.RowLimit == nil {
			d.RowLimit = map[string]int{}
		}
		d.RowLimit[conn] = n
	})
}

// Folds returns the folded statement indexes remembered for an editor key.
func (s *State) Folds(key string) []int {
	defer s.read()()
	return append([]int(nil), s.d.Folds[key]...)
}

// SetFolds remembers which statements are folded; an empty list forgets the key.
func (s *State) SetFolds(key string, folded []int) error {
	return s.do(func(d *stateFile) {
		if len(folded) == 0 {
			delete(d.Folds, key)
			return
		}
		if d.Folds == nil {
			d.Folds = map[string][]int{}
		}
		d.Folds[key] = append([]int(nil), folded...)
	})
}

// OpenTabs returns the tabs saved for a connection.
func (s *State) OpenTabs(conn string) []OpenTab {
	defer s.read()()
	return append([]OpenTab(nil), s.d.Tabs[conn]...)
}

var sensitiveRe = regexp.MustCompile(`(?i)^[\s\pZ\x{feff}]*--[\s\pZ]*sensitive\b`)

// Sensitive reports whether the text of an editor asks not to be kept: its first line is the comment "-- sensitive". The
// web app has the same rule (sensitive in utils/workspaces.ts).
func Sensitive(text string) bool {
	line, _, _ := strings.Cut(text, "\n")
	return sensitiveRe.MatchString(line)
}

// storable leaves out the editors whose text must not be written.
func storable(tabs []OpenTab) []OpenTab {
	return slices.DeleteFunc(slices.Clone(tabs), func(t OpenTab) bool { return t.Kind == "sql" && Sensitive(t.Text) })
}

// SetOpenTabs replaces the tabs to restore for a connection, whoever saved them; an empty list forgets them.
func (s *State) SetOpenTabs(conn string, tabs []OpenTab) error {
	tabs = storable(tabs)
	return s.do(func(d *stateFile) {
		if len(tabs) == 0 {
			delete(d.Tabs, conn)
			return
		}
		if d.Tabs == nil {
			d.Tabs = map[string][]OpenTab{}
		}
		d.Tabs[conn] = tabs
	})
}

// MergeOpenTabs saves mine, the tabs a program has open now, over was, the ones it read or saved last. What another program
// saved meanwhile stays: a tab it added is kept, a tab only it changed keeps its text, and one that both changed is there
// twice. A nil was means the program does not know: a tab that is stored already is not added again.
func (s *State) MergeOpenTabs(conn string, was, mine []OpenTab) error {
	mine = storable(mine)
	if was != nil && slices.Equal(was, mine) { // nothing to say: leave what is there
		return nil
	}
	return s.do(func(d *stateFile) {
		l := storable(mergeTabs(d.Tabs[conn], was, mine)) // an older version may have stored one
		if len(l) == 0 {
			delete(d.Tabs, conn)
			return
		}
		if d.Tabs == nil {
			d.Tabs = map[string][]OpenTab{}
		}
		d.Tabs[conn] = l
	})
}

func mergeTabs(cur, was, mine []OpenTab) []OpenTab {
	take := func(m map[OpenTab][]OpenTab, k OpenTab) (OpenTab, bool) {
		l := m[k]
		if len(l) == 0 {
			return OpenTab{}, false
		}
		m[k] = l[1:]
		return l[0], true
	}
	stored := tabsByKey(cur)
	known := tabsByKey(was)
	if was == nil {
		known = tabsByKey(cur)
	}
	var own []OpenTab
	for _, t := range mine {
		w, old := take(known, t.key())
		if !old { // new, or edited since
			own = append(own, t)
			continue
		}
		if c, ok := take(stored, t.key()); ok { // else another program edited or closed it, and this one did not touch it
			if t == w {
				t = c // with the name the other one gave it
			}
			own = append(own, t)
		}
	}
	known = tabsByKey(was)
	if was == nil {
		known = tabsByKey(mine)
	}
	var out []OpenTab
	at := -1
	for _, c := range cur {
		if _, ok := take(known, c.key()); !ok {
			out = append(out, c) // of another program
		} else if at < 0 {
			at = len(out)
		}
	}
	if at < 0 {
		at = len(out)
	}
	return slices.Insert(out, at, own...)
}

// key is what makes two stored tabs the same one: the text of an editor, the place of a table.
func (t OpenTab) key() OpenTab {
	if t.Kind == "sql" { // the terminal's editor turns every line end into \n
		return OpenTab{Kind: t.Kind, Text: strings.ReplaceAll(strings.ReplaceAll(t.Text, "\r\n", "\n"), "\r", "\n")}
	}
	return OpenTab{Kind: t.Kind, Name: t.Name, Database: t.Database}
}

func tabsByKey(l []OpenTab) map[OpenTab][]OpenTab {
	m := map[OpenTab][]OpenTab{}
	for _, t := range l {
		m[t.key()] = append(m[t.key()], t)
	}
	return m
}

// ItemGroup is a user-made sidebar group; Items are "schema.name".
type ItemGroup struct {
	Name  string   `json:"name"`
	Items []string `json:"items"`
}

// BackupOptions returns the backup/restore dialog options last used on a connection.
func (s *State) BackupOptions(conn string) map[string]string {
	defer s.read()()
	m := map[string]string{}
	for k, v := range s.d.Backup[conn] {
		m[k] = v
	}
	return m
}

// SetBackupOptions merges opts into the remembered ones (both UIs share the map); an empty opts forgets the connection.
func (s *State) SetBackupOptions(conn string, opts map[string]string) error {
	return s.do(func(d *stateFile) {
		if len(opts) == 0 {
			delete(d.Backup, conn)
			return
		}
		if d.Backup == nil {
			d.Backup = map[string]map[string]string{}
		}
		m := map[string]string{}
		for k, v := range d.Backup[conn] {
			m[k] = v
		}
		for k, v := range opts {
			m[k] = v
		}
		d.Backup[conn] = m
	})
}

// RecentFiles lists files opened with open_file, newest first.
func (s *State) RecentFiles() []string {
	defer s.read()()
	return append([]string(nil), s.d.Files...)
}

// AddRecentFile moves path to the front and keeps at most max entries (max<=0 forgets them all).
func (s *State) AddRecentFile(path string, max int) error {
	return s.do(func(d *stateFile) {
		out := []string{path}
		for _, f := range d.Files {
			if f != path {
				out = append(out, f)
			}
		}
		if max < 0 {
			max = 0
		}
		if len(out) > max {
			out = out[:max]
		}
		d.Files = out
	})
}

// ConnectionSort is the connection list order ("name", "tag" or "driver"); "" means the config default.
func (s *State) ConnectionSort() string {
	defer s.read()()
	return s.d.Sort
}

func (s *State) SetConnectionSort(by string) error { return s.do(func(d *stateFile) { d.Sort = by }) }

// Groups returns the custom item groups of a connection.
func (s *State) Groups(conn string) []ItemGroup {
	defer s.read()()
	out := make([]ItemGroup, 0, len(s.d.Groups[conn]))
	for _, g := range s.d.Groups[conn] {
		out = append(out, ItemGroup{g.Name, append([]string(nil), g.Items...)})
	}
	return out
}

// SetGroups replaces a connection's groups; an empty list forgets them.
func (s *State) SetGroups(conn string, groups []ItemGroup) error {
	return s.do(func(d *stateFile) {
		if len(groups) == 0 {
			delete(d.Groups, conn)
			return
		}
		if d.Groups == nil {
			d.Groups = map[string][]ItemGroup{}
		}
		d.Groups[conn] = groups
	})
}

// TouchConnected records now as conn's last successful connect. (Touch is taken by the recent-items list.)
func (s *State) TouchConnected(conn string) error {
	return s.do(func(d *stateFile) {
		if d.LastConnected == nil {
			d.LastConnected = map[string]time.Time{}
		}
		d.LastConnected[conn] = time.Now()
	})
}

// LastConnected returns a copy of the conn -> last connect time map.
func (s *State) LastConnected() map[string]time.Time {
	defer s.read()()
	out := make(map[string]time.Time, len(s.d.LastConnected))
	for k, v := range s.d.LastConnected {
		out[k] = v
	}
	return out
}

// DiagramColors returns a copy of conn's "schema.table" -> colour overrides.
func (s *State) DiagramColors(conn string) map[string]string {
	defer s.read()()
	out := make(map[string]string, len(s.d.DiagramColors[conn]))
	for k, v := range s.d.DiagramColors[conn] {
		out[k] = v
	}
	return out
}

// SetDiagramColors replaces conn's colour overrides; an empty map forgets them.
func (s *State) SetDiagramColors(conn string, colors map[string]string) error {
	return s.do(func(d *stateFile) {
		if len(colors) == 0 {
			delete(d.DiagramColors, conn)
			return
		}
		if d.DiagramColors == nil {
			d.DiagramColors = map[string]map[string]string{}
		}
		d.DiagramColors[conn] = colors
	})
}

// PaneSizes returns the dragged terminal pane sizes (sidebar, detail, console); a missing one has its default size.
func (s *State) PaneSizes() map[string]int {
	defer s.read()()
	out := make(map[string]int, len(s.d.PaneSizes))
	for k, v := range s.d.PaneSizes {
		out[k] = v
	}
	return out
}

// SetPaneSizes replaces the dragged pane sizes; an empty map puts every pane back to its default size.
func (s *State) SetPaneSizes(sizes map[string]int) error {
	return s.do(func(d *stateFile) {
		d.PaneSizes = make(map[string]int, len(sizes))
		for k, v := range sizes {
			d.PaneSizes[k] = v
		}
	})
}
