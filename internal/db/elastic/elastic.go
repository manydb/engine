// Package elastic is the driver for Elasticsearch (7.10 and later) and OpenSearch, over their HTTP API with net/http.
//
// Indices are the tables, aliases and data streams the views. A document is a row: its _id is the key, the top-level
// fields of the mapping are the columns, and an object or an array sits in its cell as JSON text. The editor takes SQL
// (the _sql endpoint) and raw requests (METHOD /path and a JSON body, see db.ParseESRequest). Edits are raw requests as
// well, guarded by if_seq_no and if_primary_term so that a document someone else changed is not overwritten; there are
// no transactions.
package elastic

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/httpapi"
)

func init() { db.Register(drv{}) }

type drv struct{}

func (drv) Name() string { return config.Elastic }

type session struct {
	conn    config.Connection
	api     *httpapi.Client
	info    string
	cluster string
	open    bool // OpenSearch

	mu      sync.Mutex
	metas   map[string]*meta
	walks   map[string]*walk
	streams map[string]bool // which views are data streams
	noPIT   bool            // the server or the login has no point in time
	noLong  bool            // it has no runtime fields or runs no scripts: see longText
}

// version is what a conditional write needs to know about the document it changes.
type version struct {
	index, routing string // the index behind an alias or a data stream
	seq, term      int64
}

func (drv) Open(ctx context.Context, c config.Connection, dial db.DialFunc) (db.Session, error) {
	base, err := httpapi.Endpoint(c, "http")
	if err != nil {
		return nil, err
	}
	api, err := httpapi.New("Elasticsearch", base, c, dial)
	if err != nil {
		return nil, err
	}
	auth := ""
	switch {
	case c.User != "":
		key := base64.StdEncoding.EncodeToString([]byte(c.User + ":" + c.Password))
		if c.Password != "" {
			api.Secret = append(api.Secret, key)
		}
		auth = "Basic " + key
	case c.Password != "":
		key := c.Password
		if strings.Contains(key, ":") { // id:api_key as Kibana can show it; the header wants both encoded
			key = base64.StdEncoding.EncodeToString([]byte(key))
		}
		api.Secret = append(api.Secret, key)
		auth = "ApiKey " + key
	}
	if auth != "" {
		api.Auth = func(r *http.Request, _ []byte) error {
			r.Header.Set("Authorization", auth)
			return nil
		}
	}
	s := &session{conn: c, api: api, info: "Elasticsearch", cluster: "cluster", metas: map[string]*meta{},
		walks: map[string]*walk{}, streams: map[string]bool{}}
	octx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	raw, err := s.do(octx, http.MethodGet, "/", nil)
	if err != nil {
		var ae *apiError
		if !errors.As(err, &ae) || ae.status != http.StatusForbidden { // an API key for one index may not look at the cluster
			api.Close()
			return nil, fmt.Errorf("connect to Elasticsearch: %w", err)
		}
	} else {
		var root struct {
			Cluster string `json:"cluster_name"`
			Version struct{ Number, Distribution string }
		}
		if json.Unmarshal(raw, &root) != nil || root.Version.Number == "" {
			api.Close()
			return nil, errors.New("connect to Elasticsearch: the server does not answer like Elasticsearch or OpenSearch")
		}
		if s.open = strings.EqualFold(root.Version.Distribution, "opensearch"); s.open {
			s.info, api.Label = "OpenSearch", "OpenSearch"
		}
		s.info += " " + root.Version.Number
		if root.Cluster != "" {
			s.cluster = root.Cluster
		}
	}
	for _, b := range c.Bootstrap {
		if _, err := s.Exec(octx, b, 1); err != nil {
			api.Close()
			return nil, fmt.Errorf("bootstrap (%s): %w", b, err)
		}
	}
	return s, nil
}

// apiError is a refusal: the server's type and reason.
type apiError struct {
	status int
	typ    string
	text   string
}

func (e *apiError) Error() string { return e.text }

type cause struct {
	Type, Reason, Details string
	Caused                *struct{ Reason string }        `json:"caused_by"`
	Root                  []struct{ Type, Reason string } `json:"root_cause"`
	Shards                []struct {
		Reason struct {
			Caused *struct{ Reason string } `json:"caused_by"`
		}
	} `json:"failed_shards"`
}

