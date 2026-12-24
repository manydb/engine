package tools

import (
	"testing"

	"manydb/internal/db"
)

// While the rows of a DuckDB table move to a new one, the old one has another name: a run that stopped there may have left the only rows in it.
func TestDuckDBRowsSetAsideAreNotDropped(t *testing.T) {
	aside, tab, other := db.TableDef{Schema: "main", Name: "manydb_old_t"}, db.TableDef{Schema: "main", Name: "t"}, db.TableDef{Schema: "main", Name: "manydb_old_x"}
	for _, x := range []struct {
		from, to   []db.TableDef
		froms, tos int
		says       bool
	}{
		{[]db.TableDef{aside, tab}, []db.TableDef{tab}, 1, 1, true},
		{[]db.TableDef{aside}, []db.TableDef{tab}, 0, 0, true},
		{[]db.TableDef{other, tab}, []db.TableDef{tab}, 2, 1, false},
	} {
		f, to, why := copies(x.from, x.to, "duckdb")
		if len(f) != x.froms || len(to) != x.tos || (why["manydb_old_t"] != "") != x.says {
			t.Errorf("%v %v %v", f, to, why)
		}
	}
}
