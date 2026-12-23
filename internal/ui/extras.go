package ui

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/guard"
	"manydb/internal/notebook"
	"manydb/internal/schedule"
)

// startSchedules builds the runner for the [[schedule]] entries. A mistake in one of them is said once at start
// (the app still opens); with none configured nothing runs.
func (a *App) startSchedules() {
	d := a.d
	if len(d.Cfg.Schedules) == 0 {
		return
	}
	specs, err := schedule.Parse(d.Cfg.Schedules, d.Conns, d.Cfg.AlertTargets)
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
	a.sched.OnDeliveryFailed = func(s schedule.Spec, dl schedule.Delivery) {
		text := oneLine(cleanReply(dl.Failure(s.Name)))
		go func() { a.mcpUI <- func() tea.Cmd { return a.notify(true, text) } }()
	}
	if !d.NoTimers {
		a.sched.Start(context.Background())
	}
}

// scheduleLines renders the schedules as the dialog shows them, one block per schedule.
func scheduleLines(list []schedule.Status, leader bool) []string {
	var lines []string
	if !leader {
		lines = append(lines, "Another manydb is running the schedules; this shows what it logged.", "")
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
		if to := s.Outlets(); len(to) > 0 {
			lines = append(lines, "   alerts go to "+oneLine(cleanReply(strings.Join(to, ", "))))
		}
		for _, d := range s.Deliveries {
			lines = append(lines, "   "+deliveryLine(d))
		}
		lines = append(lines, "")
	}
	return lines
}

// deliveryLine says how the latest attempt to send an alert to one target went.
func deliveryLine(d schedule.Delivery) string {
	kind := map[bool]string{true: "test alert", false: "alert"}[d.Test]
	if d.Error == "" {
		return fmt.Sprintf("✓ %s sent to %s %s", kind, oneLine(cleanReply(d.Target)), ago(d.Time))
	}
	tries := ""
	if d.Tries > 1 {
		tries = fmt.Sprintf(" (%d tries)", d.Tries)
	}
	return fmt.Sprintf("✗ %s not delivered to %s %s: %s%s", kind, oneLine(cleanReply(d.Target)), ago(d.Time), oneLine(cleanReply(d.Error)), tries)
}

// testAlert sends a test alert to everything the schedule's alerts go to and shows how each went.
func (a *App) testAlert(name string) tea.Cmd {
	return tea.Batch(a.say("Sending a test alert for %s…", oneLine(cleanReply(name))), liveCmd(func() func() tea.Cmd {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		ds, err := a.sched.SendTest(ctx, name)
		return func() tea.Cmd {
			if err != nil {
				return a.fail(err)
			}
			var lines []string
			failed := false
			for _, d := range ds {
				lines = append(lines, deliveryLine(d))
				failed = failed || d.Error != ""
			}
			a.push(&textViewDlg{title: "Test alert: " + oneLine(cleanReply(name)), danger: failed, lines: lines})
			return nil
		}
	}))
}

// pickTestAlert asks which schedule to send a test alert for (at once when only one sends its alerts anywhere).
func (a *App) pickTestAlert(names []string) tea.Cmd {
	if len(names) == 1 {
		return a.testAlert(names[0])
	}
	var items []pickItem
	for _, n := range names {
		items = append(items, pickItem{Label: oneLine(cleanReply(n)), Value: n})
	}
	a.push(&pickerDlg{title: "Send a test alert for", items: items, onPick: func(it pickItem, _ bool) tea.Cmd { return a.testAlert(it.Value.(string)) }})
	return nil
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
			`every = "5m"`, `alert = "> 0"            # or "rows > 100", "changed"; leave out for no alert`, `targets = ["ops"]       # optional: the [[alert_target]]s it is sent to`, `notify = "..."          # optional shell command, run when the alert starts`,
			"", "[[alert_target]]", `name = "ops"`, `type = "slack"           # or "webhook", "email"`, `url_cmd = "..."         # a command that prints the webhook URL`}})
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
					return a.counted(1-boolInt(run.Alert), "Schedule %s ran: %d rows%s", name, run.Rows, map[bool]string{true: ", ALERT", false: ""}[run.Alert])
				}
			})
		}})
	}
	var testable []string
	for _, s := range list {
		if len(s.Outlets()) > 0 {
			testable = append(testable, s.Name)
		}
	}
	if len(testable) > 0 {
		acts = append(acts, viewAction{Key: "t", Label: "t: send a test alert", Do: func() tea.Cmd { return a.pickTestAlert(testable) }})
	}
	a.push(&textViewDlg{title: "Scheduled queries", lines: scheduleLines(list, a.sched.Leader() || a.d.NoTimers), actions: acts})
	return nil
}

