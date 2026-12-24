// backup.go: Backup and restore: tool lookup, the run dialog and the options form.

package ui

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/backup"
	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/export"
	"manydb/internal/keymap"
)

// backupTools names the executables a driver's backup and restore use (the keys of Connection.Tools).
func backupTools(driver string) []string {
	switch driver {
	case config.Postgres:
		return []string{"pg_dump", "pg_restore", "psql"}
	case config.MySQL:
		return []string{"mysqldump", "mysql"}
	case config.MariaDB:
		return []string{"mariadb-dump", "mariadb", "mysqldump", "mysql"}
	case config.ClickHouse:
		return []string{"clickhouse-client"}
	case config.Mongo:
		return []string{"mongodump", "mongorestore"}
	case config.Redis:
		return []string{"redis-cli"}
	}
	return nil
}

// toolPaths edits Connection.Tools: where each backup executable lives when it is not on PATH.
func (w *Workspace) toolPaths() tea.Cmd {
	names := backupTools(w.conn.Driver)
	if len(names) == 0 {
		return w.a.say("backup is not supported for %s", w.conn.Driver)
	}
	var fields []formField
	for _, n := range names {
		fields = append(fields, formField{Key: n, Label: n, Kind: fText, Value: w.conn.Tools[n], Hint: "empty: look it up on PATH"})
	}
	f := newForm("Tool paths for "+w.conn.Name, fields, func(v map[string]string) tea.Cmd {
		tools := map[string]string{}
		for _, n := range names {
			if p := strings.TrimSpace(v[n]); p != "" {
				tools[n] = p
			}
		}
		if len(tools) == 0 {
			tools = nil
		}
		w.conn.Tools = tools
		kept, err := w.setSaved(func(c *config.Connection) { c.Tools = tools })
		if err != nil {
			return w.a.fail(err)
		}
		if !kept {
			return w.a.say("tool paths set%s", notSaved)
		}
		if w.conn.Source != "" { // from a [[source]] folder: kept for this session only
			return w.a.did("tool paths set for this session (%s comes from %s)", w.conn.Name, w.conn.Source)
		}
		return w.a.did("tool paths saved")
	})
	f.validate = w.a.connsIdle
	f.verify = func(v map[string]string) (func() error, func()) {
		return func() error {
			for _, n := range names {
				if p := strings.TrimSpace(v[n]); p != "" {
					if st, err := os.Stat(p); err != nil || st.IsDir() {
						return fmt.Errorf("%s: no such file", p)
					} else if runtime.GOOS != "windows" && st.Mode()&0o111 == 0 {
						return fmt.Errorf("%s is not executable (chmod +x it)", p)
					}
				}
			}
			return nil
		}, func() {}
	}
	w.a.push(f)
	return nil
}

