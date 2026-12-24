// Package bigquery is the Google BigQuery driver. It talks to the REST API (v2) with net/http, so the binary
// carries no Google client libraries. The project is the database, datasets are the schemas.
package bigquery

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// client is a sqlbase.Backend over the BigQuery REST API.
type client struct {
	base     string // https://bigquery.googleapis.com/bigquery/v2
	project  string
	location string
	dataset  func() string // the default dataset of unqualified names
	hc       *http.Client
	auth     tokenSource
}

// typed is a bound value with an explicit BigQuery type (NUMERIC, DATE, ...): text alone would arrive as STRING.
type typed struct{ Type, Value string }

func (t typed) String() string {
	return t.Type + " '" + strings.ReplaceAll(strings.ReplaceAll(t.Value, `\`, `\\`), "'", `\'`) + "'"
}

type field struct {
	Name   string  `json:"name"`
	Type   string  `json:"type"`
	Mode   string  `json:"mode"`
	Fields []field `json:"fields"`
	// DefaultValueExpression is on table schemas only.
	Default string `json:"defaultValueExpression"`
}

type apiError struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Status  string `json:"status"`
	} `json:"error"`
}

// do sends one request and decodes the JSON answer into out. An HTTP error becomes the API's message.
func (c *client) do(ctx context.Context, method, path string, q url.Values, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	tok, err := c.auth.Token(ctx, c.hc)
	if err != nil {
		return err
	}
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("bigquery: %w", scrub(err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 256<<20))
	if err != nil {
		return fmt.Errorf("bigquery: %w", err)
	}
	if resp.StatusCode >= 300 {
		var ae apiError
		if json.Unmarshal(raw, &ae) == nil && ae.Error.Message != "" {
			return errors.New(ae.Error.Message)
		}
		return fmt.Errorf("bigquery: %s", resp.Status)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("bigquery: unexpected answer: %w", err)
	}
	return nil
}

// scrub drops the URL from a transport error: it is long and says nothing the message does not.
func scrub(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

type queryResponse struct {
	JobComplete  bool `json:"jobComplete"`
	JobReference struct {
		JobID    string `json:"jobId"`
		Location string `json:"location"`
	} `json:"jobReference"`
	Schema struct {
		Fields []field `json:"fields"`
	} `json:"schema"`
	Rows []struct {
		F []struct {
			V json.RawMessage `json:"v"`
		} `json:"f"`
	} `json:"rows"`
	PageToken string `json:"pageToken"`
	Affected  string `json:"numDmlAffectedRows"`
	Errors    []struct {
		Message string `json:"message"`
	} `json:"errors"`
}

// param renders one bound value as a query parameter; ok false means the type cannot be bound.
func param(v any) (map[string]any, bool) {
	mk := func(typ, val string) map[string]any {
		return map[string]any{"parameterType": map[string]string{"type": typ}, "parameterValue": map[string]any{"value": val}}
	}
	switch x := v.(type) {
	case nil:
		return map[string]any{"parameterType": map[string]string{"type": "STRING"}, "parameterValue": map[string]any{"value": nil}}, true
	case string:
		return mk("STRING", x), true
	case typed:
		return mk(x.Type, x.Value), true
	case []byte:
		return mk("BYTES", base64.StdEncoding.EncodeToString(x)), true
	case bool:
		return mk("BOOL", strconv.FormatBool(x)), true
	case int64:
		return mk("INT64", strconv.FormatInt(x, 10)), true
	case int:
		return mk("INT64", strconv.Itoa(x)), true
	case uint64:
		return mk("NUMERIC", strconv.FormatUint(x, 10)), true
	case float64:
		return mk("FLOAT64", strconv.FormatFloat(x, 'g', -1, 64)), true
	case time.Time:
		return mk("TIMESTAMP", x.UTC().Format("2006-01-02 15:04:05.999999+00:00")), true
	}
	return mk("STRING", fmt.Sprint(v)), true
}

func (c *client) request(text string, args []any, max int) map[string]any {
	body := map[string]any{"query": text, "useLegacySql": false, "timeoutMs": 10000}
	if max > 0 {
		body["maxResults"] = max
	}
	if c.location != "" {
		body["location"] = c.location
	}
	if d := c.dataset(); d != "" {
		body["defaultDataset"] = map[string]string{"projectId": c.project, "datasetId": d}
	}
	if len(args) > 0 {
		ps := make([]map[string]any, len(args))
		for i, a := range args {
			ps[i], _ = param(a)
		}
		body["parameterMode"], body["queryParameters"] = "POSITIONAL", ps
	}
	return body
}

// retyped answers the arguments with number- and boolean-looking text bound as numbers and booleans, and whether
// that changed anything. A filter value is typed text; "id = ?" on an INT64 column needs an INT64.
func retyped(args []any) ([]any, bool) {
	out, changed := make([]any, len(args)), false
	for i, a := range args {
		out[i] = a
		s, ok := a.(string)
		if !ok {
			continue
		}
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			out[i], changed = n, true
		} else if f, err := strconv.ParseFloat(s, 64); err == nil && strings.ContainsAny(s, "0123456789") {
			out[i], changed = f, true
		} else if s == "true" || s == "false" {
			out[i], changed = s == "true", true
		}
	}
	return out, changed
}

