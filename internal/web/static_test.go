package web

import (
	"bytes"
	"cmp"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"
)

// webBuild is a stand-in for a Vite build: the page, a script, a style sheet and a font named after their content, an
// icon, and under assets/ two files with a fixed name, which a build does not have today.
func webBuild() fstest.MapFS {
	icon := []byte("<svg xmlns='http://www.w3.org/2000/svg'>" + strings.Repeat("<path d='M0 0h1v1z'/>", 50) + "</svg>")
	return fstest.MapFS{
		"index.html":                 {Data: []byte("<!doctype html><title>manydb</title>" + strings.Repeat("<p>page</p>", 200))},
		"assets/index-CfjWSSQ0.js":   {Data: []byte(strings.Repeat("console.log('manydb');\n", 5000))},
		"assets/index-BXIcLNYT.css":  {Data: []byte(strings.Repeat(".a{color:red}\n", 500))},
		"assets/mono-Ab3dE_9x.woff2": {Data: bytes.Repeat([]byte{0x77, 0x4f, 0x46, 0x32, 1, 2, 3, 4}, 400)},
		"assets/icon-download.svg":   {Data: icon},
		"assets/logo.svg":            {Data: icon},
		"favicon.svg":                {Data: icon},
		"tiny.txt":                   {Data: []byte("x")},
	}
}

// get asks the handler for path with the given headers (pairs) and returns the response with its body read.
func get(t *testing.T, h http.Handler, method, path string, headers ...string) (*http.Response, []byte) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	resp := rec.Result()
	body, _ := io.ReadAll(resp.Body)
	return resp, body
}

func gunzip(t *testing.T, b []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(b))
	if err != nil {
		t.Fatalf("not gzip: %v", err)
	}
	out, err := io.ReadAll(zr)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// The files of the web app are sent compressed, and with what a browser needs to keep them: before, every page