func (w *Workspace) backupAction(restore bool) tea.Cmd {
	verb, dbName := map[bool]string{false: "Backup", true: "Restore"}[restore], w.sess.CurrentDatabase()
	if no, ok := w.refused(strings.ToLower(verb)); ok {
		return no
	}
	if err := w.elsewhere(); err != nil {
		return w.a.fail(err)
	}
	if w.jobCancel != nil {
		return w.a.fail(fmt.Errorf("another export, import, backup or search is still running (cancel it first)"))
	}
	if sb, ok := w.sess.(db.SQLBackup); ok { // the server backs up itself, to a location it reaches
		return w.sqlBackup(sb, verb, dbName, restore)
	}
	// T-P3-17: say a missing tool before the form is filled in (a pg restore picks psql or pg_restore by the file).
	// The form still opens, because Ctrl+t inside it is where the path gets set.
	missing := ""
	if tool := backup.ToolForConn(w.conn, restore); !(restore && w.conn.Driver == config.Postgres) {
		if !tool.Found {
			missing = tool.Name + " not found (on PATH or at its configured path): press Ctrl+t to set its path"
		}
	}
	pg := w.conn.Driver == config.Postgres
	pre := strings.ToLower(verb) + "." // the options last used are remembered per connection and per direction
	mem := w.a.d.State.BackupOptions(w.conn.Name)
	val := func(key, def string) string {
		if v, ok := mem[pre+key]; ok && v != "" {
			return v
		}
		return def
	}
	f := newForm(verb+" "+dbName, []formField{
		{Key: "file", Label: "File", Kind: fText, Value: val("file", w.backupDefaultFile(dbName, restore))},
		{Key: "pattern", Label: "File-name pattern", Kind: fText, Value: val("pattern", ""), Hint: "{connection} {database} {tag} {date} {time}; empty: use File", Show: func(map[string]string) bool { return !restore }},
		{Key: "extra", Label: "Extra options", Kind: fText, Value: val("extra", ""), Hint: "tool arguments; Ctrl+o: common options"},
		{Key: "gzip", Label: "Gzip", Kind: fBool, Value: val("gzip", "false")},
		{Key: "format", Label: "Format", Kind: fChoice, Options: []string{"plain", "custom"}, Value: val("format", "plain"), Show: func(map[string]string) bool { return pg }},
		{Key: "data", Label: "Data only", Kind: fBool, Value: val("data", "false"), Show: func(v map[string]string) bool { return !restore && v["schema"] != "true" }},
		{Key: "schema", Label: "Schema only", Kind: fBool, Value: val("schema", "false"), Show: func(v map[string]string) bool { return !restore && v["data"] != "true" }},
		{Key: "newdb", Label: "Restore into a new database", Kind: fText, Hint: "empty: into " + dbName, Show: func(map[string]string) bool { return restore }},
	}, func(v map[string]string) tea.Cmd {
		cur := w.a.d.State.BackupOptions(w.conn.Name) // merge: other keys (and the web's) stay
		if cur == nil {
			cur = map[string]string{}
		}
		for _, k := range []string{"file", "pattern", "extra", "gzip", "format", "data", "schema"} {
			cur[pre+k] = v[k]
		}
		if !restore && strings.TrimSpace(v["file"]) == w.backupDefaultFile(dbName, false) {
			cur[pre+"file"] = "" // the default is a dated pattern expanded for today: remember the pattern, not the file
		}
		w.a.d.State.SetBackupOptions(w.conn.Name, cur)
		conn := w.conn
		conn.Password = w.o.Password
		newDB := strings.TrimSpace(v["newdb"])
		o := backup.Options{Conn: conn, Database: dbName, File: homePath(strings.TrimSpace(v["file"])), Gzip: v["gzip"] == "true", Format: v["format"],
			DataOnly: v["data"] == "true", SchemaOnly: v["schema"] == "true", NewDatabase: newDB,
			Extra: strings.Fields(v["extra"]), Filename: strings.TrimSpace(v["pattern"]), Tag: conn.Tag}
		if restore {
			o.Filename = ""
		}
		cmd, err := backup.Plan(o, restore)
		if err != nil {
			return w.a.fail(err)
		}
		shown := backup.Display(cmd)
		var onFail func(why string) tea.Cmd
		run := func() tea.Cmd {
			out := backup.OutputPath(o) // the file actually written, after the name pattern is expanded
			w.jobFile = out
			return w.runBackup(cmd, verb, filepath.Base(out), out, restore, onFail)
		}
		yes := func() tea.Cmd { return w.a.ifFree(run, backup.OutputPath(o)) } // a backup never replaces an older dump silently
		if restore {
			// a restore overwrites data: same gate as DROP, with the command line as the statement
			yes = func() tea.Cmd { return w.gate([]db.Statement{{Text: shown}}, run) }
		}
		ask := func(lines []string, yes func() tea.Cmd) {
			title := fmt.Sprintf("%s %s on %s?", verb, dbName, w.conn.Name)
			if restore {
				var note string
				if title, note = restoreQuestion(w.conn.Name, dbName, newDB, false); note != "" {
					lines = append([]string{note, ""}, lines...)
				}
			}
			w.a.push(&confirmDlg{title: title, lines: lines, yes: verb, danger: restore, onYes: yes})
		}
		if !restore {
			ask([]string{shown}, yes)
			return nil
		}
		if newDB != "" {
			onFail = func(why string) tea.Cmd { // the new database is empty or half filled: offer to remove it, through the gate
				return w.planThen(func(sess db.Session) ([]db.Statement, error) {
					return sess.PlanAdmin(db.OpDropDatabase, db.ObjRef{Name: newDB}, map[string]string{})
				}, func(drop []db.Statement) tea.Cmd {
					send := w.sender()
					w.a.push(&confirmDlg{title: "Drop the new database " + newDB + "?", lines: append([]string{why + " This drops the database with everything in it:"}, stmtTexts(drop)...), yes: "Drop", danger: true,
						onYes: func() tea.Cmd { return send(nil, drop, func(error) tea.Cmd { return nil }) }})
					return nil
				})
			}
		}
		return w.planThen(func(sess db.Session) ([]db.Statement, error) {
			if err := backup.CheckFile(context.Background(), o); err != nil || newDB == "" { // reads the whole file
				return nil, err
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			return backup.PlanNewDatabase(ctx, sess, conn.Driver, newDB, map[string]string{})
		}, func(create []db.Statement) tea.Cmd {
			if newDB == "" {
				ask([]string{shown}, yes)
				return nil
			}
			if len(create) == 0 {
				ask([]string{shown}, yes)
				return nil
			}
			send := w.sender()
			ask(append([]string{"First creates database " + newDB + ":"}, append(stmtTexts(create), "", shown)...), func() tea.Cmd { // create the database through the gate, then restore into it
				return send(nil, create, func(err error) tea.Cmd {
					if err != nil {
						return nil
					}
					return yes()
				})
			})
			return nil
		})
	})
	f.validate = func(v map[string]string) error {
		if strings.TrimSpace(v["file"]) == "" {
			return fmt.Errorf("file name required")
		}
		return nil
	}
	if restore {
		f.verify = func(v map[string]string) (func() error, func()) {
			return func() error {
				if st, err := os.Stat(homePath(strings.TrimSpace(v["file"]))); err != nil || st.IsDir() {
					return fmt.Errorf("cannot read that file")
				}
				return nil
			}, func() {}
		}
	}
	f.submit = "Enter: continue"
	f.hotHint = "Ctrl+t: tool paths   Ctrl+o: common options"
	if missing != "" {
		f.fields = append(f.fields, &formField{Kind: fLabel, Value: "⚠ " + missing})
	}
	f.hotkeys = map[string]func(map[string]string) tea.Cmd{
		"ctrl+t": func(map[string]string) tea.Cmd { return w.toolPaths() },
		"ctrl+o": func(v map[string]string) tea.Cmd { return w.commonOptions(f, restore, v) },
	}
	w.a.push(f)
	return nil
}

// restoreQuestion names the database a restore writes into, and says what becomes of the open one when that is it (as in
// the web's utils/backup.ts). keeps: the server restores next to it and keeps the current copy.
func restoreQuestion(conn, open, newDB string, keeps bool) (title, note string) {
	switch {
	case newDB != "" && newDB != open:
		return fmt.Sprintf("Restore into the new database %s on %s?", newDB, conn), ""
	case keeps:
		note = "The current " + open + " is kept under another name."
	default:
		note = "This is the open database. What the backup replaces in it cannot be brought back."
	}
	return fmt.Sprintf("Restore into %s on %s?", open, conn), note
}

// backupDefaultFile is the File field's default: the [export] filename pattern for a backup, <db>.sql for a restore.
func (w *Workspace) backupDefaultFile(dbName string, restore bool) string {
	if restore {
		return dbName + ".sql"
	}
	return export.Filename(orDefault(w.a.d.Cfg.Export.Filename, "{table}-{date}"), w.exportVars(dbName)) + ".sql"
}

// toggleExtra adds the flags of the ticked options to text and removes those of the unticked ones.
func toggleExtra(text string, flags []string, on []bool) string {
	toks := strings.Fields(text)
	at := func(ft []string) int {
		for i := 0; i+len(ft) <= len(toks); i++ {
			if strings.Join(toks[i:i+len(ft)], " ") == strings.Join(ft, " ") {
				return i
			}
		}
		return -1
	}
	for i, fl := range flags {
		ft := strings.Fields(fl)
		switch idx := at(ft); {
		case on[i] && idx < 0:
			toks = append(toks, ft...)
		case !on[i] && idx >= 0:
			toks = append(toks[:idx:idx], toks[idx+len(ft):]...)
		}
	}
	return strings.Join(toks, " ")
}

// commonOptions opens the checklist of the tool's usual flags and writes the result into the form's Extra field.
// The list is built when it opens, from the File and Format values at that moment, so it offers only the flags of
// the tool that file will run (psql or pg_restore, the mysql client).
func (w *Workspace) commonOptions(f *formDlg, restore bool, v map[string]string) tea.Cmd {
	opts := backup.CommonOptionsForFormat(w.conn.Driver, restore, strings.TrimSpace(v["file"]), v["format"])
	if len(opts) == 0 {
		return w.a.say("no common options for %s", w.conn.Driver)
	}
	var extra *formField
	for _, fl := range f.fields {
		if fl.Key == "extra" {
			extra = fl
		}
	}
	if extra == nil {
		return nil
	}
	cur := strings.Fields(extra.edit.Value())
	has := func(flag string) bool {
		ft := strings.Fields(flag)
		for i := 0; i+len(ft) <= len(cur); i++ {
			if strings.Join(cur[i:i+len(ft)], " ") == strings.Join(ft, " ") {
				return true
			}
		}
		return false
	}
	var items []checkItem
	var flags []string
	for _, o := range opts {
		items = append(items, checkItem{Label: o.Flag + "  " + o.Desc, Checked: has(o.Flag)})
		flags = append(flags, o.Flag)
	}
	w.a.push(&checklistDlg{title: "Common options", items: items, onOK: func(items []checkItem) tea.Cmd {
		on := make([]bool, len(items))
		for i, it := range items {
			on[i] = it.Checked
		}
		extra.edit = newLine(toggleExtra(extra.edit.Value(), flags, on))
		return nil
	}})
	return nil
}

// backupRunDlg shows the tool's output as it arrives. It stays until the run is over; Esc / Ctrl+c while it runs
// asks to cancel.
type backupRunDlg struct {
	w       *Workspace
	title   string
	out     backup.Output
	back    int // lines scrolled up from the newest
	running bool
	ok      bool
	stops   string // what a cancel leaves
	reveal  string // the file to show in the file manager when the backup succeeded
}

// add keeps a line; it may be called off the UI loop, and never waits for it.
func (d *backupRunDlg) add(s string) {
	d.out.Add(cleanReply(s)) // tool output and errors can echo object names carrying ANSI / OSC sequences
}

// follow draws the dialog again while lines come in, ten times a second at most, until stop is called.
func (d *backupRunDlg) follow(report func(func() tea.Cmd)) (stop func()) {
	over, gone := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(gone)
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for shown := 0; ; {
			select {
			case <-over:
				return
			case <-t.C:
			}
			if n := d.out.Count(); n != shown {
				shown = n
				report(func() tea.Cmd { return nil })
			}
		}
	}()
	return func() { close(over); <-gone }
}

