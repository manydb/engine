package mongo

import (
	"context"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"

	"manydb/internal/db"
)

var _ db.RowStreamer = (*session)(nil)

// StreamRows reads a collection with one find (see db.RowStreamer): a page reads and skips every document before it. A
// batch has, after the columns of the first one, those of fields that none of the documents before it had: the guard has
// to know their names to mask them in Docs.
func (s *session) StreamRows(ctx context.Context, q db.RowQuery, each func(*db.Result) error) error {
	q.Limit, q.Offset, q.Seek, q.Key = 0, 0, nil, nil
	cur, ci, err := s.find(ctx, q)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	defer cur.Close(context.WithoutCancel(ctx)) // ends the read on the server too
	var docs []bson.D
	send := func() error { return each(project(render(docs, ci.names, ci.types), q.Columns)) }
	sent := false
	for cur.Next(ctx) {
		var d bson.D
		if err := cur.Decode(&d); err != nil {
			return fmt.Errorf("find %s: %w", q.Name, err)
		}
		if docs = append(docs, d); len(docs) == db.StreamBatch {
			if err := send(); err != nil {
				return err
			}
			if ctx.Err() != nil { // the cursor holds documents that Next would still hand out
				break
			}
			docs, sent = nil, true
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err := cur.Err(); err != nil { // a part of a collection must not pass for all of it
		return fmt.Errorf("find %s: %w", q.Name, err)
	}
	if len(docs) > 0 || !sent { // an empty collection still has columns
		return send()
	}
	return nil
}
