package elastic

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"manydb/internal/db"
	"manydb/internal/db/httpapi"
	"manydb/internal/db/sqlbase"
)

var errMasked = errors.New("this answer cannot be shown on a connection with masked columns: it can hold their values under other names")

// Exec runs one SQL statement or one raw request.
func (s *session) Exec(ctx context.Context, stmt string, limit int) (*db.Result, error) {
	if res := db.NothingToRun("elasticsearch", stmt); res != nil {
		return res, nil
	}
	start := time.Now()
	if s.conn.ReadOnly && !db.IsReadOnly("elasticsearch", stmt) {
		return nil, sqlbase.ErrReadOnly
	}
	r, ok := db.ParseESRequest(stmt)
	var res *db.Result
	var err error
	switch {
	case ok:
		if !db.IsReadOnly("elasticsearch", stmt) {
			defer s.forget() // it may change a mapping
		}
		res, err = s.request(ctx, r, limit)
	case db.IsESRequest(stmt):
		return nil, errors.New("one request at a time: the text after the first request's body is not part of it")
	default:
		res, err = s.sql(ctx, stmt, limit)
	}
	if err != nil {
		return nil, err
	}
	res.Duration = time.Since(start)
	return res, nil
}

// table is a page of a query endpoint: _sql names its parts columns and rows, ES|QL columns and values, OpenSearch
// schema and datarows.
type table struct {
	Values   [][]json.RawMessage
	Columns  []struct{ Name, Type string }
	Rows     [][]json.RawMessage
	Schema   []struct{ Name, Alias, Type string }
	Datarows [][]json.RawMessage
	Cursor   string
}

func (t *table) into(res *db.Result, limit int) (full bool) {
	if len(res.Columns) == 0 {
		for _, c := range t.Columns {
			res.Columns = append(res.Columns, db.ResultColumn{Name: c.Name, Type: c.Type})
		}
		for _, c := range t.Schema {
			if c.Alias != "" {
				c.Name = c.Alias
			}
			res.Columns = append(res.Columns, db.ResultColumn{Name: c.Name, Type: c.Type})
		}
	}
	for _, r := range append(append(t.Rows, t.Values...), t.Datarows...) {
		if limit > 0 && len(res.Rows) == limit {
			res.Truncated = true
			return true
		}
		row := make([]any, len(res.Columns))
		for i := range row {
			if i < len(r) {
				row[i] = cell(r[i])
			}
		}
		res.Rows = append(res.Rows, row)
	}
	return false
}

func (s *session) sql(ctx context.Context, stmt string, limit int) (*db.Result, error) {
	text := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(db.TrimESComments(stmt)), "; \n"))
	if text == "" {
		return &db.Result{Message: "empty statement"}, nil
	}
	if w := strings.ToUpper(sqlbase.FirstWord(text)); w == "GET" || w == "POST" || w == "PUT" || w == "DELETE" && !strings.HasPrefix(strings.ToUpper(strings.TrimSpace(text[6:])), "FROM") || w == "HEAD" {
		return nil, fmt.Errorf("a request is written as %s /path: the path starts with a slash", w)
	}
	size := 1000
	if limit > 0 {
		size = min(size, limit+1)
	}
	path, shut := "/_sql?format=json", "/_sql/close"
	if s.open {
		path, shut = "/_plugins/_sql", "/_plugins/_sql/close"
	}
	res := &db.Result{HasRows: true}
	body := obj{"query": text, "fetch_size": size}
	for {
		raw, err := s.do(ctx, http.MethodPost, path, body)
		if err != nil {
			return nil, err
		}
		var t table
		if err := json.Unmarshal(raw, &t); err != nil {
			return nil, fmt.Errorf("%s: unexpected answer to SQL: %w", s.api.Label, err)
		}
		full := t.into(res, limit)
		if t.Cursor == "" {
			return res, nil
		}
		if full {
			cctx, done := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			s.do(cctx, http.MethodPost, shut, obj{"cursor": t.Cursor})
			done()
			return res, nil
		}
		body = obj{"cursor": t.Cursor}
	}
}

