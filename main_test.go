package main

import (
	"encoding/json"
	"flag"
	"manydb/internal/config"
	"manydb/internal/store"
	"manydb/internal/ui"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

func TestMCPSnippet(t *testing.T) {
	for _, c := range []string{"claude-code", "cursor", "vscode"} {
		s, file, err := mcpSnippet(c, `/opt/my dir/manydb`, "--config", "/etc/w.toml")
		var v map[string]map[string]struct {
			Command string
			Args    []string
		}
		if err != nil || file == "" || json.Unmarshal([]byte(s), &v) != nil {
			t.Fatalf("%s: %q %v", c, s, err)
		}
		for _, srv := range v {
			if e := srv["manydb"]; e.Command != "/opt/my dir/manydb" || strings.Join(e.Args, " ") != "--mcp --config /etc/w.toml" {
				t.Fatalf("%s: %+v", c, e)
			}
		}
	}
	if s, _, _ := mcpSnippet("codex", "/x"); !strings.Contains(s, "[mcp_servers.manydb]") || !strings.Contains(s, `command = "/x"`) {
		t.Fatalf("codex: %q", s)
	}
	if _, _, err := mcpSnippet("emacs", "/x"); err == nil {
		t.Fatal("unknown client accepted")
	}
}

func TestCompletionScript(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	fs.Bool("keys", false, "print [keys] and exit")
	fs.String("config", "", "path to config.toml")
	fs.String("mcp-config", "", "client")
	for _, shell := range []string{"bash", "zsh", "fish"} {
		s, err := completionScript(shell, fs)
		if err != nil || !strings.Contains(s, "keys") || !strings.Contains(s, "mcp-config") || !strings.Contains(s, "claude-code") || !strings.Contains(s, "-list-connections") {
			t.Fatalf("%s: %q %v", shell, s, err)
		}
	}
	if _, err := completionScript("tcsh", fs); err == nil {
		t.Fatal("unknown shell accepted")
	}
}

// `source <(manydb -completion zsh)` in .zshrc registers the completion. It used to run it on the spot, which fails outside a completion.
func TestZshCompletionSourced(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("no zsh")
	}
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	fs.Bool("keys", false, "print [keys] and exit")
	s, err := completionScript("zsh", fs)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "manydb.zsh")
	if err := os.WriteFile(file, []byte(s), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(zsh, "-f", "-c", `autoload -Uz compinit; compinit -u -D; source "$1"; print -r -- "[$_comps[manydb]]"`, "zsh", file).CombinedOutput()
	if err != nil || string(out) != "[_manydb]\n" {
		t.Fatalf("%q %v", out, err)
	}
}

// A flag that takes a file completes to files, one that takes a connection to the saved names, and free text to
// nothing (bash used to offer connection names after every flag it did not know, fish refused files for -notebook).
func TestCompletionValues(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	fs.Bool("keys", false, "print [keys] and exit")
	fs.String("notebook", "", "run a SQL `file` as a notebook")
	fs.String("notebook-connection", "", "the saved connection to run on")
	fs.String("listen", "", "address to listen on")
	want := map[string][]string{
		"bash": {`notebook|-notebook) COMPREPLY=($(compgen -f -- "$cur")); return;;`, `notebook-connection|-notebook-connection) while IFS= read -r n;`, `listen|-listen) return;;`},
		"zsh":  {`'--notebook[run a SQL file as a notebook]:file:_files'`, `'--notebook-connection[the saved connection to run on]:connection:->conn'`, `'--listen[address to listen on]:value:'`},
		"fish": {`-l notebook -r -F -d 'run a SQL file as a notebook'`, `-l notebook-connection -x -a '(manydb -list-connections 2>/dev/null)'`, `-l listen -x -d`},
	}
	for shell, lines := range want {
		s, err := completionScript(shell, fs)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range lines {
			if !strings.Contains(s, l) {
				t.Errorf("%s: no %q in\n%s", shell, l, s)
			}
		}
		if strings.Contains(s, "`") {
			t.Errorf("%s: the usage's backquotes are in the script:\n%s", shell, s)
		}
	}
}