func (s *session) refusal(status int, raw []byte) error {
	e := &apiError{status: status, text: fmt.Sprintf("%s: %d %s", s.api.Label, status, http.StatusText(status))}
	if h := httpapi.Hint(status, "the user and password or the API key"); h != "" {
		e.text = s.api.Label + ": " + h
	}
	var body struct{ Error json.RawMessage }
	var c cause
	var text string
	switch {
	case status == http.StatusUnauthorized || json.Unmarshal(raw, &body) != nil || len(body.Error) == 0:
	case json.Unmarshal(body.Error, &text) == nil && text != "":
		e.text = text
	case json.Unmarshal(body.Error, &c) == nil && c.Reason != "":
		e.typ, e.text = c.Type, c.Reason
		if len(c.Root) > 0 && c.Root[0].Reason != "" && c.Reason == "all shards failed" {
			e.typ, e.text = c.Root[0].Type, c.Root[0].Reason
		}
		detail := c.Details // OpenSearch's SQL explains itself there
		if c.Caused != nil {
			detail = c.Caused.Reason
		}
		if len(c.Shards) > 0 && c.Shards[0].Reason.Caused != nil {
			detail = c.Shards[0].Reason.Caused.Reason
		}
		if detail != "" && !strings.Contains(e.text, detail) {
			e.text += ": " + detail
		}
	}
	e.text = s.api.Text(e.text)
	return e
}

// do is one request; an answer of 300 and above is an error.
func (s *session) do(ctx context.Context, method, path string, body any) ([]byte, error) {
	var b []byte
	if body != nil {
		b = []byte(httpapi.JSON(body))
	}
	status, _, raw, err := s.api.Do(ctx, method, path, nil, b)
	if err != nil {
		return nil, err
	}
	if status >= 300 {
		return raw, s.refusal(status, raw)
	}
	return raw, nil
}

// esc makes a name one path segment.
func esc(name string) string { return url.PathEscape(name) }

func (s *session) Caps() db.Capabilities {
	return db.Capabilities{Document: true, Editor: "sql", Dialect: "elasticsearch", DatabaseNoun: "cluster", Explain: "none",
		NoDesign: true, NoDatabases: true, NoBulkUpdate: true, Types: strings.Fields("keyword text long integer double boolean date object nested")}
}

func (s *session) ServerInfo() string { return s.info }

func (s *session) Ping(ctx context.Context) error {
	_, err := s.do(ctx, http.MethodGet, "/", nil)
	var ae *apiError
	if errors.As(err, &ae) && ae.status == http.StatusForbidden { // it answers
		return nil
	}
	return err
}

func (s *session) Close() error {
	s.mu.Lock()
	walks := s.walks
	s.walks = map[string]*walk{}
	s.mu.Unlock()
	for _, w := range walks {
		s.closePIT(w.pit)
	}
	return s.api.Close()
}

func (s *session) Databases(context.Context) ([]string, error) { return []string{s.cluster}, nil }
func (s *session) CurrentDatabase() string                     { return s.cluster }
func (s *session) UseDatabase(_ context.Context, name string) error {
	if name == s.cluster {
		return nil
	}
	return fmt.Errorf("%s: a connection is one cluster; open another connection for %q", s.api.Label, name)
}
func (s *session) Schemas(context.Context) ([]string, error)                 { return nil, nil }
func (s *session) CurrentSchema() string                                     { return "" }
func (s *session) Indexes(context.Context, db.ObjRef) ([]db.Index, error)    { return nil, nil }
func (s *session) Triggers(context.Context, db.ObjRef) ([]db.Trigger, error) { return nil, nil }
func (s *session) ForeignKeys(context.Context, db.ObjRef) ([]db.ForeignKey, error) {
	return nil, nil
}

func (s *session) Objects(ctx context.Context, _ string) ([]db.Object, error) {
	type named struct {
		Name       string
		DataStream string `json:"data_stream"`
	}
	var all struct {
		Indices     []named
		Aliases     []named
		DataStreams []named `json:"data_streams"`
	}
	raw, err := s.do(ctx, http.MethodGet, "/_resolve/index/*?expand_wildcards=open", nil)
	if err == nil {
		err = json.Unmarshal(raw, &all)
	}
	if err != nil {
		return nil, fmt.Errorf("list indices: %w", err)
	}
	var out []db.Object
	add := func(l []named, k db.Kind, detail string) {
		sort.Slice(l, func(i, j int) bool { return l[i].Name < l[j].Name })
		for _, n := range l {
			if strings.HasPrefix(n.Name, ".") || n.DataStream != "" { // the system's own, and the parts of a data stream
				continue
			}
			out = append(out, db.Object{ObjRef: db.ObjRef{Name: n.Name, Kind: k}, Detail: detail})
		}
	}
	add(all.Indices, db.KindTable, "")
	add(all.Aliases, db.KindView, "alias")
	add(all.DataStreams, db.KindView, "data stream")
	streams := map[string]bool{}
	for _, d := range all.DataStreams {
		streams[d.Name] = true
	}
	s.mu.Lock()
	s.streams = streams
	s.mu.Unlock()
	return out, nil
}

