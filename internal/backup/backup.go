// Package backup builds and runs the command-line tools (pg_dump, mysqldump, ...) that back up and
// restore a database. The tools must be on PATH; secrets go through the environment or a URI that
// Display redacts, never a bare argument.
package backup

import (
	"bufio"
	"bytes"
	"cmp"
	"compress/gzip"
	"context"
	"encoding/binary"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/postgres"
	"manydb/internal/export"
	"manydb/internal/proc"
)

type Options struct {
	Conn                 config.Connection // Password already resolved
	Database             string
	File                 string // output (backup) or input (restore) path
	Gzip                 bool   // text formats: pg plain, mysql; mongo uses its own --gzip
	Format               string // pg: "plain" | "custom"; others: ""
	DataOnly, SchemaOnly bool   // where the tool supports it
	// NewDatabase, when set, is the restore target instead of Database. Plan does not create it: the UIs
	// run the statements of PlanNewDatabase first. Ignored for backups.
	NewDatabase string
	// Extra are free-form tool arguments, inserted after Plan's own flags (before any "--" / trailing file).
	// Only AllowedExtra entries are accepted (an entry like "-j 4" is split on spaces).
	Extra []string
	// Filename, when set, replaces the base name of File. With a "{" it is a pattern for export.Filename
	// ({connection} {database} {table}=database {tag} {date} {time}); otherwise it is used as is.
	Filename string
	Tag      string // value of {tag} in a Filename pattern
}

// Option is one common tool flag the UIs offer as a checkbox.
type Option struct{ Flag, Desc string }

// CommonOptions lists the usual extra flags for driver's dump (restore=false) or restore tool, for callers that
// have no file yet. A Postgres restore list is the union of pg_restore's and psql's flags; once the file is known
// use CommonOptionsFor, which lists only what the tool that will really run accepts.
func CommonOptions(driver string, restore bool) []Option {
	return CommonOptionsFor(driver, restore, "")
}

// archiveExt are the file extensions of a pg_dump custom / tar archive, which pg_restore reads (psql cannot).
var archiveExt = []string{".dump", ".tar", ".backup", ".pgdump", ".custom"}

// pgRestoreTool names the program a Postgres restore of filename runs: "pg_restore" for a custom-format
// request, an archive-looking name (.dump, .tar, ...) or a directory, "psql" for any other file (.sql, .sql.gz),
// and "" while there is no file name yet.
func pgRestoreTool(filename, format string) string {
	switch name := strings.TrimSuffix(strings.ToLower(filename), ".gz"); {
	case format == "custom":
		return "pg_restore"
	case filename == "":
		return ""
	default:
		for _, e := range archiveExt {
			if strings.HasSuffix(name, e) {
				return "pg_restore"
			}
		}
		if st, err := os.Stat(filename); err == nil && st.IsDir() {
			return "pg_restore"
		}
		return "psql"
	}
}

// CommonOptionsFor is CommonOptions narrowed to the tool that runs: for a Postgres restore, filename picks psql
// (a plain .sql / .sql.gz file) or pg_restore (.dump, .tar, a directory); a MySQL restore is the mysql client's
// flags, not mysqldump's. An empty filename gives the union for Postgres.
func CommonOptionsFor(driver string, restore bool, filename string) []Option {
	return CommonOptionsForFormat(driver, restore, filename, "")
}

// CommonOptionsForFormat is CommonOptionsFor for a dialog that also has the Postgres Format choice: "custom"
// means pg_restore whatever the file is called.
func CommonOptionsForFormat(driver string, restore bool, filename, format string) []Option {
	switch driver {
	case config.Postgres:
		if restore {
			pgr := []Option{{"--clean", "drop objects before recreating them"}, {"--if-exists", "with --clean, ignore missing objects"},
				{"--no-owner", "skip ownership changes"},
				{"-j 4", "restore with 4 parallel jobs"}}
			switch pgRestoreTool(filename, format) {
			case "psql":
				return []Option{{"--single-transaction", "run the whole file in one transaction"}}
			case "pg_restore":
				return pgr
			}
			return append(pgr, Option{"--single-transaction", "psql (plain .sql) only: one transaction"})
		}
		return []Option{
			{"--no-owner", "skip ownership commands"}, {"--no-privileges", "skip GRANT/REVOKE"}, {"--clean", "add DROP statements"},
			{"--if-exists", "with --clean, use IF EXISTS"}, {"--inserts", "INSERT statements instead of COPY"}}
	case config.MySQL, config.MariaDB:
		if restore { // the mysql client, not mysqldump
			return []Option{{"--force", "continue after SQL errors"}}
		}
		return []Option{{"--no-data", "schema only"}, {"--no-create-info", "data only"}, {"--single-transaction", "consistent snapshot (InnoDB)"},
			{"--routines", "include stored routines"}, {"--triggers", "include triggers"}, {"--events", "include events"},
			{"--skip-add-drop-table", "no DROP TABLE before CREATE"}}
	case config.Mongo:
		if restore {
			return []Option{{"--gzip", "archive is gzip-compressed"}, {"--drop", "drop collections before restoring"}, {"--oplogReplay", "replay the oplog"}}
		}
		return []Option{{"--gzip", "compress the archive"}, {"--oplog", "include the oplog for a point-in-time dump"}}
	}
	return nil
}

// safeExtra are value-less flags accepted beyond CommonOptions (matched exactly, never by prefix), per tool:
// the key is driver, with "/restore" appended for the restore tool.
var safeExtra = map[string][]string{
	config.Postgres:              {"--no-comments", "--no-tablespaces", "--no-acl", "--column-inserts", "--quote-all-identifiers", "--no-privileges"},
	config.Postgres + "/restore": {"--no-comments", "--no-tablespaces", "--no-acl", "--single-transaction", "--exit-on-error", "--no-privileges"},
	config.MySQL:                 {"--no-tablespaces", "--skip-lock-tables", "--skip-triggers", "--compact", "--hex-blob"},
	config.MariaDB:               {"--no-tablespaces", "--skip-lock-tables", "--skip-triggers", "--compact", "--hex-blob"},
	config.MySQL + "/restore":    {"--binary-mode"},
	config.MariaDB + "/restore":  {"--binary-mode"},
	config.Mongo:                 {},
}

// psqlExtra are the allowed flags a plain-SQL Postgres restore (psql) really takes; the rest are dropped.
var psqlExtra = map[string]bool{"--single-transaction": true}

// checkPsqlExtra refuses the (already allow-listed) extras psql does not take, naming the tool.
func checkPsqlExtra(extra []string) error {
	for i := 0; i < len(extra); i++ {
		if psqlExtra[extra[i]] {
			continue
		}
		f := extra[i]
		if f == "-j" && i+1 < len(extra) {
			f += " " + extra[i+1]
		}
		return fmt.Errorf("%s is not accepted by psql (a plain SQL restore); use the custom format for pg_restore options", f)
	}
	return nil
}

