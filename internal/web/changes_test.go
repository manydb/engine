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

// SQLite stores what it is given whatever the column says, and the text of a cell does not show it.
func TestACopiedRowKeepsTheStoredValues(t *testing.T) {
	c := &cached{ref: db.ObjRef{Name: "t"}, res: &db.Result{Columns: []db.ResultColumn{{Name: "id"}, {Name: "v"}, {Name: "t", Type: "TEXT"}},
		Rows: [][]any{{int64(1), []byte{1, 0xff}, []byte{2, 0xff}}, {int64(5), int64(42), 1.5}, {int64(6), "42", nil}}}}
	plan := func(body string) []db.KeyVal {
		t.Helper()
		var req editReq
		if err := json.Unmarshal([]byte(body), &req); err != nil {
			t.Fatal(err)
		}
		ch, err := buildChanges(c, req)
		if err != nil {
			t.Fatal(err)
		}
		return ch[0].Set
	}
	for _, x := range []struct {
		body string
		v, t any
	}{
		{`{"inserts":[{"v":"\\x01ff","t":"\\x02ff"}],"from":[0]}`, []byte{1, 0xff}, []byte{2, 0xff}},
		{`{"inserts":[{"v":"42","t":"1.5"}],"from":[1]}`, int64(42), 1.5},
		{`{"inserts":[{"v":"43","t":"\\x02"}],"from":[1]}`, int64(43), `\x02`}, // edited after it was copied
		{`{"inserts":[{"v":"\\x02","t":"\\x03"}],"from":[0]}`, []byte{2}, []byte{3}},
		{`{"inserts":[{"v":"42","t":"NULL"}],"from":[2]}`, "42", "NULL"}, // a text that looks like a number, and a typed NULL
		{`{"inserts":[{"v":"42","t":{"$":"null"}}],"from":[1]}`, int64(42), db.Null},
		{`{"inserts":[{"v":"42","t":"1.5"}],"from":[-1]}`, "42", "1.5"},
		{`{"inserts":[{"v":"42","t":"1.5"}]}`, "42", "1.5"}, // a browser that does not say it
	} {
		if s := plan(x.body); !reflect.DeepEqual(s[0].Val, x.v) || !reflect.DeepEqual(s[1].Val, x.t) {
			t.Errorf("%s: %#v", x.body, s)
		}
	}
	for _, bad := range []editReq{{Inserts: []map[string]Val{{"v": {"1"}}}, From: []int{3}}, {Inserts: []map[string]Val{{"v": {"1"}}}, From: []int{0, 1}}} {
		if _, err := buildChanges(c, bad); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}
