package export

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"

	"manydb/internal/db"
)

func TestXLSXStreamsValuesAsTheyAre(t *testing.T) {
	long := strings.Repeat("long text ", 3000)
	r := &db.Result{HasRows: true,
		Columns: []db.ResultColumn{{Name: "id"}, {Name: "v"}, {Name: "f"}, {Name: "ok"}},
		Rows: [][]any{
			{int64(1), "plain", 1.5, true},
			{int64(-2), "=1+1", nil, false},                // a formula-looking text stays text
			{int64(3), "naïve 日本 \"q\" <x> & y", 0.0, nil}, // XML specials and non-ASCII
			{int64(4), long, -0.25, true},
			{int64(5), "", 1e300, nil},
		}}
	var b bytes.Buffer
	if err := Write(&b, r, Options{Format: "xlsx", Table: "people"}); err != nil {
		t.Fatal(err)
	}
	f, err := excelize.OpenReader(bytes.NewReader(b.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	rows, err := f.GetRows("people")
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 6 || strings.Join(rows[0], ",") != "id,v,f,ok" {
		t.Fatalf("rows %d, header %v", len(rows), rows[0])
	}
	if rows[1][0] != "1" || rows[1][1] != "plain" || rows[1][2] != "1.5" || rows[1][3] != "TRUE" {
		t.Errorf("row 1: %q", rows[1])
	}
	if rows[2][1] != "=1+1" {
		t.Errorf("formula-looking text came back as %q", rows[2][1])
	}
	if formula, _ := f.GetCellFormula("people", "B3"); formula != "" {
		t.Errorf("text was stored as the formula %q", formula)
	}
	if typ, _ := f.GetCellType("people", "A2"); typ != excelize.CellTypeNumber && typ != excelize.CellTypeUnset {
		t.Errorf("an integer was stored as cell type %v", typ)
	}
	if rows[3][1] != "naïve 日本 \"q\" <x> & y" {
		t.Errorf("special characters: %q", rows[3][1])
	}
	if rows[4][1] != long {
		t.Errorf("long text: %d characters, want %d", len(rows[4][1]), len(long))
	}
}

// #85: a cell over the limit used to be cut, and a number of more than 15 digits rounded by Excel.
func TestXLSXCellLimits(t *testing.T) {
	r := &db.Result{Columns: []db.ResultColumn{{Name: "n"}, {Name: "body"}}, Rows: [][]any{
		{int64(999_999_999_999_999), strings.Repeat("é", 32767)}, {int64(1234567890123456789), ""}, {int64(-1234567890123456789), nil}, {uint64(18446744073709551615), nil}}}
	var b bytes.Buffer
	if err := Write(&b, r, Options{Format: "xlsx", Table: "t"}); err != nil {
		t.Fatal(err)
	}
	f, err := excelize.OpenReader(&b)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for cell, want := range map[string]string{"A2": "999999999999999", "A3": "1234567890123456789", "A4": "-1234567890123456789", "A5": "18446744073709551615"} {
		v, _ := f.GetCellValue("t", cell, excelize.Options{RawCellValue: true})
		typ, _ := f.GetCellType("t", cell)
		text := typ == excelize.CellTypeInlineString || typ == excelize.CellTypeSharedString
		if v != want || text != (cell != "A2") {
			t.Errorf("%s = %q (text %v), want %s", cell, v, text, want)
		}
	}
	r.Rows = append(r.Rows, []any{int64(5), strings.Repeat("😀", 16384)}) // Excel counts UTF-16 units
	if err := Write(&b, r, Options{Format: "xlsx"}); err == nil || !strings.Contains(err.Error(), `"body" of row 5 has 32768 characters`) {
		t.Errorf("got %v", err)
	}
}

func TestXLSXRefusesMoreRowsThanASheetHolds(t *testing.T) {
	var b bytes.Buffer
	s, err := open(&b, Options{Format: "xlsx"})
	if err != nil {
		t.Fatal(err)
	}
	defer s.abort()
	if err := s.add(&db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "id"}}, Rows: [][]any{{int64(1)}}}); err != nil {
		t.Fatal(err)
	}
	s.e.(*xlsxEnc).n = excelize.TotalRows // as if the sheet were full
	err = s.add(&db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "id"}}, Rows: [][]any{{int64(2)}}})
	if err == nil || !strings.Contains(err.Error(), "at most 1048576 rows") || !strings.Contains(err.Error(), "CSV") {
		t.Errorf("got %v, want the row limit with what to do instead", err)
	}
}

