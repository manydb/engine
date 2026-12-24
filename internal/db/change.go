package db

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
)

// PlanSQL turns pending GUI edits into parameterized statements for the SQL dialects.
// Text uses placeholders; Display inlines literals for Preview, history and the console.
func PlanSQL(d Dialect, changes []Change) ([]Statement, error) {
	var out []Statement
	for i, c := range WithSeen(changes) {
		st, err := planOne(d, c)
		if err != nil {
			return nil, err
		}
		st.Change = i + 1
		out = append(out, st)
	}
	return out, nil
}

// builder accumulates a statement's parameterized and display forms together.
type builder struct {
	d    Dialect
	text strings.Builder
	disp strings.Builder
	args []any
}

func (b *builder) raw(s string) { b.text.WriteString(s); b.disp.WriteString(s) }

// val writes a value: keywords/expressions inline, NULL inline, everything else as a parameter.
func (b *builder) val(v any) {
	switch x := v.(type) {
	case nil:
		b.raw("NULL")
	case special:
		switch x {
		case Null:
			b.raw("NULL")
		case Default:
			b.raw("DEFAULT")
		default:
			b.arg("")
		}
	case Match:
		b.match(x)
	case Expr:
		if now := b.d.NowExpr; now != "" && !strings.EqualFold(now, "NOW()") && strings.EqualFold(string(x), "NOW()") { // Set value > NOW() on an engine that spells it differently
			x = Expr(now)
		}
		b.raw(string(x))
	default:
		b.arg(v)
	}
}

func (b *builder) arg(v any) {
	sent := v
	if x, ok := v.(BoundAs); ok {
		v, sent = x.Val, x.Arg
	}
	b.args = append(b.args, sent)
	b.text.WriteString(b.d.Param(len(b.args)))
	b.disp.WriteString(b.d.UnicodeLiteral(v))
}

// castsTo is what goes around a value to cast it to types, one after the other.
func castsTo(types []string) (pre, post string) {
	for _, t := range types {
		pre, post = "CAST("+pre, post+" AS "+t+")"
	}
	return pre, post
}

// bound is the value of kv with the casts that its column needs.
func bound(kv KeyVal, casts map[string][]string) any {
	types := casts[kv.Col]
	if len(types) == 0 || IsNull(kv.Val) || kv.Val == Default {
		return kv.Val
	}
	v := kv.Val
	switch v.(type) {
	case Expr, Match:
		return v
	case special:
		v = ""
	}
	pre, post := castsTo(types)
	return Match{Pre: pre, Val: v, Post: post}
}

func (b *builder) match(m Match) {
	b.raw(m.Pre)
	if m.Val != nil {
		b.arg(m.Val)
	}
	b.raw(m.Post)
}

func (b *builder) where(key []KeyVal) {
	b.raw(" WHERE ")
	b.all(key)
}

// all joins the conditions of kvs with AND.
func (b *builder) all(key []KeyVal) {
	for i, k := range key {
		if i > 0 {
			b.raw(" AND ")
		}
		if m, ok := k.Val.(Match); ok {
			b.match(m)
			continue
		}
		if b.d.nested[k.Col] != "" && len(b.d.bindKey[k.Col]) > 0 && !IsNull(k.Val) { // a composite type, compared by its text as in a filter
			b.raw(b.d.CastText(b.d.Quote(k.Col)) + " = ")
			b.val(k.Val)
			continue
		}
		b.raw(b.d.Quote(k.Col))
		if IsNull(k.Val) {
			b.raw(" IS NULL")
			continue
		}
		b.raw(" = ")
		if e, ok := k.Val.(Expr); ok { // a literal the driver wrote itself
			b.raw(string(e))
			continue
		}
		b.val(bound(k, b.d.bindKey))
	}
}

// whereSeen is the condition of an update or a delete: its key, and on a line of its own the values it was made on.
func (b *builder) whereSeen(c Change) {
	key, seen := b.d.split(c)
	b.where(key)
	if len(seen) > 0 {
		b.raw("\n  AND ")
		b.all(seen)
	}
}

// WithColumns puts the names of the columns of the table that changes are for into them (Change.Cols).
func WithColumns(changes []Change, cols []Column) []Change {
	if len(cols) == 0 {
		return changes
	}
	names := make([]string, len(cols))
	for i, c := range cols {
		names[i] = c.Name
	}
	for i := range changes {
		changes[i].Cols = names
	}
	return changes
}

// RowCheck counts the rows that the key of a planned update or delete matches (manydb_n), and with Seen how many of them still have the
// loaded value of each of those columns (manydb_n1, manydb_n2, ...). Not just n: ClickHouse takes the name in the WHERE for the
// count, also when the table has a column called that.
type RowCheck struct {
	Ref    ObjRef
	Text   string
	Args   []any
	Delete bool
	Key    []KeyVal // as it was loaded
	Seen   []string
	goneOK bool // an earlier statement may have taken the row away
	change int
}

// CheckOf is the check of the row that a planned update or delete is keyed on.
func CheckOf(d Dialect, c Change) *RowCheck {
	k := &builder{d: d}
	key, seen := d.split(c)
	ck := &RowCheck{Ref: c.ObjRef, Key: key, Delete: c.Kind == Delete}
	k.raw("SELECT COUNT(*) AS manydb_n")
	for i, kv := range seen {
		k.raw(", COUNT(CASE WHEN ")
		k.all(seen[i : i+1])
		k.raw(fmt.Sprintf(" THEN 1 END) AS manydb_n%d", i+1))
		ck.Seen = append(ck.Seen, kv.Col)
	}
	k.raw(" FROM " + d.QualifiedName(c.ObjRef))
	k.where(key)
	ck.Text, ck.Args = k.text.String(), k.args
	return ck
}