func TestVersionAndMan(t *testing.T) {
	if versionString() == "" || !strings.HasPrefix(manPage, ".TH MANYDB") {
		t.Fatalf("version %q, man %.20q", versionString(), manPage)
	}
}

// Every flag that main.go defines has an entry in the man page.
func TestManListsEveryFlag(t *testing.T) {
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	flags := regexp.MustCompile(`flag\.(?:Bool|String|Int|Duration)\("([^"]+)"`).FindAllStringSubmatch(string(src), -1)
	if len(flags) < 20 {
		t.Fatalf("only %d flags found in main.go: does the pattern still match?", len(flags))
	}
	for _, f := range flags {
		entry := `(?m)^\.B \\-` + regexp.QuoteMeta(strings.ReplaceAll(f[1], "-", `\-`)) + `( |$)`
		if !regexp.MustCompile(entry).MatchString(manPage) {
			t.Errorf("man/manydb.1 has no entry for -%s", f[1])
		}
	}
}

// Every section of config.toml is named in the man page.
func TestManListsEverySection(t *testing.T) {
	c := reflect.TypeOf(config.Config{})
	for i := 0; i < c.NumField(); i++ {
		name := c.Field(i).Tag.Get("toml")
		if name == "-" {
			continue
		}
		want := "[" + name + "]"
		if c.Field(i).Type.Kind() == reflect.Slice {
			want = "[" + want + "]"
		}
		if !strings.Contains(manPage, want) {
			t.Errorf("man/manydb.1 does not name %s", want)
		}
	}
}

func TestMCPSnippetDefaultArgs(t *testing.T) {
	if s, _, _ := mcpSnippet("codex", "/x"); !strings.Contains(s, `args = ["--mcp"]`) {
		t.Fatalf("%q", s)
	}
}

// A value flag given with an empty value was taken for "not given": `manydb --completion ""` started the terminal UI.
func TestFlagGivenWithEmptyValue(t *testing.T) {
	fs := flag.NewFlagSet("t", flag.ContinueOnError)
	fs.String("completion", "", "")
	fs.String("notebook", "", "")
	if err := fs.Parse([]string{"--completion", ""}); err != nil {
		t.Fatal(err)
	}
	if !flagGiven(fs, "completion") || flagGiven(fs, "notebook") {
		t.Fatalf("completion given: %v, notebook given: %v", flagGiven(fs, "completion"), flagGiven(fs, "notebook"))
	}
	if err := runNotebook(config.Config{}, nil, "", "x", ""); err == nil || !strings.Contains(err.Error(), "needs the SQL file") {
		t.Fatalf("%v", err)
	}
}

func TestCheckModes(t *testing.T) {
	if err := checkModes(map[string]bool{"mcp": true, "frontend": true}, 0); err == nil || !strings.Contains(err.Error(), "--frontend and --mcp") {
		t.Fatalf("%v", err)
	}
	if err := checkModes(map[string]bool{"keys": true, "frontend": true}, 0); err == nil {
		t.Fatal("keys+frontend accepted")
	}
	if err := checkModes(map[string]bool{"mcp": true}, 1); err == nil {
		t.Fatal("--mcp extra accepted")
	}
	if err := checkModes(map[string]bool{"mcp": false}, 1); err != nil {
		t.Fatal(err)
	}
	if err := checkModes(map[string]bool{"version": true}, 0); err != nil {
		t.Fatal(err)
	}
}

func TestOverlayURL(t *testing.T) {
	saved := config.Connection{Name: "Prod", Driver: "postgres", Host: "prod.db", Port: 5432, User: "app", Password: "pw", Database: "main", Tag: "prod", SafeMode: "strict"}
	u, err := config.ParseURL("postgresql://bob:sec@sandbox.db:6000/sbx?name=Prod")
	if err != nil {
		t.Fatal(err)
	}
	m := overlayURL(saved, u)
	if m.Host != "sandbox.db" || m.Port != 6000 || m.User != "bob" || m.Password != "sec" || m.Database != "sbx" || m.Tag != "prod" || m.SafeMode != "strict" || m.Name != "Prod" {
		t.Fatalf("%+v", m)
	}
	if saved.Host != "prod.db" {
		t.Fatal("saved mutated")
	}
}

