package tools

import (
	"testing"

	"manydb/internal/db"
)

func TestConfirmGoesByTheKindOfTheChanges(t *testing.T) {
	ins, upd, del := db.Change{Kind: db.Insert}, db.Change{Kind: db.Update, Set: []db.KeyVal{{Col: "v", Val: "please DELETE me"}}}, db.Change{Kind: db.Delete}
	for _, c := range []struct {
		changes []db.Change
		n       int
		undo    bool
		want    string
	}{
		{nil, 1, false, ""},
		{[]db.Change{ins, upd}, 100, false, ""},
		{[]db.Change{ins}, 101, false, "A large batch: check the preview before applying."},
		{[]db.Change{ins, del}, 2, false, "This deletes 1 row. This cannot be undone."},
		{[]db.Change{del, del}, 300, false, "This deletes 2 rows. This cannot be undone."},
		{[]db.Change{del}, 1, true, "This deletes 1 row."},
	} {
		if got := Confirm(c.changes, c.n, c.undo); got != c.want {
			t.Errorf("%d changes, %d statements: %q, want %q", len(c.changes), c.n, got, c.want)
		}
	}
	if n := TablesDropped([]db.Statement{{Text: `DROP TABLE "a"`}, {Text: `DROP TYPE "b"`}}); n != 1 {
		t.Errorf("a type is no table: %d", n)
	}
	if got := ConfirmDrops(1, 3); got != "This drops 1 table. This cannot be undone." || ConfirmDrops(0, 3) != "" {
		t.Errorf("drops: %q", got)
	}
}
