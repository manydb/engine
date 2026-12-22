package schedule

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/http/httptest"
	"net/mail"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zalando/go-keyring"

	"manydb/internal/config"
)

func quickRetries(t *testing.T) {
	old := retryWaits
	retryWaits = []time.Duration{time.Millisecond, time.Millisecond}
	t.Cleanup(func() { retryWaits = old })
}

// hook is a fake webhook receiver: it answers codes in turn (then 200) and keeps the bodies.
type hook struct {
	mu     sync.Mutex
	codes  []int
	body   string // answered with every response
	header http.Header
	got    []string
}

func (h *hook) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.got = append(h.got, string(b))
	code := 200
	if len(h.codes) > 0 {
		code, h.codes = h.codes[0], h.codes[1:]
	}
	for k, v := range h.header {
		w.Header()[k] = v
	}
	w.WriteHeader(code)
	io.WriteString(w, h.body)
}

func alertRunner(t *testing.T, answer any, targets ...config.AlertTarget) *Runner {
	t.Helper()
	var names []string
	for _, x := range targets {
		names = append(names, x.Name)
	}
	conns := []config.Connection{{Name: "prod"}}
	specs, err := Parse([]config.Schedule{{Name: "jobs", Connection: "prod", Query: "SELECT 1", Every: "1m", Alert: "rows > 0", Targets: names}}, conns, targets)
	if err != nil {
		t.Fatal(err)
	}
	e := &engine{answers: []any{one(answer)}}
	return New(specs, conns, e.open, t.TempDir())
}

