package mongo

import (
	"context"
	"strings"
	"testing"
)

func TestIntegrationUnknownMethodIsNamed(t *testing.T) {
	s, ctx := open(t)
	for _, q := range []string{"db.c.bulkWrite([])", "db.version()", "db.getCollection('c').stats()"} {
		if _, err := s.Exec(ctx, q, 0); err == nil || !strings.Contains(err.Error(), "is not available here") {
			t.Errorf("%s: %v", q, err)
		}
	}
	name := tempColl(t, s, ctx)
	exec(t, s, ctx, "db."+name+".name.insertOne({_id: 1})", 0) // a function has a name of its own
	t.Cleanup(func() { _, _ = s.Exec(context.Background(), "db."+name+".name.drop()", 0) })
	if res := exec(t, s, ctx, "db."+name+".name.countDocuments()", 0); res.Rows[0][0] != int64(1) {
		t.Errorf("%v", res.Rows)
	}
}
