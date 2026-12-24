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
	View     bool     // a materialized view: compared by its text, never planned
}

// TableSpecer is implemented by sessions whose tables have a TableSpec; nil = none.
type TableSpecer interface {
	TableSpec(ctx context.Context, ref ObjRef) (*TableSpec, error)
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
