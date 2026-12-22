package elastic

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"

	"manydb/internal/db"
	"manydb/internal/db/httpapi"
)

// Plan writes one request per change. An update sends only the changed fields.
func (s *session) Plan(changes []db.Change) ([]db.Statement, error) {
	var out []db.Statement
	for _, c := range changes {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		m, err := s.metaOf(ctx, c.Name)
		cancel()
		if err != nil {
			return nil, err
		}
		text, err := s.planOne(m, c)
		if err != nil {
			return nil, err
		}
		out = append(out, db.Statement{Text: text})
	}
	return out, nil
}

func (s *session) planOne(m *meta, c db.Change) (string, error) {
	var set []member
	var unset []string
	whole := false // an object in a partial document would be merged into the old one instead of replacing it
	id := ""
	for _, kv := range c.Set {
		if kv.Col == "_id" {
			switch {
			case c.Kind == db.Update:
				return "", errors.New("the _id of a document cannot change: add a new document and delete this one")
			case kv.Val == db.Default || db.IsNull(kv.Val) || kv.Val == db.Empty:
			default:
				id = db.FormatValue(kv.Val)
			}
			continue
		}
		f, ok := m.by[kv.Col]
		if !ok {
			return "", fmt.Errorf("%s is not in the mapping of %s: change it with a raw request", kv.Col, c.Name)
		}
		if kv.Val == db.Default { // leaves the field out
			unset = append(unset, kv.Col)
			continue
		}
		v, err := value(f, kv.Val)
		if err != nil {
			return "", err
		}
		whole = whole || v[0] == '{'
		set = append(set, member{kv.Col, v})
	}
	if c.Kind == db.Insert {
		if id == "" {
			return "POST /" + esc(c.Name) + "/_doc\n" + pretty(json.RawMessage(compose(set))), nil
		}
		return "PUT /" + esc(c.Name) + "/_create/" + esc(id) + "\n" + pretty(json.RawMessage(compose(set))), nil
	}
	for _, kv := range c.Key {
		if kv.Col == "_id" && !db.IsNull(kv.Val) {
			id = db.FormatValue(kv.Val)
		}
	}
	if id == "" {
		return "", errors.New("the row has no _id, so its document cannot be identified")
	}
	s.mu.Lock()
	v, known := s.seqs[c.Name][id]
	s.mu.Unlock()
	index, query := c.Name, ""
	if known {
		index = v.index
		query = fmt.Sprintf("?if_seq_no=%d&if_primary_term=%d", v.seq, v.term)
		if v.routing != "" {
			query += "&routing=" + url.QueryEscape(v.routing)
		}
	}
	if c.Kind == db.Delete {
		return "DELETE /" + esc(index) + "/_doc/" + esc(id) + query, nil
	}
	if len(set)+len(unset) == 0 {
		return "", errors.New("update without changed fields")
	}
	var body any = obj{"doc": json.RawMessage(compose(set))}
	if whole || len(unset) > 0 {
		params := obj{"set": json.RawMessage(compose(set)), "unset": append([]string{}, unset...)}
		body = obj{"script": obj{"source": "ctx._source.putAll(params.set); for (k in params.unset) { ctx._source.remove(k) }", "params": params}}
	}
	return "POST /" + esc(index) + "/_update/" + esc(id) + query + "\n" + pretty(body), nil
}

var (
	jsonInt = regexp.MustCompile(`^-?(0|[1-9]\d*)$`)
	jsonNum = regexp.MustCompile(`^-?(0|[1-9]\d*)(\.\d+)?([eE][+-]?\d+)?$`)
)

// value is what a cell holds as JSON of the field's type. Any field can hold a list, which is typed as a JSON array.
func value(f field, v any) (json.RawMessage, error) {
	switch x := v.(type) {
	case db.Expr:
		return nil, fmt.Errorf("%s: Elasticsearch stores values, not expressions like %s", f.name, string(x))
	case []byte:
		return json.RawMessage(httpapi.JSON(base64.StdEncoding.EncodeToString(x))), nil
	case time.Time:
		return json.RawMessage(httpapi.JSON(x.Format(time.RFC3339Nano))), nil
	case string:
	default:
		if db.IsNull(v) {
			return json.RawMessage("null"), nil
		}
		if v == db.Empty {
			v = ""
		}
	}
	s, ok := v.(string)
	if !ok {
		s = db.FormatValue(v)
	}
	t := strings.TrimSpace(s)
	// shortcut: a text that is a JSON array itself cannot be typed into a cell, it becomes a list; a raw request can write it.
	if strings.HasPrefix(t, "[") && json.Valid([]byte(t)) {
		return json.RawMessage(t), nil
	}
	bad := func(want string) (json.RawMessage, error) {
		return nil, fmt.Errorf("%s: %q is not %s", f.name, s, want)
	}
	switch f.typ {
	case "long", "integer", "short", "byte", "unsigned_long":
		if !jsonInt.MatchString(t) {
			return bad("a whole number")
		}
		return json.RawMessage(t), nil
	case "double", "float", "half_float", "scaled_float":
		if !jsonNum.MatchString(t) {
			return bad("a number")
		}
		return json.RawMessage(t), nil
	case "boolean":
		if t != "true" && t != "false" {
			return bad("true or false")
		}
		return json.RawMessage(t), nil
	case "object", "nested", "flattened":
		if !strings.HasPrefix(t, "{") || !json.Valid([]byte(t)) {
			return bad("a JSON object")
		}
		return json.RawMessage(t), nil
	case "text", "keyword", "wildcard", "constant_keyword", "match_only_text":
	default: // geo points, ranges, vectors, dates: an object when it looks like one
		if strings.HasPrefix(t, "{") && json.Valid([]byte(t)) {
			return json.RawMessage(t), nil
		}
	}
	return json.RawMessage(httpapi.JSON(s)), nil
}

func (s *session) PlanAdmin(op db.AdminOp, ref db.ObjRef, _ map[string]string) ([]db.Statement, error) {
	s.mu.Lock()
	stream := s.streams[ref.Name]
	s.mu.Unlock()
	switch op {
	case db.OpTruncate:
		return []db.Statement{{Text: "POST /" + esc(ref.Name) + "/_delete_by_query?refresh=true\n" + pretty(obj{"query": obj{"match_all": obj{}}})}}, nil
	case db.OpDropObject:
		switch {
		case stream:
			return []db.Statement{{Text: "DELETE /_data_stream/" + esc(ref.Name)}}, nil
		case ref.Kind == db.KindView:
			return []db.Statement{{Text: "DELETE /_all/_alias/" + esc(ref.Name)}}, nil
		}
		return []db.Statement{{Text: "DELETE /" + esc(ref.Name)}}, nil
	}
	return nil, fmt.Errorf("%s: %s is not supported; send a raw request", s.api.Label, op)
}

func (s *session) PlanTable(_, _ *db.TableDef) ([]db.Statement, error) {
	return nil, fmt.Errorf("%s: a mapping is changed with a raw request (PUT /index/_mapping)", s.api.Label)
}
