package commitlog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"manydb/internal/db"
	"manydb/internal/store"
)

// Undo builds the changes that reverse a logged commit, last row first, and warns about every row that is not as the
// commit left it. It is all or nothing: a commit with a row that cannot be reversed is refused, so half an undo is
// never offered. A row that already is as it was before is left out with a warning, and so is one that someone else deleted or
// added again since: the first warning counts those, and Done names them in the outcome. The caller plans the changes, shows
// them, and sends them through its safe-mode gate.
func Undo(ctx context.Context, sess db.Session, e store.HistoryEntry) ([]db.Change, []string, error) {
	r, err := parse(e)
	if err != nil {
		return nil, nil, err
	}
	if cur := sess.CurrentDatabase(); e.Database != cur {
		return nil, nil, fmt.Errorf("this commit was made in database %q: switch to it first", e.Database)
	}
	if !readable(sess.Caps()) {
		return nil, nil, errors.New("a commit cannot be undone on this engine")
	}
	u := &undo{sess: sess, cols: map[db.ObjRef][]db.Column{}, freed: map[string]bool{}}
	for _, row := range r.Rows {
		row.ref = db.ObjRef{Schema: row.Schema, Name: row.Table, Kind: db.KindTable}
		if _, ok := u.cols[row.ref]; !ok {
			if u.cols[row.ref], err = sess.Columns(ctx, row.ref); err != nil {
				return nil, nil, fmt.Errorf("reading the columns of %s: %w", row.Table, err)
			}
		}
		if err := u.check(row); err != nil {
			return nil, nil, fmt.Errorf("this commit cannot be undone: %s: %w", u.name(row), err)
		}
	}
	if err := u.readNow(ctx, r.Rows); err != nil {
		return nil, nil, fmt.Errorf("reading the rows as they are now: %w", err)
	}
	var out []db.Change
	for _, row := range slices.Backward(r.Rows) {
		if c, ok := u.reverse(row); ok {
			out = append(out, c)
		}
	}
	if len(out) == 0 {
		return nil, nil, fmt.Errorf("nothing to undo: %s", strings.Join(u.warnings, "; "))
	}
	if u.left > 0 {
		u.warnings = slices.Insert(u.warnings, 0, fmt.Sprintf("%s%d of %d changed rows cannot be put back and stay as they are now.", partly, u.left, len(r.Rows)))
	}
	if slices.ContainsFunc(out, func(c db.Change) bool { return c.Kind == db.Insert }) {
		u.warn("Only the rows deleted by this commit come back, not other rows a foreign key or a trigger deleted or changed with them.")
	}
	return out, u.warnings, nil
}

// partly starts the warning about an undo that leaves rows of the commit out.
const partly = "Only a part of this commit can be undone: "

// Done is the message of an undo that was sent: did is what it changed, warnings are those of Undo.
func Done(did string, warnings []string) string {
	if len(warnings) > 0 && strings.HasPrefix(warnings[0], partly) {
		return "commit undone in part: " + did + "; " + strings.TrimSuffix(strings.TrimPrefix(warnings[0], partly), ".")
	}
	return "commit undone: " + did
}

func parse(e store.HistoryEntry) (*Record, error) {
	switch {
	case e.Unknown:
		return nil, errors.New("the server did not confirm this commit, so it may not have been saved: look at the rows and change them back by hand")
	case e.Source != "gui":
		return nil, errors.New("only changes committed from a grid can be undone")
	case e.Original == "":
		return nil, errors.New("the rows of this change were not logged: only commits of grid edits made with [general] log_original_values = true can be undone")
	case !strings.HasPrefix(e.Original, "{"):
		return nil, errors.New("this commit was logged by an older version, which kept only the keys of the changed rows")
	}
	r := &Record{}
	if err := json.Unmarshal([]byte(e.Original), r); err != nil {
		return nil, fmt.Errorf("the logged rows cannot be read: %w", err)
	}
	if r.Version != version {
		return nil, fmt.Errorf("the rows were logged in format %d, which this version does not know", r.Version)
	}
	if r.More > 0 {
		return nil, fmt.Errorf("this commit is too large to undo: %d of its rows were left out of the log", r.More)
	}
	if len(r.Rows) == 0 || slices.Contains(r.Rows, nil) {
		return nil, errors.New("the logged commit has no rows")
	}
	return r, nil
}

type undo struct {
	sess     db.Session
	cols     map[db.ObjRef][]db.Column
	now      map[*Row]map[string]any // the row as it is now; nil when it is gone
	freed    map[string]bool         // table and key the undo itself empties, by the reverse of an insert or of a changed key
	warnings []string
	left     int // rows that are not as before the commit and cannot be put back
}

func (u *undo) warn(f string, a ...any) { u.warnings = append(u.warnings, fmt.Sprintf(f, a...)) }

