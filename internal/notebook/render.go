package notebook

import (
	"fmt"
	"html"
	"math"
	"strings"

	"webtuidb/internal/db"
)

// Markdown renders the report as GitHub-flavoured Markdown: notes as they are, statements in sql fences, results
// as tables. A chart cannot be drawn in Markdown, so its data is the table; the HTML report draws it.
func Markdown(m Meta, cells []Cell, outs []Output) string {
	var b strings.Builder
	if m.Title != "" {
		b.WriteString("# " + m.Title + "\n\n")
	}
	if l := m.line(); l != "" {
		b.WriteString("_" + l + "_\n\n")
	}
	for i, c := range cells {
		if c.Note != "" {
			b.WriteString(c.Note + "\n\n")
		}
		if strings.TrimSpace(c.SQL) == "" {
			continue
		}
		b.WriteString(fence(c.SQL) + "\n\n")
		o := outs[i]
		switch {
		case o.Skipped != "":
			b.WriteString("> " + o.Skipped + "\n\n")
		case o.Err != "":
			b.WriteString("> **Error:** " + strings.ReplaceAll(strings.TrimSpace(o.Err), "\n", "\n> ") + "\n\n")
		case o.Result != nil && o.Result.HasRows:
			b.WriteString(mdTable(o.Result) + "\n_" + took(o) + "_\n\n")
		case o.Result != nil:
			b.WriteString("_" + o.Result.Message + "_\n\n")
		}
	}
	return strings.TrimRight(b.String(), "\n") + "\n"
}

// fence wraps code in a fence longer than any run of backticks inside it.
func fence(code string) string {
	n, run := 3, 0
	for _, r := range code {
		if r == '`' {
			if run++; run >= n {
				n = run + 1
			}
		} else {
			run = 0
		}
	}
	f := strings.Repeat("`", n)
	return f + "sql\n" + code + "\n" + f
}

// mdCell makes a value safe inside a table cell: pipes escaped, line breaks as <br>, and markup characters that
// would turn data into formatting or HTML escaped.
func mdCell(s string) string {
	s = strings.NewReplacer("\\", "\\\\", "|", "\\|", "\r\n", "<br>", "\n", "<br>", "\r", "<br>", "<", "&lt;", ">", "&gt;", "`", "\\`", "*", "\\*", "_", "\\_", "[", "\\[").Replace(s)
	if s == "" {
		return " "
	}
	return s
}

func mdTable(res *db.Result) string {
	var b strings.Builder
	b.WriteString("|")
	for _, c := range res.Columns {
		b.WriteString(" " + mdCell(c.Name) + " |")
	}
	b.WriteString("\n|")
	for range res.Columns {
		b.WriteString(" --- |")
	}
	b.WriteString("\n")
	for _, r := range res.Rows {
		b.WriteString("|")
		for i := range res.Columns {
			var v any
			if i < len(r) {
				v = r[i]
			}
			b.WriteString(" " + mdCell(cellText(v)) + " |")
		}
		b.WriteString("\n")
	}
	if len(res.Rows) == 0 {
		b.WriteString("\n_no rows_\n")
	}
	return b.String()
}

const css = `body{font:15px/1.5 system-ui,sans-serif;max-width:60rem;margin:2rem auto;padding:0 1rem;color:#1a1a1a;background:#fff}
h1{font-size:1.6rem;margin:0 0 .2rem}.meta,.took{color:#666;font-size:.85rem}
pre{background:#f4f4f2;padding:.7rem .9rem;overflow:auto;font:13px/1.45 ui-monospace,Menlo,monospace;border-radius:4px}
table{border-collapse:collapse;font:13px/1.4 ui-monospace,Menlo,monospace;margin:.4rem 0}
th,td{border:1px solid #d8d8d4;padding:.25rem .55rem;text-align:left;vertical-align:top;white-space:pre-wrap}
th{background:#f4f4f2}td.n{text-align:right}td.null{color:#999}.wrap{overflow:auto}
.err{color:#a11;border-left:3px solid #a11;padding-left:.7rem;white-space:pre-wrap}.skip{color:#666;border-left:3px solid #bbb;padding-left:.7rem}
svg{max-width:100%;height:auto;margin:.4rem 0}.note p{margin:.5rem 0}
@media(prefers-color-scheme:dark){body{background:#16161a;color:#e6e6e6}pre,th{background:#24242b}th,td{border-color:#3a3a44}.meta,.took,.skip{color:#9a9aa6}}`

