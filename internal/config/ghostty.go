package config

import (
	_ "embed"
	"fmt"
	"math"
	"slices"
	"strings"
	"sync"
)

// Ghostty's themes, as Ghostty ships them (iTerm2-Color-Schemes, MIT, see ghostty-themes.LICENSE), one per line:
// name, background, foreground, palette 0-15. `make ghostty-themes` regenerates the file.
//
//go:embed ghostty-themes.tsv
var ghosttyTSV string

type ghosttyTheme struct {
	bg, fg string
	c      [16]string
}

var ghosttyThemes = sync.OnceValues(func() ([]string, map[string]ghosttyTheme) {
	var names []string
	m := map[string]ghosttyTheme{}
	for _, l := range strings.Split(strings.TrimSpace(ghosttyTSV), "\n") {
		f := strings.Split(l, "\t")
		if len(f) != 19 {
			continue
		}
		t := ghosttyTheme{bg: f[1], fg: f[2]}
		copy(t.c[:], f[3:])
		names, m[f[0]] = append(names, f[0]), t
	}
	return names, m
})

// GhosttyThemes lists Ghostty's theme names, the way Ghostty spells them (theme.name = "Catppuccin Mocha").
func GhosttyThemes() []string { n, _ := ghosttyThemes(); return n }

// GhosttyPalette is the Ghostty theme name as a full palette of theme colour keys, and whether its background is
// dark. Both UIs colour themselves from it, so a Ghostty theme looks the same in the terminal and the browser.
func GhosttyPalette(name string) (pal map[string]string, dark, ok bool) {
	_, m := ghosttyThemes()
	t, ok := m[name]
	if !ok {
		return nil, false, false
	}
	bg, fg, c := t.bg, t.fg, t.c
	dark = luma(bg) < 0.5
	// of a normal and a bright ANSI colour, the one further from the background, so it stays readable on it
	far := func(a, b string) string {
		if dist(a, bg) >= dist(b, bg) {
			return a
		}
		return b
	}
	accent, keyword, green, red, yellow, cyan := far(c[4], c[12]), far(c[5], c[13]), far(c[2], c[10]), far(c[1], c[9]), far(c[3], c[11]), far(c[6], c[14])
	mix := func(f float64) string { return Blend(bg, fg, f) } // f of the way from the background to the text
	side := Blend(bg, "#000000", 0.04)
	if dark {
		side = Blend(bg, "#000000", 0.18)
	}
	head := mix(0.10)
	// quiet is mix(f), or as much more of the text as it takes to be read on every ground it is drawn on; the text itself
	// where that has no more contrast.
	quiet := func(f float64) string {
		for ; f < 1; f += 0.02 {
			c := mix(f)
			if !slices.ContainsFunc([]string{bg, side, head}, func(ground string) bool { return Contrast(c, ground) < minContrast }) {
				return c
			}
		}
		return fg
	}
	// shade is c, or a lighter (on a dark theme) or darker shade of it that can be read on the page and the sidebar, also under a
	// tint of the colour itself. Not a step towards the text: the hue says what it is. The terminal moves it once more where it
	// draws it on a bar or a marked row.
	shade := func(c string, tint float64) string {
		onBoth := func(c string) float64 { return min(Contrast(c, Blend(bg, c, tint)), Contrast(c, Blend(side, c, tint))) }
		pole := "#000000"
		if onBoth("#ffffff") > onBoth(pole) {
			pole = "#ffffff"
		}
		for f := 0.0; f < 1; f += 0.02 {
			if c := Blend(c, pole, f); onBoth(c) >= minContrast {
				return c
			}
		}
		return pole
	}
	message := func(c string) string { return shade(c, 0.08) } // an error, a warning or a success; the web draws the tint behind an error
	dim := quiet(0.6)
	pal = map[string]string{
		"fg": fg, "dim": dim, "comment": quiet(0.45), "border": mix(0.22), "grid_line": mix(0.22),
		"accent": accent, "accent_text": shade(accent, 0), "error": message(red), "ok": message(green), "warn": message(yellow), "keyword": keyword, "string": green, "number": yellow,
		"header_bg": head, "status_bg": head, "tabs_bg": head, "notification_bg": head, "status_fg": fg, "popup_bg": mix(0.07),
		"alt_row": mix(0.04), "selection": Blend(bg, accent, 0.25),
		"sel_cell": accent, "cell_selection": accent, "tab_active_bg": accent, "sel_cell_fg": bg,
		"prefix_bg": yellow, "prefix_fg": bg,
		"modified_row": Blend(bg, yellow, 0.18), "new_row": Blend(bg, green, 0.18), "deleted_row": Blend(bg, red, 0.18),
		"editor_bg": bg, "window_bg": bg, "sidebar_bg": side,
		"tag.local": green, "tag.testing": cyan, "tag.development": accent, "tag.staging": yellow, "tag.production": red,
	}
	for k, v := range presetColors(red, green, yellow, accent, keyword, cyan, far(c[13], c[5]), dim) {
		pal[k] = v
	}
	return pal, dark, true
}

