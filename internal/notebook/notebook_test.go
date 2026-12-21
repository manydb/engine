package notebook

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"webtuidb/internal/db"
)

const book = `-- name: Sales report
-- How did **March** go?
--
-- Second paragraph.
SELECT month, total FROM sales;

/* A block
 * comment note */
-- barchart x: month, y: total
SELECT month, total
FROM sales -- trailing comment stays in the statement
WHERE note = '-- not a comment; still the string';

DELETE FROM sales;
SELECT broken;
-- closing words
`

func TestParse(t *testing.T) {
	cells := Parse("postgres", book)
	if len(cells) != 5 {
		t.Fatalf("%d cells: %+v", len(cells), cells)
	}
	if cells[0].Note != "### Sales report\nHow did **March** go?\n\nSecond paragraph." || cells[0].SQL != "SELECT month, total FROM sales" || cells[0].Chart != nil {
		t.Errorf("cell 0 %+v", cells[0])
	}
	c := cells[1]
	if c.Note != "A block\ncomment note" || c.Chart == nil || c.Chart.Kind != "bar" || c.Chart.X != "month" || !strings.HasPrefix(c.SQL, "SELECT month, total\nFROM sales -- trailing") || !strings.Contains(c.SQL, "'-- not a comment; still the string'") {
		t.Errorf("cell 1 %+v", c)
	}
	if cells[2].Note != "" || cells[2].SQL != "DELETE FROM sales" {
		t.Errorf("cell 2 %+v", cells[2])
	}
	if cells[4].Note != "closing words" || cells[4].SQL != "" {
		t.Errorf("a trailing comment is a note of its own: %+v", cells[4])
	}
	for name, text := range map[string]string{"empty": "", "blank": " \n\t\n", "only code": "SELECT 1", "unterminated block": "/* never closed\nSELECT 1", "code after block": "/* a */ SELECT 1"} {
		got := Parse("postgres", text)
		switch name {
		case "empty", "blank":
			if len(got) != 0 {
				t.Errorf("%s: %+v", name, got)
			}
		case "only code", "code after block":
			if len(got) != 1 || !strings.Contains(got[0].SQL, "SELECT 1") {
				t.Errorf("%s: %+v", name, got)
			}
		}
	}
	if my := Parse("mysql", "# a note\nSELECT 1;"); len(my) != 1 || my[0].Note != "a note" || my[0].SQL != "SELECT 1" {
		t.Errorf("mysql # comments: %+v", my)
	}
}

type fake struct {
	db.Session
	ran   []string
	limit int
}