func (d *backupRunDlg) Update(msg tea.Msg) (Overlay, tea.Cmd) {
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return d, nil
	}
	switch keymap.FromMsg(k) {
	case "esc", "ctrl+c", "q":
		if !d.running {
			return nil, nil
		}
		if k.Keystroke() == "q" {
			return d, nil
		}
		d.w.a.push(&confirmDlg{title: "Cancel the " + strings.ToLower(strings.Fields(d.title)[0]) + "?", lines: []string{d.stops}, yes: "Cancel it", danger: true,
			onYes: func() tea.Cmd {
				if d.w.jobCancel != nil {
					d.w.jobCancel()
				}
				return nil
			}})
	case "r":
		if !d.running && d.ok && d.reveal != "" {
			return d, d.w.reveal(d.reveal)
		}
	case "up", "k":
		d.back++
	case "down", "j":
		d.back = max(0, d.back-1)
	case "pgup":
		d.back += 10
	case "pgdown", "space":
		d.back = max(0, d.back-10)
	case "home", "g":
		d.back = 1 << 30
	case "end", "G":
		d.back = 0
	}
	return d, nil
}

func (d *backupRunDlg) View(th Theme, maxW, maxH int) string {
	w, vis := min(maxW-4, 110), max(4, maxH-8)
	lines := d.out.Lines()
	var up []string // from the newest line up, only as far as it is shown
	for i := len(lines) - 1; i >= 0 && len(up)-vis < d.back; i-- {
		parts := wrapText(lines[i], w-4)
		slices.Reverse(parts)
		up = append(up, parts...)
	}
	d.back = clamp(d.back, 0, max(0, len(up)-vis))
	body := up[d.back:min(len(up), d.back+vis)]
	slices.Reverse(body)
	hint := "↑↓ PgUp/PgDn: scroll"
	switch {
	case d.running:
		hint = "Esc / Ctrl+c: cancel   " + hint
	case d.ok && d.reveal != "":
		hint = "r: reveal   Esc: close   " + hint
	default:
		hint = "Esc: close   " + hint
	}
	return box(th, d.title, body, hint, w)
}

