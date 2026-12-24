package db

import (
	"context"
	"reflect"
	"testing"
	"time"
)

func TestPageKeySelect(t *testing.T) {
	sqlite, _ := DialectFor("sqlite")
	up, down := []Sort{{Column: "a"}, {Column: "b"}}, []Sort{{Column: "a", Desc: true}, {Column: "b", Desc: true}}
	mixed := []Sort{{Column: "a"}, {Column: "b", Desc: true}}
	either := FilterSet{Or: true, Filters: []Filter{{Column: "g", Op: "=", Value: "1", Enabled: true}, {Column: "g", Op: "=", Value: "2", Enabled: true}}}
	for _, c := range []struct {
		d    Dialect
		at   PageKey
		fs   FilterSet
		want string
		args []any
	}{
		{PG, PageKey{Order: up[:1], Key: []any{int64(5)}}, FilterSet{}, `SELECT * FROM "t" WHERE "a" > $1 ORDER BY "a" LIMIT 10`, []any{int64(5)}},
		{PG, PageKey{Order: up[:1], Key: []any{int64(5)}, Back: true}, either, `SELECT * FROM "t" WHERE ("g" = $1 OR "g" = $2) AND "a" < $3 ORDER BY "a" DESC LIMIT 10`, []any{"1", "2", int64(5)}},
		{PG, PageKey{Order: down, Key: []any{int64(5), "x"}}, FilterSet{}, `SELECT * FROM "t" WHERE ("a", "b") < ($1, $2) ORDER BY "a" DESC, "b" DESC LIMIT 10`, []any{int64(5), "x"}},
		{sqlite, PageKey{Order: mixed, Key: []any{int64(5), "x"}}, FilterSet{}, `SELECT * FROM "t" WHERE ("a" > ? OR "a" = ? AND ("b" < ?)) ORDER BY "a", "b" DESC LIMIT 10`, []any{int64(5), int64(5), "x"}},
		{MySQL, PageKey{Order: up, Key: []any{int64(5), "x"}, Back: true}, FilterSet{}, "SELECT * FROM `t` WHERE (`a` < ? OR `a` = ? AND (`b` < ?)) ORDER BY `a` DESC, `b` DESC LIMIT 10", []any{int64(5), int64(5), "x"}},
	} {
		got, args, err := BuildSelect(c.d, RowQuery{ObjRef: ObjRef{Name: "t"}, Filters: c.fs, Limit: 10, Offset: 70, Key: []string{"a", "b"}, At: &c.at}, nil)
		if err != nil || got != c.want || !reflect.DeepEqual(args, c.args) {
			t.Errorf("%v\n got %s %v\nwant %s %v", err, got, args, c.want, c.args)
		}
	}
}

func TestPageKeyText(t *testing.T) {
	k := &PageKey{Order: []Sort{{Column: "a", Desc: true}}, Back: true, Key: []any{int64(-9007199254740993), uint64(18446744073709551615), "a\xff\x00'", []byte{0, 255}, time.Date(2024, 2, 3, 4, 5, 6, 789, time.UTC), Day(time.Date(2024, 2, 3, 0, 0, 0, 0, time.UTC))}}
	for range k.Key[1:] {
		k.Order = append(k.Order, Sort{Column: "b"})
	}
	if got := ParsePageKey(k.Text()); !reflect.DeepEqual(got, k) {
		t.Errorf("got %#v\nwant %#v", got, k)
	}
	for _, bad := range []string{"", "x", "{}", `{"O":[{"Column":"a"}],"K":[]}`, `{"O":[{"Column":"a"}],"K":[{"T":"i","V":"eA=="}]}`, `{"O":[{"Column":"a"}],"K":[{"T":"?","V":"eA=="}]}`} {
		if ParsePageKey(bad) != nil {
			t.Errorf("%q was read as a key", bad)
		}
	}
	if (*PageKey)(nil).Text() != "" {
		t.Error("no key has a text")
	}
}

func TestBesideNeedsTheWholeKey(t *testing.T) {
	sort := []Sort{{Column: "id"}}
	for _, v := range []any{nil, Masked, 1.5, true} {
		if k := (&Result{Order: sort, Columns: []ResultColumn{{Name: "id"}}, Rows: [][]any{{v}}}).Beside(false); k != nil {
			t.Errorf("%v: %v", v, k)
		}
	}
	for doc, want := range map[string]bool{`{"_id":{"$oid":"5f"}}`: true, `{"_id":{"ssn":"` + Masked + `"}}`: false, `{}`: false} {
		r := &Result{Order: []Sort{{Column: "_id"}}, Rows: [][]any{{"5f"}}, Docs: []string{doc}}
		if got := r.Beside(true) != nil; got != want {
			t.Errorf("%s: %v", doc, got)
		}
	}
}

// refusing is a server that takes no condition on the key.
type refusing struct {
	Session
	asked []RowQuery
}

func (s *refusing) Rows(_ context.Context, q RowQuery) (*Result, error) {
	if s.asked = append(s.asked, q); q.At != nil {
		return nil, context.DeadlineExceeded
	}
	return &Result{Rows: [][]any{{int64(1)}}}, nil
}

func TestReadPageGoesBackToOffset(t *testing.T) {
	s := &refusing{}
	res, err := ReadPage(context.Background(), s, RowQuery{Limit: 10, Offset: 30, At: &PageKey{Order: []Sort{{Column: "id"}}, Key: []any{int64(1)}}})
	if err != nil || res.Walked != nil || len(s.asked) != 2 || s.asked[1].Offset != 30 || s.asked[1].Limit != 10 {
		t.Fatalf("%v %+v %+v", err, res, s.asked)
	}
}
