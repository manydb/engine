// clipboard.go: Clipboard: setting it, the copied toast, and the copy-as formats.

package ui

import (
	"errors"
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/clip"
)

// clipMsg reports how setClip copied: via "osc52" cannot be confirmed, err means nothing could copy (T-P2-12).
type clipMsg struct {
	via string
	err error
}

// setClip copies text with OSC 52 through internal/clip over SSH (the user's machine), else with the system
// clipboard tool, else with Bubble Tea's OSC 52; the clipMsg it ends with corrects the caller's "copied" toast.
// osc52Max is about where terminals start to drop an OSC 52 copy.
const osc52Max = 100 << 10

func setClip(text string) tea.Cmd {
	return func() tea.Msg {
		if clip.Available() && clip.Write(text) == nil {
			if len(text) > osc52Max { // sent, but many terminals drop a sequence this long without a word: say so
				return clipMsg{via: "osc52-big"}
			}
			return nil
		}
		if clip.System(text) == nil {
			return nil
		}
		if !clip.TerminalMayCopy() {
			return clipMsg{err: errors.New("Could not copy (no clipboard available)")}
		}
		return tea.BatchMsg{tea.SetClipboard(text), func() tea.Msg { return clipMsg{via: "osc52"} }}
	}
}

var (
	readSystemClip = clip.Read   // tests put a clipboard of their own here
	clipWait       = time.Second // how long the terminal gets before the user is told that it did not answer
)

// clipLateMsg comes when the terminal had its time to answer the n-th read of the clipboard.
type clipLateMsg struct{ n int }

var errClipEmpty = errors.New("nothing pasted: the clipboard is empty")

// readClip asks for the clipboard; its text comes as a tea.ClipboardMsg. As in setClip the system tool comes first, but
// not over SSH, where it would read the server's clipboard. Many terminals never answer the OSC 52 query, or ask the user
// first: an answer after clipLateMsg still counts.
func (a *App) readClip() tea.Cmd {
	a.clipAsked++
	n, read, wait := a.clipAsked, readSystemClip, clipWait
	return func() tea.Msg {
		if !clip.Available() {
			if text, err := read(); err == nil {
				return tea.ClipboardMsg{Content: text}
			}
		}
		if !clip.TerminalMayCopy() {
			return clipLateMsg{n}
		}
		return tea.BatchMsg{tea.ReadClipboard, tea.Tick(wait, func(time.Time) tea.Msg { return clipLateMsg{n} })}
	}
}

// clipLate says that nothing came, and what works in every terminal.
func (a *App) clipLate(m clipLateMsg) tea.Cmd {
	if m.n != a.clipAsked || a.clipAnswered == m.n {
		return nil
	}
	return a.fail(errors.New("the terminal did not hand over the clipboard: paste with its own key (Cmd+V or Ctrl+Shift+V)"))
}

// clipDone turns a failed copy into ✗ and marks a copy that only went to the terminal as such.
func (a *App) clipDone(m clipMsg) tea.Cmd {
	if m.err != nil {
		return a.fail(m.err)
	}
	via := " (via terminal, OSC 52)"
	if m.via == "osc52-big" {
		via = " (via terminal, OSC 52: over 100 KB, some terminals drop it)"
	}
	if !a.toastErr && strings.Contains(a.toast, "copied") && !strings.HasSuffix(a.toast, via) {
		a.toast += via
	}
	return nil
}

// copyCells copies what was formatted from g. An empty value is copied too: keeping quiet would leave the older text for the next paste.
func (a *App) copyCells(g *Grid, text, what string) tea.Cmd {
	switch {
	case g == nil || g.empty():
		return a.say("nothing to copy")
	case text == "":
		return tea.Batch(setClip(""), a.did("copied an empty value"))
	}
	return a.copyText(text, what)
}

// copyColumn copies every loaded value of the cursor's column; more says where the rest is ("" when there is none).
func (a *App) copyColumn(g *Grid, more string) tea.Cmd {
	if g == nil || g.empty() {
		return a.copyCells(g, "", "")
	}
	what := fmt.Sprintf("%s of %s", plural(len(g.Rows), "value"), g.Cols[g.col].Name)
	if more != "" {
		what = "only the loaded " + what + ": " + more
	}
	return a.copyCells(g, g.CopyColumn(), what)
}

func (a *App) copyText(text, what string) tea.Cmd {
	return tea.Batch(setClip(text), a.did("copied %s", what))
}

// pushCopyAs asks for one of the formats, then runs do with it.
func (a *App) pushCopyAs(title string, formats []CopyFormat, do func(CopyFormat) tea.Cmd) {
	var items []pickItem
	for _, f := range formats {
		items = append(items, pickItem{Label: string(f), Value: f})
	}
	a.push(&pickerDlg{title: title, items: items, onPick: func(it pickItem, _ bool) tea.Cmd { return do(it.Value.(CopyFormat)) }})
}

// structFormats are the copy-as formats that make sense for column / index definitions.
var structFormats = []CopyFormat{FmtCSVHeader, FmtJSON, FmtMarkdown, FmtPlain, FmtHTML}

// structCopyAs copies the column (or index) definitions as CSV / JSON / Markdown...; selected rows, else all.
func (t *tableTab) structCopyAs() tea.Cmd {
	g := t.editGrid()
	if g == nil || len(g.Rows) == 0 {
		return t.ws.a.say("the structure is still loading")
	}
	what := map[bool]string{true: "index definitions", false: "column definitions"}[t.view == viewIndex]
	t.ws.a.pushCopyAs("Copy "+what+" as", structFormats, func(f CopyFormat) tea.Cmd {
		r0, r1 := 0, len(g.Rows)-1
		if g.selecting {
			r0, _, r1, _ = g.selection()
		}
		return t.copy(g.FormatRect(r0, 0, r1, len(g.Cols)-1, f, t.ref.Name), what)
	})
	return nil
}
