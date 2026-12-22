package schedule

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/quotedprintable"
	"net"
	"net/http"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"

	"manydb/internal/config"
)

// NotifyTarget is the name a schedule's notify command has among its deliveries.
const NotifyTarget = "notify command"

// Delivery is the latest attempt to send a schedule's alert to one target.
type Delivery struct {
	Target string    `json:"target"`
	Time   time.Time `json:"time"`
	Test   bool      `json:"test,omitempty"`  // asked for by the user, not an alert
	Error  string    `json:"error,omitempty"` // "" = delivered
	Tries  int       `json:"tries"`
}

// alertMsg is what a target is told. The value comes from the database, already masked by the connection.
type alertMsg struct {
	Schedule   string    `json:"schedule"`
	Connection string    `json:"connection"`
	Condition  string    `json:"alert"`
	Value      string    `json:"value"`
	Rows       int       `json:"rows"`
	Message    string    `json:"message"`
	Time       time.Time `json:"time"`
	Test       bool      `json:"test"`
}

const tryTimeout = 10 * time.Second // one attempt, connecting included

var (
	retryWaits = []time.Duration{time.Second, 4 * time.Second} // so three attempts in all
	roots      *x509.CertPool                                  // nil = the system's; the tests trust their own server
)

// permanent marks a failure that another attempt cannot fix.
type permanent struct{ error }

// outlets are what an alert of s goes to, in order: the notify command, then the targets.
func (s Spec) outlets() (names []string, send []func(context.Context, alertMsg) (tries int, err error)) {
	if strings.TrimSpace(s.Notify) != "" {
		names = append(names, NotifyTarget)
		send = append(send, func(ctx context.Context, m alertMsg) (int, error) { return 1, notify(ctx, s, m) })
	}
	for _, t := range s.Targets {
		names = append(names, t.Name)
		send = append(send, func(ctx context.Context, m alertMsg) (int, error) { return sendRetry(ctx, t, m) })
	}
	return names, send
}

// Outlets names what an alert of s goes to.
func (s Spec) Outlets() []string { names, _ := s.outlets(); return names }

// deliver sends m to every outlet of s, records each outcome and returns them in order.
func (r *Runner) deliver(ctx context.Context, s Spec, m alertMsg) []Delivery {
	names, send := s.outlets()
	out := make([]Delivery, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func() {
			defer wg.Done()
			d := Delivery{Target: name, Test: m.Test}
			var err error
			if d.Tries, err = send[i](ctx, m); err != nil {
				d.Error = err.Error()
			}
			d.Time = r.now()
			out[i] = d
		}()
	}
	wg.Wait()
	r.mu.Lock()
	if r.delivered[s.Name] == nil {
		r.delivered[s.Name] = map[string]Delivery{}
	}
	for _, d := range out {
		r.delivered[s.Name][d.Target] = d
	}
	failed := r.OnDeliveryFailed
	r.mu.Unlock()
	for _, d := range out {
		r.appendLog(deliveryLine{Schedule: s.Name, Delivery: &d})
		if d.Error != "" && !m.Test && failed != nil {
			failed(s, d)
		}
	}
	return out
}

// SendTest sends a test alert to everything the schedule's alerts go to. Only a person asking for it calls this.
func (r *Runner) SendTest(ctx context.Context, name string) ([]Delivery, error) {
	r.mu.Lock()
	st := r.state[name]
	r.mu.Unlock()
	if st == nil {
		return nil, fmt.Errorf("no schedule named %q", name)
	}
	if len(st.Spec.Outlets()) == 0 {
		return nil, fmt.Errorf("schedule %q sends its alerts nowhere: add targets or notify to it", name)
	}
	return r.deliver(ctx, st.Spec, alertMsg{Schedule: name, Connection: st.Connection, Condition: st.Rule.Text, Test: true, Time: r.now(),
		Message: "Test alert from manydb for schedule " + name + ": alerts arrive here"}), nil
}

// Failure is the one-line text of a delivery that failed.
func (d Delivery) Failure(schedule string) string {
	return fmt.Sprintf("Schedule %s: the alert was not delivered to %s: %s", schedule, d.Target, d.Error)
}

