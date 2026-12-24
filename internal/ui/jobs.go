// jobs.go: The jobs centre: background jobs, their status and the jobs dialog.

package ui

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/backup"
	"manydb/internal/keymap"
	"manydb/internal/menus"
)

type jobEntry struct {
	left     string // a stopped job: "stopped (…)", what stays of it
	id       int
	kind     string // import | export | backup | restore | search | diff
	title    string
	started  time.Time
	ended    time.Time
	done     bool
	err      error
	stopped  bool
	progress float64        // 0-1, -1 when unknown (the jobs report text, not fractions)
	note     string         // the last status line the job reported
	file     string         // what it wrote ("" = nothing to reveal)
	out      *backup.Output // what its tool printed (nil = it runs none)
	cancel   context.CancelFunc
}

// jobKind is the kind a job label stands for ("export a.csv" -> export).
func jobKind(label string) string {
	switch f := strings.Fields(label); {
	case len(f) == 0:
		return "export"
	case f[0] == "schema" || f[0] == "data":
		return "diff"
	default:
		return f[0]
	}
}

// addJob registers a job that is starting; it takes the file and the output noted in w.jobFile and w.jobOut.
func (w *Workspace) addJob(label string, cancel context.CancelFunc) *jobEntry {
	w.nextJob++
	e := &jobEntry{id: w.nextJob, kind: jobKind(label), title: label, started: time.Now(), progress: -1, cancel: cancel}
	if w.jobFile != "" {
		e.file, _ = filepath.Abs(w.jobFile)
		w.jobFile = ""
	}
	e.out, w.jobOut = w.jobOut, nil
	w.jobs = append(w.jobs, e)
	return e
}

// noting wraps a progress callback so the last status text the job shows is kept on its entry.
func (e *jobEntry) noting(w *Workspace, f func() tea.Cmd) func() tea.Cmd {
	return func() tea.Cmd {
		seq := w.a.toastSeq
		cmd := f()
		if w.a.toastSeq != seq {
			e.note = w.a.toast
		}
		return cmd
	}
}

// finish marks the job over and, when the terminal is unfocused, announces it.
func (e *jobEntry) finish(w *Workspace, err error, stopped bool) tea.Cmd {
	e.done, e.err, e.stopped, e.ended, e.cancel = true, err, stopped, time.Now(), nil
	if err == nil && !stopped {
		e.progress = 1
	}
	word := "finished"
	switch {
	case stopped:
		word = "stopped"
	case err != nil:
		word = "failed"
	}
	return w.a.finishSignal(fmt.Sprintf("%s %s: %s", w.conn.Name, e.title, word))
}

// stop cancels a running job.
func (e *jobEntry) stop() bool {
	if e.done || e.cancel == nil {
		return false
	}
	e.cancel()
	return true
}

func (e *jobEntry) status(spin string) string {
	switch {
	case !e.done:
		s := spin + " running " + e.elapsed()
		if e.note != "" {
			s += "  " + cleanReply(e.note)
		}
		return s
	case e.stopped:
		return "■ " + orDefault(e.left, "stopped")
	case e.err != nil:
		return "✗ " + strings.NewReplacer("\n", " ", "\t", " ").Replace(cleanReply(e.err.Error()))
	}
	return "✓ done in " + e.elapsed()
}

// speaks says whether message has something to read.
func (e *jobEntry) speaks() bool {
	return e.done && (e.err != nil || e.left != "" || e.out != nil && e.out.Count() > 0)
}

// message is all there is to read about a job that is over: why it failed or stopped, then what its tool printed.
func (e *jobEntry) message() []string {
	why := e.left
	if e.err != nil {
		why = strings.ReplaceAll(cleanReply(e.err.Error()), "\t", "  ")
	}
	var lines []string
	if why != "" {
		lines = strings.Split(why, "\n")
	}
	if e.out == nil {
		return lines
	}
	said := e.out.Lines()
	if n := len(said); n > 0 && e.err != nil && said[n-1] == "✗ "+cleanReply(e.err.Error()) { // the run dialog ends with it: it is on top here
		said = said[:n-1]
	}
	if len(said) > 0 {
		if why != "" {
			lines = append(lines, "", "Output:")
		}
		for _, l := range said {
			lines = append(lines, strings.ReplaceAll(l, "\t", "  "))
		}
	}
	return lines
}

// showMessage opens the whole message of a job, to scroll and to copy.
func (w *Workspace) showMessage(e *jobEntry) tea.Cmd {
	switch {
	case !e.done:
		return w.a.say("%s is still running", e.title)
	case !e.speaks():
		return w.a.say("%s has no message", e.title)
	}
	lines, title := e.message(), e.title
	switch {
	case e.err != nil:
		title = "✗ " + title
	case e.stopped:
		title = "■ " + title
	}
	w.a.push(&textViewDlg{title: title, danger: e.err != nil, lines: lines,
		actions: []viewAction{{Key: "c", Label: "c: copy", Do: func() tea.Cmd { return w.a.copyText(strings.Join(lines, "\n"), "the message") }}}})
	return nil
}

func (e *jobEntry) elapsed() string {
	end := e.ended
	if !e.done {
		end = time.Now()
	}
	return end.Sub(e.started).Round(100 * time.Millisecond).String()
}

