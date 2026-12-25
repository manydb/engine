package web

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"math"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
)

// A page that is written row by row reads like the same page encoded in one piece.
func TestResultIsStreamedAsItWasEncoded(t *testing.T) {
	res := &db.Result{Columns: []db.ResultColumn{{Name: "a", Type: "int"}, {Name: `"cells":[`}}, HasRows: true, Message: "x", Docs: []string{`{"a":"<é>"}`, "\xff\u2028"}, Rows: [][]any{
		{int64(1), "a\"b\\ \n<&>\u2028"}, {nil, db.Null}, {[]byte{}, []byte{0, 0xff, 0x41}}, {1.5e30, math.Inf(1)}, {time.Unix(0, 5).UTC(), "\xff\xfe"}, {true, db.Expr("now()")}, {}, {"", strings.Repeat("y", 200_000)},
	}}
	meta := []db.Column{{Name: "a", PK: true}}
	for _, r := range []*db.Result{res, {Columns: res.Columns, Rows: [][]any{}}} {
		whole, streamed := toJSON(r, "postgres", meta), toJSON(&db.Result{Columns: r.Columns, HasRows: r.HasRows, Message: r.Message, Docs: r.Docs}, "postgres", meta)
		streamed.rows, streamed.NotText, streamed.IsText = r.Rows, notTextOf(r.Rows), isTextOf(r.Rows)
		var a, b any
		var got bytes.Buffer
		if err := encodeJSON(&got, streamed); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(got.Bytes(), &b); err != nil {
			t.Fatalf("%v: %.300s", err, got.String())
		}
		want, _ := json.Marshal(whole)
		json.Unmarshal(want, &a)
		if !reflect.DeepEqual(a, b) {
			t.Errorf("got  %.600s\nwant %.600s", got.String(), want)
		}
	}
}

func TestLargeDocumentsAreSentWhenAsked(t *testing.T) {
	e := newEnv(t, "")
	id := e.open()
	page := func(body map[string]any) map[string]any {
		body["ref"] = map[string]any{"name": "t1", "kind": "table"}
		return e.ok("POST", "/api/sessions/"+id+"/rows", body)
	}
	docs := func(m map[string]any) int { l, _ := m["docs"].([]any); return len(l) }
	for size, left := range map[int]bool{100: false, largeDocs: true} {
		e.fake.docs = strings.Repeat("d", size)
		if r := page(map[string]any{}); docs(r) != 3 || r["docsLeft"] != nil {
			t.Errorf("%d: a client that does not know docsLeft got %d documents, %v", size, docs(r), r["docsLeft"])
		}
		r := page(map[string]any{"leaveLargeDocs": true})
		if (docs(r) == 0) != left || (r["docsLeft"] == true) != left || len(r["cells"].([]any)) != 3 || r["columns"] == nil {
			t.Errorf("%d: %d documents, docsLeft %v", size, docs(r), r["docsLeft"])
		}
		if r := page(map[string]any{"onlyDocs": true}); docs(r) != 3 || len(r["cells"].([]any)) != 0 || r["resultId"] != nil {
			t.Errorf("%d: only the documents: %v", size, r["cells"])
		}
	}
	// compressed, for a browser on another machine (an answer under 1 KB is not, so not the small size, which the map may have had last)
	e.fake.docs = strings.Repeat("d", largeDocs)
	rec := httptest.NewRecorder()
	writeJSONGzip(rec, resultJSON{rows: [][]any{}, Docs: []string{e.fake.docs, e.fake.docs}})
	zr, err := gzip.NewReader(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	var out struct{ Docs []string }
	if err := json.NewDecoder(zr).Decode(&out); err != nil || len(out.Docs) != 2 || out.Docs[1] != e.fake.docs {
		t.Errorf("%v: %d documents", err, len(out.Docs))
	}
}
