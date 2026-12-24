package web

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"manydb/internal/db"
)

// Val is an edited cell: a JSON string, null, {"$":"null"|"default"|"empty"} or {"$expr":"NOW()"}.
type Val struct{ V any }

func (v *Val) UnmarshalJSON(b []byte) error {
	if len(b) == 0 {
		return fmt.Errorf("empty value")
	}
	switch b[0] {
	case 'n':
		v.V = db.Null
	case '"':
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		v.V = s
	case '{':
		var m map[string]string
		if err := json.Unmarshal(b, &m); err != nil {
			return fmt.Errorf("bad special value: %w", err)
		}
		if e, ok := m["$expr"]; ok {
			if err := checkExpr(e); err != nil {
				return err
			}
			// only the dialog's macros run as-is; anything else is advanced mode and must say so
			if !exprMacro(e) && m["$advanced"] != "true" {
				return fmt.Errorf(`$expr %q is not one of the built-in macros; send "$advanced":"true" to run an arbitrary expression`, e)
			}
			v.V = db.Expr(strings.TrimSpace(e))
			return nil
		}
		switch m["$"] {
		case "null":
			v.V = db.Null
		case "default":
			v.V = db.Default
		case "empty":
			v.V = db.Empty
		default:
			return fmt.Errorf(`special value must be {"$":"null|default|empty"} or {"$expr":"..."}`)
		}
	default: // numbers and booleans travel as their text, like the TUI's edit buffer
		v.V = string(b)
	}
	return nil
}

type editReq struct {
	ResultID string `json:"resultId"`
	Updates  []struct {
		Row *int              `json:"row"`
		Key map[string]string `json:"key,omitempty"` // optional PK values the client saw; verified against the snapshot
		Set map[string]Val    `json:"set"`
	} `json:"updates"`
	Deletes    []int               `json:"deletes"`
	DeleteKeys []map[string]string `json:"deleteKeys,omitempty"` // optional, parallel to Deletes
	Inserts    []map[string]Val    `json:"inserts"`
	Like       []string            `json:"like,omitempty"` // optional, parallel to Inserts: the document a new row is a copy of (db.Change.Like)
	From       []int               `json:"from,omitempty"` // optional, parallel to Inserts: the row of the result a new row is a copy of, below 0 = none
	whole      *db.Result          // the page with every column, when a new row has a value for one that is hidden (wholeRows)
}

// wholeRows reads the page behind c again with every column when one of the new rows brings a value for a hidden one: the copy of
// a row holds the whole row, and what is stored in it can be more than its text says.
func (ss *session) wholeRows(r *http.Request, c *cached, inserts []map[string]Val) (*db.Result, error) {
	if len(c.page.Columns) == 0 {
		return nil, nil
	}
	shown := map[string]bool{}
	for _, col := range c.res.Columns {
		shown[col.Name] = true
	}
	for _, ins := range inserts {
		for n := range ins {
			if shown[n] {
				continue
			}
			ctx, cancel := ss.ctx(r)
			defer cancel()
			q := c.page
			q.Columns = nil
			res, err := ss.o.Sess.Rows(ctx, q)
			if err != nil {
				return nil, bad("the hidden columns could not be read: %v", err)
			}
			return res, nil
		}
	}
	return nil, nil
}