// ErrRowGone answers a save whose row is not there any more.
var ErrRowGone = errors.New("no row matches the key: it was changed or deleted by someone else; reload the table")

// CheckAfter is the check to run after stmts[i] changed affected rows, nil when there is nothing to look into. No row
// changed is not an error by itself: MySQL does not count a save of the same value, a trigger may skip the row, and an
// earlier statement of the batch may have done the work (a cascade, two rows with the same values and no key).
func CheckAfter(stmts []Statement, i int, affected int64) *RowCheck {
	ck := stmts[i].Check
	if ck == nil || affected != 0 {
		return nil
	}
	look := *ck
	look.change = stmts[i].Change
	for _, st := range stmts[:i] {
		if p := st.Check; p != nil && (p.Delete && ck.Delete || p.Text == ck.Text && reflect.DeepEqual(p.Args, ck.Args)) {
			if len(ck.Seen) == 0 {
				return nil
			}
			look.goneOK = true
		}
	}
	return &look
}

// BoundAs is a value that a driver sends in a form of its own, Arg. A preview shows Val.
type BoundAs struct{ Val, Arg any }

// Match is a key value whose whole condition a driver writes itself, for a type that col = value does not find, or a new
// value that it converts with a function. Val, when set, is bound between Pre and Post.
type Match struct {
	Pre  string
	Val  any
	Post string
}

func planOne(d Dialect, c Change) (st Statement, err error) {
	b := &builder{d: d}
	tbl := d.QualifiedName(c.ObjRef)
	var row *InsertRow
	switch c.Kind {
	case Insert:
		var cols []KeyVal
		for _, kv := range c.Set {
			if kv.Val == Default && (d.Mutate || d.NoDefaultKeyword) {
				continue // ClickHouse and SQLite have no DEFAULT keyword in VALUES: omit the column
			}
			kv.Val = bound(kv, d.bind)
			cols = append(cols, kv)
		}
		switch {
		case len(cols) == 0 && d.Mutate:
			return Statement{}, errors.New("ClickHouse cannot insert a row without values: fill at least one column")
		case len(cols) == 0 && d.Name == "mysql":
			b.raw("INSERT INTO " + tbl + " () VALUES ()")
		case len(cols) == 0 && d.NoDefaultValues:
			return Statement{}, fmt.Errorf("%s cannot insert a row without values: fill at least one column", d.Name)
		case len(cols) == 0:
			b.raw("INSERT INTO " + tbl + " DEFAULT VALUES")
		default:
			names := make([]string, len(cols))
			for i, kv := range cols {
				names[i] = d.Quote(kv.Col)
			}
			override := ""
			if c.KeepIdentity {
				switch d.Name {
				case "postgres":
					override = " OVERRIDING SYSTEM VALUE"
				case "mssql": // one statement text, so all of it runs on one connection
					b.raw("SET IDENTITY_INSERT " + tbl + " ON; ")
					defer func() {
						st.Text += "; SET IDENTITY_INSERT " + tbl + " OFF"
						st.Display += "; SET IDENTITY_INSERT " + tbl + " OFF"
					}()
				}
			}
			b.raw("INSERT INTO " + tbl + " (" + strings.Join(names, ", ") + ")" + override + " VALUES ")
			row = &InsertRow{Ref: c.ObjRef, Vals: cols, start: b.text.Len()}
			b.row(cols)
			row.end = b.text.Len()
		}
	case Update:
		if len(c.Set) == 0 {
			return Statement{}, errors.New("update without changed columns")
		}
		if len(c.Key) == 0 {
			return Statement{}, fmt.Errorf("cannot update %s: no primary key and no original values to identify the row", c.Name)
		}
		if d.Mutate {
			b.raw("ALTER TABLE " + tbl + " UPDATE ")
		} else {
			b.raw("UPDATE " + tbl + " SET ")
		}
		for i, kv := range c.Set {
			if kv.Val == Default && d.NoDefaultKeyword {
				return Statement{}, fmt.Errorf("%s cannot set a column back to its default with a keyword: type the value", d.Name)
			}
			if i > 0 {
				b.raw(", ")
			}
			b.raw(d.Quote(kv.Col) + " = ")
			b.val(bound(kv, d.bind))
		}
		b.whereSeen(c)
	case Delete:
		if len(c.Key) == 0 {
			return Statement{}, fmt.Errorf("cannot delete from %s: no primary key and no original values to identify the row", c.Name)
		}
		if d.Mutate {
			b.raw("ALTER TABLE " + tbl + " DELETE")
		} else {
			b.raw("DELETE FROM " + tbl)
		}
		b.whereSeen(c)
	default:
		return Statement{}, fmt.Errorf("unknown change kind %d", c.Kind)
	}
	st = Statement{Text: b.text.String(), Args: b.args, Display: b.disp.String(), Row: row}
	if c.Kind != Insert {
		st.Display += UnseenNote(c.Unseen, "--")
	}
	if c.Kind != Insert && !d.Mutate {
		st.Check = CheckOf(d, c)
	}
	return st, nil
}