// AllowedExtraFor is AllowedExtra narrowed to the tool that runs, like CommonOptionsForFormat.
func AllowedExtraFor(driver string, restore bool, filename, format string) []string {
	if driver == config.Postgres && restore && pgRestoreTool(filename, format) == "psql" {
		return []string{"--single-transaction"}
	}
	return AllowedExtra(driver, restore)
}

// AllowedExtra is the exact allow-list of Options.Extra tokens for driver's dump or restore tool: the
// CommonOptions flags plus a few vetted ones, and "-j N" / "--jobs=N" (numeric N) for pg_restore.
// Anything else is refused by Plan, so no entry can redirect output (-f, -r, -L, --result-file), change the
// host or database (-d, --dbname, -h), run a command (-c) or read another config (--defaults-*).
func AllowedExtra(driver string, restore bool) []string {
	seen := map[string]bool{}
	var out []string
	add := func(f string) {
		if f != "" && !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	for _, o := range CommonOptions(driver, restore) {
		if f, _, spaced := strings.Cut(o.Flag, " "); !spaced {
			add(f)
		}
	}
	if driver == config.Postgres && restore {
		add("-j N")
		add("--jobs=N")
	}
	key := driver
	if restore {
		key += "/restore"
	}
	for _, f := range safeExtra[key] {
		add(f)
	}
	return out
}

func checkExtra(driver string, restore bool, extra []string) ([]string, error) {
	allowed := map[string]bool{}
	for _, f := range AllowedExtra(driver, restore) {
		allowed[f] = !strings.ContainsAny(f, " =") && f != "-j N"
	}
	jobsOK := driver == config.Postgres && restore
	numeric := func(s string) bool {
		n, err := strconv.Atoi(s)
		return err == nil && n >= 1 && n <= 64 && strconv.Itoa(n) == s
	}
	var toks []string
	for _, e := range extra {
		toks = append(toks, strings.Fields(e)...)
	}
	var out []string
	for i := 0; i < len(toks); i++ {
		a := toks[i]
		switch {
		case !strings.HasPrefix(a, "-"):
			return nil, fmt.Errorf("extra option %q must start with -", a)
		case jobsOK && a == "-j" && i+1 < len(toks) && numeric(toks[i+1]):
			out = append(out, a, toks[i+1])
			i++
		case jobsOK && strings.HasPrefix(a, "--jobs=") && numeric(a[len("--jobs="):]):
			out = append(out, a)
		case allowed[a]:
			out = append(out, a)
		default:
			return nil, fmt.Errorf("extra option %q is not allowed", a)
		}
	}
	return out, nil
}

type Tool struct {
	Name  string
	Path  string
	Found bool
}

// candidates are tried in order with exec.LookPath.
func candidates(driver string, restore bool) []string {
	switch driver {
	case config.Postgres:
		return []string{map[bool]string{false: "pg_dump", true: "pg_restore"}[restore]}
	case config.MySQL:
		return []string{map[bool]string{false: "mysqldump", true: "mysql"}[restore]}
	case config.MariaDB:
		return []string{map[bool]string{false: "mariadb-dump", true: "mariadb"}[restore], map[bool]string{false: "mysqldump", true: "mysql"}[restore]}
	case config.ClickHouse:
		return []string{"clickhouse-client"}
	case config.Mongo:
		return []string{map[bool]string{false: "mongodump", true: "mongorestore"}[restore]}
	case config.Redis:
		return []string{"redis-cli"}
	}
	return nil
}

// ToolFor names the executable a driver needs. For pg plain-SQL restore Plan uses psql instead of
// pg_restore (found separately).
func ToolFor(driver string, restore bool) Tool {
	return ToolForConn(config.Connection{Driver: driver}, restore)
}

// psqlTool is what a plain-SQL restore on PostgreSQL runs.
func psqlTool(cn config.Connection) Tool {
	if p := cn.Tools["psql"]; p != "" {
		_, err := os.Stat(p)
		return Tool{Name: "psql", Path: p, Found: err == nil}
	}
	p, err := exec.LookPath("psql")
	return Tool{Name: "psql", Path: p, Found: err == nil}
}

// ToolForConn is ToolFor honouring the connection's `tools` overrides (a path used instead of the PATH lookup).
func ToolForConn(cn config.Connection, restore bool) Tool {
	c := candidates(cn.Driver, restore)
	for _, n := range c {
		if p := cn.Tools[n]; p != "" {
			if _, err := os.Stat(p); err == nil {
				return Tool{Name: n, Path: p, Found: true}
			}
			return Tool{Name: n, Path: p}
		}
		if p, err := exec.LookPath(n); err == nil {
			return Tool{Name: n, Path: p, Found: true}
		}
	}
	if len(c) == 0 {
		return Tool{}
	}
	return Tool{Name: c[0]}
}

// host is where the session of a connection without a host goes; for PostgreSQL see postgres.Target.
func (o Options) host() string { return cmp.Or(o.Conn.Host, "localhost") }

func (o Options) port() string {
	if p := o.Conn.Port; p != 0 {
		return strconv.Itoa(p)
	}
	return strconv.Itoa(config.DefaultPort(o.Conn.Driver))
}

func (o Options) db() string {
	if o.Database != "" {
		return o.Database
	}
	return o.Conn.Database
}

// job is the file plumbing Plan attaches to a cmd; Run finishes it (gzip, .part rename, temp files).
// shortcut: entries live until Run, so a planned-but-never-run cmd leaks one small map entry.
type job struct {
	prep func(*exec.Cmd) (func(error) error, error) // opens files before Start; the returned func runs after Wait
	show string                                     // appended to Display
	note string                                     // first line of the job output (what Plan left out)
	safe func(context.Context) error                // asked before anything starts
	read func() (line func(string), end func(out func(string)) error)
}

// ErrPartly is the end of a restore whose tool reports success although a part of the file was not restored.
var ErrPartly = errors.New("not everything was restored")

// errNotRestored is the end of a restore that was refused before its tool was started.
var errNotRestored = errors.New("nothing was restored")

var (
	mongoCountRe = regexp.MustCompile(`\s(\d+) document\(s\) restored successfully\. (\d+) document\(s\) failed to restore`)
	mysqlErrorRe = regexp.MustCompile(`^ERROR \d+ (\([0-9A-Z]{5}\) )?at line \d+`)
)

// mongoCounts reads the last line of mongorestore, which ends with exit code 0 whatever it says.
func mongoCounts() (func(string), func(func(string)) error) {
	done, failed := "", ""
	return func(l string) {
			if m := mongoCountRe.FindStringSubmatch(l); m != nil {
				done, failed = m[1], m[2]
			}
		}, func(out func(string)) error {
			if failed != "" && failed != "0" {
				return fmt.Errorf("%w: %s documents went in, %s failed; a document whose _id is already there is not replaced", ErrPartly, done, failed)
			}
			if done == "0" {
				out("0 documents were restored: the file has none for this database")
			}
			return nil
		}
}

// mysqlErrors counts the statements that failed under --force, with which the client ends with exit code 0.
func mysqlErrors() (func(string), func(func(string)) error) {
	n := 0
	return func(l string) {
			if mysqlErrorRe.MatchString(l) {
				n++
			}
		}, func(func(string)) error {
			if n > 0 {
				return fmt.Errorf("%w: %d statement(s) of the file failed, the others ran", ErrPartly, n)
			}
			return nil
		}
}

var (
	jobsMu sync.Mutex
	jobs   = map[*exec.Cmd]*job{}
)

func attach(cmd *exec.Cmd, j *job) *exec.Cmd {
	jobsMu.Lock()
	jobs[cmd] = j
	jobsMu.Unlock()
	return cmd
}

// dump makes cmd write File+".part" (itself, or via stdout through gzip) and renames it on success.
// filter, when set, changes what it writes to stdout.
func dump(cmd *exec.Cmd, file string, viaStdout, gz bool, filter func(io.Reader) io.Reader) *exec.Cmd {
	part := file + ".part"
	return attach(cmd, &job{show: "> " + file, prep: func(c *exec.Cmd) (func(error) error, error) {
		var f *os.File
		var zw *gzip.Writer
		filtered := func() error { return nil } // waits for the filter
		if viaStdout {
			var err error
			if f, err = os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600); err != nil {
				return nil, err
			}
			c.Stdout = f
			if gz {
				zw = gzip.NewWriter(f)
				c.Stdout = zw
			}
			if filter != nil {
				pr, pw := io.Pipe()
				to, end := c.Stdout, make(chan error, 1)
				go func() {
					_, err := io.Copy(to, filter(pr))
					pr.CloseWithError(err) // a full disk stops the tool
					end <- err
				}()
				c.Stdout = pw
				filtered = func() error { pw.Close(); return <-end }
			}
		} else {
			// The tool writes the .part itself (pg_dump -f, mongodump --archive, redis-cli --rdb) and would create
			// it with the umask (0644): create it 0600 first, the tool truncates and keeps the mode.
			pf, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
			if err != nil {
				return nil, err
			}
			pf.Close()
		}
		return func(err error) error {
			if e := filtered(); e != nil { // says more than the tool that could not write
				err = e
			}
			if zw != nil {
				if e := zw.Close(); err == nil {
					err = e
				}
			}
			if f != nil {
				if e := f.Close(); err == nil {
					err = e
				}
			}
			if err == nil {
				err = os.Chmod(part, 0o600) // a dump is as sensitive as the data, whichever way it was written
			}
			if err == nil {
				err = os.Rename(part, file)
			}
			if err != nil {
				os.Remove(part)
			}
			return err
		}, nil
	}})
}

