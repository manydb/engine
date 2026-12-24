package redis

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/maphash"
	"math"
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
	// moved: the element at index is no longer the one the grid loaded
	moved func(key, index string) (bool, error)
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
	lk.moved = func(key, index string) (bool, error) {
		i, err := strconv.Atoi(index)
		if err != nil {
			return false, nil
		}
		s.mu.RLock()
		sum, ok := s.lists[key][i]
		s.mu.RUnlock()
		v, err := lk.do("LINDEX", key, index)
		if errors.Is(err, goredis.Nil) {
			return true, nil
		}
		return err == nil && ok && maphash.String(listSeed, v) != sum, err
	}
	return lk
}

// rowGone reports whether the element that an update or a delete is keyed on is there no more: another client removed it, or
// the key's TTL ran out. Writing it anyway would bring it back, without the rest of its key and without the TTL. name is the
// field, the member or the index, and is not used for a string.
func (lk lookup) rowGone(typ, key, name string) (bool, error) {
	if typ == "list" {
		if lk.moved == nil {
			return false, nil
		}
		return lk.moved(key, name)
	}
	v, err := lk.do(readOf(typ, key, name)...)
	if errors.Is(err, goredis.Nil) {
		return true, nil
	}
	return err == nil && v == "0" && typ != "zset", err
}