// field is one top-level entry of a mapping.
type field struct {
	name, typ string
	keyword   string // the keyword sub-field a text field can be compared and sorted by
	noExists  bool   // a binary field without doc values: no index and no query says whether it has a value
	above     int    // values longer than this are not in it, or in the keyword field itself (ignore_above); 0 = no limit
}

// exact is the field whose index holds the value as it is.
func (f field) exact() string {
	if f.keyword != "" {
		return f.keyword
	}
	return f.name
}

// meta is what filters, sorting and edits need to know about an index.
type meta struct {
	fields []field
	by     map[string]field
	index  string   // the index it belongs to; "" when there are several
	nested []string // the paths of the nested fields, at any depth: their objects are hidden documents that only a nested query reaches
}

type property struct {
	Type   string              `json:"type"`
	Above  int                 `json:"ignore_above"`
	Values bool                `json:"doc_values"`
	Inner  map[string]property `json:"properties"`
	Fields map[string]struct {
		Type  string `json:"type"`
		Above int    `json:"ignore_above"`
	} `json:"fields"`
}

// nestedPaths lists the nested fields at name and below it.
func (p property) nestedPaths(name string) (out []string) {
	if p.Type == "nested" {
		out = append(out, name)
	}
	for _, k := range slices.Sorted(maps.Keys(p.Inner)) {
		out = append(out, p.Inner[k].nestedPaths(name+"."+k)...)
	}
	return out
}

func (s *session) loadMeta(ctx context.Context, index string) (*meta, error) {
	raw, err := s.do(ctx, http.MethodGet, "/"+esc(index)+"/_mapping", nil)
	if err != nil {
		return nil, fmt.Errorf("mapping of %s: %w", index, err)
	}
	m := &meta{by: map[string]field{}}
	indices, err := object(raw)
	if err != nil {
		return nil, fmt.Errorf("mapping of %s: %w", index, err)
	}
	if len(indices) == 1 {
		m.index = indices[0].key
	}
	for _, ix := range indices { // an alias or a data stream has several
		var body struct {
			Mappings struct{ Properties json.RawMessage }
		}
		if err := json.Unmarshal(ix.val, &body); err != nil {
			return nil, fmt.Errorf("mapping of %s: %w", index, err)
		}
		if len(body.Mappings.Properties) == 0 {
			continue
		}
		props, err := object(body.Mappings.Properties)
		if err != nil {
			return nil, fmt.Errorf("mapping of %s: %w", index, err)
		}
		for _, p := range props {
			var pr property
			if err := json.Unmarshal(p.val, &pr); err != nil || pr.Type == "alias" { // an alias has no value of its own in the document
				continue
			}
			for _, path := range pr.nestedPaths(p.key) {
				if !slices.Contains(m.nested, path) {
					m.nested = append(m.nested, path)
				}
			}
			f := field{name: p.key, typ: pr.Type, above: pr.Above, noExists: pr.Type == "binary" && !pr.Values}
			if f.typ == "" {
				f.typ = "object"
			}
			if f.typ == "text" {
				best := ""
				f.above = 0
				for n, sub := range pr.Fields {
					if sub.Type == "keyword" && (best == "" || n < best) {
						best, f.above = n, sub.Above
					}
				}
				if best != "" {
					f.keyword = p.key + "." + best
				}
			}
			if have, dup := m.by[p.key]; dup { // the first index says what the field is; the shortest limit holds
				if f.above > 0 && f.exact() == have.exact() && (have.above == 0 || f.above < have.above) {
					have.above = f.above
					m.by[p.key] = have
				}
				continue
			}
			m.fields, m.by[p.key] = append(m.fields, f), f
		}
	}
	s.mu.Lock()
	s.metas[index] = m
	s.mu.Unlock()
	return m, nil
}

func (s *session) metaOf(ctx context.Context, index string) (*meta, error) {
	s.mu.Lock()
	m := s.metas[index]
	s.mu.Unlock()
	if m != nil {
		return m, nil
	}
	return s.loadMeta(ctx, index)
}

// OneTable is db.TableResolver: an alias, a data stream or a pattern answers with the names of its indices.
func (s *session) OneTable(ctx context.Context, name string) bool {
	m, err := s.metaOf(ctx, name)
	return err == nil && m.index == name
}

func (s *session) forget() {
	s.mu.Lock()
	s.metas = map[string]*meta{}
	s.mu.Unlock()
}

