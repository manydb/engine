package all

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/mariadb"
	_ "manydb/internal/db/mssql"
	_ "manydb/internal/db/mysql"
	_ "manydb/internal/db/postgres"
	_ "manydb/internal/db/sqlite"
)

const cursorRows = 200_000 // about 60 MB: far more than any socket buffer, so the server really waits mid-statement

type cursorEnv struct {
	open  func() db.Session // a new session of the same connection
	alien func() db.Session // the same database under another name: like another program, its writes do not close our cursors
	now   string            // an expression that is constant within one statement and differs between two; "" = none
	alter string            // a structure change of table %s
}

// cursorEnvs are the engines with cursors: SQLite always, the servers named by MANYDB_TEST_CURSOR_URLS (comma
// separated; SQL Server: a database with READ_COMMITTED_SNAPSHOT on) with MANYDB_INTEGRATION=1.
func cursorEnvs(t *testing.T) map[string]cursorEnv {
	t.Helper()
	open := func(c config.Connection) func() db.Session {
		return func() db.Session {
			d, err := db.Lookup(c.Driver)
			if err != nil {
				t.Fatal(err)
			}
			s, err := d.Open(context.Background(), c, nil)
			if err != nil {
				t.Fatalf("%s: %v", c.Driver, err)
			}
			t.Cleanup(func() { s.Close() })
			return s
		}
	}
	dir := t.TempDir()
	lite := func(path string) func() db.Session {
		return open(config.Connection{Name: "c", Driver: config.SQLite, Database: path, Bootstrap: []string{"PRAGMA journal_mode=WAL"}})
	}
	envs := map[string]cursorEnv{"sqlite": {open: lite(filepath.Join(dir, "c.db")), alien: lite(dir + "/./c.db"), alter: "ALTER TABLE %s ADD COLUMN extra int"}}
	if os.Getenv("MANYDB_INTEGRATION") == "1" {
		for _, u := range strings.Split(os.Getenv("MANYDB_TEST_CURSOR_URLS"), ",") {
			if u == "" {
				continue
			}
			c, err := config.ParseURL(u)
			if err != nil {
				t.Fatal(err)
			}
			alien := c
			alien.Host = "localhost" // the URLs say 127.0.0.1
			e := cursorEnv{open: open(c), alien: open(alien), alter: "ALTER TABLE %s ADD extra int"}
			switch c.Driver {
			case config.Postgres:
				e.now = "statement_timestamp()"
			case config.MySQL, config.MariaDB:
				e.now = "NOW(6)"
			case config.MSSQL:
				e.now = "SYSDATETIME()"
			}
			envs[c.Driver] = e
		}
	}
	return envs
}

func run(t *testing.T, s db.Session, stmt string) *db.Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	res, err := s.Exec(ctx, stmt, 0)
	if err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
	return res
}

// bigTable makes a table with the ids 1..cursorRows and a wide column.
func bigTable(t *testing.T, s db.Session) string {
	t.Helper()
	name := fmt.Sprintf("cur_%d", time.Now().UnixNano())
	run(t, s, "CREATE TABLE "+name+" (id int NOT NULL PRIMARY KEY, pad varchar(400))")
	t.Cleanup(func() { s.Exec(context.Background(), "DROP TABLE "+name, 0) })
	run(t, s, "INSERT INTO "+name+" SELECT 1 + a.d + 10*b.d + 100*c.d + 1000*d.d + 10000*e.d + 100000*f.d, '"+strings.Repeat("x", 300)+"' FROM "+
		digits("a", 10)+", "+digits("b", 10)+", "+digits("c", 10)+", "+digits("d", 10)+", "+digits("e", 10)+", "+digits("f", cursorRows/100000))
	return name
}

func digits(alias string, n int) string {
	var p []string
	for i := range n {
		p = append(p, fmt.Sprintf("SELECT %d AS d", i))
	}
	return "(" + strings.Join(p, " UNION ALL ") + ") " + alias
}

func eachCursorEnv(t *testing.T, f func(t *testing.T, e cursorEnv)) {
	for name, e := range cursorEnvs(t) {
		t.Run(name, func(t *testing.T) { f(t, e) })
	}
}

func openCursor(t *testing.T, s db.Session, stmt string, limit int) (*db.Result, db.Cursor) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	res, cur, err := db.ExecCursor(ctx, s, stmt, limit)
	cancel() // the request is over; the cursor must outlive it
	if err != nil {
		t.Fatal(err)
	}
	if cur == nil || !res.Truncated || len(res.Rows) != limit {
		t.Fatalf("no cursor: %d rows, truncated %v", len(res.Rows), res.Truncated)
	}
	t.Cleanup(func() { cur.Close() })
	return res, cur
}