// The argument is a saved name first, then a URL or a database file that is there; nothing it says makes a file.
func TestPickFile(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	os.WriteFile("shop.db", []byte("SQLite format 3\x00rest of the header"), 0o600)
	os.WriteFile("notes", []byte("not a database"), 0o600)
	d := &ui.Deps{Conns: []config.Connection{{Name: "prod", Driver: config.Postgres, Host: "h"}}}
	c, err := pick(d, "./shop.db")
	if err != nil || c.Driver != config.SQLite || !filepath.IsAbs(c.Database) || c.Name != "shop.db ("+filepath.Dir(c.Database)+")" || len(d.Conns) != 2 {
		t.Fatalf("%+v, %v", c, err)
	}
	d.Conns = []config.Connection{{Name: "shop.db", Driver: config.Postgres, Host: "h"}}
	if c, err := pick(d, "shop.db"); err != nil || c.Driver != config.Postgres {
		t.Errorf("a saved connection of that name wins: %+v, %v", c, err)
	}
	for arg, want := range map[string]string{
		"nope.db": `no saved connection named "nope.db", and there is no file `,
		"notes":   `no saved connection named "notes", and `,
		"prdo":    `no saved connection named "prdo" (and it is not a URL or the path of`,
		"pg://x":  "unsupported URL scheme",
	} {
		if _, err := pick(d, arg); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", arg, err)
		}
	}
	if _, err := os.Stat("nope.db"); err == nil {
		t.Error("a file was made")
	}
}

// #924: two servers, users or databases that a URL leads to are two connections, each with what is stored for it.
func TestPickURLHasANameOfItsOwn(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	st, _ := store.LoadState(filepath.Join(t.TempDir(), "state.json"))
	hist := &store.History{Dir: t.TempDir()}
	const old = "127.0.0.1/shop"
	st.TouchConnected(old)
	st.SetOpenTabs(old, []store.OpenTab{{Kind: "sql", Text: "DELETE FROM ck"}})
	hist.Append(old, store.HistoryEntry{SQL: "select 1"})
	open := func(arg string, saved ...config.Connection) config.Connection {
		t.Helper()
		c, err := pick(&ui.Deps{State: st, Hist: hist, Conns: saved}, arg)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if c := open("mariadb://root:secret@127.0.0.1:3307/shop"); c.Name != "mariadb://root@127.0.0.1:3307/shop" || len(st.OpenTabs(c.Name)) != 0 {
		t.Errorf("another port: %q has %v", c.Name, st.OpenTabs(c.Name))
	}
	mine := config.Connection{Name: old, Driver: config.MySQL, Host: "127.0.0.1", User: "root", Database: "shop", SafeMode: "alert"}
	if c := open("mysql://root:secret@127.0.0.1:3306/shop", mine); c.Name != old || c.SafeMode != "alert" {
		t.Errorf("the saved connection to that place: %+v", c)
	}
	if c := open("mysql://other@127.0.0.1/shop", mine); c.Name != "mysql://other@127.0.0.1/shop" || c.SafeMode != "" || len(st.OpenTabs(old)) != 1 {
		t.Errorf("a saved connection to another place: %+v", c)
	}
	c := open("mysql://root:secret@127.0.0.1:3306/shop")
	if h, _ := hist.List(c.Name, "", 0); c.Name != "mysql://root@127.0.0.1/shop" || len(st.OpenTabs(c.Name)) != 1 || len(h) != 1 {
		t.Errorf("%q has not what an older version stored: %v, %v", c.Name, st.OpenTabs(c.Name), h)
	}
	if c := open("mysql://root@127.0.0.1:3307/shop?name=127.0.0.1/shop"); c.Name != old {
		t.Errorf("a name in the URL is kept: %q", c.Name)
	}
}
