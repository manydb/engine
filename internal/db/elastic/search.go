package elastic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf16"

	"manydb/internal/db"
	"manydb/internal/db/httpapi"
)

// Paging. from + size ends at 10,000 documents (index.max_result_window), so pages go through a point in time (a frozen
// view of the index) and search_after. A walk remembers where its pages started: the next page, or going back one, costs
// one search. Without a point in time (an old server, a login without the right) from + size is what is left.

const (
	keepAlive = "2m"
	maxWindow = 10000
	maxWalks  = 4
)

type obj = map[string]any

type walk struct {
	pit   string
	sort  []any
	marks map[int][]json.RawMessage // offset -> the search_after values that lead there
	used  time.Time
}

type hit struct {
	Index   string            `json:"_index"`
	ID      string            `json:"_id"`
	Routing string            `json:"_routing"`
	Seq     *int64            `json:"_seq_no"`
	Term    *int64            `json:"_primary_term"`
	Source  json.RawMessage   `json:"_source"`
	Sort    []json.RawMessage `json:"sort"`
}

func (s *session) Rows(ctx context.Context, q db.RowQuery) (*db.Result, error) {
	start := time.Now()
	m, err := s.metaOf(ctx, q.Name)
	if err != nil {
		return nil, err
	}
	order, err := m.order(q.Sort)
	if err != nil {
		return nil, err
	}
	var hits []hit
	long, err := s.filtered(m, q.Filters, func(query any, fields obj) error {
		body := obj{"query": query, "track_total_hits": false, "seq_no_primary_term": true}
		if len(fields) > 0 {
			body["runtime_mappings"] = fields
		}
		if len(q.Columns) > 0 {
			body["_source"] = q.Columns
		}
		hits, err = s.page(ctx, q.Name, body, order, q.Offset, q.Limit)
		return err
	})
	if err != nil {
		return nil, err
	}
	res, err := documents(hits, m, q.Columns)
	if err != nil {
		return nil, err
	}
	if q.AsStored { // rows that can be edited: a later write is conditional on what this read saw
		for c, col := range res.Columns {
			for i, h := range hits {
				if col.Name == "_id" && h.Seq != nil && h.Term != nil {
					res.Rows[i][c] = db.RowID{ID: h.ID, Version: version{h.Index, h.Routing, *h.Seq, *h.Term}}
				}
			}
		}
	}
	if res.Message, err = s.unsearched(ctx, q.Name, long); err != nil {
		return nil, err
	}
	res.Duration = time.Since(start)
	return res, nil
}

// page reads limit documents after offset (limit <= 0: all of them).
func (s *session) page(ctx context.Context, index string, body obj, order []any, offset, limit int) ([]hit, error) {
	key := index + "\x00" + httpapi.JSON(body["query"]) + "\x00" + httpapi.JSON(order)
	s.mu.Lock()
	w, plain := s.walks[key], s.noPIT
	s.mu.Unlock()
	if plain {
		return s.plain(ctx, index, body, order, offset, limit)
	}
	if offset == 0 { // the first page starts over: it must show what is there now
		w = nil
	}
	for fresh := w == nil; ; {
		if w == nil {
			var err error
			if w, err = s.openWalk(ctx, index, order); err != nil {
				var ae *apiError
				if !errors.As(err, &ae) || ae.typ == "index_not_found_exception" {
					return nil, err
				}
				return s.plain(ctx, index, body, order, offset, limit)
			}
			s.keep(key, w)
		}
		hits, end, err := s.follow(ctx, w, body, offset, limit)
		var ae *apiError
		if errors.As(err, &ae) {
			if strings.Contains(ae.text, "_shard_doc") { // a point in time, but not its tiebreaker (7.10, 7.11)
				s.drop(key, w)
				s.mu.Lock()
				s.noPIT = true
				s.mu.Unlock()
				return s.plain(ctx, index, body, order, offset, limit)
			}
			if !fresh && ae.status == http.StatusNotFound { // it timed out: walk there again in a new one
				s.drop(key, w)
				w, fresh = nil, true
				continue
			}
		}
		if err != nil || end && offset == 0 { // everything fitted on one page: nothing to come back for
			s.drop(key, w)
		}
		return hits, err
	}
}

