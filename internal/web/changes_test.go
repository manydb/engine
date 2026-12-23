package web

import (
	"encoding/json"
	"reflect"
	"testing"

	"manydb/internal/db"
)

func TestExprNeedsMacroOrAdvanced(t *testing.T) {
	var v Val
	if err := v.UnmarshalJSON([]byte(`{"$expr":"(select pg_sleep(300))"}`)); err == nil {
		t.Fatal("arbitrary expression accepted")
	}
	if err := v.UnmarshalJSON([]byte(`{"$expr":"(select 1)","$advanced":"true"}`)); err != nil {
		t.Fatal(err)
	}
	if err := v.UnmarshalJSON([]byte(`{"$expr":"now()"}`)); err != nil {
		t.Fatal(err)
	}
}

func TestCheckExpr(t *testing.T) {
	for _, ok := range []string{"NOW()", "now() + interval '1 day'", "nextval('public.seq'::regclass)", "'it''s;fine'", `"a;b"`, "gen_random_uuid()"} {
		if err := checkExpr(ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "1); DROP TABLE t; --", "1; select 2", "a -- b", "a /* b */", "(1", "'open", "$$x$$"} {
		if checkExpr(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestEditedBinaryCellIsSentAsBytes(t *testing.T) {
	c := &cached{ref: db.ObjRef{Name: "t"}, res: &db.Result{Columns: []db.ResultColumn{{Name: "id"}, {Name: "data"}, {Name: "note"}}, Rows: [][]any{{int64(1), nil, "a"}}},
		cols: []db.Column{{Name: "id", PK: true}, {Name: "data", Type: "varbinary(8)"}, {Name: "note", Type: "text"}}}
	var req editReq
	if err := json.Unmarshal([]byte(`{"updates":[{"row":0,"set":{"data":"\\x00ff","note":"\\x00ff"}}],"inserts":[{"data":"\\x00ff","note":"\\x00ff"}]}`), &req); err != nil {
		t.Fatal(err)
	}
	ch, err := buildChanges(c, req)
	if err != nil {
		t.Fatal(err)
	}
	var half editReq
	if err := json.Unmarshal([]byte(`{"updates":[{"row":0,"set":{"data":"\\x00f"}}]}`), &half); err != nil {
		t.Fatal(err)
	}
	if _, err := buildChanges(c, half); err == nil {
		t.Error("half a byte was accepted")
	}
	for _, x := range ch {
		if !reflect.DeepEqual(x.Set[0].Val, []byte{0, 0xff}) || x.Set[1].Val != `\x00ff` {
			t.Errorf("sent %#v", x.Set)
		}
	}
}

func TestInsertsBringTheDocumentTheyCopy(t *testing.T) {
	c := &cached{ref: db.ObjRef{Name: "t"}, res: &db.Result{Columns: []db.ResultColumn{{Name: "a"}}}}
	req := editReq{Inserts: []map[string]Val{{"a": {"5"}}, {"a": {"6"}}}, Like: []string{`{"a":5}`, ""}}
	got, err := buildChanges(c, req)
	if err != nil || len(got) != 2 || got[0].Like != `{"a":5}` || got[1].Like != "" {
		t.Errorf("%+v %v", got, err)
	}
	req.Like = req.Like[:1]
	if _, err := buildChanges(c, req); err == nil {
		t.Error("a document too few was accepted")
	}
}