// HTML renders the report as one self-contained page: no scripts, no outside requests, everything from the
// database escaped. Notes are shown as text with their headings; charts are inline SVG.
func HTML(m Meta, cells []Cell, outs []Output) string {
	var b strings.Builder
	title := m.Title
	if title == "" {
		title = "Notebook"
	}
	b.WriteString("<!doctype html>\n<html lang=\"en\"><head><meta charset=\"utf-8\"><meta name=\"viewport\" content=\"width=device-width,initial-scale=1\">" +
		"<meta http-equiv=\"Content-Security-Policy\" content=\"default-src 'none'; style-src 'unsafe-inline'\">" +
		"<title>" + html.EscapeString(title) + "</title><style>" + css + "</style></head><body>\n")
	b.WriteString("<h1>" + html.EscapeString(title) + "</h1>\n")
	if l := m.line(); l != "" {
		b.WriteString("<p class=\"meta\">" + html.EscapeString(l) + "</p>\n")
	}
	for i, c := range cells {
		if c.Note != "" {
			b.WriteString("<div class=\"note\">" + noteHTML(c.Note) + "</div>\n")
		}
		if strings.TrimSpace(c.SQL) == "" {
			continue
		}
		b.WriteString("<pre>" + html.EscapeString(c.SQL) + "</pre>\n")
		o := outs[i]
		switch {
		case o.Skipped != "":
			b.WriteString("<p class=\"skip\">" + html.EscapeString(o.Skipped) + "</p>\n")
		case o.Err != "":
			b.WriteString("<p class=\"err\">" + html.EscapeString(strings.TrimSpace(o.Err)) + "</p>\n")
		case o.Result != nil && o.Result.HasRows:
			if c.Chart != nil {
				if series, err := db.Chart(o.Result, *c.Chart); err != nil {
					b.WriteString("<p class=\"skip\">" + html.EscapeString("No chart: "+err.Error()) + "</p>\n")
				} else {
					b.WriteString(svgChart(c.Chart.Kind, series))
				}
			}
			b.WriteString(htmlTable(o.Result))
			b.WriteString("<p class=\"took\">" + html.EscapeString(took(o)) + "</p>\n")
		case o.Result != nil:
			b.WriteString("<p class=\"took\">" + html.EscapeString(o.Result.Message) + "</p>\n")
		}
	}
	b.WriteString("</body></html>\n")
	return b.String()
}

// noteHTML shows a note as escaped text: # headings become headings, blank lines split paragraphs. Nothing in a
// note is interpreted as HTML.
func noteHTML(note string) string {
	var b strings.Builder
	var para []string
	flush := func() {
		if len(para) > 0 {
			b.WriteString("<p>" + strings.Join(para, "<br>") + "</p>")
			para = nil
		}
	}
	for _, l := range strings.Split(note, "\n") {
		t := strings.TrimSpace(l)
		level := 0
		for level < len(t) && level < 6 && t[level] == '#' {
			level++
		}
		switch {
		case t == "":
			flush()
		case level > 0 && len(t) > level && t[level] == ' ':
			flush()
			h := min(level+1, 6) // the report's title is the h1
			fmt.Fprintf(&b, "<h%d>%s</h%d>", h, html.EscapeString(strings.TrimSpace(t[level:])), h)
		default:
			para = append(para, html.EscapeString(l))
		}
	}
	flush()
	return b.String()
}

func htmlTable(res *db.Result) string {
	var b strings.Builder
	b.WriteString("<div class=\"wrap\"><table><thead><tr>")
	for _, c := range res.Columns {
		b.WriteString("<th>" + html.EscapeString(c.Name) + "</th>")
	}
	b.WriteString("</tr></thead><tbody>\n")
	for _, r := range res.Rows {
		b.WriteString("<tr>")
		for i := range res.Columns {
			var v any
			if i < len(r) {
				v = r[i]
			}
			class := ""
			switch v.(type) {
			case int64, uint64, float64:
				class = " class=\"n\""
			}
			if db.IsNull(v) {
				class = " class=\"null\""
			}
			b.WriteString("<td" + class + ">" + html.EscapeString(cellText(v)) + "</td>")
		}
		b.WriteString("</tr>\n")
	}
	if len(res.Rows) == 0 {
		fmt.Fprintf(&b, "<tr><td class=\"null\" colspan=\"%d\">no rows</td></tr>\n", max(1, len(res.Columns)))
	}
	b.WriteString("</tbody></table></div>\n")
	return b.String()
}

var palette = []string{"#3b6fd4", "#d4763b", "#3ba56f", "#a64fc4", "#c4a33b", "#d43b5e"}

func num(f float64) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return "0"
	}
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.2f", f), "0"), ".")
}

