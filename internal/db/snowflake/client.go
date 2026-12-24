// Package snowflake is the Snowflake driver. It talks to the SQL API (/api/v2/statements) with net/http, so the
// binary carries no Snowflake client. Authentication is a token in the password field (a programmatic access
// token or an OAuth token) or a key pair (ssl_key = the private key file).
package snowflake

import (
	"bytes"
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
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"manydb/internal/db"
	"manydb/internal/db/httpapi"
	"manydb/internal/db/sqlbase"
)

type client struct {
	base      string // https://account.snowflakecomputing.com
	hc        *http.Client
	token     func() (tok, kind string, err error)
	warehouse string
	role      string
	database  func() string
	schema    func() string
}

type rowType struct {
	Name  string `json:"name"`
	Type  string `json:"type"`
	Scale *int   `json:"scale"`
}

type response struct {
	Code     string   `json:"code"`
	Message  string   `json:"message"`
	Handle   string   `json:"statementHandle"`
	Handles  []string `json:"statementHandles"`
	MetaData struct {
		RowType    []rowType `json:"rowType"`
		Partitions []struct {
			RowCount int `json:"rowCount"`
		} `json:"partitionInfo"`
	} `json:"resultSetMetaData"`
	Data  [][]*string `json:"data"`
	Stats *struct {
		Inserted int64 `json:"numRowsInserted"`
		Updated  int64 `json:"numRowsUpdated"`
		Deleted  int64 `json:"numRowsDeleted"`
	} `json:"stats"`
}

// do sends one request; status is the HTTP status of a decoded answer (200, 202, 408, 422, 429).
func (c *client) do(ctx context.Context, method, path string, body any) (*response, int, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, rd)
	if err != nil {
		return nil, 0, err
	}
	tok, kind, err := c.token()
	if err != nil {
		return nil, 0, refusal{err}
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if kind != "" {
		req.Header.Set("X-Snowflake-Authorization-Token-Type", kind)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "manydb/1.0")
	resp, err := c.hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, 0, fmt.Errorf("snowflake: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 512<<20))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("snowflake: %w", err)
	}
	var out response
	if jerr := json.Unmarshal(raw, &out); jerr != nil {
		if resp.StatusCode >= 300 {
			return nil, resp.StatusCode, fmt.Errorf("snowflake: %s", resp.Status)
		}
		return nil, resp.StatusCode, fmt.Errorf("snowflake: unexpected answer: %w", jerr)
	}
	switch resp.StatusCode {
	case http.StatusOK, http.StatusAccepted, http.StatusTooManyRequests:
		return &out, resp.StatusCode, nil
	}
	if out.Message == "" {
		out.Message = resp.Status
	}
	if resp.StatusCode >= 500 {
		return &out, resp.StatusCode, errors.New(out.Message)
	}
	return &out, resp.StatusCode, refusal{errors.New(out.Message)}
}

func lit(v any) string {
	return sqlbase.Lit(v, true, func(b []byte) string { return fmt.Sprintf("TO_BINARY('%x', 'HEX')", b) })
}