// runBackup runs cmd as the workspace job and streams its output into a backupRunDlg.
func (w *Workspace) runBackup(cmd *exec.Cmd, verb, name, out string, restore bool, onFail func(why string) tea.Cmd) tea.Cmd {
	if err := w.elsewhere(); err != nil {
		w.jobFile = ""
		return w.a.fail(err)
	}
	d := &backupRunDlg{w: w, title: verb + " " + name, running: true}
	w.jobOut = &d.out
	d.add("$ " + backup.Display(cmd))
	d.add("")
	d.stops = "The tool is stopped. What it restored so far stays in the database."
	if !restore {
		d.reveal, d.stops = out, "The tool is stopped and no file is written."
	}
	w.a.push(d)
	finish := func(ok bool, line string) func() tea.Cmd {
		return func() tea.Cmd { d.add(line); d.running, d.ok = false, ok; return nil }
	}
	return w.job(strings.ToLower(verb)+" "+name, func(ctx context.Context, _ db.Session, report func(func() tea.Cmd)) error {
		if restore { // the tool's DROP TABLE would wait for the lock of our own open result
			db.YieldCursors(db.CursorServer(w.conn))
		}
		stop := d.follow(report)
		err := backup.Ended(ctx, cmd, restore, backup.Run(ctx, cmd, d.add))
		stop()
		if restore { // also after an error: a part may be there
			report(func() tea.Cmd { w.forget(nil); return tea.Batch(w.sb.load(), w.rowsChanged(nil, anyTable)) })
		}
		switch {
		case err == nil:
			report(finish(true, "✓ done"))
		case ctx.Err() != nil:
			report(finish(false, "-- "+err.Error()))
			if onFail != nil { // a cancelled restore into a new database leaves it behind too: offer the same cleanup
				report(func() tea.Cmd { return onFail("The restore was stopped.") })
			}
		default:
			report(finish(false, "✗ "+err.Error()))
			if onFail != nil {
				why := "The restore failed."
				if errors.Is(err, backup.ErrPartly) {
					why = "Not everything was restored."
				}
				report(func() tea.Cmd { return onFail(why) })
			}
		}
		return err
	}, func() (string, tea.Cmd) { return verb + " finished: " + name, nil })
}

