package web

import (
	"fmt"
	"net"
	"net/http"
	"strconv"

	"manydb/internal/config"
)

// A page finds an open session by the name of its connection. When the connection was edited or deleted since the session
// was opened, the name means another server, file or login than the session is on: statements meant for the new one would
// run on the old one. asSaved refuses such a session to a page that comes to it. A page that shows it already (it says so
// with ?open=1, or names the session's database) goes on, so that unsent changes are not lost, but stores nothing more under
// the connection's name (storesAs).
func asSaved(h sessHandler) sessHandler {
	return func(ss *session, r *http.Request) (any, error) {
		if !r.URL.Query().Has("open") && len(r.Header.Values(onDatabaseHeader)) == 0 {
			if err := ss.asSaved(); err != nil {
				return nil, err
			}
		}
		return h(ss, r)
	}
}

// storesAs is the name for what the session stores: name, after a look whether another program changed the connection.
func (ss *session) storesAs() string {
	ss.srv.connMu.Lock()
	_ = ss.srv.reloadConns()
	ss.srv.connMu.Unlock()
	return ss.name()
}

// connName is the name for a request about what is stored for the connection name. The page of a workspace names its session too
// (?session=), for the connection may have been renamed, deleted or edited since the page read its name.
func (s *Server) connName(r *http.Request, name string) string {
	s.mu.Lock()
	ss := s.sessions[r.URL.Query().Get("session")]
	s.mu.Unlock()
	if ss == nil || name == "" {
		return name
	}
	return ss.storesAs()
}

func (ss *session) asSaved() error {
	s := ss.srv
	s.connMu.Lock()
	_ = s.reloadConns() // a file that does not parse now: the list as it was
	s.connMu.Unlock()
	left := ss.left.Load() // followConns
	if left == nil {
		return nil
	}
	how := *left
	on := ss.conn.Database
	if h := ss.conn.Host; h != "" && !config.FileBased(ss.conn.Driver) {
		if p := ss.conn.EffectivePort(); p != 0 {
			h = net.JoinHostPort(h, strconv.Itoa(p))
		}
		on = h
		if ss.conn.Database != "" {
			on += "/" + ss.conn.Database
		}
	}
	// "no such session" is what web builds before this look for to forget a session
	return &apiErr{Code: http.StatusGone, Msg: fmt.Sprintf("no such session for this connection any more: it was %s after the workspace was opened, which is still on %s; open the connection again", how, on),
		Extra: map[string]any{"changed": how, "on": on}}
}