func (s *session) openWalk(ctx context.Context, index string, order []any) (*walk, error) {
	path, tie := "/"+esc(index)+"/_pit?keep_alive="+keepAlive, []any{map[string]string{"_shard_doc": "asc"}}
	if s.open { // an _id is unique in one index only, and an alias can have several
		path, tie = "/"+esc(index)+"/_search/point_in_time?keep_alive="+keepAlive, []any{map[string]string{"_index": "asc"}, map[string]string{"_id": "asc"}}
	}
	raw, err := s.do(ctx, http.MethodPost, path, nil)
	if err != nil {
		return nil, err
	}
	var p struct {
		ID  string `json:"id"`
		Pit string `json:"pit_id"`
	}
	if err := json.Unmarshal(raw, &p); err != nil || p.ID == "" && p.Pit == "" {
		return nil, &apiError{status: http.StatusBadRequest, text: "no point in time"}
	}
	return &walk{pit: p.ID + p.Pit, sort: append(append([]any{}, order...), tie...), marks: map[int][]json.RawMessage{0: nil}}, nil
}

// follow reads a page of a walk; end says that no document follows it.
func (s *session) follow(ctx context.Context, w *walk, body obj, offset, limit int) (out []hit, end bool, err error) {
	s.mu.Lock()
	at := 0
	for o := range w.marks {
		if o <= offset && o > at {
			at = o
		}
	}
	after, pit := w.marks[at], w.pit
	s.mu.Unlock()
	for limit <= 0 || at < offset+limit {
		req := obj{"pit": map[string]string{"id": pit, "keep_alive": keepAlive}, "sort": w.sort}
		for k, v := range body {
			req[k] = v
		}
		n := 1000
		if at < offset { // on the way there: only the place matters
			n = min(maxWindow, offset-at)
			req["_source"], req["seq_no_primary_term"] = false, false
		} else if limit > 0 {
			n = min(maxWindow, offset+limit-at)
		}
		req["size"] = n
		if after != nil {
			req["search_after"] = after
		}
		hits, next, err := s.search(ctx, "/_search?allow_partial_search_results=false", req)
		if err != nil {
			return nil, false, err
		}
		if next != "" {
			pit = next
		}
		if at >= offset {
			out = append(out, hits...)
		}
		at += len(hits)
		if len(hits) < n {
			return out, true, nil
		}
		after = hits[len(hits)-1].Sort
		s.mu.Lock()
		w.marks[at], w.used, w.pit = after, time.Now(), pit
		s.mu.Unlock()
	}
	return out, false, nil
}

// plain pages with from + size.
func (s *session) plain(ctx context.Context, index string, body obj, order []any, offset, limit int) ([]hit, error) {
	if limit <= 0 {
		limit = maxWindow - offset
	}
	if offset+limit > maxWindow || limit <= 0 {
		return nil, fmt.Errorf("%s pages through at most %d documents without a point in time: filter them", s.api.Label, maxWindow)
	}
	req := obj{"from": offset, "size": limit}
	if len(order) > 0 {
		req["sort"] = order
	}
	for k, v := range body {
		req[k] = v
	}
	hits, _, err := s.search(ctx, "/"+esc(index)+"/_search?allow_partial_search_results=false&preference=manydb", req)
	return hits, err
}

func (s *session) search(ctx context.Context, path string, req obj) ([]hit, string, error) {
	raw, err := s.do(ctx, http.MethodPost, path, req)
	if err != nil {
		return nil, "", err
	}
	var ans struct {
		Pit      string `json:"pit_id"`
		TimedOut bool   `json:"timed_out"`
		Hits     struct{ Hits []hit }
	}
	if err := json.Unmarshal(raw, &ans); err != nil {
		return nil, "", fmt.Errorf("%s: unexpected answer to a search: %w", s.api.Label, err)
	}
	if ans.TimedOut {
		return nil, "", fmt.Errorf("%s: the search timed out before it had every document", s.api.Label)
	}
	return ans.Hits.Hits, ans.Pit, nil
}

