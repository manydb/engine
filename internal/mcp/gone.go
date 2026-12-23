package mcp

import (
	"context"
	"errors"
	"net/http"
	"strings"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// Why a call was stopped, for the activity log and the audit log.
var (
	errClientGone   = errors.New("the client closed the connection before it had the answer")
	errSessionEnded = errors.New("the client ended the session")
)

// httpSession is the session of an HTTP client. The SDK makes it after srv, so srv has none at first.
type httpSession struct {
	srv  *sdk.Server
	made context.Context // the request that asked for srv
	ctx  context.Context // its calls end with it
	end  context.CancelCauseFunc
}

func (s *Server) newHTTPSession(r *http.Request) *httpSession {
	h := &httpSession{srv: s.build(s.auth(r)), made: r.Context()}
	h.ctx, h.end = context.WithCancelCause(context.Background())
	endCallsWith(h.ctx, h.srv)
	return h
}

// requestKey is where auth.TokenInfo.Extra has the context of the HTTP request, the only thing of it that reaches a call.
const requestKey = "request"

// endCallsWith ends the running calls of srv with ctx, and one that came over HTTP also with its request: the SDK
// lets both go on. A client may come back for an answer, but only to a server with an EventStore, which this is not.
func endCallsWith(ctx context.Context, srv *sdk.Server) {
	srv.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(c context.Context, method string, req sdk.Request) (sdk.Result, error) {
			c, cancel := context.WithCancelCause(c)
			defer cancel(nil)
			defer context.AfterFunc(ctx, func() { cancel(context.Cause(ctx)) })()
			if x := req.GetExtra(); x != nil && x.TokenInfo != nil && !strings.HasPrefix(method, "notifications/") { // those get no answer, their request is over at once
				if r, ok := x.TokenInfo.Extra[requestKey].(context.Context); ok {
					defer context.AfterFunc(r, func() { cancel(errClientGone) })()
				}
			}
			return next(c, method, req)
		}
	})
}