// sqlBackup is the backup dialog of an engine whose server runs the backup (db.SQLBackup): a location on the
// server's side instead of a local file, the statements shown and gated, then run one by one as a job.
func (w *Workspace) sqlBackup(sb db.SQLBackup, verb, dbName string, restore bool) tea.Cmd {
	pre := strings.ToLower(verb) + "."
	mem := w.a.d.State.BackupOptions(w.conn.Name)
	f := newForm(verb+" "+dbName, []formField{
		{Key: "location", Label: "Location (on the server)", Kind: fText, Value: mem[pre+"location"], Hint: sb.BackupLocationHint()},
		{Key: "newdb", Label: "Restore into a new database", Kind: fText, Hint: "empty: replace " + dbName + " (the current copy is kept under another name)", Show: func(map[string]string) bool { return restore }},
	}, func(v map[string]string) tea.Cmd {
		loc, newDB := strings.TrimSpace(v["location"]), strings.TrimSpace(v["newdb"])
		return w.planThen(func(db.Session) ([]db.Statement, error) {
			if restore {
				return sb.PlanRestore(dbName, loc, newDB)
			}
			return sb.PlanBackup(dbName, loc)
		}, func(stmts []db.Statement) tea.Cmd {
			cur := w.a.d.State.BackupOptions(w.conn.Name)
			if cur == nil {
				cur = map[string]string{}
			}
			cur[pre+"location"] = loc
			w.a.d.State.SetBackupOptions(w.conn.Name, cur)
			title, lines, target := fmt.Sprintf("%s %s on %s?", verb, dbName, w.conn.Name), append([]string{"The server runs:"}, stmtTexts(stmts)...), dbName
			if restore {
				var note string
				if title, note = restoreQuestion(w.conn.Name, dbName, newDB, true); note != "" {
					lines = append([]string{note, ""}, lines...)
				}
				target = orDefault(newDB, dbName)
			}
			run := func() tea.Cmd { return w.runSQLBackup(stmts, verb+" "+target) }
			w.a.push(&confirmDlg{title: title, lines: lines, yes: verb, danger: restore,
				onYes: func() tea.Cmd { return w.gate(stmts, run) }})
			return nil
		})
	})
	f.validate = func(v map[string]string) error {
		if strings.TrimSpace(v["location"]) == "" {
			return fmt.Errorf("a location is required")
		}
		return nil
	}
	f.submit = "Enter: continue"
	w.a.push(f)
	return nil
}

