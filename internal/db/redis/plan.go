package redis

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/maphash"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	goredis "github.com/redis/go-redis/v9"

	"manydb/internal/db"
)

// lookup is what planning may ask the server: a key's type and a read command's reply.
type lookup struct {
	typ func(key string) (string, error)
	do  func(args ...string) (string, error)
	// loaded says whether v is what this session last read at index of a list; known: it read that element
	loaded func(key, index, v string) (same, known bool)
}

func (s *session) lookup() lookup {
	call := func(f func(ctx context.Context) (string, error)) (string, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return f(ctx)
	}
	lk := lookup{
		typ: func(key string) (string, error) {
			return call(func(ctx context.Context) (string, error) { return s.c().Type(ctx, key).Result() })
		},
		do: func(args ...string) (string, error) {
			return call(func(ctx context.Context) (string, error) {
				v, err := s.c().Do(ctx, toAny(args)...).Result()
				return str(v), err // RESP3 returns ZSCORE as a double
			})
		},
	}
	lk.loaded = func(key, index, v string) (same, known bool) {
		i, err := strconv.Atoi(index)
		s.mu.RLock()
		defer s.mu.RUnlock()
		sum, ok := s.lists[key][i]
		return maphash.String(listSeed, v) == sum, ok && err == nil
	}
	return lk
}

// check is what a change was planned on: what it touches, and nothing else of the key. It is asked again when the commit is sent: a
// TTL can run out, and another client can write, between the preview and the commit.
type check struct {
	typ, key, name string
	row            bool    // the row name was there
	was            *string // its value or score then (a set has none)
	there          bool    // the key was there: a new element would bring it back without the rest and without its TTL
	free           *string // nothing had this name, which the change writes
}

// readOf is the command that answers nil or 0 when key has no row of that name (not for a list).
func readOf(typ, key, name string) []string {
	switch typ {
	case "hash":
		return []string{"HEXISTS", key, name}
	case "set":
		return []string{"SISMEMBER", key, name}
	case "zset":
		return []string{"ZSCORE", key, name}
	}
	return []string{"EXISTS", key}
}

// valueOf is the command that reads the row name itself, for a set whether it is there.
func valueOf(typ, key, name string) []string {
	switch typ {
	case "hash":
		return []string{"HGET", key, name}
	case "list":
		return []string{"LINDEX", key, name}
	case "string":
		return []string{"GET", key}
	}
	return readOf(typ, key, name)
}

// guard is a question whose answer must be as it was when the commit was planned.
type guard struct {
	stmt int // the statement it is for
	args []string
	// what holds: "type" (a key of the type val, or none), "same" (the text val), "score" (the number val), "some" or "none"
	op, val string
	bad     func(reply string, none bool) error
}

func (g guard) holds(reply string, none bool) bool {
	switch g.op {
	case "type":
		return reply == g.val || reply == "none"
	case "same":
		return !none && reply == g.val
	case "score":
		a, errA := strconv.ParseFloat(reply, 64)
		b, errB := strconv.ParseFloat(g.val, 64)
		return !none && errA == nil && errB == nil && a == b
	case "some":
		return !none
	}
	return none
}

// guards are the questions of a check; at is the statement it belongs to.
func (ck *check) guards(at int) (out []guard) {
	gone := func(string, bool) error { return db.ErrRowGone }
	switch {
	case ck.row && ck.was != nil:
		op := "same"
		if ck.typ == "zset" {
			op = "score"
		}
		what := fmt.Sprintf("%q", ck.name)
		switch ck.typ {
		case "list":
			what = "element " + ck.name
		case "string":
			what = "the value"
		}
		out = append(out, guard{at, valueOf(ck.typ, ck.key, ck.name), op, *ck.was, func(_ string, none bool) error {
			if none {
				return db.ErrRowGone
			}
			return fmt.Errorf("%s was changed by someone else since the preview; look at it and commit again", what)
		}})
	case ck.row:
		out = append(out, guard{at, readOf(ck.typ, ck.key, ck.name), "some", "", gone})
	case ck.there:
		out = append(out, guard{at, []string{"EXISTS", ck.key}, "some", "", gone})
	}
	if ck.free != nil {
		name := *ck.free
		out = append(out, guard{at, readOf(ck.typ, ck.key, name), "none", "", func(string, bool) error {
			return fmt.Errorf("%q was added by someone else since the preview; reload the key", name)
		}})
	}
	return out
}

