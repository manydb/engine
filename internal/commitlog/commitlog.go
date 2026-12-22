// Package commitlog records the rows a grid commit is about to change, for the history entry of that commit
// ([general] log_original_values). The record is the entry's "orig" field: JSON with the type of every value kept.
package commitlog

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"

	"manydb/internal/db"
	"manydb/internal/guard"
	"manydb/internal/store"
)

const (
	version = 1
	// A commit past either limit is logged up to it; Record.More counts the rows that were left out.
	maxRows  = 500
	maxBytes = store.MaxOriginalBytes
	// readTimeout bounds the reads before a commit: the log must not hold a commit up for long.
	readTimeout = 10 * time.Second
	chunk       = 100 // rows read per query on a table with a one-column key
)

// Reasons a row has no Before (Row.Note).
const (
	noteEngine  = "this engine's rows are not read back"
	noteNoKey   = "the table has no unique key"
	noteTx      = "sent inside an open transaction"
	noteUnread  = "the row could not be read"
	noteMissing = "the row was not found before the commit"
)

// Record is one commit.
type Record struct {
	Version int    `json:"v"`
	Rows    []*Row `json:"rows"`
	More    int    `json:"more,omitempty"` // changed rows left out by the size limits
}

// Row is one changed row.
type Row struct {
	Op     string `json:"op"` // update | delete
	Schema string `json:"schema,omitempty"`
	Table  string `json:"table"`
	// Key is what the statement matched on: the primary key, or every loaded value on a table without one.
	Key map[string]value `json:"key,omitempty"`
	// Before is the whole row as it was, without the masked columns; nil when it was not read (Note says why).
	Before map[string]value `json:"before,omitempty"`
	Masked []string         `json:"masked,omitempty"` // columns hidden by the connection's mask rules: never logged
	Note   string           `json:"note,omitempty"`

	ref db.ObjRef
	key []db.KeyVal
}

// Before reads the rows changes will update or delete, before the commit is sent. It never fails the commit: a row
// that cannot be read keeps its key and a note. inTx says the session is inside a transaction the user opened, where
// a failed read would abort their work, so nothing is read there. Nil when no row is updated or deleted.
//
// shortcut: the rows are read just before the commit, not in its transaction, so a write by someone else in between is
// not seen; reading them inside Apply would need every driver to do it.
func Before(ctx context.Context, sess db.Session, changes []db.Change, inTx bool) *Record {
	r := &Record{Version: version}
	for _, c := range changes {
		if c.Kind == db.Insert || len(c.Key) == 0 {
			continue
		}
		if len(r.Rows) == maxRows {
			r.More++
			continue
		}
		ref := c.ObjRef
		if ref.Schema == "" && sess.Caps().Schemas { // the current schema may be another one when the log is read
			ref.Schema = sess.CurrentSchema()
		}
		row := &Row{Op: "update", Schema: ref.Schema, Table: ref.Name, Key: map[string]value{}, ref: ref, key: c.Key}
		if c.Kind == db.Delete {
			row.Op = "delete"
		}
		for _, kv := range c.Key {
			row.set(row.Key, kv.Col, kv.Val)
		}
		r.Rows = append(r.Rows, row)
	}
	if len(r.Rows) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, readTimeout)
	defer cancel()
	switch {
	case !readable(sess.Caps()):
		r.note(noteEngine)
	case inTx:
		r.note(noteTx)
	default:
		r.readBefore(ctx, sess)
	}
	return r
}

// readable: the engines whose rows can be read by key and written back in one transaction.
func readable(c db.Capabilities) bool { return c.Transactions && !c.Document && db.CanSeek(c.Dialect) }

func (r *Record) note(s string) {
	for _, row := range r.Rows {
		row.Note = s
	}
}

func (r *Record) readBefore(ctx context.Context, sess db.Session) {
	byTable := map[db.ObjRef][]*Row{}
	var order []db.ObjRef
	for _, row := range r.Rows {
		if _, ok := byTable[row.ref]; !ok {
			order = append(order, row.ref)
		}
		byTable[row.ref] = append(byTable[row.ref], row)
	}
	for _, ref := range order {
		rows := byTable[ref]
		cols, err := sess.Columns(ctx, ref)
		pk := uniqueKey(cols)
		var keys [][]db.KeyVal
		var want []*Row
		for _, row := range rows {
			switch {
			case err != nil:
				row.Note = noteUnread
			case !isKey(pk, row.key):
				row.Note = noteNoKey
			default:
				keys, want = append(keys, row.key), append(want, row)
			}
		}
		got, err := fetch(ctx, sess, ref, keys)
		for i, row := range want {
			switch {
			case got[i] != nil:
				row.Before = map[string]value{}
				for col, v := range got[i] {
					row.set(row.Before, col, v)
				}
			case err != nil:
				row.Note = noteUnread
			default:
				row.Note = noteMissing
			}
		}
	}
}