func (s *session) Columns(ctx context.Context, ref db.ObjRef) ([]db.Column, error) {
	m, err := s.loadMeta(ctx, ref.Name)
	if err != nil {
		return nil, err
	}
	out := []db.Column{{Name: "_id", Type: "_id", PK: true, HasDef: true, Extra: "made by the server when left out"}}
	for _, f := range m.fields {
		c := db.Column{Name: f.name, Type: f.typ, Nullable: true}
		if f.keyword != "" {
			c.Extra = "also " + f.keyword
		}
		out = append(out, c)
	}
	return out, nil
}

// madeByServer are the index settings the server writes itself and refuses in a create request.
var madeByServer = map[string]bool{"creation_date": true, "uuid": true, "version": true, "provided_name": true, "resize": true, "history": true}

func (s *session) DDL(ctx context.Context, ref db.ObjRef) (string, error) {
	raw, err := s.do(ctx, http.MethodGet, "/"+esc(ref.Name), nil)
	if err != nil {
		return "", fmt.Errorf("definition of %s: %w", ref.Name, err)
	}
	var all map[string]struct {
		Aliases, Mappings json.RawMessage
		Settings          struct{ Index map[string]json.RawMessage }
	}
	if err := json.Unmarshal(raw, &all); err != nil {
		return "", fmt.Errorf("definition of %s: %w", ref.Name, err)
	}
	names := make([]string, 0, len(all))
	for n := range all {
		names = append(names, n)
	}
	sort.Strings(names)
	if _, index := all[ref.Name]; !index { // an alias: the request that makes it point to its indices
		var acts []any
		for _, n := range names {
			if strings.HasPrefix(n, ".ds-") {
				return "", fmt.Errorf("%s is a data stream: its definition is its index template (GET /_index_template)", ref.Name)
			}
			var aliases map[string]map[string]json.RawMessage
			if err := json.Unmarshal(all[n].Aliases, &aliases); err != nil {
				return "", fmt.Errorf("definition of %s: %w", ref.Name, err)
			}
			add := obj{"index": n, "alias": ref.Name} // and its filter, routing and flags: added again without them, it loses them
			for k, v := range aliases[ref.Name] {
				add[k] = v
			}
			acts = append(acts, obj{"add": add})
		}
		return "POST /_aliases\n" + pretty(obj{"actions": acts}), nil
	}
	ix := all[ref.Name]
	set := obj{}
	for k, v := range ix.Settings.Index {
		if !madeByServer[k] {
			set[k] = v
		}
	}
	def := obj{"mappings": ix.Mappings, "settings": obj{"index": set}}
	if a := string(bytes.TrimSpace(ix.Aliases)); a != "" && a != "{}" {
		def["aliases"] = ix.Aliases
	}
	return "PUT /" + esc(ref.Name) + "\n" + pretty(def), nil
}

func (s *session) Script(ctx context.Context, kind db.ScriptKind, ref db.ObjRef) (string, error) {
	switch kind {
	case db.ScriptCreate:
		return s.DDL(ctx, ref)
	case db.ScriptDrop, db.ScriptTruncate:
		op := db.OpDropObject
		if kind == db.ScriptTruncate {
			op = db.OpTruncate
		}
		st, err := s.PlanAdmin(op, ref, nil)
		if err != nil {
			return "", err
		}
		return st[0].Text, nil
	case db.ScriptSelectTop:
		return "GET /" + esc(ref.Name) + "/_search\n" + `{"size": 100}`, nil
	}
	return "", fmt.Errorf("unknown script kind %q", kind)
}

func pretty(v any) string {
	var b bytes.Buffer
	if json.Indent(&b, []byte(httpapi.JSON(v)), "", "  ") != nil {
		return httpapi.JSON(v)
	}
	return b.String()
}

type member struct {
	key string
	val json.RawMessage
}

// object reads a JSON object with its members in their order; a Go map would lose it.
func object(raw []byte) ([]member, error) {
	d := json.NewDecoder(bytes.NewReader(raw))
	t, err := d.Token()
	if err != nil {
		return nil, err
	}
	if t != json.Delim('{') {
		return nil, errors.New("not a JSON object")
	}
	var out []member
	for d.More() {
		k, err := d.Token()
		if err != nil {
			return nil, err
		}
		var v json.RawMessage
		if err := d.Decode(&v); err != nil {
			return nil, err
		}
		out = append(out, member{k.(string), v})
	}
	_, err = d.Token()
	return out, err
}

// cell is a JSON value in the grid: scalars as Go values with every digit, objects and arrays as their own text.
func cell(raw json.RawMessage) any {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if raw[0] == '{' || raw[0] == '[' {
		var b bytes.Buffer
		if json.Compact(&b, raw) == nil {
			return b.String()
		}
		return string(raw)
	}
	var v any
	if httpapi.Decode(raw, &v) != nil {
		return string(raw)
	}
	return httpapi.Value(v)
}

var _ db.Session = (*session)(nil)
