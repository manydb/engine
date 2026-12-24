package db

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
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
		if b := blanked("elasticsearch", t); strings.TrimLeftFunc(t, blank) != "" && esSkip(b, 0) < len(b) {
			lead := strings.Index(seg, t) // TrimSpace takes more than " \t\r\n": a no-break space from a web page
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

// esByID are the endpoints whose next part is the _id of a document.
var esByID = map[string]bool{"_doc": true, "_create": true, "_update": true, "_source": true, "_termvectors": true, "_explain": true}

// esRounding is the /d of a date in an index name: <logs-{now/d}>.
var esRounding = regexp.MustCompile(`/[yMwdhHms]([{}+-])`)

// ESPlainPath says whether a request's path (without its query) means the same endpoint to the server and to a proxy
// in front of it that cleans paths up, so that it can be judged by its parts. An escape is fine where a name needs one,
// in an index, an alias or an _id.
func ESPlainPath(path string) bool {
	if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, `\#`) {
		return false
	}
	seg := strings.Split(strings.TrimSuffix(path[1:], "/"), "/")
	if len(seg) == 1 && seg[0] == "" {
		return path == "/"
	}
	for i, s := range seg {
		if s == "" || s == "." || s == ".." {
			return false
		}
		if !strings.Contains(s, "%") {
			continue
		}
		name, err := url.PathUnescape(s)
		if err != nil || !utf8.ValidString(name) || i < 2 && s[0] == '_' {
			return false
		}
		for k := 0; k < len(s); k++ {
			if s[k] != '%' {
				continue
			}
			c, _ := strconv.ParseUint(s[k+1:k+3], 16, 8)
			if b := byte(c); b < ' ' || b == 0x7f || isWord(b) || strings.IndexByte("-.~", b) >= 0 { // no name needs these escaped
				return false
			}
			k += 2
		}
		if i != 2 || len(seg) != 3 || !esByID[seg[1]] {
			if strings.ContainsAny(esRounding.ReplaceAllString(name, "$1"), `/\?#;%`) {
				return false
			}
			continue
		}
		for { // an _id can hold anything, but unescaped it must not lead to another endpoint
			for n, part := range strings.FieldsFunc("x"+name, func(r rune) bool { return r == '/' || r == '\\' }) {
				if part, _, _ = strings.Cut(part, ";"); n > 0 && (part == "." || part == ".." || strings.HasPrefix(part, "_")) {
					return false
				}
			}
			again, err := url.PathUnescape(name)
			if err != nil || again == name {
				break
			}
			name = again
		}
	}
	return true
}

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
	if !ESPlainPath(path) {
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
