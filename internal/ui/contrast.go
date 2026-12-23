// contrast.go: Text that can be read on its background: the contrast as the terminal draws the two colours.

package ui

import (
	"fmt"
	"image/color"
	"math"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
)

// minContrast is the WCAG minimum for text, the one the web page keeps too.
const minContrast = 4.5

// drawnColours is what the terminal can draw: with 256 colours two colours of a theme can end up as the same one.
var drawnColours = colorprofile.TrueColor

// drawnAs is c as the terminal draws it.
func drawnAs(c color.Color) color.Color {
	if drawnColours == colorprofile.ANSI256 || drawnColours == colorprofile.ANSI {
		c = drawnColours.Convert(c)
	}
	if b, ok := c.(ansi.BasicColor); ok && int(b) < len(ansiRGB) {
		v := ansiRGB[b]
		return color.RGBA{uint8(v[0]), uint8(v[1]), uint8(v[2]), 255}
	}
	return c
}

func luminance(c color.Color) float64 {
	r, g, b, _ := c.RGBA()
	f := func(v uint32) float64 {
		x := float64(v>>8) / 255
		if x <= 0.04045 {
			return x / 12.92
		}
		return math.Pow((x+0.055)/1.055, 2.4)
	}
	return 0.2126*f(r) + 0.7152*f(g) + 0.0722*f(b)
}

// contrast is the WCAG contrast (1 to 21) of two colours as the terminal draws them.
func contrast(a, b color.Color) float64 {
	x, y := luminance(drawnAs(a)), luminance(drawnAs(b))
	return (max(x, y) + 0.05) / (min(x, y) + 0.05)
}

func hexOf(c color.Color) string {
	r, g, b, _ := c.RGBA()
	return fmt.Sprintf("#%02x%02x%02x", r>>8, g>>8, b>>8)
}

// readable is fg when it can be read on bg. Otherwise it is fg mixed with as much of text, the colour of plain text
// there, as it takes, and when text cannot be read either, with black or white.
func readable(fg, bg, text color.Color) color.Color {
	if contrast(fg, bg) >= minContrast {
		return fg
	}
	pole := color.Color(lipgloss.Color("#ffffff"))
	if black := lipgloss.Color("#000000"); contrast(black, bg) > contrast(pole, bg) {
		pole = black
	}
	from := fg
	_, basic := bg.(ansi.BasicColor) // on a terminal with 16 colours there is nothing to mix
	for _, to := range []color.Color{text, pole} {
		for f := 0.1; f < 1 && !basic; f += 0.1 {
			if c := lipgloss.Color(blend(hexOf(from), hexOf(to), f)); contrast(c, bg) >= minContrast {
				return c
			}
		}
		if contrast(to, bg) >= minContrast {
			return to
		}
		from = to
	}
	return pole
}

// on is st on the background (and with the attributes) of surface, its colour changed only when it could not be read there.
func (t Theme) on(surface, st lipgloss.Style) lipgloss.Style {
	bg, text, none := surface.GetBackground(), surface.GetForeground(), color.Color(lipgloss.NoColor{})
	st = st.Inherit(surface)
	fg := st.GetForeground()
	if noColours || fg == none || bg == none {
		return st
	}
	if text == none {
		text = lipgloss.Color(t.pal["fg"])
	}
	return st.Foreground(readable(fg, bg, text))
}
