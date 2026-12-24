package main

import (
	"encoding/json"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestRunsMain is the program itself for TestCommandLine, which starts it with the arguments in MANYDB_TEST_ARGS.
func TestRunsMain(t *testing.T) {
	args := os.Getenv("MANYDB_TEST_ARGS")
	if args == "" {
		t.Skip("started by TestCommandLine")
	}
	os.Args = []string{"manydb"}
	var more []string
	if err := json.Unmarshal([]byte(args), &more); err != nil {
		t.Fatal(err)
	}
	os.Args = append(os.Args, more...)
	flag.CommandLine = flag.NewFlagSet("manydb", flag.ExitOnError)
	flag.CommandLine.Usage = func() { flag.Usage() } // as the flag package has it
	main()
	os.Exit(0)
}

// What the command line asks for and the program would not do is refused with status 2 (#664), and nothing else is.
func TestCommandLine(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) string {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	quoted, _ := json.Marshal(filepath.Join(dir, "demo.db"))
	write("manydb/connections.toml", "[[connection]]\nname = \"demo\"\ndriver = \"sqlite\"\ndatabase = "+string(quoted)+"\n")
	write("manydb/config.toml", "[general]\nauto_update = false\n")
	cfg, sql := write("other.toml", "[general]\nauto_update = false\nprefix = \"ctrl+a\"\n"), write("report.sql", "select 1")
	missing := filepath.Join(dir, "typo.toml")
	const refused, failed = 2, 1
	for _, c := range []struct {
		args   string // cut at spaces
		status int
		says   string
	}{
		{"demo --frontend --listen 127.0.0.1:0", refused, "--frontend stands behind the connection: flags go before it"},
		{"demo --config=" + cfg, refused, "--config stands behind"},
		{"demo -keys", refused, "-keys stands behind"},
		{"demo nonsense postgres://x", refused, "one connection name or URL at a time, not 3"},
		{"--config " + missing + " --keys", refused, "there is no file"},
		{"--config " + missing + " demo", refused, "there is no file"},
		{"--config " + missing + " --frontend", refused, "there is no file"},
		{"--config " + missing + " --mcp", refused, "there is no file"},
		{"--config " + missing + " --mcp-config cursor", refused, "there is no file"},
		{"--config= --keys", refused, "there is no file"},
		{"--audit-last 5", refused, "--audit-last only works together with --audit"},
		{"--audit-filter x", refused, "--audit-filter only works together with --audit"},
		{"--notebook-out x demo", refused, "--notebook-out only works together with --notebook"},
		{"--notebook-connection demo", refused, "--notebook-connection only works"},
		{"--listen 127.0.0.1:0", refused, "--listen only works together with --frontend"},
		{"--open --secure --version", refused, "--open, --secure only works together with --frontend"},
		{"--keys demo", refused, "--keys takes no connection"},
		{"--keys --version", refused, "cannot be combined"},
		{"--completion tcsh", refused, "unknown shell"},
		{"--mcp-config notepad", refused, "unknown MCP client"},
		{"--nosuch", refused, "flag provided but not defined"},
		{"--audit --audit-last", refused, "flag needs an argument"},

		{"nosuch", failed, "no saved connection"},
		{"-- nosuch", failed, "no saved connection"},
		{"--config " + cfg + " nosuch", failed, "no saved connection"},
		{"--config " + dir + " --keys", failed, ""}, // a folder

		{"--help", 0, "usage: manydb"},
		{"--version", 0, "manydb"},
		{"--config " + missing + " --version", 0, "manydb"},
		{"--man", 0, ".TH MANYDB"},
		{"--keys", 0, "new_query_tab"},
		{"--config " + cfg + " --keys", 0, "ctrl+a"},
		{"-config=" + cfg + " -keys=true", 0, "ctrl+a"},
		{"--theme", 0, "[theme.colors]"},
		{"--list-connections", 0, "demo"},
		{"--completion zsh", 0, "#compdef manydb"},
		{"--config " + cfg + " --mcp-config cursor", 0, "other.toml"},
		{"--audit --audit-filter x --audit-last 5", 0, "audit log is off"},
		{"--notebook " + sql + " --notebook-connection demo --notebook-out " + filepath.Join(dir, "r.md"), 0, ""},
		{"--bugreport --config " + missing, 0, "drivers in use"},
		{"--mcp", 0, ""},
	} {
		args, _ := json.Marshal(strings.Fields(c.args))
		cmd := exec.Command(os.Args[0], "-test.run=^TestRunsMain$")
		cmd.Env = append(os.Environ(), "MANYDB_TEST_ARGS="+string(args), "XDG_CONFIG_HOME="+dir, "XDG_DATA_HOME="+filepath.Join(dir, "data"), "XDG_STATE_HOME="+filepath.Join(dir, "state"), "XDG_CACHE_HOME="+filepath.Join(dir, "cache"))
		out, err := cmd.CombinedOutput()
		status := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			status = exit.ExitCode()
		} else if err != nil {
			t.Fatal(err)
		}
		if status != c.status || !strings.Contains(string(out), c.says) {
			t.Errorf("manydb %s: status %d, want %d with %q:\n%.600s", c.args, status, c.status, c.says, out)
		}
	}
}
