// notice.go: The three looks of a message on the status line: done (✓), failed (✗), and everything else (•).

package ui

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// did is say for something that was done: it alone gets the green check mark.
func (a *App) did(format string, args ...any) tea.Cmd {
	failed := a.trouble != "" // notify turns the message into an error then
	cmd := a.say(format, args...)
	a.toastDone = !failed
	return cmd
}

// counted is did when n things were done, and say when there was none.
func (a *App) counted(n int, format string, args ...any) tea.Cmd {
	if n > 0 {
		return a.did(format, args...)
	}
	return a.say(format, args...)
}

// toastLook is the mark and the style of the latest message. The mark says what it is, not the colour alone.
func (a *App) toastLook(base lipgloss.Style) (mark string, st lipgloss.Style) {
	mark, st = "•", base.Foreground(lipgloss.Color(a.th.pal["status_fg"]))
	switch {
	case a.toastErr:
		mark, st = "✗", base.Foreground(lipgloss.Color(a.th.pal["error"])).Bold(true)
	case a.toastDone:
		mark, st = "✓", base.Foreground(lipgloss.Color(a.th.pal["ok"]))
	}
	return mark, st
}

// toastView draws the latest message on the background of base.
func (a *App) toastView(base lipgloss.Style) string {
	mark, st := a.toastLook(base)
	return st.Render(" " + mark + " " + a.toast + " ")
}

// statusFits says whether the status line has room for a notice beside its left part.
func (a *App) statusFits(notice string) bool { return width(notice)+4 <= a.w-width(a.statusLeft()) }

// inPanel: the message does not fit its line, so it is shown whole over the body (noticePanel). Anything but an error may
// take the whole status line first.
func (a *App) inPanel() bool {
	switch {
	case a.toast == "":
		return false
	case a.zen(): // it shares the top bar with the place
		l, _ := a.topParts()
		return width(a.toast)+5 > a.w-width(l)
	}
	return !a.statusFits(a.toast) && (a.toastErr || width(a.toast)+4 > a.w)
}

// noticePanel is a message too long for its line, in full over the last lines of the body (at most maxH of them).
func (a *App) noticePanel(maxH int) []string {
	if !a.inPanel() || maxH < 2 {
		return nil
	}
	mark, st := a.toastLook(a.th.Popup)
	out := []string{st.Render(strings.Repeat("─", a.w))}
	for i, l := range wordWrap(mark+" "+a.toast, a.w-2) {
		if i == maxH-1 {
			out[i] = st.Render(fit(" "+strings.TrimSpace(ansi.Strip(out[i])), a.w-1) + "…")
			break
		}
		out = append(out, st.Render(fit(" "+l, a.w)))
	}
	return out
}
