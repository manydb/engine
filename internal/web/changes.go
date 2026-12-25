package web

import (
	"cmp"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"manydb/internal/db"
)

// Val is an edited cell: a JSON string, null, {"$":"null"|"default"|"empty"}, {"$expr":"NOW()"} or
// {"$text":"61ff62"}: a text that is not UTF-8, by its bytes.
type Val struct{ V any }

// rawText is a text that came by its bytes: it is stored as it is, whatever it reads like.
type rawText string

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
		if digits, ok := m["$text"]; ok {
			b, err := hex.DecodeString(digits)
			if err != nil {
				return fmt.Errorf("$text must be two hex digits for each byte")
			}
			v.V = rawText(b)
			return nil
		}
		if digits, ok := m["$bytes"]; ok { // binary data, whatever the type of the column
			b, err := hex.DecodeString(digits)
			if err != nil {
				return fmt.Errorf("$bytes must be two hex digits for each byte")
			}
			v.V = b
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
			return fmt.Errorf(`special value must be {"$":"null|default|empty"}, {"$expr":"..."}, {"$text":"<hex>"} or {"$bytes":"<hex>"}`)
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
	dialect    string              // of the connection, for db.EditedValue
	whole      *db.Result          // the rows with every column, when a new row has a value for one that is not shown (wholeRows)
	wholeAt    []int               // which row of whole each row in From is, -1 = none (one entry for every From from 0 on)
}

// wholeRows sets req.whole when one of the new rows brings a value for a column the result does not show: the copy of a row holds
// the whole row, and what is stored in it can be more than its text says. A table page is read again with every column, the rows
// of a query by their key.
func (ss *session) wholeRows(r *http.Request, c *cached, req *editReq) error {
	shown := make([]string, len(c.res.Columns))
	for i, col := range c.res.Columns {
		shown[i] = col.Name
	}
	extra := slices.ContainsFunc(req.Inserts, func(ins map[string]Val) bool {
		for n := range ins {
			if !slices.Contains(shown, n) {
				return true
			}
		}
		return false
	})
	if !extra || c.stmt == "" && len(c.page.Columns) == 0 && db.WholeColumns(c.cols) == nil {
		return nil
	}
	var rows [][]any
	for _, f := range req.From {
		if f >= 0 && f < len(c.res.Rows) {
			rows = append(rows, c.res.Rows[f])
		}
	}
	var err error
	if c.stmt != "" {
		if req.whole, req.wholeAt, err = ss.readWhole(r, c, shown, rows); err != nil {
			return err
		}
		for _, col := range c.cols { // a copy can outlive the row behind it: its text is sent then, and the column has to be known
			if !slices.ContainsFunc(req.whole.Columns, func(h db.ResultColumn) bool { return h.Name == col.Name }) {
				req.whole.Columns = append(req.whole.Columns, db.ResultColumn{Name: col.Name, Type: col.Type})
				for i := range req.whole.Rows {
					req.whole.Rows[i] = append(req.whole.Rows[i], nil)
				}
			}
		}
		return nil
	}
	ctx, cancel := ss.ctx(r)
	defer cancel()
	q := c.page
	q.Columns = db.WholeColumns(c.cols)
	if req.whole, err = db.ReadPage(ctx, ss.o.Sess, q); err != nil {
		return bad("the hidden columns could not be read: %v", err)
	}
	req.wholeAt = db.WholeRows(shown, rows, req.whole)
	return nil
}

// readWhole is db.ReadWhole on the connection that the edits of the result are sent on.
func (ss *session) readWhole(r *http.Request, c *cached, shown []string, rows [][]any) (*db.Result, []int, error) {
	sess, release, err := ss.saveOn(c.tab, c.ref)
	if err != nil {
		return nil, nil, err
	}
	defer release()
	ctx, cancel := ss.ctx(r)
	defer cancel()
	full, at, err := db.ReadWhole(ctx, sess, c.ref, c.cols, shown, rows)
	if err != nil {
		return nil, nil, bad("the columns that are not in the result could not be read: %v", err)
	}
	return full, at, nil
}

// wholeResult answers the asked rows of an editable query result with every column of the table, in the order they were asked
// for: what a copy of them needs.
func (s *Server) wholeResult(ss *session, r *http.Request) (any, error) {
	var req struct{ Rows []int }
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	c, err := ss.result(r.PathValue("rid"))
	if err != nil {
		return nil, err
	}
	if c.stmt == "" {
		return nil, bad("this is a page of a table, not the result of a query")
	}
	shown := make([]string, len(c.res.Columns))
	for i, col := range c.res.Columns {
		shown[i] = col.Name
	}
	rows := make([][]any, len(req.Rows))
	for i, n := range req.Rows {
		if n < 0 || n >= len(c.res.Rows) {
			return nil, bad("row %d out of range", n)
		}
		rows[i] = c.res.Rows[n]
	}
	full, at, err := ss.readWhole(r, c, shown, rows)
	if err != nil {
		return nil, err
	}
	out := db.Result{Columns: full.Columns, HasRows: true}
	for i, j := range at {
		if j < 0 {
			return nil, bad("row %d is not the same on the server any more: run the query again", req.Rows[i]+1)
		}
		out.Rows = append(out.Rows, full.Rows[j])
		if j < len(full.Docs) {
			out.Docs = append(out.Docs, full.Docs[j])
		}
	}
	return toJSON(&out, ss.o.Sess.Caps().Dialect, c.cols), nil
}