// load feeds cmd's stdin from file, gunzipped when gz and through filter when it is set.
func load(cmd *exec.Cmd, file string, gz bool, filter func(io.Reader) io.Reader) *exec.Cmd {
	return attach(cmd, &job{show: "< " + file, prep: func(c *exec.Cmd) (func(error) error, error) {
		f, err := os.Open(file)
		if err != nil {
			return nil, err
		}
		c.Stdin = f
		if gz {
			zr, err := gzip.NewReader(f)
			if err != nil {
				f.Close()
				return nil, err
			}
			c.Stdin = zr
		}
		if filter != nil {
			c.Stdin = filter(c.Stdin)
		}
		return func(err error) error { f.Close(); return err }, nil
	}})
}

var (
	mysqlDumpRe = regexp.MustCompile(`(?m)^-- (?:MySQL|MariaDB) dump `)
	alterOwnRe  = regexp.MustCompile("^ALTER DATABASE (?:`(?:[^`]|``)+`|\\w+) (CHARACTER SET \\w+ COLLATE \\w+ )(\\S+)$")
)

// ownDatabase leaves the name out of the ALTER DATABASE statements that mysqldump and mariadb-dump write, with the name of
// the dumped database, around a trigger, a routine or an event made under another collation. Without a name they are about
// the database that is open, so the file can go into any other one and touches no second one.
// It goes by lines, which is sure in the output of these programs only: they write a line end in a value as \n, and the text of
// a routine between two DELIMITER lines, with a delimiter of its own.
func ownDatabase(r io.Reader) io.Reader {
	return &ownReader{r: bufio.NewReaderSize(r, 64<<10), delim: ";", start: true}
}

// ownFile is ownDatabase for a file to restore: backups made before it was used, and those of the programs themselves.
func ownFile(r io.Reader) io.Reader {
	b := bufio.NewReaderSize(r, 64<<10)
	if head, _ := b.Peek(1 << 10); !mysqlDumpRe.Match(head) {
		return b
	}
	return ownDatabase(b)
}

type ownReader struct {
	r     *bufio.Reader
	delim string
	start bool   // the next part is the start of a line
	rest  []byte // read and not given out yet
	err   error
}

func (o *ownReader) Read(p []byte) (int, error) {
	for len(o.rest) == 0 {
		if o.err != nil {
			return 0, o.err
		}
		var part []byte
		part, o.err = o.r.ReadSlice('\n')
		if errors.Is(o.err, bufio.ErrBufferFull) { // a long line: no statement of ours
			o.err = nil
		}
		if o.start && len(part) > 0 && (part[0] == 'A' || part[0] == 'D') {
			part = o.line(part)
		}
		o.rest, o.start = part, len(part) > 0 && part[len(part)-1] == '\n'
	}
	n := copy(p, o.rest)
	o.rest = o.rest[n:]
	return n, nil
}

func (o *ownReader) line(l []byte) []byte {
	text := strings.TrimRight(string(l[:min(len(l), 1<<10)]), "\r\n")
	if d, ok := strings.CutPrefix(text, "DELIMITER "); ok {
		o.delim = strings.TrimSpace(d)
	} else if m := alterOwnRe.FindStringSubmatch(text); m != nil && m[2] == o.delim {
		return []byte("ALTER DATABASE " + m[1] + m[2] + string(l[len(text):]))
	}
	return l
}

// redirects are the variables with which a tool finds a server, a user or a database by itself. They are kept from it: what
// the connection says goes into the arguments, but PGHOSTADDR wins over -h, and the database of a PGSERVICE over PGDATABASE.
// PGOPTIONS and the PGSSL ones stay: the session reads them as well.
var redirects = map[string][]string{
	config.Postgres:   {"PGHOST", "PGHOSTADDR", "PGPORT", "PGUSER", "PGPASSWORD", "PGDATABASE", "PGSERVICE"},
	config.MySQL:      {"MYSQL_HOST", "MYSQL_TCP_PORT", "MYSQL_UNIX_PORT", "MYSQL_PWD"},
	config.MariaDB:    {"MYSQL_HOST", "MYSQL_TCP_PORT", "MYSQL_UNIX_PORT", "MYSQL_PWD"},
	config.Redis:      {"REDISCLI_AUTH"},
	config.ClickHouse: {"CLICKHOUSE_HOST", "CLICKHOUSE_USER", "CLICKHOUSE_PASSWORD", "CLICKHOUSE_DATABASE"},
}

