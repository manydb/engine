package db

import (
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"

	"manydb/internal/config"
)

// A connection that does not open says why in the driver's words. This file adds one plain sentence about what to check,
// the same in both UIs. A sentence that may be wrong is worse than none: without a rule that fits there is no advice, and
// the UIs show the error alone.

type advised struct {
	error
	advice string
}

func (e advised) Unwrap() error { return e.error }

// Advise adds a sentence to an error that a driver knows more about than its text says.
func Advise(err error, advice string) error { return advised{err, advice} }

// AdviceOf is the sentence that goes with err, "" when there is none.
func AdviceOf(err error) string {
	var a advised
	errors.As(err, &a)
	return a.advice
}

// OpenFailed adds the advice to the error of a driver that could not open c.
func OpenFailed(c config.Connection, err error) error {
	if AdviceOf(err) != "" {
		return err
	}
	if s := openAdvice(c, err.Error()); s != "" {
		return advised{err, s}
	}
	return err
}

// TunnelFailed is OpenFailed for the way to the server: the SSH tunnel of c could not be opened.
func TunnelFailed(c config.Connection, err error) error {
	if c.SSH == nil {
		return err
	}
	if s := tunnelAdvice(c.SSH, err.Error()); s != "" {
		return advised{err, s}
	}
	return err
}

var (
	bootRe     = regexp.MustCompile(`(?s)(?:^|: )bootstrap(?: \((.*?)\)| (\S+))?: (.+)$`)
	slotsRe    = regexp.MustCompile(`too many (?:clients|connections)|53300|remaining connection slots|max_connections|error 1040\b`)
	refusedRe  = regexp.MustCompile(`connection refused|econnrefused|actively refused`)
	unknownRe  = regexp.MustCompile(`no such host|name resolution|getaddrinfo|server misbehaving`)
	noLoginRe  = regexp.MustCompile(`noauth|requires authentication`)
	loginRe    = regexp.MustCompile(`role "[^"]*" does not exist|password authentication failed|access denied for user|authentication failed|auth(?:entication)? error|login failed|wrongpass|wrong password|invalid password|incorrect username or password|invalid username|password are incorrect|401 unauthorized|sasl auth|28p01|error 1045\b`)
	noAccessRe = regexp.MustCompile(`error 1044\b|access denied for user .* to database|cannot open database`)
	noDBRe     = regexp.MustCompile(`database "?[^":]*"? does not exist|unknown database|no such database|3d000|db index is out of range|ora-12514|ora-12505`)
	otherRe    = regexp.MustCompile(`unknown message type|malformed packet|unexpected packet|packets out of order|wrong protocol`)
	noTLSRe    = regexp.MustCompile(`server refused tls connection|does not support (?:ssl|tls)|tls requested but server does not support tls`)
	certRe     = regexp.MustCompile(`x509|failed to verify certificate|certificate verify failed`)
	tlsRe      = regexp.MustCompile(`\b(?:ssl|tls)\b|certificate`)
	eofRe      = regexp.MustCompile(`\beof\b|connection reset by peer|closed unexpectedly by the other side`)
	timeoutRe  = regexp.MustCompile(`(?:^|[^_])timeout|timed out|deadline exceeded`) // not lock_timeout, the name of a setting
	rightsRe   = regexp.MustCompile(`permission denied|not permitted|insufficient privilege|not authorized`)
)