// shownText is the text that is not UTF-8 which one of vals, the loaded cells of a column, shows as s (sentText). A page that knows of
// these texts sends their bytes (rawText); an older one sends what it shows, for a copied row too. It is refused where that can mean two values.
func shownText(vals func() []any, s string) (text string, ok bool, err error) {
	digits, marked := strings.CutPrefix(s, `\x`)
	b, notHex := hex.DecodeString(digits)
	if bytesOf := marked && notHex == nil && !utf8.Valid(b); !bytesOf && !strings.ContainsRune(s, utf8.RuneError) {
		return "", false, nil
	}
	same := false
	for _, v := range vals() {
		t, isText := v.(string)
		switch {
		case !isText:
		case replacedBytes(t, s):
			return "", false, errReplaced
		case t == s:
			same = true
		case marked && t == string(b):
			ok = true
		}
	}
	if ok && same {
		return "", false, errors.New("the page has both a text that is not UTF-8 and a text that reads like its bytes; change one of them first")
	}
	return string(b), ok, nil
}

var errReplaced = errors.New("the stored text is not UTF-8, and this is that text with \uFFFD in the place of its bytes, so it was not taken; reload the table")

// replacedBytes: s is old as JSON makes it, with U+FFFD in the place of each byte that is not UTF-8. A page that was loaded from an
// earlier version can still hold such a text.
func replacedBytes(old any, s string) bool {
	t, ok := old.(string)
	return ok && !utf8.ValidString(t) && s == string([]rune(t))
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
			if w, seen := want[kv[j].Col]; want != nil && (seen || !shared) && w != sentText(kv[j].Val) {
				return nil, bad("row %d no longer matches what was edited (%s changed); reload the table", row, kv[j].Col)
			}
		}
		return kv, nil
	}
	was := func(row int) []db.KeyVal {
		kv := make([]db.KeyVal, len(c.res.Columns))
		for i, col := range c.res.Columns {
			kv[i] = db.KeyVal{Col: col.Name, Val: c.res.Rows[row][i]}
		}
		return kv
	}
	if req.DeleteKeys != nil && len(req.DeleteKeys) != len(req.Deletes) {
		return nil, bad("deleteKeys must match deletes")
	}
	types := map[string]string{}
	for _, col := range c.cols {
		types[col.Name] = col.Type
	}
	cols := c.res.Columns
	loaded := func(i int) []any { // the values of cols[i] on the page
		rows := c.res.Rows
		if i >= len(c.res.Columns) {
			i, rows = slices.IndexFunc(req.whole.Columns, func(h db.ResultColumn) bool { return h.Name == cols[i].Name }), req.whole.Rows
		}
		out := make([]any, len(rows))
		for r, row := range rows {
			out[r] = row[i]
		}
		return out
	}
	set := func(m map[string]Val, orig []any, copied bool) ([]db.KeyVal, error) { // orig: the row as loaded, for a new one the row it is a copy of, or nil
		for n := range m {
			if _, ok := idx[n]; !ok {
				return nil, bad("unknown column %q", n)
			}
		}
		var out []db.KeyVal
		for i, col := range cols { // result order keeps the SQL deterministic
			if idx[col.Name] != i { // SELECT name, *: a change comes by name and is for both, the statement names the column once
				continue
			}
			if v, ok := m[col.Name]; ok {
				var old any
				if orig != nil {
					old = orig[i]
				}
				switch x := v.V.(type) {
				case rawText:
					out = append(out, db.KeyVal{Col: col.Name, Val: string(x)})
					continue
				case []byte:
					out = append(out, db.KeyVal{Col: col.Name, Val: x})
					continue
				}
				s, isText := v.V.(string)
				if copied && isText && !db.IsNull(old) && (s == sentText(old) || replacedBytes(old, s)) { // as it was copied: the text does not say what is stored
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
				if isText {
					t, ok, err := shownText(func() []any { return loaded(i) }, s)
					if err != nil {
						return nil, bad("column %q: %v", col.Name, err)
					}
					if ok {
						out = append(out, db.KeyVal{Col: col.Name, Val: t})
						continue
					}
				}
				val, err := db.EditedValue(v.V, old, cmp.Or(col.Type, types[col.Name]), req.dialect)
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
		out = append(out, db.Change{Kind: db.Delete, ObjRef: c.ref, Key: k, Was: was(row)})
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
		out = append(out, db.Change{Kind: db.Update, ObjRef: c.ref, Key: k, Set: s, Was: was(*u.Row)})
	}
	if req.Like != nil && len(req.Like) != len(req.Inserts) {
		return nil, bad("like must match inserts")
	}
	if req.From != nil && len(req.From) != len(req.Inserts) {
		return nil, bad("from must match inserts")
	}
	var hidden []int // columns of req.whole that the result does not have
	whole := req.wholeAt
	if req.whole != nil {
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
			if req.whole != nil {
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
	return db.WithColumns(out, c.cols), nil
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
