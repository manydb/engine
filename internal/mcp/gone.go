package mcp

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"manydb/internal/config"
)

// Why a call was stopped, for the activity log and the audit log.
var (
	errClientGone   = errors.New("the client closed the connection before it had the answer")
	errSessionEnded = errors.New("the client ended the session")
)

// httpSession is the session of an HTTP client. The SDK makes it after srv, so srv has none at first.
type httpSession struct {
	srv  *sdk.Server
	ctx  context.Context // its calls end with it
	end  context.CancelCauseFunc
	open int       // its requests that are not over: calls, and the stream a client listens on
	used time.Time // when the last of them was over
}

func (x *httpSession) session(id string) *sdk.ServerSession { // "" = any
	for ss := range x.srv.Sessions() {
		if id == "" || ss.ID() == id {
			return ss
		}
	}
	return nil
}

// httpSessions are the sessions of each token, by its name.
type httpSessions struct {
	s    *Server
	mu   sync.Mutex
	live map[string][]*httpSession
}

// enter finds the session of r, or makes one when r names none; nil = there is no such session. leave has to be called
// when r is over. A client that was killed says no goodbye, so a new session over the limit takes the place of the one
// that has been idle the longest. An error says that none is idle.
func (h *httpSessions) enter(r *http.Request, t *config.MCPToken) (x *httpSession, leave func(), err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	list := slices.DeleteFunc(h.live[t.Name], func(x *httpSession) bool { // closed; one that is being made has no session yet
		return x.session("") == nil && (x.open == 0 || x.ctx.Err() != nil)
	})
	h.live[t.Name] = list
	id := r.Header.Get("Mcp-Session-Id")
	if i := slices.IndexFunc(list, func(x *httpSession) bool { return id != "" && x.session(id) != nil }); i >= 0 {
		x = list[i]
	} else if id != "" || r.Method != http.MethodPost {
		return nil, func() {}, nil // the SDK says what is wrong
	} else {
		if len(list) >= maxSessionsPerToken {
			oldest := -1
			for i, x := range list {
				if x.open == 0 && (oldest < 0 || x.used.Before(list[oldest].used)) {
					oldest = i
				}
			}
			if oldest < 0 {
				return nil, func() {}, fmt.Errorf("token %q has %d sessions in use: close one, or use another token", t.Name, len(list))
			}
			if ss := list[oldest].session(""); ss != nil {
				ss.Close()
			}
			list = slices.Delete(list, oldest, oldest+1)
		}
		x = &httpSession{srv: h.s.build(t)}
		x.ctx, x.end = context.WithCancelCause(context.Background())
		endCallsWith(x.ctx, x.srv)
		h.live[t.Name] = append(list, x)
	}
	x.open++
	return x, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		x.open--
		x.used = time.Now()
	}, nil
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
