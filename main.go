// manydb is a terminal TablePlus: connect to PostgreSQL, MySQL, MariaDB, Redshift, Greenplum, Vertica, SingleStore, CockroachDB, ClickHouse, Cassandra, DynamoDB, Redis and MongoDB,
// browse and edit data, and run queries, with tmux-style prefix key bindings.
package main

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"syscall"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/crashlog"
	"manydb/internal/db"
	"manydb/internal/keymap"
	"manydb/internal/mcp"
	"manydb/internal/plugin"
	"manydb/internal/store"
	"manydb/internal/ui"
	"manydb/internal/web"

	_ "manydb/internal/db/all"
	_ "manydb/internal/db/athena"
	_ "manydb/internal/db/bigquery"
	_ "manydb/internal/db/cassandra"
	_ "manydb/internal/db/clickhouse"
	_ "manydb/internal/db/d1"
	_ "manydb/internal/db/duckdb"
	_ "manydb/internal/db/dynamodb"
	_ "manydb/internal/db/elastic"
	_ "manydb/internal/db/influx"
	_ "manydb/internal/db/libsql"
	_ "manydb/internal/db/mariadb"
	_ "manydb/internal/db/mongo"
	_ "manydb/internal/db/mssql"
	_ "manydb/internal/db/mysql"
	_ "manydb/internal/db/oracle"
	_ "manydb/internal/db/postgres"
	_ "manydb/internal/db/redis"
	_ "manydb/internal/db/snowflake"
	_ "manydb/internal/db/sqlite"
)

// Version is set at release time with -ldflags "-X main.Version=v1.2.3".
var Version = "dev"

//go:embed man/manydb.1
var manPage string

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "manydb:", err)
		var u usageError
		if errors.As(err, &u) {
			os.Exit(2) // as the flag package does for an unknown flag
		}
		os.Exit(1)
	}
}

// usageError is a command line that cannot be meant: nothing was started.
type usageError struct{ error }

func usagef(format string, args ...any) error { return usageError{fmt.Errorf(format, args...)} }