// request runs a raw request. A search shows its documents, a table of columns and rows itself, anything else its JSON.
func (s *session) request(ctx context.Context, r db.ESRequest, limit int) (*db.Result, error) {
	path, query, _ := strings.Cut(r.Path, "?")
	if strings.HasPrefix(path, "/_cat") && !strings.Contains("&"+query, "&format=") && !strings.Contains("&"+query, "&help") {
		query = strings.TrimPrefix(query+"&format=json", "&")
	}
	full := path
	if query != "" {
		full += "?" + query
	}
	masked := len(s.conn.Mask) > 0
	if masked && !(db.ESPlainPath(path) && maskable(r.Method, path)) {
		return nil, errMasked
	}
	var body []byte
	head := map[string]string{}
	if r.Body != "" {
		body = []byte(r.Body)
		if strings.HasSuffix(path, "/_bulk") || strings.HasSuffix(path, "/_msearch") || strings.HasSuffix(path, "/_msearch/template") {
			body, head["Content-Type"] = append(body, '\n'), "application/x-ndjson"
		}
	}
	status, _, raw, err := s.api.Do(ctx, r.Method, full, head, body)
	if err != nil {
		return nil, err
	}
	if r.Method == http.MethodHead {
		return &db.Result{Message: fmt.Sprintf("%d %s", status, http.StatusText(status))}, nil
	}
	if status >= 300 {
		return nil, s.refusal(status, raw)
	}
	if err := s.partial(raw); err != nil {
		return nil, err
	}
	return s.show(raw, limit, masked, endpointOf(path))
}

// maskable says whether the answer names every value by its field, so that masking by name covers it. Aggregations,
// term vectors, scripts and the like do not. Nor does a query inside a request (_sql, _query), which can rename a
// column; SQL typed as SQL is followed (db.ResultSources).
func maskable(method, path string) bool {
	seg := strings.Split(strings.Trim(path, "/"), "/")
	if seg[0] == "_all" { // every index, as in the request that drops an alias
		seg[0] = "*"
	}
	switch seg[0] {
	case "", "_cat", "_cluster", "_nodes", "_resolve", "_alias", "_aliases", "_mapping", "_settings", "_stats", "_search", "_mget", "_count", "_bulk", "_data_stream":
		return !strings.HasSuffix(path, "/template") && !strings.HasSuffix(path, "/translate")
	}
	if strings.HasPrefix(seg[0], "_") {
		return false
	}
	if len(seg) == 1 {
		return method != http.MethodPost
	}
	switch seg[1] {
	case "_search", "_doc", "_create", "_update", "_source", "_mapping", "_settings", "_alias", "_aliases", "_count", "_mget", "_stats", "_bulk",
		"_refresh", "_flush", "_forcemerge", "_open", "_close", "_delete_by_query", "_update_by_query":
		return seg[len(seg)-1] != "template"
	}
	return false
}

// endpointOf is the part of a path that says what is asked: _search in /people/_search.
func endpointOf(path string) string {
	for i, p := range strings.SplitN(strings.Trim(path, "/"), "/", 3) {
		if i < 2 && strings.HasPrefix(p, "_") && p != "_all" {
			return p
		}
	}
	return ""
}

// ofDocuments are the endpoints whose answers hold values of documents.
var ofDocuments = map[string]bool{"_search": true, "_mget": true, "_doc": true, "_source": true, "_create": true, "_update": true, "_count": true, "_bulk": true,
	"_delete_by_query": true, "_update_by_query": true}

// noValues are the members of such an answer that hold no value, or hold it under the name of its field.
var noValues = map[string]bool{}

func init() {
	for _, k := range strings.Fields(`took timed_out terminated_early num_reduce_phases _shards _clusters _scroll_id pit_id id succeeded num_freed count
		_index _type _id _version _seq_no _primary_term _routing _ignored found result forced_refresh get status errors items task total created updated deleted batches
		version_conflicts noops retries throttled throttled_millis throttled_until throttled_until_millis requests_per_second failures slices`) {
		noValues[k] = true
	}
}

// maskedAnswer shows the shapes of an answer in which every value stands under the name of its field: documents, and
// what noValues lists. Any other shape is errMasked.
func maskedAnswer(endpoint string, raw []byte, has map[string]json.RawMessage) (res *db.Result, err error) {
	var h struct{ Hits []json.RawMessage }
	shown := ""
	switch {
	case endpoint == "_source": // the document itself
		return documentRows([]json.RawMessage{raw})
	case has["hits"] != nil:
		shown = "hits"
		if json.Unmarshal(has["hits"], &h) != nil {
			return nil, errMasked
		}
		res, err = sources(h.Hits)
	case has["docs"] != nil:
		shown = "docs"
		if json.Unmarshal(has["docs"], &h.Hits) != nil {
			return nil, errMasked
		}
		res, err = sources(h.Hits)
	case has["_source"] != nil:
		shown = "_source"
		res, err = sources([]json.RawMessage{raw})
	default:
		for k := range has {
			if !noValues[k] {
				return nil, errMasked
			}
		}
		return documentRows([]json.RawMessage{raw})
	}
	for k := range has {
		if err == nil && k != shown && !noValues[k] {
			res.Message = "only the documents are shown on a connection with masked columns, not the rest of the answer"
		}
	}
	return res, err
}

