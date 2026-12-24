package backup

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"manydb/internal/config"
)

// fakeTools puts stub executables on PATH so Plan finds them.
func fakeTools(t *testing.T, names ...string) {
	dir := t.TempDir()
	for _, n := range names {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func TestPlan(t *testing.T) {
	fakeTools(t, "pg_dump", "pg_restore", "psql", "mysqldump", "mysql", "mongodump", "mongorestore", "redis-cli", "clickhouse-client")
	conn := func(d string) config.Connection {
		return config.Connection{Driver: d, Host: "h", Port: 1, User: "u", Password: "s3cr&t", Database: "d"}
	}
	cases := []struct {
		name    string
		o       Options
		restore bool
		want    string // argv after the executable path
	}{
		{"pg plain", Options{Conn: conn("postgres"), File: "f.sql", SchemaOnly: true}, false, "-h h -p 1 -U u -s -F p -f f.sql.part"},
		{"pg custom gz", Options{Conn: conn("postgres"), File: "f", Format: "custom", Gzip: true}, false, "-h h -p 1 -U u -F c -f f.part"},
		{"pg restore custom", Options{Conn: conn("postgres"), File: "f", Format: "custom", DataOnly: true}, true, "-h h -p 1 -U u -d dbname='d' -a f"},
		{"pg restore plain", Options{Conn: conn("postgres"), File: "f.sql"}, true, "-X -h h -p 1 -U u -v ON_ERROR_STOP=1 -f f.sql"},
		{"mysql", Options{Conn: conn("mysql"), File: "f.sql"}, false, "--protocol=TCP -h h -P 1 -u u --single-transaction --routines --events -- d"},
		{"mysql gz", Options{Conn: conn("mysql"), File: "f.gz", Gzip: true}, false, "--routines --events -- d"},
		{"mongo", Options{Conn: conn("mongodb"), File: "f", Gzip: true}, false, "--uri=mongodb://u@h:1/d?authSource=admin --archive=f.part --gzip"},
		{"mongo restore", Options{Conn: conn("mongodb"), File: "f"}, true, "--uri=mongodb://u@h:1/d?authSource=admin --archive=f"},
		{"mongo restore into a new database", Options{Conn: conn("mongodb"), File: "f", NewDatabase: "fresh"}, true, "--uri=mongodb://u@h:1/?authSource=admin --nsFrom=$db$.$coll$ --nsTo=fresh.$coll$ --archive=f"},
		{"redis", Options{Conn: conn("redis"), File: "f.rdb"}, false, "-h h -p 1 --user u --rdb f.rdb.part"},
		{"clickhouse", Options{Conn: conn("clickhouse"), File: "n"}, true, "--host h --port 1 --query RESTORE DATABASE `d` FROM Disk('backups', 'n') --user u"},
	}
	for _, c := range cases {
		cmd, err := Plan(c.o, c.restore)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		got := strings.Join(cmd.Args[1:], " ")
		if !strings.Contains(got, c.want) {
			t.Errorf("%s: argv %q, want %q", c.name, got, c.want)
		}
		if d := Display(cmd); strings.Contains(d, "s3cr") {
			t.Errorf("%s: password in display %q", c.name, d)
		}
	}
	if _, err := Plan(Options{Conn: conn("redis"), File: "f"}, true); err == nil {
		t.Error("redis restore accepted")
	}
	if _, err := Plan(Options{Conn: conn("sqlite"), File: "f"}, false); err == nil {
		t.Error("sqlite accepted")
	}
	cmd, _ := Plan(Options{Conn: conn("postgres"), File: "f"}, false)
	if !strings.Contains(strings.Join(cmd.Env, "\n"), "PGPASSWORD=s3cr&t") {
		t.Error("password not in env")
	}
}

// #601: the tools log in to the database the session logs in to, not to the one that is dumped.
func TestMongoAuthSource(t *testing.T) {
	fakeTools(t, "mongodump", "mongorestore")
	for _, c := range []struct{ user, option, want string }{
		{"u", "", "mongodb://u@h:1/d?authSource=admin"},
		{"u", "d", "mongodb://u@h:1/d?authSource=d"},
		{"", "", "mongodb://h:1/d"},
	} {
		cn := config.Connection{Driver: "mongodb", Host: "h", Port: 1, User: c.user, Database: "d", Options: map[string]string{"authSource": c.option}}
		for _, restore := range []bool{false, true} {
			if cmd, err := Plan(Options{Conn: cn, File: "f"}, restore); err != nil || cmd.Args[1] != "--uri="+c.want {
				t.Errorf("%+v restore=%v: %v %v", c, restore, cmd, err)
			}
		}
	}
}

func TestRun(t *testing.T) {
	var lines []string
	cmd := commandSh("echo one; echo two >&2")
	if err := Run(context.Background(), cmd, func(l string) { lines = append(lines, l) }); err != nil || strings.Join(lines, ",") != "one,two" {
		t.Fatalf("lines %v err %v", lines, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := Run(ctx, commandSh("exec sleep 5"), func(string) {}); err == nil || time.Since(start) > 3*time.Second {
		t.Errorf("cancel: %v after %v", err, time.Since(start))
	}
}

// A failed gzip dump must leave the previous backup alone and no .part; a good one is a valid gzip.
func TestDumpGzipAtomic(t *testing.T) {
	file := filepath.Join(t.TempDir(), "b.sql.gz")
	os.WriteFile(file, []byte("old"), 0o644)
	if err := Run(context.Background(), dump(commandSh("echo hi; exit 3"), file, true, true, nil), func(string) {}); err == nil {
		t.Fatal("failure not reported")
	}
	if b, _ := os.ReadFile(file); string(b) != "old" {
		t.Errorf("old backup clobbered: %q", b)
	}
	if _, err := os.Stat(file + ".part"); err == nil {
		t.Error(".part left behind")
	}
	cmd := dump(commandSh("echo hi"), file, true, true, nil)
	if d := Display(cmd); !strings.HasSuffix(d, "> "+file) {
		t.Errorf("display %q", d)
	}
	if err := Run(context.Background(), cmd, func(string) {}); err != nil {
		t.Fatal(err)
	}
	f, _ := os.Open(file)
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(zr); string(b) != "hi\n" {
		t.Errorf("content %q", b)
	}
}

func TestPlanGuards(t *testing.T) {
	fakeTools(t, "pg_dump", "mysqldump")
	c := config.Connection{Driver: "postgres", Host: "h", User: "u", Database: "host=evil"}
	if _, err := Plan(Options{Conn: c, File: "-x"}, false); err == nil {
		t.Error("dash file accepted")
	}
	cmd, _ := Plan(Options{Conn: c, File: "f"}, false)
	if strings.Contains(strings.Join(cmd.Args, " "), "evil") || !strings.Contains(strings.Join(cmd.Env, "\n"), "PGDATABASE=host=evil") {
		t.Error("database in argv")
	}
	c = config.Connection{Driver: "mysql", Host: "h", User: "u", Database: "d", SSLMode: "verify-full"}
	cmd, _ = Plan(Options{Conn: c, File: "f"}, false)
	if !strings.Contains(strings.Join(cmd.Args, " "), "--ssl-mode=VERIFY_IDENTITY") {
		t.Error(cmd.Args)
	}
}

func TestPlanToolsOverrideAndNewDatabase(t *testing.T) {
	tool := filepath.Join(t.TempDir(), "my_pg_restore")
	os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o755)
	t.Setenv("PATH", t.TempDir()) // nothing on PATH
	c := config.Connection{Driver: "postgres", Host: "h", Port: 1, User: "u", Database: "d", Tools: map[string]string{"pg_restore": tool}}
	if got := ToolForConn(c, true); !got.Found || got.Path != tool {
		t.Fatalf("%+v", got)
	}
	cmd, err := Plan(Options{Conn: c, File: "f", Format: "custom", NewDatabase: "fresh"}, true)
	if err != nil || cmd.Path != tool || !strings.Contains(strings.Join(cmd.Env, " "), "PGDATABASE=fresh") {
		t.Fatalf("%v %v", err, cmd)
	}
	if _, err := Plan(Options{Conn: c, File: "f"}, false); err == nil {
		t.Fatal("pg_dump is not configured and not on PATH")
	}
}

func TestExtraFilenameCommonOptions(t *testing.T) {
	fakeTools(t, "pg_dump", "pg_restore", "mysqldump", "mysql")
	conn := func(d string) config.Connection {
		return config.Connection{Name: "prod", Driver: d, Host: "h", Port: 1, User: "u", Password: "x", Database: "d"}
	}
	cmd, err := Plan(Options{Conn: conn("postgres"), File: "out/f", Extra: []string{"--no-owner", "--inserts"}}, false)
	if err != nil || !strings.HasSuffix(strings.Join(cmd.Args, " "), "-f out/f.part") && !strings.Contains(strings.Join(cmd.Args, " "), "--no-owner --inserts") {
		t.Fatalf("%v %v", cmd, err)
	}
	cmd, _ = Plan(Options{Conn: conn("mysql"), File: "f", Extra: []string{"--no-data"}}, false)
	a := cmd.Args
	if a[len(a)-1] != "d" || a[len(a)-2] != "--" || a[len(a)-3] != "--no-data" {
		t.Errorf("extra must precede --: %v", a)
	}
	cmd, _ = Plan(Options{Conn: conn("postgres"), File: "f", Format: "custom", Extra: []string{"--clean"}}, true)
	if a := cmd.Args; a[len(a)-1] != "f" || a[len(a)-2] != "--clean" {
		t.Errorf("pg_restore keeps file last: %v", a)
	}
	for _, bad := range []string{"-f", "--file=x", "-h", "-hfoo", "-pSECRET", "--password", "-o x", "--out=/tmp/x"} {
		if _, err := Plan(Options{Conn: conn("postgres"), File: "f", Extra: []string{bad}}, false); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	cmd, _ = Plan(Options{Conn: conn("postgres"), File: "dir/old.sql", Filename: "{connection}-{database}.sql"}, false)
	if !strings.HasSuffix(cmd.Args[len(cmd.Args)-1], "dir/prod-d.sql.part") {
		t.Errorf("filename: %v", cmd.Args)
	}
	cmd, _ = Plan(Options{Conn: conn("postgres"), Filename: "../x.sql"}, false)
	if !strings.HasSuffix(cmd.Args[len(cmd.Args)-1], "x.sql.part") || strings.Contains(cmd.Args[len(cmd.Args)-1], "..") {
		t.Errorf("filename escaped: %v", cmd.Args)
	}
	if len(CommonOptions("postgres", false)) != 5 || len(CommonOptions("postgres", true)) != 5 || len(CommonOptions("redis", false)) != 0 ||
		CommonOptions("mysql", true)[0].Flag != "--force" || len(CommonOptions("mongodb", true)) != 3 {
		t.Error("common options")
	}
}

// Cancel must take the whole process group down, not only the shell.
func TestRunCancelKillsChildren(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := Run(ctx, commandSh("sleep 30 & echo started; wait"), func(string) {})
	if err == nil || time.Since(start) > 3*time.Second {
		t.Errorf("cancel: %v after %v", err, time.Since(start))
	}
}

func mkConn(d string) config.Connection {
	return config.Connection{Name: "prod", Driver: d, Host: "h", Port: 1, User: "u", Password: "x", Database: "d"}
}

// R-001: Extra is an exact allow-list; nothing can leave the backups folder, change host/db or run a command.
func TestExtraAllowList(t *testing.T) {
	fakeTools(t, "pg_dump", "pg_restore", "mysqldump", "mysql", "mongodump", "mongorestore", "psql")
	bad := []string{"-c", "-d", "--dbname=host=evil", "-L", "-r", "-T", "--command=x", "--log-file=x", "--defaults-file=x", "--tab=/x", "--result-file=/x",
		"--fil=x", "--hos=evil", "-f", "-h", "--clean=1", "-j", "-j x", "--jobs=x", "--jobs=-1", "x", "--no-owner x"}
	for _, drv := range []string{"postgres", "mysql", "mongodb"} {
		for _, restore := range []bool{false, true} {
			for _, b := range bad {
				if _, err := Plan(Options{Conn: mkConn(drv), File: "f", Extra: []string{b}}, restore); err == nil {
					t.Errorf("%s restore=%v: %q accepted", drv, restore, b)
				}
			}
		}
	}
	if _, err := Plan(Options{Conn: mkConn("postgres"), File: "f", Format: "custom", Extra: []string{"-j", "4", "--jobs=2"}}, true); err != nil {
		t.Errorf("-j N on pg_restore: %v", err)
	}
	if _, err := Plan(Options{Conn: mkConn("postgres"), File: "f", Extra: []string{"-j 4"}}, false); err == nil {
		t.Error("-j on pg_dump accepted")
	}
	for _, drv := range []string{"postgres", "mysql", "mongodb"} {
		for _, restore := range []bool{false, true} {
			for _, o := range CommonOptions(drv, restore) {
				if _, err := Plan(Options{Conn: mkConn(drv), File: "f", Format: "custom", Extra: []string{o.Flag}}, restore); err != nil {
					t.Errorf("%s: common option %q refused: %v", drv, o.Flag, err)
				}
			}
		}
	}
}

// R-009: a custom-format restore names its target database.
func TestPgRestoreHasDatabase(t *testing.T) {
	fakeTools(t, "pg_restore")
	c := mkConn("postgres")
	c.Database = "it's"
	cmd, err := Plan(Options{Conn: c, File: "f", Format: "custom"}, true)
	if err != nil {
		t.Fatal(err)
	}
	a := strings.Join(cmd.Args, " ")
	if !strings.Contains(a, `-d dbname='it\'s'`) {
		t.Errorf("no -d: %v", cmd.Args)
	}
}

// R-013: OutputPath is the file Plan writes, and {tag} is expanded.
func TestOutputPath(t *testing.T) {
	fakeTools(t, "pg_dump")
	o := Options{Conn: mkConn("postgres"), File: "dir/old.sql", Filename: "{connection}-{database}-{tag}.sql", Tag: "prod"}
	p := OutputPath(o)
	if !strings.HasSuffix(filepath.ToSlash(p), "dir/prod-d-prod.sql") {
		t.Errorf("OutputPath %q", p)
	}
	cmd, _ := Plan(o, false)
	if !strings.HasSuffix(cmd.Args[len(cmd.Args)-1], p+".part") {
		t.Errorf("Plan writes %v, OutputPath %q", cmd.Args, p)
	}
}

// P2-09 / P2-08: restore flags follow the tool that runs.
func TestRestoreFlagsFollowTool(t *testing.T) {
	fakeTools(t, "pg_restore", "psql", "mongorestore", "mysql")
	hasOplog := func(o []Option, flag string) bool {
		for _, x := range o {
			if x.Flag == flag {
				return true
			}
		}
		return false
	}
	if !hasOplog(CommonOptions("mongodb", true), "--oplogReplay") || hasOplog(CommonOptions("mongodb", true), "--oplog") {
		t.Error("mongorestore takes --oplogReplay, not --oplog")
	}
	if _, err := Plan(Options{Conn: mkConn("mongodb"), File: "f", Extra: []string{"--oplogReplay"}}, true); err != nil {
		t.Errorf("--oplogReplay refused: %v", err)
	}
	if _, err := Plan(Options{Conn: mkConn("mysql"), File: "f", Extra: []string{"--single-transaction"}}, true); err == nil {
		t.Error("mysqldump-only flag accepted for the mysql client")
	}
	// plain SQL restore runs psql: pg_restore-only flags are refused, naming the tool
	for _, bad := range [][]string{{"--clean"}, {"-j", "4"}, {"--no-owner"}} {
		if _, err := Plan(Options{Conn: mkConn("postgres"), File: "f.sql", Extra: bad}, true); err == nil || !strings.Contains(err.Error(), bad[0]+"") || !strings.Contains(err.Error(), "not accepted by psql") {
			t.Errorf("psql restore with %v: %v", bad, err)
		}
	}
	cmd, err := Plan(Options{Conn: mkConn("postgres"), File: "f.sql", Extra: []string{"--single-transaction"}}, true)
	if err != nil || !strings.Contains(strings.Join(cmd.Args, " "), "--single-transaction") {
		t.Fatalf("psql --single-transaction: %v %v", cmd, err)
	}
	// an archive-looking name runs pg_restore even with Format left at plain
	cmd, err = Plan(Options{Conn: mkConn("postgres"), File: "f.dump", Extra: []string{"--clean"}}, true)
	if err != nil || !strings.Contains(strings.Join(cmd.Args, " "), "--clean") || strings.Contains(cmd.Args[0], "psql") {
		t.Errorf("f.dump: %v %v", cmd, err)
	}
	// custom restore keeps them
	cmd, err = Plan(Options{Conn: mkConn("postgres"), File: "f.dump", Format: "custom", Extra: []string{"--clean"}}, true)
	if err != nil || !strings.Contains(strings.Join(cmd.Args, " "), "--clean") {
		t.Errorf("pg_restore: %v %v", cmd, err)
	}
}

// P2-10: a dump the tool writes itself ends up 0600, not umask-readable.
func TestToolWrittenDumpIs0600(t *testing.T) {
	dir := t.TempDir()
	bin := t.TempDir()
	script := "#!/bin/sh\nwhile [ $# -gt 0 ]; do if [ \"$1\" = -f ]; then f=$2; fi; shift; done\necho data > \"$f\"\nchmod 644 \"$f\" 2>/dev/null; exit 0\n"
	// the stub re-chmods only to prove the final chmod, not luck, sets the mode
	os.WriteFile(filepath.Join(bin, "pg_dump"), []byte(script), 0o755)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	file := filepath.Join(dir, "out.sql")
	cmd, err := Plan(Options{Conn: mkConn("postgres"), File: file}, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), cmd, func(string) {}); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(file)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v err %v", st.Mode(), err)
	}
}

// CF-1: the options a dialog offers are those of the tool that runs, and every one of them plans.
func TestCommonOptionsForTool(t *testing.T) {
	fakeTools(t, "pg_restore", "psql", "mysql", "mysqldump")
	flags := func(o []Option) string {
		var f []string
		for _, x := range o {
			f = append(f, x.Flag)
		}
		return strings.Join(f, " ")
	}
	if got := flags(CommonOptionsFor("postgres", true, "x.sql")); got != "--single-transaction" {
		t.Errorf("psql: %q", got)
	}
	if got := flags(CommonOptionsFor("postgres", true, "x.sql.gz")); got != "--single-transaction" {
		t.Errorf("psql gz: %q", got)
	}
	for _, f := range []string{"x.dump", "X.TAR", "backup.backup", t.TempDir()} {
		if got := flags(CommonOptionsFor("postgres", true, f)); got != "--clean --if-exists --no-owner -j 4" {
			t.Errorf("pg_restore %s: %q", f, got)
		}
	}
	if got := flags(CommonOptionsForFormat("postgres", true, "x.sql", "custom")); strings.Contains(got, "single") || !strings.Contains(got, "--clean") {
		t.Errorf("custom format: %q", got)
	}
	if got := flags(CommonOptionsFor("postgres", true, "")); got != "--clean --if-exists --no-owner -j 4 --single-transaction" {
		t.Errorf("union: %q", got)
	}
	if got := flags(CommonOptions("postgres", true)); got != flags(CommonOptionsFor("postgres", true, "")) {
		t.Errorf("CommonOptions is not the union: %q", got)
	}
	if got := flags(CommonOptionsFor("mysql", true, "x.sql")); got != "--force" {
		t.Errorf("mysql client: %q", got)
	}
	if got := flags(CommonOptionsFor("mysql", false, "x.sql")); !strings.Contains(got, "--routines") {
		t.Errorf("mysqldump: %q", got)
	}
	if got := AllowedExtraFor("postgres", true, "x.sql", ""); len(got) != 1 || got[0] != "--single-transaction" {
		t.Errorf("psql allowed: %v", got)
	}
	// whatever is offered for a file plans with that file
	for _, file := range []string{"x.sql", "x.dump"} {
		for _, o := range CommonOptionsFor("postgres", true, file) {
			if _, err := Plan(Options{Conn: mkConn("postgres"), File: file, Extra: strings.Fields(o.Flag)}, true); err != nil {
				t.Errorf("%s offered %q but Plan refuses: %v", file, o.Flag, err)
			}
		}
	}
}

// #164: pg_dump, pg_restore and psql trust and present what the connection does.
func TestPlanPostgresTLSFiles(t *testing.T) {
	fakeTools(t, "pg_dump", "pg_restore", "psql")
	c := config.Connection{Driver: "postgres", Host: "h", Port: 1, User: "u", Database: "d", SSLMode: "verify-full", SSLCA: "ca.pem", SSLCert: "c.pem", SSLKey: "k.pem"}
	for _, o := range []struct {
		format  string
		restore bool
	}{{"", false}, {"custom", false}, {"", true}, {"custom", true}} {
		cmd, err := Plan(Options{Conn: c, File: "f.sql", Format: o.format}, o.restore)
		if err != nil {
			t.Fatal(err)
		}
		env := "\n" + strings.Join(cmd.Env, "\n") + "\n"
		for _, want := range []string{"PGSSLMODE=verify-full", "PGSSLROOTCERT=ca.pem", "PGSSLCERT=c.pem", "PGSSLKEY=k.pem"} {
			if !strings.Contains(env, "\n"+want+"\n") {
				t.Errorf("%+v: %s is missing", o, want)
			}
		}
	}
	c.SSLCA, c.SSLCert, c.SSLKey = "", "", ""
	cmd, err := Plan(Options{Conn: c, File: "f.sql"}, false)
	if err != nil || strings.Contains(strings.Join(cmd.Env[len(os.Environ()):], " "), "PGSSLROOTCERT") {
		t.Errorf("no files: %v", err)
	}
}

// The tools dial on their own: "localhost" behind a tunnel must not become this machine.
func TestPlanRefusesTunnels(t *testing.T) {
	fakeTools(t, "pg_dump", "psql", "pg_restore", "mysqldump", "mysql", "mongodump", "mongorestore", "redis-cli", "clickhouse-client")
	for _, driver := range []string{"postgres", "mysql", "mongodb", "redis", "clickhouse"} {
		for _, restore := range []bool{false, true} {
			c := config.Connection{Driver: driver, Host: "localhost", User: "u", Database: "d", SSH: &config.SSH{Host: "bastion"}}
			if _, err := Plan(Options{Conn: c, File: "f"}, restore); !errors.Is(err, ErrTunnel) {
				t.Errorf("%s ssh restore=%v: %v", driver, restore, err)
			}
			c.SSH, c.SocksProxy = &config.SSH{}, "127.0.0.1:1080"
			if _, err := Plan(Options{Conn: c, File: "f"}, restore); !errors.Is(err, ErrTunnel) {
				t.Errorf("%s socks restore=%v: %v", driver, restore, err)
			}
		}
	}
}

// #73: MariaDB's tools have no --ssl-mode, and they are often installed under MySQL's names.
func TestPlanMariaDBSSL(t *testing.T) {
	dir := t.TempDir()
	tool := func(name, version string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n[ \"$1\" = --version ] && echo '"+version+"'\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+"/bin")
	args := func(driver, mode string, restore bool) string {
		c := config.Connection{Driver: driver, Host: "h", Port: 1, User: "u", Database: "d", SSLMode: mode, SSLCA: "ca.pem", SSLCert: "c.pem", SSLKey: "k.pem"}
		cmd, err := Plan(Options{Conn: c, File: "f"}, restore)
		if err != nil {
			t.Fatal(err)
		}
		a := strings.Join(cmd.Args[1:], " ")
		_, a, _ = strings.Cut(a, "-u u ")
		a, _, _ = strings.Cut(strings.Replace(a, " --single-transaction", " --", 1), " -- ")
		return strings.TrimSuffix(a, " --")
	}
	const files = " --ssl-ca=ca.pem --ssl-cert=c.pem --ssl-key=k.pem"
	tool("mariadb-dump", "mariadb-dump from 11.4.14-MariaDB, client 10.19 for debian-linux-gnu (aarch64)")
	tool("mariadb", "") // says nothing: the name decides
	for mode, want := range map[string]string{
		"disable":         "--skip-ssl",
		"prefer":          "--skip-ssl-verify-server-cert" + files,
		"require":         "--ssl --skip-ssl-verify-server-cert" + files,
		"verify-ca":       "--ssl --ssl-verify-server-cert" + files,
		"verify-full":     "--ssl --ssl-verify-server-cert" + files,
		"verify-identity": "--ssl --ssl-verify-server-cert" + files,
	} {
		for _, restore := range []bool{false, true} {
			if got := args("mariadb", mode, restore); got != want {
				t.Errorf("%s restore=%v: %q, want %q", mode, restore, got, want)
			}
		}
	}
	tool("mysqldump", "mysqldump  Ver 10.19 Distrib 10.11.6-MariaDB, for debian-linux-gnu (x86_64)")
	if got := args("mysql", "require", false); got != "--ssl --skip-ssl-verify-server-cert"+files {
		t.Errorf("MariaDB's mysqldump: %q", got)
	}
	tool("mysqldump", "mysqldump  Ver 8.4.13 for Linux on aarch64 (MySQL Community Server - GPL)")
	if got := args("mysql", "verify-ca", false); got != "--ssl-mode=VERIFY_CA"+files {
		t.Errorf("MySQL's mysqldump: %q", got)
	}
	os.Remove(filepath.Join(dir, "mariadb-dump"))
	if got := args("mariadb", "require", false); got != "--ssl-mode=REQUIRED"+files {
		t.Errorf("MariaDB with MySQL's mysqldump: %q", got)
	}
}

func TestRestoreGoesByTheFile(t *testing.T) {
	fakeTools(t, "psql", "pg_restore")
	dir := t.TempDir()
	file := func(name, text string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	pg := config.Connection{Driver: "postgres", Host: "h", User: "u", Database: "d"}
	for _, c := range []struct{ name, text, tool, show string }{
		{"a.sql", "select 1;", "psql", "-f "},
		{"b.sql", "PGDMP\x01\x0e", "pg_restore", "b.sql"},     // an archive under a .sql name
		{"c.sql", "\x1f\x8b\x08\x00\x00", "psql", "< " + dir}, // gzip, the tick left off
	} {
		o := Options{Conn: pg, File: file(c.name, c.text)}
		cmd, err := Plan(o, true)
		if err != nil {
			t.Fatal(err)
		}
		tool, err := ToolForPlan(o, true)
		if err != nil || tool.Name != c.tool || filepath.Base(cmd.Args[0]) != c.tool || !strings.Contains(Display(cmd), c.show) {
			t.Errorf("%s: %v %v %s", c.name, tool, err, Display(cmd))
		}
	}
	if _, err := Plan(Options{Conn: pg, File: file("empty.sql", "")}, true); err == nil || !strings.Contains(err.Error(), "is empty") {
		t.Errorf("an empty file: %v", err)
	}
	t.Setenv("PATH", t.TempDir())
	if tool, _ := ToolForPlan(Options{Conn: pg, File: filepath.Join(dir, "a.sql")}, true); tool.Found || tool.Name != "psql" {
		t.Errorf("the missing tool is %+v", tool)
	}
}

func TestEndedSaysWhatIsLeft(t *testing.T) {
	boom, bg := errors.New("exit status 3"), context.Background()
	gone, cancel := context.WithCancel(bg)
	cancel()
	for _, c := range []struct {
		ctx     context.Context
		args    []string
		restore bool
		want    string
	}{
		{bg, nil, false, "exit status 3 (no file was written)"},
		{gone, nil, false, "stopped (no file was written)"},
		{bg, nil, true, "exit status 3 (what it restored before that stays in the database)"},
		{bg, []string{"--single-transaction"}, true, "exit status 3 (it ran in one transaction, so nothing was restored)"},
	} {
		if err := Ended(c.ctx, exec.Command("x", c.args...), c.restore, boom); err.Error() != c.want {
			t.Errorf("%q, want %q", err, c.want)
		}
	}
	if Ended(bg, exec.Command("x"), true, nil) != nil {
		t.Error("a finished run has no error")
	}
}

// archive writes the start of a mongodump archive with one collection in each database.
func archive(t *testing.T, gz bool, dbs ...string) string {
	t.Helper()
	b := []byte{0x6d, 0xe2, 0x99, 0x81}
	add := func(d bson.D) {
		raw, err := bson.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		b = append(b, raw...)
	}
	add(bson.D{{Key: "version", Value: "0.1"}, {Key: "db", Value: "not a database"}})
	for _, d := range dbs {
		add(bson.D{{Key: "db", Value: d}, {Key: "collection", Value: "t"}})
	}
	b = append(b, 0xff, 0xff, 0xff, 0xff)
	if gz {
		var z bytes.Buffer
		w := gzip.NewWriter(&z)
		w.Write(b)
		w.Close()
		b = z.Bytes()
	}
	p := filepath.Join(t.TempDir(), "x.archive")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// #602: a database in the URI only filters the archive, so one of another name has to be mapped, or nothing is restored.
func TestMongoRestoreOfAnotherDatabase(t *testing.T) {
	fakeTools(t, "mongorestore")
	damaged := archive(t, false, "a")
	os.Truncate(damaged, 60)
	for _, c := range []struct{ name, file, want, refused string }{
		{"the same database", archive(t, false, "a", "d"), "mongodb://u@h:1/d?authSource=admin --archive=", ""},
		{"another one", archive(t, false, "a", "a", ""), "mongodb://u@h:1/?authSource=admin --nsFrom=a.$coll$ --nsTo=d.$coll$ --archive=", ""},
		{"another one, gzip", archive(t, true, "a"), " --nsFrom=a.$coll$ --nsTo=d.$coll$ ", ""},
		{"a name with a wildcard", archive(t, false, "a*"), " --nsFrom=$db$.$coll$ --nsTo=d.$coll$ ", ""},
		{"several", archive(t, false, "b", "a"), "", "holds the databases a, b, and none called d"},
		{"none", archive(t, false), "", "holds no collection"},
		{"damaged", damaged, "mongodb://u@h:1/d?authSource=admin --archive=", ""}, // mongorestore says so
	} {
		cn := mkConn("mongodb")
		cmd, err := Plan(Options{Conn: cn, Database: "d", File: c.file}, true)
		if c.refused != "" {
			if err == nil || !strings.Contains(err.Error(), c.refused) {
				t.Errorf("%s: %v", c.name, err)
			}
			continue
		}
		if err != nil || !strings.Contains(strings.Join(cmd.Args, " "), c.want) {
			t.Errorf("%s: %v %v", c.name, cmd, err)
		}
	}
}

// #1054: the collections of several databases do not become one new database.
func TestMongoRestoreIntoANewDatabase(t *testing.T) {
	fakeTools(t, "mongorestore")
	damaged := archive(t, false, "a")
	os.Truncate(damaged, 60)
	const all = "/?authSource=admin --nsFrom=$db$.$coll$ --nsTo=new.$coll$ --archive="
	for _, c := range []struct{ name, open, file, want, refused string }{
		{"one", "d", archive(t, false, "a", "a", ""), all, ""},
		{"several, one is open", "d", archive(t, true, "a", "d"), "/?authSource=admin --nsInclude=d.* --nsFrom=d.$coll$ --nsTo=new.$coll$ --archive=", ""},
		{"several", "d", archive(t, false, "b", "a"), "", "holds the databases a, b, and only one of them can go into a new database"},
		{"several, a wildcard", "a*", archive(t, false, "b", "a*"), "", "holds the databases a*, b,"},
		{"none", "d", archive(t, false), "", "holds no collection"},
		{"damaged", "d", damaged, all, ""}, // mongorestore says so
	} {
		cmd, err := Plan(Options{Conn: mkConn("mongodb"), Database: c.open, NewDatabase: "new", File: c.file}, true)
		if c.refused != "" {
			if err == nil || !strings.Contains(err.Error(), c.refused) {
				t.Errorf("%s: %v", c.name, err)
			}
		} else if err != nil || !strings.Contains(strings.Join(cmd.Args, " "), c.want) {
			t.Errorf("%s: %v %v", c.name, cmd, err)
		}
	}
}

// A tool that ends with exit code 0 although a part, or everything, was not restored.
func TestRestoreThatIsNotComplete(t *testing.T) {
	dir := t.TempDir()
	run := func(driver, says string) (string, error) {
		tool := map[string]string{"mongodb": "mongorestore", "mysql": "mysql"}[driver]
		if err := os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\ncat <<'E' >&2\n"+says+"\nE\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		cn := mkConn(driver)
		cn.Tools = map[string]string{tool: filepath.Join(dir, tool)}
		cmd, err := Plan(Options{Conn: cn, File: archive(t, false, "a")}, true)
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		err = Ended(context.Background(), cmd, true, Run(context.Background(), cmd, func(l string) { lines = append(lines, l) }))
		return strings.Join(lines, "\n"), err
	}
	const at = "2026-12-24T00:26:24.883+0000\t"
	out, err := run("mongodb", at+"4 document(s) restored successfully. 0 document(s) failed to restore.")
	if err != nil || !strings.HasPrefix(out, "The file holds the database a: its collections go into d.\n") || strings.Contains(out, "0 documents were restored") {
		t.Errorf("complete: %v %q", err, out)
	}
	if out, err = run("mongodb", at+"0 document(s) restored successfully. 0 document(s) failed to restore."); err != nil || !strings.HasSuffix(out, "0 documents were restored: the file has none for this database") {
		t.Errorf("nothing restored: %v %q", err, out)
	}
	if _, err = run("mongodb", at+"10 document(s) restored successfully. 4 document(s) failed to restore."); !errors.Is(err, ErrPartly) || !strings.Contains(err.Error(), "10 documents went in, 4 failed") || strings.Contains(err.Error(), "before that") {
		t.Errorf("some failed: %v", err)
	}
	if _, err = run("mysql", "ERROR 1054 (42S22) at line 2: Unknown column 'nope'\nERROR 1146 (42S02) at line 5: no table"); !errors.Is(err, ErrPartly) || !strings.Contains(err.Error(), "2 statement(s)") {
		t.Errorf("mysql --force: %v", err)
	}
	if _, err = run("mysql", "fine"); err != nil {
		t.Errorf("mysql: %v", err)
	}
}

// #690: the program goes where the file says, whatever database it is started with.
func TestRestoreOfAFileThatChoosesItsDatabase(t *testing.T) {
	dir := t.TempDir()
	started := filepath.Join(dir, "started")
	for _, n := range []string{"mysql", "psql", "pg_restore"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte("#!/bin/sh\n[ \"$1\" = --version ] || touch "+started+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const useA, useAB, connA = "CREATE DATABASE /*!32312 IF NOT EXISTS*/ `a`;\nUSE `a`;\nDROP TABLE IF EXISTS `t`;\n", "USE a;\nUSE b;\n", "CREATE DATABASE a;\n\\connect a\n"
	for _, c := range []struct{ driver, into, text, refused string }{
		{"mysql", "", useA, "x.sql chooses its own database: it would write to a, not to d. To restore it there, open a, or give that name as the new database."},
		{"mariadb", "", useA, "it would write to a, not to d"},
		{"mysql", "fresh", useA, "it would write to a, not to fresh"},
		{"mysql", "a", useA, ""},
		{"mysql", "a", useAB, "it would write to b, not only to a. To restore it as it is, run it with the mysql program yourself."},
		{"mysql", "", "CREATE TABLE t (id int);", ""},
		{"postgres", "", connA, "it would write to a, not to d. To restore it as it is, run it with the psql program yourself."},
		{"postgres", "", "CREATE TABLE t (id int);", ""},
		{"postgres", "", "PGDMP\\connect a\n", ""}, // pg_restore stays in its database
	} {
		for _, gz := range []bool{false, true} {
			if gz && strings.HasPrefix(c.text, "PGDMP") {
				continue
			}
			file := filepath.Join(t.TempDir(), "x.sql")
			b := []byte(c.text)
			if gz {
				var z bytes.Buffer
				w := gzip.NewWriter(&z)
				w.Write(b)
				w.Close()
				b = z.Bytes()
			}
			if err := os.WriteFile(file, b, 0o600); err != nil {
				t.Fatal(err)
			}
			os.Remove(started)
			o := Options{Conn: mkConn(c.driver), File: file, NewDatabase: c.into}
			err := CheckFile(context.Background(), o)
			if (err != nil) != (c.refused != "") || err != nil && !strings.Contains(err.Error(), c.refused) {
				t.Errorf("%+v gzip=%v: %v", c, gz, err)
			}
			// a caller that does not ask is stopped before the tool starts
			cmd, err := Plan(o, true)
			if err != nil {
				t.Fatal(err)
			}
			err = Ended(context.Background(), cmd, true, Run(context.Background(), cmd, func(string) {}))
			_, ran := os.Stat(started)
			if (err != nil) != (c.refused != "") || (ran == nil) != (c.refused == "") || err != nil && (!strings.HasPrefix(err.Error(), "nothing was restored: x.sql chooses") || strings.Contains(err.Error(), "stays in")) {
				t.Errorf("%+v gzip=%v: run: %v, started: %v", c, gz, err, ran == nil)
			}
		}
	}
	// the answer is remembered for a file that did not change only
	file := filepath.Join(dir, "y.sql")
	o := Options{Conn: mkConn("mysql"), File: file}
	os.WriteFile(file, []byte("SELECT 1;"), 0o600)
	if err := CheckFile(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(file, []byte("SELECT 1; USE a;"), 0o600)
	if err := CheckFile(context.Background(), o); err == nil {
		t.Error("the changed file was not read again")
	}
}

// #689: the tools connect as the session does, or with a stricter check, never without the TLS the connection asks for.
func TestMongoToolsUseTLS(t *testing.T) {
	dir := t.TempDir()
	seen := filepath.Join(dir, "seen")
	script := "#!/bin/sh\nfor a in \"$@\"; do case \"$a\" in --sslPEMKeyFile=*) f=${a#*=}; ls -l \"$f\" | cut -c1-10; cat \"$f\"; echo \"$f\" > " + seen + ";; esac; done\n"
	for _, n := range []string{"mongodump", "mongorestore"} {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	cert, key := filepath.Join(dir, "c.pem"), filepath.Join(dir, "k.pem")
	os.WriteFile(cert, []byte("CERT"), 0o600)
	os.WriteFile(key, []byte("KEY"), 0o600)
	for _, c := range []struct{ mode, ca, cert, key, want string }{
		{"", "ca.pem", "", "", ""},
		{"disable", "ca.pem", cert, key, ""},
		{"prefer", "ca.pem", "", "", ""}, // the session has no TLS then either
		{"require", "", "", "", " --ssl --tlsInsecure"},
		{"require", "ca.pem", cert, key, " --ssl --tlsInsecure --sslCAFile=ca.pem"},
		{"verify-ca", "ca.pem", "", "", " --ssl --sslCAFile=ca.pem"}, // --sslAllowInvalidHostnames would check nothing
		{"verify-full", "ca.pem", cert, key, " --ssl --sslCAFile=ca.pem"},
		{"verify-identity", "", "both.pem", "both.pem", " --ssl --sslPEMKeyFile=both.pem"},
		{"verify-full", "", cert, "", "ssl_cert and ssl_key must be set together"},
		{"odd", "", "", "", "unsupported ssl_mode"},
	} {
		cn := mkConn("mongodb")
		cn.Password, cn.SSLMode, cn.SSLCA, cn.SSLCert, cn.SSLKey = "", c.mode, c.ca, c.cert, c.key
		for _, restore := range []bool{false, true} {
			cmd, err := Plan(Options{Conn: cn, File: filepath.Join(dir, fmt.Sprint("restore ", restore))}, restore)
			if err != nil {
				if !strings.Contains(err.Error(), c.want) || c.want == "" {
					t.Errorf("%+v: %v", c, err)
				}
				continue
			}
			got, _, _ := strings.Cut(strings.Join(cmd.Args[1:], " "), " --archive=")
			if want := "--uri=mongodb://u@h:1/d?authSource=admin" + c.want; got != want {
				t.Errorf("%+v restore=%v: %q, want %q", c, restore, got, want)
			}
			if c.want == "" || c.cert != cert {
				continue
			}
			var out []string
			if err := Run(context.Background(), cmd, func(l string) { out = append(out, l) }); err != nil || strings.Join(out, " ") != "-rw------- CERT KEY" {
				t.Errorf("%+v restore=%v: the joined file: %q %v", c, restore, out, err)
			}
			name, _ := os.ReadFile(seen)
			if _, err := os.Stat(strings.TrimSpace(string(name))); len(name) == 0 || !os.IsNotExist(err) {
				t.Errorf("the joined file %s stays: %v", name, err)
			}
		}
	}
	cn := mkConn("mongodb")
	cn.Host = "::1"
	if cmd, err := Plan(Options{Conn: cn, File: "f"}, false); err != nil || cmd.Args[1] != "--uri=mongodb://u@[::1]:1/d?authSource=admin" {
		t.Errorf("IPv6: %v %v", cmd, err)
	}
}

// The session reads these from the options of the connection as well.
func TestPlanPostgresTLSFromOptions(t *testing.T) {
	fakeTools(t, "pg_dump")
	c := config.Connection{Driver: "postgres", Host: "h", User: "u", Database: "d", Options: map[string]string{"sslmode": "verify-full", "sslrootcert": "ca.pem", "sslcert": "c.pem", "sslkey": "k.pem"}}
	cmd, err := Plan(Options{Conn: c, File: "f"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if env := strings.Join(cmd.Env, " "); !strings.Contains(env, "PGSSLMODE=verify-full PGSSLROOTCERT=ca.pem PGSSLCERT=c.pem PGSSLKEY=k.pem") {
		t.Error("the TLS options are missing")
	}
	c.SSLMode = "require" // the field wins, as in the session
	if cmd, _ = Plan(Options{Conn: c, File: "f"}, false); !strings.Contains(strings.Join(cmd.Env, " "), "PGSSLMODE=require ") {
		t.Error("the option hides ssl_mode")
	}
}

// #738: a tool goes to the server, the user and the database of the session, whatever it finds in the environment.
func TestToolsGoWhereTheSessionIs(t *testing.T) {
	fakeTools(t, "pg_dump", "pg_restore", "psql", "mysqldump", "mysql", "mariadb-dump", "mariadb", "mongodump", "mongorestore", "redis-cli", "clickhouse-client")
	hostile := []string{"PGHOST", "PGHOSTADDR", "PGPORT", "PGUSER", "PGPASSWORD", "PGDATABASE", "PGSERVICE", "MYSQL_HOST", "MYSQL_TCP_PORT", "MYSQL_UNIX_PORT",
		"MYSQL_PWD", "REDISCLI_AUTH", "CLICKHOUSE_HOST", "CLICKHOUSE_USER", "CLICKHOUSE_PASSWORD", "CLICKHOUSE_DATABASE"}
	own := map[string]string{"postgres": "PG", "mysql": "MYSQL", "mariadb": "MYSQL", "mongodb": "none", "redis": "REDIS", "clickhouse": "CLICKHOUSE"}
	const my, ch, uri = "--protocol=TCP -h %s -P %s -u u ", "--host %s --port %s --query Q --user %s", "--uri=mongodb://%s --archive"
	t.Setenv("PGPORT", "5439")
	if cmd, err := Plan(Options{Conn: config.Connection{Driver: "postgres", Host: "h", User: "u"}, File: "f"}, false); err != nil || !strings.Contains(strings.Join(cmd.Args, " "), "-h h -p 5439 -U u ") {
		t.Errorf("a connection without a port, as the session: %v %v", cmd, err)
	}
	for _, c := range []struct {
		driver, host string
		port         int
		user, pass   string
		args, env    string // env: what the tool sees of the variables above
	}{
		{"postgres", "localhost", 5433, "u", "x", "-h localhost -p 5433 -U u ", "PGPASSWORD=x PGDATABASE=d"},
		{"postgres", "/run/pg", 0, "u", "", "-h /run/pg -p 5432 -U u ", "PGPASSWORD= PGDATABASE=d"},
		{"postgres", "a,b", 5433, "u", "x", "-h a,b -p 5433 -U u ", "PGPASSWORD=x PGDATABASE=d"},
		{"postgres", "::1", 5433, "u", "x", "-h ::1 -p 5433 -U u ", "PGPASSWORD=x PGDATABASE=d"},
		{"mysql", "localhost", 3307, "u", "x", fmt.Sprintf(my, "localhost", "3307"), "MYSQL_PWD=x"},
		{"mysql", "", 0, "u", "", fmt.Sprintf(my, "localhost", "3306"), "MYSQL_PWD="},
		{"mariadb", "localhost", 3307, "u", "x", fmt.Sprintf(my, "localhost", "3307"), "MYSQL_PWD=x"},
		{"mongodb", "localhost", 0, "u", "", fmt.Sprintf(uri, "u@localhost:27017/d?authSource=admin"), ""},
		{"mongodb", "", 27018, "", "", fmt.Sprintf(uri, "localhost:27018/d"), ""},
		{"redis", "localhost", 6380, "u", "x", "-h localhost -p 6380 --user u ", "REDISCLI_AUTH=x"},
		{"redis", "", 0, "", "", "-h localhost -p 6379 --rdb", ""},
		{"clickhouse", "localhost", 9001, "u", "x", fmt.Sprintf(ch, "localhost", "9001", "u"), "CLICKHOUSE_PASSWORD=x"},
		{"clickhouse", "", 0, "", "", fmt.Sprintf(ch, "localhost", "9000", "default"), "CLICKHOUSE_PASSWORD="},
	} {
		for _, set := range []bool{false, true} {
			for _, k := range hostile {
				t.Setenv(k, "") // put back at the end
				os.Unsetenv(k)
				if set && !(c.port == 0 && (k == "PGPORT" || k == "PGSERVICE")) { // there the session asks them, too
					t.Setenv(k, "9")
				}
			}
			for _, restore := range []bool{false, true} {
				if restore && c.driver == "redis" {
					continue
				}
				cn := config.Connection{Driver: c.driver, Host: c.host, Port: c.port, User: c.user, Password: c.pass, Database: "d"}
				for _, format := range []string{"", "custom"} {
					cmd, err := Plan(Options{Conn: cn, File: "f", Format: format}, restore)
					if err != nil {
						t.Fatal(err)
					}
					args := strings.Join(cmd.Args[1:], " ")
					if i, j := strings.Index(args, "BACKUP"), strings.Index(args, "RESTORE"); max(i, j) >= 0 {
						_, end, _ := strings.Cut(args, "')")
						args = args[:max(i, j)] + "Q" + end
					}
					var env []string
					for _, kv := range cmd.Env {
						if k, _, _ := strings.Cut(kv, "="); slices.Contains(hostile, k) && strings.HasPrefix(k, own[c.driver]) {
							env = append(env, kv)
						}
					}
					if !strings.HasPrefix(strings.TrimPrefix(args, "-X "), c.args) || strings.Join(env, " ") != c.env {
						t.Errorf("%+v environment %v restore %v: %s, %s", c, set, restore, args, env)
					}
				}
			}
		}
	}
}

// #737: mysqldump names the dumped database around a trigger made under another collation.
func TestOwnBackupGoesIntoAnyDatabase(t *testing.T) {
	const alter, row = "ALTER DATABASE `b``x` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin ", "INSERT INTO `t` VALUES ('x\\nALTER DATABASE `b` CHARACTER SET utf8mb4 COLLATE utf8mb4_bin ;');\n"
	text := func(a string) string {
		return row + a + ";\nDELIMITER ;;\nCREATE TRIGGER tr BEFORE INSERT ON t FOR EACH ROW BEGIN\n/*\n" + alter + ";\n*/\nEND;;\n" + a + ";;\nDELIMITER ;\n" + a + ";\r\n" +
			strings.Repeat("INSERT INTO `t` VALUES ("+strings.Repeat("1,", 50000)+"1);\n"+a+";\n", 2) + a + ";"
	}
	in, want := text(alter), text("ALTER DATABASE CHARACTER SET utf8mb4 COLLATE utf8mb4_bin ")
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "in"), []byte(in), 0o600)
	os.WriteFile(filepath.Join(dir, "mysqldump"), []byte("#!/bin/sh\ncat "+filepath.Join(dir, "in")+"\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "mysql"), []byte("#!/bin/sh\ncat > "+filepath.Join(dir, "got")+"\n"), 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	run := func(file string, gz, restore bool) error {
		cmd, err := Plan(Options{Conn: mkConn("mysql"), File: file, Gzip: gz}, restore)
		if err != nil {
			t.Fatal(err)
		}
		return Run(context.Background(), cmd, func(string) {})
	}
	read := func(name string) string { b, _ := os.ReadFile(filepath.Join(dir, name)); return string(b) }
	for _, gz := range []bool{false, true} { // the backup, and back
		file := filepath.Join(dir, fmt.Sprint("own.sql", gz))
		if err := run(file, gz, false); err != nil {
			t.Fatal(err)
		}
		if got := read(filepath.Base(file)); !gz && got != want {
			t.Errorf("the backup has %.300q", got)
		}
		if err := run(file, gz, true); err != nil || read("got") != want {
			t.Errorf("gzip=%v: %v %.300q", gz, err, read("got"))
		}
	}
	// a file of mysqldump itself, or of an older manydb
	old := filepath.Join(dir, "old.sql")
	for _, head := range []string{"-- MySQL dump 10.13  Distrib 8.4.13\n", "/*M!999999\\- enable the sandbox mode */ \n-- MariaDB dump 10.19-11.4.14-MariaDB\n"} {
		os.WriteFile(old, []byte(head+in), 0o600)
		if err := run(old, false, true); err != nil || read("got") != head+want {
			t.Errorf("%q: %v %.300q", head, err, read("got"))
		}
	}
	// elsewhere a line can be a part of a value: nothing is changed, and a statement is refused
	os.WriteFile(old, []byte("INSERT INTO t VALUES ('\n"+alter+";\n');"), 0o600)
	if err := run(old, false, true); err != nil || !strings.Contains(read("got"), alter) {
		t.Errorf("a value: %v %q", err, read("got"))
	}
	os.WriteFile(old, []byte(alter+";\n"), 0o600)
	if err := run(old, false, true); err == nil || !strings.Contains(err.Error(), "it would write to b`x, not to d") {
		t.Errorf("a statement: %v", err)
	}
}

// #739: ClickHouse's and Redis's tools connect with the TLS of the connection, or not at all.
func TestClickHouseAndRedisToolsUseTLS(t *testing.T) {
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "redis-cli"), []byte("#!/bin/sh\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "new-cli"), []byte("#!/bin/sh\necho '  --no-verify-hostname'\n"), 0o755)
	os.WriteFile(filepath.Join(dir, "clickhouse-client"), []byte("#!/bin/sh\nfor a in \"$@\"; do case \"$a\" in --config-file=*) f=${a#*=}; ls -l \"$f\" | cut -c1-10; echo \"$f\"; cat \"$f\";; esac; done\n"), 0o755)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	const files = "<caConfig>c&amp;a.pem</caConfig><certificateFile>c.pem</certificateFile><privateKeyFile>k.pem</privateKeyFile>"
	xml := func(mode, name, own, files, handler string) string {
		return "<config><openSSL><client><verificationMode>" + mode + "</verificationMode><extendedVerification>" + name + "</extendedVerification><loadDefaultCAFile>" + own + "</loadDefaultCAFile>" + files +
			"<disableProtocols>sslv2,sslv3,tlsv1,tlsv1_1</disableProtocols><invalidCertificateHandler><name>" + handler + "CertificateHandler</name></invalidCertificateHandler></client></openSSL></config>"
	}
	const redisFiles = " --cacert c&a.pem --cert c.pem --key k.pem"
	for _, c := range []struct {
		mode                 string
		files                bool
		redis, click, refuse string // redis, refuse: of a redis-cli that does not check names
	}{
		{"", true, "", "", ""},
		{"disable", true, "", "", ""},
		{"prefer", true, "", "", ""}, // the session has no TLS then either
		{"require", false, " --tls --sni h --insecure", xml("none", "false", "true", "", "Accept"), ""},
		{"require", true, " --tls --sni h --insecure" + redisFiles, xml("none", "false", "false", files, "Accept"), ""},
		{"verify-ca", true, " --tls --sni h" + redisFiles, xml("strict", "false", "false", files, "Reject"), ""},
		{"verify-full", true, "", xml("strict", "true", "false", files, "Reject"), "this redis-cli does not check the name"},
		{"verify-identity", false, "", xml("strict", "true", "true", "", "Reject"), "this redis-cli does not check the name"},
	} {
		cn := mkConn("redis")
		cn.SSLMode = c.mode
		if c.files {
			cn.SSLCA, cn.SSLCert, cn.SSLKey = "c&a.pem", "c.pem", "k.pem"
		}
		cmd, err := Plan(Options{Conn: cn, File: filepath.Join(dir, "f")}, false)
		if c.refuse != "" {
			if err == nil || !strings.Contains(err.Error(), c.refuse) {
				t.Errorf("redis %+v: %v", c, err)
			}
		} else if err != nil || !strings.HasPrefix(strings.Join(cmd.Args[1:], " "), "-h h -p 1 --user u"+c.redis+" --rdb ") {
			t.Errorf("redis %+v: %v %v", c, cmd, err)
		}
		if c.mode == "verify-ca" || c.refuse != "" {
			cn.Tools = map[string]string{"redis-cli": filepath.Join(dir, "new-cli")}
			want := map[bool]string{true: " --no-verify-hostname"}[c.mode == "verify-ca"] + map[bool]string{true: redisFiles}[c.files]
			if cmd, err := Plan(Options{Conn: cn, File: filepath.Join(dir, "f")}, false); err != nil || !strings.Contains(strings.Join(cmd.Args, " "), " --tls --sni h"+want+" --rdb ") {
				t.Errorf("a new redis-cli %+v: %v %v", c, cmd, err)
			}
		}
		cn.Driver = "clickhouse"
		for _, restore := range []bool{false, true} {
			cmd, err := Plan(Options{Conn: cn, File: "f"}, restore)
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(cmd.Args, "--secure") != (c.click != "") {
				t.Errorf("clickhouse %+v: %v", c, cmd.Args)
			}
			var out []string
			if err := Run(context.Background(), cmd, func(l string) { out = append(out, l) }); err != nil {
				t.Fatal(err)
			}
			if c.click == "" {
				if len(out) != 0 {
					t.Errorf("clickhouse %+v: %q", c, out)
				}
				continue
			}
			if len(out) != 3 || out[0] != "-rw-------" || out[2] != c.click {
				t.Errorf("clickhouse %+v: %q", c, out)
			} else if _, err := os.Stat(out[1]); !os.IsNotExist(err) {
				t.Errorf("%s stays: %v", out[1], err)
			}
		}
	}
	for _, d := range []string{"redis", "clickhouse"} {
		cn := mkConn(d)
		cn.SSLMode, cn.SSLCert = "require", "c.pem"
		if _, err := Plan(Options{Conn: cn, File: "f"}, false); err == nil || !strings.Contains(err.Error(), "must be set together") {
			t.Errorf("%s, a certificate without its key: %v", d, err)
		}
		cn.SSLMode = "odd"
		if _, err := Plan(Options{Conn: cn, File: "f"}, false); err == nil || !strings.Contains(err.Error(), "unsupported ssl_mode") {
			t.Errorf("%s, an unknown mode: %v", d, err)
		}
	}
}

// The Format of the form is remembered from the file before: a script goes to psql all the same.
func TestPlanScriptWithTheFormatOfAnArchive(t *testing.T) {
	fakeTools(t, "pg_restore", "psql")
	tar := make([]byte, 512)
	copy(tar[257:], "ustar")
	for name, c := range map[string]struct{ text, tool string }{
		"a.sql":    {"--\n-- PostgreSQL database dump\n--\nselect 1;\n", "psql"},
		"b.bak":    {"select 1;", "psql"},
		"c.sql.gz": {"\x1f\x8b\x08\x00", "psql"},
		"d.bak":    {"PGDMP\x01\x10", "pg_restore"},
		"e.bak":    {string(tar), "pg_restore"},
		"f.dump":   {"PGDMP\x01\x10", "pg_restore"},
	} {
		file := filepath.Join(t.TempDir(), name)
		os.WriteFile(file, []byte(c.text), 0o600)
		cmd, err := Plan(Options{Conn: mkConn("postgres"), File: file, Format: "custom"}, true)
		if err != nil || filepath.Base(cmd.Args[0]) != c.tool {
			t.Errorf("%s: %v %v, want %s", name, cmd, err, c.tool)
		}
	}
}