func run() error {
	config.AdoptLegacyEnv() // WEBTUIDB_* from before the rename still count
	cfgPath := flag.String("config", filepath.Join(config.ConfigDir(), "config.toml"), "path to config.toml")
	keys := flag.Bool("keys", false, "print the key bindings (after config overrides) and exit")
	theme := flag.Bool("theme", false, "print the resolved theme as [theme.colors] TOML (paste it into config.toml) and exit")
	frontend := flag.Bool("frontend", false, "serve the web UI instead of starting the terminal UI")
	listen := flag.String("listen", "127.0.0.1:7788", "with --frontend: address to listen on")
	openBrowser := flag.Bool("open", false, "with --frontend: open the browser")
	secure := flag.Bool("secure", false, "with --frontend: require an API token (printed in the URL); off = any local client may use the API")
	token := flag.String("token", "", "with --frontend: API token (implies --secure; default: random)")
	insecure := flag.Bool("insecure-listen", false, "with --frontend: allow a non-loopback --listen address (credentials go over the network)")
	mcpStdio := flag.Bool("mcp", false, "serve the MCP tools over stdio and exit")
	version := flag.Bool("version", false, "print the version and exit")
	sshLog := flag.String("ssh-log", "", "write an SSH tunnel debug log to this file")
	mcpConfig := flag.String("mcp-config", "", "print the MCP server entry for a client (claude-code | codex | cursor | vscode) and exit")
	completion := flag.String("completion", "", "print a shell completion script (bash | zsh | fish) and exit")
	man := flag.Bool("man", false, "print the man page (roff) and exit")
	listConns := flag.Bool("list-connections", false, "print the saved connection names, one per line (used by the completion scripts) and exit")
	changelogF := flag.Bool("changelog", false, "open the release notes in your browser (prints the URL) and exit")
	bugreport := flag.Bool("bugreport", false, "print version, OS, terminal, drivers in use and the config with secrets masked, and exit")
	checkUpd := flag.Bool("check-update", false, "ask GitHub for the latest release and say whether yours is older and exit (manydb also updates itself at start: [general] auto_update)")
	setPass := flag.Bool("set-passcode", false, "read a passcode twice and print the [security] passcode line for config.toml, then exit")
	alertSecret := flag.String("set-alert-secret", "", "read the webhook URL or SMTP password of the [[alert_target]] with this `name`, keep it in the OS keychain and exit")
	themeInst := flag.String("theme-install", "", "install a theme from a git `url`[@ref] into the themes folder and exit")
	themeUpd := flag.Bool("theme-update", false, "git pull every installed theme and exit")
	auditF := flag.Bool("audit", false, "print the audit log ([security] audit), oldest first, and exit")
	auditFilter := flag.String("audit-filter", "", "with -audit: only entries whose connection, statement, user or error contains this `text`")
	auditLast := flag.Int("audit-last", 200, "with -audit: how many of the newest entries to print (0 = all)")
	notebookF := flag.String("notebook", "", "run a SQL `file` as a notebook on -notebook-connection, write the report and exit (statements that change data are not run)")
	notebookConn := flag.String("notebook-connection", "", "with -notebook: the saved connection to run on")
	notebookOut := flag.String("notebook-out", "", "with -notebook: the report `file` (.md for Markdown, anything else HTML; default: the notebook's name with .html)")
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: manydb [flags] [connection-name | URL | file]\n       manydb --frontend [--listen addr] [--open]\n\n  URL: postgresql:// mysql:// mariadb:// sqlite:// duckdb:// sqlserver:// oracle:// snowflake:// bigquery:// redshift:// greenplum:// vertica:// singlestore:// cockroachdb:// clickhouse:// cassandra:// dynamodb:// redis:// mongodb:// libsql:// turso:// d1:// athena:// elasticsearch:// opensearch:// influxdb://\n  file: the path of a SQLite or DuckDB file that exists (a sqlite:// URL also creates one)\n\nflags:\n")
		flag.PrintDefaults()
	}
	flag.Parse()
	mcp.Version = versionString()
	// a value flag counts as given even when its value is empty: `--completion "$shell"` with shell unset must fail, not start the terminal UI
	completionSet, mcpConfigSet, themeInstSet, notebookSet, alertSecretSet := flagGiven(flag.CommandLine, "completion"), flagGiven(flag.CommandLine, "mcp-config"), flagGiven(flag.CommandLine, "theme-install"), flagGiven(flag.CommandLine, "notebook"), flagGiven(flag.CommandLine, "set-alert-secret")
	if err := checkModes(map[string]bool{
		"frontend": *frontend, "mcp": *mcpStdio, "keys": *keys, "theme": *theme, "man": *man,
		"completion": completionSet, "mcp-config": mcpConfigSet, "list-connections": *listConns, "version": *version,
		"changelog": *changelogF, "bugreport": *bugreport, "check-update": *checkUpd, "set-passcode": *setPass, "set-alert-secret": alertSecretSet,
		"theme-install": themeInstSet, "theme-update": *themeUpd, "audit": *auditF, "notebook": notebookSet,
	}, flag.NArg()); err != nil {
		return err
	}
	if err := checkArgs(flag.CommandLine); err != nil {
		return err
	}
	switch { // these never touch the config, so they work even when it is broken
	case *version:
		fmt.Println("manydb", versionString())
		return nil
	case *man:
		fmt.Print(manPage)
		return nil
	case *changelogF:
		changelog(os.Stdout)
		return nil
	case *bugreport:
		bugReport(os.Stdout, versionString(), *cfgPath)
		return nil
	case *checkUpd:
		msg, err := checkUpdate(&http.Client{}, latestAPIURL, versionString())
		if err != nil {
			return err
		}
		fmt.Println(msg)
		return nil
	case *setPass:
		return setPasscode(os.Stdout, *cfgPath)
	case alertSecretSet:
		return setAlertSecret(os.Stdout, os.Stdin, *cfgPath, *alertSecret)
	case themeInstSet:
		return themeInstall(os.Stdout, *themeInst)
	case *themeUpd:
		return themeUpdate(os.Stdout)
	case mcpConfigSet:
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		var extra []string
		if flag.Lookup("config") != nil && configGiven(flag.CommandLine) {
			abs, aerr := filepath.Abs(*cfgPath)
			if aerr != nil {
				return aerr
			}
			extra = []string{"--config", abs}
		}
		snippet, file, err := mcpSnippet(*mcpConfig, exe, extra...)
		if err != nil {
			return usageError{err}
		}
		fmt.Fprintln(os.Stderr, "# put this in", file) // stderr: stdout stays a valid file body
		fmt.Print(snippet)
		return nil
	case completionSet:
		s, err := completionScript(*completion, flag.CommandLine)
		if err != nil {
			return usageError{err}
		}
		fmt.Print(s)
		return nil
	}
	if *sshLog != "" {
		f, err := os.OpenFile(*sshLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return fmt.Errorf("--ssh-log: %w", err)
		}
		defer f.Close()
		db.SSHLog = f
	}
	if !filepath.IsAbs(config.ConfigDir()) || !filepath.IsAbs(config.DataDir()) {
		return fmt.Errorf("cannot find your home directory (HOME is unset); set HOME or XDG_CONFIG_HOME/XDG_DATA_HOME to absolute paths")
	}
	if err := config.MigrateLegacy(); err != nil {
		return err
	}
	cfg, err := config.Load(*cfgPath)
	if err != nil {
		return err
	}
	for _, w := range cfg.Warnings {
		fmt.Fprintln(os.Stderr, "manydb:", w)
	}
	km, pluginConflicts, err := cfg.KeymapChecked(plugin.Bindings()) // the same map as the help screens (plugin shortcuts included)
	if err != nil {
		return fmt.Errorf("%s: %w", *cfgPath, err)
	}
	for _, w := range km.Warnings() { // T-P2-06: a [keys] entry that left another action unbound
		fmt.Fprintln(os.Stderr, "manydb:", w)
	}
	if *theme {
		fmt.Print(ui.ThemeTOML(cfg.Theme))
		return nil
	}
	if *auditF {
		return printAudit(os.Stdout, cfg.Security, *auditFilter, *auditLast)
	}
	if *keys {
		for _, c := range pluginConflicts {
			fmt.Fprintln(os.Stderr, "manydb: plugin shortcut skipped:", c)
		}
		printKeys(cfg.General.Prefix, km)
		return nil
	}
	connPath := config.ConnectionsPath()
	conns, err := config.LoadAllConnections(connPath, cfg.Sources)
	if err != nil {
		return err
	}
	if *listConns {
		for _, c := range conns {
			fmt.Println(c.Name)
		}
		return nil
	}
	if notebookSet {
		return runNotebook(cfg, conns, *notebookF, *notebookConn, *notebookOut)
	}
	data := config.DataDir()
	connNames := make([]string, len(conns))
	for i, c := range conns {
		connNames[i] = c.Name
	}
	(&store.History{Dir: filepath.Join(data, "history")}).MigrateLegacy(connNames)
	for _, c := range conns {
		if c.Unusable != "" {
			fmt.Fprintf(os.Stderr, "manydb: connection %q is unusable: %s\n", c.Name, c.Unusable)
		}
	}
	if *mcpStdio {
		if cfg.General.AutoUpdate { // stdout is the protocol, so the one line goes to the client's log on stderr
			go func() {
				if m := newUpdater().run(); m != "" {
					fmt.Fprintln(os.Stderr, "manydb:", m)
				}
			}()
		}
		srv := mcp.New(cfg, conns)
		srv.Queries = &store.Queries{Root: filepath.Join(data, "queries")}
		srv.Hist = &store.History{Dir: filepath.Join(data, "history")}
		srv.Boards = true
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM) // how clients stop a server
		defer stop()
		return srv.ServeStdio(ctx)
	}
	defer crashlog.Recover(nil) // shortcut: the console log lives in each workspace, so no console lines here; wire store.Console when it is reachable
	state, err := store.LoadState(filepath.Join(data, "state.json"))
	if err != nil {
		return err
	}
	if state.Recovered != "" {
		fmt.Fprintln(os.Stderr, "manydb:", state.Recovered)
	}
	d := &ui.Deps{
		Cfg: cfg, CfgPath: *cfgPath, Keys: km, Conns: conns, ConnPath: connPath, State: state,
		Hist:    &store.History{Dir: filepath.Join(data, "history")},
		Queries: &store.Queries{Root: filepath.Join(data, "queries")},
		Update:  newUpdater().run,
	}
	if *frontend {
		if *token == "" {
			*token = os.Getenv("MANYDB_TOKEN")
		}
		*secure = *secure || *token != ""
		if pw := os.Getenv("MANYDB_PASSWORD"); pw != "" {
			cfg.Web.Password = pw
		}
		if *insecure && !*secure && cfg.Web.Password == "" && os.Getenv("MANYDB_INSECURE") != "1" {
			return fmt.Errorf("--insecure-listen without authentication: pass --secure, or set MANYDB_PASSWORD or MANYDB_TOKEN (or [web] password / --token), or MANYDB_INSECURE=1 to accept an open server")
		}
		return web.Run(web.Options{
			Cfg: cfg, Conns: conns, ConnPath: connPath, CfgPath: *cfgPath, State: state, Hist: d.Hist, Queries: d.Queries,
			Listen: *listen, Secure: *secure, Token: *token, Open: *openBrowser, Insecure: *insecure, Version: versionString(),
			Update: newUpdater().run,
		})
	}
	app := ui.NewApp(d)

	if arg := flag.Arg(0); arg != "" {
		c, err := pick(d, arg)
		if err != nil {
			return err
		}
		app.StartWith(c)
	}
	// WithoutCatchPanics lets a panic in Update/View reach crashlog.Recover above; Kill restores the terminal first.
	// shortcut: a panic inside a tea.Cmd goroutine is not on this stack and still ends the process without a log.
	prog := tea.NewProgram(app, ui.ProgramOptions()...)
	defer func() {
		if r := recover(); r != nil {
			prog.Kill()
			panic(r)
		}
	}()
	// a closed terminal window ends the program like quit does (see End). Not under nohup, which ignores it.
	if !signal.Ignored(syscall.SIGHUP) {
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		go func() { <-hup; prog.Send(tea.QuitMsg{}) }()
	}
	_, err = prog.Run()
	for _, line := range app.End() {
		fmt.Fprintln(os.Stderr, "manydb:", line)
	}
	return err
}

