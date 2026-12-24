// grid_display.go: How the grid shows a cell (special values, WKT, header colours), sizing, hit testing and local sort.

package ui

import (
	"math/big"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"charm.land/lipgloss/v2"

	"manydb/internal/db"
)

var clusterColors = []string{"39", "208", "41", "170", "220", "203"}

var headerRe = regexp.MustCompile(`\| [^|]+ +\|`)

// colorHeaders tints each table's header row (the line after a box's top rule) by its FK cluster, or by the
// colour override (ANSI code per table name) when there is one.
func colorHeaders(text string, byName map[string]int, override ...map[string]string) []string {
	var ov map[string]string
	if len(override) > 0 {
		ov = override[0]
	}
	lines := strings.Split(text, "\n")
	start, hdr := true, -1
	for i, l := range lines {
		if strings.Trim(l, " ·") == "" { // the blank line between rows of boxes, or one of dots on the dotted canvas
			start = true
			continue
		}
		if start {
			start, hdr = false, i+1
		}
		if i != hdr {
			continue
		}
		lines[i] = headerRe.ReplaceAllStringFunc(l, func(m string) string {
			name := strings.TrimSpace(m[1 : len(m)-1])
			col := ""
			if c, ok := byName[name]; ok {
				col = clusterColors[c%len(clusterColors)]
			}
			if c := ov[name]; c != "" {
				col = c
			}
			if col == "" {
				return m
			}
			return lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("16")).Background(lipgloss.Color(col)).Render(m)
		})
	}
	return lines
}

// cellDisplay is the text a grid cell shows: NULL, two quotes for the empty string, DEFAULT for a pending
// default, otherwise the usual one-line text. The Null style (dim italic) colours NULL, DEFAULT and
// expressions through isSpecial, and the empty string through specialCell. Geometry is Grid.cellString's job.
func cellDisplay(v any, w int) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case string:
		if x == "" {
			return "''"
		}
	default:
		if v == db.Empty {
			return "''"
		}
	}
	return gridCellText(v, w)
}

// specialCell says whether a cell is drawn in the Null style (dim italic): NULL, the empty string, DEFAULT, expressions.
func specialCell(v any) bool {
	if s, ok := v.(string); ok && s == "" {
		return true
	}
	return isSpecial(v)
}

type wktEntry struct {
	src any
	txt string
	ok  bool
}

// sameCell: the same slice, or an equal string.
func sameCell(a, b any) bool {
	x, ok := a.([]byte)
	if !ok {
		s, _ := a.(string)
		t, ok := b.(string)
		return ok && s == t
	}
	y, ok := b.([]byte)
	return ok && len(x) == len(y) && &x[0] == &y[0]
}

// wktCell decodes a geometry once per cell: the entry is reused while the cell still holds the same value.
func (g *Grid) wktCell(r *gridRow, c int) (string, bool) {
	v, typ := r.Cur[c], ""
	if c < len(g.Cols) {
		typ = g.Cols[c].Type
	}
	switch x := v.(type) {
	case []byte:
		if len(x) < 5 {
			return "", false
		}
	case string:
		if len(x) < 18 {
			return "", false
		}
	default:
		return "", false
	}
	k := wktKey{r, c}
	if e, ok := g.wktCache[k]; ok && sameCell(e.src, v) {
		return e.txt, e.ok
	}
	if g.wktCache == nil {
		g.wktCache = map[wktKey]wktEntry{}
	}
	if len(g.wktCache) > 5000 {
		g.wktCache = map[wktKey]wktEntry{}
	}
	txt, ok := db.GeomText(v, typ)
	g.wktCache[k] = wktEntry{v, txt, ok}
	return txt, ok
}

type wktKey struct {
	r *gridRow
	c int
}

// cellString is the grid's text for the cell (r, c).
func (g *Grid) cellString(r *gridRow, c int, w int) string {
	if g.DecodeSpatial {
		if s, ok := g.wktCell(r, c); ok {
			return s
		}
	}
	return cellDisplay(r.Cur[c], w)
}

// shown is the value of the cell (r, c) as it is read and typed: the text of a geometry, the bytes of a text that
// is not UTF-8, and any other value itself.
func (g *Grid) shown(r *gridRow, c int) any {
	if g.DecodeSpatial {
		if s, ok := g.wktCell(r, c); ok {
			return s
		}
	}
	return db.Unicode(r.Cur[c])
}