// keep stores a walk and closes the one that was not used for longest when there are too many.
func (s *session) keep(key string, w *walk) {
	s.mu.Lock()
	w.used = time.Now()
	var old []string
	if o := s.walks[key]; o != nil && o != w {
		old = append(old, o.pit)
	}
	s.walks[key] = w
	for len(s.walks) > maxWalks {
		first := ""
		for k, x := range s.walks {
			if k != key && (first == "" || x.used.Before(s.walks[first].used)) {
				first = k
			}
		}
		old = append(old, s.walks[first].pit)
		delete(s.walks, first)
	}
	s.mu.Unlock()
	for _, id := range old {
		go s.closePIT(id)
	}
}

func (s *session) drop(key string, w *walk) {
	s.mu.Lock()
	if s.walks[key] == w {
		delete(s.walks, key)
	}
	id := w.pit
	s.mu.Unlock()
	go s.closePIT(id)
}

func (s *session) closePIT(id string) {
	ctx, done := context.WithTimeout(context.Background(), 2*time.Second)
	defer done()
	if s.open {
		s.do(ctx, http.MethodDelete, "/_search/point_in_time", obj{"pit_id": []string{id}})
		return
	}
	s.do(ctx, http.MethodDelete, "/_pit", obj{"id": id})
}

// documents turns hits into rows: _id, the fields of the mapping, then fields only the documents have.
func documents(hits []hit, m *meta, only []string) (*db.Result, error) {
	res := &db.Result{HasRows: true}
	at := map[string]int{}
	add := func(name, typ string) {
		at[name] = len(res.Columns)
		res.Columns = append(res.Columns, db.ResultColumn{Name: name, Type: typ})
	}
	if len(only) > 0 {
		for _, c := range only {
			typ := m.by[c].typ
			if c == "_id" {
				typ = "_id"
			}
			add(c, typ)
		}
	} else {
		add("_id", "_id")
		for _, f := range m.fields {
			add(f.name, f.typ)
		}
	}
	for _, h := range hits {
		var doc []member
		if len(h.Source) > 0 {
			var err error
			if doc, err = object(h.Source); err != nil {
				return nil, fmt.Errorf("document %s: %w", h.ID, err)
			}
		}
		if _, dup := at["_id"]; dup || len(only) == 0 {
			doc = append([]member{{"_id", json.RawMessage(httpapi.JSON(h.ID))}}, doc...)
		}
		row := make([]any, len(res.Columns), len(res.Columns)+1)
		for _, f := range doc {
			c, ok := at[f.key]
			if !ok {
				if len(only) > 0 {
					continue
				}
				add(f.key, "")
				c, row = len(row), append(row, nil)
			}
			row[c] = cell(f.val)
		}
		res.Rows, res.Docs = append(res.Rows, row), append(res.Docs, compose(doc))
	}
	for i, r := range res.Rows {
		res.Rows[i] = append(r, make([]any, len(res.Columns)-len(r))...)
	}
	return res, nil
}

// compose writes members back as one JSON object, every value as the server sent it.
func compose(ms []member) string {
	var b strings.Builder
	b.WriteByte('{')
	for i, m := range ms {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(httpapi.JSON(m.key) + ":")
		b.WriteString(strings.TrimSpace(string(m.val)))
	}
	b.WriteByte('}')
	return b.String()
}

func (s *session) Count(ctx context.Context, q db.RowQuery, _ bool) (db.Count, error) {
	m, err := s.metaOf(ctx, q.Name)
	if err != nil {
		return db.Count{}, err
	}
	var n db.Count
	_, err = s.filtered(m, q.Filters, func(query any, fields obj) error {
		n, err = s.count(ctx, q.Name, query, fields)
		return err
	})
	return n, err
}

func (s *session) count(ctx context.Context, index string, query any, fields obj) (db.Count, error) {
	path, body := "/"+esc(index)+"/_count", obj{"query": query}
	if len(fields) > 0 { // _count takes no runtime fields
		path, body = "/"+esc(index)+"/_search", obj{"query": query, "runtime_mappings": fields, "size": 0, "track_total_hits": true}
	}
	raw, err := s.do(ctx, http.MethodPost, path, body)
	if err != nil {
		return db.Count{}, fmt.Errorf("count: %w", err)
	}
	var ans struct {
		Count  int64
		Shards struct{ Failed int } `json:"_shards"`
		Hits   struct{ Total struct{ Value int64 } }
	}
	if err := json.Unmarshal(raw, &ans); err != nil {
		return db.Count{}, fmt.Errorf("count: %w", err)
	}
	return db.Count{N: ans.Count + ans.Hits.Total.Value, Exact: ans.Shards.Failed == 0}, nil
}

