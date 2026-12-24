package ui

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/websrc"
)

// carryCase is a draft of a table, what the other side did to the table meanwhile, and what has to come out.
type carryCase struct {
	name     string
	terminal func(*tableTab)
	browser  string // the same edit on d, the browser's draft
	now      func(*structureLoadedMsg)
	want     string // the table that the draft describes afterwards
	left     string // the changes that are named as not carried over
	both     string // those that both sides made
}

// the table before: id is the key, i an index on a, f a key of a
func carryTable() structureLoadedMsg {
	return structureLoadedMsg{
		cols: []db.Column{{Name: "id", Type: "int", PK: true}, {Name: "a", Type: "text", Nullable: true}, {Name: "b", Type: "text", Nullable: true}},
		idxs: []db.Index{{Name: "i", Columns: []string{"a"}, Algorithm: "btree"}},
		fks:  []db.ForeignKey{{Name: "f", Columns: []string{"a"}, RefSchema: "public", RefTable: "orders", RefColumns: []string{"id"}, OnUpdate: "NO ACTION", OnDelete: "NO ACTION"}},
	}
}

func carryCases() (out []carryCase) {
	set := func(row, col int, v any) func(*tableTab) {
		return func(t *tableTab) { t.structGrid.row, t.structGrid.col = row, col; t.structGrid.SetCell(v) }
	}
	add := func(g *Grid, cells map[int]any) {
		g.row = len(g.Rows) - 1
		g.AddRow()
		for c, v := range cells {
			g.col = c
			g.SetCell(v)
		}
	}
	addIndex := func(cols string) func(*tableTab) {
		return func(t *tableTab) { add(t.idxGrid, map[int]any{icName: "x", icCols: cols}) }
	}
	addKey := func(t *tableTab) { // a new foreign key of b
		t.structGrid.row = 2
		t.setFKs(append(slices.Clone(t.fkDrafts()), fkDraft{isNew: true, ForeignKey: db.ForeignKey{Columns: []string{t.fkColumn(t.structGrid)}, RefSchema: "public", RefTable: "orders", RefColumns: []string{"id"}, OnUpdate: "NO ACTION", OnDelete: "NO ACTION"}}))
	}
	editKey := func(f func(*fkDraft)) func(*tableTab) {
		return func(t *tableTab) { d := slices.Clone(t.fkDrafts()); f(&d[0]); t.setFKs(d) }
	}
	type edit struct {
		name     string
		terminal func(*tableTab)
		browser  string
	}
	const newIndex = `d.idx.push({ orig: '', name: 'x', cols: '%s', unique: false, algorithm: '', condition: '' })`
	addCol := edit{"add", func(t *tableTab) { add(t.structGrid, map[int]any{scName: "n", scType: "text"}) }, `d.cols.push({ orig: '', name: 'n', type: 'text', nullable: true, def: '', pk: false, extra: '' })`}
	drop := edit{"drop", func(t *tableTab) { t.structGrid.row = 2; t.structGrid.DeleteRows() }, `d.cols[2].gone = true`}
	rename := edit{"rename", set(2, scName, "b9"), `d.cols[2].name = 'b9'`}
	retype := edit{"retype", set(2, scType, "bigint"), `d.cols[2].type = 'bigint'`}
	deflt := edit{"default", set(2, scDefault, "7"), `d.cols[2].def = '7'`}
	null := edit{"nullability", set(2, scNull, "NO"), `d.cols[2].nullable = false`}
	key := edit{"primary key", set(2, scPK, "YES"), `d.cols[2].pk = true`}
	index := edit{"index", addIndex("b DESC"), fmt.Sprintf(newIndex, "b DESC")}
	fk := edit{"foreign key", addKey, `d.fks.push({ orig: '', name: '', cols: 'b', refSchema: 'public', refTable: 'orders', refCols: 'id', onUpdate: 'NO ACTION', onDelete: 'NO ACTION' })`}
	other := map[string]func(*structureLoadedMsg){
		"added a column": func(m *structureLoadedMsg) {
			m.cols = append(m.cols, db.Column{Name: "zz", Type: "int", Nullable: true})
		},
		"dropped it": func(m *structureLoadedMsg) { m.cols = m.cols[:2] },
		"renamed it": func(m *structureLoadedMsg) { m.cols[2].Name = "c" },
		"changed its type": func(m *structureLoadedMsg) {
			m.cols[2].Type = "varchar"
		},
	}
	const id, a, rest = "id int key, a text null", ", b text null", "; i(a); f(a) NO ACTION"
	x := func(e edit, they, want, left, both string) {
		out = append(out, carryCase{e.name + " / " + they, e.terminal, e.browser, other[they], want, left, both})
	}
	x(addCol, "added a column", id+a+", n text null, zz int null"+rest, "", "")
	x(addCol, "dropped it", id+", n text null"+rest, "", "")
	x(addCol, "renamed it", id+", n text null, c text null"+rest, "", "")
	x(addCol, "changed its type", id+", b varchar null, n text null"+rest, "", "")
	x(drop, "added a column", id+", zz int null"+rest, "", "")
	x(drop, "dropped it", id+rest, "", "")
	x(drop, "renamed it", id+", c text null"+rest, "", "")
	x(drop, "changed its type", id+rest, "", "")
	x(rename, "added a column", id+", b>b9 text null, zz int null"+rest, "", "")
	x(rename, "changed its type", id+", b>b9 varchar null"+rest, "", "")
	x(retype, "added a column", id+", b bigint null, zz int null"+rest, "", "")
	x(retype, "changed its type", id+", b bigint null"+rest, "", "column b")
	x(deflt, "added a column", id+", b text null =7, zz int null"+rest, "", "")
	x(deflt, "changed its type", id+", b varchar null =7"+rest, "", "")
	x(null, "added a column", id+", b text, zz int null"+rest, "", "")
	x(null, "changed its type", id+", b varchar"+rest, "", "")
	x(key, "added a column", id+", b text null key, zz int null"+rest, "", "")
	x(key, "changed its type", id+", b varchar null key"+rest, "", "")
	x(index, "added a column", id+a+", zz int null; i(a); x(b DESC); f(a) NO ACTION", "", "")
	x(index, "changed its type", id+", b varchar null; i(a); x(b DESC); f(a) NO ACTION", "", "")
	x(fk, "added a column", id+a+", zz int null"+rest+"; (b) NO ACTION", "", "")
	x(fk, "changed its type", id+", b varchar null"+rest+"; (b) NO ACTION", "", "")
	for _, e := range []edit{rename, retype, deflt, null, key} { // a change of a column that is gone, under this name at least
		x(e, "dropped it", id+rest, "column b", "")
		x(e, "renamed it", id+", c text null"+rest, "column b", "")
	}
	x(index, "dropped it", id+rest, "index x", "")
	x(index, "renamed it", id+", c text null"+rest, "index x", "")
	x(fk, "dropped it", id+rest, "foreign key on b", "")
	x(fk, "renamed it", id+", c text null"+rest, "foreign key on b", "")

	cascade := editKey(func(f *fkDraft) { f.OnDelete = "CASCADE" })
	indexOnB := func(t *tableTab) { t.idxGrid.row, t.idxGrid.col = 0, icCols; t.idxGrid.SetCell("a, b") }
	return append(out,
		carryCase{"both made the same change", retype.terminal, retype.browser, func(m *structureLoadedMsg) { m.cols[2].Type = "bigint" }, id + ", b bigint null" + rest, "", ""},
		carryCase{"an index changed, its new column dropped", indexOnB, `d.idx[0].cols = 'a, b'`, other["dropped it"], id + rest, "index i", ""},
		carryCase{"an index changed by both", indexOnB, `d.idx[0].cols = 'a, b'`, func(m *structureLoadedMsg) {
			m.idxs = []db.Index{{Name: "i", Columns: []string{"a DESC"}, Algorithm: "btree"}}
		}, id + a + "; i(a, b); f(a) NO ACTION", "", "index i"},
		carryCase{"an index changed, and dropped", indexOnB, `d.idx[0].cols = 'a, b'`, func(m *structureLoadedMsg) { m.idxs = nil }, id + a + "; f(a) NO ACTION", "index i", ""},
		carryCase{"a foreign key changed", cascade, `d.fks[0].onDelete = 'CASCADE'`, other["added a column"], id + a + ", zz int null; i(a); f(a) CASCADE", "", ""},
		carryCase{"a foreign key changed by both", cascade, `d.fks[0].onDelete = 'CASCADE'`, func(m *structureLoadedMsg) { m.fks[0].OnDelete = "SET NULL" }, id + a + "; i(a); f(a) CASCADE", "", "foreign key f"},
		carryCase{"a foreign key changed, and dropped", cascade, `d.fks[0].onDelete = 'CASCADE'`, func(m *structureLoadedMsg) { m.fks = nil }, id + a + "; i(a)", "foreign key f", ""},
		carryCase{"a foreign key deleted", editKey(func(f *fkDraft) { f.gone = true }), `d.fks[0].gone = true`, other["added a column"], id + a + ", zz int null; i(a)", "", ""},
		carryCase{"a column moved", func(t *tableTab) { t.view, t.structGrid.row = viewStructure, 2; t.moveColumn(t.structGrid, -1) }, `d.cols.splice(1, 0, d.cols.pop())`, other["added a column"], "id int key, b text null, zz int null, a text null" + rest, "", ""},
	)
}

