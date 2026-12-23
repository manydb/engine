package redis

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	goredis "github.com/redis/go-redis/v9"

	"manydb/internal/db"
)

// findCount is how many keys one SCAN call of a search looks at: about half a millisecond of the server's time, which
// serves nobody else meanwhile. findTime ends a search that would go on for minutes in a very large database (a var so
// tests can lower it).
const findCount = 2000

var findTime = 10 * time.Second

// ObjectTotal implements db.ObjectFinder.
func (s *session) ObjectTotal(ctx context.Context) (int64, error) { return s.c().DBSize(ctx).Result() }

// FindObjects implements db.ObjectFinder with SCAN MATCH: never KEYS, which holds up the server for the whole search.
func (s *session) FindObjects(ctx context.Context, text string, limit int) (db.FoundObjects, error) {
	var out db.FoundObjects
	glob, ok, err := findPattern(text)
	if err != nil {
		return out, err
	}
	stop := time.Now().Add(findTime)
	if d, ok := ctx.Deadline(); ok { // leave time to answer with what was found
		if left := time.Until(d) / 2; left < findTime {
			stop = time.Now().Add(left)
		}
	}
	cl := s.c()
	seen := map[string]bool{}
	var keys []string
	for _, k := range []string{text, realKey(text)} { // the whole name of a key finds it at once, however large the database is
		if t, err := cl.Type(ctx, k).Result(); err == nil && t != "none" && !seen[k] {
			seen[k], keys = true, append(keys, k)
		}
	}
	var cursor uint64
	for {
		page, next, err := cl.Scan(ctx, cursor, glob, findCount).Result()
		if err != nil {
			return out, fmt.Errorf("scan keys: %w", err)
		}
		for _, k := range page {
			if seen[k] || !ok(k) { // SCAN may repeat a key
				continue
			}
			if len(keys) >= limit {
				out.More = true
				break
			}
			seen[k], keys = true, append(keys, k)
		}
		if cursor = next; cursor == 0 || out.More {
			break
		}
		if time.Now().After(stop) {
			out.Partial = true
			break
		}
	}
	// describing the keys takes time as well, and the caller's time can run out in it (a slow server, a busy machine):
	// the keys described by then are the answer, said to be not everything
	out.Objects = make([]db.Object, 0, len(keys))
	for chunk := range slices.Chunk(keys, 1000) {
		objs, err := describe(ctx, cl, chunk)
		if err != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				out.Partial = true
				break
			}
			return out, err
		}
		out.Objects = append(out.Objects, objs...)
	}
	sort.Slice(out.Objects, func(i, j int) bool { return out.Objects[i].Name < out.Objects[j].Name })
	return out, nil
}

// describe turns keys into the objects the sidebar lists, with type and TTL, sorted by the name shown.
func describe(ctx context.Context, cl *goredis.Client, keys []string) ([]db.Object, error) {
	out := make([]db.Object, 0, len(keys))
	for chunk := range slices.Chunk(keys, 1000) {
		pipe := cl.Pipeline()
		types := make([]*goredis.StatusCmd, len(chunk))
		ttls := make([]*goredis.DurationCmd, len(chunk))
		for i, k := range chunk {
			types[i], ttls[i] = pipe.Type(ctx, k), pipe.PTTL(ctx, k)
		}
		pipe.Exec(ctx) // its error is the first command's; each one is looked at below
		for i, k := range chunk {
			d, err := types[i].Result()
			switch {
			case err != nil && goredis.HasErrorPrefix(err, "NOPERM"):
				d = "no access" // an ACL user sees the names of all keys, but may be allowed to touch only some
			case err != nil:
				return nil, fmt.Errorf("key types: %w", err)
			case d == "none": // expired since the SCAN
				continue
			}
			if t := ttls[i].Val(); t > 0 {
				d += fmt.Sprintf(" ttl %ds", ceilSecs(t))
			}
			out = append(out, db.Object{ObjRef: db.ObjRef{Name: keyName(k), Kind: db.KindTable}, Detail: d})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name }) // a quoted name (see keyName) moves
	return out, nil
}

// maxStars bounds the * in a pattern: every one multiplies the work per key on servers without the fix for CVE-2022-36021.
const maxStars = 5

