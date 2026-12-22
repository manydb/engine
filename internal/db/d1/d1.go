// Package d1 is the Cloudflare D1 driver. D1 is SQLite behind Cloudflare's REST API: the account id is the host, an API
// token the password, and the dialect and the catalog are SQLite's.
//
// The API has no session and no transaction: statements run one by one. It also passes every number through
// JavaScript, which rounds integers beyond 2^53; the driver reads such values again as text (see exact) and never binds
// one as a JSON number.
package d1

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/httpapi"
	"manydb/internal/db/sqlbase"
	"manydb/internal/db/sqlite"
)

func init() { db.Register(drv{}) }

type drv struct{}

func (drv) Name() string { return config.D1 }

var engine = func() *sqlbase.Engine {
	e := sqlite.Engine("Cloudflare D1")
	e.AsStored = nil // the values come as they are stored: nothing here parses a date
	e.Caps.Transactions = false
	e.Sparse = true // a SELECT without rows may come back without its columns
	e.Databases, e.Use = databases, use
	objects := e.Objects
	e.Objects = func(ctx context.Context, s *sqlbase.Session, schema string) ([]db.Object, error) {
		all, err := objects(ctx, s, schema)
		var out []db.Object
		for _, o := range all {
			if !strings.HasPrefix(o.Name, "_cf_") { // Cloudflare's own tables, which a token may not read
				out = append(out, o)
			}
		}
		return out, err
	}
	return e
}()

const apiBase = "https://api.cloudflare.com/client/v4"

var (
	accountRe = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)
	uuidRe    = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)
)

func (drv) Open(ctx context.Context, c config.Connection, dial db.DialFunc) (db.Session, error) {
	account := strings.TrimSpace(c.Host)
	if !accountRe.MatchString(account) {
		return nil, fmt.Errorf("connection %q: host must be the Cloudflare account id (32 hexadecimal characters)", c.Name)
	}
	if c.Password == "" {
		return nil, fmt.Errorf("connection %q: the password must be an API token with the D1 permission", c.Name)
	}
	base := apiBase
	if e := strings.TrimRight(c.Options["endpoint"], "/"); e != "" { // a gateway, or a test server
		u, err := url.Parse(e)
		if err != nil || u.Host == "" || u.User != nil || u.Scheme != "http" && u.Scheme != "https" {
			return nil, fmt.Errorf("connection %q: endpoint: want http(s)://host[:port]/path without credentials", c.Name)
		}
		base = e
	}
	api, err := httpapi.New("Cloudflare D1", base+"/accounts/"+account+"/d1/database", c, dial)
	if err != nil {
		return nil, err
	}
	api.Auth = func(r *http.Request, _ []byte) error {
		r.Header.Set("Authorization", "Bearer "+c.Password)
		return nil
	}
	cl := &client{api: api}
	octx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	name, id, err := cl.find(octx, strings.TrimSpace(c.Database))
	if err != nil {
		api.Close()
		return nil, fmt.Errorf("connect to Cloudflare D1: %w", err)
	}
	cl.id = id
	if err := cl.Ping(octx); err != nil {
		api.Close()
		return nil, fmt.Errorf("connect to Cloudflare D1: %w", err)
	}
	for _, st := range c.Bootstrap {
		if _, err := cl.Query(octx, st, nil, 1); err != nil {
			api.Close()
			return nil, fmt.Errorf("bootstrap (%s): %w", st, err)
		}
	}
	return sqlbase.Open(engine, c, cl, "Cloudflare D1", name, ""), nil
}

// client is a sqlbase.Backend over one database.
type client struct {
	api *httpapi.Client
	id  string
}

type envelope struct {
	Success bool            `json:"success"`
	Result  json.RawMessage `json:"result"`
	Errors  []struct {
		Code    json.Number `json:"code"`
		Message string      `json:"message"`
	} `json:"errors"`
	Info struct {
		Total int `json:"total_count"`
	} `json:"result_info"`
}

func (c *client) do(ctx context.Context, method, path string, body any) (*envelope, error) {
	var b []byte
	if body != nil {
		b = []byte(httpapi.JSON(body))
	}
	status, _, raw, err := c.api.Do(ctx, method, path, nil, b)
	if err != nil {
		return nil, err
	}
	var e envelope
	jerr := httpapi.Decode(raw, &e)
	if h := httpapi.Hint(status, "the API token"); h != "" {
		return nil, fmt.Errorf("Cloudflare D1: %s", h)
	}
	if jerr == nil && len(e.Errors) > 0 {
		return nil, errors.New(c.api.Text(strings.TrimSuffix(e.Errors[0].Message, ": SQLITE_ERROR")))
	}
	if status >= 300 || jerr != nil || !e.Success {
		return nil, fmt.Errorf("Cloudflare D1: unexpected answer (%d %s)", status, http.StatusText(status))
	}
	return &e, nil
}

