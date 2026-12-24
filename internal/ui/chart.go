// chart.go: Text charts drawn from a result (single and multi series).

package ui

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"manydb/internal/db"
)

// chartLines draws the result as text bars scaled to the pane width.
// back is the key that shows the grid again, for the header.
// shortcut: a line chart is drawn as bars too (the web draws a real line); the rows are the series either way.
func chartLines(th Theme, rv *resultView, back string, W, H int) []string {
	spec, _ := db.ParseChart(rv.stmt)
	if spec.Kind == "" {
		spec.Kind = "bar"
	}
	s, err := db.Chart(rv.raw, spec)
	if err != nil {
		return []string{"", "  " + th.Err.Render("✗ "+err.Error())}
	}
	for i := range s.Labels {
		s.Labels[i] = oneLine(s.Labels[i])
	}
	for i := range s.Series {
		s.Series[i].Name = oneLine(s.Series[i].Name)
	}
	if len(s.Series) > 1 {
		return multiChartLines(th, spec.Kind, s, back, W, H)
	}
	idx := make([]int, len(s.Values))
	total := 0.0
	for i, v := range s.Values {
		idx[i], total = i, total+max(v, 0)
	}
	if spec.Kind == "pie" {
		sort.SliceStable(idx, func(a, b int) bool { return s.Values[idx[a]] > s.Values[idx[b]] })
	}
	lw, vw := 0, 0
	vals := make([]string, len(idx))
	for k, i := range idx {
		vals[k] = strconv.FormatFloat(s.Values[i], 'f', -1, 64)
		if spec.Kind == "pie" && total > 0 {
			vals[k] += fmt.Sprintf(" (%.0f%%)", 100*max(s.Values[i], 0)/total)
		}
		lw, vw = max(lw, width(s.Labels[i])), max(vw, width(vals[k]))
	}
	lw = min(lw, max(8, W/3))
	ax := newBarAxis(spec.Kind, W-lw-vw-6, s.Values)
	lines := []string{th.Dim.Render(fmt.Sprintf(" %s chart · %d points · %s: back to the grid · b: add to a metrics board", spec.Kind, len(idx), back))}
	for k, i := range idx {
		if len(lines) >= H-1 && k < len(idx)-1 {
			lines = append(lines, th.Dim.Render(fmt.Sprintf("  … %d more", len(idx)-k)))
			break
		}
		lines = append(lines, "  "+fit(s.Labels[i], lw)+" "+ax.bar(th, "█", s.Values[i])+" "+padLeft(vals[k], vw))
	}
	return lines
}

// barAxis places bars that share one scale. With negative values it has a zero line: they go to the left of it.
type barAxis struct {
	low, high   float64 // the scale; zero is always on it
	left, right int     // the cells on each side of zero
	line        bool    // the zero line is drawn, in a cell of its own
}

// newBarAxis is the axis for lists in w cells. A pie has none: its negative values count as zero.
func newBarAxis(kind string, w int, lists ...[]float64) barAxis {
	a := barAxis{right: max(1, w)}
	for _, l := range lists {
		for _, v := range l {
			a.low, a.high = min(a.low, v), max(a.high, v)
		}
	}
	if kind == "pie" {
		a.low = 0
	}
	if a.low < 0 {
		cells := max(2, w-1)
		a.line, a.left = true, cells
		if a.high > 0 { // both sides show at least a cell
			a.left = clamp(int(a.low/(a.low-a.high)*float64(cells)+0.5), 1, cells-1)
		}
		a.right = cells - a.left
	}
	return a
}

// bar is v drawn with fill, as wide as the axis. A value that is not zero shows at least one cell.
func (a barAxis) bar(th Theme, fill string, v float64) string {
	size := func(v, end float64, cells int) int {
		if v <= 0 || end <= 0 {
			return 0
		}
		return clamp(int(v/end*float64(cells)+0.5), 1, cells)
	}
	n := size(v, a.high, a.right)
	right := th.Accent.Render(strings.Repeat(fill, n)) + strings.Repeat(" ", a.right-n)
	if !a.line {
		return right
	}
	n = size(-v, -a.low, a.left)
	return strings.Repeat(" ", a.left-n) + th.Accent.Render(strings.Repeat(fill, n)) + th.Border.Render("│") + right
}

var seriesFill = []string{"█", "▓", "▒", "░"}

// multiChartLines draws grouped bars: one row per series under each label, with a legend line first.
func multiChartLines(th Theme, kind string, s db.ChartSeries, back string, W, H int) []string {
	var legend []string
	var all [][]float64
	for i, ser := range s.Series {
		all = append(all, ser.Values)
		legend = append(legend, th.Accent.Render(seriesFill[i%len(seriesFill)])+" "+ser.Name)
	}
	lines := []string{th.Dim.Render(fmt.Sprintf(" %s chart · %d points · ", kind, len(s.Labels))) + strings.Join(legend, "  ") + th.Dim.Render("  · "+back+": grid")}
	lw := 0
	for _, l := range s.Labels {
		lw = max(lw, width(l))
	}
	lw = min(lw, max(8, W/3))
	ax := newBarAxis(kind, W-lw-14, all...)
	for k, label := range s.Labels {
		if len(lines)+len(s.Series) > H-1 && k < len(s.Labels)-1 {
			lines = append(lines, th.Dim.Render(fmt.Sprintf("  … %d more", len(s.Labels)-k)))
			break
		}
		for i, ser := range s.Series {
			name := ""
			if i == 0 {
				name = label
			}
			lines = append(lines, "  "+fit(name, lw)+" "+ax.bar(th, seriesFill[i%len(seriesFill)], ser.Values[k])+" "+fmt.Sprint(ser.Values[k]))
		}
	}
	return lines
}
