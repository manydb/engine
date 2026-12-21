package ui

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"webtuidb/internal/config"
	"webtuidb/internal/db"
	"webtuidb/internal/guard"
	"webtuidb/internal/notebook"
	"webtuidb/internal/schedule"
)

// startSchedules builds the runner for the [[schedule]] entries. A mistake in one of them is said once at start
// (the app still opens); with none configured nothing runs.
func (a *App) startSchedules() {
	d := a.d
	if len(d.Cfg.Schedules) == 0 {
		return
	}
	specs, err := schedule.Parse(d.Cfg.Schedules, d.Conns)
	if err != nil {
		a.schedErr = err
		return
	}
	open := func(ctx context.Context, c config.Connection) (db.Session, func(), error) {
		o, err := d.Connect(ctx, c) // the guarded connect: masks, the audit log and read_only hold here too
		if err != nil {
			return nil, nil, err
		}
		return o.Sess, o.Close, nil
	}
	a.sched = schedule.New(specs, d.Conns, open, config.DataDir())
	a.sched.OnAlert = func(s schedule.Spec, r schedule.Run, alert bool) {
		text := schedule.Message(s, r, alert)
		go func() { a.mcpUI <- func() tea.Cmd { return a.notify(alert, text) } }() // the runner must not wait for the UI loop
	}
	if !d.NoTimers {
		a.sched.Start(context.Background())
	}
}

// scheduleLines renders the schedules as the dialog shows them, one block per schedule.
func scheduleLines(list []schedule.Status, leader bool) []string {
	var lines []string
	if !leader {
		lines = append(lines, "Another webtuidb is running the schedules; this shows what it logged.", "")
	}
	for i, s := range list {
		state := "· not run yet"
		switch {
		case s.Running:
			state = "… running"
		case s.Last == nil:
		case s.Last.Error != "":
			state = "✗ error"
		case !s.Since.IsZero():
			state = "▲ ALERT since " + ago(s.Since)
		default:
			state = "✓ ok"
		}
		lines = append(lines, fmt.Sprintf("%d  %s   %s", i+1, oneLine(cleanReply(s.Name)), state))
		lines = append(lines, fmt.Sprintf("   on %s every %s%s", oneLine(cleanReply(s.Connection)), s.Every, map[bool]string{true: ", alert when " + s.Rule.Text, false: ""}[s.Rule.Subject != ""]))
		lines = append(lines, "   "+oneLine(cleanReply(s.Query)))
		if l := s.Last; l != nil {
			detail := fmt.Sprintf("   last run %s: %d rows", ago(l.Time), l.Rows)
			if l.Value != "" {
				detail += ", value " + oneLine(cleanReply(l.Value)) // a value from the database: escapes must not reach the terminal
			}
			if l.Error != "" {
				detail = "   last run " + ago(l.Time) + " failed: " + oneLine(cleanReply(l.Error))
			}
			lines = append(lines, detail)
		}
		lines = append(lines, "")
	}
	return lines
}

// schedulesAction shows the scheduled queries with their latest outcome; a digit runs that schedule now.
func (w *Workspace) schedulesAction() tea.Cmd {
	a := w.a
	if a.schedErr != nil {
		a.errorDialog("The [[schedule]] entries in config.toml are not valid", a.schedErr)
		return nil
	}
	if a.sched == nil {
		a.push(&textViewDlg{title: "Scheduled queries", lines: []string{"No schedules yet. Add one to config.toml:", "",
			"[[schedule]]", `name = "failed jobs"`, `connection = "` + w.conn.Name + `"`, `query = "SELECT count(*) FROM jobs WHERE state = 'failed'"`,
			`every = "5m"`, `alert = "> 0"            # or "rows > 100", "changed"; leave out for no alert`, `notify = "..."          # optional shell command, run when the alert starts`}})
		return nil
	}
	list := a.sched.Status()
	var acts []viewAction
	for i, s := range list {
		if i >= 9 {
			break
		}
		name := s.Name
		acts = append(acts, viewAction{Key: fmt.Sprint(i + 1), Label: fmt.Sprintf("%d: run %s now", i+1, oneLine(cleanReply(name))), Do: func() tea.Cmd {
			return liveCmd(func() func() tea.Cmd {
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
				defer cancel()
				run, err := a.sched.RunNow(ctx, name)
				return func() tea.Cmd {
					switch {
					case err != nil:
						return a.fail(err)
					case run.Error != "":
						return a.notify(true, "Schedule "+name+": "+oneLine(cleanReply(run.Error)))
					}
					return a.say("Schedule %s ran: %d rows%s", name, run.Rows, map[bool]string{true: ", ALERT", false: ""}[run.Alert])
				}
			})
		}})
	}
	a.push(&textViewDlg{title: "Scheduled queries", lines: scheduleLines(list, a.sched.Leader() || a.d.NoTimers), actions: acts})
	return nil
}