// submit runs one request body's statement and waits for it: 202 and 429 are polled, a cancelled context cancels
// the statement on the server.
func (c *client) submit(ctx context.Context, statement string, count string) (*response, error) {
	body := map[string]any{"statement": statement, "timeout": 0}
	for k, v := range map[string]string{"database": c.database(), "schema": c.schema(), "warehouse": c.warehouse, "role": c.role} {
		if v != "" {
			body[k] = v
		}
	}
	if count != "" {
		body["parameters"] = map[string]string{"MULTI_STATEMENT_COUNT": count}
	}
	res, status, err := c.do(ctx, http.MethodPost, "/api/v2/statements", body)
	wait := 200 * time.Millisecond
	for err == nil && status != http.StatusOK {
		if res.Handle == "" && status == http.StatusAccepted {
			return nil, errors.New("snowflake: the statement is running but no handle came back")
		}
		select {
		case <-ctx.Done():
			c.cancel(res.Handle)
			return nil, ctx.Err()
		case <-time.After(wait):
		}
		if wait < 3*time.Second {
			wait *= 2
		}
		handle := res.Handle
		if status == http.StatusTooManyRequests && handle == "" { // the submit itself was throttled: send it again
			res, status, err = c.do(ctx, http.MethodPost, "/api/v2/statements", body)
			continue
		}
		res, status, err = c.do(ctx, http.MethodGet, "/api/v2/statements/"+url.PathEscape(handle), nil)
		if res != nil && res.Handle == "" {
			res.Handle = handle
		}
		if err != nil && ctx.Err() != nil {
			c.cancel(handle)
		}
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

func (c *client) cancel(handle string) {
	if handle == "" {
		return
	}
	ctx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	c.do(ctx, http.MethodPost, "/api/v2/statements/"+url.PathEscape(handle)+"/cancel", map[string]any{})
}

func (c *client) Query(ctx context.Context, text string, args []any, limit int) (*db.Result, error) {
	text, err := sqlbase.Inline(text, args, dialect.Param, lit)
	if err != nil {
		return nil, err
	}
	run, isRows := strings.TrimRight(strings.TrimSpace(text), "; \t\r\n"), sqlbase.RowStatement("snowflake", text)
	if w, ok := db.PageStatement("snowflake", run, limit+1, 0); ok && limit > 0 {
		run = w // let the warehouse stop instead of sending every partition
	}
	res, err := c.submit(ctx, run, "")
	if err != nil {
		return nil, err
	}
	// a block answers with the value or the table that it returns, which is data like any other and may have to be masked
	isRows = isRows || len(res.MetaData.RowType) > 0 && db.Compound("snowflake", text)
	out := &db.Result{}
	if !isRows {
		switch {
		case res.Stats != nil:
			out.Affected = res.Stats.Inserted + res.Stats.Updated + res.Stats.Deleted
		case len(res.Data) == 1 && strings.HasPrefix(strings.ToLower(first(res.MetaData.RowType)), "number of rows"):
			for _, v := range res.Data[0] { // "number of rows updated", "number of multi-joined rows updated"
				if v != nil {
					n, _ := strconv.ParseInt(*v, 10, 64)
					out.Affected += n
					break
				}
			}
		default:
			out.Message = res.Message
			if len(res.Data) == 1 && len(res.Data[0]) == 1 && res.Data[0][0] != nil { // DDL: "Table T successfully created."
				out.Message = *res.Data[0][0]
			}
			if out.Message == "" {
				out.Message = "OK"
			}
		}
		return out, nil
	}
	out.HasRows = true
	for _, rt := range res.MetaData.RowType {
		out.Columns = append(out.Columns, db.ResultColumn{Name: rt.Name, Type: strings.ToUpper(rt.Type)})
	}
	add := func(data [][]*string) bool {
		for _, r := range data {
			if limit > 0 && len(out.Rows) == limit {
				out.Truncated = true
				return false
			}
			row := make([]any, len(res.MetaData.RowType))
			for i := range row {
				if i < len(r) && r[i] != nil {
					row[i] = value(res.MetaData.RowType[i], *r[i])
				}
			}
			out.Rows = append(out.Rows, row)
		}
		return true
	}
	if !add(res.Data) {
		return out, nil
	}
	for p := 1; p < len(res.MetaData.Partitions); p++ {
		if limit > 0 && len(out.Rows) == limit {
			out.Truncated = true
			break
		}
		part, _, err := c.do(ctx, http.MethodGet, "/api/v2/statements/"+url.PathEscape(res.Handle)+"?partition="+strconv.Itoa(p), nil)
		if err != nil {
			return nil, fmt.Errorf("read rows: %w", err)
		}
		if !add(part.Data) {
			break
		}
	}
	return out, nil
}

func first(rt []rowType) string {
	if len(rt) == 0 {
		return ""
	}
	return rt[0].Name
}

// Run sends an atomic batch as one multi-statement request wrapped in a transaction (the SQL API cannot bind
// values there, so they are inlined as literals); anything else runs statement by statement.
func (c *client) Run(ctx context.Context, stmts []db.Statement, atomic bool) (int, error) {
	texts := make([]string, len(stmts))
	for i, st := range stmts {
		t, err := sqlbase.Inline(st.Text, st.Args, dialect.Param, lit)
		if err != nil {
			return i, err
		}
		texts[i] = strings.TrimRight(strings.TrimSpace(t), "; \t\r\n")
	}
	if !atomic || len(texts) == 1 {
		for i, t := range texts {
			if _, err := c.submit(ctx, t, ""); err != nil {
				return i, unconfirmed(err)
			}
		}
		return len(texts), nil
	}
	script := "BEGIN TRANSACTION;\n" + strings.Join(texts, ";\n") + ";\nCOMMIT"
	if _, err := c.submit(ctx, script, strconv.Itoa(len(texts)+2)); err != nil {
		// shortcut: the API does not say which statement of the request failed; its message names the problem.
		return 0, unconfirmed(err)
	}
	return len(texts), nil
}

// refusal is an error the server answered with: the statement did not run, or was rolled back.
type refusal struct{ error }

func (r refusal) Unwrap() error { return r.error }

// unconfirmed marks an error of a batch that the server did not answer with: the batch, its COMMIT included, may have run.
func unconfirmed(err error) error {
	if errors.As(err, &refusal{}) || httpapi.NotSent(err) {
		return err
	}
	return db.Unconfirmed(err)
}

func (c *client) Ping(ctx context.Context) error {
	_, err := c.submit(ctx, "SELECT 1", "")
	return err
}

func (c *client) Close() error {
	c.hc.CloseIdleConnections()
	return nil
}

var (
	epochFloat = regexp.MustCompile(`^(-?\d+)\.(\d{1,9})(?: (\d+))?$`)
	allDigits  = regexp.MustCompile(`^-?\d+$`)
)

// value converts one cell. The API sends every value as text: numbers as decimals, dates as days since 1970,
// times and timestamps as seconds with nine decimals (a timestamp with zone adds its offset in minutes + 1440).
// Anything that does not look like that is passed through as the text it is.
func value(rt rowType, s string) any {
	switch strings.ToLower(rt.Type) {
	case "fixed":
		if rt.Scale == nil || *rt.Scale == 0 {
			if n, err := strconv.ParseInt(s, 10, 64); err == nil {
				return n
			}
		}
	case "real":
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f
		}
	case "boolean":
		return strings.EqualFold(s, "true") || s == "1"
	case "date":
		if allDigits.MatchString(s) {
			d, _ := strconv.ParseInt(s, 10, 64)
			return time.Unix(d*86400, 0).UTC().Format("2006-01-02")
		}
	case "time":
		if m := epochFloat.FindStringSubmatch(s); m != nil {
			sec, _ := strconv.ParseInt(m[1], 10, 64)
			t := time.Unix(sec, frac(m[2], m[1])).UTC()
			return strings.TrimSuffix(strings.TrimRight(t.Format("15:04:05.000000000"), "0"), ".")
		}
	case "timestamp_ntz", "timestamp_ltz", "timestamp_tz":
		if m := epochFloat.FindStringSubmatch(s); m != nil {
			sec, _ := strconv.ParseInt(m[1], 10, 64)
			t := time.Unix(sec, frac(m[2], m[1])).UTC()
			if m[3] != "" {
				off, _ := strconv.Atoi(m[3])
				t = t.In(time.FixedZone("", (off-1440)*60))
			}
			return t
		}
		if allDigits.MatchString(s) && len(s) >= 16 { // nanoseconds since the epoch
			ns, _ := strconv.ParseInt(s, 10, 64)
			return time.Unix(0, ns).UTC()
		}
	case "binary":
		if b, err := hexBytes(s); err == nil {
			return b
		}
	}
	return s
}

func frac(digits, whole string) int64 {
	ns, _ := strconv.ParseInt((digits + "000000000")[:9], 10, 64)
	if strings.HasPrefix(whole, "-") {
		return -ns
	}
	return ns
}

func hexBytes(s string) ([]byte, error) {
	if len(s)%2 != 0 {
		return nil, errors.New("odd length")
	}
	out := make([]byte, len(s)/2)
	for i := range out {
		n, err := strconv.ParseUint(s[2*i:2*i+2], 16, 8)
		if err != nil {
			return nil, err
		}
		out[i] = byte(n)
	}
	return out, nil
}

// keyPair signs the JWT of key-pair authentication and renews it shortly before it expires.
type keyPair struct {
	key     *rsa.PrivateKey
	account string
	user    string
	now     func() time.Time

	mu      sync.Mutex
	jwt     string
	expires time.Time
}

func loadKey(path string) (*rsa.PrivateKey, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("ssl_key: %w", err)
	}
	block, _ := pem.Decode(raw)
	if block == nil {
		return nil, fmt.Errorf("ssl_key %s: not a PEM file", path)
	}
	if strings.Contains(block.Type, "ENCRYPTED") {
		return nil, fmt.Errorf("ssl_key %s: the key is encrypted; decrypt it first (openssl pkcs8 -in key.p8 -out plain.p8 -nocrypt)", path)
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		if rk, ok := k.(*rsa.PrivateKey); ok {
			return rk, nil
		}
		return nil, fmt.Errorf("ssl_key %s: Snowflake key pairs are RSA", path)
	}
	if rk, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return rk, nil
	}
	return nil, fmt.Errorf("ssl_key %s: the private key cannot be parsed", path)
}

