package web

import (
	"manydb/internal/config"
	"maps"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/BurntSushi/toml"
)

// webPalettes colour the web variables (see web/src/utils/theme.ts) for the named built-in themes.
// shortcut: a small copy of the palette names, not the terminal's full tables; the terminal's exact colours are the upgrade.
var webPalettes = map[string]map[string]string{
	"silver-dark":  {"accent": "#b4bcc8", "error": "#e07a7a", "ok": "#9fc59a", "warn": "#d6b46a", "dim": "#8a909a", "border": "#3d424b", "selection": "#2f343c"},
	"jade-dark":    {"accent": "#4fc4a0", "error": "#ec7b84", "ok": "#7fd38a", "warn": "#d9b25a", "dim": "#7d9189", "border": "#2f4a43", "selection": "#26403a"},
	"polaris-dark": {"accent": "#6fa8ff", "error": "#ff7b8f", "ok": "#8fd694", "warn": "#f0c36a", "dim": "#8793ad", "border": "#344061", "selection": "#2a3556"},
	"sunset-dark":  {"accent": "#ff9a5c", "error": "#ff6b81", "ok": "#a8d672", "warn": "#ffc857", "dim": "#a0908a", "border": "#523a35", "selection": "#45302b"},
	"sunset-light": {"accent": "#d9622b", "accent_text": "#b34d1d", "error": "#be2447", "ok": "#38780a", "warn": "#985e09", "dim": "#76685f", "border": "#e0cfc5", "selection": "#f6e3d8"},
}

// webTheme resolves config.Theme for the browser: Name is dark | light | auto (what data-theme and
// prefers-color-scheme understand), Colors the named palette (a Ghostty theme's in full, the same as the terminal's),
// then the theme file, then [theme.colors].
func webTheme(t config.Theme) map[string]any {
	name, colors := t.Name, map[string]string{}
	for k, v := range webPalettes[name] {
		colors[k] = v
	}
	if g, dark, ok := config.GhosttyPalette(name); ok && webPalettes[name] == nil {
		colors = g
		// the page's own surfaces, which the built-in palettes leave to the stylesheet
		colors["canvas"], colors["panel"], colors["rule"], colors["faint"] = g["sidebar_bg"], g["window_bg"], config.Blend(g["window_bg"], g["fg"], 0.12), g["comment"]
		colors["syn_fn"], colors["syn_type"] = g["color.cyan"], g["color.amber"] // the editor's function and type names
		// the terminal fills the active tab with the accent; the page marks it with the accent underline instead, so
		// the tab's text keeps the page's text colour and contrast ([theme.colors] tab_active_bg still sets it)
		delete(colors, "tab_active_bg")
		name = map[bool]string{true: "dark", false: "light"}[dark]
	}
	if strings.HasSuffix(name, "-light") || name == "light" {
		name = "light"
	} else if name != "auto" {
		name = "dark"
	}
	var file map[string]string
	if t.File != "" {
		file = themeFileColors(expandDir(t.File)) // an unreadable file leaves the palette as is
	}
	for _, set := range []map[string]string{file, t.Colors} {
		if set["accent"] != "" { // an accent of the user's own is the colour of its text too, as in the terminal
			delete(colors, "accent_text")
		}
		maps.Copy(colors, set)
	}
	return map[string]any{"Name": name, "Colors": colors}
}

// themeFileCache keeps the last [theme] file's colours by path and mtime: /api/meta is called often, the file rarely changes.
var themeFileCache struct {
	sync.Mutex
	path   string
	mod    time.Time
	colors map[string]string
}

func themeFileColors(path string) map[string]string {
	st, err := os.Stat(path)
	if err != nil {
		return nil
	}
	c := &themeFileCache
	c.Lock()
	defer c.Unlock()
	if c.path == path && c.mod.Equal(st.ModTime()) {
		return c.colors
	}
	var f struct {
		Colors map[string]string
		Theme  struct{ Colors map[string]string }
	}
	if _, err := toml.DecodeFile(path, &f); err != nil {
		return nil
	}
	out := map[string]string{}
	for _, m := range []map[string]string{f.Colors, f.Theme.Colors} {
		for k, v := range m {
			out[k] = v
		}
	}
	c.path, c.mod, c.colors = path, st.ModTime(), out
	return out
}
