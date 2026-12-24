package db

import (
	"context"
	"strings"
)

// TableSpec is a table as its server writes it (ClickHouse, where the engine and its clauses are half of the table). It is read for
// a schema diff only, and PlanTable then plans from it.
type TableSpec struct {
	Database string   // that it was read in: the text names it
	Create   string   // the CREATE statement as a person reads it
	Line     string   // the same on one line, to compare
	Word     string   // what DROP calls it, when that is not TABLE
	Needs    []string // tables of the same database that have to be there first
}

// TableSpecer is implemented by sessions whose tables have a TableSpec; nil = none.
type TableSpecer interface {
	TableSpec(ctx context.Context, ref ObjRef) (*TableSpec, error)
}

// TableSettings are the properties of a table that are none of its columns, keys and indexes, read for a schema diff only; PlanTable
// compares them when the new side is Exact. Engine: two of another Engine are compared in COMMENT and SEQUENCE alone, as they have
// different ones. Is: by the planner's own word, which is also the LeftPart of one that has no statement; what a new table has
// without a word is not there. "SEQUENCE id" are the options of the sequence that belongs to column id.
type TableSettings struct {
	Engine string
	Is     map[string]string
}

// TableSettler is implemented by sessions whose tables have TableSettings; nil = not read.
type TableSettler interface {
	TableSettings(ctx context.Context, ref ObjRef) (*TableSettings, error)
}

// LeftOut is the error of PlanTable for an Exact new side when some parts of the change have no statement. A schema diff names them,
// puts them into TableDef.Keep of both sides, and plans the rest.
type LeftOut []LeftPart

type LeftPart struct{ Part, Why string } // Part is the planner's own word for it

func (e LeftOut) Error() string {
	why := make([]string, len(e))
	for i, p := range e {
		why[i] = p.Why
	}
	return strings.Join(why, "; ")
}