func rgb(c string) (r, g, b float64) {
	var x, y, z int
	fmt.Sscanf(c, "#%02x%02x%02x", &x, &y, &z)
	return float64(x), float64(y), float64(z)
}

func luma(c string) float64 { r, g, b := rgb(c); return (0.2126*r + 0.7152*g + 0.0722*b) / 255 }

// minContrast is the WCAG minimum for text.
const minContrast = 4.5

// Luminance is the WCAG relative luminance (0 to 1) of a colour given as 0 to 255.
func Luminance(r, g, b float64) float64 {
	f := func(v float64) float64 {
		if v /= 255; v <= 0.04045 {
			return v / 12.92
		}
		return math.Pow((v+0.055)/1.055, 2.4)
	}
	return 0.2126*f(r) + 0.7152*f(g) + 0.0722*f(b)
}

// Contrast is the WCAG contrast (1 to 21) of two #rrggbb colours.
func Contrast(a, b string) float64 {
	x, y := Luminance(rgb(a)), Luminance(rgb(b))
	return (max(x, y) + 0.05) / (min(x, y) + 0.05)
}

func dist(a, b string) float64 {
	r1, g1, b1 := rgb(a)
	r2, g2, b2 := rgb(b)
	return math.Sqrt((r1-r2)*(r1-r2) + (g1-g2)*(g1-g2) + (b1-b2)*(b1-b2))
}

// Blend mixes two #rrggbb colours, f of the way from a to b; anything else returns a unchanged.
func Blend(a, b string, f float64) string {
	var ar, ag, ab, br, bg, bb int
	if _, err := fmt.Sscanf(a, "#%02x%02x%02x", &ar, &ag, &ab); err != nil {
		return a
	}
	if _, err := fmt.Sscanf(b, "#%02x%02x%02x", &br, &bg, &bb); err != nil {
		return a
	}
	mix := func(x, y int) int { return x + int(float64(y-x)*f) }
	return fmt.Sprintf("#%02x%02x%02x", mix(ar, br), mix(ag, bg), mix(ab, bb))
}

// ColorPresets are the colours both UIs offer for a connection, a tag or a sidebar item, with the code a pick is
// stored as. A stored preset follows the theme: ThemedColor swaps it for the theme's own colour of that name.
var ColorPresets = [][2]string{
	{"red", "#f7768e"}, {"orange", "#ff9e64"}, {"amber", "#e0af68"}, {"green", "#9ece6a"}, {"teal", "#73daca"},
	{"cyan", "#7dcfff"}, {"blue", "#7aa2f7"}, {"purple", "#bb9af7"}, {"pink", "#f5a3c7"}, {"grey", "#a9b1d6"},
}

// presetAlias are older swatches (the sidebar's) stored under codes of their own.
var presetAlias = map[string]string{"#4fc4a0": "teal", "#ff9a5c": "orange", "gray": "grey", "yellow": "amber", "magenta": "purple", "violet": "purple"}

// PresetName is the preset a stored colour is (by code or by name, any case), "" for a colour of the user's own.
func PresetName(c string) string {
	c = strings.ToLower(strings.TrimSpace(c))
	if n, ok := presetAlias[c]; ok {
		return n
	}
	for _, p := range ColorPresets {
		if c == p[0] || c == p[1] {
			return p[0]
		}
	}
	return ""
}

// ThemedColor is c as the theme draws it: a preset becomes the palette's "color.<name>", anything else stays.
func ThemedColor(pal map[string]string, c string) string {
	if n := PresetName(c); n != "" && pal["color."+n] != "" {
		return pal["color."+n]
	}
	return c
}

// presetColors are the preset names as a Ghostty theme draws them, from its terminal colours.
func presetColors(red, green, yellow, blue, magenta, cyan, pink, dim string) map[string]string {
	return map[string]string{
		"color.red": red, "color.orange": Blend(red, yellow, 0.5), "color.amber": yellow, "color.green": green,
		"color.teal": Blend(green, cyan, 0.5), "color.cyan": cyan, "color.blue": blue, "color.purple": magenta,
		"color.pink": pink, "color.grey": dim,
	}
}