func (f *fake) Caps() db.Capabilities { return db.Capabilities{Dialect: "postgres"} }
func (f *fake) Exec(ctx context.Context, stmt string, limit int) (*db.Result, error) {
	f.ran, f.limit = append(f.ran, stmt), limit
	switch {
	case strings.Contains(stmt, "broken"):
		return nil, errors.New("column \"broken\" does not exist\nLINE 1: SELECT broken")
	case strings.Contains(stmt, "slow"):
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &db.Result{HasRows: true, Truncated: strings.Contains(stmt, "FROM sales -- trailing"),
		Columns: []db.ResultColumn{{Name: "month"}, {Name: "total"}},
		Rows:    [][]any{{"Jan <b>", int64(10)}, {"Feb | x", 25.5}, {nil, int64(-5)}, {"multi\nline", []byte{1, 2}}}}, nil
}

func TestRunOnlyReads(t *testing.T) {
	f := &fake{}
	cells := Parse("postgres", book)
	outs := Run(context.Background(), f, cells, Options{MaxRows: 7})
	if len(outs) != len(cells) || f.limit != 7 {
		t.Fatalf("%d outputs, limit %d", len(outs), f.limit)
	}
	for _, s := range f.ran {
		if strings.Contains(s, "DELETE") {
			t.Fatal("a notebook ran a statement that changes data")
		}
	}
	if !strings.Contains(outs[2].Skipped, "changes data") || outs[2].Result != nil {
		t.Errorf("write cell %+v", outs[2])
	}
	if !strings.Contains(outs[3].Err, "broken") || outs[0].Result == nil || outs[1].Result == nil {
		t.Errorf("a failing cell does not stop the others: %+v", outs)
	}
	if outs[4].Result != nil || outs[4].Err != "" || outs[4].Skipped != "" {
		t.Errorf("a note-only cell has no output: %+v", outs[4])
	}
	// a cell that outlives its timeout is an error, and a cancelled notebook marks what is left
	slow := Parse("postgres", "SELECT slow; SELECT 1;")
	outs = Run(context.Background(), f, slow, Options{Timeout: 30 * time.Millisecond})
	if outs[0].Err == "" || outs[1].Result == nil {
		t.Errorf("timeout: %+v", outs)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	outs = Run(ctx, f, slow, Options{})
	if !strings.Contains(outs[0].Skipped, "cancelled") || !strings.Contains(outs[1].Skipped, "cancelled") {
		t.Errorf("cancelled: %+v", outs)
	}
}

func TestMarkdownReport(t *testing.T) {
	cells := Parse("postgres", book)
	outs := Run(context.Background(), &fake{}, cells, Options{})
	md := Markdown(Meta{Title: "Q1", Connection: "prod", Database: "shop", When: time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)}, cells, outs)
	for _, want := range []string{"# Q1\n", "_prod · shop · 2026-03-01 09:00 UTC_", "### Sales report\nHow did **March** go?", "```sql\nSELECT month, total FROM sales\n```",
		"| month | total |\n| --- | --- |", "| Jan &lt;b&gt; | 10 |", "| Feb \\| x | 25.5 |", "| NULL | -5 |", "| multi<br>line | (2 bytes) |", "_4 rows · ", "_first 4 rows · ",
		"> not run: this statement changes data", "> **Error:** column \"broken\" does not exist\n> LINE 1: SELECT broken", "closing words"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q:\n%s", want, md)
		}
	}
	if got := fence("SELECT '```'"); !strings.HasPrefix(got, "````sql\n") || !strings.HasSuffix(got, "\n````") {
		t.Errorf("a statement holding a fence gets a longer one: %q", got)
	}
	if got := mdCell(""); got != " " {
		t.Errorf("an empty cell keeps the table's shape: %q", got)
	}
	if got := Markdown(Meta{}, nil, nil); got != "\n" {
		t.Errorf("an empty notebook: %q", got)
	}
	empty := Markdown(Meta{}, []Cell{{SQL: "SELECT 1 WHERE false"}}, []Output{{Result: &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "a"}}}}})
	if !strings.Contains(empty, "_no rows_") {
		t.Errorf("an empty result: %s", empty)
	}
	ddl := Markdown(Meta{}, []Cell{{SQL: "SHOW x"}}, []Output{{Result: &db.Result{Message: "OK"}}})
	if !strings.Contains(ddl, "_OK_") {
		t.Errorf("a statement without rows: %s", ddl)
	}
}

