package redis

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	goredis "github.com/redis/go-redis/v9"

	"manydb/internal/db"
)

// #985: an export of a key with more elements than are loaded at once has all of them, as many as the server counts.
func TestStreamRowsReadsTheWholeKey(t *testing.T) {
	s, ctx := open(t), context.Background()
	old := maxLoad
	maxLoad = 100
	t.Cleanup(func() { maxLoad = old })
	const n = 3500
	name := func(i int) string { return fmt.Sprintf("e%05d", i) }
	add := map[string]func(p goredis.Pipeliner, key string, i int){
		"list": func(p goredis.Pipeliner, key string, i int) { p.RPush(ctx, key, name(i)) },
		"set":  func(p goredis.Pipeliner, key string, i int) { p.SAdd(ctx, key, name(i)) },
		"zset": func(p goredis.Pipeliner, key string, i int) {
			p.ZAdd(ctx, key, goredis.Z{Score: float64(i) / 4, Member: name(i)})
		},
		"hash": func(p goredis.Pipeliner, key string, i int) { p.HSet(ctx, key, name(i), i) },
		"stream": func(p goredis.Pipeliner, key string, i int) {
			p.XAdd(ctx, &goredis.XAddArgs{Stream: key, Values: []string{"n", name(i)}})
		},
	}
	fill := func(typ string, n int) string {
		key, p := tmpKey(t, s, typ), s.c().Pipeline()
		for i := range n {
			add[typ](p, key, i)
		}
		if _, err := p.Exec(ctx); err != nil {
			t.Fatal(err)
		}
		return key
	}
	read := func(q db.RowQuery, during func(batch int)) (rows [][]any, cols []db.ResultColumn, err error) {
		batch := 0
		err = s.StreamRows(ctx, q, func(r *db.Result) error {
			if len(r.Rows) > db.StreamBatch || len(r.Docs) != len(r.Rows) {
				t.Errorf("%d rows, %d docs in one batch", len(r.Rows), len(r.Docs))
			}
			rows, cols = append(rows, r.Rows...), r.Columns
			if batch++; during != nil {
				during(batch)
			}
			return nil
		})
		return rows, cols, err
	}
	for typ := range add {
		t.Run(typ, func(t *testing.T) {
			key := fill(typ, n)
			rows, _, err := read(db.RowQuery{ObjRef: ref(key)}, nil)
			count, cerr := s.Count(ctx, db.RowQuery{ObjRef: ref(key)}, true)
			if err != nil || cerr != nil || count.N != n || len(rows) != n {
				t.Fatalf("%d rows, the server counts %d: %v %v", len(rows), count.N, err, cerr)
			}
			names := map[string]bool{}
			for i, r := range rows {
				switch typ {
				case "list":
					if r[0] != int64(i) || r[1] != name(i) {
						t.Fatalf("element %d: %v", i, r)
					}
					names[r[1].(string)] = true
				case "stream":
					if r[1] != fmt.Sprintf(`{"n":"%s"}`, name(i)) {
						t.Fatalf("entry %d: %v", i, r)
					}
					names[r[0].(string)] = true
				case "zset":
					if r[0] != name(int(r[1].(float64)*4)) {
						t.Fatalf("score: %v", r)
					}
					names[r[0].(string)] = true
				default:
					names[r[0].(string)] = true
				}
			}
			if len(names) != n {
				t.Fatalf("%d different ones", len(names))
			}
			col := map[string]string{"list": "value", "stream": "fields", "set": "member", "zset": "member", "hash": "field"}[typ]
			f := db.FilterSet{Filters: []db.Filter{{Column: col, Op: "Contains", Value: "e034", Enabled: true}}}
			rows, cols, err := read(db.RowQuery{ObjRef: ref(key), Filters: f, Columns: []string{col}}, nil)
			if err != nil || len(rows) != 100 || len(cols) != 1 || cols[0].Name != col {
				t.Errorf("filtered: %d rows, %v, %v", len(rows), cols, err)
			}
			f.Filters[0].Value = "nothing"
			if rows, cols, err = read(db.RowQuery{ObjRef: ref(key), Filters: f}, nil); err != nil || len(rows) != 0 || len(cols) == 0 {
				t.Errorf("no row: %d rows, %v, %v", len(rows), cols, err)
			}
			if _, _, err = read(db.RowQuery{ObjRef: ref(key)}, func(int) { s.c().Del(ctx, key) }); err == nil {
				t.Error("a key deleted in the middle is not an export that is done")
			}
		})
	}
	t.Run("small keys are sorted", func(t *testing.T) {
		for _, typ := range []string{"set", "zset", "hash"} {
			first := map[string]string{"set": "member", "zset": "member", "hash": "field"}[typ]
			rows, _, err := read(db.RowQuery{ObjRef: ref(fill(typ, 100)), Sort: []db.Sort{{Column: first}}}, nil)
			if err != nil || len(rows) != 100 || !slices.IsSortedFunc(rows, func(a, b []any) int { return strings.Compare(a[0].(string), b[0].(string)) }) {
				t.Errorf("%s: %d rows, %v", typ, len(rows), err)
			}
		}
	})
	t.Run("a list that others change", func(t *testing.T) {
		key := fill("list", n)
		if _, _, err := read(db.RowQuery{ObjRef: ref(key)}, func(int) { s.c().LPop(ctx, key) }); err != errMoved {
			t.Errorf("a pop at the head: %v", err)
		}
		key = fill("list", n)
		rows, _, err := read(db.RowQuery{ObjRef: ref(key)}, func(batch int) {
			if batch == 1 {
				s.c().RPush(ctx, key, "new")
			}
		})
		if err != nil || len(rows) != n+1 {
			t.Errorf("a push at the end: %d rows, %v", len(rows), err)
		}
	})
}