// The statement runs once and shows one snapshot: rows that another connection inserts, deletes and updates while we
// page are neither repeated nor missed.
func TestCursorPagesOneSnapshot(t *testing.T) {
	eachCursorEnv(t, func(t *testing.T, e cursorEnv) {
		s, other := e.open(), e.alien()
		tbl := bigTable(t, s)
		sel := "SELECT id, pad"
		if e.now != "" {
			sel += ", " + e.now
		}
		res, cur := openCursor(t, s, sel+" FROM "+tbl+" ORDER BY id", 1000)
		rows := res.Rows
		w := func(stmt string) { t.Helper(); run(t, other, stmt) }
		w("DELETE FROM " + tbl + " WHERE id % 7 = 0")
		w("INSERT INTO " + tbl + " SELECT -id, 'new' FROM " + tbl + " WHERE id <= 5000")
		w("UPDATE " + tbl + " SET pad = 'changed' WHERE id > 100000")
		pages := 1
		for limit := 1000; ; limit = 60_000 {
			p, err := cur.Next(context.Background(), limit)
			if err != nil {
				t.Fatalf("page %d: %v", pages+1, err)
			}
			rows = append(rows, p.Rows...)
			pages++
			if !p.Truncated {
				break
			}
		}
		if len(rows) != cursorRows {
			t.Fatalf("%d rows in %d pages, want %d", len(rows), pages, cursorRows)
		}
		for i, r := range rows {
			if fmt.Sprint(r[0]) != fmt.Sprint(i+1) || fmt.Sprint(r[1]) == "changed" {
				t.Fatalf("row %d is %.40v", i, r)
			}
			if e.now != "" && fmt.Sprint(r[2]) != fmt.Sprint(rows[0][2]) {
				t.Fatalf("row %d comes from another run: %v, first row %v", i, r[2], rows[0][2])
			}
		}
		var gone *db.CursorGone
		if _, err := cur.Next(context.Background(), 10); !errors.As(err, &gone) {
			t.Fatalf("after the last row: %v", err)
		}
		run(t, s, "SELECT 1") // the pool still works
	})
}

// Our own cursor never blocks our own change: it is closed first, on this and on every other session.
func TestCursorYieldsToOwnChange(t *testing.T) {
	eachCursorEnv(t, func(t *testing.T, e cursorEnv) {
		for _, from := range []string{"same", "other", "apply", "pinned"} {
			s, w := e.open(), e.open()
			tbl := bigTable(t, s)
			_, cur := openCursor(t, s, "SELECT * FROM "+tbl, 100)
			alter := fmt.Sprintf(e.alter, tbl)
			start := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			var err error
			switch from {
			case "same":
				_, err = s.Exec(ctx, alter, 0)
			case "other":
				_, err = w.Exec(ctx, alter, 0)
			case "apply":
				err = w.Apply(ctx, []db.Statement{{Text: alter}})
			case "pinned":
				p, perr := w.(db.Pinner).Pin(ctx)
				if perr != nil {
					t.Fatal(perr)
				}
				_, err = p.Exec(ctx, alter, 0)
				p.Close()
			}
			cancel()
			if err != nil || time.Since(start) > 10*time.Second {
				t.Fatalf("%s: %v after %v", from, err, time.Since(start))
			}
			var gone *db.CursorGone
			if _, err := cur.Next(context.Background(), 10); !errors.As(err, &gone) || !strings.Contains(gone.Why, "change was sent") {
				t.Fatalf("%s: %v", from, err)
			}
		}
	})
}