func (c *client) Query(ctx context.Context, text string, args []any, limit int) (*db.Result, error) {
	res, err := c.query(ctx, text, args, limit)
	if alt, ok := c.again(err, args); ok {
		if r2, err2 := c.query(ctx, text, alt, limit); err2 == nil {
			return r2, nil
		}
	}
	return res, err
}

// again answers the arguments for a second try after err, if there is one to make.
// shortcut: the filter bar does not know column types here; one retry with the values typed by their look.
func (c *client) again(err error, args []any) ([]any, bool) {
	if err == nil || len(args) == 0 || !strings.Contains(err.Error(), "No matching signature") {
		return nil, false
	}
	return retyped(args)
}

// start runs a statement until its job is done. qr then holds the first page, and page replaces it by the next one.
func (c *client) start(ctx context.Context, text string, args []any, max int) (*queryResponse, func(token string) error, error) {
	var qr queryResponse
	if err := c.do(ctx, http.MethodPost, "/projects/"+url.PathEscape(c.project)+"/queries", nil, c.request(text, args, max), &qr); err != nil {
		return nil, nil, err
	}
	job := "/projects/" + url.PathEscape(c.project) + "/queries/" + url.PathEscape(qr.JobReference.JobID)
	page := func(token string) error {
		q := url.Values{"timeoutMs": {"10000"}}
		if token != "" {
			q.Set("pageToken", token)
		}
		if max > 0 {
			q.Set("maxResults", strconv.Itoa(max))
		}
		if loc := qr.JobReference.Location; loc != "" {
			q.Set("location", loc)
		}
		id := qr.JobReference
		qr = queryResponse{}
		err := c.do(ctx, http.MethodGet, job, q, nil, &qr)
		if qr.JobReference.JobID == "" {
			qr.JobReference = id
		}
		return err
	}
	for !qr.JobComplete { // a long statement: wait in ten-second polls, and cancel the job when the caller gives up
		if err := page(""); err != nil {
			if ctx.Err() != nil {
				c.cancel(qr.JobReference.JobID, qr.JobReference.Location)
				return nil, nil, ctx.Err()
			}
			return nil, nil, err
		}
	}
	if len(qr.Errors) > 0 {
		return nil, nil, fmt.Errorf("query: %s", qr.Errors[0].Message)
	}
	return &qr, page, nil
}

func (r *queryResponse) columns() (out []db.ResultColumn) {
	for _, f := range r.Schema.Fields {
		out = append(out, db.ResultColumn{Name: f.Name, Type: typeName(f)})
	}
	return out
}

func (r *queryResponse) row(i int, fields []field) []any {
	row := make([]any, len(fields))
	for j := range fields {
		if j < len(r.Rows[i].F) {
			row[j] = cell(fields[j], r.Rows[i].F[j].V)
		}
	}
	return row
}

