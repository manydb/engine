package web

import (
	"encoding/json"
	"manydb/internal/store"
	"net/http"
)

func (s *Server) getTabs(r *http.Request) (any, error) {
	if err := s.needState(); err != nil { // no state store: an error, not a nil-pointer panic
		return nil, err
	}
	c := r.URL.Query().Get("conn")
	if c == "" {
		return nil, bad("conn is required")
	}
	t := s.o.State.OpenTabs(c)
	if t == nil {
		t = []store.OpenTab{}
	}
	return t, nil
}

func (s *Server) putTabs(r *http.Request) (any, error) {
	if err := s.needState(); err != nil { // no state store: an error, not a nil-pointer panic
		return nil, err
	}
	c := r.URL.Query().Get("conn")
	if c == "" {
		return nil, bad("conn is required")
	}
	var body json.RawMessage
	if err := decode(r, &body); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if ss := s.sessions[r.URL.Query().Get("session")]; ss != nil { // its connection may have been renamed or deleted since the page read the name
		c = ss.name()
	}
	s.mu.Unlock()
	var tabs []store.OpenTab
	if len(body) == 0 || json.Unmarshal(body, &tabs) == nil { // a page that does not say what it read replaces the list
		return nil, s.o.State.SetOpenTabs(c, tabs)
	}
	var req struct{ Was, Tabs []store.OpenTab } // Was: the list this page read or saved last
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, bad("invalid JSON: %v", err)
	}
	return nil, s.o.State.MergeOpenTabs(c, req.Was, req.Tabs)
}
