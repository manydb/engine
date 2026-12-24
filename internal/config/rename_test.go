package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRenameInSchedulesKeepsTheRest(t *testing.T) {
	const before = "# mine\n[general]\nconnection = \"lite\" # not a schedule's\n\n[[schedule]] # first\nname = \"a\"\n  connection='lite'   # the file\nquery = '''\nselect 1 -- lite'''\nevery = \"1h\"\r\n\n[[schedule]]\nconnection = \"lite2\"\n\n[[ schedule ]]\n\"connection\" = \"l\\u0069te\"\n"
	p := filepath.Join(t.TempDir(), "config.toml")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func() string { b, _ := os.ReadFile(p); return string(b) }
	write(before)
	if err := RenameInSchedules(p, "lite", `my "big" db`); err != nil {
		t.Fatal(err)
	}
	want := strings.Replace(strings.Replace(before, "'lite'", `"my \"big\" db"`, 1), `"l\u0069te"`, `"my \"big\" db"`, 1)
	if got := read(); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if err := RenameInSchedules(p, "nobody", "x"); err != nil || read() != want {
		t.Errorf("a name no schedule has: %v", err)
	}
	// forms the line edit does not follow: nothing is written, and the message names the file
	for _, s := range []string{
		"schedule = [{name = \"a\", connection = \"lite\"}]\n",
		"[[schedule]]\nconnection = \"other\"\nquery = '''\nconnection = \"lite\"\n'''\n[[schedule]]\nconnection = \"lite\"\n",
	} {
		write(s)
		if err := RenameInSchedules(p, "lite", "big"); err == nil || !strings.Contains(err.Error(), p) || read() != s {
			t.Errorf("%q: %v, now %q", s, err, read())
		}
	}
	if err := RenameInSchedules(filepath.Join(t.TempDir(), "none.toml"), "a", "b"); err != nil {
		t.Errorf("no config file: %v", err)
	}
}

func TestRenameInTokens(t *testing.T) {
	const before = "# mine\n[mcp]\nenabled = true\nconnections = [\"lite\"] # not a token's\n\n[[mcp.token]] # first\nname = \"a\"\nvalue = \"lite\"\nconnections = [\"lite\", 'other'] # \"lite\"\n\n" +
		"[[ mcp.token ]]\r\n  connections = [\r\n    \"big # one]\", # the \"lite\" ]\r\n    'lite',\r\n    \"l\\u0069te2\",\r\n  ]\r\nscope = \"full\"\r\n\n[[mcp.token]]\nconnections = []\n[[schedule]]\nconnection = \"lite\"\n"
	p := filepath.Join(t.TempDir(), "config.toml")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(p, []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	read := func() string { b, _ := os.ReadFile(p); return string(b) }
	write(before)
	if err := RenameInTokens(p, [2]string{"other", "other~1"}, [2]string{"lite", "other"}); err != nil {
		t.Fatal(err)
	}
	want := strings.NewReplacer(`["lite", 'other']`, `["other", "other~1"]`, "    'lite',", `    "other",`).Replace(before)
	if got := read(); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if err := RenameInTokens(p, [2]string{"nobody", "x"}); err != nil || read() != want {
		t.Errorf("a name no token has: %v", err)
	}
	// written in a way the edit does not follow: nothing changes, and the message names the file but not the token
	inline := "[mcp]\ntoken = [{name = \"a\", value = \"s3cret\", connections = [\"lite\"]}]\n"
	write(inline)
	if err := RenameInTokens(p, [2]string{"lite", "big"}); err == nil || !strings.Contains(err.Error(), p) || strings.Contains(err.Error(), "s3cret") || read() != inline {
		t.Errorf("inline: %v, now %q", err, read())
	}
	if err := RenameInTokens(filepath.Join(t.TempDir(), "none.toml"), [2]string{"a", "b"}); err != nil {
		t.Errorf("no config file: %v", err)
	}
}
