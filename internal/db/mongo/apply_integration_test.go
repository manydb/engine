package mongo

import (
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

func TestIntegrationFailedCommitSaysWhatWasApplied(t *testing.T) {
	s, ctx := open(t)
	name := tempColl(t, s, ctx)
	c := collRef(name)
	err := s.Apply(ctx, []db.Statement{{Text: c + `.insertOne({_id: 1})`}, {Text: c + `.insertOne({_id: 1})`}, {Text: c + `.insertOne({_id: 2})`}})
	if err == nil || !strings.Contains(err.Error(), "statement 2 of 3") || !strings.Contains(err.Error(), "1 applied before it") {
		t.Errorf("error %v", err)
	}
	if r := exec(t, s, ctx, c+`.find()`, 0); len(r.Rows) != 1 {
		t.Errorf("%d documents", len(r.Rows))
	}
}

// A new document that is saved must not be sent again with the ones that failed.
func TestIntegrationFailedCommitNamesTheSavedChanges(t *testing.T) {
	s, ctx := open(t)
	name := tempColl(t, s, ctx)
	exec(t, s, ctx, collRef(name)+`.insertMany([{_id: 1}, {_id: 2}])`, 0)
	ref := db.ObjRef{Name: name, Kind: db.KindTable}
	ins := func(kv ...db.KeyVal) db.Change { return db.Change{Kind: db.Insert, ObjRef: ref, Set: kv} }
	st, err := s.Plan([]db.Change{{Kind: db.Delete, ObjRef: ref, Key: []db.KeyVal{{Col: "_id", Val: int64(2)}}}, ins(db.KeyVal{Col: "name", Val: "NEW"}), ins(db.KeyVal{Col: "_id", Val: "1"}), ins(db.KeyVal{Col: "name", Val: "LAST"})})
	if err != nil {
		t.Fatal(err)
	}
	if saved := db.SavedChanges(st, s.Apply(ctx, st)); !slices.Equal(saved, []bool{true, true, false, false}) {
		t.Errorf("saved %v", saved)
	}
}