func plain(o Options, env []string, name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool {
		k, _, _ := strings.Cut(kv, "=")
		return slices.ContainsFunc(redirects[o.Conn.Driver], func(r string) bool { return strings.EqualFold(k, r) })
	}), env...)
	return cmd
}

var sslModes = map[string]string{"disable": "DISABLED", "prefer": "PREFERRED", "require": "REQUIRED",
	"verify-ca": "VERIFY_CA", "verify-full": "VERIFY_IDENTITY", "verify-identity": "VERIFY_IDENTITY"}

// mariaSSL is the same for the MariaDB tools, which have no --ssl-mode.
// shortcut: they cannot check the certificate without the host name, so verify-ca checks both, and they fall back
// to plain text on a server without TLS unless they verify, so "require" relies on the connection having proved
// that the server has it.
var mariaSSL = map[string]string{"disable": "--skip-ssl", "prefer": "--skip-ssl-verify-server-cert", "require": "--ssl --skip-ssl-verify-server-cert",
	"verify-ca": "--ssl --ssl-verify-server-cert", "verify-full": "--ssl --ssl-verify-server-cert", "verify-identity": "--ssl --ssl-verify-server-cert"}

// addFile writes text to a temporary file and hands its name to the tool, after flag.
type addFile func(flag, pattern string, text []byte) error

// withFiles is inner for a tool that reads files made for this run only: files adds them, and they are gone when it ended.
func withFiles(inner *job, files func(addFile) error) *job {
	j := *inner
	j.prep = func(cm *exec.Cmd) (func(error) error, error) {
		fin := func(err error) error { return err }
		if inner.prep != nil {
			var err error
			if fin, err = inner.prep(cm); err != nil {
				return nil, err
			}
		}
		var temp []string
		done := func(err error) error {
			for _, f := range temp {
				os.Remove(f)
			}
			return fin(err)
		}
		if err := files(func(flag, pattern string, text []byte) error {
			f, err := os.CreateTemp("", pattern) // CreateTemp is 0600
			if err != nil {
				return err
			}
			temp = append(temp, f.Name())
			_, err = f.Write(text)
			if e := f.Close(); err == nil {
				err = e
			}
			cm.Args = append(cm.Args, flag+f.Name())
			return err
		}); err != nil {
			return nil, done(err)
		}
		return done, nil
	}
	return &j
}

// secure: ssl_mode asks for TLS, on an engine where prefer means none. The session of ClickHouse and Redis reads it so.
func secure(c config.Connection) (bool, error) {
	switch c.SSLMode {
	case "", "disable", "prefer":
		return false, nil
	case "require", "verify-ca", "verify-full", "verify-identity":
	default:
		return false, fmt.Errorf("unsupported ssl_mode %q", c.SSLMode)
	}
	if (c.SSLCert == "") != (c.SSLKey == "") {
		return false, errors.New("ssl_cert and ssl_key must be set together")
	}
	return true, nil
}

// redisTLS are the arguments with which redis-cli connects as the session does.
func redisTLS(c config.Connection, t Tool) ([]string, error) {
	on, err := secure(c)
	if err != nil || !on {
		return nil, err
	}
	args := []string{"--tls"}
	if c.Host != "" && net.ParseIP(c.Host) == nil {
		args = append(args, "--sni", c.Host)
	}
	switch c.SSLMode {
	case "require":
		args = append(args, "--insecure")
	default: // an old redis-cli never checks the name in the certificate, a new one does unless it is told not to
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, t.Path, "--help")
		cmd.WaitDelay = time.Second
		help, _ := cmd.CombinedOutput()
		named := bytes.Contains(help, []byte("--no-verify-hostname"))
		if c.SSLMode == "verify-ca" && named {
			args = append(args, "--no-verify-hostname")
		} else if c.SSLMode != "verify-ca" && !named {
			return nil, fmt.Errorf("this redis-cli does not check the name in the server's certificate, as ssl_mode %s asks for: use a newer one, or verify-ca, which checks everything else", c.SSLMode)
		}
	}
	for _, f := range [][2]string{{"--cacert", c.SSLCA}, {"--cert", c.SSLCert}, {"--key", c.SSLKey}} {
		if f[1] != "" {
			args = append(args, f[0], f[1])
		}
	}
	return args, nil
}

// clickhouseTLS is a configuration with which clickhouse-client checks the server as the session does. Only a file can name
// the CA and the client certificate.
func clickhouseTLS(c config.Connection) []byte {
	var b bytes.Buffer
	tag := func(name, value string) {
		b.WriteString("<" + name + ">")
		xml.EscapeText(&b, []byte(value))
		b.WriteString("</" + name + ">")
	}
	b.WriteString("<config><openSSL><client>")
	mode, handler := "strict", "RejectCertificateHandler"
	if c.SSLMode == "require" {
		mode, handler = "none", "AcceptCertificateHandler"
	}
	tag("verificationMode", mode)
	tag("extendedVerification", strconv.FormatBool(c.SSLMode == "verify-full" || c.SSLMode == "verify-identity")) // the host name
	tag("loadDefaultCAFile", strconv.FormatBool(c.SSLCA == ""))
	for _, f := range [][2]string{{"caConfig", c.SSLCA}, {"certificateFile", c.SSLCert}, {"privateKeyFile", c.SSLKey}} {
		if f[1] != "" {
			tag(f[0], f[1])
		}
	}
	tag("disableProtocols", "sslv2,sslv3,tlsv1,tlsv1_1")
	b.WriteString("<invalidCertificateHandler>")
	tag("name", handler)
	b.WriteString("</invalidCertificateHandler></client></openSSL></config>\n")
	return b.Bytes()
}

// mongoTLS are the arguments with which mongodump and mongorestore connect as the session does: without TLS unless ssl_mode
// asks for it. A certificate and a key in two files are joined when the tool runs.
// shortcut: the tools cannot leave out the host name alone (their --sslAllowInvalidHostnames checks nothing at all), so
// verify-ca checks both.
func mongoTLS(c config.Connection) ([]string, error) {
	args := []string{"--ssl"}
	switch c.SSLMode {
	case "", "disable", "prefer":
		return nil, nil
	case "require":
		args = append(args, "--tlsInsecure")
	case "verify-ca", "verify-full", "verify-identity":
	default:
		return nil, fmt.Errorf("unsupported ssl_mode %q", c.SSLMode)
	}
	if c.SSLCA != "" {
		args = append(args, "--sslCAFile="+c.SSLCA)
	}
	switch {
	case (c.SSLCert == "") != (c.SSLKey == ""):
		return nil, errors.New("ssl_cert and ssl_key must be set together")
	case c.SSLCert != "" && c.SSLCert == c.SSLKey:
		args = append(args, "--sslPEMKeyFile="+c.SSLCert)
	}
	return args, nil
}

