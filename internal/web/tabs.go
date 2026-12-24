package web

import (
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
	var tabs []store.OpenTab
	if err := decode(r, &tabs); err != nil {
		return nil, err
	}
	s.mu.Lock()
	if ss := s.sessions[r.URL.Query().Get("session")]; ss != nil { // its connection may have been renamed or deleted since the page read the name
		c = ss.name()
	}
	s.mu.Unlock()
	return nil, s.o.State.SetOpenTabs(c, tabs)
}
