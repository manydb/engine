package bigquery

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"webtuidb/internal/config"
)

const scope = "https://www.googleapis.com/auth/bigquery"

// tokenSource answers a bearer token ("" = send no Authorization header, for the emulator).
type tokenSource interface {
	Token(ctx context.Context, hc *http.Client) (string, error)
}

type staticToken string

func (t staticToken) Token(context.Context, *http.Client) (string, error) { return string(t), nil }

// credentials is a Google credentials file: a service account key or the user file gcloud writes.
type credentials struct {
	Type         string `json:"type"`
	ClientEmail  string `json:"client_email"`
	PrivateKey   string `json:"private_key"`
	PrivateKeyID string `json:"private_key_id"`
	TokenURI     string `json:"token_uri"`
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
	RefreshToken string `json:"refresh_token"`
}

// fileToken exchanges a credentials file for access tokens and caches each until shortly before it expires.
type fileToken struct {
	creds credentials
	now   func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

// source picks how a connection authenticates: the password field as a ready access token (password_cmd =
// "gcloud auth print-access-token" keeps it fresh per connect), else a credentials file (options.credentials,
// $GOOGLE_APPLICATION_CREDENTIALS, gcloud's application default file), else nothing when a custom host
// (the emulator) is set.
func source(c config.Connection) (tokenSource, error) {
	if c.Password != "" {
		return staticToken(c.Password), nil
	}
	path := c.Options["credentials"]
	explicit := path != ""
	if path == "" {
		path = os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")
		explicit = path != ""
	}
	if path == "" {
		if home, err := os.UserHomeDir(); err == nil {
			path = filepath.Join(home, ".config", "gcloud", "application_default_credentials.json")
		}
	}
	raw, err := os.ReadFile(expand(path))
	if err != nil {
		if !explicit && strings.TrimSpace(c.Host) != "" {
			return staticToken(""), nil // a local emulator checks nothing
		}
		if explicit {
			return nil, fmt.Errorf("credentials file: %w", err)
		}
		return nil, errors.New("no Google credentials: set the password to an access token (or password_cmd = \"gcloud auth print-access-token\"), options.credentials to a key file, or run gcloud auth application-default login")
	}
	var cr credentials
	if err := json.Unmarshal(raw, &cr); err != nil {
		return nil, fmt.Errorf("credentials file %s: not JSON", path)
	}
	switch cr.Type {
	case "service_account":
		if cr.ClientEmail == "" || cr.PrivateKey == "" {
			return nil, fmt.Errorf("credentials file %s: a service account key needs client_email and private_key", path)
		}
	case "authorized_user":
		if cr.RefreshToken == "" || cr.ClientID == "" {
			return nil, fmt.Errorf("credentials file %s: a user credential needs client_id and refresh_token", path)
		}
	default:
		return nil, fmt.Errorf("credentials file %s: type %q is not supported (want service_account or authorized_user)", path, cr.Type)
	}
	if cr.TokenURI == "" {
		cr.TokenURI = "https://oauth2.googleapis.com/token"
	}
	return &fileToken{creds: cr, now: time.Now}, nil
}

func expand(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

func (f *fileToken) Token(ctx context.Context, hc *http.Client) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.token != "" && f.now().Before(f.expires.Add(-time.Minute)) {
		return f.token, nil
	}
	form := url.Values{}
	if f.creds.Type == "service_account" {
		jwt, err := signJWT(f.creds, f.now())
		if err != nil {
			return "", err
		}
		form.Set("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer")
		form.Set("assertion", jwt)
	} else {
		form.Set("grant_type", "refresh_token")
		form.Set("refresh_token", f.creds.RefreshToken)
		form.Set("client_id", f.creds.ClientID)
		form.Set("client_secret", f.creds.ClientSecret)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, f.creds.TokenURI, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := hc.Do(req)
	if err != nil {
		return "", fmt.Errorf("google token: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var out struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error"`
		Description string `json:"error_description"`
	}
	json.Unmarshal(body, &out)
	if resp.StatusCode != http.StatusOK || out.AccessToken == "" {
		msg := strings.TrimSpace(out.Error + " " + out.Description)
		if msg == "" {
			msg = resp.Status
		}
		return "", fmt.Errorf("google token: %s", msg)
	}
	if out.ExpiresIn <= 0 {
		out.ExpiresIn = 3600
	}
	f.token, f.expires = out.AccessToken, f.now().Add(time.Duration(out.ExpiresIn)*time.Second)
	return f.token, nil
}

// signJWT builds the RS256 assertion of the service-account flow.
func signJWT(c credentials, now time.Time) (string, error) {
	block, _ := pem.Decode([]byte(c.PrivateKey))
	if block == nil {
		return "", errors.New("service account key: private_key is not PEM")
	}
	var key *rsa.PrivateKey
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rk, ok := k.(*rsa.PrivateKey)
		if !ok {
			return "", errors.New("service account key: not an RSA key")
		}
		key = rk
	} else if rk, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		key = rk
	} else {
		return "", errors.New("service account key: private_key cannot be parsed")
	}
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	head := map[string]string{"alg": "RS256", "typ": "JWT"}
	if c.PrivateKeyID != "" {
		head["kid"] = c.PrivateKeyID
	}
	claims := map[string]any{"iss": c.ClientEmail, "scope": scope, "aud": c.TokenURI, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
	unsigned := enc(head) + "." + enc(claims)
	sum := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", fmt.Errorf("service account key: %w", err)
	}
	return unsigned + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}