func TestCursorIdleCapCancelAndClose(t *testing.T) {
	eachCursorEnv(t, func(t *testing.T, e cursorEnv) {
		s := e.open()
		tbl := bigTable(t, s)
		sel := "SELECT * FROM " + tbl
		var gone *db.CursorGone

		// more cursors than MaxCursors: the oldest goes, the pool keeps serving
		var all []db.Cursor
		for range db.MaxCursors + 1 {
			_, c := openCursor(t, s, sel, 100)
			all = append(all, c)
		}
		run(t, s, "SELECT 1")
		if _, err := all[0].Next(context.Background(), 10); !errors.As(err, &gone) {
			t.Fatalf("oldest: %v", err)
		}
		if p, err := all[1].Next(context.Background(), 10); err != nil || len(p.Rows) != 10 {
			t.Fatalf("second: %v", err)
		}

		// a cancelled page ends the cursor and says it was cancelled
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if _, err := all[2].Next(ctx, cursorRows); !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled: %v", err)
		}

		// the session's end closes the rest
		s.Close()
		if _, err := all[3].Next(context.Background(), 10); !errors.As(err, &gone) {
			t.Fatalf("closed session: %v", err)
		}

		old := db.CursorIdle
		db.CursorIdle = 300 * time.Millisecond
		defer func() { db.CursorIdle = old }()
		s = e.open()
		t.Cleanup(func() { s.Exec(context.Background(), "DROP TABLE "+tbl, 0) }) // the session that made it is closed
		_, c := openCursor(t, s, sel, 100)
		for range 4 { // each page starts the wait again
			time.Sleep(150 * time.Millisecond)
			if _, err := c.Next(context.Background(), 10); err != nil {
				t.Fatal(err)
			}
		}
		time.Sleep(700 * time.Millisecond)
		if _, err := c.Next(context.Background(), 10); !errors.As(err, &gone) || !strings.Contains(gone.Why, "not used") {
			t.Fatalf("idle: %v", err)
		}
	})
}

func TestCursorOnlyForPlainReadsOutsideAPin(t *testing.T) {
	eachCursorEnv(t, func(t *testing.T, e cursorEnv) {
		s := e.open()
		tbl := bigTable(t, s)
		p, err := s.(db.Pinner).Pin(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer p.Close()
		res, cur, err := db.ExecCursor(context.Background(), p, "SELECT id FROM "+tbl, 10)
		if err != nil || cur != nil || !res.Truncated || len(res.Rows) != 10 {
			t.Fatalf("pinned: %v cursor %v", err, cur)
		}
		res, cur, err = db.ExecCursor(context.Background(), s, "SELECT id FROM "+tbl+" WHERE id <= 10", 10)
		if err != nil || cur != nil || res.Truncated || len(res.Rows) != 10 {
			t.Fatalf("complete: %v cursor %v truncated %v", err, cur, res.Truncated)
		}
		if _, _, err = db.ExecCursor(context.Background(), s, "SELECT id FROM no_such_table", 10); err == nil {
			t.Fatal("no error")
		}
	})
}

// With a rollback journal a reader blocks every writer, and an in-memory database has one connection: no cursor.
func TestCursorSQLiteNeedsWAL(t *testing.T) {
	d, _ := db.Lookup(config.SQLite)
	for _, path := range []string{filepath.Join(t.TempDir(), "c.db"), ":memory:"} {
		s, err := d.Open(context.Background(), config.Connection{Name: "c", Driver: config.SQLite, Database: path}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		run(t, s, "CREATE TABLE t (id int)")
		run(t, s, "INSERT INTO t VALUES (1), (2), (3)")
		res, cur, err := db.ExecCursor(context.Background(), s, "SELECT * FROM t", 2)
		if err != nil || cur != nil || !res.Truncated {
			t.Fatalf("%s: cursor %v, %v", path, cur, err)
		}
	}
}

// Readers of MyISAM tables block writers, so a server that has one gets no cursors.
func TestCursorNotWithMyISAM(t *testing.T) {
	for name, e := range cursorEnvs(t) {
		if name != config.MySQL && name != config.MariaDB {
			continue
		}
		t.Run(name, func(t *testing.T) {
			s := e.open()
			run(t, s, "CREATE TABLE cur_myisam (id int) ENGINE=MyISAM")
			defer run(t, s, "DROP TABLE cur_myisam")
			run(t, s, "INSERT INTO cur_myisam VALUES (1), (2), (3)")
			res, cur, err := db.ExecCursor(context.Background(), s, "SELECT * FROM cur_myisam", 2)
			if err != nil || cur != nil || !res.Truncated || len(res.Rows) != 2 {
				t.Fatalf("cursor %v, %v", cur, err)
			}
		})
	}
}

// Without row versions (master never has them on) an open read keeps locks: no cursor.
func TestCursorSQLServerNeedsRowVersions(t *testing.T) {
	e, ok := cursorEnvs(t)[config.MSSQL]
	if !ok {
		t.Skip("no SQL Server in MANYDB_TEST_CURSOR_URLS")
	}
	s := e.open()
	if err := s.UseDatabase(context.Background(), "master"); err != nil {
		t.Fatal(err)
	}
	res, cur, err := db.ExecCursor(context.Background(), s, "SELECT * FROM sys.all_columns", 2)
	if err != nil || cur != nil || !res.Truncated {
		t.Fatalf("cursor %v, %v", cur, err)
	}
}