// partial finds the failures inside an answer that is itself a success: _bulk and the by-query calls.
func (s *session) partial(raw []byte) error {
	var a struct {
		Errors   bool
		Items    []map[string]bulkItem
		Failures []struct{ Cause, Reason *struct{ Reason string } }
	}
	if json.Unmarshal(raw, &a) != nil {
		return nil
	}
	if a.Errors {
		if failed, first := bulkFailures(a.Items); failed > 0 {
			return someFailed{fmt.Errorf("%d of %d operations failed (the others were applied): %s", failed, len(a.Items), s.api.Text(first))}
		}
	}
	if len(a.Failures) > 0 {
		why := "no reason given"
		for _, r := range []*struct{ Reason string }{a.Failures[0].Cause, a.Failures[0].Reason} {
			if r != nil && r.Reason != "" {
				why = r.Reason
			}
		}
		return someFailed{fmt.Errorf("%d documents failed: %s", len(a.Failures), s.api.Text(why))}
	}
	return nil
}

func (s *session) show(raw []byte, limit int, masked bool, endpoint string) (*db.Result, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return &db.Result{Message: "done"}, nil
	}
	var res *db.Result
	switch raw[0] {
	case '{':
		top, err := object(raw)
		if err != nil {
			return nil, fmt.Errorf("%s: unexpected answer: %w", s.api.Label, err)
		}
		has := map[string]json.RawMessage{}
		for _, m := range top {
			has[m.key] = m.val
		}
		extra := has["aggregations"] != nil || has["suggest"] != nil || has["profile"] != nil
		var h struct {
			Total json.RawMessage
			Hits  []json.RawMessage
		}
		switch {
		case masked && ofDocuments[endpoint]:
			res, err = maskedAnswer(endpoint, raw, has)
			if err == errMasked {
				return nil, err
			}
		case has["hits"] != nil && json.Unmarshal(has["hits"], &h) == nil && !extra:
			if anyExtra(h.Hits) { // fields, highlight, inner_hits: only the whole hit shows them
				res, err = documentRows(h.Hits)
				break
			}
			res, err = sources(h.Hits)
		case has["docs"] != nil && json.Unmarshal(has["docs"], &h.Hits) == nil && len(h.Hits) > 0 && hasSource(h.Hits[0]):
			res, err = sources(h.Hits)
		case has["_source"] != nil:
			res, err = sources([]json.RawMessage{raw})
		case has["columns"] != nil && (has["rows"] != nil || has["values"] != nil) || has["schema"] != nil && has["datarows"] != nil:
			var t table
			if err = json.Unmarshal(raw, &t); err == nil {
				res = &db.Result{HasRows: true}
				t.into(res, limit)
				if t.Cursor != "" {
					res.Truncated = true
				}
			}
		default:
			res, err = documentRows([]json.RawMessage{raw})
		}
		if err != nil {
			return nil, fmt.Errorf("%s: unexpected answer: %w", s.api.Label, err)
		}
	case '[':
		var l []json.RawMessage
		if err := json.Unmarshal(raw, &l); err != nil {
			return nil, fmt.Errorf("%s: unexpected answer: %w", s.api.Label, err)
		}
		var err error
		if res, err = documentRows(l); err != nil { // a list of plain values
			if masked {
				return nil, errMasked
			}
			res = &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "value"}}}
			for _, v := range l {
				res.Rows = append(res.Rows, []any{cell(v)})
			}
		}
	default: // text: _cat with a format of its own, _nodes/hot_threads
		if masked {
			return nil, errMasked
		}
		return &db.Result{Message: s.api.Text(string(raw))}, nil
	}
	if limit > 0 && len(res.Rows) > limit {
		res.Rows, res.Truncated = res.Rows[:limit], true
		if len(res.Docs) > limit {
			res.Docs = res.Docs[:limit]
		}
	}
	return res, nil
}

func hasSource(raw json.RawMessage) bool {
	var h struct {
		Source json.RawMessage `json:"_source"`
	}
	return json.Unmarshal(raw, &h) == nil && len(h.Source) > 0
}

func anyExtra(hits []json.RawMessage) bool {
	for _, raw := range hits {
		var h map[string]json.RawMessage
		if json.Unmarshal(raw, &h) == nil && (h["fields"] != nil || h["highlight"] != nil || h["inner_hits"] != nil) {
			return true
		}
	}
	return false
}