// finishSignal rings the terminal bell and sends OSC 9 (iTerm2, Windows Terminal...) and OSC 777 (VTE, Konsole...)
// notifications, but only while the terminal is not focused. Terminals that know neither ignore them.
func (a *App) finishSignal(msg string) tea.Cmd {
	if !a.term.blurred {
		return nil
	}
	msg = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, msg)
	return tea.Raw("\a\x1b]9;" + msg + "\x07\x1b]777;notify;manydb;" + msg + "\x07")
}

// jobsDlg lists the workspace's jobs. Enter opens the whole message of the selected one, or the row menu (menus.Jobs, also m) when it has none; s stops, o opens the folder, d dismisses.
type jobsDlg struct {
	w        *Workspace
	sel, top int
	at       []int // the job that each line of the last View shows
}

func (w *Workspace) jobsAction() tea.Cmd {
	w.a.push(&jobsDlg{w: w})
	return nil
}

func (d *jobsDlg) cur() *jobEntry {
	if d.sel >= 0 && d.sel < len(d.w.jobs) {
		return d.w.jobs[d.sel]
	}
	return nil
}

// jobAction is one entry of menus.Jobs applied to e.
func (w *Workspace) jobAction(act string, e *jobEntry) tea.Cmd {
	switch act {
	case "cancel":
		if !e.stop() {
			return w.a.say("that job is not running")
		}
		return w.a.say("stopping %s…", e.title)
	case "message":
		return w.showMessage(e)
	case "reveal":
		if e.file == "" {
			return w.a.say("%s wrote no file", e.title)
		}
		return w.reveal(e.file)
	case "close":
		if !e.done {
			return w.a.say("stop the job before dismissing it")
		}
		for i, j := range w.jobs {
			if j == e {
				w.jobs = append(w.jobs[:i], w.jobs[i+1:]...)
				break
			}
		}
	}
	return nil
}

func (d *jobsDlg) Update(msg tea.Msg) (Overlay, tea.Cmd) {
	k, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return d, nil
	}
	e := d.cur()
	switch keymap.FromMsg(k) {
	case "esc", "q", "alt+J":
		return nil, nil
	case "down", "j", "ctrl+n":
		d.sel = min(d.sel+1, len(d.w.jobs)-1)
	case "up", "k", "ctrl+p":
		d.sel = max(d.sel-1, 0)
	case "s", "x":
		if e != nil {
			return d, d.w.jobAction("cancel", e)
		}
	case "o":
		if e != nil {
			return d, d.w.jobAction("reveal", e)
		}
	case "d", "delete":
		if e != nil {
			cmd := d.w.jobAction("close", e)
			d.sel = clamp(d.sel, 0, max(0, len(d.w.jobs)-1))
			return d, cmd
		}
	case "enter", "m":
		if e != nil && k.Keystroke() == "enter" && e.speaks() {
			return d, d.w.showMessage(e)
		}
		if e != nil {
			d.w.a.pushMenu(e.title, menus.Jobs, menus.Env{}, func(it menus.Item) tea.Cmd {
				cmd := d.w.jobAction(it.Action, e)
				d.sel = clamp(d.sel, 0, max(0, len(d.w.jobs)-1))
				return cmd
			})
		}
	}
	return d, nil
}

func (d *jobsDlg) View(th Theme, maxW, maxH int) string {
	w := min(maxW-4, 100)
	cw := w - 4
	vis := max(3, maxH-11) // the file of the selected job takes a line, the count of the others another
	if d.sel < d.top {
		d.top = d.sel
	}
	if d.sel >= d.top+vis {
		d.top = d.sel - vis + 1
	}
	d.top = clamp(d.top, 0, max(0, len(d.w.jobs)-vis))
	end := min(len(d.w.jobs), d.top+vis)
	var body []string
	d.at = nil
	for i := d.top; i < end; i++ {
		e := d.w.jobs[i]
		on := rowStyle(th, i == d.sel)
		left := on(th.Accent).Render(fit(e.kind, 8)) + on(th.Bold).Render(fit(e.title, max(10, cw/3)))
		stat := e.status(d.w.a.spinner())
		st := th.Dim
		switch {
		case e.err != nil:
			st = th.Err
		case e.done && !e.stopped:
			st = th.OK
		}
		body = append(body, listRow(th, i == d.sel, left+" ", on(st).Render(fit(stat, max(8, cw-width(left)-3))), cw))
		d.at = append(d.at, i)
		if e.file != "" && i == d.sel {
			d.at = append(d.at, i)
			body = append(body, th.Dim.Render("   "+e.file))
		}
	}
	if m := moreLine(th, d.top, len(d.w.jobs)-end); m != "" {
		body = append(body, m)
	}
	if len(body) == 0 {
		for _, l := range wordWrap("no jobs yet: imports, exports, backups, restores, searches and diffs show up here", cw-2) {
			body = append(body, th.Dim.Render("  "+l))
		}
	}
	enter := "Enter: menu"
	if e := d.cur(); e != nil && e.speaks() {
		enter = "Enter: message   m: menu"
	}
	return box(th, fmt.Sprintf("Background jobs · %s", d.w.conn.Name), body, "↑↓: move   s: stop   o: open folder   d: dismiss   "+enter+"   Esc: close", w)
}
