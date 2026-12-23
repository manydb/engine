package ui

import (
	"reflect"
	"strings"
	"testing"

	"manydb/internal/db"
)

func TestDuplicateLeavesMissingFieldsOut(t *testing.T) {
	g := &Grid{Editable: true}
	g.SetData([]gridCol{{Name: "_id"}, {Name: "a"}, {Name: "b"}, {Name: "c"}}, [][]any{{"1", nil, nil, "x"}})
	g.SetDocs([]string{`{"_id":"1","a":null,"c":"x"}`})
	g.DuplicateRows()
	g.DuplicateRows() // a copy of the copy
	for _, ch := range g.Changes(db.ObjRef{Name: "t"}) {
		var names []string
		for _, kv := range ch.Set {
			names = append(names, kv.Col)
		}
		if ch.Like != `{"_id":"1","a":null,"c":"x"}` {
			t.Errorf("the copy does not bring its document: %q", ch.Like)
		}
		if strings.Join(names, ",") != "_id,a,c" {
			t.Errorf("sets %v", names)
		}
	}
	g.DiscardPending()
	g.SetDocs(nil)
	g.row = 0
	g.DuplicateRows()
	if ch := g.Changes(db.ObjRef{Name: "t"}); len(ch) != 1 || len(ch[0].Set) != 3 {
		t.Errorf("%+v", ch)
	}
}

// A cell that is edited in a copy is read like the same edit in the row it came from.
func TestEditedCopyKeepsTheKindOfItsValues(t *testing.T) {
	g := &Grid{Editable: true}
	g.SetData([]gridCol{{Name: "id", PK: true}, {Name: "b"}, {Name: "n"}, {Name: "s"}}, [][]any{{"1", []byte{1, 0xff}, int64(42), "42"}})
	g.DuplicateRows()
	g.DuplicateRows() // a copy of the copy
	for c, v := range []string{"2", `\x02`, "43", "43"} {
		g.col = c
		g.SetCell(v)
	}
	set := g.Changes(db.ObjRef{Name: "t"})[1].Set
	if !reflect.DeepEqual(set, []db.KeyVal{{Col: "id", Val: "2"}, {Col: "b", Val: []byte{2}}, {Col: "n", Val: int64(43)}, {Col: "s", Val: "43"}}) {
		t.Errorf("%#v", set)
	}
}

func TestLoadedMoreRowsKeepTheirDocuments(t *testing.T) {
	g := &Grid{Editable: true}
	first := &db.Result{Rows: [][]any{{"1", nil}}, Docs: []string{`{"id":"1"}`}}
	g.SetData([]gridCol{{Name: "id", PK: true}, {Name: "a"}}, first.Rows)
	g.SetDocs(first.Docs)
	rv := &resultView{grid: g, raw: first}
	again := &db.Result{Rows: [][]any{{"1", nil}, {"2", nil}, {"3", nil}}, Docs: []string{`{"id":"1"}`, `{"id":"2","a":null}`, `{"id":"3"}`}}
	rv.append(again, true)
	if len(rv.raw.Docs) != 3 || g.Rows[1].Doc != again.Docs[1] || g.Rows[2].Doc != again.Docs[2] {
		t.Errorf("%q, grid %q %q", rv.raw.Docs, g.Rows[1].Doc, g.Rows[2].Doc)
	}
}