// sendRetry tries a few times over a few seconds.
// shortcut: an alert that still failed is not kept for later; the failure is shown instead.
func sendRetry(ctx context.Context, t config.AlertTarget, m alertMsg) (tries int, err error) {
	secret, err := t.Secret(ctx)
	if err != nil {
		return 0, err
	}
	for {
		tries++
		tctx, cancel := context.WithTimeout(ctx, tryTimeout)
		if t.Type == config.TargetEmail {
			err = sendMail(tctx, t, secret, m)
		} else {
			err = post(tctx, t, secret, m)
		}
		cancel()
		var p permanent
		if err == nil || errors.As(err, &p) || tries > len(retryWaits) {
			return tries, err
		}
		select {
		case <-ctx.Done():
			return tries, err
		case <-time.After(retryWaits[tries-1]):
		}
	}
}

func tlsConfig(host string) *tls.Config {
	return &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12, RootCAs: roots}
}

// slackErrors are the answers of Slack worth repeating. Nothing else of a response is shown: it could echo the URL.
var slackErrors = map[string]bool{"invalid_payload": true, "no_service": true, "no_active_hooks": true, "no_team": true, "invalid_token": true,
	"channel_not_found": true, "channel_is_archived": true, "action_prohibited": true, "posting_to_general_channel_denied": true}

func post(ctx context.Context, t config.AlertTarget, url string, m alertMsg) error {
	if err := config.CheckWebhookURL(url); err != nil {
		return permanent{err}
	}
	var payload any = m
	if t.Type == config.TargetSlack { // & < > are Slack's markup: a value must not mention a channel or make a link
		payload = map[string]string{"text": strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(m.Message)}
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return permanent{err}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return permanent{errors.New("the URL is not valid")}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "manydb")
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.DisableKeepAlives = true
	tr.TLSClientConfig = tlsConfig("")
	// a redirect is not followed: it could lead to plain http or to another host
	client := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return netError(err)
	}
	defer resp.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode/100 == 2 {
		return nil
	}
	text := fmt.Sprintf("the server answered %d %s", resp.StatusCode, http.StatusText(resp.StatusCode))
	if a := strings.TrimSpace(string(answer)); t.Type == config.TargetSlack && slackErrors[a] {
		text += " (" + a + ")"
	}
	if resp.StatusCode/100 == 3 {
		text += ": redirects are not followed, use the final URL"
	}
	if resp.StatusCode/100 == 5 || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusRequestTimeout {
		return errors.New(text)
	}
	return permanent{errors.New(text)}
}

// netError says what went wrong without the text of err, which carries the URL or the host.
func netError(err error) error {
	var (
		dns  *net.DNSError
		cert *tls.CertificateVerificationError
		rec  tls.RecordHeaderError
		ne   net.Error
	)
	switch {
	case errors.As(err, &cert):
		return permanent{errors.New("the server's TLS certificate is not trusted or is for another host")}
	case errors.As(err, &rec) || errors.Is(err, http.ErrSchemeMismatch):
		return permanent{errors.New("the server does not speak TLS on that port")}
	case errors.Is(err, context.DeadlineExceeded) || errors.As(err, &ne) && ne.Timeout():
		return errors.New("timed out")
	case errors.As(err, &dns):
		return errors.New("the host name was not found")
	case errors.Is(err, syscall.ECONNREFUSED):
		return errors.New("connection refused")
	}
	return errors.New("the connection failed")
}