// longText is how filters reach the texts that are longer than their field's ignore_above. Such a text is in no index, but
// the document names the field in _ignored. A runtime field reads it from there: only those documents run the script.
type longText struct {
	off    bool // no runtime fields here: the filter looks at the index only
	fields obj  // the runtime fields the query needs
	missed map[string]field
	notes  []string // what else the filters could not look into
}

// longSource emits the long texts of a field. A list can hold short ones too, which are in the index, and the server ends the
// search when a script emits more than 100 values or 1,000,000 characters.
const longSource = `List todo = new ArrayList(); todo.add(params._source[params.f]); int n = 0; int size = 0;
while (!todo.isEmpty()) {
  def v = todo.remove(0);
  if (v instanceof List) { todo.addAll(0, v); continue; }
  if (v == null) { continue; }
  String s = v.toString();
  if (s.length() <= params.above || n == 100 || size + s.length() > 1000000) { continue; }
  n++; size += s.length(); emit(s);
}`

// or widens q, a query on x's index, to the long texts: ask makes the same query for the runtime field it is given.
func (l *longText) or(x field, q any, ask func(name string) any) any {
	if x.above <= 0 {
		return q
	}
	if l.off {
		l.missed[x.name] = x
		return q
	}
	name := "manydb_long_" + x.name
	l.fields[name] = obj{"type": "keyword", "script": obj{"source": longSource, "params": obj{"f": x.name, "above": x.above}}}
	return either(q, obj{"bool": obj{"filter": []any{ignored(x), ask(name)}}})
}

// ignored finds the documents with a value of x that its index left out.
func ignored(x field) any { return obj{"term": obj{"_ignored": obj{"value": x.exact()}}} }

// filtered runs a search with the filters, once more without runtime fields where the server refuses those (OpenSearch,
// Elasticsearch before 7.11, a cluster that allows no scripts).
func (s *session) filtered(m *meta, fs db.FilterSet, run func(query any, fields obj) error) (*longText, error) {
	try := func(off bool) (*longText, error) {
		l := &longText{off: off, fields: obj{}, missed: map[string]field{}}
		query, err := m.query(fs, l)
		if err != nil {
			return l, err
		}
		return l, run(query, l.fields)
	}
	s.mu.Lock()
	off := s.noLong
	s.mu.Unlock()
	l, err := try(off)
	var ae *apiError
	if len(l.fields) > 0 && errors.As(err, &ae) && ae.status == http.StatusBadRequest && (strings.Contains(ae.text, "runtime") || strings.Contains(ae.text, "script")) {
		if l, err = try(true); err == nil {
			s.mu.Lock()
			s.noLong = true
			s.mu.Unlock()
		}
	}
	return l, err
}

// unsearched says which documents the filters could not look into, "" for none.
func (s *session) unsearched(ctx context.Context, index string, l *longText) (string, error) {
	out := slices.Clone(l.notes)
	for _, name := range slices.Sorted(maps.Keys(l.missed)) {
		x := l.missed[name]
		n, err := s.count(ctx, index, ignored(x), nil)
		if err != nil {
			return "", err
		}
		if n.N > 0 {
			docs := "1 document has"
			if n.N > 1 {
				docs = fmt.Sprintf("%d documents have", n.N)
			}
			out = append(out, fmt.Sprintf("%s a longer text in %s than its index keeps (%d characters), and the filter could not look into it", docs, name, x.above))
		}
	}
	return strings.Join(out, "; "), nil
}

// order renders the sort. Ascending _id alone means "every document once, in any fixed order" (that is how an export
// walks a table), which the tiebreaker of a walk already gives; servers may refuse to sort by _id.
func (m *meta) order(sorts []db.Sort) ([]any, error) {
	out := []any{}
	for _, x := range sorts {
		dir := "asc"
		if x.Desc {
			dir = "desc"
		}
		if x.Column == "_id" {
			if x.Desc {
				out = append(out, obj{"_id": dir})
			}
			continue
		}
		f := m.by[x.Column]
		name := x.Column
		switch {
		case f.keyword != "":
			name = f.keyword
		case f.typ == "text":
			return nil, fmt.Errorf("%s cannot be sorted: it is analyzed text without a keyword sub-field", x.Column)
		case f.typ == "object" || f.typ == "nested":
			return nil, fmt.Errorf("%s cannot be sorted: it holds objects", x.Column)
		}
		out = append(out, obj{name: map[string]string{"order": dir, "missing": "_last", "unmapped_type": "keyword"}})
	}
	return out, nil
}

