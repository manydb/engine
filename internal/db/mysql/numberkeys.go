package mysql

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"manydb/internal/db"
)

// numbersFirst is old with nothing but the AUTO_INCREMENT of new, when that has to come or go in an ALTER of its own; nil when it does
// not. A column of a foreign key, on either side, is why: MySQL takes the change only while it does not check the keys (db.KeysOff), and
// nothing else belongs into that ALTER; both servers refuse it together with a new name of such a column (error 1846).
func (s *session) numbersFirst(old, new *db.TableDef) (*db.TableDef, error) {
	if old == nil || new == nil {
		return nil, nil
	}
	mid := *old
	mid.Columns, mid.Exact = slices.Clone(old.Columns), new.Exact
	var changed []int
	gets := -1
	for i, o := range old.Columns {
		mid.Columns[i].OrigName = o.Name
		at := slices.IndexFunc(new.Columns, func(c db.Column) bool { return c.OrigName == o.Name })
		if at < 0 { // on its way out, but a table has one such column
			if o.AutoIncrement() {
				mid.Columns[i].Extra, changed = strings.TrimSpace(o.Extra[len("auto_increment"):]), append(changed, i)
			}
			continue
		}
		c := new.Columns[at]
		if part := "column " + c.Name; numbers(o) == numbers(c) || old.Keep[part] || new.Keep[part] {
			continue
		}
		if generated(o) != "" || generated(c) != "" {
			return nil, nil
		}
		if changed = append(changed, i); numbers(c) {
			gets = i
		}
		c.Name, c.OrigName, c.Type, c.PK, c.Props = o.Name, o.Name, o.Type, o.PK, o.Props
		mid.Columns[i] = c
	}
	if len(changed) == 0 {
		return nil, nil
	}
	keyed := s.keyed(old)
	in := func(i int) bool { return keyed[strings.ToLower(old.Columns[i].Name)] }
	if !slices.ContainsFunc(changed, in) {
		return nil, nil
	}
	renamed := false
	for i, o := range old.Columns {
		at := slices.IndexFunc(new.Columns, func(c db.Column) bool { return c.OrigName == o.Name })
		if at < 0 {
			continue
		}
		if in(i) && slices.Contains(changed, i) && new.Columns[at].Type != o.Type {
			return nil, nil // the key refuses another type, and with it the whole ALTER
		}
		renamed = renamed || in(i) && new.Columns[at].Name != o.Name
	}
	if s.maria && !renamed {
		return nil, nil
	}
	if gets >= 0 && !leads(old, old.Columns[gets].Name) {
		name := old.Columns[gets].Name
		at := slices.IndexFunc(new.Columns, func(c db.Column) bool { return c.OrigName == name })
		return nil, db.LeftOut{{Part: "column " + new.Columns[at].Name, Why: fmt.Sprintf("column %q does not become AUTO_INCREMENT: a foreign key makes this a change of its own, and no index begins with the column yet; add one first", new.Columns[at].Name)}}
	}
	return &mid, nil
}

// leads says whether an index of t begins with the column, which AUTO_INCREMENT needs.
func leads(t *db.TableDef, col string) bool {
	if pk := primaryKey(t); len(pk) > 0 && pk[0] == col {
		return true
	}
	return slices.ContainsFunc(t.Indexes, func(ix db.Index) bool {
		return len(ix.Columns) > 0 && (ix.Columns[0] == col || keyName(ix.Columns[0]) == col)
	})
}

// keyed are the columns of t, in lower case, that a foreign key uses during the change of t: its own ones, those that point to it on the
// server and those that a schema diff knows of. When the server does not say, it refuses the change as a whole.
func (s *session) keyed(t *db.TableDef) map[string]bool {
	out := map[string]bool{}
	for _, fk := range t.ForeignKeys {
		for _, c := range fk.Columns {
			out[strings.ToLower(c)] = true
		}
		if fk.RefTable == t.Name && (fk.RefSchema == "" || fk.RefSchema == t.Schema) {
			for _, c := range fk.RefColumns {
				out[strings.ToLower(c)] = true
			}
		}
	}
	for _, c := range t.KeyedBy {
		out[strings.ToLower(c)] = true
	}
	if s.db() == nil {
		return out
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	schema := s.schemaOf(db.ObjRef{Schema: t.Schema})
	rows, err := s.db().QueryContext(ctx, `SELECT TABLE_SCHEMA, TABLE_NAME, CONSTRAINT_NAME, REFERENCED_COLUMN_NAME FROM information_schema.key_column_usage
		WHERE REFERENCED_TABLE_SCHEMA = ? AND REFERENCED_TABLE_NAME = ? AND NOT (TABLE_SCHEMA = REFERENCED_TABLE_SCHEMA AND TABLE_NAME = REFERENCED_TABLE_NAME)`, schema, t.Name)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var in, table, name, col string
		if rows.Scan(&in, &table, &name, &col) != nil {
			return out
		}
		if !slices.ContainsFunc(t.KeysGone, func(k db.ObjRef) bool { return s.schemaOf(k) == in && k.Name == table && k.Args == name }) {
			out[strings.ToLower(col)] = true
		}
	}
	return out
}

// planNumbers plans old to mid, see numbersFirst, and then the rest. The first is taken back when the server refuses the second.
func (s *session) planNumbers(old, mid, new *db.TableDef) ([]db.Statement, error) {
	from := *old // as the new side, for the way back
	from.Columns = slices.Clone(old.Columns)
	for i := range from.Columns {
		from.Columns[i].OrigName = from.Columns[i].Name
	}
	there := *mid
	there.Offline, there.KeysGone, there.KeyedBy = true, old.KeysGone, old.KeyedBy
	first, err := s.planApart(old, mid)
	if err != nil {
		return nil, err
	}
	rest, err := s.planChange(&there, new)
	if err != nil || len(rest) == 0 {
		return first, err
	}
	back, err := s.planApart(&there, &from)
	if err != nil {
		return nil, err
	}
	texts := make([]string, len(back))
	for i, st := range back {
		texts[i] = st.Text
	}
	for i := range first {
		if strings.Contains(first[i].Text, "ALTER TABLE ") {
			first[i].Undo = strings.Join(texts, ";\n")
		}
	}
	return append(first, rest...), nil
}

// planApart plans a change of nothing but AUTO_INCREMENT, for MySQL with the lines that keep the foreign keys out of it.
func (s *session) planApart(old, new *db.TableDef) ([]db.Statement, error) {
	out, err := s.planChange(old, new)
	if err != nil || s.maria {
		return out, err
	}
	return slices.Concat(stmts(db.KeysOff), out, stmts(db.KeysOn)), nil
}
