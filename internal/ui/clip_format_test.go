package ui

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"manydb/internal/websrc"
)

// #906: one format for copied rows and one way to read them, in the terminal and the browser: web/tests/clip.test.mjs runs the same cases.
func TestClipboardFormat(t *testing.T) {
	file, err := os.ReadFile("testdata/clip.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases struct {
		Copies []struct {
			Name, Text string
			Rows       [][]any
		}
		Pastes []struct {
			Name, Text  string
			Csv         struct{ Delimiter, Quote, NullAs string }
			Rows, Cells [][]any
		}
	}
	if err := json.Unmarshal(file, &cases); err != nil {
		t.Fatal(err)
	}
	old := copyCSV
	defer func() { copyCSV = old }()
	read := func(name, text string, cells bool, want [][]any) {
		t.Helper()
		lastClip = clipCopy{} // copied by another program
		got := ParseClip(text, cells)
		for _, rec := range got {
			for i := range rec {
				rec[i] = clipValue(rec[i])
			}
		}
		if len(got)+len(want) > 0 && !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %q read as\n%q, want\n%q", name, text, got, want)
		}
	}
	for _, c := range cases.Copies {
		g := &Grid{}
		g.SetData(make([]gridCol, len(c.Rows[0])), c.Rows)
		g.GoRow(0, false)
		g.GoRow(len(c.Rows)-1, true)
		if got := g.CopyRows(FmtPlain, "t"); got != c.Text {
			t.Errorf("%s: copied\n%q, want\n%q", c.Name, got, c.Text)
		}
		read(c.Name, c.Text, false, c.Rows)
		read(c.Name, c.Text, true, c.Rows)
		for _, copyCSV.NullAs = range []string{"NULL", `\N`} {
			read(c.Name+", as CSV with "+copyCSV.NullAs, g.CopyRows(FmtCSV, "t"), false, c.Rows)
		}
		copyCSV.NullAs = ""
		for _, r := range c.Rows { // without null_as CSV has no NULL
			for i := range r {
				if r[i] == nil {
					r[i] = ""
				}
			}
		}
		g.SetData(g.Cols, c.Rows)
		g.GoRow(0, false)
		g.GoRow(len(c.Rows)-1, true)
		read(c.Name+", as CSV", g.CopyRows(FmtCSV, "t"), false, c.Rows)
	}
	for _, c := range cases.Pastes {
		copyCSV.Delimiter, copyCSV.Quote = orDefault(c.Csv.Delimiter, ","), orDefault(c.Csv.Quote, `"`)
		copyCSV.NullAs = c.Csv.NullAs
		read(c.Name, c.Text, false, c.Rows)
		if c.Cells != nil {
			read(c.Name+", cells", c.Text, true, c.Cells)
		}
	}
}

func TestClipboardCasesAreTheWebsParity(t *testing.T) {
	here, err := os.ReadFile("testdata/clip.json")
	if err != nil {
		t.Fatal(err)
	}
	web, err := os.ReadFile(filepath.Join(websrc.Dir(t, "../.."), "tests", "clip.json"))
	if os.IsNotExist(err) {
		t.Skip("this checkout of the web app is older than tests/clip.json")
	}
	if err != nil || !bytes.Equal(here, web) {
		t.Errorf("tests/clip.json of the web app and internal/ui/testdata/clip.json differ (%v)", err)
	}
}
