package guard

import (
	"fmt"
	"strings"

	"manydb/internal/db"
)

// redisMask hides the values of the fields that rules pick in what a Redis key or command shows.
type redisMask struct {
	rules []Rule
	key   string
	known bool // key is the key the values are from
}

func (m redisMask) hides(field string) bool { return hides(m.rules, "", m.key, field, m.known) }

// doc masks the fields inside a value that is a JSON document itself, and in the documents that such a one holds as text.
func (m redisMask) doc(s string) string {
	if s == "" || s[0] != '{' && s[0] != '[' {
		return s
	}
	s = maskDoc(m.rules, s, "", m.key, m.known)
	v, ok := parseJSON(s)
	if !ok {
		return s
	}
	before := jsonText(v, s)
	if after := jsonText(m.deep(v), Masked); after != before {
		return after
	}
	return s
}

// deep is doc for every text in v, a reply or a document that was read from JSON.
func (m redisMask) deep(v any) any {
	switch x := v.(type) {
	case string:
		return m.doc(x)
	case []any:
		for i := range x {
			x[i] = m.deep(x[i])
		}
	case map[string]any:
		for k := range x {
			x[k] = m.deep(x[k])
		}
	}
	return v
}

// pairs masks a list of fields and values in turn.
func (m redisMask) pairs(list []any) {
	for i := range list {
		if i%2 == 1 && list[i] != nil && m.hides(fmt.Sprint(list[i-1])) {
			list[i] = Masked
		} else {
			list[i] = m.deep(list[i])
		}
	}
}

// entries masks the stream entries in v, at any depth: [id, [field, value, ...]].
func (m redisMask) entries(v any) any {
	switch x := v.(type) {
	case []any:
		if len(x) == 2 {
			id, isID := x[0].(string)
			if kv, ok := x[1].([]any); ok && isID && db.RedisEntryID(id) {
				if len(kv) == 0 {
					return v
				}
				if _, list := kv[0].([]any); !list { // else a stream whose name looks like an id
					m.pairs(kv)
					return v
				}
			}
		}
		for i := range x {
			x[i] = m.entries(x[i])
		}
	case map[string]any:
		for k := range x {
			x[k] = m.entries(x[k])
		}
	default:
		return m.deep(v)
	}
	return v
}

// nested changes a cell that holds a list or a map of a reply, which is shown as JSON.
func nested(cell any, change func(any) any) any {
	s, ok := cell.(string)
	if !ok || s == "" || s[0] != '[' && s[0] != '{' {
		return cell
	}
	v, ok := parseJSON(s)
	if !ok {
		return Masked
	}
	return jsonText(change(v), Masked)
}

func cellName(v any) string {
	if b, ok := v.([]byte); ok {
		return db.FormatValue(b)
	}
	return fmt.Sprint(v)
}

// maskRedis masks the reply to a command. A reply that cannot be followed is hidden as a whole, and says so.
func maskRedis(rules []Rule, res *db.Result, stmt string) {
	if res == nil {
		return
	}
	m, reply := redisMask{rules: rules}, db.RedisReplyOf(stmt)
	field := func(pos int64) string {
		if len(reply.Fields) == 0 {
			return ""
		}
		return reply.Fields[int(pos)%len(reply.Fields)]
	}
	if !res.HasRows {
		if reply.Shape == db.RedisFields && res.Message == "OK" && m.hides(field(0)) { // a value that reads OK
			res.Message = Masked
		}
		return
	}
	last := len(res.Columns) - 1 // index and value, key and value, or value alone
	if last < 0 {
		return
	}
	isMap := res.Columns[0].Name == "key"
	if reply.Shape == db.RedisLost {
		cols := []int{last}
		if isMap {
			cols = []int{0, last}
		}
		hideCols(res, cols)
		if len(res.Rows) > 0 {
			res.Message = strings.TrimSpace(res.Message + "\nThe values are not shown: this connection has masked fields, and they cannot be followed through this command.")
		}
		return
	}
	lists := reply.Shape == db.RedisPairs && !isMap && len(res.Rows) > 0 // [[field, value], ...], not field, value, ...
	for _, r := range res.Rows {
		s, _ := r[last].(string)
		v, ok := parseJSON(s)
		l, isList := v.([]any)
		lists = lists && ok && isList && len(l) == 2
	}
	asPairs := func(v any) any {
		if l, ok := v.([]any); ok {
			m.pairs(l)
			return l
		}
		return Masked
	}
	for n, r := range res.Rows {
		hidden := false
		switch reply.Shape {
		case db.RedisFields:
			hidden = m.hides(field(int64(n)))
		case db.RedisPairs:
			switch {
			case isMap:
				hidden = m.hides(cellName(r[0]))
			case lists:
				r[last] = nested(r[last], asPairs)
				continue
			case n%2 == 1:
				hidden = m.hides(cellName(res.Rows[n-1][last]))
			}
		case db.RedisScan:
			if n == 1 {
				r[last] = nested(r[last], asPairs)
				continue
			}
		case db.RedisEntries:
			r[last] = nested(r[last], m.entries)
			continue
		}
		if hidden && r[last] != nil {
			r[last] = Masked
		} else if s, ok := r[last].(string); ok {
			r[last] = m.doc(s)
		}
	}
}

