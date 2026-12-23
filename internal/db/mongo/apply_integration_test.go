package mongo

import (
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
