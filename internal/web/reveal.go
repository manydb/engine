package web

import (
	"manydb/internal/store"
	"net/http"
	"os"
	"path/filepath"
)

// reveal opens the folder of a file on the machine running manydb; a remote browser gets a 403 and offers the download.
func (s *Server) reveal(r *http.Request) (any, error) {
	// a proxy in front makes every peer look local: a forwarded request, or a server listening beyond loopback, is remote
	proxied := r.Header.Get("X-Forwarded-For") != "" || r.Header.Get("Forwarded") != ""
	if !loopback(r.RemoteAddr) || proxied || (s.o.Listen != "" && !loopback(s.o.Listen)) {
		return nil, &apiErr{Code: http.StatusForbidden, Msg: "reveal works only on the machine running manydb"}
	}
	var in struct{ Path string }
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if !filepath.IsAbs(in.Path) {
		return nil, bad("an absolute path is required")
	}
	if !s.revealable(filepath.Clean(in.Path)) { // not an open-anything primitive: only files this app made or keeps
		return nil, &apiErr{Code: http.StatusForbidden, Msg: "only saved queries, migration files and backup files can be revealed"}
	}
	if _, err := os.Stat(in.Path); err != nil {
		return nil, bad("%v", err)
	}
	if err := store.Reveal(in.Path); err != nil {
		return nil, bad("%v", err)
	}
	return nil, nil
}

// revealable: p is a saved query (main or shared folder), a migration file saved since the start or the file of a finished backup job.
func (s *Server) revealable(p string) bool {
	if s.o.Queries != nil && s.o.Queries.Owns(p) {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.saved[p] {
		return true
	}
	for _, ss := range s.sessions {
		ss.mu.Lock()
		for _, j := range ss.jobs {
			j.mu.Lock()
			ok := j.path != "" && filepath.Clean(j.path) == p
			j.mu.Unlock()
			if ok {
				ss.mu.Unlock()
				return true
			}
		}
		ss.mu.Unlock()
	}
	return false
}
