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

// Errors, warnings, successes and text in the accent can be read in every theme: a colour that could be read before is kept, another one keeps its hue.
func TestGhosttyColoursAreReadable(t *testing.T) {
	_, themes := ghosttyThemes()
	kept, stopped := 0, 0
	for _, name := range GhosttyThemes() {
		p, _, _ := GhosttyPalette(name)
		for key, ansi := range map[string]int{"error": 1, "ok": 2, "warn": 3, "accent_text": 4} {
			on := func(c string) float64 { // on the page and the sidebar, a message also under a tint of 8 % of the colour itself
				worst := 21.0
				for _, g := range []string{p["window_bg"], p["sidebar_bg"]} {
					if worst = min(worst, Contrast(c, g)); key != "accent_text" {
						worst = min(worst, Contrast(c, Blend(g, c, 0.08)))
					}
				}
				return worst
			}
			c, first := p[key], themes[name].c[ansi]
			if b := themes[name].c[ansi+8]; dist(b, p["window_bg"]) > dist(first, p["window_bg"]) {
				first = b
			}
			switch {
			case on(first) >= 4.5:
				if kept++; c != first {
					t.Errorf("%s: %s is %s, want the theme's %s", name, key, c, first)
				}
			case on(c) >= 4.5:
			case max(on("#ffffff"), on("#000000")) < 4.5: // no colour can be read on both
				if stopped++; on(c) < on(first) {
					t.Errorf("%s: %s went from %.2f:1 to %.2f:1", name, key, on(first), on(c))
				}
			default:
				t.Errorf("%s: %s %s has %.2f:1, the theme's %s %.2f:1", name, key, c, on(c), first, on(first))
			}
		}
	}
	if stopped > 8 {
		t.Errorf("%d colours stay below 4.5:1, want no more than the 8 of the two themes with a background of middle lightness", stopped)
	}
	t.Logf("%d of %d colours kept, %d stay below 4.5:1", kept, 4*len(GhosttyThemes()), stopped)
}