// Stream reads every row of one SELECT (see db.RowStreamer). The pages are those of one result that BigQuery keeps, so
// they need no order, and the table is read, and billed, once.
func (c *client) Stream(ctx context.Context, text string, args []any, each func(*db.Result) error) error {
	qr, page, err := c.start(ctx, text, args, 0)
	if alt, ok := c.again(err, args); ok {
		if q2, p2, err2 := c.start(ctx, text, alt, 0); err2 == nil {
			qr, page, err = q2, p2, nil
		}
	}
	if err != nil {
		return err
	}
	fields, cols := qr.Schema.Fields, qr.columns()
	for first := true; ; first = false {
		for i := 0; i < len(qr.Rows) || first && i == 0; i += db.StreamBatch {
			res := &db.Result{HasRows: true, Columns: slices.Clone(cols)}
			for j := i; j < min(i+db.StreamBatch, len(qr.Rows)); j++ {
				res.Rows = append(res.Rows, qr.row(j, fields))
			}
			if err := each(res); err != nil {
				return err
			}
		}
		if qr.PageToken == "" {
			return ctx.Err()
		}
		if err := page(qr.PageToken); err != nil {
			return fmt.Errorf("read rows: %w", err)
		}
	}
}

func (c *client) query(ctx context.Context, text string, args []any, limit int) (*db.Result, error) {
	max := 0
	if limit > 0 {
		max = limit + 1
	}
	qr, page, err := c.start(ctx, text, args, max)
	if err != nil {
		return nil, err
	}
	res := &db.Result{}
	fields := qr.Schema.Fields
	if len(fields) == 0 {
		n, _ := strconv.ParseInt(qr.Affected, 10, 64)
		res.Affected = n
		if qr.Affected == "" {
			res.Message = "OK"
		}
		return res, nil
	}
	res.HasRows, res.Columns = true, qr.columns()
	for {
		for i := range qr.Rows {
			if limit > 0 && len(res.Rows) == limit {
				res.Truncated = true
				return res, nil
			}
			res.Rows = append(res.Rows, qr.row(i, fields))
		}
		if qr.PageToken == "" {
			return res, nil
		}
		if limit > 0 && len(res.Rows) == limit { // there is another page: no need to fetch it to know rows were left out
			res.Truncated = true
			return res, nil
		}
		if err := page(qr.PageToken); err != nil {
			return nil, fmt.Errorf("read rows: %w", err)
		}
	}
}

// cancel asks the server to stop a job; the caller has already given up, so the answer is not awaited for long.
func (c *client) cancel(jobID, location string) {
	if jobID == "" {
		return
	}
	ctx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	q := url.Values{}
	if location != "" {
		q.Set("location", location)
	}
	c.do(ctx, http.MethodPost, "/projects/"+url.PathEscape(c.project)+"/jobs/"+url.PathEscape(jobID)+"/cancel", q, map[string]any{}, nil)
}

// Run executes the statements one by one. shortcut: no transaction (a BigQuery transaction needs a session or a
// script and cannot hold DDL); a failure leaves the earlier statements applied and the error says so.
func (c *client) Run(ctx context.Context, stmts []db.Statement, _ bool) (int, error) {
	for _, st := range stmts { // nothing can be taken back, and the keys of BigQuery are not enforced: a row is counted before it is changed
		if st.Check == nil {
			continue
		}
		res, err := c.query(ctx, st.Check.Text, st.Check.Args, 0)
		if err != nil {
			return 0, errors.New(strings.TrimPrefix(err.Error(), "query: "))
		}
		if len(res.Rows) != 1 {
			return 0, errors.New("nothing was sent: the row could not be counted")
		}
		if n := sqlbase.Int(res.Rows[0][0]); n == 0 {
			return 0, fmt.Errorf("nothing was sent: %w", db.ErrRowGone)
		} else if n > 1 {
			return 0, fmt.Errorf("nothing was sent: %d rows have these values, and BigQuery cannot tell them apart; change them with a statement in the SQL editor", n)
		}
	}
	for i, st := range stmts {
		if _, err := c.query(ctx, st.Text, st.Args, 0); err != nil {
			return i, errors.New(strings.TrimPrefix(err.Error(), "query: "))
		}
	}
	return len(stmts), nil
}

func (c *client) Ping(ctx context.Context) error {
	return c.do(ctx, http.MethodGet, "/projects/"+url.PathEscape(c.project)+"/datasets", url.Values{"maxResults": {"1"}}, nil, nil)
}

func (c *client) Close() error {
	c.hc.CloseIdleConnections()
	return nil
}