// mariaTool: the program is MariaDB's. The name does not say it: many systems install MariaDB's as mysqldump.
func mariaTool(t Tool) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, t.Path, "--version")
	cmd.WaitDelay = time.Second
	if out, err := cmd.Output(); proc.Exited(err) == nil && strings.TrimSpace(string(out)) != "" {
		return strings.Contains(string(out), "MariaDB")
	}
	return strings.HasPrefix(t.Name, "mariadb")
}

// OutputPath is the file Plan reads (restore) or writes (backup) once Filename is applied.
func OutputPath(o Options) string {
	if o.Filename == "" {
		return o.File
	}
	name := o.Filename
	if strings.Contains(name, "{") {
		name = export.Filename(name, map[string]string{"connection": o.Conn.Name, "database": o.db(), "table": o.db(), "tag": o.Tag})
	}
	name = filepath.Base(name)
	if o.File == "" {
		return name
	}
	return filepath.Join(filepath.Dir(o.File), name)
}

// ErrRedisRestore: the server reads its dump when it starts, and nothing can be sent to it.
var ErrRedisRestore = errors.New("redis restore: stop the server and copy the RDB file into its data directory")

// ErrTunnel refuses a connection the tools cannot use: they dial on their own, so "localhost" would be this machine.
// shortcut: the tools are not sent through the tunnel; open it on a loopback port and pass that address to lift this.
var ErrTunnel = errors.New("backup and restore do not go through an SSH tunnel or a SOCKS proxy yet: the tool would connect from this machine, maybe to another server. Run it on a machine that reaches the database directly")

// CheckRoute returns ErrTunnel when conn is reached through an SSH tunnel or a SOCKS proxy.
func CheckRoute(conn config.Connection) error {
	if conn.SocksProxy != "" || conn.SSH != nil && conn.SSH.Host != "" {
		return ErrTunnel
	}
	return nil
}

// Plan builds the command; the caller runs it with Run.
func Plan(o Options, restore bool) (*exec.Cmd, error) {
	if err := CheckRoute(o.Conn); err != nil {
		return nil, err
	}
	extra, err := checkExtra(o.Conn.Driver, restore, o.Extra)
	if err != nil {
		return nil, err
	}
	o.File = OutputPath(o)
	if restore {
		if o, err = byFile(o); err != nil {
			return nil, err
		}
	}
	if restore && o.Conn.Driver == config.Postgres && o.Format != "custom" { // plain SQL goes to psql, which takes few of pg_restore's flags
		if err := checkPsqlExtra(extra); err != nil {
			return nil, err
		}
	}
	cmd, err := plan(o, restore)
	if err != nil {
		return nil, err
	}
	if restore {
		checked := o
		checked.Filename = "" // File has it
		jobsMu.Lock()
		if jobs[cmd] == nil {
			jobs[cmd] = &job{}
		}
		jobs[cmd].safe = func(ctx context.Context) error { return CheckFile(ctx, checked) }
		jobsMu.Unlock()
	}
	if len(extra) == 0 {
		return cmd, nil
	}
	psql := restore && o.Conn.Driver == config.Postgres && o.Format != "custom"
	at := len(cmd.Args)
	if psql {
		for i, a := range cmd.Args {
			if a == "-f" {
				at = i
				break
			}
		}
	}
	for i, a := range cmd.Args {
		if a == "--" {
			at = i
			break
		}
	}
	if at == len(cmd.Args) && restore && o.Conn.Driver == config.Postgres && o.Format == "custom" {
		at-- // pg_restore ends with the archive file
	}
	args := append(append(append([]string(nil), cmd.Args[:at]...), extra...), cmd.Args[at:]...)
	cmd.Args = args
	return cmd, nil
}

// byFile settles the format and gzip of a restore: the file itself says what it is, whatever its name and the ticks say.
func byFile(o Options) (Options, error) {
	if o.Conn.Driver == config.ClickHouse { // a name on the server's disk
		return o, nil
	}
	archive, text, gz, err := sniff(o.File)
	if err != nil {
		return o, err
	}
	if o.Conn.Driver != config.Mongo { // shortcut: mongorestore is told what the tick says
		o.Gzip = gz
	}
	if o.Conn.Driver == config.Postgres && o.Format != "custom" && (archive || pgRestoreTool(o.File, "") == "pg_restore") {
		o.Format = "custom" // a .dump / .tar archive or a directory: psql cannot read it
	}
	if text && pgRestoreTool(o.File, "") != "pg_restore" {
		o.Format = "" // the format is remembered from another file, and pg_restore cannot read a script
	}
	return o, nil
}

// ToolForPlan is the program Plan runs for o: a PostgreSQL restore takes psql or pg_restore, by the file.
// The error is about the file.
func ToolForPlan(o Options, restore bool) (Tool, error) {
	if restore {
		o, err := byFile(o)
		if err != nil {
			return Tool{}, err
		}
		if o.Conn.Driver == config.Postgres && o.Format != "custom" {
			return psqlTool(o.Conn), nil
		}
	}
	return ToolForConn(o.Conn, restore), nil
}

// Ended is the error of a run in words that say what it left behind. err is what Run returned for cmd.
func Ended(ctx context.Context, cmd *exec.Cmd, restore bool, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrPartly) || errors.Is(err, errNotRestored) { // says it already
		return err
	}
	left := "no file was written"
	if restore {
		left = "what it restored before that stays in the database"
		if slices.Contains(cmd.Args, "--single-transaction") || slices.Contains(cmd.Args, "-1") {
			left = "it ran in one transaction, so nothing was restored"
		}
	}
	if ctx.Err() != nil {
		return fmt.Errorf("stopped (%s)", left)
	}
	return fmt.Errorf("%w (%s)", err, left)
}

// sniff looks at the first bytes of a file to restore: a pg_dump archive (custom or tar), a text, or gzip. An empty file is refused, because
// the tools report success for it. A folder, or a file that cannot be read here, is left to the tool.
func sniff(file string) (archive, text, gz bool, err error) {
	st, err := os.Stat(file)
	if err != nil || !st.Mode().IsRegular() {
		return false, false, false, nil
	}
	if st.Size() == 0 {
		return false, false, false, fmt.Errorf("%s is empty: there is nothing to restore", filepath.Base(file))
	}
	f, err := os.Open(file)
	if err != nil {
		return false, false, false, err
	}
	defer f.Close()
	head := make([]byte, 262)
	n, _ := io.ReadFull(f, head)
	head = head[:n]
	archive, gz = bytes.HasPrefix(head, []byte("PGDMP")) || bytes.HasSuffix(head, []byte("ustar")) && n == 262, bytes.HasPrefix(head, []byte{0x1f, 0x8b})
	return archive, !archive && !bytes.Contains(head, []byte{0}) || gz, gz, nil // pg_restore reads no gzip file, so what is in one is a script
}

