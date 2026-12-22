package httpapi

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

func TestEndpoint(t *testing.T) {
	for _, c := range []struct {
		conn         config.Connection
		scheme, want string
	}{
		{config.Connection{Driver: config.Elastic, Host: "h"}, "http", "http://h:9200"},
		{config.Connection{Driver: config.Elastic, Host: "h", SSLMode: "require"}, "http", "https://h:9200"},
		{config.Connection{Driver: config.Elastic, Host: "https://h"}, "http", "https://h"},
		{config.Connection{Driver: config.Elastic, Host: "https://h", SSLMode: "disable", Port: 1}, "http", "https://h:1"},
		{config.Connection{Driver: config.Turso, Host: "db.turso.io"}, "https", "https://db.turso.io"},
		{config.Connection{Driver: config.LibSQL, Host: "::1", Port: 80}, "http", "http://[::1]:80"},
	} {
		if got, err := Endpoint(c.conn, c.scheme); err != nil || got != c.want {
			t.Errorf("%+v: %q %v, want %s", c.conn, got, err, c.want)
		}
	}
	for _, c := range []config.Connection{{}, {Host: "http://h:1", Port: 2}} {
		if _, err := Endpoint(c, "http"); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
}

func TestNumbersKeepEveryDigit(t *testing.T) {
	for in, want := range map[string]any{"9223372036854775807": int64(math.MaxInt64), "18446744073709551615": uint64(math.MaxUint64), "18446744073709551616": "18446744073709551616",
		"0.1": 0.1, "0.12345678901234567890": "0.12345678901234567890", "1e3": 1000.0, "1e999999999": "1e999999999", "-0": int64(0)} {
		if got := Number(json.Number(in)); got != want {
			t.Errorf("%s: %#v, want %#v", in, got, want)
		}
	}
}

func TestSecretsAndRedirectsStayHere(t *testing.T) {
	secret := "tok-0123456789"
	var leaked string
	other := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { leaked = r.Header.Get("Authorization") }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/go":
			http.Redirect(w, r, other.URL, http.StatusFound)
		case "/wait":
			<-r.Context().Done()
		default:
			io.WriteString(w, r.Header.Get("Authorization"))
		}
	}))
	defer srv.Close()
	dials := 0
	c, err := New("X", srv.URL, config.Connection{Password: secret}, func(ctx context.Context, n, a string) (net.Conn, error) {
		dials++
		return (&net.Dialer{}).DialContext(ctx, n, a)
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Auth = func(r *http.Request, _ []byte) error { r.Header.Set("Authorization", secret); return nil }
	ctx := context.Background()
	if _, _, raw, err := c.Do(ctx, "GET", "/", nil, nil); err != nil || c.Text(string(raw)) != "***" || dials != 1 {
		t.Errorf("%q %v, %d dials through the tunnel", raw, err, dials)
	}
	if _, _, _, err := c.Do(ctx, "GET", "/go", nil, nil); err == nil || leaked != "" {
		t.Errorf("a redirect was followed: %v %q", err, leaked)
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Millisecond)
	defer cancel()
	if _, _, _, err := c.Do(cctx, "GET", "/wait?token="+secret, nil, nil); err != context.DeadlineExceeded {
		t.Errorf("%v", err)
	}
	srv.Close()
	if _, _, _, err := c.Do(ctx, "GET", "/?token="+secret, nil, nil); err == nil || strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "token=") {
		t.Errorf("the URL is not part of an error: %v", err)
	}
	if err := c.Clean(errors.New("bad " + secret)); err.Error() != "bad ***" {
		t.Error(err)
	}
}

func TestTLSSettingsAndScheme(t *testing.T) {
	for _, c := range []struct {
		base, mode, ca, want string
	}{
		{"http://h", "verify-full", "", "not encrypted"}, {"http://h", "require", "", "not encrypted"}, {"http://h", "", "/nowhere/ca.pem", "not encrypted"},
		{"http://h", "disable", "", ""}, {"http://h", "", "", ""}, {"https://h", "", "/nowhere/ca.pem", "ssl_ca"}, {"https://h", "prefer", "/nowhere/ca.pem", "ssl_ca"}, {"https://h", "", "", ""},
	} {
		_, err := New("x", c.base, config.Connection{Name: "c", SSLMode: c.mode, SSLCA: c.ca}, nil)
		if (err == nil) != (c.want == "") || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%+v: %v", c, err)
		}
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600)
	for file, ok := range map[string]bool{ca: true, "": false} {
		cl, err := New("x", srv.URL, config.Connection{SSLCA: file}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, _, err := cl.Do(context.Background(), "GET", "/", nil, nil); (err == nil) != ok {
			t.Errorf("ssl_ca %q: %v", file, err)
		}
	}
}

func TestTunnelIgnoresTheProxy(t *testing.T) {
	for _, c := range []struct {
		dial db.DialFunc
		want bool
	}{{nil, true}, {(&net.Dialer{}).DialContext, false}} {
		cl, err := New("x", "http://h", config.Connection{}, c.dial)
		if err != nil {
			t.Fatal(err)
		}
		if got := cl.HC.Transport.(*http.Transport).Proxy != nil; got != c.want {
			t.Errorf("proxy %v", got)
		}
	}
}

func TestLibSQLScheme(t *testing.T) {
	for _, c := range []struct{ host, mode, want string }{
		{"db.example.com", "", "https://db.example.com:443"}, {"db.example.com", "disable", "http://db.example.com:8080"}, {"127.0.0.1", "", "http://127.0.0.1:8080"}, {"localhost", "prefer", "http://localhost:8080"},
		{"::1", "", "http://[::1]:8080"}, {"localhost", "verify-full", "https://localhost:443"}, {"http://db.example.com", "", "http://db.example.com"}, {"10.0.0.7", "", "https://10.0.0.7:443"},
	} {
		if got, err := Endpoint(config.Connection{Driver: config.LibSQL, Host: c.host, SSLMode: c.mode}, "http"); err != nil || got != c.want {
			t.Errorf("%+v: %s %v", c, got, err)
		}
	}
}