func defText(d *db.TableDef) string {
	var cols, out []string
	for _, c := range d.Columns {
		s := c.Name + " " + c.Type
		if c.OrigName != "" && c.OrigName != c.Name {
			s = c.OrigName + ">" + s
		}
		for _, x := range []struct {
			is   bool
			text string
		}{{c.Nullable, " null"}, {c.PK, " key"}, {c.HasDef, " =" + c.Default}} {
			if x.is {
				s += x.text
			}
		}
		cols = append(cols, s)
	}
	out = append(out, strings.Join(cols, ", "))
	for _, x := range d.Indexes {
		out = append(out, x.Name+"("+strings.Join(x.Columns, ", ")+")")
	}
	for _, f := range d.ForeignKeys {
		out = append(out, f.Name+"("+strings.Join(f.Columns, ", ")+") "+f.OnDelete)
	}
	return strings.Join(out, "; ")
}

// structureTab has the structure of customers open, on an engine that can move columns.
func structureTab(t *testing.T) (*harness, *tableTab) {
	t.Helper()
	h := newHarness(t, nil)
	h.fake.reorder = true
	h.connect()
	h.openCustomers()
	h.prefix(")")
	h.want("column_name")
	return h, h.a.ws().tab().(*tableTab)
}

func TestCarryOver(t *testing.T) {
	_, tab := structureTab(t)
	for _, c := range carryCases() {
		now := carryTable()
		c.now(&now)
		tab.showStructure(carryTable())
		c.terminal(tab)
		left, both, _ := tab.carryOver(now)
		d, err := tab.newDef()
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got := defText(d); got != c.want || strings.Join(left, ", ") != c.left || strings.Join(both, ", ") != c.both {
			t.Errorf("%s:\n got %s  left %q  both %q\nwant %s  left %q  both %q", c.name, got, left, both, c.want, c.left, c.both)
		}
		if pending := c.want != defText(tab.oldDef()); tab.structPending() != pending {
			t.Errorf("%s: pending %v, want %v", c.name, tab.structPending(), pending)
		}
	}
}