// query turns the filter bar into the query language.
func (m *meta) query(fs db.FilterSet, l *longText) (any, error) {
	var parts []any
	for _, f := range fs.Active() {
		if f.Column == db.RawColumn && strings.TrimSpace(f.Value) == "" {
			continue
		}
		c, err := m.clause(f, l)
		if err != nil {
			return nil, err
		}
		parts = append(parts, c)
	}
	switch {
	case len(parts) == 0:
		return obj{"match_all": obj{}}, nil
	case fs.Or:
		return either(parts...), nil
	}
	return obj{"bool": obj{"filter": parts}}, nil
}

func not(q any) any { return obj{"bool": obj{"must_not": []any{q}}} }

func either(qs ...any) any {
	return obj{"bool": obj{"should": qs, "minimum_should_match": 1}}
}

// likePattern turns a LIKE pattern (% _ and a backslash escape) into a wildcard one.
func likePattern(v string) string {
	var b strings.Builder
	for i := 0; i < len(v); i++ {
		switch c := v[i]; c {
		case '\\':
			if i++; i < len(v) {
				b.WriteString(wildEscape(v[i : i+1]))
			}
		case '%':
			b.WriteByte('*')
		case '_':
			b.WriteByte('?')
		default:
			b.WriteString(wildEscape(v[i : i+1]))
		}
	}
	return b.String()
}

func wildEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, "*", `\*`, "?", `\?`).Replace(s)
}

// queryEscape quotes the characters the query_string syntax reads; < and > cannot be escaped, so ? stands for them.
func queryEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '<' || r == '>':
			b.WriteByte('?')
			continue
		case strings.ContainsRune(`+-=&|!(){}[]^"~*?:\/ `, r):
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}

// anyIn looks for v in the values of every field that the pattern names; nil: not an operator for that.
func anyIn(op, v, fields string) any {
	all := func(q string) any {
		return obj{"query_string": obj{"query": q, "fields": []string{fields}, "lenient": true, "analyze_wildcard": true}}
	}
	switch op {
	case "=":
		return obj{"multi_match": obj{"query": v, "type": "phrase", "fields": []string{fields}, "lenient": true}}
	case "Contains":
		return all("*" + queryEscape(v) + "*")
	case "Has prefix":
		return all(queryEscape(v) + "*")
	case "Has suffix":
		return all("*" + queryEscape(v))
	}
	return nil
}

// nested asks q of the objects at path. An alias can have an index without that field.
func nested(path string, q any) any {
	return obj{"nested": obj{"path": path, "ignore_unmapped": true, "query": q}}
}

// inNested is anyIn for the nested fields at path and below it, "" for all.
func (m *meta) inNested(path, op, v string) any {
	var qs []any
	for _, p := range m.nested {
		if path == "" || within(p, path) {
			qs = append(qs, nested(p, anyIn(op, v, p+".*")))
		}
	}
	return either(qs...)
}

func within(name, path string) bool { return name == path || strings.HasPrefix(name, path+".") }

// raw is a condition in the Lucene syntax Kibana takes. It reads the document itself, so one about a nested field is asked of
// that field's objects; the two cannot be mixed in one query, and NOT means something else there.
func (m *meta) raw(q string, l *longText) (any, error) {
	var out any = obj{"query_string": obj{"query": q}}
	if len(m.nested) == 0 {
		return out, nil
	}
	fields, bare, not := rawFields(q)
	path, mixed := "", bare
	for _, f := range fields {
		at := ""
		for _, p := range m.nested {
			if within(f, p) && len(p) > len(at) {
				at = p
			}
		}
		if at == "" || path != "" && at != path {
			mixed = true
		}
		if at != "" {
			path = at
		}
	}
	switch {
	case path == "" && bare:
		l.notes = append(l.notes, fmt.Sprintf("the raw condition did not look into the nested field %s: name the field, e.g. %s.city:Oslo", strings.Join(m.nested, ", "), m.nested[0]))
	case path != "" && (mixed || not):
		return nil, fmt.Errorf("%s is a nested field: a raw condition on it holds only its own fields and no NOT, e.g. %s.city:Oslo. Put the rest in another filter", path, path)
	case path != "":
		return nested(path, out), nil
	}
	return out, nil
}

