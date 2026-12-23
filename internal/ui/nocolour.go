// nocolour.go: A terminal without colours (NO_COLOR, TERM=dumb): what a colour says elsewhere is said by reverse
// video, underline and marks. With 16 colours the marks and the underline help the few colours there are.

package ui

import (
	"os"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
)

// noColours is set when the terminal draws none; NewTheme and the grid read it.
var noColours bool

// ProgramOptions are the options of the terminal UI's program. Bubble Tea takes every attribute away from a terminal
// that calls itself dumb. One that shows a full-screen program at all has reverse video, and without it neither the
// cursor nor the selection could be seen.
func ProgramOptions() []tea.ProgramOption {
	opts := []tea.ProgramOption{tea.WithoutCatchPanics()}
	if os.Getenv("TERM") == "dumb" {
		opts = append(opts, tea.WithColorProfile(colorprofile.ASCII))
	}
	return opts
}

// colourProfile takes over what Bubble Tea found out about the terminal.
func (a *App) colourProfile(p colorprofile.Profile) {
	if none := p == colorprofile.NoTTY || p == colorprofile.ASCII; none != noColours || p != drawnColours {
		noColours, drawnColours = none, p
		a.th = NewTheme(a.d.Cfg.Theme)
	}
}

// fewColours: the terminal draws 16 colours or none, so a row's state is not left to its background alone.
func fewColours() bool {
	return noColours || drawnColours == colorprofile.ANSI || limitedColors()
}

// withoutColours is t for a terminal that draws no colours, t itself (but for the underline of an edited cell) for every other one.
func withoutColours(t Theme) Theme {
	if noColours {
		t.SelRow, t.TabActive, t.Prefix = t.SelRow.Reverse(true), t.TabActive.Reverse(true), t.Prefix.Reverse(true)
		t.SelCell = t.SelCell.Reverse(true) // bold, which tells the cursor from the selection around it
		t.SelBlur = t.SelRow.Faint(true)
	}
	if fewColours() {
		t.Modified = t.Modified.Underline(true)
	}
	return t
}

// rowMark is the cell between a row's number and its values: without colours, or with 16, it says what happens to the row.
func rowMark(r *gridRow) string {
	switch {
	case !fewColours():
	case r.State == rowNew:
		return "+"
	case r.State == rowDeleted:
		return "-"
	case len(r.Dirty) > 0:
		return "*"
	}
	return " "
}
