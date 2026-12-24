package config

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/BurntSushi/toml"
)

// writeConns replaces the file as another process does: this one's snapshot does not learn of it.
func writeConns(t *testing.T, path string, conns ...string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(strings.Join(conns, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestSaveConnectionsKeepsOtherProcessEdits(t *testing.T) {
	const a, b, c = "[[connection]]\nname = \"a\"\ndriver = \"postgres\"\nhost = \"old\"\n", "[[connection]]\nname = \"b\"\ndriver = \"postgres\"\nhost = \"hb\"\n[connection.options]\nx = \"1\"\n", "[[connection]]\nname = \"c\"\ndriver = \"postgres\"\nhost = \"hc\"\n"
	p := filepath.Join(t.TempDir(), "connections.toml")
	writeConns(t, p, a, b, c)
	mine, err := LoadConnections(p)
	if err != nil {
		t.Fatal(err)
	}
	// elsewhere: a gets another host and read_only, c is deleted
	writeConns(t, p, strings.Replace(a, "old", "new", 1)+"read_only = true\n", b)
	mine[0].Color = "#112233"    // a setting of the connection that was edited elsewhere
	mine[1].Options["x"] = "two" // changed in place: the map is shared with the list that was loaded
	for range 2 {                // a second save from the same, by now stale, list changes nothing more
		if err := SaveConnections(p, mine); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(p)
		var f connectionsFile
		if err := toml.Unmarshal(b, &f); err != nil {
			t.Fatal(err)
		}
		got := f.Connection
		if len(got) != 2 || got[0].Host != "new" || !got[0].ReadOnly || got[0].Color != "#112233" || got[1].Options["x"] != "two" {
			t.Fatalf("%+v", got)
		}
	}
	// the same setting changed on both sides: this process's change is the later one
	mine[0].Host = "mine"
	if err := SaveConnections(p, mine); err != nil {
		t.Fatal(err)
	}
	if got, _ := LoadConnections(p); got[0].Host != "mine" || !got[0].ReadOnly {
		t.Fatalf("%+v", got)
	}
}

func TestSaveConnectionsRefusesANameAddedElsewhere(t *testing.T) {
	p := filepath.Join(t.TempDir(), "connections.toml")
	if _, err := LoadConnections(p); err != nil {
		t.Fatal(err)
	}
	const theirs = "[[connection]]\nname = \"a\"\ndriver = \"postgres\"\nhost = \"theirs\"\n"
	writeConns(t, p, theirs)
	if err := SaveConnections(p, []Connection{{Name: "a", Driver: Postgres, Host: "mine"}}); err == nil || !strings.Contains(err.Error(), `"a"`) {
		t.Fatalf("%v", err)
	}
	if b, _ := os.ReadFile(p); string(b) != theirs {
		t.Fatalf("%s", b)
	}
}

func TestSavesKeepLinkedFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links need a privilege on Windows")
	}
	dir, dots := t.TempDir(), t.TempDir()
	link := func(name, body string) string {
		if err := os.WriteFile(filepath.Join(dots, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(dots, name), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		return filepath.Join(dir, name)
	}
	cfg, conns := link("config.toml", ""), link("connections.toml", "")
	if err := ApplyValues(cfg, map[string]string{"general.row_limit": "123"}); err != nil {
		t.Fatal(err)
	}
	if err := SaveConnections(conns, []Connection{{Name: "a", Driver: Postgres, Host: "linked"}}); err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]string{cfg: "123", conns: "linked"} {
		if st, err := os.Lstat(p); err != nil || st.Mode()&os.ModeSymlink == 0 {
			t.Errorf("%s is no longer a link (%v)", p, err)
		}
		if b, _ := os.ReadFile(filepath.Join(dots, filepath.Base(p))); !strings.Contains(string(b), want) {
			t.Errorf("the linked %s was not written: %s", filepath.Base(p), b)
		}
	}
}

func TestSettingsSavedAtTheSameTimeAreBothKept(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	for range 10 {
		os.Remove(p)
		var wg sync.WaitGroup
		errs := make([]error, 3)
		for i, save := range []func() error{
			func() error { return ApplyValues(p, map[string]string{"general.row_limit": "123"}) },
			func() error { return ApplyValues(p, map[string]string{"theme.name": "light"}) },
			func() error { return WriteKeys(p, map[string][]string{"reload": {"f9"}}) },
		} {
			wg.Add(1)
			go func() { defer wg.Done(); errs[i] = save() }()
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			t.Fatal(err)
		}
		b, _ := os.ReadFile(p)
		for _, want := range []string{"123", "light", "f9"} {
			if !strings.Contains(string(b), want) {
				t.Fatalf("%q is missing:\n%s", want, b)
			}
		}
	}
}

func TestSaveConnectionsDoesNotBringBackWhatWasDeletedElsewhere(t *testing.T) {
	const a, b = "[[connection]]\nname = \"a\"\ndriver = \"postgres\"\nhost = \"ha\"\npassword = \"secret\"\n", "[[connection]]\nname = \"b\"\ndriver = \"postgres\"\nhost = \"hb\"\n"
	p := filepath.Join(t.TempDir(), "connections.toml")
	writeConns(t, p, a, b)
	mine, err := LoadConnections(p)
	if err != nil {
		t.Fatal(err)
	}
	writeConns(t, p, b)
	if names, err := StoredNames(p); err != nil || len(names) != 1 || names[0] != "b" || !Gone(p, "a") || Gone(p, "b") || Gone(p, "new") {
		t.Fatalf("names %v %v", names, err)
	}
	mine[0].SafeMode = "alert2" // changed here
	for range 2 {
		if err := SaveConnections(p, mine); err != nil {
			t.Fatal(err)
		}
		if text, _ := os.ReadFile(p); strings.Contains(string(text), "secret") || !strings.Contains(string(text), `"b"`) {
			t.Fatalf("%s", text)
		}
	}
}