// Where the server cannot place a column, a new one stands at the end, as it will in the table.
func TestCarryOverNewColumnPlace(t *testing.T) {
	for _, rebuilds := range []bool{false, true} { // it cannot move one, or only by making the table again
		_, tab := structureTab(t)
		tab.ws.caps.ReorderColumns, tab.ws.caps.MoveRebuilds = rebuilds, rebuilds
		tab.showStructure(carryTable())
		tab.structInput(keyMsg("i"))
		tab.structGrid.SetCell("n")
		now := carryTable()
		now.cols = append(now.cols, db.Column{Name: "zz", Type: "int"})
		tab.carryOver(now)
		d, err := tab.newDef()
		if err != nil {
			t.Fatal(err)
		}
		if g := tab.structGrid; d.Columns[3].Name != "zz" || d.Columns[4].Name != "n" || g.row != 4 || cellStr(g.Rows[4].Cur[scNum]) != "5" {
			t.Errorf("%s, cursor on %d", defText(d), g.row)
		}
	}
}

// The browser carries a draft over by the same rules, and says the same about what changed.
func TestParityCarryOver(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is not installed: the browser's half runs in it")
	}
	src, err := filepath.Abs(filepath.Join(websrc.Dir(t, filepath.Join("..", "..")), "src", "utils", "tabledef.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(src); err != nil || !bytes.Contains(b, []byte("const lost =")) {
		t.Skip("this web app does not name an index or a key of a column that is gone yet")
	}
	type side struct {
		Cols []db.Column
		Idx  []db.Index
		Fks  []db.ForeignKey
	}
	cases := carryCases()
	var js strings.Builder
	was := carryTable()
	js.WriteString("const { draftOf, newDef, carryOver, changedMeanwhile } = await import(process.argv[1]), out = [], S = JSON.parse(process.argv[2])\nconst of = (s) => draftOf('t', s.Cols, s.Idx ?? [], s.Fks ?? [], 'public'), was = of(S[0])\nlet d, r, now\n")
	sides := []side{{was.cols, was.idxs, was.fks}}
	for i, c := range cases {
		now := carryTable()
		c.now(&now)
		sides = append(sides, side{now.cols, now.idxs, now.fks})
		fmt.Fprintf(&js, "now = of(S[%d]); d = structuredClone(was); %s\nr = carryOver(d, was, now); out.push({ def: newDef('public', r.d, now), left: r.left, both: r.both, what: changedMeanwhile(was, now) })\n", i+1, c.browser)
	}
	js.WriteString("console.log(JSON.stringify(out))")
	in, _ := json.Marshal(sides)
	cmd := exec.Command(node, "--input-type=module", "-e", js.String(), "file://"+filepath.ToSlash(src), string(in))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	b, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v: %s", err, stderr.String())
	}
	var got []struct {
		Def              db.TableDef
		Left, Both, What []string
	}
	if err := json.Unmarshal(b, &got); err != nil || len(got) != len(cases) {
		t.Fatalf("%v: %s", err, b)
	}
	for i, c := range cases {
		g := got[i]
		if def := defText(&g.Def); def != c.want || strings.Join(g.Left, ", ") != c.left || strings.Join(g.Both, ", ") != c.both {
			t.Errorf("%s:\n got %s  left %q  both %q\nwant %s  left %q  both %q", c.name, def, g.Left, g.Both, c.want, c.left, c.both)
		}
		now := carryTable()
		c.now(&now)
		if mine := changedMeanwhile(was, now); !slices.Equal(mine, g.What) {
			t.Errorf("%s: the terminal says %q, the browser %q", c.name, mine, g.What)
		}
	}
}

