package web

import (
	"crypto/sha256"
	"crypto/subtle"
	"net/http"
	"sync"
	"time"
)

func (s *Server) tls() bool { return s.o.Cfg.Web.TLSCert != "" && s.o.Cfg.Web.TLSKey != "" }

func (s *Server) scheme() string {
	if s.tls() {
		return "https"
	}
	return "http"
}

const (
	cookieName = "manydb_session"
	loginTTL   = 12 * time.Hour
)

// logins holds the live login cookies: random values, server-side expiry.
type logins struct {
	mu     sync.Mutex
	m      map[string]time.Time
	fails  map[string][]time.Time // recent failed attempts per client address
	locked map[string]time.Time   // per client address: 401 for every attempt until then
}

const (
	loginMaxFails = 5
	loginWindow   = 10 * time.Minute
	loginLockout  = 60 * time.Second
)

// isLocked reports whether logins from client are refused right now. Per client address, so a stranger's wrong
// guesses cannot lock the owner out. shortcut: behind a reverse proxy every client shares the proxy's address.
func (l *logins) isLocked(client string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return time.Now().Before(l.locked[client])
}

// failed records a wrong password from client; the 5th within 10 minutes locks that client out for 60 s.
func (l *logins) failed(client string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.fails == nil {
		l.fails, l.locked = map[string][]time.Time{}, map[string]time.Time{}
	}
	now := time.Now()
	for k, ts := range l.fails { // forget old attempts of every client, so the maps stay small
		var keep []time.Time
		for _, t := range ts {
			if now.Sub(t) < loginWindow {
				keep = append(keep, t)
			}
		}
		if len(keep) == 0 {
			delete(l.fails, k)
		} else {
			l.fails[k] = keep
		}
	}
	for k, t := range l.locked {
		if now.After(t) {
			delete(l.locked, k)
		}
	}
	l.fails[client] = append(l.fails[client], now)
	if len(l.fails[client]) >= loginMaxFails {
		delete(l.fails, client)
		l.locked[client] = now.Add(loginLockout)
	}
}

func (l *logins) add() string {
	v := randID(32)
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.m == nil {
		l.m = map[string]time.Time{}
	}
	// a new login revokes the earlier cookies (other browsers log in again): a leaked cookie dies with the next login
	l.m = map[string]time.Time{v: time.Now().Add(loginTTL)}
	return v
}

func (l *logins) valid(v string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	exp, ok := l.m[v]
	return ok && time.Now().Before(exp)
}

func (l *logins) remove(v string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.m, v)
}

// logout forgets the caller's login cookie on the server and tells the browser to drop it. It needs no credentials
// (it only ever removes one), but it is refused for a cross-site request like every other call.
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	if !s.originOK(r) || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	if c, err := r.Cookie(cookieName); err == nil {
		s.logins.remove(c.Value)
	}
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: "", Path: "/", MaxAge: -1,
		HttpOnly: true, Secure: s.tls(), SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// login trades the configured [web] password for an HttpOnly cookie that api() accepts in place of the bearer token.
func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	pw := s.o.Cfg.Web.Password
	if pw == "" {
		writeJSON(w, http.StatusNotFound, map[string]any{"error": "login is not enabled ([web] password is not set)"})
		return
	}
	if !s.originOK(r) || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "unauthorized"})
		return
	}
	var req struct{ Password string }
	if err := decode(r, &req); err != nil {
		fail(w, err)
		return
	}
	if s.logins.isLocked(clientIP(r)) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "too many failed logins; wait a minute"})
		return
	}
	a, b := sha256.Sum256([]byte(req.Password)), sha256.Sum256([]byte(pw))
	if subtle.ConstantTimeCompare(a[:], b[:]) != 1 {
		s.logins.failed(clientIP(r))
		time.Sleep(400 * time.Millisecond)
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "wrong password"})
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: cookieName, Value: s.logins.add(), Path: "/", MaxAge: int(loginTTL.Seconds()),
		HttpOnly: true, Secure: s.tls(), SameSite: http.SameSiteStrictMode,
	})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
