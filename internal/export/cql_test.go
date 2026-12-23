package export

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
)

// cqlTable refuses a sort, as Cassandra does outside one partition.
type cqlTable struct{ db.Session }

func (cqlTable) Caps() db.Capabilities { return db.Capabilities{Dialect: "cql"} }
func (cqlTable) Columns(context.Context, db.ObjRef) ([]db.Column, error) {
	return []db.Column{{Name: "p", Type: "int", PK: true}, {Name: "v", Type: "text"}}, nil
}
func (cqlTable) Rows(_ context.Context, q db.RowQuery) (*db.Result, error) {
	if len(q.Sort) > 0 {
		return nil, errors.New("ORDER BY is only supported when the partition key is restricted by an EQ or an IN.")
	}
	return &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "p"}, {Name: "v"}}, Rows: [][]any{{int64(1), "a"}}}, nil
}

func TestCassandraTableExportsWithoutASort(t *testing.T) {
	var b strings.Builder
	if err := Table(context.Background(), cqlTable{}, db.ObjRef{Name: "t"}, db.FilterSet{}, Options{Format: "csv", Dialect: "cql"}, &b, nil); err != nil || b.String() != "p,v\n1,a\n" {
		t.Errorf("%v %q", err, b.String())
	}
}

// CQL converts no string to a number or a uuid, and reads a collection's JSON only through fromJson().
func TestCassandraInsertsAreCQL(t *testing.T) {
	cols := []struct {
		typ, want string
		v         any
	}{
		{"decimal", "1.10", "1.10"}, {"varint", "12345678901234567890", "12345678901234567890"}, {"uuid", "00112233-4455-6677-8899-aabbccddeeff", "00112233-4455-6677-8899-aabbccddeeff"},
		{"duration", "-1mo2d", "-1mo2d"}, {"double", "NaN", math.NaN()}, {"float", "Infinity", math.Inf(1)}, {"double", "-Infinity", math.Inf(-1)}, {"text", "'[1]'", "[1]"}, {"inet", "'::1'", "::1"},
		{"list<text>", `fromJson('["it''s"]')`, `["it's"]`}, {"addr", `fromJson('{"zip":1}')`, `{"zip":1}`}, {"decimal", "'•••; DROP'", "•••; DROP"}, {"list<text>", "'•••'", "•••"},
		{"timestamp", "'2024-01-02 03:04:05.500+0000'", time.Date(2024, 1, 2, 3, 4, 5, 5e8, time.UTC)}, {"blob", "0x00ff", []byte{0, 255}},
	}
	r := &db.Result{HasRows: true, Rows: [][]any{nil}}
	var want []string
	for _, c := range cols {
		r.Columns = append(r.Columns, db.ResultColumn{Name: "c", Type: c.typ})
		r.Rows[0] = append(r.Rows[0], c.v)
		want = append(want, c.want)
	}
	var b strings.Builder
	if err := Write(&b, r, Options{Format: "sql", Dialect: "cql", Table: "t"}); err != nil {
		t.Fatal(err)
	}
	if _, got, _ := strings.Cut(b.String(), "VALUES ("); got != strings.Join(want, ", ")+");\n" {
		t.Errorf("got  %s\nwant %s", got, strings.Join(want, ", "))
	}
}