// check is what a change was planned on. It is read again before the commit is sent: a TTL can run out, and another client can
// write, between the preview and the commit.
type check struct {
	typ, key, name string
	row            bool    // the row name was there
	there          bool    // the key was there: a new element would bring it back without the rest and without its TTL
	free           *string // nothing had this name, which the change writes
	carried        *string // the row's value, which goes along under the new name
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

// valueOf is the command that reads what a renamed field or member takes along.
func valueOf(typ, key, name string) []string {
	if typ == "zset" {
		return []string{"ZSCORE", key, name}
	}
	return []string{"HGET", key, name}
}

// broken finds the first of checks that no longer holds, and says why. All of them are asked in one trip.
func (s *session) broken(ctx context.Context, checks []*check) (int, error) {
	type question struct {
		i    int
		cmd  *goredis.Cmd
		fail func(v string, no bool) error
	}
	var qs []question
	p := s.c().Pipeline()
	for i, ck := range checks {
		ask := func(args []string, fail func(v string, no bool) error) {
			qs = append(qs, question{i, p.Do(ctx, toAny(args)...), fail})
		}
		gone := func(_ string, no bool) error {
			if no {
				return db.ErrRowGone
			}
			return nil
		}
		switch {
		case ck.row && ck.typ == "list":
			if g, err := s.lookup().rowGone(ck.typ, ck.key, ck.name); err != nil {
				return i, err
			} else if g {
				return i, db.ErrRowGone
			}
		case ck.row:
			ask(readOf(ck.typ, ck.key, ck.name), gone)
		case ck.there:
			ask([]string{"EXISTS", ck.key}, gone)
		}
		if ck.free != nil {
			ask(readOf(ck.typ, ck.key, *ck.free), func(_ string, no bool) error {
				if no {
					return nil
				}
				return fmt.Errorf("%q was added by someone else since the preview; reload the key", *ck.free)
			})
		}
		if ck.carried != nil {
			ask(valueOf(ck.typ, ck.key, ck.name), func(v string, _ bool) error {
				if v == *ck.carried {
					return nil
				}
				return fmt.Errorf("the value of %q was changed by someone else since the preview; reload the key", ck.name)
			})
		}
	}
	if len(qs) == 0 {
		return 0, nil
	}
	p.Exec(ctx) // every command keeps its own error
	for _, q := range qs {
		v, err := q.cmd.Result()
		none := errors.Is(err, goredis.Nil)
		if err != nil && !none {
			return q.i, err
		}
		n, isCount := v.(int64)
		if err := q.fail(str(v), none || isCount && n == 0); err != nil {
			return q.i, err
		}
	}
	return 0, nil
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

func inferType(c db.Change) string {
	has := func(n string) bool {
		_, a := find(c.Key, n)
		_, b := find(c.Set, n)
		return a || b
	}
	switch {
	case has("field"):
		return "hash"
	case has("index"):
		return "list"
	case has("score"):
		return "zset"
	case has("member"):
		return "set"
	}
	return "string"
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
		if !exists {
			typ = inferType(c)
		}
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
			row, err := cellText(c.Key[0].Val)
			if err != nil {
				return "", err
			}
			switch typ {
			case "hash":
				return lk.do("HGET", key, row)
			case "list":
				return lk.do("LINDEX", key, row)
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
		ck := &check{typ: typ, key: key, row: c.Kind != db.Insert, there: exists}
		row := &db.RowCheck{Ref: c.ObjRef, Args: []any{ck}, Delete: c.Kind == db.Delete}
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
					ck.row, ck.name = true, name
				}
				removals[i].Text = ""
				delete(gone, [2]string{key, name})
			}
			return ok
		}
		atIndex := func() (string, error) {
			idx, ok := find(c.Key, "index")
			if !ok {
				return "", errors.New(`missing column "index"`)
			}
			i, err := cellText(idx)
			if err != nil || lk.moved == nil {
				return i, err
			}
			if m, err := lk.moved(key, i); err != nil {
				return "", fmt.Errorf("check element %s: %w", i, err)
			} else if m {
				return "", fmt.Errorf("the list changed since it was loaded: element %s is not the one shown; reload it", i)
			}
			return i, nil
		}
		if col, ok := map[string]string{"string": "", "hash": "field", "list": "index", "set": "member", "zset": "member"}[typ]; ok && c.Kind != db.Insert {
			name := ""
			if col != "" {
				if name, err = need(c.Key, col); err != nil {
					return nil, fmt.Errorf("%s: %w", key, err)
				}
			}
			if typ != "list" && typ != "string" { // atIndex looks at a list, and a string has nothing but its key
				if g, err := lk.rowGone(typ, key, name); err != nil {
					return nil, fmt.Errorf("%s: check %q: %w", key, name, err)
				} else if g {
					return nil, fmt.Errorf("%s: %w", key, db.ErrRowGone)
				}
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
						if v, err = lk.do("HGET", key, old); err != nil {
							return fmt.Errorf("read value of field %q: %w", old, err)
						}
						ck.carried = &v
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
					idx, err := atIndex()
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
					idx, err := atIndex()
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
						if score, err = lk.do("ZSCORE", key, old); err != nil {
							return fmt.Errorf("read score of %q: %w", old, err)
						}
						ck.carried = &score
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
	var checks []*check
	var checked []int // the statement of each
	for i, st := range stmts {
		if st.Check == nil {
			continue
		}
		ck := st.Check.Args[0].(*check)
		if len(checks) > 0 && checks[len(checks)-1] == ck {
			continue
		}
		checks, checked = append(checks, ck), append(checked, i)
		if _, ok := want[ck.key]; !ok { // the new name of a key
			want[ck.key], keys = "", append(keys, ck.key)
		}
		if ck.row && want[ck.key] == "" { // DEL takes a key of any type
			want[ck.key] = ck.typ
		}
	}
	err := s.c().Watch(ctx, func(tx *goredis.Tx) error {
		for _, k := range keys {
			if want[k] == "" {
				continue
			}
			typ, err := tx.Type(ctx, k).Result()
			if err != nil {
				return fmt.Errorf("type of %q: %w", k, err)
			}
			if typ != "none" && typ != want[k] {
				return fmt.Errorf("key %q is now a %s, not a %s; nothing was applied", k, typ, want[k])
			}
		}
		if i, err := s.broken(ctx, checks); err != nil {
			i = checked[i]
			return fmt.Errorf("statement %d (%s): %w; nothing was applied", i+1, stmts[i].Shown(), err)
		}
		cmds, err := tx.TxPipelined(ctx, func(p goredis.Pipeliner) error {
			for _, a := range all {
				p.Do(ctx, toAny(a)...)
			}
			return nil
		})
		for i, c := range cmds { // COPY has no error for a key that is gone or a name that is taken: it answers 0
			if n, ok := c.(*goredis.Cmd); ok && strings.EqualFold(all[i][0], "COPY") && err == nil && n.Val() == int64(0) {
				err = nothingCopied
				c.SetErr(err)
			}
		}
		if errors.Is(err, goredis.TxFailedErr) {
			return errors.New("a key changed while applying; nothing was applied")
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
	}, keys...)
	if err != nil {
		if err = fmt.Errorf("apply: %w", err); !db.OutcomeUnknown(err) {
			err = db.NothingSaved(err) // as long as it is not marked as partly applied
		}
		return err
	}
	return nil
}

var nothingCopied = errors.New("the server copied nothing: the key is gone, or the new name is taken")

// cmdType is the key type a planned write command needs ("": any type).
var cmdType = map[string]string{
	"SET": "string", "HSET": "hash", "HDEL": "hash", "RPUSH": "list", "LSET": "list", "LREM": "list",
	"SADD": "set", "SREM": "set", "ZADD": "zset", "ZREM": "zset",
}
