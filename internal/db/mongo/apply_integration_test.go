package mongo

import (
	"slices"
	"strings"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"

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

// TestIntegrationNewDocumentsGoTogether: a commit does not send a command for every new document (#604), and a refused one
// means the same as before.
func TestIntegrationNewDocumentsGoTogether(t *testing.T) {
	s, ctx := open(t)
	name := tempColl(t, s, ctx)
	plan := func(from, n, twice int) []db.Statement {
		t.Helper()
		var changes []db.Change
		for i := range n {
			id := int64(from + i)
			if i == twice {
				id--
			}
			changes = append(changes, db.Change{Kind: db.Insert, ObjRef: db.ObjRef{Name: name}, Set: []db.KeyVal{{Col: "_id", Val: id}, {Col: "s", Val: "x"}}})
		}
		st, err := s.Plan(changes)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	inserts := func() int64 {
		t.Helper()
		var out struct {
			Metrics struct {
				Commands struct{ Insert struct{ Total int64 } }
			}
		}
		if err := s.client.Database("admin").RunCommand(ctx, bson.D{{Key: "serverStatus", Value: 1}}).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out.Metrics.Commands.Insert.Total
	}
	before := inserts()
	if err := s.Apply(ctx, plan(0, 2500, -1)); err != nil {
		t.Fatal(err)
	}
	if n := inserts() - before; n > 500 { // others use the server too
		t.Errorf("%d insert commands for 2500 documents", n)
	}
	st := plan(10000, 1500, 1200) // in the second insertMany
	err := s.Apply(ctx, st)
	if err == nil || !strings.Contains(err.Error(), "statement 1201 of 1500") || !strings.Contains(err.Error(), "1200 applied before it") || !strings.Contains(err.Error(), "E11000") {
		t.Errorf("error %v", err)
	}
	saved := db.SavedChanges(st, err)
	if len(saved) != 1500 || !saved[1199] || saved[1200] || saved[1201] {
		t.Errorf("saved: %d entries", len(saved))
	}
	if r := exec(t, s, ctx, collRef(name)+`.find()`, 0); len(r.Rows) != 3700 {
		t.Errorf("%d documents", len(r.Rows))
	}
}