func waitDeliveries(t *testing.T, r *Runner, n int) []Delivery {
	t.Helper()
	for i := 0; i < 400; i++ {
		if ds := r.Status()[0].Deliveries; len(ds) == n {
			return ds
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("deliveries: %+v", r.Status()[0].Deliveries)
	return nil
}

func TestAlertGoesToSlackAndWebhook(t *testing.T) {
	quickRetries(t)
	slack, generic := &hook{}, &hook{codes: []int{503, 429}}
	s1, s2 := httptest.NewServer(slack), httptest.NewServer(generic)
	defer s1.Close()
	defer s2.Close()
	r := alertRunner(t, "<!channel> & <http://evil|x>", config.AlertTarget{Name: "team", Type: "slack", URL: s1.URL + "/T/SECRET"}, config.AlertTarget{Name: "hook", Type: "webhook", URL: s2.URL + "/SECRET"})
	if run, err := r.RunNow(ctx, "jobs"); err != nil || !run.Alert {
		t.Fatalf("%+v %v", run, err)
	}
	ds := waitDeliveries(t, r, 2)
	if ds[0].Target != "team" || ds[0].Error != "" || ds[0].Tries != 1 || ds[1].Error != "" || ds[1].Tries != 3 || ds[0].Test {
		t.Errorf("%+v", ds)
	}
	var msg map[string]any
	if json.Unmarshal([]byte(slack.got[0]), &msg) != nil || len(msg) != 1 || !strings.HasPrefix(msg["text"].(string), "Schedule jobs: ") || strings.ContainsAny(msg["text"].(string), "<") {
		t.Errorf("slack got %s", slack.got[0])
	}
	msg = nil
	if len(generic.got) != 3 || json.Unmarshal([]byte(generic.got[2]), &msg) != nil || msg["schedule"] != "jobs" || msg["connection"] != "prod" || msg["value"] != "<!channel> & <http://evil|x>" || msg["rows"] != 1.0 || msg["test"] != false {
		t.Errorf("webhook got %q", generic.got)
	}
	// a second run while the alert holds sends nothing more
	r.RunNow(ctx, "jobs")
	time.Sleep(50 * time.Millisecond)
	if len(slack.got) != 1 {
		t.Errorf("sent again: %d", len(slack.got))
	}
	raw, _ := os.ReadFile(r.logPath)
	if strings.Contains(string(raw), "SECRET") || !strings.Contains(string(raw), `"target":"team"`) {
		t.Errorf("log:\n%s", raw)
	}
	// another manydb reads the outcome from the log, and runs are still read as runs
	other := New(r.specs, nil, nil, strings.TrimSuffix(r.logPath, "/schedule.log"))
	if st := other.Status()[0]; len(st.Deliveries) != 2 || st.Last == nil || st.Last.Name != "jobs" {
		t.Errorf("follower: %+v", st)
	}
}

func TestDeliveryFailuresAreReportedWithoutTheURL(t *testing.T) {
	quickRetries(t)
	h := &hook{codes: []int{404, 500, 500, 500, 302}, body: "no_service", header: http.Header{"Location": {"http://elsewhere.test/SECRET"}}}
	srv := httptest.NewServer(h)
	defer srv.Close()
	echo := httptest.NewServer(&hook{codes: []int{400}, body: "no such path /SECRET"})
	defer echo.Close()
	tlsSrv := httptest.NewTLSServer(&hook{})
	tlsSrv.Config.ErrorLog = nil
	defer tlsSrv.Close()
	closed, _ := net.Listen("tcp", "127.0.0.1:0")
	gone := closed.Addr().String()
	closed.Close()
	for _, c := range []struct {
		name, typ, url, want string
		tries                int
	}{
		{"404", "slack", srv.URL + "/SECRET", "404 Not Found (no_service)", 1},
		{"500", "slack", srv.URL + "/SECRET", "500 Internal Server Error (no_service)", 3},
		{"redirect", "webhook", srv.URL + "/SECRET", "redirects are not followed", 1},
		{"echo", "webhook", echo.URL + "/SECRET", "400 Bad Request", 1},
		{"refused", "webhook", "http://" + gone + "/SECRET", "connection refused", 3},
		{"certificate", "webhook", tlsSrv.URL + "/SECRET", "certificate is not trusted", 1},
		{"not tls", "webhook", strings.Replace(srv.URL, "http:", "https:", 1) + "/SECRET", "does not speak TLS", 1},
	} {
		r := alertRunner(t, 1, config.AlertTarget{Name: "ops", Type: c.typ, URL: c.url})
		var said []string
		var mu sync.Mutex
		r.OnDeliveryFailed = func(s Spec, d Delivery) { mu.Lock(); said = append(said, d.Failure(s.Name)); mu.Unlock() }
		r.RunNow(ctx, "jobs")
		d := waitDeliveries(t, r, 1)[0]
		if !strings.Contains(d.Error, c.want) || d.Tries != c.tries || strings.Contains(d.Error, "SECRET") || strings.Contains(d.Error, "127.0.0.1") {
			t.Errorf("%s: %+v", c.name, d)
		}
		time.Sleep(20 * time.Millisecond)
		mu.Lock()
		if len(said) != 1 || !strings.Contains(said[0], "was not delivered to ops: ") {
			t.Errorf("%s: said %q", c.name, said)
		}
		mu.Unlock()
	}
}

func TestSendTestAlert(t *testing.T) {
	quickRetries(t)
	h := &hook{codes: []int{403}}
	srv := httptest.NewServer(h)
	defer srv.Close()
	r := alertRunner(t, 1, config.AlertTarget{Name: "ops", Type: "webhook", URL: srv.URL})
	r.OnDeliveryFailed = func(Spec, Delivery) { t.Error("the person who asked for the test is told, nobody else") }
	ds, err := r.SendTest(ctx, "jobs")
	if err != nil || len(ds) != 1 || !ds[0].Test || !strings.Contains(ds[0].Error, "403") {
		t.Fatalf("%+v %v", ds, err)
	}
	if ds, _ = r.SendTest(ctx, "jobs"); ds[0].Error != "" || !strings.Contains(h.got[1], `"test":true`) {
		t.Errorf("%+v %q", ds, h.got)
	}
	if st := r.Status()[0]; st.Last != nil || !st.Since.IsZero() || len(st.Deliveries) != 1 {
		t.Errorf("a test is not a run or an alert: %+v", st)
	}
	if _, err := r.SendTest(ctx, "nope"); err == nil {
		t.Error("unknown schedule accepted")
	}
	if _, err := alertRunner(t, 1).SendTest(ctx, "jobs"); err == nil || !strings.Contains(err.Error(), "nowhere") {
		t.Errorf("%v", err)
	}
}

func TestNotifyFailureIsReported(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the test command is a POSIX shell line")
	}
	r := alertRunner(t, 1)
	sp := r.state["jobs"]
	sp.Notify = "echo SECRET >&2; exit 3"
	r.RunNow(ctx, "jobs")
	if d := waitDeliveries(t, r, 1)[0]; d.Target != NotifyTarget || d.Error != "exit status 3" {
		t.Errorf("%+v", d)
	}
}

func TestParseAlertTargets(t *testing.T) {
	conns := []config.Connection{{Name: "prod"}}
	mailTo := func(f func(*config.AlertTarget)) config.AlertTarget {
		x := config.AlertTarget{Name: "m", Type: "email", SMTP: "smtp.example.com:587", From: "manydb <a@example.com>", To: []string{"b@example.com"}}
		f(&x)
		return x
	}
	for want, x := range map[string]config.AlertTarget{
		"alert_target #1: needs a name":    {Type: "slack", URL: "https://x/SECRET"},
		"needs a type":                     {Name: "a"},
		`type "sms" is not`:                {Name: "a", Type: "sms"},
		"needs its URL":                    {Name: "a", Type: "slack"},
		"must start with https://":         {Name: "a", Type: "webhook", URL: "http://example.com/SECRET"},
		"not an https:// address":          {Name: "a", Type: "webhook", URL: "https://exa mple.com:SECRET/%zz"},
		"set only one of":                  {Name: "a", Type: "webhook", URL: "https://x/SECRET", Keychain: true},
		"takes only url":                   {Name: "a", Type: "webhook", URL: "https://x/SECRET", User: "u"},
		"the name is taken by":             {Name: NotifyTarget, Type: "slack", URL: "https://x/SECRET"},
		"needs smtp":                       mailTo(func(x *config.AlertTarget) { x.SMTP = "smtp.example.com" }),
		"only for a mail server on this":   mailTo(func(x *config.AlertTarget) { x.TLS = "none" }),
		`tls "off" is not`:                 mailTo(func(x *config.AlertTarget) { x.TLS = "off" }),
		"has a user but no password":       mailTo(func(x *config.AlertTarget) { x.User = "u" }),
		"has a password but no user":       mailTo(func(x *config.AlertTarget) { x.PasswordCmd = "echo x" }),
		"is not a mail address":            mailTo(func(x *config.AlertTarget) { x.From = "a@b\r\nBcc: x@y" }),
		`needs to = `:                      mailTo(func(x *config.AlertTarget) { x.To = nil }),
		"an email target takes smtp":       mailTo(func(x *config.AlertTarget) { x.URL = "https://x/SECRET" }),
		`schedule s: unknown alert target`: mailTo(func(x *config.AlertTarget) { x.Name = "other" }),
	} {
		_, err := Parse([]config.Schedule{{Name: "s", Connection: "prod", Query: "SELECT 1", Every: "1m", Targets: []string{"m"}}}, conns, []config.AlertTarget{x})
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("want %q, got %v", want, err)
		}
	}
}