// sources shows the documents themselves, as the grid of a table does.
func sources(raws []json.RawMessage) (*db.Result, error) {
	hits := make([]hit, len(raws))
	for i, r := range raws {
		if err := json.Unmarshal(r, &hits[i]); err != nil {
			return nil, err
		}
	}
	return documents(hits, &meta{}, nil)
}

// documentRows shows JSON objects as rows of their members.
func documentRows(raws []json.RawMessage) (*db.Result, error) {
	res := &db.Result{HasRows: true}
	at := map[string]int{}
	for _, raw := range raws {
		ms, err := object(raw)
		if err != nil {
			return nil, err
		}
		row := make([]any, len(res.Columns), len(res.Columns)+len(ms))
		for _, m := range ms {
			c, ok := at[m.key]
			if !ok {
				c = len(res.Columns)
				at[m.key] = c
				res.Columns = append(res.Columns, db.ResultColumn{Name: m.key})
				row = append(row, nil)
			}
			row[c] = cell(m.val)
		}
		res.Rows, res.Docs = append(res.Rows, row), append(res.Docs, compose(ms))
	}
	for i, r := range res.Rows {
		res.Rows[i] = append(r, make([]any, len(res.Columns)-len(r))...)
	}
	return res, nil
}

type bulkItem struct {
	ID     string `json:"_id"`
	Status int
	Seq    *int64 `json:"_seq_no"`
	Term   *int64 `json:"_primary_term"`
	Error  *cause
}

// someFailed is the failure of a part of a request that was carried out.
type someFailed struct{ error }

func bulkFailures(items []map[string]bulkItem) (n int, first string) {
	for _, it := range items {
		for _, b := range it {
			if b.Error == nil {
				continue
			}
			if n++; n == 1 {
				first = b.Error.Reason
				if b.Error.Caused != nil && !strings.Contains(first, b.Error.Caused.Reason) {
					first += ": " + b.Error.Caused.Reason
				}
				if b.Error.Type == "version_conflict_engine_exception" {
					first = fmt.Sprintf("document %s was changed or deleted since it was read, or its _id is already taken: reload and try again", b.ID)
				}
			}
		}
	}
	return n, first
}

// Apply runs the statements in order. Consecutive changes of single documents go in one _bulk request; there is no
// transaction, so the error of a commit that failed half way says how much of it was applied.
func (s *session) Apply(ctx context.Context, stmts []db.Statement) error {
	if s.conn.ReadOnly {
		for _, st := range stmts {
			if !db.IsReadOnly("elasticsearch", st.Text) {
				return sqlbase.ErrReadOnly
			}
		}
	}
	defer s.forget()
	const batch = 500
	var done []int
	stop := func(err error, refused, unknown bool) error {
		if len(stmts) > 1 && len(done) == 0 && refused {
			err = fmt.Errorf("%w (nothing was saved)", err)
		} else if len(stmts) > 1 {
			err = fmt.Errorf("%w (%d of %d statements were already applied; %s has no transactions)", err, len(done), len(stmts), s.api.Label)
		}
		switch {
		case unknown:
			err = db.Unconfirmed(err)
		case refused && len(done) == 0:
			return db.NothingSaved(err)
		}
		return db.PartlyApplied(err, done)
	}
	fail := func(err error) error {
		refused, unknown := answer(err)
		return stop(err, refused, unknown)
	}
	var ops []docOp
	first := 0 // the statement of ops[0]
	flush := func() error {
		if len(ops) == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return notSent{err}
		}
		applied, err := s.bulk(ctx, ops)
		for _, i := range applied {
			done = append(done, first+i)
		}
		ops = nil
		return err
	}
	for i, st := range stmts {
		r, ok := db.ParseESRequest(st.Text)
		if !ok {
			return fail(notSent{fmt.Errorf("not a request: %s", st.Shown())})
		}
		if op, ok := docOpOf(r); ok {
			if op.action == "delete" && len(ops) > 0 && ops[len(ops)-1].action != "delete" { // _bulk goes on after a refused document: what is deleted last waits for its answer
				if err := flush(); err != nil {
					return fail(err)
				}
			}
			if len(ops) == 0 {
				first = i
			}
			if ops = append(ops, op); len(ops) < batch {
				continue
			}
			if err := flush(); err != nil {
				return fail(err)
			}
			continue
		}
		if err := flush(); err != nil {
			return fail(err)
		}
		if err := ctx.Err(); err != nil {
			return fail(notSent{err})
		}
		if _, err := s.request(ctx, r, 1); err != nil {
			if refused, unknown := answer(err); refused && inSteps.MatchString(r.Path) {
				return stop(err, false, unknown)
			}
			return fail(err)
		}
		done = append(done, i)
	}
	if err := flush(); err != nil {
		return fail(err)
	}
	return nil
}