// archiveDatabases names the databases in a mongodump archive, from the list of collections at its start. ok is false
// for a file that is no archive or cannot be read here: mongorestore says what is wrong with it.
func archiveDatabases(file string) (names []string, ok bool) {
	st, err := os.Stat(file)
	if err != nil || !st.Mode().IsRegular() {
		return nil, false
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	r := bufio.NewReader(f)
	if head, _ := r.Peek(2); string(head) == "\x1f\x8b" {
		zr, err := gzip.NewReader(r)
		if err != nil {
			return nil, false
		}
		r = bufio.NewReader(zr)
	}
	var word [4]byte
	if _, err := io.ReadFull(r, word[:]); err != nil || binary.LittleEndian.Uint32(word[:]) != 0x8199e26d {
		return nil, false
	}
	for i := 0; ; i++ { // a header, one document per collection, and -1
		if head, err := r.Peek(4); err != nil {
			return nil, false
		} else if n := binary.LittleEndian.Uint32(head); n == 0xffffffff {
			return names, i > 0
		} else if n > 64<<20 { // no such document: the file is damaged
			return nil, false
		}
		doc, err := bson.ReadDocument(r)
		if err != nil {
			return nil, false
		}
		// the oplog of a dump of the whole server has no database
		if n, _ := doc.Lookup("db").StringValueOK(); i > 0 && n != "" && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
}

// fromDatabase is the database of the archive that goes into the database into under that other name; "" when the
// archive has one of the same name, or cannot be read here.
func fromDatabase(file, into string) (string, error) {
	names, ok := archiveDatabases(file)
	switch base := filepath.Base(file); {
	case !ok || slices.Contains(names, into):
		return "", nil
	case len(names) == 0:
		return "", fmt.Errorf("%s holds no collection: there is nothing to restore", base)
	case len(names) == 1:
		return names[0], nil
	default:
		slices.Sort(names)
		return "", fmt.Errorf("%s holds the databases %s, and none called %s: open the one to restore", base, listed(names), into)
	}
}

// intoNewDatabase is the database of the archive that goes into a new one. Of several it is the one that has the name of the
// open database: all of them in one place would be a mix. "" when the archive cannot be read here.
func intoNewDatabase(file, open string) (from string, several bool, err error) {
	names, ok := archiveDatabases(file)
	switch base := filepath.Base(file); {
	case !ok:
		return "", false, nil
	case len(names) == 0:
		return "", false, fmt.Errorf("%s holds no collection: there is nothing to restore", base)
	case len(names) == 1:
		return names[0], false, nil
	case slices.Contains(names, open) && !strings.ContainsAny(open, "$*\\"): // these mean something in --nsFrom
		return open, true, nil
	default:
		slices.Sort(names)
		return "", true, fmt.Errorf("%s holds the databases %s, and only one of them can go into a new database: open the database that has the name of the one to restore", base, listed(names))
	}
}

func listed(names []string) string {
	if n := len(names); n > 10 {
		names = append(names[:10:10], fmt.Sprintf("%d more", n-10))
	}
	return strings.Join(names, ", ")
}

// CheckFile refuses to restore a SQL file that chooses its own database, when that is not the one the restore is for: a
// dump made with mysqldump --databases or pg_dump -C goes where its USE or \connect says, and replaces the tables there.
// It reads the whole file, so the UIs call it off their loop, before they ask. Run does it too.
func CheckFile(ctx context.Context, o Options) error {
	o.File = OutputPath(o)
	o, err := byFile(o)
	if err != nil {
		return err
	}
	dialect, program := "mysql", "mysql"
	switch o.Conn.Driver {
	case config.MySQL, config.MariaDB:
	case config.Postgres:
		if o.Format == "custom" { // pg_restore leaves the database of an archive out unless it is told --create
			return nil
		}
		dialect, program = "postgres", "psql"
	default:
		return nil
	}
	into := o.db()
	if o.NewDatabase != "" {
		into = o.NewDatabase
	}
	names, err := namedDatabases(ctx, o.File, dialect, o.Gzip)
	if err != nil {
		return fmt.Errorf("%s: %w", filepath.Base(o.File), err)
	}
	other := slices.DeleteFunc(slices.Clone(names), func(n string) bool { return n == into })
	if len(other) == 0 {
		return nil
	}
	hint := "To restore it as it is, run it with the " + program + " program yourself."
	if dialect == "mysql" && len(names) == 1 {
		hint = "To restore it there, open " + names[0] + ", or give that name as the new database."
	}
	not := "not"
	if len(other) < len(names) {
		not = "not only"
	}
	return fmt.Errorf("%s chooses its own database: it would write to %s, %s to %s. %s", filepath.Base(o.File), listed(other), not, cmp.Or(into, "the open connection"), hint)
}

// lastNamed is the answer for the file that was read last: a restore asks when it is planned and when it runs.
var lastNamed struct {
	sync.Mutex
	file  string // with the size and the time of the last change
	names []string
}

func namedDatabases(ctx context.Context, file, dialect string, gz bool) ([]string, error) {
	st, err := os.Stat(file)
	if err != nil || !st.Mode().IsRegular() { // the tool says what is wrong with it
		return nil, nil
	}
	key := fmt.Sprint(dialect, " ", st.Size(), " ", st.ModTime().UnixNano(), " ", file)
	lastNamed.Lock()
	known, names := lastNamed.file == key, lastNamed.names
	lastNamed.Unlock()
	if known {
		return names, nil
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var r io.Reader = f
	if gz {
		if r, err = gzip.NewReader(f); err != nil {
			return nil, err
		}
	}
	if dialect == "mysql" {
		r = ownFile(r) // as the program gets it
	}
	if names, err = db.NamedDatabases(ctx, r, dialect); err != nil {
		return nil, err
	}
	lastNamed.Lock()
	lastNamed.file, lastNamed.names = key, names
	lastNamed.Unlock()
	return names, nil
}

// PlanNewDatabase is what has to run before a restore into the new database name. Nothing on MongoDB, where mongorestore
// makes it; there a name that is taken is refused here, as CREATE DATABASE does on the other engines.
func PlanNewDatabase(ctx context.Context, sess db.Session, driver, name string, opts map[string]string) ([]db.Statement, error) {
	if driver != config.Mongo {
		return sess.PlanAdmin(db.OpCreateDatabase, db.ObjRef{Name: name}, opts)
	}
	have, err := sess.Databases(ctx)
	if err != nil {
		return nil, err
	}
	for _, d := range have {
		if strings.EqualFold(d, name) { // MongoDB takes no two names that differ only in case
			return nil, fmt.Errorf("the database %s is already there: give the name of a new one", d)
		}
	}
	return nil, nil
}

func plan(o Options, restore bool) (*exec.Cmd, error) {
	open := o.db()
	if restore && o.NewDatabase != "" {
		o.Database = o.NewDatabase
	}
	c, d := o.Conn, o.db()
	if o.File == "" && c.Driver != config.ClickHouse {
		return nil, errors.New("backup needs a file")
	}
	if strings.HasPrefix(o.File, "-") {
		return nil, errors.New("file name must not start with -")
	}
	if o.DataOnly && o.SchemaOnly {
		return nil, errors.New("data-only and schema-only exclude each other")
	}
	tool := ToolForConn(c, restore)
	if restore && c.Driver == config.Postgres && o.Format != "custom" { // Plan has settled the format
		tool = psqlTool(c)
	}
	if tool.Name == "" {
		return nil, fmt.Errorf("backup is not supported for %s", c.Driver)
	}
	if !tool.Found {
		return nil, fmt.Errorf("%s not found (on PATH or at its configured path)", tool.Name)
	}
	switch c.Driver {
	case config.Postgres:
		env := []string{"PGPASSWORD=" + c.Password, "PGDATABASE=" + d} // env, not -d: -d parses "host=..." as a conninfo
		// the session takes the TLS settings from the options, too
		if m := cmp.Or(c.SSLMode, c.Options["sslmode"]); m != "" {
			env = append(env, "PGSSLMODE="+strings.Replace(m, "verify-identity", "verify-full", 1))
		}
		for _, f := range [][2]string{{"PGSSLROOTCERT=", cmp.Or(c.SSLCA, c.Options["sslrootcert"])}, {"PGSSLCERT=", cmp.Or(c.SSLCert, c.Options["sslcert"])}, {"PGSSLKEY=", cmp.Or(c.SSLKey, c.Options["sslkey"])}} {
			if f[1] != "" {
				env = append(env, f[0]+f[1])
			}
		}
		if a := c.Options["target_session_attrs"]; a != "" { // which of several hosts
			env = append(env, "PGTARGETSESSIONATTRS="+a)
		}
		host, port, user, err := postgres.Target(c)
		if err != nil {
			return nil, err
		}
		conn := []string{"-h", host, "-p", port, "-U", user}
		scope := map[bool][]string{true: {"-a"}, false: nil}[o.DataOnly]
		if o.SchemaOnly {
			scope = []string{"-s"}
		}
		if !restore {
			f := "p"
			if o.Format == "custom" {
				f = "c"
			}
			args := append(append(conn, scope...), "-F", f, "-f", o.File+".part")
			if o.Gzip && f == "p" {
				args = append(args, "-Z", "6") // plain-format compression needs pg_dump 16+
			}
			return dump(plain(o, env, tool.Path, args...), o.File, false, false, nil), nil
		}
		if o.Format == "custom" {
			conn = append(conn, "-d", "dbname='"+strings.NewReplacer(`\`, `\\`, "'", `\'`).Replace(d)+"'") // pg_restore without -d prints the script instead of restoring
			return plain(o, env, tool.Path, append(append(conn, scope...), o.File)...), nil
		}
		// -X: the user's psqlrc can move to another database, or turn AUTOCOMMIT off
		args := append(append([]string{"-X"}, conn...), "-v", "ON_ERROR_STOP=1")
		if o.Gzip {
			return load(plain(o, env, tool.Path, args...), o.File, true, nil), nil
		}
		return plain(o, env, tool.Path, append(args, "-f", o.File)...), nil
	case config.MySQL, config.MariaDB:
		env := []string{"MYSQL_PWD=" + c.Password}
		// without --protocol MySQL's tools take localhost for the socket of this machine and ignore the port
		args := []string{"--protocol=TCP", "-h", o.host(), "-P", o.port(), "-u", c.User}
		if m := c.SSLMode; m != "" {
			modes, sep := sslModes, "--ssl-mode="
			if mariaTool(tool) {
				modes, sep = mariaSSL, ""
			}
			v, ok := modes[m]
			if !ok {
				return nil, fmt.Errorf("unsupported ssl_mode %q", m)
			}
			for _, a := range strings.Fields(v) {
				args = append(args, sep+a)
			}
			for _, f := range [][2]string{{"--ssl-ca=", c.SSLCA}, {"--ssl-cert=", c.SSLCert}, {"--ssl-key=", c.SSLKey}} {
				if f[1] != "" && m != "disable" { // without the CA the tool would check against its own list, not the connection's
					args = append(args, f[0]+f[1])
				}
			}
		}
		if !restore {
			if o.DataOnly {
				args = append(args, "--no-create-info")
			}
			if o.SchemaOnly {
				args = append(args, "--no-data")
			}
			args = append(args, "--single-transaction", "--routines", "--events", "--", d)
			return dump(plain(o, env, tool.Path, args...), o.File, true, o.Gzip, ownDatabase), nil
		}
		// shortcut: data-only/schema-only cannot filter a restore; they are ignored here.
		cmd := load(plain(o, env, tool.Path, append(args, "--", d)...), o.File, o.Gzip, ownFile)
		jobsMu.Lock()
		jobs[cmd].read = mysqlErrors
		jobsMu.Unlock()
		return cmd, nil
	case config.Mongo:
		u := url.URL{Scheme: "mongodb", Host: net.JoinHostPort(o.host(), o.port()), Path: "/" + d}
		as := c.Options["authSource"]
		if c.User != "" {
			u.User = url.User(c.User)
			if as == "" { // where the session logs in; without it the tools take the database of the path
				as = "admin"
			}
		}
		if as != "" {
			u.RawQuery = url.Values{"authSource": {as}}.Encode()
		}
		var rename, only []string
		from, note := "", ""
		if restore && o.NewDatabase != "" {
			one, several, err := intoNewDatabase(o.File, open)
			if err != nil {
				return nil, err
			}
			if from = "$db$"; several {
				from, only = one, []string{"--nsInclude=" + one + ".*"} // the others would go where they came from
				note = fmt.Sprintf("The file holds several databases: only the collections of %s go into %s.", one, d)
			}
		} else if restore && d != "" {
			var err error
			if from, err = fromDatabase(o.File, d); err != nil {
				return nil, err
			}
			if from != "" {
				note = fmt.Sprintf("The file holds the database %s: its collections go into %s.", from, d)
			}
			if strings.ContainsAny(from, "$*\\") { // these mean something in --nsFrom
				from = "$db$"
			}
		}
		if from != "" {
			if strings.ContainsAny(d, "/\\. \"$*\x00") {
				return nil, fmt.Errorf("%q cannot be the name of a MongoDB database", d)
			}
			u.Path = "/" // a database there is a filter: only what the archive has under that name would be restored
			rename = append(only, "--nsFrom="+from+".$coll$", "--nsTo="+d+".$coll$")
		}
		secure, err := mongoTLS(c)
		if err != nil {
			return nil, err
		}
		args := append(append([]string{"--uri=" + u.String()}, secure...), rename...)
		if restore {
			args = append(args, "--archive="+o.File)
		} else {
			args = append(args, "--archive="+o.File+".part")
		}
		if o.Gzip {
			args = append(args, "--gzip")
		}
		cmd := plain(o, nil, tool.Path, args...)
		files := func(add addFile) error { // password via a 0600 --config file, not argv
			if c.Password != "" {
				if err := add("--config=", "manydb-mongo-*.yaml", []byte("password: "+strconv.Quote(c.Password)+"\n")); err != nil {
					return err
				}
			}
			if len(secure) == 0 || c.SSLCert == "" || c.SSLCert == c.SSLKey {
				return nil
			}
			cert, err := os.ReadFile(c.SSLCert) // the tools want both in one file
			if err != nil {
				return fmt.Errorf("ssl_cert: %w", err)
			}
			key, err := os.ReadFile(c.SSLKey)
			if err != nil {
				return fmt.Errorf("ssl_key: %w", err)
			}
			return add("--sslPEMKeyFile=", "manydb-mongo-*.pem", slices.Concat(cert, []byte("\n"), key))
		}
		if restore {
			return attach(cmd, withFiles(&job{note: note, read: mongoCounts}, files)), nil
		}
		dump(cmd, o.File, false, false, nil)
		jobsMu.Lock()
		jobs[cmd] = withFiles(jobs[cmd], files)
		jobsMu.Unlock()
		return cmd, nil
	case config.Redis:
		if restore {
			return nil, ErrRedisRestore
		}
		args := []string{"-h", o.host(), "-p", o.port()}
		if c.User != "" {
			args = append(args, "--user", c.User)
		}
		tls, err := redisTLS(c, tool)
		if err != nil {
			return nil, err
		}
		args = append(args, tls...)
		var env []string
		if c.Password != "" { // an empty one is sent, too, and refused
			env = []string{"REDISCLI_AUTH=" + c.Password}
		}
		return dump(plain(o, env, tool.Path, append(args, "--rdb", o.File+".part")...), o.File, false, false, nil), nil
	case config.ClickHouse:
		// shortcut: server-side BACKUP/RESTORE to a disk named "backups" in the server config; File is the
		// name on that disk, not a local path. Upgrade to a client-side dump if servers lack the disk.
		verb, prep := "BACKUP", "TO"
		if restore {
			verb, prep = "RESTORE", "FROM"
		}
		q := fmt.Sprintf("%s DATABASE %s %s Disk('backups', %s)", verb, db.ClickHouse.Quote(d), prep, db.ClickHouse.Literal(o.File))
		args := []string{"--host", o.host(), "--port", o.port(), "--query", q, "--user", cmp.Or(c.User, "default")}
		tls, err := secure(c)
		if err != nil {
			return nil, err
		}
		if tls {
			args = append(args, "--secure")
		}
		cmd := plain(o, []string{"CLICKHOUSE_PASSWORD=" + c.Password}, tool.Path, args...)
		if tls {
			attach(cmd, withFiles(&job{}, func(add addFile) error { return add("--config-file=", "manydb-clickhouse-*.xml", clickhouseTLS(c)) }))
		}
		return cmd, nil
	}
	return nil, fmt.Errorf("backup is not supported for %s", c.Driver)
}

// Run starts cmd and sends each line of its combined output to out; cancelling ctx kills it.
// It finishes the file plumbing Plan attached (gzip, .part rename, temp files).
// The exit code of the tool decides whether it worked, not how much it printed or how long that took to read. out is called
// from one goroutine at a time and must not wait for a screen: give it Output.Add.
func Run(ctx context.Context, cmd *exec.Cmd, out func(line string)) error {
	jobsMu.Lock()
	j := jobs[cmd]
	delete(jobs, cmd)
	jobsMu.Unlock()
	if j != nil && j.safe != nil {
		if err := j.safe(ctx); err != nil {
			if ctx.Err() != nil {
				err = ctx.Err()
			}
			return fmt.Errorf("%w: %w", errNotRestored, err)
		}
	}
	if j != nil && j.note != "" {
		out(j.note)
	}
	line, ended := out, func(func(string)) error { return nil }
	if j != nil && j.read != nil {
		see, end := j.read()
		line, ended = func(l string) { see(l); out(l) }, end
	}
	r, w, err := os.Pipe()
	if err != nil {
		return err
	}
	cmd.Stdout, cmd.Stderr = w, w
	inOwnGroup(cmd)
	fin := func(err error) error { return err }
	if j != nil && j.prep != nil {
		if fin, err = j.prep(cmd); err != nil {
			r.Close()
			w.Close()
			return err
		}
	}
	// What os/exec still copies itself is the file to restore, or a dump on its way through gzip. A child of the tool may hold
	// those pipes open after it has ended. The end of a dump gets time to reach a slow disk.
	_, direct := cmd.Stdout.(*os.File)
	if cmd.WaitDelay = time.Second; !direct {
		cmd.WaitDelay = 30 * time.Second
	}
	err = cmd.Start()
	w.Close() // the tool has its own
	if err != nil {
		r.Close()
		return fin(err)
	}
	drained := drain(r, line)
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			killGroup(cmd)
		case <-done:
		}
	}()
	err = cmd.Wait()
	drained()
	close(done)
	if direct {
		err = proc.Exited(err)
	} else if errors.Is(err, exec.ErrWaitDelay) {
		err = errors.New("the tool has ended, but the end of its output did not come")
	}
	if err != nil && ctx.Err() != nil { // a tool that was done before the cancel reached it has done its work
		fin(ctx.Err())
		return ctx.Err()
	}
	if err = fin(err); err != nil {
		return err
	}
	return ended(out)
}

var uriPass = regexp.MustCompile(`(://[^:/@\s]*):[^@\s]*@`)

// Display is the command line for a confirm dialog; URI passwords are replaced (the rest travel in env).
func Display(cmd *exec.Cmd) string {
	parts := make([]string, len(cmd.Args))
	for i, a := range cmd.Args {
		a = uriPass.ReplaceAllString(a, "$1:***@")
		if a == "" || strings.ContainsAny(a, " \t\"'$<>|;&()") {
			a = "'" + strings.ReplaceAll(a, "'", `'\''`) + "'"
		}
		parts[i] = a
	}
	jobsMu.Lock()
	defer jobsMu.Unlock()
	if j := jobs[cmd]; j != nil && j.show != "" {
		parts = append(parts, j.show)
	}
	return strings.Join(parts, " ")
}