// scoreText refuses a score that the server would refuse. It does that only when the command runs, and goes on with the next one,
// which removes the member that the refused one was to replace.
func scoreText(t string) error {
	f, err := strconv.ParseFloat(t, 64)
	if err != nil || math.IsNaN(f) || strings.ContainsAny(t, "xX_") || f == 0 && strings.ContainsAny(strings.SplitN(strings.ToLower(t), "e", 2)[0], "123456789") {
		return fmt.Errorf("the score %q is not a number that Redis takes (like 2.75, -1e3 or inf)", t)
	}
	return nil
}

func (s *session) Plan(changes []db.Change) ([]db.Statement, error) {
	return planChanges(s.lookup(), changes)
}

func find(kvs []db.KeyVal, col string) (any, bool) {
	for _, kv := range kvs {
		if kv.Col == col {
			return kv.Val, true
		}
	}
	return nil, false
}

// cellText converts an edited cell to the string sent to redis.
func cellText(v any) (string, error) {
	switch x := v.(type) {
	case db.Expr:
		return string(x), nil
	case []byte:
		return string(x), nil
	}
	switch {
	case db.IsNull(v):
		return "", errors.New("redis has no NULL")
	case v == db.Default:
		return "", errors.New("redis has no DEFAULT")
	case v == db.Empty:
		return "", nil
	}
	return str(v), nil
}

// hexBytes reads \x68656c.. , the way the grid shows a value that is not valid UTF-8.
func hexBytes(text string) (string, bool) {
	h, ok := strings.CutPrefix(text, `\x`)
	if !ok || h == "" {
		return "", false
	}
	b, err := hex.DecodeString(h)
	return string(b), err == nil
}

// editedText is an edited cell as it is sent: \x hex text that replaces a binary value stands for bytes, any other
// text is taken literally. old is only asked for when it matters.
func editedText(v any, old func() (string, error)) (string, error) {
	t, err := cellText(v)
	if _, typed := v.(string); err != nil || !typed {
		return t, err
	}
	b, ok := hexBytes(t)
	if !ok {
		return t, nil
	}
	o, err := old()
	if err != nil && !errors.Is(err, goredis.Nil) {
		return "", err
	}
	if !utf8.ValidString(o) {
		return b, nil
	}
	return t, nil
}

// madeFor is the type of key that a change was made for, by its columns. Without all columns of the key (a new row of an import) a
// member can be one of a set or of a sorted set, and a new value a string or an element of a list: other is the second of them.
func madeFor(c db.Change) (typ, other string) {
	has := func(n string) bool {
		for _, kvs := range [][]db.KeyVal{c.Key, c.Set, c.Was} {
			if _, ok := find(kvs, n); ok {
				return true
			}
		}
		return slices.Contains(c.Cols, n)
	}
	switch {
	case has("field"):
		return "hash", ""
	case has("index"):
		return "list", ""
	case has("score"):
		return "zset", ""
	case has("id"):
		return "stream", ""
	case has("member") && len(c.Cols) == 0:
		return "set", "zset"
	case has("member"):
		return "set", ""
	case len(c.Cols) == 0 && c.Kind == db.Insert:
		return "string", "list"
	}
	return "string", ""
}

// asLoaded says whether v, which the list key holds at index, is the element that c was made on. An index is no identity: a push at the
// head moves every element. The change brings the element itself; where a mask hides it, what the session read there has to do.
func (lk lookup) asLoaded(c db.Change, key, index, v string) bool {
	if w, ok := find(c.Was, "value"); ok && !db.HoldsMasked(w) {
		t, err := cellText(w)
		return err == nil && t == v
	}
	if lk.loaded == nil { // planning without a server (unit tests)
		return true
	}
	same, known := lk.loaded(key, index, v)
	return same && known
}

