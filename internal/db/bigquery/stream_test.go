package bigquery

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"manydb/internal/db"
)

func nestedTable(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
	w.Write([]byte(`{"type":"TABLE","schema":{"fields":[{"name":"id","type":"INTEGER"},{"name":"a","type":"INTEGER","mode":"REPEATED"},{"name":"j","type":"JSON"},{"name":"s","type":"RECORD","fields":[{"name":"x","type":"STRING"}]}]}}`))
}

// #410: a whole table is read with one query and without ORDER BY, which takes no ARRAY, STRUCT or JSON column.
func TestStreamRows(t *testing.T) {
	f, srv := newFake(t)
	s := f.open(t, srv, nil)
	f.h["GET /datasets/main/tables/t"] = nestedTable
	const schema = `"schema":{"fields":[{"name":"id","type":"INTEGER"},{"name":"a","type":"FLOAT","mode":"REPEATED"},{"name":"s","type":"RECORD","fields":[{"name":"x","type":"JSON"}]}]}`
	rows := func(from, n int) string {
		var out []string
		for i := from; i < from+n; i++ {
			out = append(out, fmt.Sprintf(`{"f":[{"v":"%d"},{"v":[{"v":"NaN"}]},{"v":{"f":[{"v":"{\"q\":1}"}]}}]}`, i))
		}
		return strings.Join(out, ",")
	}
	queries, empty := 0, false
	f.h["POST /queries"] = func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		queries++
		if q := body["query"].(string); strings.Contains(q, "ORDER BY") || body["maxResults"] != nil {
			t.Errorf("request %v", body)
		}
		if empty {
			w.Write([]byte(`{"jobComplete":true,"jobReference":{"jobId":"j1"},` + schema + `}`))
			return
		}
		w.Write([]byte(`{"jobComplete":true,"jobReference":{"jobId":"j1"},` + schema + `,"rows":[` + rows(0, 1500) + `],"pageToken":"next"}`))
	}
	f.h["GET /queries/j1"] = func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.Write([]byte(`{"jobComplete":true,"rows":[` + rows(1500, 10) + `]}`))
	}
	var sizes []int
	next := int64(0)
	read := func(ctx context.Context, each func(*db.Result) error) error {
		return db.StreamRows(ctx, s, db.RowQuery{ObjRef: db.ObjRef{Name: "t"}}, each)
	}
	err := read(ctx, func(r *db.Result) error {
		sizes = append(sizes, len(r.Rows))
		for _, row := range r.Rows {
			if row[0] != next || row[1] != `["NaN"]` || row[2] != `{"x":{"q":1}}` || len(r.Columns) != 3 {
				t.Fatalf("row %d: %#v", next, row)
			}
			next++
		}
		return nil
	})
	if err != nil || fmt.Sprint(sizes) != "[1000 500 10]" || queries != 1 {
		t.Errorf("batches %v, %d queries, %v", sizes, queries, err)
	}
	stop := errors.New("full")
	if err := read(ctx, func(*db.Result) error { return stop }); err != stop {
		t.Errorf("the reader's error: %v", err)
	}
	cctx, cancel := context.WithCancel(ctx)
	if err := read(cctx, func(*db.Result) error { cancel(); return nil }); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
	empty, sizes = true, nil
	if err := read(ctx, func(r *db.Result) error { sizes = append(sizes, len(r.Columns), len(r.Rows)); return nil }); err != nil || fmt.Sprint(sizes) != "[3 0]" {
		t.Errorf("an empty table: %v %v", sizes, err)
	}
}

func TestNestedInsertAndSearch(t *testing.T) {
	f, srv := newFake(t)
	s := f.open(t, srv, nil)
	f.h["GET /datasets/main/tables/t"] = nestedTable
	insert := func(set ...db.KeyVal) (string, error) {
		st, err := s.Plan([]db.Change{{Kind: db.Insert, ObjRef: db.ObjRef{Name: "t"}, Set: set}})
		if err != nil {
			return "", err
		}
		return st[0].Text, nil
	}
	got, err := insert(db.KeyVal{Col: "id", Val: "1"}, db.KeyVal{Col: "a", Val: "[1,2]"}, db.KeyVal{Col: "j", Val: `{"q":1}`}, db.KeyVal{Col: "s", Val: db.Null})
	if want := "INSERT INTO `main`.`t` (`id`, `a`, `j`, `s`) VALUES (?, ARRAY<INT64>[1, 2], JSON '{\"q\":1}', NULL)"; err != nil || got != want {
		t.Errorf("got %s %v\nwant %s", got, err, want)
	}
	if _, err := insert(db.KeyVal{Col: "a", Val: "1); DROP TABLE t"}); err == nil || !strings.Contains(err.Error(), "column a") {
		t.Errorf("text that is no JSON: %v", err)
	}
	f.h["POST /queries"] = func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		if q := body["query"].(string); !strings.Contains(q, "`id`") || strings.Contains(q, "`j`") || strings.Contains(q, "`a`") {
			t.Errorf("Any column searches %s", q)
		}
		w.Write([]byte(`{"jobComplete":true,"schema":{"fields":[{"name":"id","type":"INTEGER"}]}}`))
	}
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "t"}, Limit: 5, Filters: db.FilterSet{Filters: []db.Filter{{Column: db.AnyColumn, Op: "Contains", Value: "x", Enabled: true}}}}); err != nil {
		t.Error(err)
	}
}
