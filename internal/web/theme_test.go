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

// Text in the accent has a shade of its own in a theme that needs one, and the user's accent where one is set.
func TestWebAccentText(t *testing.T) {
	light := webTheme(config.Theme{Name: "Rose Pine Dawn"})["Colors"].(map[string]string)
	if config.Contrast(light["accent_text"], light["panel"]) < 4.5 || light["accent_text"] == light["accent"] {
		t.Errorf("accent %s, its text %s", light["accent"], light["accent_text"])
	}
	for _, name := range []string{"Rose Pine Dawn", "sunset-light"} {
		if c := webTheme(config.Theme{Name: name, Colors: map[string]string{"accent": "#112233"}})["Colors"].(map[string]string); c["accent"] != "#112233" || c["accent_text"] != "" { // unset: the page uses the accent
			t.Errorf("%s: %v", name, c)
		}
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
			for _, k := range []string{"error", "ok", "warn", "dim", "accent_text"} {
				if p[k] == "" { // accent_text is the accent where that can be read
					k = "accent"
				}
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