// load fetched the whole bundle again, uncompressed.
func TestStaticFilesAreCompressedAndCached(t *testing.T) {
	e := newEnv(t, "")
	build := webBuild()
	e.s.dist = build
	h := e.s.Handler()

	for _, name := range []string{"assets/index-CfjWSSQ0.js", "assets/index-BXIcLNYT.css", "", "favicon.svg", "assets/logo.svg"} {
		raw := build[cmp.Or(name, "index.html")].Data
		plain, body := get(t, h, "GET", "/"+name)
		if plain.StatusCode != 200 || !bytes.Equal(body, raw) || plain.Header.Get("Content-Encoding") != "" {
			t.Fatalf("%s without Accept-Encoding: %d, %d bytes, encoding %q", name, plain.StatusCode, len(body), plain.Header.Get("Content-Encoding"))
		}
		zipped, zbody := get(t, h, "GET", "/"+name, "Accept-Encoding", "gzip, deflate, br")
		if zipped.Header.Get("Content-Encoding") != "gzip" || len(zbody) >= len(raw) || !bytes.Equal(gunzip(t, zbody), raw) {
			t.Fatalf("%s with gzip accepted: encoding %q, %d bytes for %d", name, zipped.Header.Get("Content-Encoding"), len(zbody), len(raw))
		}
		if zipped.Header.Get("Content-Type") != plain.Header.Get("Content-Type") || plain.Header.Get("Content-Type") == "" || strings.Contains(zipped.Header.Get("Content-Type"), "gzip") {
			t.Errorf("%s: content type %q compressed, %q plain", name, zipped.Header.Get("Content-Type"), plain.Header.Get("Content-Type"))
		}
		for _, r := range []*http.Response{plain, zipped} {
			if r.Header.Get("Vary") != "Accept-Encoding" {
				t.Errorf("%s: Vary = %q", name, r.Header.Get("Vary"))
			}
			if r.Header.Get("X-Frame-Options") != "DENY" { // what keeps the app out of other pages stays on every file
				t.Errorf("%s: X-Frame-Options = %q", name, r.Header.Get("X-Frame-Options"))
			}
		}
		if a, b := plain.Header.Get("ETag"), zipped.Header.Get("ETag"); a == "" || b == "" || a == b {
			t.Errorf("%s: the two forms need their own ETag: %q and %q", name, a, b)
		}
		// the browser's check on the next load costs no body
		again, none := get(t, h, "GET", "/"+name, "Accept-Encoding", "gzip", "If-None-Match", zipped.Header.Get("ETag"))
		if again.StatusCode != http.StatusNotModified || len(none) != 0 {
			t.Errorf("%s with its ETag: %d and %d bytes, want 304 and none", name, again.StatusCode, len(none))
		}
		if head, hb := get(t, h, "HEAD", "/"+name, "Accept-Encoding", "gzip"); head.StatusCode != 200 || len(hb) != 0 || head.Header.Get("ETag") != zipped.Header.Get("ETag") {
			t.Errorf("%s HEAD: %d, %d bytes, ETag %q", name, head.StatusCode, len(hb), head.Header.Get("ETag"))
		}
	}

	// a name with a hash of the content in it never changes: kept for a year, not asked about again
	for _, name := range []string{"assets/index-CfjWSSQ0.js", "assets/index-BXIcLNYT.css", "assets/mono-Ab3dE_9x.woff2"} {
		if r, _ := get(t, h, "GET", "/"+name); r.Header.Get("Cache-Control") != "public, max-age=31536000, immutable" {
			t.Errorf("%s: Cache-Control = %q", name, r.Header.Get("Cache-Control"))
		}
	}
	// the page and every file with a fixed name, also under assets/, keep their names across versions: checked on
	// every load. A browser that was told to keep one for a year could not be told otherwise.
	for _, path := range []string{"/", "/favicon.svg", "/s/some/route", "/assets/logo.svg", "/assets/icon-download.svg"} {
		r, body := get(t, h, "GET", path)
		if r.StatusCode != 200 || r.Header.Get("Cache-Control") != "no-cache" || r.Header.Get("ETag") == "" {
			t.Errorf("%s: %d, Cache-Control %q, ETag %q", path, r.StatusCode, r.Header.Get("Cache-Control"), r.Header.Get("ETag"))
		}
		if !strings.HasSuffix(path, ".svg") && !bytes.Equal(body, build["index.html"].Data) {
			t.Errorf("%s did not answer with the page", path)
		}
	}
	// the page has one address, and there is no other index.html
	if r, _ := get(t, h, "GET", "/index.html?x=1"); r.StatusCode != http.StatusMovedPermanently || r.Header.Get("Location") != "./?x=1" {
		t.Errorf("/index.html: %d to %q", r.StatusCode, r.Header.Get("Location"))
	}
	if r, _ := get(t, h, "GET", "/x/index.html"); r.StatusCode != http.StatusNotFound {
		t.Errorf("/x/index.html: %d", r.StatusCode)
	}

	// a font is a compressed format already, and a file that would grow is left alone
	for _, name := range []string{"assets/mono-Ab3dE_9x.woff2", "tiny.txt"} {
		r, body := get(t, h, "GET", "/"+name, "Accept-Encoding", "gzip")
		if r.Header.Get("Content-Encoding") != "" || !bytes.Equal(body, build[name].Data) {
			t.Errorf("%s: encoding %q, %d bytes", name, r.Header.Get("Content-Encoding"), len(body))
		}
	}
	// gzip refused outright
	if r, body := get(t, h, "GET", "/assets/index-CfjWSSQ0.js", "Accept-Encoding", "br, gzip;q=0"); r.Header.Get("Content-Encoding") != "" || !bytes.Equal(body, build["assets/index-CfjWSSQ0.js"].Data) {
		t.Errorf("gzip;q=0: encoding %q", r.Header.Get("Content-Encoding"))
	}
	// part of a file, as a download manager asks for it
	if r, body := get(t, h, "GET", "/assets/index-CfjWSSQ0.js", "Range", "bytes=0-9"); r.StatusCode != http.StatusPartialContent || string(body) != "console.lo" {
		t.Errorf("a range: %d %q", r.StatusCode, body)
	}
	// a bundle of an older build is gone, not the page under another name
	if r, _ := get(t, h, "GET", "/assets/index-OLD.js"); r.StatusCode != http.StatusNotFound {
		t.Errorf("a stale bundle: %d", r.StatusCode)
	}
	if r, _ := get(t, h, "GET", "/assets"); r.StatusCode == 200 && r.Header.Get("Content-Type") != "text/html; charset=utf-8" {
		t.Errorf("a folder: %d %q", r.StatusCode, r.Header.Get("Content-Type"))
	}
}

