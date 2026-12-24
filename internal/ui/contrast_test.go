package ui

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"

	"manydb/internal/config"
)

// builtinThemes are the themes of the program's own, and one Ghostty theme of each kind.
func builtinThemes() []string {
	out := []string{"dark", "light", "Catppuccin Mocha", "Catppuccin Latte", "Dracula", "Nord"}
	for n := range namedPalettes {
		out = append(out, n)
	}
	return out
}

// drawnWith runs f as on a terminal with the colours of p.
func drawnWith(p colorprofile.Profile, f func()) {
	was := drawnColours
	drawnColours = p
	defer func() { drawnColours = was }()
	f()
}

// pairOf is the contrast st is drawn with; plain text has the theme's text colour.
func pairOf(th Theme, st lipgloss.Style) float64 {
	fg := st.GetForeground()
	if fg == (lipgloss.NoColor{}) {
		fg = lipgloss.Color(th.pal["fg"])
	}
	return contrast(fg, st.GetBackground())
}

// states are the styles the program draws text with on a background of its own.
func states(th Theme) map[string]lipgloss.Style {
	e := &Editor{}
	num, kw := lipgloss.NewStyle().Foreground(th.Number.GetForeground()), lipgloss.NewStyle().Foreground(th.Keyword.GetForeground())
	out := map[string]lipgloss.Style{
		"cursor": th.SelCell, "active tab": th.TabActive, "idle tab": th.TabIdle, "prefix": th.Prefix, "status": th.StatusBar, "status key": th.StatusKey,
		"selected": th.SelRow, "selected, not focused": th.SelBlur, "edited": th.Modified, "header": th.HeaderCell, "sort key": th.on(th.HeaderCell, th.Accent),
		"popup": th.Popup, "notice": th.Notice, "error notice": th.on(th.Notice, th.Err), "done notice": th.on(th.Notice, th.OK),
		"status error": th.on(th.StatusBar, th.Err), "status warning": th.on(th.StatusBar, th.Warn), "status dim": th.on(th.StatusBar, th.Dim), "popup dim": th.on(th.Popup, th.Dim),
		"placeholder": th.on(th.CurRow, th.Dim),
	}
	for name, row := range map[string]lipgloss.Style{"new": th.New, "deleted": th.Deleted, "stripe": th.AltRow, "current row": th.CurRow} {
		out[name], out[name+" NULL"], out[name+" number"], out[name+" bool"] = row, th.on(row, th.Null), th.on(row, num), th.on(row, kw)
	}
	for name, k := range map[string]tokKind{"text": tkText, "keyword": tkKeyword, "string": tkString, "comment": tkComment, "number": tkNumber} {
		out["selected "+name], out["cursor line "+name], out["statement "+name] = e.styleFor(th, int(k)|keySel), e.styleFor(th, int(k)|keyCurLine), e.styleFor(th, int(k)|keyStmt)
	}
	for name, st := range map[string]lipgloss.Style{"accent": th.Accent, "error": th.Err, "ok": th.OK, "warning": th.Warn, "dim": th.Dim} {
		out["selected list row "+name] = rowStyle(th, true)(st)
	}
	for _, tag := range []string{"local", "testing", "development", "staging", "production"} {
		out["tag "+tag] = th.TagStyle(tag, "")
	}
	return out
}

func TestEveryStateCanBeRead(t *testing.T) {
	for _, p := range []colorprofile.Profile{colorprofile.TrueColor, colorprofile.ANSI256} {
		for _, name := range builtinThemes() {
			drawnWith(p, func() {
				th := NewTheme(config.Theme{Name: name})
				for state, st := range states(th) {
					if c := pairOf(th, st); c < minContrast {
						t.Errorf("%s, %s: %s has a contrast of %.2f", name, p, state, c)
					}
				}
			})
		}
	}
}

// The colours of a theme on its own page are the theme's: running text has to be readable, a mark at least visible.
func TestThemeColoursOnThePage(t *testing.T) {
	for name, pal := range map[string]map[string]string{"dark": darkPalette, "light": lightPalette, "silver-dark": namedPalettes["silver-dark"], "jade-dark": namedPalettes["jade-dark"],
		"polaris-dark": namedPalettes["polaris-dark"], "sunset-dark": namedPalettes["sunset-dark"], "sunset-light": namedPalettes["sunset-light"]} {
		for key, least := range map[string]float64{"fg": minContrast, "dim": minContrast, "comment": minContrast, "keyword": minContrast, "string": minContrast, "number": minContrast,
			"accent": 3, "error": 3, "ok": 3, "warn": 3} {
			for _, ground := range []string{"window_bg", "editor_bg"} {
				if c := contrast(lipgloss.Color(pal[key]), lipgloss.Color(pal[ground])); c < least {
					t.Errorf("%s: %s on %s has a contrast of %.2f", name, key, ground, c)
				}
			}
		}
	}
}

// with16 makes the terminal one of 16 colours for the rest of the test.
func with16(t *testing.T) {
	t.Setenv("MANYDB_COLORS", "16")
	drawnColours = colorprofile.ANSI
	t.Cleanup(func() { drawnColours = colorprofile.TrueColor })
}

