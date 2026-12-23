package mongo

import (
	"context"
	"regexp"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// ownSession: a command that names its own session, or asks for no answer, cannot run in ours.
var ownSession = regexp.MustCompile(`\blsid\b|\bw["']?\s*:\s*0\b`)

// killable runs f so that a cancel ends its work on the server too. The driver only closes its socket: the server stops
// a read then, but an updateMany goes on to its last document. The work runs in a server session of its own, which
// everybody may kill for themselves (killOp needs a right).
func (s *session) killable(ctx context.Context, text string, f func(ctx context.Context) error) error {
	if s.client == nil || s.noAck || ownSession.MatchString(text) {
		return f(ctx)
	}
	ls, err := s.client.StartSession()
	if err != nil { // an old or small server without sessions
		return f(ctx)
	}
	defer ls.EndSession(context.WithoutCancel(ctx))
	err = f(mongo.NewSessionContext(ctx, ls))
	if err != nil && ctx.Err() != nil {
		kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = s.client.Database("admin").RunCommand(kctx, bson.D{{Key: "killSessions", Value: bson.A{ls.ID()}}}).Err()
	}
	return err
}
