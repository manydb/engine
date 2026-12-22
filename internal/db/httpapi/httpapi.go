// Package httpapi is what the drivers of engines that speak HTTP share (libSQL, Cloudflare D1, Athena,
// Elasticsearch, InfluxDB): the endpoint and TLS settings of a connection, one request, and numbers read from
// JSON without losing a digit.
package httpapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"

	"manydb/internal/config"
	"manydb/internal/db"
)

// maxBody bounds one answer; the row limit keeps ordinary ones far below it.
const maxBody = 256 << 20

// TLS reads the connection's TLS settings for host, which is reached over https; nil means the defaults (the system's
// certificates). Without a mode that says less, the certificate is checked, against ssl_ca when there is one.
func TLS(c config.Connection, host string) (*tls.Config, error) {
	switch c.SSLMode {
	case "", "disable", "prefer": // the https:// of the host wins
		if c.SSLCA == "" && c.SSLCert == "" && c.SSLKey == "" {
			return nil, nil
		}
	case "require", "verify-ca", "verify-full", "verify-identity":
	default:
		return nil, fmt.Errorf("unsupported ssl_mode %q for %s", c.SSLMode, c.Driver)
	}
	cfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	if c.SSLCA != "" {
		pem, err := os.ReadFile(c.SSLCA)
		if err != nil {
			return nil, fmt.Errorf("ssl_ca: %w", err)
		}
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("ssl_ca %s: no certificates found", c.SSLCA)
		}
	}
	if c.SSLCert != "" || c.SSLKey != "" {
		cert, err := tls.LoadX509KeyPair(c.SSLCert, c.SSLKey)
		if err != nil {
			return nil, fmt.Errorf("ssl_cert/ssl_key: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	switch c.SSLMode {
	case "require":
		cfg.InsecureSkipVerify = true
	case "verify-ca": // verify the chain but not the host name
		cfg.InsecureSkipVerify = true
		cfg.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("server sent no certificate")
			}
			opts := x509.VerifyOptions{Roots: cfg.RootCAs, Intermediates: x509.NewCertPool()}
			for _, ic := range cs.PeerCertificates[1:] {
				opts.Intermediates.AddCert(ic)
			}
			_, err := cs.PeerCertificates[0].Verify(opts)
			return err
		}
	}
	return cfg, nil
}

// Endpoint is the root URL of the connection's server, without a trailing slash. A scheme typed into the host field
// wins; else ssl_mode decides (disable = http, any other mode = https), and with none set, scheme.
func Endpoint(c config.Connection, scheme string) (string, error) {
	typed, host, port, err := config.SplitEndpointHost(c.Host)
	if err != nil {
		return "", fmt.Errorf("connection %q: host: %w", c.Name, err)
	}
	if host == "" {
		return "", fmt.Errorf("connection %q: the host is missing", c.Name)
	}
	if c.Driver == config.LibSQL {
		scheme = c.LibSQLScheme()
	}
	switch {
	case typed != "":
		scheme = typed
	case c.SSLMode == "disable":
		scheme = "http"
	case c.SSLMode != "" && c.SSLMode != "prefer":
		scheme = "https"
	}
	if port != "" && c.Port != 0 && port != strconv.Itoa(c.Port) {
		return "", fmt.Errorf("connection %q: host has port %s but the port field says %d", c.Name, port, c.Port)
	}
	// a full https:// URL without a port means 443, not the engine's own default port
	if p := c.EffectivePort(); port == "" && (c.Port != 0 || typed == "" && p != 0) {
		port = strconv.Itoa(p)
	}
	if port != "" {
		return scheme + "://" + net.JoinHostPort(host, port), nil
	}
	if strings.Contains(host, ":") { // bare IPv6
		host = "[" + host + "]"
	}
	return scheme + "://" + host, nil
}

// Client sends requests to one server.
type Client struct {
	Label  string // starts the messages about the transport: "libSQL"
	Base   string
	HC     *http.Client
	Auth   func(req *http.Request, body []byte) error // adds the credentials
	Secret []string                                   // never shown, should a server or a proxy echo them
}