// rawFields reads which fields a query string names, whether it has words without a field, and whether something is negated.
func rawFields(q string) (fields []string, bare, not bool) {
	var groups []bool // for each open bracket: a field stands before it
	named := false    // the field of the next term was named
	term := func() {
		bare = bare || !named && (len(groups) == 0 || !groups[len(groups)-1])
		named = false
	}
	until := func(i int, ends string) int { // the index after the closing character
		for i++; i < len(q); i++ {
			if q[i] == '\\' {
				i++
			} else if strings.IndexByte(ends, q[i]) >= 0 {
				return i + 1
			}
		}
		return len(q)
	}
	for i := 0; i < len(q); {
		switch c := q[i]; c {
		case ' ', '\t', '\n', '\r', '+', '&', '|':
			i++
		case '-', '!':
			not = true
			i++
		case '(':
			groups = append(groups, named || len(groups) > 0 && groups[len(groups)-1])
			named = false
			i++
		case ')':
			groups = groups[:max(0, len(groups)-1)]
			i++
		case '^', '~': // a boost or a distance, not a term
			for i++; i < len(q) && (q[i] == '.' || q[i] >= '0' && q[i] <= '9'); i++ {
			}
		case '"', '/':
			term()
			i = until(i, string(c))
		case '[', '{':
			term()
			i = until(i, "]}")
		default:
			var word strings.Builder
			for ; i < len(q) && !strings.ContainsRune(" \t\n\r()[]{}\":^~", rune(q[i])); i++ {
				if q[i] == '\\' && i+1 < len(q) {
					i++
				}
				word.WriteByte(q[i])
			}
			w := word.String()
			if w == "" { // a stray ] or :
				i++
				continue
			}
			if i < len(q) && q[i] == ':' {
				i++
				if named = true; w != "_exists_" {
					fields = append(fields, w)
				} else { // its value is a field
					j := i + strings.IndexAny(q[i:]+" ", " \t\n\r()")
					fields = append(fields, strings.Trim(q[i:j], `"`))
				}
				continue
			}
			switch w {
			case "AND", "OR":
			case "NOT":
				not = true
			default:
				term()
			}
		}
	}
	return fields, bare, not
}