type database struct {
	ID   string `json:"uuid"`
	Name string `json:"name"`
}

func (c *client) list(ctx context.Context) ([]database, error) {
	var out []database
	for page := 1; ; page++ {
		e, err := c.do(ctx, http.MethodGet, "?per_page=100&page="+strconv.Itoa(page), nil)
		if err != nil {
			return nil, err
		}
		var some []database
		if err := json.Unmarshal(e.Result, &some); err != nil {
			return nil, fmt.Errorf("Cloudflare D1: unexpected list of databases: %w", err)
		}
		out = append(out, some...)
		if len(some) == 0 || len(out) >= e.Info.Total {
			return out, nil
		}
	}
}

// find resolves a database's name or id; "" is the first one of the account.
func (c *client) find(ctx context.Context, want string) (name, id string, err error) {
	if uuidRe.MatchString(want) {
		e, err := c.do(ctx, http.MethodGet, "/"+want, nil)
		if err != nil {
			return "", "", err
		}
		var d database
		if json.Unmarshal(e.Result, &d) != nil || d.Name == "" {
			d.Name = want
		}
		return d.Name, want, nil
	}
	all, err := c.list(ctx)
	if err != nil {
		return "", "", err
	}
	for _, d := range all {
		if d.Name == want || want == "" {
			return d.Name, d.ID, nil
		}
	}
	if want == "" {
		return "", "", errors.New("the account has no D1 database")
	}
	return "", "", fmt.Errorf("the account has no D1 database %q", want)
}

func databases(ctx context.Context, s *sqlbase.Session) ([]string, error) {
	all, err := s.B.(*client).list(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(all))
	for i, d := range all {
		out[i] = d.Name
	}
	return out, nil
}

func use(ctx context.Context, s *sqlbase.Session, name string) error {
	old := s.B.(*client)
	name, id, err := old.find(ctx, name)
	if err != nil {
		return err
	}
	s.SwapBackend(&client{api: old.api, id: id})
	s.SetCurrent(name, "")
	return nil
}

// bind sends text as parameters and writes every other value into the statement: a JSON number would be rounded, and
// the API has no form for a blob.
func bind(text string, args []any) (string, []string, error) {
	params := []string{}
	out, err := sqlbase.Inline(text, args, func(int) string { return "?" }, func(v any) string {
		switch x := v.(type) {
		case nil, int, int64, uint64:
			return sqlbase.Lit(x, false, nil)
		case float64:
			return strconv.FormatFloat(x, 'e', -1, 64) // with an exponent it stays REAL
		case bool:
			if x {
				return "1"
			}
			return "0"
		case []byte:
			return fmt.Sprintf("X'%x'", x)
		case time.Time:
			params = append(params, x.Format("2006-01-02 15:04:05.999999999"))
			return "?"
		}
		params = append(params, fmt.Sprint(v))
		return "?"
	})
	return out, params, err
}

type answer struct {
	Results struct {
		Columns []string `json:"columns"`
		Rows    [][]any  `json:"rows"`
	} `json:"results"`
	Meta struct {
		Changes int64 `json:"changes"`
	} `json:"meta"`
}

func (c *client) raw(ctx context.Context, text string, params []string) (*answer, error) {
	e, err := c.do(ctx, http.MethodPost, "/"+c.id+"/raw", map[string]any{"sql": text, "params": params})
	if err != nil {
		return nil, err
	}
	var all []answer
	if err := httpapi.Decode(e.Result, &all); err != nil || len(all) == 0 {
		return nil, errors.New("Cloudflare D1: the answer holds no result")
	}
	return &all[len(all)-1], nil
}

func (c *client) Query(ctx context.Context, text string, args []any, limit int) (*db.Result, error) {
	if sqlite.TxControl(text) {
		return nil, errors.New("Cloudflare D1 has no transactions over its API: every statement is saved at once")
	}
	if limit > 0 { // the answer holds every row at once
		text, _ = db.LimitStatement("sqlite", text, limit+1)
	}
	text, params, err := bind(text, args)
	if err != nil {
		return nil, err
	}
	a, err := c.raw(ctx, text, params)
	if err != nil {
		return nil, err
	}
	res := &db.Result{Affected: a.Meta.Changes, HasRows: len(a.Results.Columns) > 0 || db.IsReadOnly("sqlite", text)}
	for _, n := range a.Results.Columns {
		res.Columns = append(res.Columns, db.ResultColumn{Name: n})
	}
	if rounded(a.Results.Rows) {
		c.exact(ctx, text, params, a)
	}
	for _, row := range a.Results.Rows {
		if limit > 0 && len(res.Rows) == limit {
			res.Truncated = true
			break
		}
		vals := make([]any, len(row))
		for i, v := range row {
			vals[i] = cell(v)
		}
		res.Rows = append(res.Rows, vals)
	}
	return res, nil
}