// versionString is Version, or for `go install` builds the module version the toolchain recorded.
func versionString() string {
	if bi, ok := debug.ReadBuildInfo(); ok && Version == "dev" && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		return bi.Main.Version
	}
	return Version
}

// mcpSnippet returns the stdio server entry for an MCP client and the file it belongs in.
func mcpSnippet(client, exe string, extra ...string) (snippet, file string, err error) {
	q := fmt.Sprintf("%q", exe)
	args := append([]string{"--mcp"}, extra...)
	jb, _ := json.Marshal(args)
	ja := string(jb)
	switch client {
	case "claude-code":
		return fmt.Sprintf("{\"mcpServers\":{\"manydb\":{\"command\":%s,\"args\":%s}}}\n", q, ja), ".mcp.json (project) or ~/.claude.json", nil
	case "cursor":
		return fmt.Sprintf("{\"mcpServers\":{\"manydb\":{\"command\":%s,\"args\":%s}}}\n", q, ja), "~/.cursor/mcp.json", nil
	case "vscode":
		return fmt.Sprintf("{\"servers\":{\"manydb\":{\"type\":\"stdio\",\"command\":%s,\"args\":%s}}}\n", q, ja), ".vscode/mcp.json", nil
	case "codex": // Codex reads TOML, not JSON
		return fmt.Sprintf("[mcp_servers.manydb]\ncommand = %s\nargs = %s\n", q, ja), "~/.codex/config.toml", nil
	}
	return "", "", fmt.Errorf("unknown MCP client %q (claude-code | codex | cursor | vscode)", client)
}