// A cancelled or failed export must not leave the stream writer's temp file behind.
func TestXLSXAbortRemovesItsTempFile(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	var b bytes.Buffer
	s, err := open(&b, Options{Format: "xlsx"})
	if err != nil {
		t.Fatal(err)
	}
	big := make([][]any, 0, 60000)
	for i := 0; i < 60000; i++ {
		big = append(big, []any{int64(i), strings.Repeat("x", 400)}) // past the writer's in-memory chunk
	}
	if err := s.add(&db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "id"}, {Name: "v"}}, Rows: big}); err != nil {
		t.Fatal(err)
	}
	s.abort()
	s.abort() // twice is fine
	left, _ := filepath.Glob(filepath.Join(tmp, "*"))
	for _, p := range left {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			t.Errorf("temp file left behind: %s", p)
		}
	}
}

// Drivers hand NUMERIC and DECIMAL over as text. Excel gets a number as long as it keeps every digit (15), else the text.
func TestXLSXDecimals(t *testing.T) {
	col := func(n, typ string) db.ResultColumn { return db.ResultColumn{Name: n, Type: typ} }
	r := &db.Result{HasRows: true, Columns: []db.ResultColumn{col("total", "NUMERIC(20,2)"), col("code", "TEXT")}}
	cells := []struct {
		in, raw, shown string
		number         bool
	}{
		{"11.11", "11.11", "11.11", true}, {"20.00", "20", "20.00", true}, {"-0.10", "-0.1", "-0.10", true}, {"0", "0", "0", true}, {".5", "0.5", "0.5", true},
		{"9999999999999.99", "9999999999999.99", "9999999999999.99", true}, {"0.000000000000000001", "0.000000000000000001", "0.000000000000000001", true},
		{"-12345678901234.56", "-12345678901234.56", "-12345678901234.56", false}, {"9007199254740993", "9007199254740993", "9007199254740993", false},
		{"123456789012345678901234567890.1234567890", "123456789012345678901234567890.1234567890", "123456789012345678901234567890.1234567890", false},
		{"007", "007", "007", false}, {"NaN", "NaN", "NaN", false}, {"1e5", "1e5", "1e5", false}, {"$1,234.50", "$1,234.50", "$1,234.50", false},
	}
	for _, c := range cells {
		r.Rows = append(r.Rows, []any{c.in, c.in})
	}
	r.Rows = append(r.Rows, []any{nil, nil})
	var b bytes.Buffer
	if err := Write(&b, r, Options{Format: "xlsx", Table: "t"}); err != nil {
		t.Fatal(err)
	}
	f, err := excelize.OpenReader(&b)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	text := func(cell string) bool {
		typ, _ := f.GetCellType("t", cell)
		return typ == excelize.CellTypeInlineString || typ == excelize.CellTypeSharedString
	}
	for i, c := range cells {
		at := fmt.Sprintf("A%d", i+2)
		raw, _ := f.GetCellValue("t", at, excelize.Options{RawCellValue: true})
		shown, _ := f.GetCellValue("t", at)
		if raw != c.raw || shown != c.shown || text(at) == c.number {
			t.Errorf("%s: raw %q, shown %q, text %v", c.in, raw, shown, text(at))
		}
		if !text(fmt.Sprintf("B%d", i+2)) {
			t.Errorf("%s in a text column became a number", c.in)
		}
	}
	if v, _ := f.GetCellValue("t", fmt.Sprintf("A%d", len(cells)+2)); v != "" {
		t.Errorf("NULL: %q", v)
	}
}

// engine#1089: the XML writer put U+FFFD in the place of what it cannot hold, and nothing said so.
func TestXLSXBytesThatAreNoText(t *testing.T) {
	r := &db.Result{Columns: []db.ResultColumn{{Name: "id"}, {Name: "s"}, {Name: "c"}}, Rows: [][]any{
		{int64(1), "a\xffb", "a\x01b"}, {int64(2), "é\t\r\n", "x"}, {int64(3), []byte{0, 255}, "\xfe\x00"}, {int64(4), "\xff", nil}}}
	var b bytes.Buffer
	note, early := "", false
	if err := Write(&b, r, Options{Format: "xlsx", Table: "t", Note: func(n string) { note, early = n, b.Len() == 0 }}); err != nil {
		t.Fatal(err)
	}
	if want := `Written as \x and hex digits, because the text is not UTF-8: s (2 values), c (1 value). Control characters that an Excel cell cannot hold are replaced by ` + "\uFFFD: c (1 value)"; note != want || !early {
		t.Errorf("note %q, before the file: %v", note, early)
	}
	f, err := excelize.OpenReader(&b)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for cell, want := range map[string]string{"B2": `\x61ff62`, "C2": "a\uFFFDb", "B4": `\x00ff`, "C4": `\xfe00`, "B5": `\xff`} {
		if v, _ := f.GetCellValue("t", cell); v != want {
			t.Errorf("%s = %q, want %q", cell, v, want)
		}
	}
}