func planChanges(lk lookup, changes []db.Change) ([]db.Statement, error) {
	var out []db.Statement
	// Every removal waits until the other changes are done: a key goes with its last element, and its TTL with it, and
	// removing a list element moves the ones after it, which the other changes name by their index.
	var removals []db.Statement
	gone := map[[2]string]int{}   // key and field or member removed by an earlier change of this plan: its place in removals
	added := map[[2]string]bool{} // key and field or member that an earlier change of this plan writes as a new one
	for n, c := range changes {
		key := realKey(c.Name)
		typ, err := lk.typ(key)
		if err != nil {
			return nil, fmt.Errorf("type of %q: %w", key, err)
		}
		exists := typ != "none"
		if !exists && c.Kind != db.Insert {
			return nil, fmt.Errorf("%s: %w", key, db.ErrRowGone)
		}
		made, other := madeFor(c)
		if !exists {
			typ = made
		} else if typ != made && typ != other { // planned for the new type, an edit of one field would be one of the whole key
			return nil, fmt.Errorf("key %q is now a %s, not a %s: reload it; nothing was sent", key, typ, made)
		}
		ck := &check{typ: typ, key: key, row: c.Kind != db.Insert, there: exists}
		row := &db.RowCheck{Ref: c.ObjRef, Args: []any{ck}, Delete: c.Kind == db.Delete}
		// binary reads the value a cell replaces, see editedText. In an inserted row (often a duplicate) \x hex text stands
		// for bytes when they are not valid UTF-8, which is the only time the grid shows a value that way.
		binary := func(col string) (string, error) {
			if v, ok := find(c.Key, col); ok {
				return cellText(v)
			}
			if c.Kind == db.Insert {
				v, _ := find(c.Set, col)
				t, _ := cellText(v)
				b, _ := hexBytes(t)
				return b, nil
			}
			if len(c.Key) == 0 {
				return "", nil
			}
			if ck.was != nil {
				return *ck.was, nil
			}
			return "", nil
		}
		// get returns the value of a column in Set or in Key; the ones in Key are the original values.
		get := func(kvs []db.KeyVal, col string) (string, bool, error) {
			v, ok := find(kvs, col)
			if !ok {
				return "", false, nil
			}
			if len(c.Set) > 0 && &kvs[0] == &c.Set[0] {
				s, err := editedText(v, func() (string, error) { return binary(col) })
				return s, true, err
			}
			s, err := cellText(v)
			return s, true, err
		}
		need := func(kvs []db.KeyVal, col string) (string, error) {
			s, ok, err := get(kvs, col)
			if err == nil && !ok {
				err = fmt.Errorf("missing column %q", col)
			}
			return s, err
		}
		var cmds [][]string
		add := func(args ...string) { cmds = append(cmds, args) }
		// taken: writing name would overwrite another field or member (cmd answers nil when there is none)
		taken := func(cmd, name string) (bool, error) {
			if added[[2]string{key, name}] {
				return true, nil
			}
			added[[2]string{key, name}] = true
			if _, ok := gone[[2]string{key, name}]; ok {
				return false, nil
			}
			ck.free = &name
			v, err := lk.do(cmd, key, name)
			if errors.Is(err, goredis.Nil) {
				return false, nil
			}
			return err == nil && (v != "0" || cmd == "ZSCORE"), err
		}
		remove := func(name string, args ...string) {
			gone[[2]string{key, name}] = len(removals)
			removals = append(removals, db.Statement{Text: formatCommand(args...), Check: row, Change: n + 1})
		}
		// replaces: this change writes name, which an earlier one removes. The write replaces it, so the removal, which would
		// now come after it, is left out; its check stays.
		replaces := func(name string) bool {
			i, ok := gone[[2]string{key, name}]
			if ok {
				if c.Kind == db.Insert {
					ck.row, ck.name, ck.was = true, name, removals[i].Check.Args[0].(*check).was
				}
				removals[i].Text = ""
				delete(gone, [2]string{key, name})
			}
			return ok
		}
		if col, ok := map[string]string{"string": "", "hash": "field", "list": "index", "set": "member", "zset": "member"}[typ]; ok && c.Kind != db.Insert {
			name := ""
			if col != "" {
				if name, err = need(c.Key, col); err != nil {
					return nil, fmt.Errorf("%s: %w", key, err)
				}
			}
			v, err := lk.do(valueOf(typ, key, name)...)
			switch none := errors.Is(err, goredis.Nil) || typ == "set" && v == "0"; {
			case err != nil && !none:
				return nil, fmt.Errorf("%s: read %q: %w", key, name, err)
			case none && typ == "list" || typ == "list" && !lk.asLoaded(c, key, name, v):
				return nil, fmt.Errorf("%s: the list changed since it was loaded: element %s is not the one shown; reload it", key, name)
			case none:
				return nil, fmt.Errorf("%s: %w", key, db.ErrRowGone)
			case typ != "set":
				ck.was = &v
			}
			ck.name = name
		}
		err = func() error {
			switch typ {
			case "string":
				switch c.Kind {
				case db.Delete:
					remove("", "DEL", key)
				default:
					replaced := replaces("")
					if c.Kind == db.Insert && exists && !replaced {
						return errors.New("the key exists and holds one value: edit it instead of adding a row")
					}
					if c.Kind == db.Insert && !replaced {
						if added[[2]string{key, ""}] {
							return errors.New("the key holds one value: add one row")
						}
						added[[2]string{key, ""}], ck.free = true, &key
					}
					v, err := need(c.Set, "value")
					if err != nil {
						return err
					}
					if c.Kind == db.Update || replaced {
						add("SET", key, v, "KEEPTTL")
					} else {
						add("SET", key, v)
					}
				}
			case "hash":
				switch c.Kind {
				case db.Insert:
					f, err := need(c.Set, "field")
					if err != nil {
						return err
					}
					v, _, err := get(c.Set, "value")
					if err != nil {
						return err
					}
					if t, err := taken("HEXISTS", f); err != nil {
						return fmt.Errorf("check field %q: %w", f, err)
					} else if t {
						return fmt.Errorf("field %q already exists", f)
					}
					replaces(f)
					add("HSET", key, f, v)
				case db.Delete:
					f, err := need(c.Key, "field")
					if err != nil {
						return err
					}
					remove(f, "HDEL", key, f)
				default:
					old, err := need(c.Key, "field")
					if err != nil {
						return err
					}
					nf, ok, err := get(c.Set, "field")
					if err != nil {
						return err
					}
					if !ok {
						nf = old
					}
					v, hasV, err := get(c.Set, "value")
					if err != nil {
						return err
					}
					if nf == old {
						if !hasV {
							return errors.New("nothing to update")
						}
						add("HSET", key, nf, v)
						return nil
					}
					if t, err := taken("HEXISTS", nf); err != nil {
						return fmt.Errorf("check field %q: %w", nf, err)
					} else if t {
						return fmt.Errorf("field %q already exists", nf)
					}
					if !hasV { // renaming a field keeps its value
						v = *ck.was
					}
					// the new one first: a key that loses its last element is deleted, and its TTL with it
					replaces(nf)
					add("HSET", key, nf, v)
					add("HDEL", key, old)
				}
			case "list":
				switch c.Kind {
				case db.Insert:
					v, _, err := get(c.Set, "value")
					if err != nil {
						return err
					}
					add("RPUSH", key, v)
				case db.Delete:
					// LREM removes by value, which hits the first duplicate, not the row the user chose.
					// Overwrite that index with a unique marker and remove the marker instead.
					idx, err := need(c.Key, "index")
					if err != nil {
						return err
					}
					b := make([]byte, 8)
					if _, err := rand.Read(b); err != nil {
						return err
					}
					marker := "__manydb_deleted_" + hex.EncodeToString(b) + "__"
					add("LSET", key, idx, marker)
					removals = append(removals, db.Statement{Text: formatCommand("LREM", key, "1", marker), Change: n + 1})
				default:
					idx, err := need(c.Key, "index")
					if err != nil {
						return err
					}
					if n, ok, _ := get(c.Set, "index"); ok && n != idx {
						return errors.New("list index cannot be edited")
					}
					v, err := need(c.Set, "value")
					if err != nil {
						return err
					}
					add("LSET", key, idx, v)
				}
			case "set":
				switch c.Kind {
				case db.Insert:
					m, err := need(c.Set, "member")
					if err != nil {
						return err
					}
					replaces(m)
					added[[2]string{key, m}] = true
					add("SADD", key, m)
				case db.Delete:
					m, err := need(c.Key, "member")
					if err != nil {
						return err
					}
					remove(m, "SREM", key, m)
				default:
					old, err := need(c.Key, "member")
					if err != nil {
						return err
					}
					m, err := need(c.Set, "member")
					if err != nil {
						return err
					}
					if m == old {
						return errors.New("nothing to update")
					}
					if t, err := taken("SISMEMBER", m); err != nil {
						return fmt.Errorf("check member %q: %w", m, err)
					} else if t {
						return fmt.Errorf("member %q already exists", m)
					}
					replaces(m)
					add("SADD", key, m)
					add("SREM", key, old)
				}
			case "zset":
				switch c.Kind {
				case db.Insert:
					m, err := need(c.Set, "member")
					if err != nil {
						return err
					}
					score, ok, err := get(c.Set, "score")
					if err != nil {
						return err
					}
					if !ok {
						score = "0"
					}
					if err := scoreText(score); err != nil {
						return err
					}
					if t, err := taken("ZSCORE", m); err != nil {
						return fmt.Errorf("check member %q: %w", m, err)
					} else if t {
						return fmt.Errorf("member %q already exists", m)
					}
					replaces(m)
					add("ZADD", key, score, m)
				case db.Delete:
					m, err := need(c.Key, "member")
					if err != nil {
						return err
					}
					remove(m, "ZREM", key, m)
				default:
					old, err := need(c.Key, "member")
					if err != nil {
						return err
					}
					m, ok, err := get(c.Set, "member")
					if err != nil {
						return err
					}
					if !ok {
						m = old
					}
					score, hasS, err := get(c.Set, "score")
					if err == nil && hasS {
						err = scoreText(score)
					}
					if err != nil {
						return err
					}
					if m == old {
						if !hasS {
							return errors.New("nothing to update")
						}
						add("ZADD", key, score, m)
						return nil
					}
					if t, err := taken("ZSCORE", m); err != nil {
						return fmt.Errorf("check member %q: %w", m, err)
					} else if t {
						return fmt.Errorf("member %q already exists", m)
					}
					if !hasS {
						score = *ck.was
					}
					replaces(m)
					add("ZADD", key, score, m)
					add("ZREM", key, old)
				}
			default:
				return fmt.Errorf("a %s key is read-only", typ)
			}
			return nil
		}()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		for _, a := range cmds {
			out = append(out, db.Statement{Text: formatCommand(a...), Check: row, Change: n + 1})
		}
	}
	for _, st := range removals {
		if st.Text != "" {
			out = append(out, st)
		}
	}
	return out, nil
}