func TestSecretsFromKeychainAndCommand(t *testing.T) {
	keyring.MockInit()
	kc := config.AlertTarget{Name: "ops", Type: "slack", Keychain: true}
	if _, err := kc.Secret(ctx); err == nil || !strings.Contains(err.Error(), `manydb -set-alert-secret "ops"`) {
		t.Errorf("%v", err)
	}
	if err := kc.StoreSecret("http://example.com/x"); err == nil {
		t.Error("stored a plain http URL")
	}
	if err := kc.StoreSecret("https://hooks.test/abc"); err != nil {
		t.Fatal(err)
	}
	if s, err := kc.Secret(ctx); err != nil || s != "https://hooks.test/abc" {
		t.Errorf("%q %v", s, err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	if s, err := (config.AlertTarget{Type: "slack", URLCmd: "echo https://hooks.test/cmd"}).Secret(ctx); err != nil || s != "https://hooks.test/cmd" {
		t.Errorf("%q %v", s, err)
	}
	for _, cmd := range []string{"false", "echo 'SECRET", "true"} {
		if _, err := (config.AlertTarget{Type: "slack", URLCmd: cmd}).Secret(ctx); err == nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("%s: %v", cmd, err)
		}
	}
	// what a command prints is checked like a URL in the file
	r := alertRunner(t, 1, config.AlertTarget{Name: "ops", Type: "webhook", URLCmd: "echo http://example.com/SECRET"})
	if ds, _ := r.SendTest(ctx, "jobs"); !strings.Contains(ds[0].Error, "must start with https://") {
		t.Errorf("%+v", ds)
	}
}

// fakeSMTP is a mail server on loopback. starttls and implicit pick how it encrypts; reject answers a verb with a code.
type fakeSMTP struct {
	cert              *tls.Certificate
	starttls, implict bool
	reject            map[string]string
	mu                sync.Mutex
	lines             []string // every command, prefixed with "tls " once encrypted
	data              string
	addr              string
}

func (f *fakeSMTP) start(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f.addr = ln.Addr().String()
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
}

func (f *fakeSMTP) serve(c net.Conn) {
	defer func() { c.Close() }()
	secure := f.implict
	cfg := &tls.Config{}
	if f.cert != nil {
		cfg.Certificates = []tls.Certificate{*f.cert}
	}
	if secure {
		c = tls.Server(c, cfg)
	}
	r := bufio.NewReader(c)
	say := func(s string) { io.WriteString(c, s+"\r\n") }
	say("220 fake ESMTP")
	for {
		l, err := r.ReadString('\n')
		if err != nil {
			return
		}
		l = strings.TrimSpace(l)
		f.mu.Lock()
		f.lines = append(f.lines, map[bool]string{true: "tls ", false: "plain "}[secure]+l)
		f.mu.Unlock()
		verb := strings.ToUpper(strings.Fields(l + " x")[0])
		if a := f.reject[verb]; a != "" {
			say(a)
			continue
		}
		switch verb {
		case "EHLO":
			say("250-fake")
			if f.starttls && !secure {
				say("250-STARTTLS")
			}
			say("250 AUTH PLAIN")
		case "STARTTLS":
			say("220 go")
			c = tls.Server(c, cfg)
			r, secure = bufio.NewReader(c), true
		case "AUTH":
			say("235 ok")
		case "DATA":
			say("354 go")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(l)
			}
			f.mu.Lock()
			f.data = b.String()
			f.mu.Unlock()
			say("250 queued")
		case "QUIT":
			say("221 bye")
			return
		default:
			say("250 ok")
		}
	}
}

