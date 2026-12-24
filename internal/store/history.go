// Package store persists query history, saved queries and UI state under config.DataDir().
package store

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"manydb/internal/config"
)

type HistoryEntry struct {
	ID       string        `json:"id"`
	Time     time.Time     `json:"time"`
	Database string        `json:"db,omitempty"`
	SQL      string        `json:"sql"`
	Duration time.Duration `json:"dur,omitempty"`
	Source   string        `json:"src"` // "editor" | "gui"
	// Commit is shared by the statements of one commit whose rows were logged; the first of them holds Original.
	Commit string `json:"commit,omitempty"`
	// Unknown: the server did not confirm the commit, so the statement may or may not have been saved.
	Unknown bool `json:"unknown,omitempty"`
	// Partial: the statement is saved, and the rest of its commit failed.
	Partial  bool   `json:"partial,omitempty"`
	Original string `json:"orig,omitempty"` // the rows before a commit when log_original_values is on: commitlog.Record as JSON (a CSV in entries of older versions)
}

// History is one JSONL file per connection, kept to the newest maxEntries (and up to trimSlack more between two trims).
type History struct {
	Dir string
	mu  sync.Mutex

	failing, news bool  // the last write failed; nobody was told yet (see Trouble)
	failure       error // why

	counted map[string]lineCount // by connection: what trimLocked knows of its file
}

// lineCount is how many lines a history file had when it was size bytes long.
type lineCount struct {
	size  int64
	lines int
}

// Trouble says that entries are not being written (a full disk, a folder that is read only), once until a write works
// again; "" otherwise. A statement has run by then, so it does not fail: the UI only has to say that its record is missing.
func (h *History) Trouble() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.news {
		return ""
	}
	h.news = false
	return "not written to the history: " + h.failure.Error()
}