func TestSixteenColours(t *testing.T) {
	with16(t)
	for _, name := range builtinThemes() {
		th := NewTheme(config.Theme{Name: name})
		for state, st := range states(th) {
			if c := pairOf(th, st); c < minContrast {
				t.Errorf("%s: %s has a contrast of %.2f", name, state, c)
			}
		}
		seen := map[string]string{}
		for state, st := range map[string]lipgloss.Style{"current row": th.CurRow, "selected": th.SelRow, "cursor": th.SelCell, "edited": th.Modified, "new": th.New, "deleted": th.Deleted} {
			bg := hexOf(drawnAs(st.GetBackground()))
			if seen[bg] != "" {
				t.Errorf("%s: %s and %s have one background", name, state, seen[bg])
			}
			seen[bg] = state
			if st.GetForeground() == (lipgloss.NoColor{}) {
				t.Errorf("%s: %s leaves the text to the terminal's own colour", name, state)
			}
		}
	}
	th := NewTheme(config.Theme{Name: "dark", Colors: map[string]string{"selection": "2", "new_row": "#ff00ff", "sel_cell": "1"}})
	if th.pal["selection"] != "2" || th.pal["new_row"] != "13" && th.pal["new_row"] != "5" || th.pal["cell_selection"] != "1" {
		t.Errorf("the user's own colours must stay: %s %s %s", th.pal["selection"], th.pal["new_row"], th.pal["cell_selection"])
	}
}

// What a commit will change is marked with 16 colours as it is without any.
func TestRowMarksWithSixteenColours(t *testing.T) {
	with16(t)
	h := newHarness(t, nil)
	h.a.Update(tea.ColorProfileMsg{Profile: colorprofile.ANSI})
	h.connect()
	h.openCustomers()
	h.press("l", "e")
	h.typeText("a")
	h.press("enter", "down", "down")
	h.prefix("delete")
	h.want("1*│")
	h.want("3-│")
	h.press("up", "up")
	h.prefix("i")
	h.want("+│")
}

// Two states with one background cannot be told apart, also where the terminal has 256 colours.
func TestStatesHaveBackgroundsOfTheirOwn(t *testing.T) {
	for _, p := range []colorprofile.Profile{colorprofile.TrueColor, colorprofile.ANSI256} {
		for _, name := range append([]string{"dark", "light"}, builtinThemes()[6:]...) {
			drawnWith(p, func() {
				th, seen := NewTheme(config.Theme{Name: name}), map[string]string{}
				for state, st := range map[string]lipgloss.Style{"page": th.EditorBG, "stripe": th.AltRow, "current row": th.CurRow, "selected": th.SelRow, "cursor": th.SelCell,
					"edited": th.Modified, "new": th.New, "deleted": th.Deleted} {
					bg := hexOf(drawnAs(st.GetBackground()))
					if other := seen[bg]; other != "" && !(strings.Contains(state+other, "deleted") && strings.Contains(state+other, "current row")) { // the line through a deleted row tells it
						t.Errorf("%s, %s: %s and %s are both %s", name, p, state, other, bg)
					}
					seen[bg] = state
				}
			})
		}
	}
}

// A colour of the user's own, by code or by number, is changed only on a background where it cannot be read.
func TestReadableChangesNoMoreThanItMust(t *testing.T) {
	th := NewTheme(config.Theme{Name: "dark", Colors: map[string]string{"comment": "#364a82", "string": "60", "number": "#ffffff"}})
	if th.Comment.GetForeground() != lipgloss.Color("#364a82") {
		t.Error("the colour itself must stay")
	}
	for _, st := range []lipgloss.Style{th.on(th.SelRow, th.Comment), th.on(th.SelRow, th.String)} {
		if c := pairOf(th, st); c < minContrast {
			t.Errorf("contrast %.2f", c)
		}
	}
	if got := th.on(th.SelRow, th.Number).GetForeground(); got != th.Number.GetForeground() {
		t.Errorf("a readable colour changed to %v", got)
	}
}

// Titles and key hints in the accent can be read on the page and the sidebar of every Ghostty theme that has a colour for it, and an accent of the user's own stays as it is.
func TestAccentTextCanBeRead(t *testing.T) {
	below := 0
	for _, name := range config.GhosttyThemes() {
		th := NewTheme(config.Theme{Name: name})
		for what, st := range map[string]lipgloss.Style{"Accent": th.Accent, "Title": th.Title, "Key": th.Key} {
			for _, ground := range []string{"window_bg", "sidebar_bg"} {
				bg := lipgloss.Color(th.pal[ground])
				if c := contrast(st.GetForeground(), bg); c < minContrast {
					below++
					if max(contrast(lipgloss.Color("#ffffff"), bg), contrast(lipgloss.Color("#000000"), bg)) > 5 {
						t.Errorf("%s: %s has %.2f:1 on %s", name, what, c, ground)
					}
				}
			}
		}
	}
	if below > 6 {
		t.Errorf("%d below %.1f:1", below, minContrast)
	}
	th := NewTheme(config.Theme{Name: "Rose Pine Dawn", Colors: map[string]string{"accent": "#ffcc00"}})
	if want := lipgloss.Color("#ffcc00"); th.Accent.GetForeground() != want || th.Title.GetForeground() != want || th.Key.GetForeground() != want {
		t.Error("the accent the user set must stay")
	}
}