// HeaderAt maps a screen column x (0 = the grid's left edge) to the column header under it. edge is true
// when x sits on the separator that closes the column, the place to grab for a resize drag.
func (g *Grid) HeaderAt(x int) (col int, edge bool) {
	pos := g.gutterW() // the separator before the first visible column
	for i := g.left; i < len(g.Cols) && pos < g.W; i++ {
		if x == pos && i > g.left {
			return i - 1, true
		}
		end := pos + g.colW(i)
		if x > pos && x <= end {
			return i, false
		}
		pos = end + 1
	}
	if x == pos && pos > g.gutterW() && g.left < len(g.Cols) {
		return min(len(g.Cols)-1, g.lastVisible()), true
	}
	return -1, false
}

func (g *Grid) lastVisible() int {
	pos, last := g.gutterW(), g.left
	for i := g.left; i < len(g.Cols) && pos < g.W; i++ {
		last = i
		pos += g.colW(i) + 1
	}
	return last
}

// Resize widens (or narrows) a column by dx cells.
func (g *Grid) Resize(col, dx int) {
	if col >= 0 && col < len(g.Cols) {
		c := &g.Cols[col]
		c.Width, c.Sized = clamp(c.Width+dx, 4, 120), true
	}
}

// CellAt maps a screen cell (x, y relative to the grid's top-left, y = 0 the header) to a row and column.
func (g *Grid) CellAt(x, y int) (row, col int, ok bool) {
	if y < 1 {
		return 0, 0, false
	}
	row = g.top + y - 1
	if row >= len(g.Rows) {
		return 0, 0, false
	}
	col, edge := g.HeaderAt(x)
	if col < 0 || edge {
		// a click on a separator belongs to the cell on its right
		c, e := g.HeaderAt(x + 1)
		if c < 0 || e {
			return 0, 0, false
		}
		col = c
	}
	return row, col, true
}

// SortLocal orders the loaded rows by a column: dir 1 ascending, -1 descending, 0 back to the loaded order.
func (g *Grid) SortLocal(name string, dir int) {
	ci := -1
	for i, c := range g.Cols {
		if c.Name == name {
			ci = i
		}
	}
	if ci < 0 {
		return
	}
	if dir == 0 {
		if g.unsorted != nil {
			same := func(r *gridRow) any { // an edit since the sort made a new gridRow
				if len(r.Orig) > 0 {
					return &r.Orig[0]
				}
				return r
			}
			known, have, added := map[any]bool{}, map[any]*gridRow{}, map[any][]*gridRow{}
			for _, r := range g.unsorted {
				known[same(r)] = true
			}
			var above any
			for _, r := range g.Rows { // rows added since the sort stay under the row they stand under
				if k := same(r); known[k] {
					have[k], above = r, k
				} else {
					added[above] = append(added[above], r)
				}
			}
			out := added[nil]
			for _, r := range g.unsorted {
				if k := same(r); have[k] != nil {
					out = append(append(out, have[k]), added[k]...)
				}
			}
			g.Rows = out
		}
		g.SortCol, g.SortDesc, g.unsorted, g.Sorts = "", false, nil, nil
		return
	}
	if g.unsorted == nil {
		g.unsorted = append([]*gridRow(nil), g.Rows...)
	}
	cur := g.cur()
	sort.SliceStable(g.Rows, func(i, j int) bool {
		c := compareCells(g.Rows[i].Cur[ci], g.Rows[j].Cur[ci])
		if dir < 0 {
			return c > 0
		}
		return c < 0
	})
	g.SortCol, g.SortDesc, g.Sorts = name, dir < 0, nil
	for i, r := range g.Rows { // the cursor stays on the same row
		if r == cur {
			g.row = i
		}
	}
	g.scroll()
}

// compareCells orders NULLs first, numbers numerically, everything else as text.
func compareCells(a, b any) int {
	an, bn := a == nil || a == db.Null, b == nil || b == db.Null
	switch {
	case an && bn:
		return 0
	case an:
		return -1
	case bn:
		return 1
	}
	sa, sb := plain(a), plain(b)
	if sa == sb {
		return 0
	}
	if fa, err := strconv.ParseFloat(sa, 64); err == nil {
		if fb, err := strconv.ParseFloat(sb, 64); err == nil {
			switch {
			case fa < fb:
				return -1
			case fa > fb:
				return 1
			}
			// one float64 can stand for several numbers (integers over 2^53, long decimals): compare those exactly. With an exponent
			// the exact number can be huge, so the float64 is all there is.
			if !strings.ContainsAny(sa+sb, "eExXpP") {
				ra, oka := new(big.Rat).SetString(sa)
				rb, okb := new(big.Rat).SetString(sb)
				if oka && okb && ra.Cmp(rb) != 0 {
					return ra.Cmp(rb)
				}
			} // equal numbers ("001", "1") still order by their text below, not fold together
		}
	}
	return strings.Compare(strings.ToLower(sa), strings.ToLower(sb))
}