// notSent is an error that came before the server saw the statement.
type notSent struct{ error }

func (e notSent) Unwrap() error { return e.error }

// inSteps finds the requests that change many documents one after the other: a refusal can come in the middle of them.
var inSteps = regexp.MustCompile(`(^|/)_(update_by_query|delete_by_query|reindex)([/?]|$)`)

// answer says what err leaves of a request. refused: the server did nothing of it. unknown: it may have done it, after a
// cancel, a lost connection or an error of the server itself. Neither: err does not say.
func answer(err error) (refused, unknown bool) {
	var ae *apiError
	switch {
	case errors.As(err, new(notSent)) || errors.Is(err, db.ErrRowGone) || httpapi.NotSent(err):
		return true, false
	case errors.As(err, &ae):
		refused = ae.status >= 400 && ae.status < 500 && ae.status != http.StatusRequestTimeout
		return refused, !refused
	case errors.Is(err, errMasked) || errors.As(err, new(someFailed)):
		return false, false
	}
	return false, true
}

// docOp is a change of one document, as _bulk takes it.
type docOp struct {
	action string
	index  string
	meta   obj
	body   string
}

// docOpOf reads the requests Plan writes back into bulk operations.
func docOpOf(r db.ESRequest) (docOp, bool) {
	path, query, _ := strings.Cut(r.Path, "?")
	seg := strings.Split(strings.TrimPrefix(path, "/"), "/")
	params, err := url.ParseQuery(query)
	if err != nil || len(seg) < 2 || len(seg) > 3 {
		return docOp{}, false
	}
	for i := range seg {
		if seg[i], err = url.PathUnescape(seg[i]); err != nil {
			return docOp{}, false
		}
	}
	op := docOp{index: seg[0], meta: obj{"_index": seg[0]}}
	switch {
	case len(seg) == 2 && r.Method == http.MethodPost && seg[1] == "_doc":
		op.action = "create"
	case len(seg) == 3 && r.Method == http.MethodPut && seg[1] == "_create":
		op.action = "create"
	case len(seg) == 3 && r.Method == http.MethodPost && seg[1] == "_update":
		op.action = "update"
	case len(seg) == 3 && r.Method == http.MethodDelete && seg[1] == "_doc":
		op.action = "delete"
	default:
		return docOp{}, false
	}
	if len(seg) == 3 {
		op.meta["_id"] = seg[2]
	}
	for k, v := range params {
		switch k {
		case "if_seq_no", "if_primary_term":
			op.meta[k] = json.Number(v[0])
		case "routing":
			op.meta[k] = v[0]
		default: // someone's own request: run it as it is written
			return docOp{}, false
		}
	}
	if op.action != "delete" {
		var b bytes.Buffer
		if json.Compact(&b, []byte(r.Body)) != nil {
			return docOp{}, false
		}
		op.body = b.String()
	}
	return op, true
}

func (s *session) bulk(ctx context.Context, ops []docOp) (applied []int, err error) {
	var b bytes.Buffer
	for _, op := range ops {
		b.WriteString(httpapi.JSON(obj{op.action: op.meta}) + "\n")
		if op.body != "" {
			b.WriteString(op.body + "\n")
		}
	}
	status, _, raw, err := s.api.Do(ctx, http.MethodPost, "/_bulk?refresh=true", map[string]string{"Content-Type": "application/x-ndjson"}, b.Bytes())
	if err != nil {
		return nil, err
	}
	if status >= 300 {
		return nil, s.refusal(status, raw)
	}
	var a struct{ Items []map[string]bulkItem }
	if err := json.Unmarshal(raw, &a); err != nil || len(a.Items) != len(ops) {
		return nil, fmt.Errorf("%s: unexpected answer to a bulk request", s.api.Label)
	}
	gone, worst := "", 0
	for i, it := range a.Items { // deleting what is not there is no error to _bulk
		for action, r := range it {
			if action == "delete" && r.Status == http.StatusNotFound && r.Error == nil || r.Error != nil && r.Error.Type == "document_missing_exception" {
				gone, r.Error = r.ID, nil
				it[action] = r
			} else if r.Error == nil {
				applied = append(applied, i)
			} else {
				worst = max(worst, r.Status)
			}
		}
	}
	failed, first := bulkFailures(a.Items)
	if failed > 0 {
		return applied, &apiError{status: worst, text: s.api.Text(first)}
	}
	if len(applied) < len(ops) {
		return applied, fmt.Errorf("document %s: %w", gone, db.ErrRowGone)
	}
	return applied, nil
}