// flagChoices, flagFiles and flagConns say what a flag's value completes to; every other value-taking flag completes to nothing.
var (
	flagChoices = map[string]string{"mcp-config": "claude-code codex cursor vscode", "completion": "bash zsh fish"}
	flagFiles   = map[string]bool{"config": true, "ssh-log": true, "notebook": true, "notebook-out": true}
	flagConns   = map[string]bool{"notebook-connection": true}
)

// completionScript completes the flags of fs, and connection names via `manydb -list-connections`.
// shortcut: bash inserts a connection name with a space unquoted, quote it by hand.
func completionScript(shell string, fs *flag.FlagSet) (string, error) {
	var b strings.Builder
	var names []string
	fs.VisitAll(func(f *flag.Flag) { names = append(names, f.Name) })
	isBool := func(f *flag.Flag) bool {
		bf, ok := f.Value.(interface{ IsBoolFlag() bool })
		return ok && bf.IsBoolFlag()
	}
	switch shell {
	case "bash":
		const conns = `while IFS= read -r n; do [[ $n == "$cur"* ]] && COMPREPLY+=("$n"); done < <(manydb -list-connections 2>/dev/null)`
		fmt.Fprintf(&b, "_manydb() {\n  local cur=${COMP_WORDS[COMP_CWORD]} prev=${COMP_WORDS[COMP_CWORD-1]} n\n  case ${prev#-} in\n")
		var plain []string // flags whose value is free text: nothing to offer, and certainly not a connection name
		fs.VisitAll(func(f *flag.Flag) {
			n := f.Name
			switch {
			case flagChoices[n] != "":
				fmt.Fprintf(&b, "    %[1]s|-%[1]s) COMPREPLY=($(compgen -W %q -- \"$cur\")); return;;\n", n, flagChoices[n])
			case flagFiles[n]:
				fmt.Fprintf(&b, "    %[1]s|-%[1]s) COMPREPLY=($(compgen -f -- \"$cur\")); return;;\n", n)
			case flagConns[n]:
				fmt.Fprintf(&b, "    %[1]s|-%[1]s) %[2]s; return;;\n", n, conns)
			case !isBool(f):
				plain = append(plain, n+"|-"+n)
			}
		})
		if len(plain) > 0 {
			fmt.Fprintf(&b, "    %s) return;;\n", strings.Join(plain, "|"))
		}
		var dashed []string
		for _, n := range names {
			dashed = append(dashed, "--"+n)
		}
		fmt.Fprintf(&b, "  esac\n  if [[ $cur == -* ]]; then COMPREPLY=($(compgen -W %q -- \"$cur\"))\n  else %s; fi\n}\ncomplete -F _manydb manydb\n", strings.Join(dashed, " "), conns)
	case "zsh":
		esc := strings.NewReplacer("'", `'\''`, "[", `\[`, "]", `\]`, ":", `\:`)
		b.WriteString("#compdef manydb\n_manydb() {\n  local -a conns\n  _arguments \\\n")
		fs.VisitAll(func(f *flag.Flag) {
			val := ""
			switch {
			case flagChoices[f.Name] != "":
				val = ":value:(" + flagChoices[f.Name] + ")"
			case flagFiles[f.Name]:
				val = ":file:_files"
			case flagConns[f.Name]:
				val = ":connection:->conn"
			case !isBool(f):
				val = ":value:"
			}
			_, usage := flag.UnquoteUsage(f) // without the backquotes that name the value in -help
			fmt.Fprintf(&b, "    '--%s[%s]%s' \\\n", f.Name, esc.Replace(usage), val)
		})
		b.WriteString("    '1:connection:->conn'\n  if [[ $state == conn ]]; then\n    conns=(\"${(@f)$(manydb -list-connections 2>/dev/null)}\")\n    compadd -a conns\n  fi\n}\n")
		// a file in $fpath runs as the body of _manydb and has to complete right away; sourced or evaluated, it only registers the function
		b.WriteString("if [[ $funcstack[1] == _manydb ]]; then _manydb \"$@\"; else compdef _manydb manydb; fi\n")
	case "fish":
		esc := strings.NewReplacer("'", `\'`)
		b.WriteString("complete -c manydb -f\n")
		fs.VisitAll(func(f *flag.Flag) {
			opt := ""
			switch {
			case flagChoices[f.Name] != "":
				opt = fmt.Sprintf(" -x -a '%s'", flagChoices[f.Name])
			case flagFiles[f.Name]:
				opt = " -r -F"
			case flagConns[f.Name]:
				opt = " -x -a '(manydb -list-connections 2>/dev/null)'"
			case !isBool(f):
				opt = " -x"
			}
			_, usage := flag.UnquoteUsage(f)
			fmt.Fprintf(&b, "complete -c manydb -l %s%s -d '%s'\n", f.Name, opt, esc.Replace(usage))
		})
		b.WriteString("complete -c manydb -n __fish_is_first_arg -a '(manydb -list-connections 2>/dev/null)'\n")
	default:
		return "", fmt.Errorf("unknown shell %q (bash | zsh | fish)", shell)
	}
	return b.String(), nil
}