// sendMail sends m over SMTP. The connection is encrypted before anything else is said, unless the server is this machine.
func sendMail(ctx context.Context, t config.AlertTarget, password string, m alertMsg) error {
	host, _, err := net.SplitHostPort(t.SMTP)
	if err != nil {
		return permanent{errors.New("smtp is not host:port")}
	}
	if t.TLS == "none" && !config.IsLoopbackHost(host) {
		return permanent{errors.New("refusing to send mail unencrypted to another machine")}
	}
	from, err := mail.ParseAddress(t.From)
	if err != nil {
		return permanent{errors.New("from is not a mail address")}
	}
	var to []*mail.Address
	for _, a := range t.To {
		x, err := mail.ParseAddress(a)
		if err != nil {
			return permanent{errors.New("to is not a mail address")}
		}
		to = append(to, x)
	}
	conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", t.SMTP)
	if err != nil {
		return netError(err)
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	}
	if t.TLS == "tls" {
		tc := tls.Client(conn, tlsConfig(host))
		if err := tc.HandshakeContext(ctx); err != nil {
			return netError(err)
		}
		conn = tc
	}
	c, err := smtp.NewClient(conn, host)
	if err != nil {
		return smtpError("greeting", err)
	}
	defer c.Close()
	if t.TLS == "" || t.TLS == "starttls" {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return permanent{errors.New("the mail server does not offer STARTTLS (tls = \"tls\" is for port 465); nothing was sent")}
		}
		if err := c.StartTLS(tlsConfig(host)); err != nil {
			return smtpError("STARTTLS", err)
		}
	}
	if t.User != "" {
		// shortcut: PLAIN only (what net/smtp has), no LOGIN or OAuth.
		// PlainAuth itself refuses a connection that is neither encrypted nor to this machine
		if err := c.Auth(smtp.PlainAuth("", t.User, password, host)); err != nil {
			var te *textproto.Error
			switch {
			case errors.As(err, &te) && te.Code/100 == 5:
				return permanent{fmt.Errorf("the mail server refused the user name or password (%d)", te.Code)}
			case errors.As(err, &te):
				return fmt.Errorf("the mail server could not check the login now (%d)", te.Code)
			}
			return permanent{errors.New("the mail server takes no PLAIN login on this connection")}
		}
	}
	if err := c.Mail(from.Address); err != nil {
		return smtpError("sender", err)
	}
	for _, a := range to {
		if err := c.Rcpt(a.Address); err != nil {
			return smtpError("recipient "+a.Address, err)
		}
	}
	w, err := c.Data()
	if err != nil {
		return smtpError("message", err)
	}
	if _, err := w.Write(mailText(from, to, m)); err != nil {
		return smtpError("message", err)
	}
	if err := w.Close(); err != nil {
		return smtpError("message", err)
	}
	c.Quit() // the message is accepted already
	return nil
}

func smtpError(step string, err error) error {
	var te *textproto.Error
	if !errors.As(err, &te) {
		return netError(err)
	}
	e := fmt.Errorf("the mail server refused the %s: %d %s", step, te.Code, clip(oneLine(te.Msg), 120))
	if te.Code/100 == 5 {
		return permanent{e}
	}
	return e
}

// oneLine turns line breaks and other control characters into spaces, so text cannot start a header of its own.
func oneLine(s string) string {
	return strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, s)), " ")
}

func mailText(from *mail.Address, to []*mail.Address, m alertMsg) []byte {
	var b bytes.Buffer
	names := make([]string, len(to))
	for i, a := range to {
		names[i] = a.String()
	}
	id := make([]byte, 12)
	rand.Read(id)
	for _, h := range [][2]string{
		{"From", from.String()}, {"To", strings.Join(names, ",\r\n ")},
		{"Subject", mime.QEncoding.Encode("utf-8", clip(oneLine("manydb: "+m.Message), 200))},
		{"Date", m.Time.Format(time.RFC1123Z)},
		{"Message-ID", "<" + hex.EncodeToString(id) + from.Address[strings.LastIndex(from.Address, "@"):] + ">"},
		{"Auto-Submitted", "auto-generated"},
		{"MIME-Version", "1.0"}, {"Content-Type", "text/plain; charset=utf-8"}, {"Content-Transfer-Encoding", "quoted-printable"},
	} {
		b.WriteString(h[0] + ": " + h[1] + "\r\n")
	}
	b.WriteString("\r\n")
	q := quotedprintable.NewWriter(&b)
	fmt.Fprintf(q, "%s\n\nSchedule: %s\nConnection: %s\n", m.Message, m.Schedule, m.Connection)
	if !m.Test {
		fmt.Fprintf(q, "Alert when: %s\nValue: %s\nRows: %s\n", m.Condition, m.Value, strconv.Itoa(m.Rows))
	}
	fmt.Fprintf(q, "Time: %s\n", m.Time.Format("2006-01-02 15:04:05 MST"))
	q.Close()
	return b.Bytes()
}