// svgChart draws a bar, line or pie chart. Values that are not finite count as zero; a pie ignores negative
// values, which have no slice.
func svgChart(kind string, s db.ChartSeries) string {
	series := s.Series
	if len(series) == 0 {
		series = []db.NamedSeries{{Values: s.Values}}
	}
	n := len(s.Labels)
	if n == 0 {
		return ""
	}
	clean := func(f float64) float64 {
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0
		}
		return f
	}
	const W, H, left, bottom, top = 720.0, 320.0, 56.0, 44.0, 14.0
	var b strings.Builder
	fmt.Fprintf(&b, "<svg viewBox=\"0 0 %d %d\" width=\"%d\" role=\"img\" aria-label=\"%s chart\" xmlns=\"http://www.w3.org/2000/svg\" font-family=\"system-ui,sans-serif\" font-size=\"11\">", int(W), int(H), int(W), html.EscapeString(kind))
	if kind == "pie" {
		total := 0.0
		vals := series[0].Values
		for _, v := range vals {
			if v = clean(v); v > 0 {
				total += v
			}
		}
		if total <= 0 {
			return "<p class=\"skip\">No chart: a pie needs positive values.</p>\n"
		}
		cx, cy, r, at := 160.0, H/2, 130.0, -math.Pi/2
		for i, v := range vals {
			if v = clean(v); v <= 0 || i >= n {
				continue
			}
			frac := v / total
			end := at + frac*2*math.Pi
			color := palette[i%len(palette)]
			if frac >= 0.9999 {
				fmt.Fprintf(&b, "<circle cx=\"%s\" cy=\"%s\" r=\"%s\" fill=\"%s\"/>", num(cx), num(cy), num(r), color)
			} else {
				large := 0
				if frac > 0.5 {
					large = 1
				}
				fmt.Fprintf(&b, "<path d=\"M%s %s L%s %s A%s %s 0 %d 1 %s %s Z\" fill=\"%s\"/>", num(cx), num(cy), num(cx+r*math.Cos(at)), num(cy+r*math.Sin(at)), num(r), num(r), large, num(cx+r*math.Cos(end)), num(cy+r*math.Sin(end)), color)
			}
			if i < 14 {
				y := 24 + float64(i)*20
				fmt.Fprintf(&b, "<rect x=\"330\" y=\"%s\" width=\"11\" height=\"11\" fill=\"%s\"/><text x=\"347\" y=\"%s\" fill=\"currentColor\">%s (%s%%)</text>", num(y-10), color, num(y), html.EscapeString(clip(s.Labels[i], 40)), num(frac*100))
			}
			at = end
		}
		b.WriteString("</svg>\n")
		return b.String()
	}
	lo, hi := 0.0, 0.0
	for _, sr := range series {
		for _, v := range sr.Values {
			v = clean(v)
			lo, hi = math.Min(lo, v), math.Max(hi, v)
		}
	}
	if hi == lo {
		hi = lo + 1
	}
	pw, ph := W-left-10, H-top-bottom
	y := func(v float64) float64 { return top + ph*(1-(clean(v)-lo)/(hi-lo)) }
	for i := 0; i <= 4; i++ { // five horizontal rules with their values
		v := lo + (hi-lo)*float64(i)/4
		fmt.Fprintf(&b, "<line x1=\"%s\" x2=\"%s\" y1=\"%s\" y2=\"%s\" stroke=\"currentColor\" stroke-opacity=\".15\"/><text x=\"%s\" y=\"%s\" text-anchor=\"end\" fill=\"currentColor\">%s</text>",
			num(left), num(W-10), num(y(v)), num(y(v)), num(left-6), num(y(v)+4), html.EscapeString(num(v)))
	}
	slot := pw / float64(n)
	every := int(math.Ceil(float64(n) / 12)) // at most a dozen labels under the axis
	for i, l := range s.Labels {
		if i%every == 0 {
			fmt.Fprintf(&b, "<text x=\"%s\" y=\"%s\" text-anchor=\"middle\" fill=\"currentColor\">%s</text>", num(left+slot*(float64(i)+.5)), num(H-bottom+16), html.EscapeString(clip(l, 12)))
		}
	}
	for si, sr := range series {
		color := palette[si%len(palette)]
		if kind == "line" {
			var pts []string
			for i, v := range sr.Values {
				if i < n {
					pts = append(pts, num(left+slot*(float64(i)+.5))+","+num(y(v)))
				}
			}
			fmt.Fprintf(&b, "<polyline points=\"%s\" fill=\"none\" stroke=\"%s\" stroke-width=\"2\"/>", strings.Join(pts, " "), color)
		} else {
			bw := slot * 0.8 / float64(len(series))
			for i, v := range sr.Values {
				if i >= n {
					break
				}
				y0, y1 := y(0), y(v)
				fmt.Fprintf(&b, "<rect x=\"%s\" y=\"%s\" width=\"%s\" height=\"%s\" fill=\"%s\"/>", num(left+slot*float64(i)+slot*0.1+bw*float64(si)), num(math.Min(y0, y1)), num(math.Max(bw-1, 1)), num(math.Abs(y1-y0)), color)
			}
		}
		if sr.Name != "" && len(series) > 1 {
			fmt.Fprintf(&b, "<rect x=\"%s\" y=\"2\" width=\"10\" height=\"10\" fill=\"%s\"/><text x=\"%s\" y=\"11\" fill=\"currentColor\">%s</text>", num(left+float64(si)*130), color, num(left+float64(si)*130+14), html.EscapeString(clip(sr.Name, 16)))
		}
	}
	b.WriteString("</svg>\n")
	return b.String()
}

func clip(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