const (
	maxEntries  = 5000
	trimSlack   = maxEntries / 10
	maxSQLBytes = 64 << 10 // longer statements are cut when logged
	maxFileSize = 16 << 20 // the file is trimmed to half of this once it grows past it
	// MaxOriginalBytes bounds the rows logged with one commit. A longer value is dropped, not cut: half a record is no record.
	MaxOriginalBytes = 512 << 10
)

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]+`)

// path names the connection's file: the name itself when it is plain, else percent-encoded so "a b" and "a_b" differ.
func (h *History) path(conn string) string {
	if !unsafeName.MatchString(conn) {
		return filepath.Join(h.Dir, conn+".jsonl")
	}
	var b strings.Builder
	for i := 0; i < len(conn); i++ {
		if c := conn[i]; c != '%' && !unsafeName.MatchString(string(c)) {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return filepath.Join(h.Dir, b.String()+".jsonl")
}

// MigrateLegacy adopts history files written before the percent-encoding ("a b" was stored as "a_b.jsonl"),
// once, at startup. A legacy name that another live connection owns (or that two connections would share)
// is left alone.
func (h *History) MigrateLegacy(connNames []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	owners := map[string]int{} // legacy file name -> number of live connections that map to it
	for _, n := range connNames {
		owners[unsafeName.ReplaceAllString(n, "_")+".jsonl"]++
		owners[filepath.Base(h.path(n))]++ // a plain-named connection owns its own file
	}
	for _, n := range connNames {
		if !unsafeName.MatchString(n) {
			continue
		}
		legacy := unsafeName.ReplaceAllString(n, "_") + ".jsonl"
		if owners[legacy] != 1 {
			continue
		}
		p := h.path(n)
		if _, err := os.Stat(p); err == nil {
			continue
		}
		os.Rename(filepath.Join(h.Dir, legacy), p)
	}
}

// entryID is the one ID scheme for every entry: a hash of the connection and everything that identifies the
// statement, taken before the SQL is cut to maxSQLBytes so long statements sharing a prefix stay distinct.
func entryID(conn string, e HistoryEntry) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{conn, e.Database, e.SQL, e.Original,
		e.Time.UTC().Format(time.RFC3339Nano), e.Duration.String()}, "\x00")))
	return hex.EncodeToString(sum[:12])
}

// clip cuts the logged text to maxSQLBytes.
func clip(e *HistoryEntry) {
	if len(e.SQL) > maxSQLBytes {
		e.SQL = strings.ToValidUTF8(e.SQL[:maxSQLBytes], "") + "\n-- (truncated)"
	}
	if len(e.Original) > MaxOriginalBytes {
		e.Original = ""
	}
}

func (h *History) Append(conn string, e HistoryEntry) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	err := h.append(conn, e)
	h.news = err != nil && (h.news || !h.failing)
	h.failing, h.failure = err != nil, err
	return err
}

func (h *History) append(conn string, e HistoryEntry) error {
	if e.Time.IsZero() {
		e.Time = time.Now()
	}
	e.ID = entryID(conn, e)
	clip(&e)
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(h.Dir, 0o700); err != nil {
		return err
	}
	unlock, err := config.LockFile(h.path(conn)) // trim/clear in another process must not orphan this write
	if err != nil {
		return err
	}
	defer unlock()
	f, err := os.OpenFile(h.path(conn), os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	old := int64(-1)
	if st, err := f.Stat(); err == nil {
		old = st.Size()
	}
	if old > 0 { // a torn last line must not absorb this entry
		var last [1]byte
		if _, err := f.ReadAt(last[:], old-1); err == nil && last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	_, werr := f.Write(line)
	f.Close()
	if werr != nil {
		return werr
	}
	return h.trimLocked(conn, old, 1)
}

// AppendAll writes entries in one lock/open/write and reports how many were new. An entry keeps its ID when
// it has one (an exported history file does), otherwise it gets the same ID Append would give it. Entries
// already present are skipped, matched by ID or by their content (database, SQL, original, time, duration),
// so importing the same file twice, or a file written before IDs were unified, adds nothing. The batch is
// stored oldest first whatever order it came in, so the trim keeps the newest entries; when it is older than
// what the file already holds the file is rewritten in time order. Any batch size works.
func (h *History) AppendAll(conn string, entries []HistoryEntry) (int, error) {
	if len(entries) == 0 {
		return 0, nil
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := os.MkdirAll(h.Dir, 0o700); err != nil {
		return 0, err
	}
	unlock, err := config.LockFile(h.path(conn))
	if err != nil {
		return 0, err
	}
	defer unlock()
	existing, err := h.readAll(conn)
	if err != nil {
		return 0, err
	}
	have := make(map[string]bool, len(existing)*2)
	var newest time.Time
	for _, e := range existing {
		have[e.ID] = true
		have[entryID(conn, e)] = true
		if e.Time.After(newest) {
			newest = e.Time
		}
	}
	now := time.Now()
	var fresh []HistoryEntry
	for _, e := range entries {
		if e.Time.IsZero() {
			e.Time = now
		}
		key := entryID(conn, e)
		if e.ID == "" {
			e.ID = key
		}
		// Stored entries are matched by their clipped text, so also try the key of the clipped form.
		c := e
		clip(&c)
		ckey := entryID(conn, c)
		if have[e.ID] || have[key] || have[ckey] {
			continue
		}
		have[e.ID], have[key] = true, true // ckey stays out: two long statements differing past the clip are distinct
		clip(&e)
		fresh = append(fresh, e)
	}
	if len(fresh) == 0 {
		return 0, nil
	}
	sort.SliceStable(fresh, func(i, j int) bool { return fresh[i].Time.Before(fresh[j].Time) })
	if fresh[0].Time.Before(newest) { // interleaves with what is there: keep the whole file in time order
		all := append(existing, fresh...)
		sort.SliceStable(all, func(i, j int) bool { return all[i].Time.Before(all[j].Time) })
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		for _, e := range all {
			if err := enc.Encode(e); err != nil {
				return 0, err
			}
		}
		if err := config.WriteFileAtomic(h.path(conn), buf.Bytes()); err != nil {
			return 0, err
		}
		return len(fresh), h.trimLocked(conn, -1, 0)
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, e := range fresh {
		if err := enc.Encode(e); err != nil {
			return 0, err
		}
	}
	f, err := os.OpenFile(h.path(conn), os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return 0, err
	}
	out := buf.Bytes()
	if st, err := f.Stat(); err == nil && st.Size() > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], st.Size()-1); err == nil && last[0] != '\n' {
			out = append([]byte{'\n'}, out...)
		}
	}
	_, werr := f.Write(out)
	f.Close()
	if werr != nil {
		return 0, werr
	}
	return len(fresh), h.trimLocked(conn, -1, 0)
}

// trimLocked is called with the file's lock held, after added lines were written behind its first old bytes (-1 = not
// known). It cuts the file back to the newest maxEntries once it holds trimSlack more, or once it passes maxFileSize.
// The lines are counted once and then kept count of, so an append neither reads the file nor writes it again until a
// trim is due; when another process wrote in between, the size is not the one we left and they are counted again.
func (h *History) trimLocked(conn string, old int64, added int) error {
	st, err := os.Stat(h.path(conn))
	if err != nil {
		return nil
	}
	if c, ok := h.counted[conn]; ok && c.size == old && c.lines+added <= maxEntries+trimSlack && st.Size() <= maxFileSize {
		h.count(conn, st.Size(), c.lines+added)
		return nil
	}
	b, err := os.ReadFile(h.path(conn))
	if err != nil {
		return nil
	}
	lines := bytes.Count(b, []byte{'\n'})
	if lines <= maxEntries+trimSlack && len(b) <= maxFileSize {
		h.count(conn, int64(len(b)), lines)
		return nil
	}
	// keep the newest lines as they are: at most maxEntries, and at most half the byte cap
	keep, from := 0, len(b)
	for from > 0 && keep < maxEntries {
		start := bytes.LastIndexByte(b[:from-1], '\n') + 1
		if keep > 0 && len(b)-start > maxFileSize/2 {
			break
		}
		keep, from = keep+1, start
	}
	if from == 0 {
		h.count(conn, int64(len(b)), lines)
		return nil
	}
	if err := config.WriteFileAtomic(h.path(conn), b[from:]); err != nil {
		return err
	}
	h.count(conn, int64(len(b)-from), keep)
	return nil
}

func (h *History) count(conn string, size int64, lines int) {
	if h.counted == nil {
		h.counted = map[string]lineCount{}
	}
	h.counted[conn] = lineCount{size, lines}
}

func (h *History) readAll(conn string) ([]HistoryEntry, error) {
	f, err := os.Open(h.path(conn))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []HistoryEntry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 64<<20)
	for sc.Scan() {
		var e HistoryEntry
		if json.Unmarshal(sc.Bytes(), &e) == nil { // a torn last line must not hide the rest
			out = append(out, e)
		}
	}
	return out, sc.Err()
}

// List returns entries newest first whose SQL contains search (case-insensitive). limit<=0 = all.
func (h *History) List(conn, search string, limit int) ([]HistoryEntry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	all, err := h.readAll(conn)
	if err != nil {
		return nil, err
	}
	search = strings.ToLower(search)
	var out []HistoryEntry
	for i := len(all) - 1; i >= 0; i-- {
		if search == "" || strings.Contains(strings.ToLower(all[i].SQL), search) {
			out = append(out, all[i])
			if limit > 0 && len(out) == limit {
				break
			}
		}
	}
	return out, nil
}

// CommitOf returns the entry that holds the logged rows of the commit that entry id belongs to: itself, or the first
// statement of the same commit. An entry without logged rows comes back as it is.
func (h *History) CommitOf(conn, id string) (HistoryEntry, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	all, err := h.readAll(conn)
	if err != nil {
		return HistoryEntry{}, err
	}
	for _, e := range all {
		if e.ID != id {
			continue
		}
		if e.Original == "" && e.Commit != "" {
			for _, o := range all {
				if o.Commit == e.Commit && o.Original != "" {
					return o, nil
				}
			}
		}
		return e, nil
	}
	return HistoryEntry{}, errors.New("this history entry no longer exists")
}

func (h *History) rewrite(conn string, keep func(HistoryEntry) bool) error {
	all, err := h.readAll(conn)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, e := range all {
		if keep(e) {
			if err := enc.Encode(e); err != nil {
				return err
			}
		}
	}
	return config.WriteFileAtomic(h.path(conn), buf.Bytes())
}

func (h *History) Delete(conn, id string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := os.MkdirAll(h.Dir, 0o700); err != nil {
		return err
	}
	unlock, err := config.LockFile(h.path(conn))
	if err != nil {
		return err
	}
	defer unlock()
	return h.rewrite(conn, func(e HistoryEntry) bool { return e.ID != id })
}

func (h *History) Clear(conn string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := os.MkdirAll(h.Dir, 0o700); err != nil {
		return err
	}
	unlock, err := config.LockFile(h.path(conn))
	if err != nil {
		return err
	}
	defer unlock()
	err = os.Remove(h.path(conn))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
