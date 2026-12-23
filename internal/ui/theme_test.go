package ui

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/config"
)

// T-P3-16: [theme.colors] entries that do nothing are reported.
func TestM18ThemeColorsWarn(t *testing.T) {
	e := colorsError(map[string]string{"accent": "notacolor", "nope": "#fff", "keyword": "#abc", "number": "208", "tag.mine": "#123456"})
	if !strings.Contains(e, `accent = "notacolor" is not a color`) || !strings.Contains(e, "nope is not a theme color") {
		t.Errorf("got %q", e)
	}
	if strings.Contains(e, "keyword") || strings.Contains(e, "number") || strings.Contains(e, "tag.mine") {
		t.Errorf("valid entries reported: %q", e)
	}
}

func TestM2ThemeTOML(t *testing.T) {
	out := ThemeTOML(config.Theme{Name: "light", Colors: map[string]string{"accent": "#123456"}})
	if !strings.HasPrefix(out, "[theme.colors]\n") || !strings.Contains(out, `"accent" = "#123456"`) || !strings.Contains(out, `"tag.local"`) {
		t.Fatalf("theme toml:\n%s", out)
	}
}

func TestM4ThemeNamesAndFile(t *testing.T) {
	for _, n := range []string{"Silver Dark", "jade-dark", "polaris_dark", "sunset-dark", "sunset-light"} {
		if namedPalettes[themeName(n)] == nil {
			t.Errorf("no palette for %q", n)
		}
	}
	dir := t.TempDir()
	file := filepath.Join(dir, "mine.toml")
	if err := os.WriteFile(file, []byte("[theme.colors]\naccent = \"#010203\"\nkeyword = \"#aabbcc\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	pal := palette(config.Theme{Name: "jade-dark", File: file, Colors: map[string]string{"keyword": "#ffffff"}})
	if pal["accent"] != "#010203" || pal["keyword"] != "#ffffff" || pal["string"] != namedPalettes["jade-dark"]["string"] {
		t.Fatalf("file colors must sit on the named palette, under [theme.colors]: %v", pal)
	}
	if themeError(config.Theme{File: filepath.Join(dir, "missing.toml")}) == "" {
		t.Error("a missing theme file must be reported")
	}
	termDark = false
	defer func() { termDark = true }()
	if palette(config.Theme{Name: "auto"})["accent"] != lightPalette["accent"] {
		t.Error("auto must follow a light terminal")
	}
}

func TestM5Ansi16Fallback(t *testing.T) {
	got := ansi16(map[string]string{"a": "#f7768e", "b": "#000000", "c": "red"})
	if got["b"] != "0" || got["c"] != "red" || got["a"] != "9" {
		t.Fatalf("%v", got)
	}
	t.Setenv("COLORTERM", "")
	t.Setenv("TERM", "xterm")
	t.Setenv("MANYDB_COLORS", "")
	if !limitedColors() {
		t.Fatal("plain xterm without COLORTERM is a 16-color terminal")
	}
	t.Setenv("COLORTERM", "truecolor")
	if limitedColors() {
		t.Fatal("truecolor must keep the palette")
	}
}

// A Ghostty theme colours the terminal UI with the shared Ghostty palette, text colour included.
func TestGhosttyThemePalette(t *testing.T) {
	g, _, _ := config.GhosttyPalette("Catppuccin Latte")
	p := palette(config.Theme{Name: "Catppuccin Latte"})
	for k, v := range g {
		if p[k] != v {
			t.Errorf("%s = %s, want %s", k, p[k], v)
		}
	}
	if p["driver.postgres"] != lightPalette["driver.postgres"] {
		t.Error("keys a Ghostty theme does not set come from the light palette")
	}
}

// Dim text on the highlighted row of a list is hard to read (2.4:1 in the dark theme): it takes the normal text color.
func TestSelectedRowHasNoDimText(t *testing.T) {
	for _, name := range []string{"dark", "light"} {
		th := NewTheme(config.Theme{Name: name})
		if got := rowStyle(th, true)(th.Dim).GetForeground(); got == th.Dim.GetForeground() {
			t.Errorf("%s: dim on the highlight", name)
		}
		if got := rowStyle(th, true)(th.Accent).GetForeground(); got == rowStyle(th, true)(th.Dim).GetForeground() {
			t.Errorf("%s: the accent must still tell itself from the text", name)
		}
	}
}