func (f *fakeSMTP) log() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return strings.Join(f.lines, "\n")
}

func TestEmail(t *testing.T) {
	quickRetries(t)
	srv := httptest.NewUnstartedServer(nil) // for its certificate, which is valid for 127.0.0.1
	srv.StartTLS()
	defer srv.Close()
	cert := srv.TLS.Certificates[0]
	trust := srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	roots = trust
	defer func() { roots = nil }()

	target := func(f *fakeSMTP, mode string) config.AlertTarget {
		return config.AlertTarget{Name: "mail", Type: "email", SMTP: f.addr, TLS: mode, User: "me", Password: "s3cret", From: "manydb <a@example.com>", To: []string{"b@example.com", "Zoë <c@example.com>"}}
	}
	evil := "5\r\nBcc: victim@example.com\r\n.\r\nMAIL FROM:<x@y>\r\nünï"
	for mode, f := range map[string]*fakeSMTP{"starttls": {cert: &cert, starttls: true}, "tls": {cert: &cert, implict: true}, "none": {}} {
		f.start(t)
		r := alertRunner(t, evil, target(f, mode))
		r.RunNow(ctx, "jobs")
		if d := waitDeliveries(t, r, 1)[0]; d.Error != "" || d.Tries != 1 {
			t.Errorf("%s: %+v\n%s", mode, d, f.log())
			continue
		}
		log := f.log()
		auth := base64.StdEncoding.EncodeToString([]byte("\x00me\x00s3cret"))
		if !strings.Contains(log, "AUTH PLAIN "+auth) || mode != "none" && strings.Contains(log, "plain AUTH") || strings.Count(log, "MAIL FROM") != 1 || strings.Count(log, "RCPT TO") != 2 {
			t.Errorf("%s:\n%s", mode, log)
		}
		m, err := mail.ReadMessage(strings.NewReader(f.data))
		if err != nil {
			t.Fatal(err)
		}
		if len(m.Header["Bcc"]) != 0 || len(m.Header) != 9 {
			t.Errorf("headers %v", m.Header)
		}
		body, _ := io.ReadAll(quotedprintable.NewReader(m.Body))
		if !strings.Contains(string(body), "Bcc: victim@example.com") || !strings.Contains(string(body), "ünï") || !strings.Contains(string(body), "Schedule: jobs") {
			t.Errorf("body %q", body)
		}
		if to, err := m.Header.AddressList("To"); err != nil || len(to) != 2 || to[1].Name != "Zoë" {
			t.Errorf("to %v %v", to, err)
		}
	}
	// the subject carries the message on one line, whatever is in it
	text := string(mailText(&mail.Address{Address: "a@b.c"}, []*mail.Address{{Address: "d@e.f"}}, alertMsg{Message: "x\r\nBcc: v@w.x\u2028é\x00"}))
	m, err := mail.ReadMessage(strings.NewReader(text))
	if err != nil || m.Header.Get("Bcc") != "" {
		t.Fatalf("%v\n%s", err, text)
	}
	if s, _ := new(mime.WordDecoder).DecodeHeader(m.Header.Get("Subject")); !strings.HasPrefix(s, "manydb: x Bcc: v@w.x") {
		t.Errorf("subject %q", s)
	}

	send := func(f *fakeSMTP, mode string) Delivery {
		f.start(t)
		ds, err := alertRunner(t, 1, target(f, mode)).SendTest(ctx, "jobs")
		if err != nil {
			t.Fatal(err)
		}
		return ds[0]
	}
	stripped := &fakeSMTP{} // no STARTTLS offered: a downgrade must not get the password
	if d := send(stripped, ""); !strings.Contains(d.Error, "does not offer STARTTLS") || strings.Contains(stripped.log(), "AUTH") || strings.Contains(stripped.log(), "MAIL") || d.Tries != 1 {
		t.Errorf("%+v\n%s", d, stripped.log())
	}
	bad := &fakeSMTP{cert: &cert, starttls: true, reject: map[string]string{"AUTH": "535 5.7.8 no"}}
	if d := send(bad, "starttls"); d.Error != "the mail server refused the user name or password (535)" || d.Tries != 1 {
		t.Errorf("%+v", d)
	}
	busy := &fakeSMTP{cert: &cert, starttls: true, reject: map[string]string{"RCPT": "450 try later"}}
	if d := send(busy, "starttls"); !strings.Contains(d.Error, "recipient b@example.com: 450 try later") || d.Tries != 3 {
		t.Errorf("%+v", d)
	}
	roots = nil
	if d := send(&fakeSMTP{cert: &cert, starttls: true}, "starttls"); !strings.Contains(d.Error, "certificate is not trusted") || d.Tries != 1 {
		t.Errorf("%+v", d)
	}
}

func TestASilentServerTimesOut(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0") // accepts and never answers
	defer ln.Close()
	c, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	for _, x := range []config.AlertTarget{{Type: "webhook", URL: "http://" + ln.Addr().String()}, {Type: "email", SMTP: ln.Addr().String(), TLS: "none", From: "a@b.c", To: []string{"d@e.f"}}} {
		start := time.Now()
		if tries, err := sendRetry(c, x, alertMsg{}); err == nil || err.Error() != "timed out" || tries != 1 || time.Since(start) > 3*time.Second {
			t.Errorf("%s: %d tries, %v", x.Type, tries, err)
		}
	}
}