// findPattern makes the MATCH pattern for what the user typed into the filter, and ok, which checks a name that matched.
// The filter ignores case and MATCH does not, so every letter becomes a class: user is [uU][sS][eE][rR].
//
// Text with a * is a pattern for the whole name, with ?, [ab] and \ as in Redis. In any other text these characters stand
// for themselves (cache[1], /search?q=); it may be anywhere in the name, after ^ at its start, before $ at its end.
func findPattern(text string) (glob string, ok func(string) bool, err error) {
	start, end := strings.HasPrefix(text, "^"), strings.HasSuffix(text, "$")
	text = strings.TrimSuffix(strings.TrimPrefix(text, "^"), "$")
	var b strings.Builder
	if strings.Contains(text, "*") {
		stars := 0
		for i := 0; i < len(text); {
			r, n := utf8.DecodeRuneInString(text[i:])
			switch {
			case r == '*':
				if i == 0 || !strings.HasSuffix(text[:i], "*") || strings.HasSuffix(text[:i], `\*`) {
					stars++
					b.WriteByte('*')
				}
			case r == '?':
				b.WriteByte('?')
			case r == '\\' && i+1 < len(text):
				i++
				r, n = utf8.DecodeRuneInString(text[i:])
				writeFolded(&b, text[i:i+n], r)
			case r == '[' && classEnd(text[i:]) > 0:
				n = classEnd(text[i:])
				b.WriteString(text[i : i+n])
			default:
				writeFolded(&b, text[i:i+n], r)
			}
			i += n
		}
		if stars > maxStars {
			return "", nil, fmt.Errorf("a key pattern takes at most %d *", maxStars)
		}
		return b.String(), func(string) bool { return true }, nil
	}
	if k := realKey(text); k != text { // a quoted name, as the sidebar shows one with binary bytes
		text = k
	}
	if !start {
		b.WriteByte('*')
	}
	for i := 0; i < len(text); {
		r, n := utf8.DecodeRuneInString(text[i:])
		writeFolded(&b, text[i:i+n], r)
		i += n
	}
	if !end {
		b.WriteByte('*')
	}
	if text == "" {
		return "*", func(string) bool { return true }, nil
	}
	low := strings.ToLower(text)
	return b.String(), func(k string) bool { // the classes of letters outside ASCII take byte by byte, so more than the two cases
		k = strings.ToLower(k)
		return (!start || strings.HasPrefix(k, low)) && (!end || strings.HasSuffix(k, low)) && strings.Contains(k, low)
	}, nil
}

// classEnd is the length of the [...] at the start of p, 0 when it is not closed.
func classEnd(p string) int {
	for i := 1; i < len(p); i++ {
		switch p[i] {
		case '\\':
			i++
		case ']':
			return i + 1
		}
	}
	return 0
}

// writeFolded writes the pattern for one character, raw, in both cases. MATCH compares bytes: a letter whose cases are
// equally long gets a class for every byte that differs, one whose cases are not (ı) is matched as typed.
func writeFolded(b *strings.Builder, raw string, r rune) {
	lo, up := raw, raw
	if r != utf8.RuneError {
		lo, up = string(unicode.ToLower(r)), string(unicode.ToUpper(r))
	}
	if len(lo) != len(raw) || len(up) != len(raw) {
		lo, up = raw, raw
	}
	for i := range len(raw) {
		switch {
		case lo[i] != up[i]:
			b.Write([]byte{'[', lo[i], up[i], ']'})
		case strings.IndexByte(`*?[]\`, raw[i]) >= 0:
			b.Write([]byte{'\\', raw[i]})
		default:
			b.WriteByte(raw[i])
		}
	}
}

var _ db.ObjectFinder = (*session)(nil)

// scanKeys lists up to max key names, in SCAN order.
func scanKeys(ctx context.Context, cl *goredis.Client, max int) ([]string, error) {
	seen := map[string]bool{}
	var keys []string
	var cursor uint64
	for {
		page, next, err := cl.Scan(ctx, cursor, "*", 1000).Result()
		if err != nil {
			return nil, fmt.Errorf("scan keys: %w", err)
		}
		for _, k := range page {
			if !seen[k] && len(keys) < max {
				seen[k], keys = true, append(keys, k)
			}
		}
		if cursor = next; cursor == 0 || len(keys) >= max {
			return keys, nil
		}
	}
}
