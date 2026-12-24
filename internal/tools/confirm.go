package tools

import (
	"fmt"
	"slices"
	"strings"

	"manydb/internal/db"
)

// askAbove is the statement count above which sending a plan is asked about even when it deletes nothing.
const askAbove = 100

// Confirm is the warning in front of "Type N to confirm" for a plan of n statements that the program worked out (a data diff,
// an undo, fake data, a bulk update), "" when it is sent without that question. Both UIs ask by it. It goes by the kind of the
// changes and not by the statements: a delete is deleteOne on MongoDB and HDEL on Redis, and a copied text may hold the word.
// undo: the plan takes back a commit, and is kept in the history like one.
func Confirm(changes []db.Change, n int, undo bool) string {
	rows := 0
	for _, c := range changes {
		if c.Kind == db.Delete {
			rows++
		}
	}
	return ask(rows, "deletes", "row", n, undo)
}

// ConfirmDrops is Confirm for a schema diff of n statements that drops tables.
func ConfirmDrops(tables, n int) string { return ask(tables, "drops", "table", n, false) }

// TablesDropped counts the tables among the drops of a schema diff, which can hold types too.
func TablesDropped(drops []db.Statement) int {
	return len(filter(drops, func(s db.Statement) bool { return strings.HasPrefix(s.Text, "DROP TABLE ") }))
}

func ask(lost int, verb, noun string, n int, undo bool) string {
	switch {
	case lost == 0 && n <= askAbove:
		return ""
	case lost == 0:
		return "A large batch: check the preview before applying."
	case lost != 1:
		noun += "s"
	}
	warn := fmt.Sprintf("This %s %d %s.", verb, lost, noun)
	if !undo {
		warn += " This cannot be undone."
	}
	return warn
}

// Did says what a plan of changes did, "2 inserted, 1 deleted". Both UIs show it once the plan is applied.
func Did(changes []db.Change) string {
	n := map[db.ChangeKind]int{}
	for _, c := range changes {
		n[c.Kind]++
	}
	var out []string
	for _, k := range []struct {
		kind db.ChangeKind
		verb string
	}{{db.Insert, "inserted"}, {db.Update, "updated"}, {db.Delete, "deleted"}} {
		if n[k.kind] > 0 {
			out = append(out, fmt.Sprintf("%d %s", n[k.kind], k.verb))
		}
	}
	return strings.Join(out, ", ")
}

// Inserted is Did for the n rows of fake data.
func Inserted(n int, table string) string {
	if n == 1 {
		return "inserted 1 row into " + table
	}
	return fmt.Sprintf("inserted %d rows into %s", n, table)
}

// Tables are the tables that changes write to.
func Tables(changes []db.Change) []db.ObjRef {
	var out []db.ObjRef
	for _, c := range changes {
		if !slices.Contains(out, c.ObjRef) {
			out = append(out, c.ObjRef)
		}
	}
	return out
}