func TestChangedMeanwhile(t *testing.T) {
	was, turned, none := carryTable(), carryTable(), carryTable()
	slices.Reverse(turned.cols)
	none.fks[0].Name, was.fks[0].Name = "", "" // SQLite
	if got := changedMeanwhile(was, none); got != nil {
		t.Errorf("the same table: %q", got)
	}
	turned.fks[0].Name = ""
	if got := strings.Join(changedMeanwhile(was, turned), ", "); got != "its columns have another order" {
		t.Error(got)
	}
	none.fks[0].OnDelete = "CASCADE"
	if got := strings.Join(changedMeanwhile(was, none), ", "); got != "foreign key without a name is new, foreign key without a name is gone" {
		t.Error(got)
	}
}

// A draft of a table that somebody else changed: neither a preview nor a commit goes on, and the way forward is offered.
func TestStructureChangedMeanwhile(t *testing.T) {
	open := func(t *testing.T) (*harness, *tableTab) {
		h, tab := structureTab(t)
		tab.structGrid.GoRow(1, false)
		h.press("right", "e")
		h.typeText("2")
		h.press("enter")
		return h, tab
	}
	change := func(h *harness) { h.fake.moreCols = []db.Column{{Name: "zz", Type: "int"}} }
	const said = "The table was changed meanwhile: column zz is new."
	names := func(tab *tableTab) (out []string) {
		for _, r := range tab.structGrid.Rows {
			out = append(out, cellStr(r.Cur[scName]))
		}
		return out
	}
	for _, key := range []string{"P", "s"} {
		t.Run("carry over after "+key, func(t *testing.T) {
			h, tab := open(t)
			change(h)
			h.prefix(key)
			h.want(said)
			h.press("esc") // the draft stays as it was
			if !tab.structPending() || slices.Contains(names(tab), "zz") {
				t.Fatalf("after Esc: %q", names(tab))
			}
			h.want("table changed meanwhile")
			h.prefix(key)
			h.press("c")
			h.want("your changes were carried over")
			h.wantSent(0)
			if got := names(tab); !slices.Contains(got, "zz") || got[1] != "name2" || tab.moved != nil {
				t.Fatalf("carried over: %q", got)
			}
			h.prefix("s")
			h.wantSent(1)
			if h.fake.lastOld == nil || !slices.ContainsFunc(h.fake.lastOld.Columns, func(c db.Column) bool { return c.Name == "zz" }) {
				t.Error("planned against the table as it was")
			}
		})
	}
	t.Run("while the preview is open", func(t *testing.T) {
		h, _ := open(t)
		h.prefix("P")
		h.want("Preview: 1 statement(s)")
		change(h)
		h.press("enter")
		h.want(said)
		h.wantSent(0)
	})
	t.Run("discard", func(t *testing.T) {
		h, tab := open(t)
		change(h)
		h.prefix("s")
		h.press("d")
		if got := names(tab); tab.structPending() || got[1] != "name" || !slices.Contains(got, "zz") {
			t.Errorf("%q", got)
		}
		h.wantSent(0)
	})
	t.Run("both changed it", func(t *testing.T) {
		h, tab := open(t)
		now := structureLoadedMsg{cols: slices.Clone(tab.loaded.cols)}
		now.cols[1].Name = "other"
		h.pump(tab.askCarry(now))
		h.press("c")
		h.want("Not carried over, because it is gone from the table: your change of column name.")
	})
	t.Run("a statement in a query tab", func(t *testing.T) {
		h, tab := open(t)
		w := h.a.ws()
		h.pump(w.rowsChanged(nil, oneTable(tab.ref))) // rows only
		if tab.moved != nil {
			t.Fatal("the structure is the same")
		}
		change(h)
		h.pump(w.rowsChanged(nil, oneTable(tab.ref)))
		h.want("table changed meanwhile")
		h.prefix("backspace")
		h.wantNot("table changed meanwhile")
		if tab.structPending() || !slices.Contains(names(tab), "zz") {
			t.Errorf("after Discard: %q", names(tab))
		}
	})
	t.Run("its own commit", func(t *testing.T) { // the browser once took it for somebody else's (web#429)
		h, tab := open(t)
		check := tab.checkMoved() // asked before the commit, answered after it
		h.prefix("s")
		h.wantSent(1)
		change(h) // stands for what the commit changed
		h.pump(check)
		h.wantNot("meanwhile")
		if tab.moved != nil || tab.structPending() {
			t.Error("a message about its own commit")
		}
	})
	t.Run("a commit that failed half way", func(t *testing.T) {
		h, tab := open(t)
		h.fake.noTx, h.fake.failApply = true, errors.New("no space")
		h.prefix("s")
		h.press("esc")
		tab.sentPart = true // the fake's one statement is never saved in part
		change(h)
		h.prefix("s")
		h.want("The last commit failed and may have")
		h.wantNot("was changed meanwhile")
	})
}
