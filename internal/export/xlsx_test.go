package export

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xuri/excelize/v2"

	"webtuidb/internal/db"
)

func TestXLSXStreamsValuesAsTheyAre(t *testing.T) {
	long := strings.Repeat("long text ", 4000) // over Excel's 32,767 characters a cell: must not break the file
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
	if !strings.HasPrefix(rows[4][1], "long text long text") {
		t.Errorf("long text: %.40q", rows[4][1])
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
