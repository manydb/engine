package db

import (
	"encoding/json"
	"regexp"
	"strings"
)

// The Elasticsearch editor takes SQL and raw requests in one buffer. A request is a line "METHOD /path", then its
// JSON body (or, for _bulk and _msearch, one JSON value per line). It ends where its JSON ends, so requests need no
// semicolon between them.

// ESRequest is one raw request.
type ESRequest struct {
	Method, Path, Body string
}

var esMethodRe = regexp.MustCompile(`^(?i:(GET|POST|PUT|DELETE|HEAD|PATCH))[ \t]+(/[^\s;]*)[ \t]*;?[ \t]*\r?(?:\n|$)`)

// esSkip is the index after blanks and comments (--, #, //, /* */) at i.
func esSkip(s string, i int) int {
	for i < len(s) {
		switch {
		case s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r':
			i++
		case strings.HasPrefix(s[i:], "--"), s[i] == '#', strings.HasPrefix(s[i:], "//"):
			for i < len(s) && s[i] != '\n' {
				i++
			}
		case strings.HasPrefix(s[i:], "/*"):
			j := strings.Index(s[i+2:], "*/")
			if j < 0 {
				return len(s)
			}
			i += j + 4
		default:
			return i
		}
	}
	return i
}

// esRequestAt parses the request that starts at i (after esSkip); end is the index after its body.
func esRequestAt(s string, i int) (r ESRequest, end int, ok bool) {
	m := esMethodRe.FindStringSubmatchIndex(s[i:])
	if m == nil {
		return r, 0, false
	}
	r.Method, r.Path = strings.ToUpper(s[i+m[2]:i+m[3]]), s[i+m[4]:i+m[5]]
	end = i + m[1]
	if strings.Contains(s[i+m[5]:i+m[1]], ";") { // GET /x; ends right there
		return r, end, true
	}
	start := end
	for {
		j := end
		for j < len(s) && (s[j] == ' ' || s[j] == '\t' || s[j] == '\n' || s[j] == '\r') {
			j++
		}
		if j >= len(s) || s[j] != '{' && s[j] != '[' {
			if j < len(s) && s[j] == ';' {
				r.Body = strings.TrimSpace(s[start:end])
				return r, j + 1, true
			}
			break
		}
		d := json.NewDecoder(strings.NewReader(s[j:]))
		var v json.RawMessage
		if d.Decode(&v) != nil { // broken JSON: up to the next request line, so the server's own message names the place
			end = len(s)
			for k := j; k < len(s); k++ {
				if s[k] == '\n' && esMethodRe.MatchString(s[k+1:]) {
					end = k + 1
					break
				}
			}
			break
		}
		end = j + int(d.InputOffset())
	}
	r.Body = strings.TrimSpace(s[start:end])
	return r, end, true
}

// ParseESRequest reads stmt as one raw request; ok is false when it is something else (SQL) or holds more than one.
func ParseESRequest(stmt string) (ESRequest, bool) {
	r, end, ok := esRequestAt(stmt, esSkip(stmt, 0))
	return r, ok && esSkip(stmt, end) == len(stmt)
}

// IsESRequest reports text that starts like a raw request.
func IsESRequest(stmt string) bool {
	_, _, ok := esRequestAt(stmt, esSkip(stmt, 0))
	return ok
}

func splitES(text string) []Stmt {
	var out []Stmt
	for i := 0; i < len(text); {
		at := esSkip(text, i)
		if at == len(text) {
			break
		}
		end, body := 0, 0
		if _, e, ok := esRequestAt(text, at); ok {
			end, body = e, e
		} else { // SQL up to its semicolon or the next request line
			end, body = len(text), len(text)
			for k := at; k < len(text); {
				c := text[k]
				switch {
				case strings.HasPrefix(text[k:], "--"), strings.HasPrefix(text[k:], "/*"):
					k = esSkip(text, k)
					// a request line right after a comment
					if k < len(text) && k > 0 && atLineStart(text, k) && esMethodRe.MatchString(text[k:]) {
						end, body = k, k
					}
				case c == '\'' || c == '"' || c == '`':
					k = skipQuoted(text, k, false)
				case c == ';':
					end, body = k+1, k
				case c == '\n' && esMethodRe.MatchString(text[k+1:]):
					end, body = k+1, k
				default:
					k++
				}
				if end < len(text) || body < len(text) {
					break
				}
			}
		}
		seg := text[i:body]
		t := strings.TrimRight(strings.TrimSpace(seg), ";")
		t = strings.TrimSpace(t)
		if t != "" && esSkip(t, 0) < len(t) {
			lead := len(seg) - len(strings.TrimLeft(seg, " \t\r\n"))
			s := Stmt{Text: t, Start: i + lead, End: i + lead + len(t)}
			if m := labelRe.FindStringSubmatch(t); m != nil {
				s.Label = m[1]
			}
			out = append(out, s)
		}
		i = max(end, i+1)
	}
	return out
}

// esReads are the last parts of a path that only read, although their body makes them a POST.
var esReads = map[string]bool{"_search": true, "_msearch": true, "_count": true, "_mget": true, "_field_caps": true, "_analyze": true,
	"_search_shards": true, "_terms_enum": true, "_validate/query": true, "_eql/search": true, "_rank_eval": true,
	"_mtermvectors": true, "_msearch/template": true, "_search/template": true}

// esGetWrites are GET requests that change something or make the server work: they are not plain reads.
var esGetWrites = map[string]bool{"_refresh": true, "_flush": true, "_forcemerge": true, "_cache": true, "_upgrade": true}

func init() { RegisterReadOnly("elasticsearch", esReadOnly) }

func esReadOnly(stmt string) bool {
	at := esSkip(stmt, 0)
	if at == len(stmt) {
		return true
	}
	if !IsESRequest(stmt) {
		return sqlReadOnly("elasticsearch", stmt[at:])
	}
	r, ok := ParseESRequest(stmt)
	if !ok {
		return false
	}
	path, _, _ := strings.Cut(r.Path, "?")
	// an escape, an empty or a dot segment may name another path to the server or to a proxy before it
	if strings.ContainsAny(path, `%\`) && r.Method != "HEAD" && r.Method != "GET" || strings.Contains(path, "//") || strings.Contains(path, "/.") && strings.Contains(path+"/", "../") {
		return false
	}
	seg := strings.Split(strings.Trim(path, "/"), "/")
	switch r.Method {
	case "HEAD":
		return true
	case "GET":
		for _, s := range seg {
			if esGetWrites[s] {
				return false
			}
		}
		return true
	case "POST":
	default:
		return false
	}
	switch strings.Join(seg, "/") { // the query endpoints: none of the languages can write
	case "_sql", "_sql/translate", "_query": // not OpenSearch's _plugins/_sql: its DELETE can be switched on
		return true
	}
	// /_search and /index/_search, but not /index/_doc/_search, which stores a document
	if len(seg) > 0 && esReads[strings.Join(seg, "/")] {
		return true
	}
	return len(seg) > 1 && (!strings.HasPrefix(seg[0], "_") || seg[0] == "_all") && esReads[strings.Join(seg[1:], "/")]
}

// TrimESComments drops the blanks and comments before a statement; # and // are the editor's own.
func TrimESComments(stmt string) string { return stmt[esSkip(stmt, 0):] }
