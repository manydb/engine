package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
)

// keptFiles is a data folder as versions without renames wrote it.
func keptFiles(t *testing.T) (Kept, string) {
	t.Helper()
	dir := t.TempDir()
	for name, text := range map[string]string{
		"state.json": `{
 "tables": {"lite\u0000main\u0000main.t": {"hidden": ["a"]}, "lite2x\u0000main\u0000main.t": {"hidden": ["b"]}},
 "pinned": {"lite": ["main.t"], "other": ["x.y"]},
 "recent": {"lite": ["main.t"]},
 "last_session": [{"connection": "lite", "database": "main"}, {"connection": "other", "database": "d"}],
 "row_limit": {"lite": 50},
 "folds": {"lite/tab1": [0], "lite/tab1.sql": [2], "other/tab1": [3]},
 "open_tabs": {"lite": [{"kind": "sql", "text": "select 'my work'"}]},
 "backup_options": {"lite": {"format": "plain"}},
 "groups": {"lite": [{"name": "g", "items": ["main.t"]}]},
 "last_connected": {"lite": "2026-12-01T10:00:00Z"},
 "diagram_colors": {"lite": {"main.t": "#ff0000"}},
 "of_a_newer_version": 1
}`,
		"history/lite.jsonl":  `{"id":"aa","time":"2026-12-01T10:00:00Z","sql":"select 1","src":"editor"}` + "\n",
		"history/other.jsonl": `{"id":"bb","time":"2026-12-01T10:00:00Z","sql":"select 2","src":"editor"}` + "\n",
		"chats/lite/c1.json":  `{"ID":"c1","Title":"hello","Messages":[]}`,
	} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	st, err := LoadState(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	return Kept{State: st, Hist: &History{Dir: filepath.Join(dir, "history")}, Chats: &Chats{Dir: filepath.Join(dir, "chats")}}, dir
}

// has counts the kinds of things stored under a name (11 in keptFiles).
func (k Kept) has(name string) int {
	n := 0
	for _, there := range []bool{
		len(k.State.Table(TableKey(name, "main", "main.t")).Hidden) > 0, len(k.State.Pinned(name)) > 0, len(k.State.Recent(name)) > 0,
		k.State.RowLimit(name, 0) > 0, len(k.State.Folds(name+"/tab1")) > 0, len(k.State.OpenTabs(name)) > 0, len(k.State.BackupOptions(name)) > 0,
		len(k.State.Groups(name)) > 0, !k.State.LastConnected()[name].IsZero(), len(k.State.DiagramColors(name)) > 0,
	} {
		if there {
			n++
		}
	}
	if l, _ := k.Hist.List(name, "", 0); len(l) > 0 {
		n++
	}
	if l, _ := k.Chats.List(name); len(l) > 0 {
		n++
	}
	return n
}

func conns(names ...string) (out []config.Connection) {
	for _, n := range names {
		out = append(out, config.Connection{Name: n})
	}
	return out
}

func TestRenamedConnectionKeepsWhatItHas(t *testing.T) {
	for _, to := range []string{"lite2", "Lite", "my lite / größe"} {
		k, dir := keptFiles(t)
		if err := k.ListChanged(conns("other", "lite"), conns("other", to)); err != nil {
			t.Fatal(err)
		}
		if n := k.has(to); n != 12 {
			t.Errorf("%q has %d of 12 things", to, n)
		}
		if n := k.State; len(n.OpenTabs("lite")) != 0 || len(n.Table(TableKey("lite", "main", "main.t")).Hidden) != 0 {
			t.Errorf("%q: the old name still has tabs or table layouts", to)
		}
		if l := k.State.LastSession(); l[0].Connection != to || l[1].Connection != "other" {
			t.Errorf("last session %v", l)
		}
		if len(k.State.Folds("lite/tab1.sql")) != 1 { // a saved query's
			t.Error("the folds of a saved query moved")
		}
		if len(k.State.Table(TableKey("lite2x", "main", "main.t")).Hidden) != 1 || len(k.State.Pinned("other")) != 1 {
			t.Error("another connection lost its state")
		}
		if b, _ := os.ReadFile(filepath.Join(dir, "state.json")); !strings.Contains(string(b), "of_a_newer_version") {
			t.Error("a key of another version was dropped")
		}
		// a new connection that takes the old name starts empty
		if to != "Lite" {
			if err := k.ListChanged(conns("other", to), conns("other", to, "lite")); err != nil {
				t.Fatal(err)
			}
			if n := k.has("lite"); n != 0 {
				t.Errorf("a new connection got %d things of the renamed one", n)
			}
		}
		if err := k.Hist.Append(to, HistoryEntry{SQL: "select 3", Time: time.Now()}); err != nil {
			t.Fatal(err)
		}
		if l, _ := k.Hist.List(to, "", 0); len(l) != 2 {
			t.Errorf("history after the rename: %v", l)
		}
	}
}

// What a deleted connection left goes neither to a new one of its name nor into one that is renamed to it, and is not lost.
func TestLeftoversArePutAside(t *testing.T) {
	for name, change := range map[string][2][]config.Connection{
		"new":     {conns("other"), conns("other", "lite")},
		"renamed": {conns("other"), conns("lite")},
	} {
		k, dir := keptFiles(t)
		if err := k.ListChanged(change[0], change[1]); err != nil {
			t.Fatal(err)
		}
		if name == "new" && k.has("lite") != 0 {
			t.Errorf("a new connection got %d things of a deleted one", k.has("lite"))
		}
		if l, _ := k.Hist.List("lite", "", 0); name == "renamed" && (len(l) != 1 || l[0].ID != "bb" || len(k.State.OpenTabs("lite")) != 0) {
			t.Errorf("mixed with a deleted connection's: %v", l)
		}
		if f, _ := filepath.Glob(filepath.Join(dir, "history", "lite%7E*.jsonl")); len(f) != 1 {
			t.Errorf("%s: the deleted connection's history is gone", name)
		}
		if b, _ := os.ReadFile(filepath.Join(dir, "state.json")); !strings.Contains(string(b), "my work") {
			t.Errorf("%s: the deleted connection's tabs are gone", name)
		}
	}
}

// On a disk that ignores case "Lite" and "lite" have one history file: it is neither taken away nor replaced.
func TestNamesThatDifferInCase(t *testing.T) {
	k, dir := keptFiles(t)
	_, err := os.Stat(filepath.Join(dir, "history", "LITE.jsonl"))
	ignoresCase := err == nil
	if err := k.ListChanged(conns("lite"), conns("lite", "LITE")); err != nil {
		t.Fatal(err)
	}
	if k.has("lite") != 12 {
		t.Error("a new connection took what one with another case has")
	}
	err = k.ListChanged(conns("lite", "other"), conns("lite", "Lite"))
	if ignoresCase != (err != nil) {
		t.Errorf("rename onto a file in use: %v", err)
	}
	if l, _ := k.Hist.List("lite", "", 0); len(l) != 1 || l[0].ID != "aa" {
		t.Errorf("history replaced: %v", l)
	}
	from, to := "Lite", "bb"
	if ignoresCase {
		from = "other"
	}
	if l, _ := k.Hist.List(from, "", 0); len(l) != 1 || l[0].ID != to {
		t.Errorf("the renamed connection's history is gone: %v", l)
	}
}

func TestRenamed(t *testing.T) {
	for _, c := range []struct {
		before, after []config.Connection
		from, to      string
	}{
		{conns("a", "b"), conns("a", "c"), "b", "c"},
		{conns("a", "b"), conns("a", "b"), "", ""},
		{conns("a", "b"), conns("b"), "", ""},
		{conns("a", "b"), conns("a", "b", "c"), "", ""},
		{conns("a", "b"), conns("b", "c"), "", ""}, // a went and c came: not in a's place
		{conns("a", "b"), conns("c", "d"), "", ""},
		{nil, conns("a"), "", ""},
	} {
		if from, to := Renamed(c.before, c.after); from != c.from || to != c.to {
			t.Errorf("%v -> %v: %q %q", c.before, c.after, from, to)
		}
	}
}

func TestRenameTakesSchedulesBoardsAndMigrations(t *testing.T) {
	setup := func(t *testing.T) (Kept, func(string) string) {
		dir := t.TempDir()
		for name, text := range map[string]string{
			"config.toml":               "[[schedule]]\nname = \"s\"\nconnection = \"lite\"\n[[schedule]]\nname = \"o\"\nconnection = \"other\"\n",
			"boards/a.toml":             "Name = \"a\"\nconnection = \"lite\" # here\n[[panel]]\nTitle = \"p\"\n",
			"boards/b.toml":             "Name = \"b\"\nconnection = \"other\"\n",
			"migrations/lite/1.up.sql":  "of lite",
			"migrations/a_b/1.up.sql":   "of a_b",
			"migrations/other/1.up.sql": "of other",
		} {
			p := filepath.Join(dir, name)
			os.MkdirAll(filepath.Dir(p), 0o700)
			if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return Kept{Config: filepath.Join(dir, "config.toml"), Data: dir}, func(name string) string { b, _ := os.ReadFile(filepath.Join(dir, name)); return string(b) }
	}
	k, read := setup(t)
	if err := k.ListChanged(conns("lite", "other"), conns("big one", "other")); err != nil {
		t.Fatal(err)
	}
	if s := read("config.toml"); strings.Contains(s, `"lite"`) || !strings.Contains(s, `"big one"`) || !strings.Contains(s, `"other"`) {
		t.Errorf("config.toml: %s", s)
	}
	if s := read("boards/a.toml"); !strings.Contains(s, `connection = "big one" # here`) || !strings.Contains(read("boards/b.toml"), `"other"`) {
		t.Errorf("boards: %s", s)
	}
	if read("migrations/big_one/1.up.sql") != "of lite" || read("migrations/lite/1.up.sql") != "" || read("migrations/other/1.up.sql") != "of other" {
		t.Error("the migration files did not move")
	}

	// a new connection that takes the name of a deleted one starts without its files, which are kept
	k, read = setup(t)
	if err := k.ListChanged(conns("other"), conns("other", "lite")); err != nil {
		t.Fatal(err)
	}
	aside, _ := filepath.Glob(filepath.Join(k.Data, "migrations", "lite~*", "1.up.sql"))
	if read("migrations/lite/1.up.sql") != "" || len(aside) != 1 {
		t.Errorf("aside: %v", aside)
	}

	// a folder two connections share is not taken from the other one
	k, read = setup(t)
	if err := k.ListChanged(conns("a b", "a.b"), conns("big", "a.b")); err == nil || !strings.Contains(err.Error(), "a.b") || read("migrations/a_b/1.up.sql") != "of a_b" {
		t.Errorf("shared folder: %v", err)
	}
	if err := k.ListChanged(conns("a b"), conns("a b", "a.b")); err != nil || read("migrations/a_b/1.up.sql") != "of a_b" {
		t.Errorf("a new connection with the same folder: %v", err)
	}
	if err := k.ListChanged(conns("lite", "a b"), conns("a.b", "a b")); err == nil || read("migrations/lite/1.up.sql") != "of lite" || read("migrations/a_b/1.up.sql") != "of a_b" {
		t.Errorf("onto a folder in use: %v", err)
	}
}

// #603: a token follows its connection, and what it says about a deleted one does not hold for a new one of that name.
func TestTokensFollowTheirConnection(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	k := Kept{Config: p}
	lists := func(before, after []config.Connection) (out []string) {
		t.Helper()
		if err := os.WriteFile(p, []byte("[[mcp.token]]\nname = \"x\"\nscope = \"full\"\nconnections = [\"lite\"]\n[[mcp.token]]\nname = \"y\"\nscope = \"full\"\nconnections = [\"gone\"]\n[[mcp.token]]\nname = \"z\"\nscope = \"full\"\nconnections = []\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := k.ListChanged(before, after); err != nil {
			t.Fatal(err)
		}
		c, err := config.Load(p)
		if err != nil {
			t.Fatal(err)
		}
		for _, tok := range c.MCP.Tokens {
			out = append(out, strings.Join(tok.Connections, ","))
		}
		return out
	}
	if l := lists(conns("lite"), conns("shop")); l[0] != "shop" || l[1] != "gone" || l[2] != "" {
		t.Errorf("renamed: %q", l)
	}
	if l := lists(conns("lite"), conns("gone")); l[0] != "gone" || !strings.HasPrefix(l[1], "gone~") { // onto the name of a deleted one
		t.Errorf("renamed to the name of a deleted one: %q", l)
	}
	if l := lists(conns("lite"), conns("lite", "gone")); l[0] != "lite" || !strings.HasPrefix(l[1], "gone~") || l[2] != "" {
		t.Errorf("a new connection of a deleted one's name: %q", l)
	}
	if l := lists(conns("lite", "gone"), conns("lite")); l[1] != "gone" { // never an empty list: that is every connection
		t.Errorf("deleted: %q", l)
	}
}