// check says why a row cannot be reversed.
func (u *undo) check(row *Row) error {
	if row.Note != "" {
		return errors.New(row.Note)
	}
	pk := uniqueKey(u.cols[row.ref])
	if len(pk) == 0 {
		return errors.New(noteNoKey)
	}
	has := func(m map[string]value, names []string) error {
		for _, n := range names {
			if _, ok := m[n]; ok {
				continue
			}
			if slices.Contains(row.Masked, n) {
				return fmt.Errorf("column %s is masked on this connection, so its old value was not logged", n)
			}
			return fmt.Errorf("column %s was not logged", n)
		}
		return nil
	}
	switch row.Op {
	case opInsert:
		return has(row.After, pk)
	case opUpdate:
		if err := has(row.After, pk); err != nil {
			return err
		}
		for _, n := range row.Set {
			if !slices.Contains(u.names(row), n) {
				return fmt.Errorf("column %s no longer exists", n)
			}
		}
		return has(row.Before, row.Set)
	case opDelete:
		if len(row.Masked) > 0 {
			return has(row.Before, row.Masked)
		}
		for _, c := range u.cols[row.ref] {
			if _, ok := row.Before[c.Name]; ok && c.AlwaysIdentity() && u.sess.Caps().Dialect == "oracle" {
				return fmt.Errorf("Oracle does not take a value for %s, which it always generates", c.Name)
			}
		}
		return has(row.Before, pk)
	}
	return fmt.Errorf("unknown change %q", row.Op)
}

// key is where the row is after the commit, or was before it for a deleted row.
func (u *undo) key(row *Row) []db.KeyVal {
	from := row.After
	if row.Op == opDelete {
		from = row.Before
	}
	return pick(from, uniqueKey(u.cols[row.ref]))
}

func pick(m map[string]value, names []string) []db.KeyVal {
	out := make([]db.KeyVal, len(names))
	for i, n := range names {
		out[i] = db.KeyVal{Col: n, Val: m[n].v}
	}
	return out
}

func (u *undo) readNow(ctx context.Context, rows []*Row) error {
	u.now = map[*Row]map[string]any{}
	byTable := map[db.ObjRef][]*Row{}
	for _, row := range rows {
		byTable[row.ref] = append(byTable[row.ref], row)
		if row.Op != opDelete {
			u.freed[row.Table+"\x00"+row.Schema+"\x00"+ident(u.key(row))] = true
		}
	}
	for ref, rows := range byTable {
		keys := make([][]db.KeyVal, len(rows))
		for i, row := range rows {
			keys[i] = u.key(row)
		}
		got, err := fetch(ctx, u.sess, ref, u.cols[ref], keys)
		if err != nil {
			return err
		}
		for i, row := range rows {
			u.now[row] = got[i]
		}
	}
	return nil
}

func (u *undo) reverse(row *Row) (db.Change, bool) {
	key, now := u.key(row), u.now[row]
	c := db.Change{ObjRef: row.ref}
	changed := func(names []string) (out []string) {
		for _, n := range names {
			if v, ok := row.After[n]; ok && !same(v.v, now[n]) {
				out = append(out, n)
			}
		}
		return out
	}
	switch row.Op {
	case opInsert:
		if now == nil {
			u.warn("%s, inserted by this commit, is already gone.", u.name(row))
			return c, false
		}
		if l := changed(u.names(row)); len(l) > 0 {
			u.warn("%s has changed since the commit (%s). Undo deletes it anyway.", u.name(row), strings.Join(l, ", "))
		}
		c.Kind, c.Key = db.Delete, key
	case opUpdate:
		if now == nil {
			u.left++
			u.warn("%s no longer exists, so its old values cannot be put back.", u.name(row))
			return c, false
		}
		if !slices.ContainsFunc(row.Set, func(n string) bool { return !same(row.Before[n].v, now[n]) }) {
			u.warn("%s already has its old values.", u.name(row))
			return c, false
		}
		if l := changed(row.Set); len(l) > 0 {
			u.warn("%s has changed since the commit (%s). Undo overwrites the newer values.", u.name(row), strings.Join(l, ", "))
		}
		c.Kind, c.Key, c.Set = db.Update, key, pick(row.Before, row.Set)
	case opDelete:
		if now != nil && !u.freed[row.Table+"\x00"+row.Schema+"\x00"+ident(key)] {
			if slices.ContainsFunc(u.names(row), func(n string) bool { v, ok := row.Before[n]; return ok && !same(v.v, now[n]) }) {
				u.left++
			}
			u.warn("%s exists again. It is left as it is.", u.name(row))
			return c, false
		}
		c.Kind = db.Insert
		for _, col := range u.cols[row.ref] {
			v, ok := row.Before[col.Name]
			switch {
			case !ok: // added to the table since: it gets its default
			case col.Generated(): // computed from the others
			case u.sess.Caps().Dialect == "mssql" && (strings.EqualFold(col.Type, "timestamp") || strings.EqualFold(col.Type, "rowversion")):
			default:
				c.KeepIdentity = c.KeepIdentity || col.AlwaysIdentity() || col.AutoIncrement()
				c.Set = append(c.Set, db.KeyVal{Col: col.Name, Val: v.v})
			}
		}
		for n := range row.Before {
			if !slices.ContainsFunc(u.cols[row.ref], func(c db.Column) bool { return c.Name == n }) {
				u.warn("Column %s of %s no longer exists: its old value is not restored.", n, row.Table)
			}
		}
	}
	return c, true
}

func (u *undo) names(row *Row) (out []string) {
	for _, c := range u.cols[row.ref] {
		out = append(out, c.Name)
	}
	return out
}

// name is how messages call the row: its table and key, as the commit left it.
func (u *undo) name(row *Row) string {
	var parts []string
	for _, n := range uniqueKey(u.cols[row.ref]) {
		for _, m := range []map[string]value{row.After, row.Before, row.Key} {
			if v, ok := m[n]; ok {
				parts = append(parts, n+"="+db.FormatValue(v.v))
				break
			}
		}
	}
	return strings.TrimSpace(row.Table + " row " + strings.Join(parts, ", "))
}
