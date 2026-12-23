// nocolour.go: A terminal without colours (NO_COLOR, TERM=dumb): what a colour says elsewhere is said by reverse
// video, underline and marks.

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

// withoutColours is t for a terminal that draws no colours, t itself for every other one.
func withoutColours(t Theme) Theme {
	if noColours {
		t.SelRow, t.TabActive, t.Prefix = t.SelRow.Reverse(true), t.TabActive.Reverse(true), t.Prefix.Reverse(true)
		t.SelCell = t.SelCell.Reverse(true) // bold, which tells the cursor from the selection around it
		t.Modified, t.SelBlur = t.Modified.Underline(true), t.SelRow.Faint(true)
	}
	return t
}

// rowMark is the cell between a row's number and its values: without colours it says what happens to the row.
func rowMark(r *gridRow) string {
	switch {
	case !noColours:
	case r.State == rowNew:
		return "+"
	case r.State == rowDeleted:
		return "-"
	case len(r.Dirty) > 0:
		return "*"
	}
	return " "
}
