package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGhosttyThemes(t *testing.T) {
	if n := len(GhosttyThemes()); n < 1000 {
		t.Fatalf("%d Ghostty themes, want all of them (1000+)", n)
	}
	p, dark, ok := GhosttyPalette("Catppuccin Mocha")
	if !ok || !dark || p["window_bg"] != "#1e1e2e" || p["fg"] != "#cdd6f4" || p["accent"] == "" {
		t.Fatalf("Catppuccin Mocha: ok=%v dark=%v %v", ok, dark, p)
	}
	if _, dark, ok := GhosttyPalette("Catppuccin Latte"); !ok || dark {
		t.Fatalf("Catppuccin Latte: ok=%v dark=%v, want a light theme", ok, dark)
	}
	if _, _, ok := GhosttyPalette("catppuccin mocha"); ok {
		t.Fatal("names match as Ghostty spells them")
	}
	dir := t.TempDir()
	for name, bad := range map[string]bool{"Catppuccin Mocha": false, "No Such Theme": true} {
		f := filepath.Join(dir, "config.toml")
		os.WriteFile(f, []byte("[theme]\nname = \""+name+"\"\n"), 0o600)
		_, err := Load(f)
		if (err != nil) != bad || (bad && !strings.Contains(err.Error(), "Ghostty")) {
			t.Errorf("theme.name = %q: err = %v", name, err)
		}
	}
}

// A connection stored with a preset colour is drawn in the theme's colour of that name; its own colour stays.
func TestThemedColor(t *testing.T) {
	g, _, _ := GhosttyPalette("Gruvbox Dark")
	if got := ThemedColor(g, "#BB9AF7"); got != g["color.purple"] || got == "#bb9af7" {
		t.Fatalf("purple preset = %s, want Gruvbox's %s", got, g["color.purple"])
	}
	if got := ThemedColor(g, "teal"); got != g["color.teal"] {
		t.Fatalf("teal = %s", got)
	}
	if got := ThemedColor(g, "#123456"); got != "#123456" {
		t.Fatalf("a colour of the user's own changed to %s", got)
	}
}

// Labels, hints, comments and NULL marks can be read in every theme, as far as its own text can.
func TestGhosttyQuietTextIsReadable(t *testing.T) {
	grounds := []string{"window_bg", "sidebar_bg", "header_bg"}
	kept, stopped := 0, 0
	for _, name := range GhosttyThemes() {
		p, _, _ := GhosttyPalette(name)
		on := func(c string) float64 { // on the ground where it is hardest to read
			worst := 21.0
			for _, g := range grounds {
				worst = min(worst, Contrast(c, p[g]))
			}
			return worst
		}
		for key, share := range map[string]float64{"dim": 0.6, "comment": 0.45, "color.grey": 0.6} {
			c, first := p[key], Blend(p["window_bg"], p["fg"], share)
			switch {
			case on(first) >= 4.5: // it could be read before: the theme keeps its colour
				kept++
				if c != first {
					t.Errorf("%s: %s is %s, want %s", name, key, c, first)
				}
			case c == p["fg"]: // only where the text itself has hardly more
				stopped++
				if on(c) > 5 {
					t.Errorf("%s: %s is the text colour, which has %.2f:1", name, key, on(c))
				}
			case on(c) < 4.5:
				t.Errorf("%s: %s has %.2f:1, the text %.2f:1", name, key, on(c), on(p["fg"]))
			}
		}
	}
	t.Logf("%d colours kept, %d are the text colour, of %d", kept, stopped, 3*len(GhosttyThemes()))
}