// buildChanges is the server-side twin of ui.Grid.Changes: keys come from the cached original
// values, deletes run first and inserts last so a freed key can be reused.
func buildChanges(c *cached, req editReq) ([]db.Change, error) {
	if c.ref.Name == "" {
		return nil, bad("this result is read-only (it is not a plain table view)")
	}
	idx := map[string]int{}
	for i, col := range c.res.Columns {
		idx[col.Name] = i
	}
	var keyCols []int
	shared := false                                   // the table has a key, but several rows can share it (ClickHouse sorting key): rows are matched on every value
	if len(req.Updates) > 0 || len(req.Deletes) > 0 { // inserts need no key, so a hidden PK only blocks update/delete
		anyKey := false
		for _, col := range c.cols {
			if col.PK {
				anyKey = true
			}
			if !col.RowKey() {
				continue
			}
			i, ok := idx[col.Name]
			if !ok {
				return nil, bad("primary key column %q is hidden; show it before editing", col.Name)
			}
			keyCols = append(keyCols, i)
		}
		if len(keyCols) == 0 && anyKey { // like the terminal grid: duplicate rows are all affected
			shared = true
			for i := range c.res.Columns {
				keyCols = append(keyCols, i)
			}
		}
		if len(keyCols) == 0 { // a key-less WHERE could hit many rows; the TUI refuses too
			return nil, bad("this table has no primary key; rows cannot be updated or deleted safely")
		}
	}
	key := func(row int, want map[string]string) ([]db.KeyVal, error) {
		if row < 0 || row >= len(c.res.Rows) {
			return nil, bad("row %d out of range", row)
		}
		kv := make([]db.KeyVal, len(keyCols))
		for j, ci := range keyCols {
			kv[j] = db.KeyVal{Col: c.res.Columns[ci].Name, Val: c.res.Rows[row][ci]}
			if w, seen := want[kv[j].Col]; want != nil && (seen || !shared) && w != db.FormatValue(kv[j].Val) {
				return nil, bad("row %d no longer matches what was edited (%s changed); reload the table", row, kv[j].Col)
			}
		}
		return kv, nil
	}
	if req.DeleteKeys != nil && len(req.DeleteKeys) != len(req.Deletes) {
		return nil, bad("deleteKeys must match deletes")
	}
	types := map[string]string{}
	for _, col := range c.cols {
		types[col.Name] = col.Type
	}
	cols := c.res.Columns
	set := func(m map[string]Val, orig []any, copied bool) ([]db.KeyVal, error) { // orig: the row as loaded, for a new one the row it is a copy of, or nil
		for n := range m {
			if _, ok := idx[n]; !ok {
				return nil, bad("unknown column %q", n)
			}
		}
		var out []db.KeyVal
		for i, col := range cols { // result order keeps the SQL deterministic
			if v, ok := m[col.Name]; ok {
				var old any
				if orig != nil {
					old = orig[i]
				}
				s, isText := v.V.(string)
				if copied && isText && !db.IsNull(old) && s == db.FormatValue(old) { // as it was copied: the text does not say what is stored
					out = append(out, db.KeyVal{Col: col.Name, Val: old})
					continue
				}
				if isText && isCut(s) {
					b, bin := old.([]byte)
					if !copied || !bin || len(b) <= largeCell || s != cutText(b) {
						return nil, bad("column %q: this is only the start of a large value, so it was not taken; open the value or copy it again", col.Name)
					}
					out = append(out, db.KeyVal{Col: col.Name, Val: old})
					continue
				}
				val, err := db.EditedValue(v.V, old, cmp.Or(col.Type, types[col.Name]))
				if err != nil {
					return nil, bad("column %q: %v", col.Name, err)
				}
				out = append(out, db.KeyVal{Col: col.Name, Val: val})
			}
		}
		return out, nil
	}
	var out []db.Change
	seen := map[int]bool{}
	for i, row := range req.Deletes {
		if seen[row] {
			continue
		}
		seen[row] = true
		var want map[string]string
		if req.DeleteKeys != nil {
			want = req.DeleteKeys[i]
		}
		k, err := key(row, want)
		if err != nil {
			return nil, err
		}
		out = append(out, db.Change{Kind: db.Delete, ObjRef: c.ref, Key: k})
	}
	updated := map[int]bool{}
	for _, u := range req.Updates {
		if u.Row == nil {
			return nil, bad("update without a row")
		}
		if seen[*u.Row] {
			return nil, bad("row %d is both deleted and updated", *u.Row)
		}
		if updated[*u.Row] { // one UPDATE per row: a second keyed on the old snapshot can miss after the first changes the key
			return nil, bad("row %d is updated twice: send one update with all its changed columns", *u.Row)
		}
		updated[*u.Row] = true
		k, err := key(*u.Row, u.Key)
		if err != nil {
			return nil, err
		}
		s, err := set(u.Set, c.res.Rows[*u.Row], false)
		if err != nil {
			return nil, err
		}
		if len(s) == 0 {
			return nil, bad("row %d: update without changed columns", *u.Row)
		}
		out = append(out, db.Change{Kind: db.Update, ObjRef: c.ref, Key: k, Set: s})
	}
	if req.Like != nil && len(req.Like) != len(req.Inserts) {
		return nil, bad("like must match inserts")
	}
	if req.From != nil && len(req.From) != len(req.Inserts) {
		return nil, bad("from must match inserts")
	}
	var hidden, whole []int // columns of req.whole that the result does not have; the row of it that each copied row is
	if req.whole != nil {
		names, rows := make([]string, len(cols)), [][]any{}
		for i, col := range cols {
			names[i] = col.Name
		}
		for _, f := range req.From {
			if f >= 0 && f < len(c.res.Rows) {
				rows = append(rows, c.res.Rows[f])
			}
		}
		whole = db.WholeRows(names, rows, req.whole)
		cols = slices.Clip(cols)
		for i, col := range req.whole.Columns {
			if _, ok := idx[col.Name]; !ok {
				hidden, cols, idx[col.Name] = append(hidden, i), append(cols, col), len(cols)
			}
		}
	}
	for i, ins := range req.Inserts {
		var src []any
		if req.From != nil && req.From[i] >= 0 {
			if req.From[i] >= len(c.res.Rows) {
				return nil, bad("row %d out of range", req.From[i])
			}
			src = c.res.Rows[req.From[i]]
			if whole != nil {
				src = slices.Clip(src)
				for _, h := range hidden {
					var v any // of a row that changed since: the text the browser has says what is copied
					if whole[0] >= 0 {
						v = req.whole.Rows[whole[0]][h]
					}
					src = append(src, v)
				}
				whole = whole[1:]
			}
		}
		s, err := set(ins, src, src != nil)
		if err != nil {
			return nil, err
		}
		ch := db.Change{Kind: db.Insert, ObjRef: c.ref, Set: s}
		if req.Like != nil {
			ch.Like = req.Like[i]
		}
		out = append(out, ch)
	}
	if len(out) == 0 {
		return nil, bad("no changes to apply")
	}
	return out, nil
}

var exprMacros = map[string]bool{
	"now()": true, "current_timestamp": true, "current_date": true, "current_time": true, "localtimestamp": true,
	"gen_random_uuid()": true, "uuid_generate_v4()": true, "uuid()": true, "unix_timestamp()": true,
}

// exprMacro reports whether e is one of the value macros the cell dialog offers.
func exprMacro(e string) bool {
	return exprMacros[strings.ToLower(strings.Join(strings.Fields(e), ""))]
}

// checkExpr is db.CheckExpr (kept for the callers here).
func checkExpr(e string) error { return db.CheckExpr(e) }