// #895: every address of the web app's router (web/src/main.tsx) answers with the page, whatever the names in it hold.
func TestLinksOpenThePage(t *testing.T) {
	e := newEnv(t, "")
	build := webBuild()
	e.s.dist = build
	h := e.s.Handler()
	paths := []string{"/", "/sql", "/sql?x=a.b", "/s/3fa9"}
	for _, name := range []string{"orders", "orders.2024", "a.js", "index.html", ".hidden", "a/b.c", "a b.c", "100%.csv", "x#1.sql", "what?.sql", "Größe.数据", "a&b=c+d.e", `back\slash.x`} {
		paths = append(paths, "/s/3fa9/t/public/"+url.PathEscape(name)+"?db=x.y", "/s/3fa9/t/my.schema/"+url.PathEscape(name), "/s/3fa9/q/"+url.PathEscape(name), "/s/3fa9/q/reports/"+url.PathEscape(name))
	}
	for _, p := range paths {
		r, body := get(t, h, "GET", p)
		if r.StatusCode != 200 || !bytes.Equal(body, build["index.html"].Data) || r.Header.Get("Cache-Control") != "no-cache" || r.Header.Get("Content-Type") != "text/html; charset=utf-8" {
			t.Errorf("%s: %d, %d bytes, %q, Cache-Control %q", p, r.StatusCode, len(body), r.Header.Get("Content-Type"), r.Header.Get("Cache-Control"))
		}
	}
	for _, p := range []string{"/assets/index-OLD.js", "/assets/s/x.js", "/robots.txt", "/sql.js", "/api/none.sql"} {
		if r, _ := get(t, h, "GET", p); r.StatusCode != http.StatusNotFound && r.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: %d, want 404", p, r.StatusCode)
		}
	}
}

// Only a name that looks like the build's name-HASH.ext counts as named after its content.
func TestHashedNames(t *testing.T) {
	for name, want := range map[string]bool{
		"assets/index-CfjWSSQ0.js": true, "assets/index-BXIcLNYT.css": true, "assets/martian-mono-latin-wdth-normal-Dq3_x-Zk.woff2": true,
		"assets/logo.svg": false, "assets/icon-download.svg": false, "assets/screenshot-1280x720.png": false, "assets/index-abcdefgh.js": false,
		"assets/index-CfjWSSQ.js": false, "assets/index-CfjWSSQ0x.js": false, "assets/CfjWSSQ0.js": false, "index-CfjWSSQ0.js": false, "assets/index-CfjWSSQ0": false,
	} {
		if got := hashed(name); got != want {
			t.Errorf("hashed(%q) = %v, want %v", name, got, want)
		}
	}
}

func TestAcceptsGzip(t *testing.T) {
	for v, want := range map[string]bool{"": false, "gzip": true, "GZIP": true, "br, gzip, deflate": true, "gzip;q=1.0": true, "gzip; q=0.5": true, "gzip;q=0": false, "gzip;q=0.0": false,
		"br;q=1, gzip;q=0": false, "identity": false, "*": false, "x-gzip": false, "deflate, gzip;q=0.001": true,
		"gzip;Q=0": false, "gzip;q=0;x=1": false, "gzip ; x=1 ; q=0": false, "gzip;x=1": true} {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("Accept-Encoding", v)
		if got := acceptsGzip(r); got != want {
			t.Errorf("Accept-Encoding %q: %v, want %v", v, got, want)
		}
	}
}