func printKeys(prefix string, km *keymap.Map) { fmt.Print(keymap.Listing(prefix, km)) }

// pick resolves the CLI argument: a saved connection name, or a URL or database file (kept in memory, not saved).
func pick(d *ui.Deps, arg string) (config.Connection, error) {
	for _, c := range d.Conns {
		if c.Name == arg {
			return c, nil
		}
	}
	c, short, err := config.ParseArg(arg)
	if err == nil {
		used := false
		for _, o := range d.Conns { // same name as a saved one: its settings, with every part the URL gave on top
			if o.Name == c.Name || o.Name == short && o.PlaceName() == c.Name {
				return overlayURL(o, c), nil // not written back: the saved entry stays as it is
			}
			used = used || o.Name == short
		}
		// Older versions stored under the short name whatever the port was: with another port than the engine's own nobody can
		// say whose that is (?name= opens it), and a saved connection of that name keeps what is its own.
		if short != "" && !used && (config.FileBased(c.Driver) || c.OnOwnPort()) {
			if err := (store.Kept{State: d.State, Hist: d.Hist, Chats: store.DefaultChats()}).Adopt(short, c.Name); err != nil {
				fmt.Fprintf(os.Stderr, "manydb: warning: what was stored for %s could not be taken over: %v\n", short, err)
			}
		}
		d.Conns, d.Typed = append(d.Conns, c), c.Name
		return c, nil
	}
	if strings.Contains(arg, "://") {
		return c, err
	}
	if fe := (config.FileError{}); errors.As(err, &fe) {
		return c, fmt.Errorf("no saved connection named %q, and %w", arg, err)
	}
	return c, fmt.Errorf("no saved connection named %q (and it is not a URL or the path of a SQLite or DuckDB file)", arg)
}