// auditLines renders audit entries newest first: when and who, then the statement and its error, both indented.
func auditLines(es []guard.Entry) []string {
	lines := make([]string, 0, len(es))
	for i := len(es) - 1; i >= 0; i-- {
		e := es[i]
		l := fmt.Sprintf("%s  %-4s %s  %s", e.Time.Local().Format("2006-01-02 15:04:05"), e.UI, oneLine(cleanReply(e.User)), oneLine(cleanReply(e.Connection)))
		lines = append(lines, l, "  "+oneLine(cleanReply(e.Statement)))
		switch {
		case e.Unknown:
			lines = append(lines, "  ? "+oneLine(cleanReply(e.Error)))
		case !e.OK:
			lines = append(lines, "  ✗ "+oneLine(cleanReply(e.Error)))
		}
	}
	return lines
}

// auditStyle dims the line that starts an entry and shows an error in red.
func auditStyle(th Theme, line string) lipgloss.Style {
	switch {
	case strings.HasPrefix(line, "  ✗ "):
		return th.Err
	case strings.HasPrefix(line, "  ? "):
		return th.Warn
	case strings.HasPrefix(line, "  "):
		return lipgloss.NewStyle()
	}
	return th.Dim
}

// auditLogAction shows the newest audit entries of this connection (all connections with "a", a filter with "/",
// older entries with "o").
func (w *Workspace) auditLogAction() tea.Cmd {
	a := w.a
	sec := a.d.Cfg.Security
	if !sec.Audit {
		return a.say("the audit log is off: set audit = true under [security]")
	}
	var show func(conn, text string) tea.Cmd
	show = func(conn, text string) tea.Cmd {
		q := guard.Query{Connection: conn, Filter: text, Limit: guard.PageSize, Text: guard.PageText}
		var es []guard.Entry
		var older string
		return a.offLoop("", func() (err error) { es, older, err = guard.ReadPage(sec.AuditFile, q); return err }, func(err error) tea.Cmd {
			if err != nil {
				return a.fail(err)
			}
			dlg := &textViewDlg{title: "Audit log: " + cmp.Or(conn, "all connections"), lines: auditLines(es), style: auditStyle}
			if len(es) == 0 {
				dlg.lines = []string{"no statements logged yet"}
				if text != "" {
					dlg.lines = []string{"nothing matches " + strconv.Quote(text)}
				}
			}
			if text != "" {
				dlg.title += " · " + strconv.Quote(text)
			}
			acts := []viewAction{{Key: "/", Label: "/: filter", Do: func() tea.Cmd {
				f := newForm("Filter the audit log", []formField{{Key: "text", Label: "Text", Kind: fText, Value: text, Hint: "in the statement, user, connection or error; empty shows all"}},
					func(v map[string]string) tea.Cmd { return show(conn, strings.TrimSpace(v["text"])) })
				f.onCancel = func() tea.Cmd { return show(conn, text) }
				a.push(f)
				return nil
			}}}
			if conn != "" {
				acts = append(acts, viewAction{Key: "a", Label: "a: all connections", Do: func() tea.Cmd { return show("", text) }})
			}
			dlg.actions = acts
			reading := false
			if older != "" {
				dlg.actions = append(slices.Clip(acts), viewAction{Key: "o", Label: "o: load older", Do: func() tea.Cmd {
					a.push(dlg)  // an action closes its dialog: the log stays, where it was scrolled to
					if reading { // the same page twice otherwise
						return nil
					}
					reading, q.Before = true, older
					var es []guard.Entry
					var next string
					page := q
					return a.offLoop("", func() (err error) { es, next, err = guard.ReadPage(sec.AuditFile, page); return err }, func(err error) tea.Cmd {
						reading = false
						if err != nil {
							return a.fail(err)
						}
						dlg.lines = append(dlg.lines, auditLines(es)...)
						if older = next; older == "" {
							dlg.actions = acts
						}
						if len(es) == 0 {
							return a.say("no older entries")
						}
						return nil
					})
				}})
			}
			a.push(dlg)
			return nil
		})
	}
	return show(w.conn.Name, "")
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
		if err := w.elsewhere(); err != nil {
			return w.a.fail(err)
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
					return w.a.did("notebook report with %d cells saved to %s", n, path)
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