func truthy(s string) bool {
	switch strings.ToLower(s) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func (s *session) PlanAdmin(op db.AdminOp, ref db.ObjRef, opts map[string]string) ([]db.Statement, error) {
	if op != db.OpDropDatabase {
		ref.Name = realKey(ref.Name)
	}
	st := func(args ...string) ([]db.Statement, error) {
		return []db.Statement{{Text: formatCommand(args...)}}, nil
	}
	// a key of that name that was made since the preview would be overwritten by RENAME, and leaves COPY without effect
	toFree := func(cmd, name string) ([]db.Statement, error) {
		if s.c() != nil { // planning without a server (unit tests) has nothing to check
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if n, err := s.c().Exists(ctx, name).Result(); err != nil {
				return nil, err
			} else if n > 0 {
				return nil, fmt.Errorf("key %q already exists", name)
			}
		}
		ck := &check{key: name, free: &name}
		return []db.Statement{{Text: formatCommand(cmd, ref.Name, name), Check: &db.RowCheck{Ref: ref, Args: []any{ck}}}}, nil
	}
	switch op {
	case db.OpDropObject, db.OpTruncate:
		return st("DEL", ref.Name)
	case db.OpRenameObject:
		if opts["new_name"] == "" {
			return nil, errors.New("rename needs new_name")
		}
		return toFree("RENAME", opts["new_name"])
	case db.OpClone:
		if opts["new_name"] == "" {
			return nil, errors.New("clone needs new_name")
		}
		if !truthy(opts["with_data"]) {
			return nil, errors.New("redis cannot clone a key without its data")
		}
		return toFree("COPY", opts["new_name"])
	case db.OpDropDatabase:
		if ref.Name != "" && ref.Name != s.CurrentDatabase() {
			return nil, fmt.Errorf("switch to db %s first: FLUSHDB only empties the current db", ref.Name)
		}
		return st("FLUSHDB")
	}
	return nil, fmt.Errorf("redis does not support %s", op)
}

func (s *session) Apply(ctx context.Context, stmts []db.Statement) error {
	if len(stmts) == 0 {
		return nil
	}
	all := make([][]string, len(stmts))
	for i, st := range stmts {
		args, err := parseCommand(st.Text)
		if err != nil || len(args) == 0 {
			return fmt.Errorf("statement %d (%s): invalid command: %v", i+1, st.Text, err)
		}
		all[i] = args
	}
	// MULTI/EXEC only aborts on queue-time errors, so check each key still has the type the plan
	// assumed, under WATCH so a change after the check aborts EXEC.
	want := map[string]string{}
	var keys []string
	for _, a := range all {
		if len(a) < 2 {
			continue
		}
		if _, ok := want[a[1]]; !ok {
			want[a[1]] = cmdType[strings.ToUpper(a[0])] // first statement's assumption wins
			keys = append(keys, a[1])
		}
	}
	var asked []guard
	var last *check
	for i, st := range stmts {
		if st.Check == nil {
			continue
		}
		ck := st.Check.Args[0].(*check)
		if ck == last { // the second statement of the same change
			continue
		}
		last = ck
		asked = append(asked, ck.guards(i)...)
		if _, ok := want[ck.key]; !ok { // the new name of a key
			want[ck.key], keys = "", append(keys, ck.key)
		}
		if ck.row && want[ck.key] == "" { // DEL takes a key of any type
			want[ck.key] = ck.typ
		}
	}
	var guards []guard
	for _, k := range keys {
		if want[k] != "" {
			guards = append(guards, guard{-1, []string{"TYPE", k}, "type", want[k], func(typ string, _ bool) error {
				return fmt.Errorf("key %q is now a %s, not a %s; nothing was applied", k, typ, want[k])
			}})
		}
	}
	guards = append(guards, asked...)
	if err := s.commit(ctx, keys, guards, all, stmts); err != nil {
		if err = fmt.Errorf("apply: %w", err); !db.OutcomeUnknown(err) {
			err = db.NothingSaved(err) // as long as it is not marked as partly applied
		}
		return err
	}
	return nil
}

// answered says why the commit must not be sent, by the answer to a guard; nil when it holds.
func (g guard) answered(stmts []db.Statement, reply string, none bool, err error) error {
	switch {
	case err != nil:
	case g.holds(reply, none):
		return nil
	default:
		err = g.bad(reply, none)
	}
	if g.stmt < 0 {
		return err
	}
	return fmt.Errorf("statement %d (%s): %w; nothing was applied", g.stmt+1, stmts[g.stmt].Shown(), err)
}

// retryFor is how long a commit is tried again because the keys were written to between its questions and its EXEC.
var retryFor = 500 * time.Millisecond

// commit sends the commands when all guards hold. WATCH aborts on any write to a key, also to a field that the commit does not touch,
// so it is tried again as long as the guards hold. On a key that is written to all the time that may never succeed, least of all over
// a slow connection: a script then asks and writes in one go. It comes second because not every user may run one.
func (s *session) commit(ctx context.Context, keys []string, guards []guard, all [][]string, stmts []db.Statement) error {
	busy := false
	err := s.c().Watch(ctx, func(tx *goredis.Tx) error {
		for start := time.Now(); ; {
			if err := ask(ctx, tx, keys, guards, stmts); err != nil {
				return err
			}
			cmds, err := tx.TxPipelined(ctx, func(p goredis.Pipeliner) error {
				for _, a := range all {
					p.Do(ctx, toAny(a)...)
				}
				return nil
			})
			if !errors.Is(err, goredis.TxFailedErr) {
				return outcome(cmds, all, stmts, err)
			}
			if busy = time.Since(start) >= retryFor; busy {
				return nil
			}
		}
	})
	if err != nil || !busy {
		return err
	}
	return s.commitScript(ctx, keys, guards, all, stmts)
}

// ask watches the keys and asks the guards in one trip.
func ask(ctx context.Context, tx *goredis.Tx, keys []string, guards []guard, stmts []db.Statement) error {
	if len(keys) == 0 {
		return nil
	}
	p := tx.Pipeline()
	watch := p.Do(ctx, toAny(append([]string{"WATCH"}, keys...))...)
	cmds := make([]*goredis.Cmd, len(guards))
	for i, g := range guards {
		cmds[i] = p.Do(ctx, toAny(g.args)...)
	}
	p.Exec(ctx) // every command keeps its own error
	if err := watch.Err(); err != nil {
		return fmt.Errorf("%w; nothing was applied", err)
	}
	for i, g := range guards {
		v, err := cmds[i].Result()
		none := errors.Is(err, goredis.Nil)
		if none {
			err = nil
		}
		if n, ok := v.(int64); ok && n == 0 {
			none = true
		}
		if err := g.answered(stmts, str(v), none, err); err != nil {
			return err
		}
	}
	return nil
}

// outcome is what became of the commands of an EXEC that ended with err.
func outcome(cmds []goredis.Cmder, all [][]string, stmts []db.Statement, err error) error {
	for i, c := range cmds { // COPY has no error for a key that is gone or a name that is taken: it answers 0
		if n, ok := c.(*goredis.Cmd); ok && strings.EqualFold(all[i][0], "COPY") && err == nil && n.Val() == int64(0) {
			err = nothingCopied
			c.SetErr(err)
		}
	}
	if err == nil || errors.Is(err, goredis.Nil) {
		return nil
	}
	if re := goredis.Error(nil); !errors.As(err, &re) && err != nothingCopied { // no answer to EXEC
		return db.Unconfirmed(err)
	}
	var done, failed []string
	var applied []int
	for i, c := range cmds {
		if e := c.Err(); e != nil && !errors.Is(e, goredis.Nil) {
			failed = append(failed, fmt.Sprintf("statement %d (%s): %v", i+1, stmts[i].Text, e))
		} else {
			done, applied = append(done, strconv.Itoa(i+1)), append(applied, i)
		}
	}
	if len(done) == 0 {
		for i, c := range cmds { // one that is refused when it is queued (no memory, a replica, a missing right) discards all of them
			if e := c.Err(); !strings.HasPrefix(e.Error(), "EXECABORT") {
				return fmt.Errorf("statement %d (%s): %w; nothing was applied", i+1, stmts[i].Shown(), e)
			}
		}
		return fmt.Errorf("%w; nothing was applied", err)
	}
	return db.PartlyApplied(fmt.Errorf("%s; statements %s were applied and cannot be rolled back", strings.Join(failed, "; "), strings.Join(done, ", ")), applied)
}

// guardedWrite asks the guards and runs the commands with nothing in between. ARGV: the number of guards, for each its op, its val
// and its command, then the commands; a command is the number of its words and the words. It answers {"done"}, {"guard", which, reply,
// none} with nothing written, or {"stopped", which, error}: the commands before that one are done.
const guardedWrite = `
local p = 2
local function cmd()
  local n, c = tonumber(ARGV[p]), {}
  for i = 1, n do c[i] = ARGV[p + i] end
  p = p + n + 1
  return c
end
for i = 1, tonumber(ARGV[1]) do
  local op, val = ARGV[p], ARGV[p + 1]
  p = p + 2
  local r = redis.pcall(unpack(cmd()))
  if type(r) == 'table' and r.err then return {'stopped', 0, r.err} end
  if type(r) == 'table' then r = r.ok end
  local none = not r or r == 0
  local holds
  if op == 'type' then holds = r == val or r == 'none'
  elseif op == 'same' then holds = r == val
  elseif op == 'score' then holds = not none and tonumber(r) == tonumber(val)
  elseif op == 'some' then holds = not none
  else holds = none end
  if not holds then return {'guard', i, none and '' or tostring(r), none and 1 or 0} end
end
local n = 0
while p <= #ARGV do
  n = n + 1
  local c = cmd()
  local r = redis.pcall(unpack(c))
  if type(r) == 'table' and r.err then return {'stopped', n, r.err} end
  if string.upper(c[1]) == 'COPY' and r == 0 then return {'stopped', n, 'the server copied nothing'} end
end
return {'done'}`

func (s *session) commitScript(ctx context.Context, keys []string, guards []guard, all [][]string, stmts []db.Statement) error {
	args := []any{len(guards)}
	put := func(cmd []string) { args = append(append(args, len(cmd)), toAny(cmd)...) }
	for _, g := range guards {
		args = append(args, g.op, g.val)
		put(g.args)
	}
	for _, a := range all {
		put(a)
	}
	var eval *goredis.Cmd // in a MULTI of its own: that is what the client never sends again when the connection breaks
	_, err := s.c().TxPipelined(ctx, func(p goredis.Pipeliner) error {
		eval = p.Eval(ctx, guardedWrite, keys, args...)
		return nil
	})
	if eval.Err() != nil { // the reason, and not only EXECABORT
		err = eval.Err()
	}
	v := eval.Val()
	if re := goredis.Error(nil); errors.As(err, &re) {
		return fmt.Errorf("other clients write to the key all the time, and a script, which could write in between, is refused (%w); nothing was applied: commit again", err)
	} else if err != nil {
		return db.Unconfirmed(err)
	}
	r, _ := v.([]any)
	at := func(i int) string {
		if i < len(r) {
			return str(r[i])
		}
		return ""
	}
	n, _ := strconv.Atoi(at(1))
	switch {
	case at(0) == "done":
		return nil
	case at(0) == "guard" && n >= 1 && n <= len(guards):
		if err := guards[n-1].answered(stmts, at(2), at(3) == "1", nil); err != nil {
			return err
		}
		return errors.New("a key changed while applying; nothing was applied: commit again")
	case at(0) == "stopped" && n <= 1:
		return fmt.Errorf("%s; nothing was applied", at(2))
	case at(0) == "stopped" && n <= len(stmts):
		return db.StoppedAt(n-1, fmt.Errorf("statement %d (%s): %s; the %d before it were applied and cannot be rolled back", n, stmts[n-1].Text, at(2), n-1))
	}
	return db.Unconfirmed(fmt.Errorf("unexpected answer %v", v))
}

var nothingCopied = errors.New("the server copied nothing: the key is gone, or the new name is taken")

// cmdType is the key type a planned write command needs ("": any type).
var cmdType = map[string]string{
	"SET": "string", "HSET": "hash", "HDEL": "hash", "RPUSH": "list", "LSET": "list", "LREM": "list",
	"SADD": "set", "SREM": "set", "ZADD": "zset", "ZREM": "zset",
}