// configGiven reports whether --config was passed explicitly.
func configGiven(fs *flag.FlagSet) bool { return flagGiven(fs, "config") }

// flagGiven reports whether the flag was on the command line, whatever its value.
func flagGiven(fs *flag.FlagSet, name string) bool {
	given := false
	fs.Visit(func(f *flag.Flag) { given = given || f.Name == name })
	return given
}

// checkModes allows at most one mode flag, and positional arguments only when none is set (the TUI takes a connection or URL).
func checkModes(modes map[string]bool, nargs int) error {
	var set []string
	for name, on := range modes {
		if on {
			set = append(set, "--"+name)
		}
	}
	slices.Sort(set)
	if len(set) > 1 {
		return usagef("%s cannot be combined; use only one of --frontend, --mcp, --keys, --theme, --man, --completion, --mcp-config, --list-connections, --version, --changelog, --bugreport, --check-update, --set-passcode, --set-alert-secret, --theme-install, --theme-update, --audit, --notebook", strings.Join(set, " and "))
	}
	if len(set) == 1 && nargs > 0 {
		return usagef("%s takes no connection or URL argument", set[0])
	}
	return nil
}

// flagNeeds names the mode flag without which a flag would have no effect.
var flagNeeds = map[string]string{
	"listen": "frontend", "open": "frontend", "secure": "frontend", "token": "frontend", "insecure-listen": "frontend",
	"audit-filter": "audit", "audit-last": "audit", "notebook-connection": "notebook", "notebook-out": "notebook",
}