// typeName is the standard-SQL spelling of a field's type.
func typeName(f field) string {
	t := strings.ToUpper(f.Type)
	switch t {
	case "INTEGER":
		t = "INT64"
	case "FLOAT":
		t = "FLOAT64"
	case "BOOLEAN":
		t = "BOOL"
	case "RECORD", "STRUCT":
		parts := make([]string, len(f.Fields))
		for i, sub := range f.Fields {
			parts[i] = sub.Name + " " + typeName(sub)
		}
		t = "STRUCT<" + strings.Join(parts, ", ") + ">"
	}
	if strings.EqualFold(f.Mode, "REPEATED") {
		return "ARRAY<" + t + ">"
	}
	return t
}

// cell converts one value of a row: scalars to Go values, arrays and structs to JSON text.
func cell(f field, raw json.RawMessage) any {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if strings.EqualFold(f.Mode, "REPEATED") || strings.EqualFold(f.Type, "RECORD") || strings.EqualFold(f.Type, "STRUCT") {
		b, err := json.Marshal(nested(f, raw))
		if err != nil {
			return string(raw)
		}
		return string(b)
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return string(raw)
	}
	return scalar(f.Type, s)
}

func scalar(typ, s string) any {
	switch strings.ToUpper(typ) {
	case "INTEGER", "INT64":
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
	case "FLOAT", "FLOAT64":
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f
		}
	case "BOOLEAN", "BOOL":
		return s == "true"
	case "TIMESTAMP": // seconds since the epoch, with a fraction
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			sec := int64(f)
			if whole, frac, ok := strings.Cut(s, "."); ok && !strings.ContainsAny(s, "eE") {
				sec, _ = strconv.ParseInt(whole, 10, 64)
				frac = (frac + "000000000")[:9]
				ns, _ := strconv.ParseInt(frac, 10, 64)
				if strings.HasPrefix(whole, "-") {
					ns = -ns
				}
				return time.Unix(sec, ns).UTC()
			}
			return time.UnixMicro(int64(math.Round(f * 1e6))).UTC() // 1.714979289123456E9: BigQuery holds microseconds
		}
	case "BYTES":
		if b, err := base64.StdEncoding.DecodeString(s); err == nil {
			return b
		}
	}
	return s
}

// nested rebuilds an array or struct value with its field names, for the JSON text the grid shows.
func nested(f field, raw json.RawMessage) any {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if strings.EqualFold(f.Mode, "REPEATED") {
		var items []struct {
			V json.RawMessage `json:"v"`
		}
		if json.Unmarshal(raw, &items) != nil {
			return string(raw)
		}
		one := f
		one.Mode = "NULLABLE"
		out := make([]any, len(items))
		for i, it := range items {
			out[i] = nested(one, it.V)
		}
		return out
	}
	if strings.EqualFold(f.Type, "RECORD") || strings.EqualFold(f.Type, "STRUCT") {
		var rec struct {
			F []struct {
				V json.RawMessage `json:"v"`
			} `json:"f"`
		}
		if json.Unmarshal(raw, &rec) != nil {
			return string(raw)
		}
		out := orderedMap{}
		for i, sub := range f.Fields {
			if i < len(rec.F) {
				out = append(out, kv{sub.Name, nested(sub, rec.F[i].V)})
			}
		}
		return out
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return string(raw)
	}
	if strings.EqualFold(f.Type, "JSON") && json.Valid([]byte(s)) {
		return json.RawMessage(s)
	}
	v := scalar(f.Type, s)
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) { // JSON has no number for these
			return s
		}
	case time.Time:
		return x.Format(time.RFC3339Nano)
	case []byte:
		return base64.StdEncoding.EncodeToString(x)
	}
	return v
}

type kv struct {
	k string
	v any
}

// orderedMap marshals a struct's fields in schema order (a Go map would sort them).
type orderedMap []kv

func (o orderedMap) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, e := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(e.k)
		v, err := json.Marshal(e.v)
		if err != nil {
			return nil, err
		}
		b.Write(k)
		b.WriteByte(':')
		b.Write(v)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

var (
	_ sqlbase.Backend       = (*client)(nil)
	_ sqlbase.StreamBackend = (*client)(nil)
)
