package mongo

import (
	"context"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"

	"manydb/internal/db"
)

// loadedValues is the part of a filter that finds the document only while the fields that c compares (db.Change.Seen) still hold what the
// grid loaded, with the stored values of orig, the document as it is now: their cells do not tell their types. When one of them
// already shows something else, stale says so. unseen are the fields that are not compared.
func loadedValues(c db.Change, orig bson.D) (seen bson.D, unseen []string, stale *db.StaleError) {
	unseen = c.Unseen
	var changed []string
	for _, s := range c.Seen {
		if orig == nil || literalName(s.Col) { // a filter reads "a.b" as a path
			unseen = append(unseen, s.Col)
			continue
		}
		v, has := field(orig, s.Col)
		switch {
		case !has && db.IsNull(s.Val):
			seen = append(seen, bson.E{Key: s.Col, Value: bson.D{{Key: "$exists", Value: false}}})
		case !has || !db.SameShown(cell(v), s.Val):
			changed = append(changed, s.Col)
		case v == nil: // {a: null} finds the documents without the field too
			seen = append(seen, bson.E{Key: s.Col, Value: bson.D{{Key: "$type", Value: "null"}}})
		default:
			switch v.(type) {
			case bson.D, bson.Regex: // {a: /x/} looks for matching text
				v = bson.D{{Key: "$eq", Value: v}}
			}
			seen = append(seen, bson.E{Key: s.Col, Value: v})
		}
	}
	if len(changed) > 0 {
		return nil, nil, &db.StaleError{Ref: c.ObjRef, Key: c.Key, Columns: changed}
	}
	return seen, unseen, nil
}

// missed is the error of a planned change that found no document: it is gone, or one of the fields that were compared has changed.
func (s *session) missed(ctx context.Context, coll string, call planned) error {
	filter, _ := call.args[0].(bson.D)
	if len(call.seen) == 0 || len(filter) < len(call.seen) {
		return db.ErrRowGone
	}
	key, c := filter[:len(filter)-len(call.seen):len(filter)-len(call.seen)], s.client.Database(s.CurrentDatabase()).Collection(coll)
	n, err := c.CountDocuments(ctx, key)
	if err != nil {
		return fmt.Errorf("%w (looking for the document again: %v)", db.ErrRowGone, err)
	}
	if n == 0 {
		return db.ErrRowGone
	}
	stale := call.stale
	for _, e := range call.seen {
		if n, err = c.CountDocuments(ctx, append(key, e)); err == nil && n == 0 {
			stale.Columns = append(stale.Columns, e.Key)
		}
	}
	if len(stale.Columns) == 0 { // changed back since
		for _, e := range call.seen {
			stale.Columns = append(stale.Columns, e.Key)
		}
	}
	return &stale
}