// configUnread are the modes that do not need the file of --config. -bugreport says itself when it cannot read it.
var configUnread = []string{"version", "man", "changelog", "check-update", "bugreport", "set-passcode", "theme-install", "theme-update", "completion"}

// checkArgs refuses what the program would leave out without a word: a flag behind the connection name (the flag package
// stops there), a second name, a flag without its mode, a --config file that is not there.
func checkArgs(fs *flag.FlagSet) error {
	if args := fs.Args(); len(args) > 1 {
		for _, a := range args[1:] {
			if len(a) > 1 && a[0] == '-' {
				return usagef("%s stands behind the connection: flags go before it", strings.SplitN(a, "=", 2)[0])
			}
		}
		return usagef("one connection name or URL at a time, not %d (a name with spaces needs quotes)", len(args)) // a URL may hold a password: not repeated here
	}
	stray := map[string][]string{}
	fs.Visit(func(f *flag.Flag) {
		if mode := flagNeeds[f.Name]; mode != "" && !flagOn(fs, mode) {
			stray[mode] = append(stray[mode], "--"+f.Name)
		}
	})
	for _, mode := range []string{"frontend", "audit", "notebook"} {
		if len(stray[mode]) > 0 {
			return usagef("%s only works together with --%s", strings.Join(stray[mode], ", "), mode)
		}
	}
	if configGiven(fs) && !slices.ContainsFunc(configUnread, func(mode string) bool { return flagOn(fs, mode) }) {
		path := fs.Lookup("config").Value.String()
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			return usagef("--config: there is no file %q", path)
		}
	}
	return nil
}

// flagOn reports whether a flag was given, and not as --name=false.
func flagOn(fs *flag.FlagSet, name string) bool {
	return flagGiven(fs, name) && fs.Lookup(name).Value.String() != "false"
}

// overlayURL returns the saved connection with every component the URL supplied laid over it.
func overlayURL(saved, u config.Connection) config.Connection {
	m := saved
	set := func(dst *string, v string) {
		if v != "" {
			*dst = v
		}
	}
	set(&m.Driver, u.Driver)
	set(&m.Host, u.Host)
	set(&m.User, u.User)
	if u.Password != "" {
		m.Password, m.PasswordCmd = u.Password, ""
	}
	set(&m.Database, u.Database)
	set(&m.SSLMode, u.SSLMode)
	set(&m.Tag, u.Tag)
	set(&m.DriverVersion, u.DriverVersion)
	if u.Port != 0 {
		m.Port = u.Port
	}
	if u.LazyLoad {
		m.LazyLoad = true
	}
	if u.SSH != nil {
		m.SSH = u.SSH
	}
	if u.Open != nil {
		m.Open = u.Open
	}
	if len(u.Options) > 0 {
		m.Options = map[string]string{}
		for k, v := range saved.Options {
			m.Options[k] = v
		}
		for k, v := range u.Options {
			m.Options[k] = v
		}
	}
	return m
}