// jwtAccount is the account part of the JWT: upper case, an account locator without its region, dots as hyphens.
func jwtAccount(account string) string {
	a := account
	if !strings.Contains(a, ".global") {
		if i := strings.IndexByte(a, '.'); i > 0 {
			a = a[:i]
		}
	} else if i := strings.IndexByte(a, '-'); i > 0 {
		a = a[:i]
	}
	return strings.ToUpper(strings.ReplaceAll(a, ".", "-"))
}

func (k *keyPair) token() (string, string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := k.now()
	if k.jwt != "" && now.Before(k.expires.Add(-time.Minute)) {
		return k.jwt, "KEYPAIR_JWT", nil
	}
	pub, err := x509.MarshalPKIXPublicKey(&k.key.PublicKey)
	if err != nil {
		return "", "", err
	}
	fp := sha256.Sum256(pub)
	name := jwtAccount(k.account) + "." + strings.ToUpper(k.user)
	enc := func(v any) string {
		b, _ := json.Marshal(v)
		return base64.RawURLEncoding.EncodeToString(b)
	}
	unsigned := enc(map[string]string{"alg": "RS256", "typ": "JWT"}) + "." + enc(map[string]any{
		"iss": name + ".SHA256:" + base64.StdEncoding.EncodeToString(fp[:]), "sub": name, "iat": now.Unix(), "exp": now.Add(59 * time.Minute).Unix()})
	sum := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, k.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", "", err
	}
	k.jwt, k.expires = unsigned+"."+base64.RawURLEncoding.EncodeToString(sig), now.Add(59*time.Minute)
	return k.jwt, "KEYPAIR_JWT", nil
}

var _ sqlbase.Backend = (*client)(nil)