// New builds a client for base that connects through dial with the connection's TLS settings.
func New(label, base string, c config.Connection, dial db.DialFunc) (*Client, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, fmt.Errorf("connection %q: the endpoint is not a URL", c.Name)
	}
	var tc *tls.Config
	switch {
	case u.Scheme == "https":
		if tc, err = TLS(c, u.Hostname()); err != nil {
			return nil, err
		}
	case c.SSLMode != "" && c.SSLMode != "disable" && c.SSLMode != "prefer":
		return nil, fmt.Errorf("connection %q: the address starts with http://, which is not encrypted, but ssl_mode is %s: write https://, or set ssl_mode to disable", c.Name, c.SSLMode)
	case c.SSLMode == "" && c.SSLCA+c.SSLCert+c.SSLKey != "":
		return nil, fmt.Errorf("connection %q: there is a certificate but the connection is not encrypted: set ssl_mode, or write https:// before the host", c.Name)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if dial != nil {
		tr.DialContext, tr.Proxy = dial, nil // through the tunnel, not to the proxy of the environment
	}
	if tc != nil {
		tr.TLSClientConfig = tc
	}
	cl := &Client{Label: label, Base: base, HC: &http.Client{Transport: tr,
		// a redirect would turn a POST into a GET, or carry the token to another host
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	if c.Password != "" {
		cl.Secret = append(cl.Secret, c.Password)
	}
	return cl, nil
}

// Do sends one request and reads the whole answer. path may carry a query. An answer of any status is returned: what
// a refusal looks like differs per API. A transport error never names the URL.
func (c *Client) Do(ctx context.Context, method, path string, header map[string]string, body []byte) (int, http.Header, []byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, rd)
	if err != nil {
		return 0, nil, nil, fmt.Errorf("%s: %q is not a valid request path", c.Label, path)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "manydb")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	if c.Auth != nil {
		if err := c.Auth(req, body); err != nil {
			return 0, nil, nil, c.Clean(err)
		}
	}
	resp, err := c.HC.Do(req)
	if err != nil {
		return 0, nil, nil, c.transport(ctx, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return 0, nil, nil, c.transport(ctx, err)
	}
	if len(raw) > maxBody {
		return 0, nil, nil, fmt.Errorf("%s: the answer is larger than %d MB: set a row limit or read fewer columns", c.Label, maxBody>>20)
	}
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return 0, nil, nil, fmt.Errorf("%s: the server answers with a redirect (%s): use its final address (https:// instead of http://?)", c.Label, resp.Status)
	}
	return resp.StatusCode, resp.Header, raw, nil
}

// NotSent says that err, from Do, comes from connecting: the server never saw the request.
func NotSent(err error) bool {
	var oe *net.OpError
	return errors.As(err, &oe) && oe.Op == "dial"
}

func (c *Client) transport(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return fmt.Errorf("%s: %w", c.Label, c.Clean(err))
}

// Text removes the connection's secrets from a server's message.
func (c *Client) Text(s string) string {
	for _, x := range c.Secret {
		if len(x) >= 8 { // a shorter one is no token, and replacing it would garble ordinary words
			s = strings.ReplaceAll(s, x, "***")
		}
	}
	return s
}

// Clean is Text for an error; an error without a secret in it stays wrapped.
func (c *Client) Clean(err error) error {
	if t := c.Text(err.Error()); t != err.Error() {
		return errors.New(t)
	}
	return err
}

func (c *Client) Close() error {
	c.HC.CloseIdleConnections()
	return nil
}

// Decode reads JSON with every number kept as it was written.
func Decode(raw []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	return d.Decode(out)
}

// Number turns a JSON number into the grid's value: an integer when it is one, a float when the float prints the same
// value, else its own digits as text.
func Number(n json.Number) any {
	s := n.String()
	if !strings.ContainsAny(s, ".eE") {
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			return i
		}
		if u, err := strconv.ParseUint(s, 10, 64); err == nil {
			return u
		}
		return s
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return s
	}
	// a huge exponent (1e999999999) would make the exact comparison build a huge number; a float64 ends at e308
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		if e, err := strconv.Atoi(s[i+1:]); err != nil || e > 400 || e < -400 {
			return s
		}
	}
	a, ok1 := new(big.Rat).SetString(s)
	b, ok2 := new(big.Rat).SetString(strconv.FormatFloat(f, 'g', -1, 64))
	if ok1 && ok2 && a.Cmp(b) == 0 {
		return f
	}
	return s
}

// Value is Number for any decoded JSON value: text and booleans as they are, objects and arrays as JSON text.
func Value(v any) any {
	switch x := v.(type) {
	case nil, string, bool:
		return x
	case json.Number:
		return Number(x)
	}
	return JSON(v)
}

// JSON is v as compact JSON text, without the HTML escapes encoding/json adds.
func JSON(v any) string {
	var b bytes.Buffer
	e := json.NewEncoder(&b)
	e.SetEscapeHTML(false)
	if err := e.Encode(v); err != nil {
		return fmt.Sprint(v)
	}
	return strings.TrimRight(b.String(), "\n")
}

// Hint is what to check for a status that means the login failed, "" for any other.
func Hint(status int, what string) string {
	switch status {
	case http.StatusUnauthorized:
		return "the server refused the login: check " + what + " (it may have expired)"
	case http.StatusForbidden:
		return "the login is not allowed to do this: check the permissions of " + what
	}
	return ""
}
