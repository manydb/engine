package ui

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"manydb/internal/config"
	"manydb/internal/db"
)

func testGrid() *Grid {
	g := &Grid{Editable: true, W: 60, H: 8}
	g.SetData([]gridCol{{Name: "id", PK: true}, {Name: "name"}, {Name: "note"}},
		[][]any{{int64(1), "Ann", nil}, {int64(2), "Bob", "x"}, {int64(3), "Cy", "y,z"}})
	return g
}

func TestGridNavigationAndClamp(t *testing.T) {
	g := testGrid()
	g.Move(10, 10, false)
	if g.row != 2 || g.col != 2 {
		t.Errorf("clamp: %d,%d", g.row, g.col)
	}
	g.Move(-10, -10, false)
	if g.row != 0 || g.col != 0 {
		t.Errorf("clamp low: %d,%d", g.row, g.col)
	}
	empty := &Grid{W: 40, H: 5}
	empty.Move(1, 1, false) // must not panic on no data
	empty.Page(1, false)
	if empty.AddRow() {
		t.Error("read-only grid must refuse to add rows")
	}
}

// A binary cell is edited as \x and hex digits; only PostgreSQL would read that text as bytes.
func TestEditedBinaryCellIsSentAsBytes(t *testing.T) {
	g := &Grid{W: 80, H: 10, Editable: true}
	g.SetData([]gridCol{{Name: "id", PK: true}, {Name: "data", Type: "blob"}, {Name: "note", Type: "text"}, {Name: "any"}, {Name: "n"}},
		[][]any{{int64(1), nil, "a", []byte{1}, int64(5)}})
	for c := 1; c <= 3; c++ {
		g.GoCol(c, false)
		g.SetCell(`\x00FF`)
	}
	g.GoCol(4, false)
	g.SetCell("6")
	g.AddRow()
	g.GoCol(1, false)
	g.SetCell(`\x0a`)
	ch := g.Changes(db.ObjRef{Name: "t"})
	want := []any{[]byte{0, 0xff}, `\x00FF`, []byte{0, 0xff}, int64(6)} // a blob column, a text column, a cell that held bytes, a number without a column type
	for i, w := range want {
		if got := ch[0].Set[i].Val; !reflect.DeepEqual(got, w) {
			t.Errorf("%s: sent %#v, want %#v", ch[0].Set[i].Col, got, w)
		}
	}
	if got := ch[1].Set[0].Val; !reflect.DeepEqual(got, []byte{0x0a}) {
		t.Errorf("new row: sent %#v", got)
	}
	if err := g.BadCell(); err != nil {
		t.Error(err)
	}
	for _, bad := range []string{`\x0`, `\x00f`, `\xzz`, "\\x41\n"} { // stored as text it would replace the bytes
		g.SetCell(bad)
		if err := g.BadCell(); err == nil || !strings.Contains(err.Error(), "row 2, column data: not whole bytes") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestGridEditTracksDirtyAndUndo(t *testing.T) {
	g := testGrid()
	g.GoCol(1, false)
	g.StartEdit()
	g.edit.Set("Annie")
	g.FinishEdit(true)
	if !g.Rows[0].Dirty[1] || g.Rows[0].Cur[1] != "Annie" || !g.HasPending() {
		t.Fatalf("%+v", g.Rows[0])
	}
	g.StartEdit()
	g.edit.Set("Ann") // back to the original value
	g.FinishEdit(true)
	if g.Rows[0].Dirty[1] || g.HasPending() {
		t.Errorf("editing back to the original must clear dirty: %+v", g.Rows[0])
	}
	g.SetCell(db.Null)
	if g.Rows[0].Cur[1] != db.Null || !g.Rows[0].Dirty[1] {
		t.Error("set NULL")
	}
	if !g.Undo() || g.Rows[0].Cur[1] != "Ann" {
		t.Errorf("undo: %+v", g.Rows[0])
	}
	if !g.Redo() || g.Rows[0].Cur[1] != db.Null {
		t.Errorf("redo: %+v", g.Rows[0])
	}
	g.DiscardPending()
	if g.HasPending() || g.Rows[0].Cur[1] != "Ann" {
		t.Error("discard")
	}
	g.edit = nil
	g.StartEdit()
	g.edit.Set("zzz")
	g.FinishEdit(false)
	if g.HasPending() {
		t.Error("esc must not save")
	}
}

func TestGridChanges(t *testing.T) {
	g := testGrid()
	ref := db.ObjRef{Schema: "public", Name: "t"}
	g.GoCol(1, false)
	g.SetCell("Annie")
	g.GoRow(1, false)
	g.DeleteRows()
	g.AddRow()
	g.GoCol(1, false)
	g.SetCell("New")
	ch := g.Changes(ref)
	if len(ch) != 3 {
		t.Fatalf("%d changes: %+v", len(ch), ch)
	}
	ch[0], ch[1] = ch[1], ch[0] // planner order is delete, update, insert
	if u := ch[0]; u.Kind != db.Update || len(u.Key) != 1 || u.Key[0].Col != "id" || u.Key[0].Val != int64(1) || u.Set[0].Val != "Annie" {
		t.Errorf("update %+v", u)
	}
	if d := ch[1]; d.Kind != db.Delete || d.Key[0].Val != int64(2) {
		t.Errorf("delete %+v", d)
	}
	if in := ch[2]; in.Kind != db.Insert || len(in.Set) != 1 || in.Set[0].Col != "name" {
		t.Errorf("insert must only set edited columns: %+v", in)
	}
	// A new row that is then deleted never reaches the server.
	g.DeleteRows()
	if n := len(g.Changes(ref)); n != 2 {
		t.Errorf("after deleting the new row: %d", n)
	}
	// Without a PK every original value identifies the row.
	np := &Grid{Editable: true, W: 40, H: 5}
	np.SetData([]gridCol{{Name: "a"}, {Name: "b"}}, [][]any{{int64(1), nil}})
	np.GoCol(0, false)
	np.SetCell("9")
	k := np.Changes(ref)[0].Key
	if len(k) != 2 || k[1].Val != nil {
		t.Errorf("no-pk key: %+v", k)
	}
}

func TestGridDuplicateAndSelection(t *testing.T) {
	for _, filled := range []bool{true, false} { // an auto increment key, and one the user gives
		g := testGrid()
		g.Cols[0].Filled = filled
		g.Move(1, 0, true) // select rows 0..1
		g.DuplicateRows()
		if len(g.Rows) != 5 || g.Rows[2].State != rowNew || g.Rows[2].Cur[1] != "Ann" || g.Rows[3].Cur[1] != "Bob" {
			t.Fatalf("%d rows", len(g.Rows))
		}
		ch := g.Changes(db.ObjRef{Name: "t"})
		want := 3
		if filled {
			want = 2
		}
		if len(ch) != 2 || ch[0].Kind != db.Insert || len(ch[0].Set) != want || (g.Rows[2].Cur[0] == db.Default) != filled {
			t.Errorf("filled by the server %v: %+v", filled, ch)
		}
	}
}

func TestGridCopyFormats(t *testing.T) {
	g := testGrid()
	g.Move(2, 0, true)
	for f, want := range map[CopyFormat]string{
		FmtCSV:       "1,Ann,\n2,Bob,x\n3,Cy,\"y,z\"",
		FmtCSVHeader: "id,name,note\n1,Ann,\n2",
		FmtPlain:     "1\tAnn\tNULL\n2\tBob\tx\n3\tCy\ty,z",
	} {
		got := g.CopyRows(f, "t")
		if !strings.HasPrefix(got, want) {
			t.Errorf("%s:\n got  %q\n want %q", f, got, want)
		}
	}
	if got := g.CopyRows(FmtInsert, "t"); !strings.HasPrefix(got, `INSERT INTO "t" ("id", "name", "note") VALUES ('1', 'Ann', NULL);`) {
		// ints print without quotes
		if !strings.HasPrefix(got, `INSERT INTO "t" ("id", "name", "note") VALUES (1, 'Ann', NULL);`) {
			t.Errorf("insert: %q", got)
		}
	}
	u := &Grid{Dialect: "mssql", W: 60, H: 8}
	u.SetData([]gridCol{{Name: "id"}, {Name: "name"}}, [][]any{{int64(1), "日本 €"}})
	u.Move(0, 1, true)
	if got := u.CopyRows(FmtInsert, "t"); got != `INSERT INTO [t] ([id], [name]) VALUES (1, N'日本 €');` {
		t.Errorf("insert, SQL Server: %q", got)
	}
	u.Cols[0].Computed = true // an INSERT cannot set it
	if got := u.CopyRows(FmtInsert, "t"); got != `INSERT INTO [t] ([name]) VALUES (N'日本 €');` {
		t.Errorf("insert without a computed column: %q", got)
	}
	u.Cols[1].Computed = true
	if got := u.CopyRows(FmtInsert, "t"); got != `INSERT INTO [t] ([id], [name]) VALUES (1, N'日本 €');` {
		t.Errorf("insert with nothing else: %q", got)
	}
	if got := g.CopyRows(FmtMarkdown, "t"); !strings.HasPrefix(got, "| id | name | note |\n| --- | --- | --- |\n| 1 | Ann | NULL |") {
		t.Errorf("markdown: %q", got)
	}
	if got := g.CopyRows(FmtJSON, "t"); !strings.Contains(got, `"name": "Ann"`) || !strings.Contains(got, `"note": null`) {
		t.Errorf("json: %q", got)
	}
	if got := g.CopyRows(FmtHTML, "t"); !strings.Contains(got, "<td>Ann</td>") {
		t.Errorf("html: %q", got)
	}
	g.ClearSelection()
	g.GoRow(0, false)
	g.GoCol(1, false)
	if got := g.CopyCells(FmtPlain, "t"); got != "Ann" {
		t.Errorf("cell: %q", got)
	}
	if got := g.CopyColumn(); got != "Ann\nBob\nCy" {
		t.Errorf("column: %q", got)
	}
}

func TestGridViewFitsDimensions(t *testing.T) {
	th := NewTheme(configTheme())
	g := testGrid()
	g.W, g.H = 40, 6
	for _, focused := range []bool{true, false} {
		lines := strings.Split(g.View(th, focused), "\n")
		if len(lines) != 6 {
			t.Fatalf("height %d", len(lines))
		}
		for i, l := range lines {
			if w := width(l); w != 40 {
				t.Errorf("line %d width %d: %q", i, w, l)
			}
		}
	}
	g.GoCol(2, false)
	g.StartEdit()
	g.edit.Set("a very long value that is way wider than the cell itself!!")
	for _, l := range strings.Split(g.View(th, true), "\n") {
		if width(l) != 40 {
			t.Errorf("editing overflow %d", width(l))
		}
	}
	// Narrow windows must not panic.
	g.W, g.H = 8, 2
	_ = g.View(th, true)
	g.W, g.H = 4, 1
	if g.View(th, true) != "" {
		t.Error("too small renders nothing")
	}
}

func TestGridEditingNullCellWithoutChangeKeepsNull(t *testing.T) {
	g := testGrid()
	g.GoCol(2, false) // Ann's note is NULL
	g.StartEdit()
	g.FinishEdit(true)
	if g.HasPending() || g.Rows[0].Cur[2] != nil {
		t.Fatalf("opening and closing the editor must leave NULL alone: %+v", g.Rows[0])
	}
	g.StartEdit()
	g.edit.Set("hi")
	g.FinishEdit(true)
	if g.Rows[0].Cur[2] != "hi" {
		t.Fatal("a real edit still works")
	}
	// DEFAULT cells of a new row behave the same
	g.AddRow()
	g.GoCol(1, false)
	g.StartEdit()
	g.FinishEdit(true)
	if g.Rows[g.row].Cur[1] != db.Default {
		t.Errorf("DEFAULT must survive an untouched edit: %v", g.Rows[g.row].Cur[1])
	}
}

func TestGridStaleSelectionAfterUndoDoesNotPanic(t *testing.T) {
	g := testGrid()
	g.Move(2, 0, true) // select rows 0..2
	g.AddRow()
	g.AddRow()
	g.Undo()
	g.Undo()
	_ = g.CopyRows(FmtCSV, "t") // used to index past the restored rows
	g.AddRow()
	g.Move(1, 0, true)
	g.DiscardPending()
	_ = g.CopyRows(FmtCSV, "t")
	g.DeleteRows()
	g.Rows = nil
	g.row = 0
	g.StartEdit() // no rows
	g.FinishEdit(true)
}

func TestParseClip(t *testing.T) {
	for in, want := range map[string][][]string{
		"1,Ann,NULL\n2,Bob,x":           {{"1", "Ann", "NULL"}, {"2", "Bob", "x"}},
		"1\tAnn\t\n2\tBob\ty,z":         {{"1", "Ann", ""}, {"2", "Bob", "y,z"}},
		`1,"a,b","say ""hi"""` + "\r\n": {{"1", "a,b", `say "hi"`}},
		"single":                        {{"single"}},
		"":                              nil,
	} {
		got := ParseClip(in, false)
		if len(got) != len(want) {
			t.Errorf("%q: %v", in, got)
			continue
		}
		for i := range want {
			if fmt.Sprint(got[i]) != fmt.Sprint(clipFields(want[i])) {
				t.Errorf("%q row %d: %q want %q", in, i, got[i], want[i])
			}
		}
	}
}

func TestGridPasteAndFind(t *testing.T) {
	g := testGrid()
	g.GoRow(1, false)
	if !g.PasteRows([][]any{{"9", "Zed", "NULL"}, {"10", "Yan"}}) || len(g.Rows) != 5 || g.Rows[2].State != rowNew {
		t.Fatalf("rows: %d", len(g.Rows))
	}
	if g.Rows[2].Cur[2] != "NULL" || g.Rows[3].Cur[2] != db.Default || g.Rows[3].Dirty[2] {
		t.Errorf("pasted text stays text (the word NULL included); uncovered columns stay DEFAULT: %+v", g.Rows[3])
	}
	if n := len(g.Changes(db.ObjRef{Name: "t"})); n != 2 {
		t.Errorf("two inserts: %d", n)
	}
	g2 := testGrid()
	g2.GoRow(1, false)
	g2.GoCol(1, false)
	g2.PasteCells([][]any{{"B1", "b2"}, {"C1", "c2"}, {"over", "the", "edge"}})
	if g2.Rows[1].Cur[1] != "B1" || g2.Rows[1].Cur[2] != "b2" || g2.Rows[2].Cur[1] != "C1" || !g2.Rows[1].Dirty[1] {
		t.Errorf("cells: %+v %+v", g2.Rows[1], g2.Rows[2])
	}
	if len(g2.Rows) != 3 {
		t.Error("pasting cells never adds rows (the third line is clipped)")
	}
	g2.PasteCells([][]any{{"Bob"}}) // pasting the original value back is not a change
	if g2.Rows[1].Dirty[1] {
		t.Error("original value pasted back must clear dirty")
	}
	ro := testGrid()
	ro.Editable = false
	if ro.PasteRows([][]any{{"1"}}) || ro.PasteCells([][]any{{"1"}}) {
		t.Error("read-only grids refuse paste")
	}

	f := testGrid()
	if !f.Find("bob", 1) || f.row != 1 || f.col != 1 {
		t.Errorf("find: %d,%d", f.row, f.col)
	}
	if !f.Find("bob", 1) || f.row != 1 { // wraps around to the same single match
		t.Error("wrap")
	}
	if f.Find("nope", 1) || (&Grid{}).Find("x", 1) {
		t.Error("no match, no data")
	}
	f.GoRow(0, false)
	f.GoCol(0, false)
	if !f.Find("y", -1) || f.row != 2 {
		t.Errorf("backwards from the top wraps to the last match: %d,%d", f.row, f.col)
	}
}

func benchGrid() *Grid {
	cols := make([]gridCol, 20)
	for c := range cols {
		cols[c] = gridCol{Name: fmt.Sprintf("column_%d", c)}
	}
	rows := make([][]any, 300)
	for r := range rows {
		row := make([]any, 20)
		for c := range row {
			switch c % 4 {
			case 0:
				row[c] = int64(r * c)
			case 1:
				row[c] = fmt.Sprintf("some text value %d-%d", r, c)
			case 2:
				row[c] = nil
			default:
				row[c] = float64(r) / 7
			}
		}
		rows[r] = row
	}
	g := &Grid{W: 120, H: 40}
	g.SetData(cols, rows)
	return g
}

// One iteration = 100 cursor steps, each followed by a frame, as Bubble Tea renders after every key.
func benchMoves(b *testing.B, dr, dc int) {
	th := NewTheme(configTheme())
	for b.Loop() {
		g := benchGrid()
		for range 100 {
			g.Move(dr, dc, false)
			_ = g.View(th, true)
		}
	}
}

func BenchmarkGridDown(b *testing.B)  { benchMoves(b, 1, 0) }
func BenchmarkGridRight(b *testing.B) { benchMoves(b, 0, 1) }

func TestDetailMove(t *testing.T) {
	g := &Grid{}
	g.SetData([]gridCol{{Name: "a"}, {Name: "b"}, {Name: "c"}}, [][]any{{1, 2, 3}})
	for _, k := range []string{"j", "down", "tab"} {
		if !detailMove(g, k) {
			t.Fatalf("%s should move", k)
		}
	}
	if g.col != 2 {
		t.Fatalf("col = %d, want 2 after three moves down", g.col)
	}
	detailMove(g, "j") // clamps at the last field
	if g.col != 2 {
		t.Fatalf("col = %d, want 2 at the end", g.col)
	}
	detailMove(g, "home")
	if g.col != 0 || detailMove(g, "enter") {
		t.Fatalf("home should go to 0 and enter is not a move (col=%d)", g.col)
	}
}

func TestCopyCellsAsAllFormats(t *testing.T) {
	g := testGrid()
	g.GoRow(0, false)
	g.GoCol(0, false)
	g.GoRow(1, true)
	g.GoCol(1, true) // ids and names of the first two rows
	if got := g.CopyCells(FmtCSVHeader, "t"); got != "id,name\n1,Ann\n2,Bob" {
		t.Errorf("csv: %q", got)
	}
	for _, f := range CopyFormats {
		if g.CopyCells(f, "t") == "" {
			t.Errorf("%s copied nothing", f)
		}
	}
	if got := g.CopyCells(FmtMarkdown, "t"); !strings.Contains(got, "| id | name |") || strings.Contains(got, "note") {
		t.Errorf("markdown covers only the selected columns: %q", got)
	}
	if got := g.CopyColumn(); got != "2\n"+"Bob\n"+"Cy" && got != "Ann\nBob\nCy" {
		t.Errorf("copy_column: %q", got)
	}
}

func TestColumnMenuSortAndLocalSort(t *testing.T) {
	g := testGrid()
	g.GoCol(1, false)
	var gotName string
	var gotDir int
	m := colMenu{g: g, sort: func(name string, dir int) tea.Cmd { gotName, gotDir = name, dir; g.SortLocal(name, dir); return nil }}
	m.run("sort_desc", "name")
	if gotName != "name" || gotDir != -1 || g.Rows[0].Cur[1] != "Cy" || !g.SortDesc || g.SortCol != "name" {
		t.Fatalf("desc: %s %d %v", gotName, gotDir, g.Rows[0].Cur)
	}
	m.run("sort_asc", "name")
	if g.Rows[0].Cur[1] != "Ann" || g.SortDesc {
		t.Fatalf("asc: %v", g.Rows[0].Cur)
	}
	m.run("sort_none", "name")
	if g.SortCol != "" || g.Rows[2].Cur[1] != "Cy" || g.Rows[0].Cur[1] != "Ann" {
		t.Fatalf("none restores the loaded order: %v", g.Rows[0].Cur)
	}
	g.SortLocal("id", -1) // numbers sort as numbers
	if g.Rows[0].Cur[0] != int64(3) {
		t.Fatalf("numeric: %v", g.Rows[0].Cur)
	}
}

func TestCellDisplayNullEmptyDefault(t *testing.T) {
	for v, want := range map[string]string{"nil": "NULL", "empty": "''", "emptyval": "''", "default": "DEFAULT", "text": "abc"} {
		var in any
		switch v {
		case "nil":
		case "empty":
			in = ""
		case "emptyval":
			in = db.Empty
		case "default":
			in = db.Default
		case "text":
			in = "abc"
		}
		if got := cellDisplay(in, 10); got != want {
			t.Errorf("%s: %q, want %q", v, got, want)
		}
	}
	if !specialCell("") || !specialCell(nil) || specialCell("x") {
		t.Error("NULL, '' and DEFAULT draw dim italic, ordinary text does not")
	}
}

func TestGridRendersWKT(t *testing.T) {
	pt := []byte{1, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xf0, 0x3f, 0, 0, 0, 0, 0, 0, 0, 0x40} // POINT(1 2), little endian
	g := &Grid{W: 60, H: 4, DecodeSpatial: true}
	g.SetData([]gridCol{{Name: "geom"}}, [][]any{{pt}})
	if got := g.cellString(g.Rows[0], 0, 20); got != "POINT(1 2)" {
		t.Fatalf("wkt: %q", got)
	}
	g.DecodeSpatial = false
	if got := g.cellString(g.Rows[0], 0, 20); strings.Contains(got, "POINT") {
		t.Fatalf("decode_spatial off must not decode: %q", got)
	}
}

// engine#949: a geometry reads, opens and is edited as one text, with its SRID, whether the driver gives bytes or hex digits.
func TestGridEditsGeometryAsText(t *testing.T) {
	pt := []byte{0xe6, 0x10, 0, 0, 1, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xf0, 0x3f, 0, 0, 0, 0, 0, 0, 0, 0x40} // as MySQL stores it
	const crdb = "0101000020E6100000000000000000F03F0000000000000040"
	g := &Grid{W: 60, H: 4, DecodeSpatial: true, Editable: true, Dialect: "mysql"}
	g.SetData([]gridCol{{Name: "p", Type: "point"}, {Name: "g", Type: "geometry"}, {Name: "t", Type: "text"}}, [][]any{{pt, crdb, crdb}})
	for c, want := range []string{"SRID=4326;POINT(1 2)", "SRID=4326;POINT(1 2)", crdb} {
		if got := g.cellString(g.Rows[0], c, 60); got != want {
			t.Errorf("column %d: %q", c, got)
		}
		g.col = c
		if !g.StartEdit() || g.edit.Value() != want {
			t.Errorf("column %d opens as %q", c, g.edit.Value())
		}
		g.FinishEdit(true)
	}
	if g.HasPending() {
		t.Error("closing the editor on the same text is an edit")
	}
	if d := strings.Join(rowDetail(g), "\n"); !strings.Contains(d, "p: SRID=4326;POINT(1 2)") {
		t.Errorf("row detail: %s", d)
	}
	g.col = 0
	g.SetCell("SRID=4326;POINT(1 4)")
	want := append(append([]byte{}, pt[:23]...), 0x10, 0x40)
	if got, _ := g.edited(g.Rows[0], 0).([]byte); string(got) != string(want) || g.BadCell() != nil {
		t.Errorf("sent as %x %v", got, g.BadCell())
	}
	g.SetCell("SRID=4326;POINT(1")
	if g.BadCell() == nil {
		t.Error("half a point was taken")
	}
}

func TestGridHitTests(t *testing.T) {
	g := testGrid() // id, name, note
	g.W, g.H = 60, 8
	gw := g.gutterW()
	g.Cols[0].Width, g.Cols[1].Width = 4, 6
	if c, edge := g.HeaderAt(gw + 2); c != 0 || edge {
		t.Errorf("inside id: %d %v", c, edge)
	}
	if c, edge := g.HeaderAt(gw + 5); c != 0 || !edge { // the separator after id
		t.Errorf("edge of id: %d %v", c, edge)
	}
	if c, _ := g.HeaderAt(gw + 7); c != 1 {
		t.Errorf("inside name: %d", c)
	}
	if r, c, ok := g.CellAt(gw+7, 2); !ok || r != 1 || c != 1 {
		t.Errorf("cell: %d %d %v", r, c, ok)
	}
	if _, _, ok := g.CellAt(gw+2, 9); ok {
		t.Error("below the rows is not a cell")
	}
	g.Resize(0, 3)
	if g.Cols[0].Width != 7 {
		t.Errorf("resize: %d", g.Cols[0].Width)
	}
}

func TestEscDeselectsAndTabEditsNextCell(t *testing.T) {
	g := testGrid()
	g.Move(1, 0, true)
	if !g.selecting {
		t.Fatal("shift-move selects")
	}
	g.ClearSelection()
	if g.selecting {
		t.Fatal("esc deselects")
	}
	g.GoRow(0, false)
	g.GoCol(1, false)
	g.StartEdit()
	g.edit.Set("Annie")
	g.EditKey(tea.KeyPressMsg{Code: tea.KeyTab})
	if g.Rows[0].Cur[1] != "Annie" || g.col != 2 || !g.Editing() {
		t.Fatalf("tab saves and edits the next cell: %v col %d editing %v", g.Rows[0].Cur, g.col, g.Editing())
	}
	g.EditKey(tea.KeyPressMsg{Code: tea.KeyTab}) // last column: wraps to the next row
	if g.row != 1 || g.col != 0 || !g.Editing() {
		t.Fatalf("wrap: row %d col %d", g.row, g.col)
	}
	g.EditKey(tea.KeyPressMsg{Code: tea.KeyEscape})
	if g.Editing() {
		t.Fatal("esc closes the editor")
	}
}

func TestCellEditPopoverTab(t *testing.T) {
	var saved string
	var moved int
	d := newCellEdit("name", "Ann", func(s string) tea.Cmd { saved = s; return nil })
	d.next = func(dir int) tea.Cmd { moved = dir; return nil }
	d.ed.SetText("Annie")
	d.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if saved != "Annie" || moved != 1 {
		t.Fatalf("tab: saved %q moved %d", saved, moved)
	}
	d.ed.SetText("a\nb") // multi-line text keeps Tab as indentation
	moved = 0
	d.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if moved != 0 {
		t.Fatal("tab in multi-line text must not leave the popover")
	}
}

func TestThemeSurfaceKeys(t *testing.T) {
	for name, p := range map[string]map[string]string{"dark": darkPalette, "light": lightPalette} {
		for _, k := range []string{"editor_bg", "window_bg", "sidebar_bg", "tabs_bg", "tab_active_bg", "notification_bg", "grid_line", "cell_selection"} {
			if p[k] == "" {
				t.Errorf("%s lacks %s", name, k)
			}
		}
	}
	for name, p := range namedPalettes {
		for _, k := range []string{"editor_bg", "window_bg", "sidebar_bg", "tabs_bg", "tab_active_bg", "notification_bg", "grid_line", "cell_selection"} {
			if p[k] == "" {
				t.Errorf("%s lacks %s", name, k)
			}
		}
	}
	pal := palette(config.Theme{Name: "dark", Colors: map[string]string{"sel_cell": "#123456"}})
	if pal["cell_selection"] != "#123456" {
		t.Errorf("overriding sel_cell must carry to cell_selection: %q", pal["cell_selection"])
	}
	if !strings.Contains(ThemeTOML(config.Theme{Name: "dark"}), `"editor_bg"`) {
		t.Error("theme export lists the new keys")
	}
}

// T-P3-19: JSON copy keeps the column order (and stays valid JSON).
// engine#1089: a text that is not UTF-8 goes to the clipboard as \x and hex digits, and the app's own paste gives the text back.
func TestCopyOfTextThatIsNotUTF8(t *testing.T) {
	g := &Grid{Dialect: "sqlite", W: 60, H: 8}
	g.SetData([]gridCol{{Name: "a"}, {Name: "b"}}, [][]any{{"a\xffb", "é"}})
	for f, want := range map[CopyFormat]string{
		FmtPlain:    "\\x61ff62\té",
		FmtCSV:      "\\x61ff62,é",
		FmtJSON:     `"a": "\\x61ff62"`,
		FmtHTML:     `<td>\x61ff62</td><td>é</td>`,
		FmtMarkdown: `| \x61ff62 | é |`,
		FmtInsert:   `VALUES (CAST(X'61ff62' AS TEXT), 'é');`,
	} {
		if got := g.CopyRows(f, "t"); !strings.Contains(got, want) {
			t.Errorf("%s: %q, want %q", f, got, want)
		}
	}
	if rows := ParseClip(g.CopyRows(FmtPlain, "t"), false); len(rows) != 1 || rows[0][0] != "a\xffb" {
		t.Errorf("pasted %q", rows)
	}
}

// engine#1148: a BLOB column of SQLite can hold a text that reads like binary data, and any other column binary data. A copy of the row has what
// is stored; typed, the same digits are bytes in a BLOB column.
func TestTextThatReadsLikeBytesStaysText(t *testing.T) {
	cols := []gridCol{{Name: "id", PK: true, Filled: true}, {Name: "b", Type: "BLOB"}, {Name: "s", Type: "TEXT"}}
	rows := [][]any{{int64(1), `\x00ff`, []byte{0, 255}}, {int64(2), []byte{0, 255}, `\x00ff`}, {int64(3), `\\x00ff`, `\\x00ff`}, {int64(4), `\x6`, `\X00FF`}}
	grid := func(dialect string) *Grid {
		g := &Grid{Dialect: dialect, W: 60, H: 20, Editable: true}
		data := make([][]any, len(rows))
		for i, r := range rows {
			data[i] = slices.Clone(r)
		}
		g.SetData(slices.Clone(cols), data)
		return g
	}
	sets := func(g *Grid) (out [][]any) {
		t.Helper()
		if err := g.BadCell(); err != nil {
			t.Error(err)
		}
		for _, ch := range g.Changes(db.ObjRef{Name: "m"}) {
			row := make([]any, 2)
			for _, kv := range ch.Set {
				if i := map[string]int{"b": 1, "s": 2}[kv.Col]; i > 0 {
					row[i-1] = kv.Val
				}
			}
			out = append(out, row)
		}
		return out
	}
	var want [][]any
	for _, r := range rows {
		want = append(want, r[1:])
	}
	all := func(g *Grid) { g.GoRow(0, false); g.GoRow(len(rows)-1, true) }

	g := grid("sqlite")
	all(g)
	g.DuplicateRows()
	if got := sets(g); !reflect.DeepEqual(got, want) {
		t.Errorf("duplicated: %q", got)
	}
	for _, f := range []CopyFormat{FmtPlain, FmtCSV, FmtCSVHeader} {
		g := grid("sqlite")
		all(g)
		text := g.CopyRows(f, "m")
		g.PasteRows(ParseClip(text, false))
		if got := sets(g); !reflect.DeepEqual(got, want) {
			t.Errorf("%s pasted: %q", f, got)
		}
		g.row += 1 // a copy of a pasted row, and a reload before it is sent
		g.DuplicateRows()
		ps := g.pendingRows()
		g = grid("sqlite")
		g.putBack(ps)
		if got := sets(g); !reflect.DeepEqual(got, [][]any{want[0], want[1], want[1], want[2], want[3]}) {
			t.Errorf("%s pasted, copied and reloaded: %q", f, got)
		}

		lastClip = clipCopy{} // another program: only the BLOB column says which one it was
		g = grid("sqlite")
		g.PasteRows(ParseClip(text, false))
		g.Rows = slices.DeleteFunc(g.Rows, func(r *gridRow) bool { return r.State == rowNew && r.Cur[1] == `\x6` }) // refused, as typed text is
		if got := sets(g); !reflect.DeepEqual(got[0][0], want[0][0]) || !reflect.DeepEqual(got[1], want[1]) || !reflect.DeepEqual(got[2], want[2]) {
			t.Errorf("%s pasted by another program: %q", f, got)
		}
	}

	// over a cell that shows the same, and back
	g = grid("sqlite")
	g.row, g.col = 0, 1
	text := g.CopyCells(FmtPlain, "m")
	if text != `\x00ff` {
		t.Errorf("one value alone is copied as %q", text)
	}
	g.row = 1
	g.PasteCells(ParseClip(text, true))
	if got := sets(g); len(got) != 1 || got[0][0] != `\x00ff` {
		t.Errorf("text over bytes: %q", got)
	}
	g.SetCell(`\x00ff`) // the cell editor was closed as it is
	if got := sets(g); len(got) != 1 || got[0][0] != `\x00ff` {
		t.Errorf("the same text typed: %q", got)
	}
	g.SetCell(`\x01`)
	if got := sets(g); len(got) != 1 || !reflect.DeepEqual(got[0][0], []byte{1}) {
		t.Errorf("digits typed: %q", got)
	}
	g.Undo()
	if got := sets(g); len(got) != 1 || got[0][0] != `\x00ff` {
		t.Errorf("undone: %q", got)
	}
	g.Undo()
	g.Undo()
	if g.HasPending() {
		t.Error("the paste was not undone")
	}
	g.row = 0
	g.PasteCells(ParseClip(text, true))
	if g.HasPending() {
		t.Error("the value that is stored is a change")
	}

	// where the type of the column decides, it still does
	g = grid("mysql")
	all(g)
	g.PasteRows(ParseClip(g.CopyRows(FmtPlain, "m"), false)[:2])
	if got := sets(g); !reflect.DeepEqual(got, [][]any{{[]byte{0, 255}, `\x00ff`}, {[]byte{0, 255}, `\x00ff`}}) {
		t.Errorf("on MySQL: %q", got)
	}
}

// engine#1128: such a text is shown and edited by its bytes, and goes to the server with them.
func TestTextThatIsNotUTF8KeepsItsBytes(t *testing.T) {
	g := &Grid{Dialect: "sqlite", W: 60, H: 8, Editable: true}
	g.SetData([]gridCol{{Name: "id", PK: true}, {Name: "s", Type: "TEXT"}}, [][]any{{int64(1), "a\xffb"}})
	if v := g.View(Theme{}, true); !strings.Contains(v, `\x61ff62`) {
		t.Errorf("shown as\n%s", v)
	}
	val := func() any {
		ch := g.Changes(db.ObjRef{Name: "t"})
		return ch[len(ch)-1].Set[len(ch[len(ch)-1].Set)-1].Val
	}
	g.DuplicateRows()
	if v := val(); v != "a\xffb" {
		t.Errorf("the copy has %q", v)
	}
	g.col = 1
	g.StartEdit()
	if g.edit.Value() != `\x61ff62` {
		t.Errorf("edited as %q", g.edit.Value())
	}
	g.FinishEdit(true)
	if v := val(); v != "a\xffb" {
		t.Errorf("opened and closed: %q", v)
	}
	for _, x := range []struct{ typed, want any }{{`\x61ff63`, "a\xffc"}, {`\x6162`, "ab"}, {"plain", "plain"}, {[]byte("a\xfe"), "a\xfe"}} {
		g.DiscardPending()
		g.row = 0
		g.SetCell(x.typed)
		if v := val(); v != x.want {
			t.Errorf("%q typed: %#v", x.typed, v)
		}
	}
	g.DiscardPending()
	g.SetCell(`\x61f`)
	if g.BadCell() == nil {
		t.Error("half a byte was accepted")
	}
	g.DiscardPending()
	if n, skipped := g.ReplaceSkip(FindSpec{Text: "6"}, "7", true); n != 0 || skipped != 1 {
		t.Errorf("replaced in %d, skipped %d: the digits are not the text", n, skipped)
	}
}

func TestM18JSONCopyKeepsColumnOrder(t *testing.T) {
	g := &Grid{W: 60, H: 8}
	g.SetData([]gridCol{{Name: "name"}, {Name: "city"}}, [][]any{{"Ann", "Paris"}, {"Bob", nil}})
	g.Move(1, 0, true)
	got := g.CopyRows(FmtJSON, "t")
	if strings.Index(got, `"name"`) > strings.Index(got, `"city"`) {
		t.Errorf("keys reordered:\n%s", got)
	}
	var docs []map[string]any
	if err := json.Unmarshal([]byte(got), &docs); err != nil || len(docs) != 2 || docs[1]["city"] != nil {
		t.Errorf("invalid JSON %v:\n%s", err, got)
	}
}

func TestM9MultiRowEditStagesOnePerRow(t *testing.T) {
	g := testGrid()
	g.GoCol(1, false)
	g.GoRow(0, false)
	g.GoRow(2, true) // rows 1..3 selected
	g.MoveField(1)   // the detail pane walks fields without losing the rows
	g.MoveField(-1)
	if n := g.SetColumn("Z"); n != 3 {
		t.Fatalf("set column touched %d rows", n)
	}
	if len(g.Changes(db.ObjRef{Name: "t"})) != 3 {
		t.Error("one pending update per selected row")
	}
	g.Undo()
	if g.HasPending() {
		t.Error("one undo step clears all three")
	}
}

func TestM11PrettyMinify(t *testing.T) {
	g := &Grid{Editable: true, W: 40, H: 5}
	g.SetData([]gridCol{{Name: "id"}, {Name: "doc"}}, [][]any{{int64(1), `{"a":1,"b":[1,2]}`}, {int64(2), "plain"}})
	g.GoCol(1, false)
	g.GoRow(0, false)
	g.GoRow(1, true)
	if n := g.MapColumn(func(v any) (any, bool) { return reformatJSON(v, true) }); n != 1 || !strings.Contains(g.Rows[0].Cur[1].(string), "\n") {
		t.Fatalf("pretty: %d %v", n, g.Rows[0].Cur[1])
	}
	g.MapColumn(func(v any) (any, bool) { return reformatJSON(v, false) })
	if g.Rows[0].Cur[1] != `{"a":1,"b":[1,2]}` || g.Rows[1].Cur[1] != "plain" {
		t.Errorf("minify: %v", g.Rows[0].Cur[1])
	}
}

// P2-036: a case-insensitive replace works when folding changes byte lengths.
func TestReplaceFoldNonASCII(t *testing.T) {
	got, ok := FindSpec{Text: "kelly", Op: FindContains}.replaceIn("Kelly!", "X")
	if !ok || got != "X!" {
		t.Fatalf("got %q %v", got, ok)
	}
}

func TestColumnsGrowWithLaterPages(t *testing.T) {
	cols := func() []gridCol { return []gridCol{{Name: "id"}, {Name: "label"}} }
	g := &Grid{W: 80, H: 10}
	g.SetData(cols(), [][]any{{int64(1), "label 1"}})
	g.SetData(cols(), [][]any{{int64(99901), "label 99901"}})
	if v := stripANSI(g.View(NewTheme(configTheme()), true)); !strings.Contains(v, "99901│label 99901") {
		t.Errorf("a later page is cut:\n%s", v)
	}
	g.SetData(cols(), [][]any{{int64(2), "x"}})
	if w := g.Cols[1].Width; w != 11 {
		t.Errorf("a column shrank to %d between pages", w)
	}
	g.Append([][]any{{int64(1234567), "x"}}) // Load more
	if w := g.Cols[0].Width; w != 7 {
		t.Errorf("Load more left the id column %d wide", w)
	}
	g.Resize(1, -5)
	g.SetData(cols(), [][]any{{int64(99901), "label 99901"}})
	if w := g.Cols[1].Width; w != 6 {
		t.Errorf("the width the user chose became %d", w)
	}
}

// SELECT name, * FROM people has the column name twice: a statement names it once, and two different values for it are refused.
func TestAColumnThatIsThereTwiceIsSentOnce(t *testing.T) {
	ref := db.ObjRef{Name: "people"}
	fresh := func() *Grid {
		g := &Grid{Editable: true, W: 80, H: 10}
		g.SetData([]gridCol{{Name: "name"}, {Name: "id", PK: true, Filled: true}, {Name: "name"}, {Name: "email"}}, [][]any{{"a", int64(1), "a", "a@x"}})
		return g
	}
	set := func(g *Grid, row, col int, v any) {
		t.Helper()
		if g.row, g.col = row, col; !g.SetCell(v) {
			t.Fatal("not editable")
		}
	}
	for _, c := range []struct {
		name string
		do   func(g *Grid)
		want string // "" = refused
	}{
		{"one copy", func(g *Grid) { set(g, 0, 2, "b") }, "[{name b}]"},
		{"both the same", func(g *Grid) { set(g, 0, 0, "b"); set(g, 0, 2, "b"); set(g, 0, 3, "b@x") }, "[{name b} {email b@x}]"},
		{"two values", func(g *Grid) { set(g, 0, 0, "b"); set(g, 0, 2, "c") }, ""},
		{"a value and NULL", func(g *Grid) { set(g, 0, 0, "b"); set(g, 0, 2, db.Null) }, ""},
		{"a new row", func(g *Grid) { g.AddRow(); set(g, 1, 2, "b") }, "[{name b}]"},
		{"a new row with two values", func(g *Grid) { g.AddRow(); set(g, 1, 0, "b"); set(g, 1, 2, "c") }, ""},
		{"a copy of a row", func(g *Grid) { g.DuplicateRows() }, "[{name a} {email a@x}]"},
		{"a copy, one changed", func(g *Grid) { g.DuplicateRows(); set(g, 1, 2, "b") }, "[{name b} {email a@x}]"},
		{"a copy, the first changed", func(g *Grid) { g.DuplicateRows(); set(g, 1, 0, "b") }, "[{name b} {email a@x}]"},
		{"a copy, two values", func(g *Grid) { g.DuplicateRows(); set(g, 1, 0, "b"); set(g, 1, 2, "c") }, ""},
		{"a copy of a new row", func(g *Grid) { g.AddRow(); set(g, 1, 0, "b"); g.DuplicateRows(); g.row = 1; g.DeleteRows() }, "[{name b} " + fmt.Sprintf("{email %v}]", db.Default)},
	} {
		g := fresh()
		c.do(g)
		err := g.BadCell()
		if c.want == "" {
			if err == nil || !strings.Contains(err.Error(), "column name is in the result twice") {
				t.Errorf("%s: not refused: %v", c.name, err)
			}
			continue
		}
		ch := g.Changes(ref)
		if err != nil || len(ch) != 1 {
			t.Errorf("%s: %v %v", c.name, err, ch)
			continue
		}
		if got := fmt.Sprint(ch[0].Set); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

// #754: the header of a sorted column shows its arrow, whatever else there is to show in it.
func TestSortArrowIsNeverCut(t *testing.T) {
	head := func(g *Grid) string {
		g.W, g.H = 60, 4
		return strings.TrimRight(strings.Split(stripANSI(g.View(NewTheme(configTheme()), true)), "\n")[0], " ")
	}
	h := newHarness(t, nil)
	h.connect()
	h.openCustomers()
	h.press("s")
	h.want("⚷id ▲")
	h.press("s")
	h.want("⚷id ▼")
	tt := h.a.ws().tab().(*tableTab)
	tt.sort = []db.Sort{{Column: "id"}, {Column: "name", Desc: true}}
	h.pump(tt.load())
	h.want("⚷id ▲1│name ▼2")

	g := &Grid{}
	g.SetData([]gridCol{{Name: "event_id", PK: true}, {Name: "a_rather_long_name_of_a_column_that_is_cut"}}, [][]any{{"1", "2"}})
	g.SortLocal("event_id", 1)
	if got := head(g); !strings.Contains(got, "⚷event_id ▲│") {
		t.Error(got)
	}
	g.SortLocal("a_rather_long_name_of_a_column_that_is_cut", -1)
	if got := head(g); !strings.HasSuffix(got, "of_a_column_that_i… ▼") {
		t.Error(got)
	}
	g.Resize(0, -20) // the user made it narrow
	g.SortLocal("event_id", -1)
	if got := head(g); !strings.Contains(got, "│⚷… ▼│") {
		t.Error(got)
	}
}

// #763: what is typed is in view, and a column grows with the values staged in it, up to the automatic width.
func TestColumnsGrowWithTheEdits(t *testing.T) {
	g := &Grid{Editable: true, W: 60, H: 6}
	line := func(i int) string {
		return strings.TrimRight(strings.Split(stripANSI(g.View(NewTheme(configTheme()), true)), "\n")[i], " ")
	}
	g.SetData([]gridCol{{Name: "id", PK: true}, {Name: "a"}, {Name: "no"}}, nil)
	g.AddRow()
	if got := line(1); !strings.HasSuffix(got, "│DEFAULT│DEFAULT│DEFAULT") {
		t.Errorf("a new row: %q", got)
	}
	g.GoCol(1, false)
	g.StartEdit()
	g.edit.Handle(tea.PasteMsg{Content: "Hello world"})
	if got := line(1); !strings.HasSuffix(got, "│Hello world     │DEFAULT") {
		t.Errorf("typing: %q", got)
	}
	g.edit.Handle(tea.PasteMsg{Content: ", and more than sixteen"})
	if got := line(1); !strings.Contains(got, "│Hello world, and more than sixteen") {
		t.Errorf("typing on: %q", got)
	}
	if c, edge := g.HeaderAt(strings.Index(strings.ReplaceAll(strings.ReplaceAll(line(0), "│", "|"), "⚷", "k"), "|no") + 1); c != 2 || edge {
		t.Errorf("a click on the header behind the editor finds column %d, edge %v", c, edge)
	}
	g.FinishEdit(false)
	if got := line(1); !strings.HasSuffix(got, "│DEFAULT│DEFAULT│DEFAULT") {
		t.Errorf("not saved: %q", got)
	}
	g.SetCell("prod 2WPP")
	if got := line(1); !strings.HasSuffix(got, "│DEFAULT│prod 2WPP│DEFAULT") {
		t.Errorf("saved: %q", got)
	}
	g.PasteCells([][]any{{strings.Repeat("x", 50), "12345678"}})
	if got := []int{g.Cols[0].Width, g.Cols[1].Width, g.Cols[2].Width}; !slices.Equal(got, []int{7, maxAutoWidth, 8}) {
		t.Errorf("pasted: %v", got)
	}

	// at the right edge the column moves into view while it is edited; a width the user chose is kept
	g = &Grid{Editable: true, W: 30, H: 6}
	g.SetData([]gridCol{{Name: "one"}, {Name: "two"}, {Name: "six"}}, [][]any{{"123456789", "123456789", "abc"}})
	g.Resize(2, -1)
	g.GoCol(2, false)
	g.StartEdit()
	g.edit.Handle(tea.PasteMsg{Content: "def"})
	if got := line(1); !strings.Contains(got, "│abcdef") {
		t.Errorf("at the edge: %q", got)
	}
	g.FinishEdit(true)
	if g.Cols[2].Width != 4 {
		t.Errorf("the chosen width became %d", g.Cols[2].Width)
	}
}

// #970: a generated column takes no value, whichever way it comes in.
func TestGeneratedColumnTakesNoValue(t *testing.T) {
	fresh := func() *Grid {
		g := &Grid{Editable: true, W: 60, H: 5}
		g.SetData([]gridCol{{Name: "id", PK: true}, {Name: "sum", Type: "VARCHAR", Computed: true, Filled: true}, {Name: "name", Type: "VARCHAR"}}, [][]any{{int64(1), "2x", "Ann x"}, {int64(2), "3x", "Bob x"}})
		return g
	}
	g := fresh()
	g.GoCol(1, false)
	if g.StartEdit() || g.SetCell("9") || g.setSelected("9") > 0 || g.enterDoes(true) != "quick look" || g.fixed() == nil || len(g.undo) > 0 {
		t.Errorf("the cell was changed: %v", g.Rows[0].Cur)
	}
	if g.PasteCells([][]any{{"9"}, {"9"}}) {
		t.Error("a paste into the column alone says it did something")
	}
	g.GoCol(0, false)
	if !g.PasteCells([][]any{{"7", "9", "Cid"}}) || g.Rows[0].Cur[0] != "7" || g.Rows[0].Cur[1] != "2x" || g.Rows[0].Cur[2] != "Cid" {
		t.Errorf("paste over it: %v", g.Rows[0].Cur)
	}
	if g.PasteRows([][]any{{"5", "9", "Eve"}}); g.cur().Cur[1] != db.Default || g.cur().Dirty[1] {
		t.Errorf("pasted row: %v", g.cur().Cur)
	}
	g = fresh()
	if n, skipped := g.ReplaceSkip(FindSpec{Text: "x", Op: FindContains}, "y", true); n != 2 || skipped != 2 || g.Rows[0].Cur[1] != "2x" {
		t.Errorf("replace: %d, %d skipped, %v", n, skipped, g.Rows[0].Cur)
	}
	g = fresh()
	g.GoCol(0, false)
	g.StartEdit()
	if !g.TabEdit(1) || g.col != 2 || !g.TabEdit(-1) || g.col != 0 || !g.TabEdit(1) || !g.TabEdit(1) || g.row != 1 || g.col != 0 {
		t.Errorf("Tab goes to %d,%d", g.row, g.col)
	}
}
