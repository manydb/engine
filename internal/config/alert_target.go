package config

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"strings"

	"github.com/zalando/go-keyring"
)

// The kinds of AlertTarget.
const (
	TargetSlack   = "slack"
	TargetWebhook = "webhook"
	TargetEmail   = "email"
)

// AlertTarget is one [[alert_target]]: a place the alerts of scheduled queries are sent. Its secret (the URL of a
// slack or webhook target, the SMTP password of an email one) is in the OS keychain (Keychain), printed by a command,
// or in the file.
type AlertTarget struct {
	Name     string `toml:"name"`
	Type     string `toml:"type"` // slack | webhook | email
	Keychain bool   `toml:"keychain,omitempty"`

	URL    string `toml:"url,omitempty"`
	URLCmd string `toml:"url_cmd,omitempty"`

	SMTP        string   `toml:"smtp,omitempty"` // host:port
	TLS         string   `toml:"tls,omitempty"`  // starttls (default) | tls | none (loopback only)
	User        string   `toml:"user,omitempty"` // "" = the server wants no login
	Password    string   `toml:"password,omitempty"`
	PasswordCmd string   `toml:"password_cmd,omitempty"`
	From        string   `toml:"from,omitempty"`
	To          []string `toml:"to,omitempty"`
}

const alertKeychainService = "manydb alert targets"

// SecretName says what the target's secret is.
func (t AlertTarget) SecretName() string {
	if t.Type == TargetEmail {
		return "SMTP password"
	}
	return "Webhook URL"
}

// Validate reports the first thing wrong with t. Like every error about a target, it never quotes the URL.
func (t AlertTarget) Validate() error {
	sources := 0
	for _, set := range []bool{t.Keychain, t.URL != "" || t.Password != "", t.URLCmd != "" || t.PasswordCmd != ""} {
		if set {
			sources++
		}
	}
	if sources > 1 {
		return errors.New("set only one of keychain, the secret itself and the command that prints it")
	}
	switch t.Type {
	case TargetSlack, TargetWebhook:
		if t.SMTP != "" || t.TLS != "" || t.User != "" || t.Password != "" || t.PasswordCmd != "" || t.From != "" || len(t.To) > 0 {
			return fmt.Errorf("a %s target takes only url, url_cmd or keychain", t.Type)
		}
		if sources == 0 {
			return errors.New("needs its URL: url_cmd (a command that prints it), keychain = true (then manydb -set-alert-secret) or url")
		}
		if t.URL != "" {
			return CheckWebhookURL(t.URL)
		}
		return nil
	case TargetEmail:
	case "":
		return errors.New("needs a type: slack, webhook or email")
	default:
		return fmt.Errorf("type %q is not slack, webhook or email", t.Type)
	}
	if t.URL != "" || t.URLCmd != "" {
		return errors.New("an email target takes smtp, not a url")
	}
	host, port, err := net.SplitHostPort(t.SMTP)
	if err != nil || host == "" || port == "" {
		return errors.New("needs smtp = \"host:port\" (for example \"smtp.example.com:587\")")
	}
	switch t.TLS {
	case "", "starttls", "tls":
	case "none":
		if !IsLoopbackHost(host) {
			return errors.New("tls = \"none\" is only for a mail server on this machine: use starttls or tls")
		}
	default:
		return fmt.Errorf("tls %q is not starttls, tls or none", t.TLS)
	}
	if t.User != "" && sources == 0 {
		return errors.New("has a user but no password: use password_cmd, keychain = true (then manydb -set-alert-secret) or password")
	}
	if t.User == "" && sources > 0 {
		return errors.New("has a password but no user")
	}
	if _, err := mail.ParseAddress(t.From); err != nil {
		return fmt.Errorf("from %q is not a mail address", t.From)
	}
	if len(t.To) == 0 {
		return errors.New("needs to = [\"someone@example.com\"]")
	}
	for _, a := range t.To {
		if _, err := mail.ParseAddress(a); err != nil {
			return fmt.Errorf("to %q is not a mail address", a)
		}
	}
	return nil
}

// CheckWebhookURL accepts https, and http only to this machine: whoever has the URL can post to it.
func CheckWebhookURL(raw string) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil || u.Hostname() == "" || u.Scheme != "https" && u.Scheme != "http":
		return errors.New("the URL is not an https:// address")
	case u.Scheme == "http" && !IsLoopbackHost(u.Hostname()):
		return errors.New("the URL must start with https:// (http is only for this machine)")
	}
	return nil
}

// IsLoopbackHost reports whether host names this machine: localhost or a loopback address.
func IsLoopbackHost(host string) bool {
	ip := net.ParseIP(host)
	return strings.EqualFold(host, "localhost") || ip != nil && ip.IsLoopback()
}

// Secret returns the target's URL or SMTP password from wherever it is kept ("" for a mail server without a login).
func (t AlertTarget) Secret(ctx context.Context) (string, error) {
	s, command := t.URL, t.URLCmd
	if t.Type == TargetEmail {
		s, command = t.Password, t.PasswordCmd
	}
	what := strings.ToLower(t.SecretName()[:1]) + t.SecretName()[1:]
	switch {
	case t.Keychain:
		v, err := keychainGet(ctx, alertKeychainService, t.Name)
		if errors.Is(err, keyring.ErrNotFound) {
			return "", fmt.Errorf("the %s is not in this machine's keychain: run manydb -set-alert-secret %q", what, t.Name)
		}
		if err != nil {
			return "", fmt.Errorf("keychain: %w", err)
		}
		s = v
	case command != "":
		argv, err := splitCommand(command)
		if err != nil {
			return "", errors.New("the command for the " + what + " is empty or has an unbalanced quote") // err quotes the command
		}
		if s, err = runSecretCmd(ctx, argv); err != nil {
			return "", fmt.Errorf("the command for the %s failed: %w", what, err)
		}
	default:
		return s, nil
	}
	if strings.TrimSpace(s) == "" {
		return "", errors.New("the " + what + " is empty")
	}
	return s, nil
}

// StoreSecret keeps the target's secret in the OS keychain, where Keychain = true reads it.
func (t AlertTarget) StoreSecret(secret string) error {
	if strings.TrimSpace(secret) == "" {
		return errors.New("nothing was entered; nothing was saved")
	}
	if t.Type != TargetEmail {
		if err := CheckWebhookURL(secret); err != nil {
			return fmt.Errorf("%w; nothing was saved", err)
		}
	}
	if err := keyring.Set(alertKeychainService, t.Name, secret); err != nil {
		return fmt.Errorf("the secret could not be saved in the keychain (use url_cmd or password_cmd instead): %w", err)
	}
	return nil
}