func (m *meta) clause(f db.Filter, l *longText) (any, error) {
	switch f.Column {
	case db.RawColumn: // the Lucene syntax Kibana takes
		return m.raw(f.Value, l)
	case db.AnyColumn:
		op := f.Op
		if op == "Not contains" {
			op = "Contains"
		}
		q := anyIn(op, f.Value, "*")
		if q == nil {
			return nil, fmt.Errorf("%s needs a column", f.Op)
		}
		if len(m.nested) > 0 {
			q = either(q, m.inNested("", op, f.Value))
		}
		if op != f.Op {
			q = not(q)
		}
		return q, nil
	case "_id":
		ids := func(v ...string) any { return obj{"ids": obj{"values": v}} }
		switch f.Op {
		case "=":
			return ids(f.Value), nil
		case "<>":
			return not(ids(f.Value)), nil
		case "IN":
			return ids(db.SplitList(f.Value)...), nil
		case "NOT IN":
			return not(ids(db.SplitList(f.Value)...)), nil
		}
		return nil, errors.New("_id can only be compared with =, <>, IN and NOT IN")
	}
	x := m.by[f.Column]
	var exists any = obj{"exists": obj{"field": f.Column}}
	if x.typ == "nested" {
		exists = obj{"nested": obj{"path": f.Column, "query": obj{"match_all": obj{}}}}
	}
	if x.above > 0 && x.typ != "text" {
		exists = either(exists, ignored(x))
	}
	if x.noExists && (f.Op == "IS NULL" || f.Op == "IS NOT NULL") {
		return nil, fmt.Errorf("%s is a binary field, and its index does not say which documents have a value", f.Column)
	}
	switch f.Op {
	case "IS NULL":
		return not(exists), nil
	case "IS NOT NULL":
		return exists, nil
	}
	if x.typ == "nested" {
		if op := strings.Replace(f.Op, "Not contains", "Contains", 1); anyIn(op, "", "*") != nil {
			q := m.inNested(f.Column, op, f.Value)
			if op != f.Op {
				q = obj{"bool": obj{"must": []any{exists}, "must_not": []any{q}}}
			}
			return q, nil
		}
	}
	if x.typ == "object" || x.typ == "nested" {
		return nil, fmt.Errorf("%s holds objects: write a raw condition, e.g. %s.city:Oslo", f.Column, f.Column)
	}
	name, textual := x.exact(), x.typ == "text" || x.typ == "keyword" || x.typ == "wildcard" || x.typ == "constant_keyword" || x.typ == ""
	if x.name == "" { // not in the mapping
		name = f.Column
	}
	equal := func(v string) any {
		is := func(name string) any { return obj{"term": obj{name: obj{"value": v}}} }
		switch {
		case x.typ == "text" && x.keyword == "": // only the analyzed words are indexed
			return obj{"match_phrase": obj{f.Column: v}}
		case x.above == 0 || len(utf16.Encode([]rune(v))) <= x.above: // a longer text is not equal to this one
			return is(name)
		case l.off && x.typ == "text":
			return obj{"match_phrase": obj{f.Column: v}}
		}
		return l.or(x, is(name), is)
	}
	wild := func(p string, fold bool) any {
		w := obj{"value": p}
		if fold {
			w["case_insensitive"] = true
		}
		like := func(name string) any { return obj{"wildcard": obj{name: w}} }
		return l.or(x, like(name), like)
	}
	between := func(limits obj) any {
		in := func(name string) any { return obj{"range": obj{name: limits}} }
		return l.or(x, in(name), in)
	}
	// but: what SQL answers for a missing value is neither yes nor no, so NOT leaves those documents out
	but := func(q any) any { return obj{"bool": obj{"must": []any{exists}, "must_not": []any{q}}} }
	contains := func() any {
		if x.typ == "text" && (l.off || x.above == 0) { // long values are not in the keyword sub-field; their words are in the text
			return either(wild("*"+wildEscape(f.Value)+"*", true), obj{"match_phrase": obj{f.Column: f.Value}})
		}
		return wild("*"+wildEscape(f.Value)+"*", true)
	}
	if !textual && !db.ComparesValues(f.Op) {
		return nil, fmt.Errorf("%s only works on text and keyword fields; %s is %s", f.Op, f.Column, x.typ)
	}
	switch f.Op {
	case "=":
		return equal(f.Value), nil
	case "<>":
		return but(equal(f.Value)), nil
	case "<", ">", "<=", ">=":
		op := map[string]string{"<": "lt", ">": "gt", "<=": "lte", ">=": "gte"}[f.Op]
		return between(obj{op: f.Value}), nil
	case "BETWEEN", "NOT BETWEEN":
		lo, hi, err := db.SplitBetween(f.Value)
		if err != nil {
			return nil, err
		}
		r := between(obj{"gte": lo, "lte": hi})
		if f.Op == "BETWEEN" {
			return r, nil
		}
		return but(r), nil
	case "IN", "NOT IN":
		var qs []any
		for _, v := range db.SplitList(f.Value) {
			qs = append(qs, equal(v))
		}
		if len(qs) == 0 {
			return nil, fmt.Errorf("%s needs at least one value", f.Op)
		}
		if f.Op == "IN" {
			return either(qs...), nil
		}
		return but(either(qs...)), nil
	case "Contains":
		return contains(), nil
	case "Not contains":
		return but(contains()), nil
	case "LIKE", "Has prefix", "Has suffix":
		if x.typ == "text" && x.keyword == "" {
			return nil, fmt.Errorf("%s has no keyword sub-field, so only its words can be searched: use Contains", f.Column)
		}
		switch f.Op {
		case "LIKE":
			return wild(likePattern(f.Value), false), nil
		case "Has prefix":
			return wild(wildEscape(f.Value)+"*", true), nil
		}
		return wild("*"+wildEscape(f.Value), true), nil
	}
	return nil, fmt.Errorf("unknown filter operator %q", f.Op)
}
