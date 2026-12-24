package redis

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/maphash"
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
		if !ok {
			return false, nil
		}
		v, err := lk.do("LINDEX", key, index)
		if errors.Is(err, goredis.Nil) {
			return true, nil
		}
		return err == nil && maphash.String(listSeed, v) != sum, err
	}
	return lk
}

// rowGone reports whether the element that an update or a delete is keyed on is there no more: another client removed it, or
// the key's TTL ran out. Writing it anyway would bring it back, without the rest of its key and without the TTL. name is the
// field, the member or the index, and is not used for a string.
func (lk lookup) rowGone(typ, key, name string) (bool, error) {
	args := []string{"EXISTS", key}
	switch typ {
	case "hash":
		args = []string{"HEXISTS", key, name}
	case "list":
		if lk.moved == nil {
			return false, nil
		}
		return lk.moved(key, name)
	case "set":
		args = []string{"SISMEMBER", key, name}
	case "zset":
		args = []string{"ZSCORE", key, name}
	}
	v, err := lk.do(args...)
	if errors.Is(err, goredis.Nil) {
		return true, nil
	}
	return err == nil && v == "0" && typ != "zset", err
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
	gone := map[[2]string]int{} // key and field or member removed by an earlier change of this plan: its place in removals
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
		// taken: writing name would overwrite another field or member (cmd answers nil when there is none)
		taken := func(cmd, name string) (bool, error) {
			if _, ok := gone[[2]string{key, name}]; ok {
				return false, nil
			}
			v, err := lk.do(cmd, key, name)
			if errors.Is(err, goredis.Nil) {
				return false, nil
			}
			return err == nil && (v != "0" || cmd == "ZSCORE"), err
		}
		var check *db.RowCheck
		remove := func(name string, args ...string) {
			gone[[2]string{key, name}] = len(removals)
			removals = append(removals, db.Statement{Text: formatCommand(args...), Check: check, Change: n + 1})
		}
		// replaces: this change writes name, which an earlier one removes. The write replaces it, so the removal, which would
		// now come after it, is left out; its check stays.
		replaces := func(name string) bool {
			i, ok := gone[[2]string{key, name}]
			if ok {
				if check == nil {
					check = removals[i].Check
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
			check = &db.RowCheck{Ref: c.ObjRef, Args: []any{typ, key, name}, Delete: c.Kind == db.Delete}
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
			out = append(out, db.Statement{Text: formatCommand(a...), Check: check, Change: n + 1})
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
	switch op {
	case db.OpDropObject, db.OpTruncate:
		return st("DEL", ref.Name)
	case db.OpRenameObject:
		if opts["new_name"] == "" {
			return nil, errors.New("rename needs new_name")
		}
		// RENAME silently overwrites an existing destination key
		if s.c() != nil { // planning without a server (unit tests) has nothing to check
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if n, err := s.c().Exists(ctx, opts["new_name"]).Result(); err != nil {
				return nil, err
			} else if n > 0 {
				return nil, fmt.Errorf("key %q already exists", opts["new_name"])
			}
		}
		return st("RENAME", ref.Name, opts["new_name"])
	case db.OpClone:
		if opts["new_name"] == "" {
			return nil, errors.New("clone needs new_name")
		}
		if !truthy(opts["with_data"]) {
			return nil, errors.New("redis cannot clone a key without its data")
		}
		return st("COPY", ref.Name, opts["new_name"])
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
		// a TTL can run out, and another client can write, between the preview and the commit
		lk := s.lookup()
		for i, st := range stmts {
			if st.Check == nil {
				continue
			}
			typ, key, name := st.Check.Args[0].(string), st.Check.Args[1].(string), st.Check.Args[2].(string)
			if gone, err := lk.rowGone(typ, key, name); err != nil {
				return fmt.Errorf("check %q: %w", key, err)
			} else if gone {
				return fmt.Errorf("statement %d (%s): %w; nothing was applied", i+1, st.Shown(), db.ErrRowGone)
			}
		}
		cmds, err := tx.TxPipelined(ctx, func(p goredis.Pipeliner) error {
			for _, a := range all {
				p.Do(ctx, toAny(a)...)
			}
			return nil
		})
		if errors.Is(err, goredis.TxFailedErr) {
			return errors.New("a key changed while applying; nothing was applied")
		}
		if err == nil || errors.Is(err, goredis.Nil) {
			return nil
		}
		if re := goredis.Error(nil); !errors.As(err, &re) { // no answer to EXEC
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
			return fmt.Errorf("%w; nothing was applied", err)
		}
		return db.PartlyApplied(fmt.Errorf("%s; statements %s were applied and cannot be rolled back", strings.Join(failed, "; "), strings.Join(done, ", ")), applied)
	}, keys...)
	if err != nil {
		return fmt.Errorf("apply: %w", err)
	}
	return nil
}

// cmdType is the key type a planned write command needs ("": any type).
var cmdType = map[string]string{
	"SET": "string", "HSET": "hash", "HDEL": "hash", "RPUSH": "list", "LSET": "list", "LREM": "list",
	"SADD": "set", "SREM": "set", "ZADD": "zset", "ZREM": "zset",
}