// cell converts one JSON value; a blob arrives as an array of its bytes.
func cell(v any) any {
	list, ok := v.([]any)
	if !ok {
		return httpapi.Value(v)
	}
	b := make([]byte, len(list))
	for i, x := range list {
		n, ok := x.(json.Number)
		if !ok {
			return httpapi.JSON(v)
		}
		u, err := strconv.ParseUint(n.String(), 10, 8)
		if err != nil {
			return httpapi.JSON(v)
		}
		b[i] = byte(u)
	}
	return b
}

// unsafe reports a whole number JavaScript may have rounded: its size is 2^53 or more.
func unsafe(v any) bool {
	n, ok := v.(json.Number)
	if !ok {
		return false
	}
	f, err := n.Float64()
	return err == nil && (f >= 1<<53 || f <= -(1<<53))
}

func rounded(rows [][]any) bool {
	for _, r := range rows {
		for _, v := range r {
			if unsafe(v) {
				return true
			}
		}
	}
	return false
}

// exact replaces rounded integers with their real digits. It runs a read once more with every integer cast to text
// and takes the new value only where the rest of the row is the same; a value it cannot confirm says that it is rounded.
func (c *client) exact(ctx context.Context, text string, params []string, a *answer) {
	var again [][]any
	if w := sqlbase.FirstWord(text); db.IsReadOnly("sqlite", text) && (w == "SELECT" || w == "WITH") {
		names, picks := make([]string, len(a.Results.Columns)), make([]string, len(a.Results.Columns))
		for i := range names {
			names[i] = "c" + strconv.Itoa(i)
			picks[i] = fmt.Sprintf("CASE typeof(%[1]s) WHEN 'integer' THEN 'i' || %[1]s WHEN 'text' THEN 't' || %[1]s WHEN 'blob' THEN 'b' || hex(%[1]s) ELSE %[1]s END", names[i])
		}
		body := db.Split("sqlite", text)[0].Text
		if b, err := c.raw(ctx, "WITH manydb_exact ("+strings.Join(names, ", ")+") AS (\n"+body+"\n) SELECT "+strings.Join(picks, ", ")+" FROM manydb_exact", params); err == nil &&
			len(b.Results.Rows) == len(a.Results.Rows) {
			again = b.Results.Rows
		}
	}
	for r, row := range a.Results.Rows {
		match := again != nil && sameRow(row, again[r])
		for i, v := range row {
			if !unsafe(v) {
				continue
			}
			if !match {
				row[i] = v.(json.Number).String() + " (rounded by D1)"
				continue
			}
			if t, ok := again[r][i].(string); ok { // a REAL is not rounded
				row[i] = json.Number(t[1:])
			}
		}
	}
}

// sameRow says whether typed (the second read) is row: the same value in every column, integers as far as row has them.
func sameRow(row, typed []any) bool {
	if len(row) != len(typed) {
		return false
	}
	for i, v := range row {
		t, tagged := typed[i].(string)
		if !tagged || t == "" { // NULL or REAL
			a, isNum := v.(json.Number)
			b, _ := typed[i].(json.Number)
			if isNum && a != b || !isNum && (v != nil || typed[i] != nil) {
				return false
			}
			continue
		}
		switch kind, text := t[0], t[1:]; kind {
		case 'i':
			n, isNum := v.(json.Number)
			a, err1 := n.Float64()
			b, err2 := strconv.ParseFloat(text, 64)
			if !isNum || err1 != nil || err2 != nil || a != b {
				return false
			}
		case 't':
			if v != text {
				return false
			}
		default:
			if b, ok := cell(v).([]byte); !ok || !strings.EqualFold(hex.EncodeToString(b), text) {
				return false
			}
		}
	}
	return true
}

// Run executes the statements one by one: the API has no transaction to put them in.
func (c *client) Run(ctx context.Context, stmts []db.Statement, _ bool) (int, error) {
	for i, st := range stmts {
		res, err := c.Query(ctx, st.Text, st.Args, 0)
		if err == nil {
			err = sqlbase.RowStillThere(ctx, c, stmts, i, res.Affected)
		}
		if err != nil {
			return i, err
		}
	}
	return len(stmts), nil
}

func (c *client) Ping(ctx context.Context) error {
	_, err := c.raw(ctx, "SELECT 1", []string{})
	return err
}

func (c *client) Close() error { return c.api.Close() }

var _ sqlbase.Backend = (*client)(nil)