// runSQLBackup runs the statements as the workspace job, each logged to the console and the history, with the
// rows the server answers (a job id, sizes) in the run dialog.
func (w *Workspace) runSQLBackup(stmts []db.Statement, title string) tea.Cmd {
	if err := w.elsewhere(); err != nil {
		return w.a.fail(err)
	}
	d := &backupRunDlg{w: w, title: title, running: true, stops: "No more statements are sent. The server may go on with the one it has."}
	w.jobOut = &d.out
	w.a.push(d)
	return w.job(strings.ToLower(title), func(ctx context.Context, sess db.Session, report func(func() tea.Cmd)) error {
		for _, st := range stmts {
			text := st.Shown()
			report(func() tea.Cmd { d.add("> " + text); return nil })
			start := time.Now()
			res, err := sess.Exec(ctx, st.Text, 0)
			dur := time.Since(start)
			report(func() tea.Cmd { w.record(text, "backup", dur, err); return nil })
			if err != nil {
				msg := "✗ " + err.Error()
				if ctx.Err() != nil {
					msg = "-- cancelled"
				}
				report(func() tea.Cmd { d.add(msg); d.running = false; return nil })
				return err
			}
			for _, line := range resultLines(res) {
				report(func() tea.Cmd { d.add(line); return nil })
			}
		}
		report(func() tea.Cmd { d.add("✓ done"); d.running, d.ok = false, true; return nil })
		return nil
	}, func() (string, tea.Cmd) { return title + " finished", nil })
}

// resultLines renders a statement's result as text lines: a header and one tab-separated line per row.
func resultLines(res *db.Result) []string {
	if res == nil || !res.HasRows {
		if res != nil && res.Message != "" {
			return strings.Split(res.Message, "\n")
		}
		return nil
	}
	var names []string
	for _, c := range res.Columns {
		names = append(names, c.Name)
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