func TestHTMLReportEscapesEverything(t *testing.T) {
	cells := []Cell{
		{Note: "# Top <script>alert(1)</script>\npara & more\n\n## Sub\n####### seven hashes is text", SQL: "SELECT '<img src=x onerror=alert(1)>' AS \"<th>\"", Chart: &db.ChartSpec{Kind: "bar"}},
		{SQL: "SELECT 1", Chart: &db.ChartSpec{Kind: "line"}},
		{SQL: "SELECT 2", Chart: &db.ChartSpec{Kind: "pie"}},
		{SQL: "SELECT 3", Chart: &db.ChartSpec{Kind: "bar", X: "nope"}},
		{SQL: "DROP TABLE t"},
		{SQL: "SELECT bad"},
	}
	res := func() *db.Result {
		return &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "<th>"}, {Name: "n"}}, Rows: [][]any{{"<img src=x onerror=alert(1)>", int64(3)}, {"b\"'&", 1.5}, {nil, nil}}}
	}
	outs := []Output{{Result: res()}, {Result: res()}, {Result: res()}, {Result: res()}, {Skipped: "not run: <b>"}, {Err: "bad <i>thing</i>"}}
	h := HTML(Meta{Title: "T <x>", Connection: "c&d"}, cells, outs)
	for _, bad := range []string{"<script>", "<img", "<i>thing", "<b>\"", "<th><th>"} {
		if strings.Contains(h, bad) {
			t.Errorf("unescaped %q in the report", bad)
		}
	}
	for _, want := range []string{"<title>T &lt;x&gt;</title>", "c&amp;d", "<h2>Top &lt;script&gt;alert(1)&lt;/script&gt;</h2>", "<h3>Sub</h3>", "<p>####### seven hashes is text</p>", "<p>para &amp; more</p>",
		"Content-Security-Policy", "<svg ", "<rect ", "<polyline ", "<path d=\"M", "No chart: chart: no column", "class=\"null\">NULL", "class=\"n\">3", "class=\"skip\">not run: &lt;b&gt;", "class=\"err\">bad &lt;i&gt;"} {
		if !strings.Contains(h, want) {
			t.Errorf("html lacks %q", want)
		}
	}
	if strings.Count(h, "<svg ") != 3 {
		t.Errorf("%d charts, want 3", strings.Count(h, "<svg "))
	}
}

func TestChartEdges(t *testing.T) {
	if svgChart("bar", db.ChartSeries{}) != "" {
		t.Error("no labels, no chart")
	}
	nan := 0.0
	nan = nan / nan
	odd := svgChart("bar", db.ChartSeries{Labels: []string{"a", "b", "c"}, Values: []float64{nan, -5, 0}})
	if strings.Contains(odd, "NaN") || strings.Contains(odd, "Inf") || !strings.Contains(odd, "<rect") {
		t.Errorf("non-finite values must not reach the SVG: %s", odd)
	}
	flat := svgChart("line", db.ChartSeries{Labels: []string{"a"}, Values: []float64{0}})
	if strings.Contains(flat, "NaN") || !strings.Contains(flat, "<polyline") {
		t.Errorf("a flat series: %s", flat)
	}
	if got := svgChart("pie", db.ChartSeries{Labels: []string{"a", "b"}, Values: []float64{-1, 0}}); !strings.Contains(got, "positive values") {
		t.Errorf("a pie without positive values: %s", got)
	}
	whole := svgChart("pie", db.ChartSeries{Labels: []string{"only"}, Values: []float64{7}})
	if !strings.Contains(whole, "<circle") || !strings.Contains(whole, "(100%)") {
		t.Errorf("one slice is the whole circle: %s", whole)
	}
	many := db.ChartSeries{}
	for i := 0; i < 200; i++ {
		many.Labels, many.Values = append(many.Labels, strings.Repeat("label", 10)), append(many.Values, float64(i))
	}
	if got := svgChart("bar", many); strings.Count(got, "text-anchor=\"middle\"") > 13 || strings.Contains(got, strings.Repeat("label", 10)) {
		t.Error("axis labels are thinned out and clipped")
	}
	multi := svgChart("bar", db.ChartSeries{Labels: []string{"a"}, Series: []db.NamedSeries{{Name: "x<y", Values: []float64{1}}, {Name: "z", Values: []float64{2}}}})
	if !strings.Contains(multi, "x&lt;y") || strings.Count(multi, palette[1]) < 2 {
		t.Errorf("series legend: %s", multi)
	}
	if clip("abcdef", 4) != "abc…" || clip("é漢", 2) != "é漢" {
		t.Error("clip counts characters")
	}
}