// auditLines renders audit entries newest first.
func auditLines(es []guard.Entry) []string {
	lines := make([]string, 0, len(es))
	for i := len(es) - 1; i >= 0; i-- {
		e := es[i]
		l := fmt.Sprintf("%s  %-4s %s  %s  %s", e.Time.Local().Format("2006-01-02 15:04:05"), e.UI, oneLine(cleanReply(e.User)), oneLine(cleanReply(e.Connection)), oneLine(cleanReply(e.Statement)))
		if !e.OK {
			l += "  ✗ " + oneLine(cleanReply(e.Error))
		}
		lines = append(lines, l)
	}
	return lines
}

// auditLogAction shows the newest audit entries of this connection (all connections with "a").
func (w *Workspace) auditLogAction() tea.Cmd {
	a := w.a
	sec := a.d.Cfg.Security
	if !sec.Audit {
		return a.say("the audit log is off: set audit = true under [security]")
	}
	show := func(filter, title string) tea.Cmd {
		es, err := guard.Read(sec.AuditFile, "", 0)
		if err != nil {
			return a.fail(err)
		}
		if filter != "" {
			kept := es[:0:0]
			for _, e := range es {
				if e.Connection == filter {
					kept = append(kept, e)
				}
			}
			es = kept
		}
		if len(es) > 500 {
			es = es[len(es)-500:]
		}
		lines := auditLines(es)
		if len(lines) == 0 {
			lines = []string{"no statements logged yet"}
		}
		var acts []viewAction
		if filter != "" {
			acts = []viewAction{{Key: "a", Label: "a: all connections", Do: func() tea.Cmd { return w.auditAll() }}}
		}
		a.push(&textViewDlg{title: title, lines: lines, actions: acts})
		return nil
	}
	w.auditAll = func() tea.Cmd { return show("", "Audit log: all connections") }
	return show(w.conn.Name, "Audit log: "+w.conn.Name)
}

// notebookAction runs the SQL editor's text as a notebook and saves the report. Only statements that read are
// run (see internal/notebook); the others are named in the report.
func (w *Workspace) notebookAction() tea.Cmd {
	q, ok := w.tab().(*queryTab)
	if !ok || q.ed == nil {
		return w.a.say("open a SQL editor tab first: the notebook is its text")
	}
	text := q.ed.Text()
	if strings.TrimSpace(text) == "" {
		return w.a.say("the editor is empty")
	}
	title := q.Title()
	w.a.push(newForm("Save a notebook report", []formField{
		{Key: "path", Label: "File", Kind: fText, Value: "notebook.html"},
		{Key: "format", Label: "Format", Kind: fChoice, Options: []string{"html", "markdown"}, Value: "html"},
		{Key: "title", Label: "Title", Kind: fText, Value: title},
	}, func(v map[string]string) tea.Cmd {
		path := strings.TrimSpace(v["path"])
		if path == "" {
			return w.a.say("the report needs a file name")
		}
		if v["format"] == "markdown" && strings.EqualFold(filepath.Ext(path), ".html") { // the default name follows the format
			path = strings.TrimSuffix(path, filepath.Ext(path)) + ".md"
		}
		sess, conn := w.sess, w.conn
		return w.a.ifFree(func() tea.Cmd {
			return w.liveCmd(func() func() tea.Cmd {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
				defer cancel()
				report, n := NotebookReport(ctx, sess, conn, text, v["title"], v["format"])
				err := writeAtomic(path, func(f io.Writer) error { _, err := io.WriteString(f, report); return err })
				return func() tea.Cmd {
					if err != nil {
						return w.a.fail(err)
					}
					return w.a.say("notebook report with %d cells saved to %s", n, path)
				}
			})
		}, path)
	}))
	return nil
}

// NotebookReport runs text as a notebook on sess and renders it ("markdown", else HTML). It returns the report
// and the number of cells. Both front ends and the -notebook flag call it, so they produce the same document.
func NotebookReport(ctx context.Context, sess db.Session, conn config.Connection, text, title, format string) (string, int) {
	cells := notebook.Parse(sess.Caps().Dialect, text)
	outs := notebook.Run(ctx, sess, cells, notebook.Options{})
	m := notebook.Meta{Title: strings.TrimSpace(title), Connection: conn.Name, Database: sess.CurrentDatabase(), Server: sess.ServerInfo(), When: time.Now()}
	if format == "markdown" || format == "md" {
		return notebook.Markdown(m, cells, outs), len(cells)
	}
	return notebook.HTML(m, cells, outs), len(cells)
}
