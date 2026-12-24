package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"manydb/internal/backup"
	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/export"
)

type backupReq struct {
	File                 string
	Database             string
	Gzip                 bool
	Format               string
	DataOnly, SchemaOnly bool
	NewDatabase          string            // restore: create this database first (through the safe-mode gate) and restore into it
	CreateOpts           map[string]string // encoding, collation for NewDatabase
	Run                  bool              // false = only show the command line
	Confirmed            bool
	Password             string
	Extra                []string // free-form tool arguments, appended last (backup.Options.Extra)
	Filename             string   // a name pattern ({connection} {database} {table}=database {tag} {date} {time}) used when File is empty
}

func (s *Server) backup(ss *session, r *http.Request) (any, error) {
	return s.backupRestore(ss, r, false)
}

func (s *Server) restore(ss *session, r *http.Request) (any, error) {
	return s.backupRestore(ss, r, true)
}

// backupOptions lists the flags the backup (or, with ?restore=1, restore) dialog may offer for this driver:
// the common ones with a description, and every extra flag the server accepts. With ?file=<name> (and optional
// &format=custom) a Postgres restore lists only the flags of the tool that file runs (psql or pg_restore).
func (s *Server) backupOptions(ss *session, r *http.Request) (any, error) {
	q := r.URL.Query()
	restore, file, format := q.Get("restore") == "1", q.Get("file"), q.Get("format") // file and format are optional: without them a Postgres restore gets the union
	// the dialog asks for a location on the server instead of a file
	if sb, ok := ss.o.Sess.(db.SQLBackup); ok {
		return map[string]any{"options": []backup.Option{}, "extra": []string{}, "server": map[string]string{"hint": sb.BackupLocationHint()}}, nil
	}
	return map[string]any{"options": nonNil(backup.CommonOptionsForFormat(ss.conn.Driver, restore, file, format)), "extra": nonNil(backup.AllowedExtraFor(ss.conn.Driver, restore, file, format))}, nil
}

// backupFile confines a backup/restore file to <DataDir>/backups: no subdirectories, no "..", no symlinks.
func backupFile(f string) (path string, exists bool, err error) {
	dir := filepath.Join(config.DataDir(), "backups")
	if strings.Contains(f, "..") {
		return "", false, bad("%q: .. is not allowed", f)
	}
	p := filepath.Clean(f)
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	if filepath.Dir(p) != dir || filepath.Base(p) == "." {
		return "", false, bad("backup files live in %s; give a file name there", dir)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", false, err
	}
	if fi, err := os.Lstat(dir); err != nil || fi.Mode()&os.ModeSymlink != 0 {
		return "", false, bad("%s must not be a symlink", dir)
	}
	switch fi, err := os.Lstat(p); {
	case err == nil && !fi.Mode().IsRegular():
		return "", false, bad("%q is not a regular file", p)
	case err == nil:
		exists = true
	}
	return p, exists, nil
}