// One iteration is the page and its script and style sheet, as a browser that has them asks again; bytes/op is what
// goes over the wire.
func BenchmarkStaticReload(b *testing.B) {
	s := New(Options{})
	s.dist = webBuild()
	h := s.Handler()
	etag := map[string]string{}
	var sent int64
	b.ReportAllocs()
	for b.Loop() {
		sent = 0
		for _, p := range []string{"/", "/assets/index-CfjWSSQ0.js", "/assets/index-BXIcLNYT.css"} {
			req := httptest.NewRequest("GET", p, nil)
			req.Header.Set("Accept-Encoding", "gzip, deflate, br")
			if etag[p] != "" {
				req.Header.Set("If-None-Match", etag[p])
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			etag[p] = rec.Header().Get("ETag")
			sent += int64(rec.Body.Len())
		}
	}
	b.ReportMetric(float64(sent), "bytes-sent/op")
}

// A large API answer is compressed for a browser on another machine (or behind a proxy), and left alone for one on
// this machine, where compressing only costs time.
func TestAPIAnswersAreCompressedForRemoteBrowsers(t *testing.T) {
	e := newEnv(t, "")
	h := e.s.Handler()
	ask := func(remote string, headers ...string) (*http.Response, []byte) {
		req := httptest.NewRequest("GET", "http://"+e.srv.Listener.Addr().String()+"/api/meta", nil)
		req.RemoteAddr = remote
		req.Header.Set("Authorization", "Bearer tok")
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		resp := rec.Result()
		body, _ := io.ReadAll(resp.Body)
		return resp, body
	}
	local, plain := ask("127.0.0.1:50000", "Accept-Encoding", "gzip")
	if local.StatusCode != 200 || local.Header.Get("Content-Encoding") != "" || len(plain) < 2000 || plain[0] != '{' {
		t.Fatalf("this machine: %d, encoding %q, %d bytes", local.StatusCode, local.Header.Get("Content-Encoding"), len(plain))
	}
	for name, r := range map[string][]string{
		"another machine":        {"203.0.113.7:50000", "Accept-Encoding", "gzip"},
		"through a proxy":        {"127.0.0.1:50000", "Accept-Encoding", "gzip", "X-Forwarded-For", "203.0.113.7"},
		"through a proxy (Via)":  {"[::1]:50000", "Accept-Encoding", "gzip", "Via", "1.1 proxy"},
		"through a proxy (7239)": {"127.0.0.1:50000", "Accept-Encoding", "gzip", "Forwarded", "for=203.0.113.7"},
	} {
		resp, body := ask(r[0], r[1:]...)
		if resp.StatusCode != 200 || resp.Header.Get("Content-Encoding") != "gzip" || resp.Header.Get("Content-Type") != "application/json" || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: %d, headers %v", name, resp.StatusCode, resp.Header)
		}
		if len(body)*2 > len(plain) || !bytes.Equal(gunzip(t, body), plain) {
			t.Errorf("%s: %d bytes compressed for %d, or another answer", name, len(body), len(plain))
		}
	}
	if resp, body := ask("203.0.113.7:50000"); resp.Header.Get("Content-Encoding") != "" || !bytes.Equal(body, plain) {
		t.Errorf("a client that does not take gzip got encoding %q", resp.Header.Get("Content-Encoding"))
	}
	// a small answer stays as it is: nothing to gain
	req := httptest.NewRequest("GET", "http://"+e.srv.Listener.Addr().String()+"/api/state/connection-sort", nil)
	req.RemoteAddr = "203.0.113.7:50000"
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 || rec.Header().Get("Content-Encoding") != "" || !json.Valid(rec.Body.Bytes()) {
		t.Errorf("a small answer: %d, encoding %q, %q", rec.Code, rec.Header().Get("Content-Encoding"), rec.Body.String())
	}
}