// maskRedisRows masks the rows of a key: the value of a hash field, and the documents that the Json and Tree views show.
func maskRedisRows(rules []Rule, res *db.Result, key string) {
	if res == nil {
		return
	}
	m := redisMask{rules: rules, key: key, known: !strings.HasPrefix(key, `"`)} // a name with bytes that are no text is shown as an argument
	value := -1
	for i, c := range res.Columns {
		if c.Name == "value" {
			value = i
		}
	}
	for i, r := range res.Rows {
		for k := range r {
			if t, ok := r[k].(string); ok {
				r[k] = m.doc(t)
			}
		}
		if i >= len(res.Docs) { // nothing names the field when its column is left out
			if value >= 0 && value < len(r) && r[value] != nil {
				r[value] = Masked
			}
			continue
		}
		v, _ := parseJSON(res.Docs[i])
		doc, ok := v.(map[string]any)
		if !ok {
			continue
		}
		if f, isHash := doc["field"]; isHash && m.hides(fmt.Sprint(f)) {
			doc["value"] = Masked
			if value >= 0 && value < len(r) {
				r[value] = Masked
			}
		}
		res.Docs[i] = jsonText(m.deep(doc), Masked)
	}
}

// redisScriptShows says whether the commands that make key again hold a value that is masked.
func redisScriptShows(rules []Rule, key, script string) bool {
	m := redisMask{rules: rules, key: key, known: !strings.HasPrefix(key, `"`)}
	if script == "" {
		return false
	}
	for _, line := range strings.Split(script, "\n") {
		args, err := db.RedisArgs(line)
		if err != nil || len(args) < 3 {
			return true
		}
		from, column := 2, map[string]string{"SET": "value", "RPUSH": "value", "JSON.SET": "value", "SADD": "member", "ZADD": "member"}[args[0]]
		if column != "" && m.hides(column) {
			return true
		}
		if args[0] == "XADD" {
			from = 3
		}
		for i, a := range args[from:] {
			if (args[0] == "HSET" || args[0] == "XADD") && i%2 == 0 && m.hides(a) || m.doc(a) != a {
				return true
			}
		}
	}
	return false
}

// refuseRedisRename: giving a masked field another name would show its value under it, in the preview already.
func refuseRedisRename(rules []Rule, c db.Change) error {
	m, field, set := redisMask{rules: rules, key: c.Name, known: !strings.HasPrefix(c.Name, `"`)}, "", map[string]bool{}
	for _, kv := range c.Key {
		if kv.Col == "field" {
			field = cellName(kv.Val)
		}
	}
	for _, kv := range c.Set {
		set[kv.Col] = true
	}
	if c.Kind == db.Update && field != "" && set["field"] && !set["value"] && m.hides(field) {
		return fmt.Errorf("field %s of %s is masked: under another name its value would be shown", field, c.Name)
	}
	return nil
}