func openAdvice(c config.Connection, full string) string {
	// The server answered and a statement of the connection failed: the statement and the reason can hold any word below.
	if m := bootRe.FindStringSubmatch(full); m != nil {
		stmt := m[1] + m[2]
		if stmt != "" {
			stmt = ": " + stmt
		}
		return "A bootstrap statement of this connection failed" + stmt + ". The reason: " + strings.TrimSuffix(strings.TrimSpace(m[3]), ".") + ". Correct it in connections.toml, then try again."
	}
	if config.FileBased(c.Driver) { // no server, and the errors name the file
		return ""
	}
	t := strings.ToLower(full)
	at, usual := "that address", ""
	if c.Host != "" && !strings.Contains(c.Host, "/") && c.EffectivePort() != 0 {
		at = net.JoinHostPort(c.Host, strconv.Itoa(c.EffectivePort()))
	}
	if d := config.DefaultPort(c.Driver); d != 0 && d != c.EffectivePort() {
		usual = fmt.Sprintf(" (%d is the usual port)", d)
	}
	switch {
	case c.SSH != nil && strings.Contains(t, "ssh: rejected: administratively prohibited"):
		return "The SSH server does not allow a tunnel to " + at + "."
	case c.SSH != nil && strings.Contains(t, "ssh: rejected"):
		return "The SSH server could not reach " + at + ". The host and port are looked up from there: check them, and that the database server is running."
	case strings.Contains(t, "socks connect") && strings.Contains(t, "->") && strings.Contains(t, ": dial tcp"):
		return "The SOCKS proxy " + c.SocksProxy + " could not be reached. Check its host and port."
	case strings.Contains(t, "socks connect"):
		return "The SOCKS proxy could not reach " + at + ". Check the host and port, and that the database server is running."
	case slotsRe.MatchString(t): // first: the text can carry words of the TLS and login lines below
		return `The server has no free connections right now ("too many clients"). Close other connections to it, or raise its max_connections, then try again.`
	case refusedRe.MatchString(t):
		return "Nothing answered at " + at + ". Check that the database server is running, and that the host and port are right" + usual + "."
	case unknownRe.MatchString(t):
		return "That host name could not be found. Check the spelling of the host."
	case strings.Contains(t, "no pg_hba.conf entry"):
		return "The server does not let this user open this database from here (its pg_hba.conf). Ask whoever runs the database."
	case noLoginRe.MatchString(t) && c.Password == "":
		return "The server asks for a login, and this connection has no password."
	case noAccessRe.MatchString(t):
		return "The login was accepted, but this user may not open that database, or there is no database of that name."
	case noLoginRe.MatchString(t), loginRe.MatchString(t):
		if c.Driver == config.Mongo {
			return "The user name or password was not accepted. Check them, and the option authSource: the database that the user was created in."
		}
		return "The user name or password was not accepted. Check them, or ask whoever runs the database."
	case noDBRe.MatchString(t):
		return "That database does not exist on the server. Check the database name."
	case otherRe.MatchString(t):
		return "What answers at " + at + " is not the kind of server this connection is for. Check the driver and the port" + usual + "."
	case noTLSRe.MatchString(t):
		return "The server does not offer TLS, and the SSL mode of this connection asks for it. Check the port and the SSL mode."
	case strings.Contains(t, "does not look like a tls handshake"):
		return "What answers at " + at + " does not speak TLS. Check the port and the SSL mode of this connection."
	case certRe.MatchString(t):
		return "The certificate of the server could not be verified. Check the CA certificate and the SSL mode of this connection."
	case eofRe.MatchString(t):
		return "Something answered at " + at + " and closed the connection at once. Check the driver, the port" + usual + " and the SSL mode."
	case timeoutRe.MatchString(t):
		return "The server did not answer in time. Check the host and port" + usual + ", and that the network or VPN is up."
	case tlsRe.MatchString(t):
		return "The secure connection could not be set up. Check the SSL settings of this connection."
	case rightsRe.MatchString(t):
		return "The login was accepted, but this user is not allowed to do that on the server."
	}
	return ""
}

func tunnelAdvice(s *config.SSH, full string) string {
	t, who := strings.ToLower(full), "the SSH server "+s.Host
	if strings.HasPrefix(t, "proxy jump ") {
		who = "the SSH jump host"
	}
	switch {
	case strings.Contains(t, "run `"): // it says itself what to do
		return ""
	case strings.Contains(t, "ssh: rejected"):
		return "The SSH jump host could not reach the SSH server " + s.Host + ". Check its host and port."
	case strings.Contains(t, "unable to authenticate"):
		return "The login on " + who + " was not accepted. Check the SSH user, key and password."
	case strings.Contains(t, "key mismatch"):
		return "The key of " + who + " is not the one in ~/.ssh/known_hosts. Find out why it changed before you connect."
	case refusedRe.MatchString(t):
		return "Nothing answered at " + who + ". Check the SSH host and port."
	case unknownRe.MatchString(t):
		return "The host name of " + who + " could not be found. Check its spelling."
	case timeoutRe.MatchString(t), strings.Contains(t, "use of closed network connection"):
		return "No answer in time from " + who + ". Check the SSH host and port, and that the network or VPN is up."
	}
	return ""
}