// set stores a cell, unless the connection's mask hides it: the placeholder must not pass for data.
func (row *Row) set(m map[string]value, col string, v any) {
	if v == guard.Masked {
		if !slices.Contains(row.Masked, col) {
			row.Masked = append(row.Masked, col)
			slices.Sort(row.Masked)
		}
		return
	}
	m[col] = value{v}
}

// uniqueKey is the column names of the key that identifies one row; empty when the table has none.
func uniqueKey(cols []db.Column) []string {
	var pk []string
	for _, c := range cols {
		if c.RowKey() {
			pk = append(pk, c.Name)
		}
	}
	return pk
}

func isKey(pk []string, key []db.KeyVal) bool {
	if len(pk) == 0 || len(pk) != len(key) {
		return false
	}
	for _, kv := range key {
		if !slices.Contains(pk, kv.Col) || db.IsNull(kv.Val) || kv.Val == guard.Masked {
			return false
		}
	}
	return true
}

// fetch reads the row of every key (all of one table, all with the same columns). out[i] is nil when keys[i] was not
// found; on an error the rows read so far are kept.
func fetch(ctx context.Context, sess db.Session, ref db.ObjRef, keys [][]db.KeyVal) (out []map[string]any, err error) {
	out = make([]map[string]any, len(keys))
	if len(keys) == 0 {
		return out, nil
	}
	dialect, step := sess.Caps().Dialect, 1
	if len(keys[0]) == 1 { // k = 1 OR k = 2 ... : a filter set joins its filters one way only, so not with a composite key
		step = chunk
	}
	at := make(map[string][]int, len(keys))
	for i, k := range keys {
		at[ident(k)] = append(at[ident(k)], i)
	}
	names := make([]string, len(keys[0]))
	for i, kv := range keys[0] {
		names[i] = kv.Col
	}
	for part := range slices.Chunk(keys, step) {
		fs := db.FilterSet{Or: step > 1}
		for _, k := range part {
			for _, kv := range k {
				fs.Filters = append(fs.Filters, equals(dialect, kv))
			}
		}
		res, err := sess.Rows(ctx, db.RowQuery{ObjRef: ref, Filters: fs, Limit: len(part) + 1, Key: names})
		if err != nil {
			return out, err
		}
		for _, cells := range res.Rows {
			m := make(map[string]any, len(cells))
			for i, c := range res.Columns {
				if i < len(cells) {
					m[c.Name] = cells[i]
				}
			}
			k := make([]db.KeyVal, len(names))
			for i, n := range names {
				k[i] = db.KeyVal{Col: n, Val: m[n]}
			}
			for _, i := range at[ident(k)] {
				out[i] = m
			}
		}
	}
	return out, nil
}

// ident is a key's values as one string, to match a row read back with the key it was asked for.
func ident(key []db.KeyVal) string {
	parts := make([]string, len(key))
	for i, kv := range key {
		parts[i] = strconv.Quote(kv.Col) + "=" + strconv.Quote(db.FormatValue(kv.Val))
	}
	slices.Sort(parts)
	return strings.Join(parts, ",")
}

// equals is the filter column = value. A filter's value is text, which every server converts to the column's type;
// numbers and binary keys are written into the condition instead, as the text of a binary value is not the value.
func equals(dialect string, kv db.KeyVal) db.Filter {
	d, _ := db.DialectFor(dialect)
	lit := ""
	switch v := kv.Val.(type) {
	case int64, uint64:
		lit = db.FormatValue(v)
	case []byte:
		switch h := hex.EncodeToString(v); dialect {
		case "mysql", "sqlite":
			lit = "X'" + h + "'"
		case "mssql":
			lit = "0x" + h
		case "oracle":
			lit = "HEXTORAW('" + h + "')"
		case "duckdb":
			lit = "from_hex('" + h + "')"
		}
	}
	if lit != "" {
		return db.Filter{Column: db.RawColumn, Value: d.Quote(kv.Col) + " = " + lit, Enabled: true}
	}
	return db.Filter{Column: kv.Col, Op: "=", Value: db.FormatValue(kv.Val), Enabled: true}
}

// String is the record as the history stores it. Rows past the size limit are dropped from the end and counted in
// More, so what is stored is always whole JSON. Empty for a nil record.
func (r *Record) String() string {
	if r == nil {
		return ""
	}
	size, keep := 64, 0
	for _, row := range r.Rows {
		b, err := json.Marshal(row)
		if err != nil || size+len(b)+1 > maxBytes {
			break
		}
		size += len(b) + 1
		keep++
	}
	b, err := json.Marshal(Record{Version: r.Version, Rows: r.Rows[:keep], More: r.More + len(r.Rows) - keep})
	if err != nil {
		return ""
	}
	return string(b)
}