func (s *Server) backupRestore(ss *session, r *http.Request, restore bool) (any, error) {
	var req backupReq
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	if sb, ok := ss.o.Sess.(db.SQLBackup); ok {
		return s.sqlBackup(ss, sb, req, restore)
	}
	if req.File == "" && req.Filename != "" && !restore {
		dbn := req.Database
		if dbn == "" {
			dbn = ss.o.Sess.CurrentDatabase()
		}
		req.File = export.Filename(req.Filename, map[string]string{"connection": ss.name(), "database": dbn, "table": dbn, "tag": ss.conn.Tag})
		if !strings.Contains(req.File, ".") { // shortcut: a pattern without an extension gets .sql(.gz), whatever the format
			req.File += ".sql"
			if req.Gzip {
				req.File += ".gz"
			}
		}
	}
	if req.File == "" {
		return nil, bad("a file path is required")
	}
	var file string
	var exists bool
	var err error
	if ss.conn.Driver == config.ClickHouse {
		// the name is on the server's "backups" disk, not a local path: no rewriting, no local existence check
		if strings.HasPrefix(req.File, "-") {
			return nil, bad("%q: a file name cannot start with -", req.File)
		}
		file = req.File
	} else if file, exists, err = backupFile(req.File); err != nil {
		return nil, err
	}
	req.File = file
	conn := ss.connection()
	if conn.ReadOnly { // the dump tools log in on their own, so the session's read-only guard does not cover them
		return nil, bad("this connection is read only; backup and restore are refused")
	}
	if err := backup.CheckRoute(conn); err != nil {
		return nil, bad("%v", err)
	}
	if restore && !exists && ss.conn.Driver != config.ClickHouse {
		return nil, bad("%q does not exist in the backups folder", filepath.Base(file))
	}
	conn.Password = ss.o.Password
	if req.Database == "" {
		req.Database = ss.o.Sess.CurrentDatabase()
	}
	if !restore {
		req.NewDatabase = ""
	}
	o := backup.Options{Conn: conn, Database: req.Database, File: req.File, Gzip: req.Gzip, Format: req.Format, DataOnly: req.DataOnly, SchemaOnly: req.SchemaOnly, NewDatabase: req.NewDatabase, Extra: req.Extra}
	tool, err := backup.ToolForPlan(o, restore)
	if err != nil {
		return nil, bad("%v", err)
	}
	cmd, err := backup.Plan(o, restore)
	if err != nil {
		if !tool.Found && !req.Run { // let the dialog name the missing executable
			return map[string]any{"display": "", "tool": tool, "levelLabel": ss.lvl().Label()}, nil
		}
		return nil, bad("%v", err)
	}
	if restore {
		if err := backup.CheckFile(r.Context(), o); err != nil {
			return nil, bad("%v", err)
		}
	}
	display := backup.Display(cmd)
	info := map[string]any{"display": display, "tool": tool}
	gated := []db.Statement{{Text: display}}
	var create []db.Statement
	if req.NewDatabase != "" { // the new database is created first, through the same gate
		if create, err = backup.PlanNewDatabase(r.Context(), ss.o.Sess, ss.conn.Driver, req.NewDatabase, req.CreateOpts); err != nil {
			return nil, bad("%v", err)
		}
		gated = append(create, gated...)
		info["create"] = create
	}
	if !req.Run {
		info["gate"] = ss.gate(gated)
		info["exists"] = exists
		info["levelLabel"] = ss.lvl().Label()
		return info, nil
	}
	if !tool.Found {
		return nil, bad("%s is not on PATH", tool.Name)
	}
	// a restore overwrites data and a backup overwrites a file: both are gated like a destructive statement
	if err := ss.check(ss.gate(gated), req.Confirmed, req.Password); err != nil {
		return nil, err
	}
	if len(create) > 0 {
		// detached like /apply: a closed tab must not cancel a CREATE DATABASE that may already have committed
		cctx, ccancel := context.WithTimeout(context.WithoutCancel(r.Context()), applyTimeout)
		defer ccancel()
		if err := ss.o.Sess.Apply(cctx, create); err != nil {
			return nil, bad("create %s: %v", req.NewDatabase, err)
		}
		ss.record(create[0].Shown(), "gui", 0, "")
	}
	if exists && !restore && !req.Confirmed { // before anything is remembered: a refused backup leaves no trace
		return nil, &apiErr{Code: http.StatusConflict, Msg: "the backup file already exists; confirm to overwrite it", Extra: map[string]any{"exists": true}}
	}
	if st := s.o.State; st != nil { // remembered per connection for the next time
		pre := "backup." // same keys as the terminal UI; a restore file name is never remembered
		mem := map[string]string{pre + "gzip": strconv.FormatBool(req.Gzip), pre + "format": req.Format, pre + "data": strconv.FormatBool(req.DataOnly), pre + "schema": strconv.FormatBool(req.SchemaOnly)}
		if restore {
			pre = "restore."
			mem = map[string]string{pre + "gzip": strconv.FormatBool(req.Gzip), pre + "format": req.Format}
		} else {
			mem[pre+"file"] = filepath.Base(req.File)
		}
		st.SetBackupOptions(ss.storesAs(), mem)
	}
	if err := ss.jobSlot(); err != nil {
		return nil, err
	}
	j := &job{kind: "backup", title: "Backup " + filepath.Base(req.File), fileName: filepath.Base(req.File), path: req.File}
	if restore {
		j.kind, j.title, j.path = "restore", "Restore "+filepath.Base(req.File), ""
	}
	info["job"] = ss.startJob(j, func(ctx context.Context) error {
		if restore { // the tool's DROP TABLE would wait for the lock of our own open result
			db.YieldCursors(db.CursorServer(ss.connection()))
		}
		err := backup.Ended(ctx, cmd, restore, backup.Run(ctx, cmd, func(line string) {
			j.mu.Lock()
			defer j.mu.Unlock()
			if len(j.lines) < 5000 { // shortcut: output past 5000 lines is dropped
				j.lines = append(j.lines, line)
			}
		}))
		ss.clearColCache() // also after an error: a part may be there
		if err == nil {
			ss.record(display, "backup", 0, "")
		}
		if err != nil && req.NewDatabase != "" && len(create) == 0 {
			err = fmt.Errorf("%w (the new database %s may be there with a part of the data; drop it if you do not want it)", err, req.NewDatabase)
		}
		if err != nil && len(create) > 0 { // shortcut: not dropped automatically (that would need its own gate); say so
			err = fmt.Errorf("%w (database %s was created before the restore and is still there; drop it if you do not want it)", err, req.NewDatabase)
		}
		return err
	})
	return info, nil
}

