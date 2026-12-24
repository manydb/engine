package ui

import (
	"strings"
	"testing"

	"manydb/internal/config"
)

func TestM2CopyRowsAsFromResults(t *testing.T) {
	h := newHarness(t, nil)
	h.connect()
	queryResult(h, "select * from customers")
	h.prefix("alt+c")
	h.want("Markdown Table")
	h.press("down", "down", "down") // Plain, JSON, HTML, Markdown
	h.press("enter")
	h.want("copied rows")
	g := h.a.ws().tab().(*queryTab).curResult().grid
	if got := g.CopyRows(FmtMarkdown, "result"); !strings.HasPrefix(got, "| id | name | email |") {
		t.Errorf("markdown %q", got)
	}
}

func TestClipboardCSVNeutralizesFormulas(t *testing.T) {
	if got := csvLine([]string{"=1+1", "ok", "@x"}); got != "'=1+1,ok,'@x\n" {
		t.Fatalf("csvLine = %q", got)
	}
}

func TestClipboardKeepsNumbersAndRoundTripsFormulas(t *testing.T) {
	g := &Grid{Cols: []gridCol{{Name: "-id"}, {Name: "n"}, {Name: "t"}}}
	g.SetData(g.Cols, [][]any{{int64(-42), -1.5, `=HYPERLINK("x")`}})
	got := g.FormatRect(0, 0, 0, 2, FmtCSVHeader, "t")
	if want := "'-id,n,t\n-42,-1.5,\"'=HYPERLINK(\"\"x\"\")\""; got != want {
		t.Fatalf("csv = %q, want %q", got, want)
	}
	plainOut := g.FormatRect(0, 0, 0, 2, FmtPlain, "t")
	if plainOut != "-42\t-1.5\t'=HYPERLINK(\"x\")" {
		t.Fatalf("plain = %q", plainOut)
	}
	if v := clipValue("'=1+1"); v != "=1+1" {
		t.Errorf("paste strips one quote: %v", v)
	}
	if v := clipValue("''=1"); v != "'=1" { // clipCell copies the value '=1 as ''=1 (P1-015)
		t.Errorf("one added quote is stripped: %v", v)
	}
	if v := clipValue("'abc"); v != "'abc" {
		t.Errorf("ordinary quote kept: %v", v)
	}
}

// P1-015/P1-017/P1-018: copy then paste gives back the same cells.
func TestClipRoundTrip(t *testing.T) {
	old := copyCSV
	defer func() { copyCSV = old }()
	copyCSV.Delimiter = ";"
	g := &Grid{Editable: true, Cols: []gridCol{{Name: "id"}, {Name: "name"}}, Rows: []*gridRow{{Cur: []any{"1", "'=foo"}}}}
	clip := g.FormatRect(0, 0, 0, 1, FmtCSVHeader, "t")
	n := len(g.Rows)
	g.PasteRows(ParseClip(clip, false))
	if len(g.Rows) != n+1 {
		t.Fatalf("pasted %d rows from %q", len(g.Rows)-n, clip)
	}
	if got := g.Rows[n].Cur; got[0] != "1" || got[1] != "'=foo" {
		t.Fatalf("round trip %q -> %q", clip, got)
	}
}

// Copy as CSV writes a row as the CSV export does: null_as and the decimal separator too. The web has the same cases in tests/copy.test.mjs.
func TestCopiedCSVFollowsTheSettings(t *testing.T) {
	old := copyCSV
	defer func() { copyCSV = old }()
	g := &Grid{}
	g.SetData([]gridCol{{Name: "n", Type: "numeric(10,2)"}, {Name: "f", Type: "double precision"}, {Name: "s", Type: "text"}, {Name: "x", Type: "text"}}, [][]any{{"-29.50", 1.25, "1.5", nil}})
	for _, c := range []struct {
		csv  config.CSV
		want string
	}{
		{config.CSV{}, "-29.50,1.25,1.5,"},
		{config.CSV{Delimiter: ";", Decimal: ",", NullAs: "NUL"}, "-29,50;1,25;1.5;NUL"},
		{config.CSV{Delimiter: ";", Decimal: ",", NullAs: "NUL", QuoteMode: "always", Quote: "'"}, "'-29,50';'1,25';'1.5';'NUL'"},
	} {
		copyCSV = c.csv
		if got := g.FormatRect(0, 0, 0, 3, FmtCSV, "t"); got != c.want {
			t.Errorf("%+v: %q, want %q", c.csv, got, c.want)
		}
	}
	copyCSV = config.CSV{}
	if got := g.FormatRect(0, 3, 0, 3, FmtCSV, "t"); got != `""` {
		t.Errorf("one NULL alone: %q", got)
	}
}
