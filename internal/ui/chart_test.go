package ui

import (
	"fmt"
	"math"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

func TestM2ChartToggles(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	queryResult(h, "select * from customers")
	h.prefix("g")
	h.want("bar chart")
	h.want("█")
	h.prefix("g")
	h.wantNot("bar chart")
}

func TestM6ChartWithSeveralYColumns(t *testing.T) {
	res := &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "m", Type: "text"}, {Name: "a", Type: "int"}, {Name: "b", Type: "int"}},
		Rows: [][]any{{"jan", int64(3), int64(5)}, {"feb", int64(4), int64(1)}}}
	rv := &resultView{raw: res, stmt: "-- barchart x: m, y: a, b\nselect 1"}
	h := newHarness(t, nil)
	out := stripANSI(strings.Join(chartLines(h.a.th, rv, "C-d g", 80, 20), "\n"))
	for _, want := range []string{"█ a", "▓ b", "jan", "feb", "5"} {
		if !strings.Contains(out, want) {
			t.Fatalf("chart lacks %q:\n%s", want, out)
		}
	}
}

// TestChartNegativeValues: a value below zero had no bar; it goes to the left of a zero line now, on the scale of the others.
func TestChartNegativeValues(t *testing.T) {
	th := NewTheme(config.Defaults().Theme)
	// draw returns the bars of each line: cells left of zero, right of zero, and the column of the zero line (-1: none)
	draw := func(kind string, W int, series ...[]any) (bars [][2]int, zero int, lines []string) {
		res := &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "m", Type: "text"}}}
		y := []string{}
		for i := range series {
			y = append(y, string(rune('a'+i)))
			res.Columns = append(res.Columns, db.ResultColumn{Name: y[i], Type: "float"})
		}
		for k := range series[0] {
			row := []any{fmt.Sprintf("m%d", k)}
			for _, s := range series {
				row = append(row, s[k])
			}
			res.Rows = append(res.Rows, row)
		}
		lines = strings.Split(stripANSI(strings.Join(chartLines(th, &resultView{raw: res, stmt: "-- " + kind + "chart x: m, y: " + strings.Join(y, ", ")}, "", W, 40), "\n")), "\n")[1:]
		zero = -1
		count := func(s string) (n int) {
			for _, f := range seriesFill {
				n += strings.Count(s, f)
			}
			return n
		}
		for i, l := range lines {
			before, after, ok := strings.Cut(l, "│")
			if !ok {
				before, after = "", l
			}
			at := -1
			if ok {
				at = width(before)
			}
			if i > 0 && at != zero {
				t.Fatalf("the zero line moves:\n%s", strings.Join(lines, "\n"))
			}
			if w := width(l); len(series) == 1 && w > W {
				t.Fatalf("%d cells in a pane of %d:\n%s", w, W, l)
			}
			zero, bars = at, append(bars, [2]int{count(before), count(after)})
		}
		return bars, zero, lines
	}
	for _, kind := range []string{"bar", "line"} {
		for _, W := range []int{98, 60, 30} {
			b, zero, lines := draw(kind, W, []any{12.0, -1.0, -14.0, 23.0, 0.0})
			if zero < 0 || b[0][0] != 0 || b[1][1] != 0 || b[2][1] != 0 || b[1][0] < 1 || b[2][0] <= b[1][0] || b[3][1] <= b[0][1] || b[3][1] <= b[2][0] || b[4] != [2]int{} {
				t.Errorf("%s, %d wide, mixed: %v\n%s", kind, W, b, strings.Join(lines, "\n"))
			}
			if per := float64(b[2][0]) / 14 * 23; per < float64(b[3][1])-2 || per > float64(b[3][1])+2 {
				t.Errorf("%s, %d wide: the two sides have different scales: %v", kind, W, b)
			}
			b, zero, lines = draw(kind, W, []any{-5.0, -10.0, -0.001})
			if zero < 0 || b[0][0] < 1 || b[1][0] <= b[0][0] || b[2][0] != 1 || b[0][1]+b[1][1]+b[2][1] != 0 || !strings.Contains(lines[1], "-10") {
				t.Errorf("%s, %d wide, all negative: %v\n%s", kind, W, b, strings.Join(lines, "\n"))
			}
			if b, zero, lines = draw(kind, W, []any{5.0, 10.0}); zero != -1 || b[1][1] != W-2-2-2-6+2 {
				t.Errorf("%s, %d wide, all positive: %v\n%s", kind, W, b, strings.Join(lines, "\n"))
			}
		}
		b, zero, lines := draw(kind, 80, []any{4.0, -8.0}, []any{-2.0, 6.0})
		if zero < 0 || b[0][1] < 1 || b[1][0] < 1 || b[2][0] <= b[1][0] || b[3][1] <= b[0][1] {
			t.Errorf("%s, two series: %v\n%s", kind, b, strings.Join(lines, "\n"))
		}
	}
	if b, zero, _ := draw("pie", 60, []any{5.0, -10.0}); zero != -1 || b[1] != [2]int{} {
		t.Errorf("a pie counts a negative value as zero: %v", b)
	}
	draw("bar", 5, []any{5.0, -10.0}, []any{math.Inf(1), math.Inf(-1)}) // no room, no scale: it must not crash
}