// checkTools lets the browser change a connection's tool paths only to what config.ToolPathOK accepts: a path override
// runs a program on the server, so it must not name /bin/sh.
func checkTools(c, old config.Connection) error {
	for k, p := range c.Tools {
		if p != "" && old.Tools[k] != p && !config.ToolPathOK(k, p) {
			return bad("%q: tool %q must be an absolute path to a file named like %s", c.Name, k, k)
		}
	}
	return nil
}

// sqlBackup is backupRestore for an engine whose server runs the backup (db.SQLBackup): File is a location on
// the server's side, the statements are gated like a destructive statement and run one by one as a job.
func (s *Server) sqlBackup(ss *session, sb db.SQLBackup, req backupReq, restore bool) (any, error) {
	if ss.conn.ReadOnly {
		return nil, bad("this connection is read only; backup and restore are refused")
	}
	dbn := req.Database
	if dbn == "" {
		dbn = ss.o.Sess.CurrentDatabase()
	}
	var stmts []db.Statement
	var err error
	if restore {
		stmts, err = sb.PlanRestore(dbn, req.File, req.NewDatabase)
	} else {
		stmts, err = sb.PlanBackup(dbn, req.File)
	}
	if err != nil {
		return nil, bad("%v", err)
	}
	shown := make([]string, len(stmts))
	for i, st := range stmts {
		shown[i] = st.Shown()
	}
	info := map[string]any{"display": strings.Join(shown, ";\n") + ";", "tool": backup.Tool{Found: true}, "server": true}
	if !req.Run {
		info["gate"] = ss.gate(stmts)
		info["levelLabel"] = ss.lvl().Label()
		return info, nil
	}
	if err := ss.check(ss.gate(stmts), req.Confirmed, req.Password); err != nil {
		return nil, err
	}
	if st := s.o.State; st != nil {
		pre := map[bool]string{false: "backup.", true: "restore."}[restore]
		st.SetBackupOptions(ss.storesAs(), map[string]string{pre + "location": strings.TrimSpace(req.File)})
	}
	if err := ss.jobSlot(); err != nil {
		return nil, err
	}
	verb := map[bool]string{false: "Backup ", true: "Restore "}[restore]
	j := &job{kind: strings.ToLower(strings.TrimSpace(verb)), title: verb + dbn}
	info["job"] = ss.startJob(j, func(ctx context.Context) error {
		add := func(line string) {
			j.mu.Lock()
			defer j.mu.Unlock()
			if len(j.lines) < 5000 {
				j.lines = append(j.lines, line)
			}
		}
		for _, st := range stmts {
			add("> " + st.Shown())
			start := time.Now()
			res, err := ss.o.Sess.Exec(ctx, st.Text, 0)
			if err != nil {
				if ctx.Err() != nil {
					err = errors.New("stopped (the server may go on with the statement it has)")
				}
				return err
			}
			ss.record(st.Shown(), "backup", time.Since(start), "")
			for _, l := range resultText(res) {
				add(l)
			}
		}
		ss.clearColCache()
		return nil
	})
	return info, nil
}

// resultText is a statement's result as lines: a tab-separated header and rows, or the server's message.
func resultText(res *db.Result) []string {
	if res == nil {
		return nil
	}
	if !res.HasRows {
		if res.Message == "" {
			return nil
		}
		return strings.Split(res.Message, "\n")
	}
	names := make([]string, len(res.Columns))
	for i, c := range res.Columns {
		names[i] = c.Name
	}
	out := []string{strings.Join(names, "\t")}
	for _, r := range res.Rows {
		cells := make([]string, len(r))
		for i, v := range r {
			cells[i] = db.FormatValue(v)
		}
		out = append(out, strings.Join(cells, "\t"))
	}
	return out
}
