package redis

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"manydb/internal/db"
)

var _ db.RowStreamer = (*session)(nil)

var errMoved = errors.New("others changed the list while it was read, so its elements moved: read it again")

// StreamRows reads a whole key (see db.RowStreamer). Rows loads at most maxLoad elements to sort or filter them, so its pages end there.
//   - A list and a stream come in their own order, page by page.
//   - A hash, a set or a sorted set of up to maxLoad elements is loaded and sorted as asked. A larger one is walked once with
//     SCAN, in the order of the server: every element that is there all the time is returned, whatever others write.
func (s *session) StreamRows(ctx context.Context, q db.RowQuery, each func(*db.Result) error) error {
	q.Name = realKey(q.Name)
	typ, err := s.typeOf(ctx, q.Name)
	if err != nil {
		return err
	}
	names, err := colNames(typ)
	if err != nil {
		return err
	}
	sent := false
	emit := func(rows [][]any) error { // also without a row that the filters let through: the columns are told once
		if rows, err = filterRows(rows, names, q.Filters); err != nil {
			return err
		}
		for part := range slices.Chunk(rows, db.StreamBatch) {
			sent = true
			if err := each(rowResult(typ, names, part, q.Columns)); err != nil {
				return err
			}
		}
		return nil
	}
	switch typ {
	case "list":
		err = s.walkList(ctx, q.Name, emit)
	case "stream":
		err = s.walkStream(ctx, q.Name, emit)
	default:
		var rows [][]any
		walk := true
		n, cerr := s.Count(ctx, db.RowQuery{ObjRef: q.ObjRef}, true)
		if err = cerr; err == nil && n.N <= int64(maxLoad) {
			rows, walk, err = s.loadAll(ctx, q.Name, typ) // it can have grown past maxLoad since
		}
		switch {
		case err != nil:
		case walk:
			err = s.walkScan(ctx, q.Name, typ, emit)
		default:
			if err = sortRows(rows, names, q.Sort); err == nil {
				err = emit(rows)
			}
		}
	}
	if err != nil {
		return err
	}
	if !sent {
		return each(rowResult(typ, names, nil, q.Columns))
	}
	return nil
}

// stillThere ends a walk of several reads: a key that expired or was deleted meanwhile looks as if the last element had come.
func (s *session) stillThere(ctx context.Context, key string) error {
	n, err := s.c().Exists(ctx, key).Result()
	if err != nil {
		return fmt.Errorf("exists %q: %w", key, err)
	}
	if n == 0 {
		return fmt.Errorf("the key %q expired or was deleted while it was read", key)
	}
	return nil
}

// walkList reads a list by index. A push or a pop at the head moves every element, and the next page would repeat or leave out
// some: each page starts with the last element of the one before, which has to be the same.
func (s *session) walkList(ctx context.Context, key string, emit func([][]any) error) error {
	n, err := s.c().LLen(ctx, key).Result()
	if err != nil {
		return fmt.Errorf("llen %q: %w", key, err)
	}
	size := db.StreamBatch
	if n <= int64(maxLoad) { // in one read, which nobody can come between
		size = maxLoad
	}
	last := ""
	for at := 0; ; {
		from := max(at-1, 0)
		vs, err := s.c().LRange(ctx, key, int64(from), int64(at+size-1)).Result()
		if err != nil {
			return fmt.Errorf("lrange %q: %w", key, err)
		}
		if at > 0 {
			if len(vs) == 0 || vs[0] != last {
				return errMoved
			}
			vs = vs[1:]
		}
		rows := make([][]any, len(vs))
		for i, v := range vs {
			rows[i] = []any{int64(at + i), cell(v)}
		}
		if err := emit(rows); err != nil {
			return err
		}
		if len(vs) < size {
			return nil
		}
		at, last = at+len(vs), vs[len(vs)-1]
	}
}

// walkStream reads a stream by the IDs of its entries, which never change.
func (s *session) walkStream(ctx context.Context, key string, emit func([][]any) error) error {
	for from := "-"; ; {
		ms, err := xrange(ctx, s.c(), key, from, db.StreamBatch)
		if err != nil {
			return err
		}
		rows := make([][]any, len(ms))
		for i, m := range ms {
			rows[i] = []any{m.id, m.json()}
		}
		if err := emit(rows); err != nil {
			return err
		}
		if len(ms) < db.StreamBatch {
			if from == "-" {
				return nil
			}
			return s.stillThere(ctx, key)
		}
		from = "(" + ms[len(ms)-1].id
	}
}

// walkScan reads a hash, a set or a sorted set with SCAN, which can return an element again while the server resizes the key.
// Of the names only a digest is kept, 16 bytes for each.
func (s *session) walkScan(ctx context.Context, key, typ string, emit func([][]any) error) error {
	seen := map[[16]byte]struct{}{}
	step := map[string]int{"hash": 2, "zset": 2, "set": 1}[typ]
	for cursor := uint64(0); ; {
		var items []string
		var err error
		switch typ {
		case "hash":
			items, cursor, err = s.c().HScan(ctx, key, cursor, "*", db.StreamBatch).Result()
		case "zset":
			items, cursor, err = s.c().ZScan(ctx, key, cursor, "*", db.StreamBatch).Result()
		default:
			items, cursor, err = s.c().SScan(ctx, key, cursor, "*", db.StreamBatch).Result()
		}
		if err != nil {
			return fmt.Errorf("scan %q: %w", key, err)
		}
		var rows [][]any
		for i := 0; i+step <= len(items); i += step {
			sum := sha256.Sum256([]byte(items[i]))
			id := [16]byte(sum[:16])
			if _, twice := seen[id]; twice {
				continue
			}
			seen[id] = struct{}{}
			row := []any{cell(items[i])}
			switch typ {
			case "hash":
				row = append(row, cell(items[i+1]))
			case "zset":
				score, err := strconv.ParseFloat(items[i+1], 64)
				if err != nil {
					return fmt.Errorf("zscan %q: score %q: %w", key, items[i+1], err)
				}
				row = append(row, score)
			}
			rows = append(rows, row)
		}
		if err := emit(rows); err != nil {
			return err
		}
		if cursor == 0 {
			return s.stillThere(ctx, key)
		}
	}
}
