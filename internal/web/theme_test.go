package web

import (
	"manydb/internal/config"
	"os"
	"path/filepath"
	"testing"
)

func TestWebThemeResolvesNamesAndFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "t.toml")
	os.WriteFile(f, []byte("[theme.colors]\nwarn = \"#111111\"\n"), 0o600)
	got := webTheme(config.Theme{Name: "sunset-light", File: f, Colors: map[string]string{"ok": "#222222"}})
	c := got["Colors"].(map[string]string)
	if got["Name"] != "light" || c["accent"] != webPalettes["sunset-light"]["accent"] || c["warn"] != "#111111" || c["ok"] != "#222222" {
		t.Fatalf("theme = %v", got)
	}
	if webTheme(config.Theme{Name: "auto"})["Name"] != "auto" {
		t.Fatal("auto must pass through to prefers-color-scheme")
	}
}

// A Ghostty theme reaches the browser in full, with the colours the terminal uses, and light ones as light.
func TestWebThemeGhostty(t *testing.T) {
	for name, want := range map[string]string{"Catppuccin Mocha": "dark", "Catppuccin Latte": "light"} {
		got := webTheme(config.Theme{Name: name})
		g, _, _ := config.GhosttyPalette(name)
		c := got["Colors"].(map[string]string)
		if got["Name"] != want || c["canvas"] == "" || c["panel"] != g["window_bg"] {
			t.Fatalf("%s: %v", name, got)
		}
		for k, v := range g {
			if k != "tab_active_bg" && c[k] != v { // the page marks the active tab with an underline instead
				t.Errorf("%s: %s = %s, the terminal uses %s", name, k, c[k], v)
			}
		}
	}
}

// The messages and the quiet text of the named built-in themes can be read on the page's canvas and panel (styles.css of the
// web app), an error on the tint of 8 % of its own colour that some are drawn on.
func TestWebPalettesAreReadable(t *testing.T) {
	grounds := map[string][]string{"dark": {"#16161e", "#1a1b26"}, "light": {"#eceff8", "#f6f7fc"}}
	for name, p := range webPalettes {
		for _, g := range grounds[webTheme(config.Theme{Name: name})["Name"].(string)] {
			for _, k := range []string{"error", "ok", "warn", "dim"} {
				on := g
				if k == "error" {
					on = config.Blend(g, p[k], 0.08)
				}
				if c := config.Contrast(p[k], on); c < 4.5 {
					t.Errorf("%s: %s %s has %.2f:1 on %s", name, k, p[k], c, g)
				}
			}
		}
	}
}
