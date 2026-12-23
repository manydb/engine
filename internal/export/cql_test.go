package export

import (
	"context"
	"errors"
	"strings"
	"testing"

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
