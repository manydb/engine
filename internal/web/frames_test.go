package web

import "testing"

func TestNotShownInsideAnotherPage(t *testing.T) {
	e := newEnv(t, "")
	for _, path := range []string{"/", "/assets/none.js", "/api/meta", "/api/none"} {
		r := e.raw("GET", path, nil, nil)
		if r.Header.Get("X-Frame-Options") != "DENY" || r.Header.Get("Content-Security-Policy") != "frame-ancestors 'none'" {
			t.Errorf("%s: %v", path, r.Header)
		}
	}
	for dest, refused := range map[string]bool{"iframe": true, "embed": true, "document": false, "empty": false} {
		if r := e.raw("GET", "/", nil, map[string]string{"Sec-Fetch-Dest": dest}); (r.StatusCode == 403) != refused {
			t.Errorf("%s: %d", dest, r.StatusCode)
		}
	}
}
