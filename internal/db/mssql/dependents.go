// dependents.go: ALTER COLUMN is refused while a default, an index, a key, a CHECK or a statistic uses the column. They
// are dropped before it and put back after it, in the one transaction the plan runs in.

package mssql

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

type depKind int

const (
	depForeignKey depKind = iota // dropped first: it needs the key it refers to
	depCheck
	depDefault
	depStatistic
	depIndex // also a primary key and a UNIQUE constraint
)

// dependent is an object of the server that uses a column.
type dependent struct {
	kind      depKind
	name      string
	cols      []string // the columns of the table it uses, under the names the server has
	filter    []string // those among them that only the condition of an index names
	key       string   // the index of this table that a foreign key refers to
	clustered bool
	noted     bool // it has an extended property, such as a description
	stuck     string
	drop      string
	add       func(name func(string) string) []string // name answers a column's new name
}

// blocks says whether d stands in the way of the change from old to new.
func (d dependent) blocks(old, new db.Column) bool {
	base := func(t string) string {
		b, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(t)), "(")
		return strings.TrimSpace(b)
	}
	was, _ := columnProps(old)
	is, _ := columnProps(new)
	sameType := strings.EqualFold(strings.TrimSpace(old.Type), strings.TrimSpace(new.Type)) && was == is
	switch d.kind {
	case depDefault, depCheck: // another length or precision is fine
		return base(old.Type) != base(new.Type)
	case depForeignKey:
		return !sameType || slices.Contains(d.cols, "") // "" marks a key that refers to this column
	}
	if slices.Contains(d.filter, old.Name) || was != is || old.Nullable != new.Nullable || base(old.Type) != base(new.Type) {
		return true
	}
	a, errA := strconv.Atoi(size(old.Type))
	b, errB := strconv.Atoi(size(new.Type))
	return !sameType && !(slices.Contains([]string{"varchar", "nvarchar", "varbinary"}, base(old.Type)) && errA == nil && errB == nil && b >= a) // longer text is the one change an index allows
}

func size(typ string) string {
	_, s, _ := strings.Cut(typ, "(")
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(s), ")"))
}

// modifyColumns writes the changes of existing columns. gone names the constraints and indexes that the plan has dropped
// already or will make again itself.
func modifyColumns(s *sqlbase.Session, tbl string, ref db.ObjRef, changes []sqlbase.ColumnChange, name func(string) string, gone map[string]bool) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	deps, err := dependents(ctx, s, tbl, ref)
	if err != nil {
		return nil, fmt.Errorf("what uses the columns of %s: %w", ref.Name, err)
	}
	return planModify(tbl, deps, changes, name, gone)
}

func planModify(tbl string, deps []dependent, changes []sqlbase.ColumnChange, name func(string) string, gone map[string]bool) ([]string, error) {
	var alters, defaults []string
	out := make([]bool, len(deps)) // which of them go
	for _, ch := range changes {
		od, nd := strings.TrimSpace(ch.Old.Default), strings.TrimSpace(ch.New.Default)
		alter := alterColumn(tbl, ch.Old, ch.New)
		if alter != "" {
			alters = append(alters, alter)
		}
		constraint := ""
		for i, d := range deps {
			if !slices.Contains(d.cols, ch.Old.Name) || gone[d.name] {
				continue
			}
			if d.kind == depDefault && od != nd { // replaced, not put back
				alters, constraint = append([]string{d.drop}, alters...), "CONSTRAINT "+q(d.name)+" "
				continue
			}
			if alter != "" && d.blocks(ch.Old, ch.New) {
				if d.stuck != "" {
					return nil, fmt.Errorf("column %q cannot be changed: %s", ch.New.Name, d.stuck)
				}
				out[i] = true
			}
		}
		if od != nd && nd != "" {
			defaults = append(defaults, "ALTER TABLE "+tbl+" ADD "+constraint+"DEFAULT "+nd+" FOR "+q(ch.New.Name))
		}
	}
	keyGoes := func(d dependent) bool {
		i := slices.IndexFunc(deps, func(x dependent) bool { return x.kind == depIndex && x.name == d.key })
		return d.key != "" && i >= 0 && out[i]
	}
	var going []dependent
	for i, d := range deps {
		if out[i] || !gone[d.name] && keyGoes(d) {
			going = append(going, d)
		}
	}
	// a clustered index goes last and comes back first: every other index is built on it
	slices.SortStableFunc(going, func(a, b dependent) int {
		return int(a.kind-b.kind)*2 + boolInt(a.clustered) - boolInt(b.clustered)
	})
	var stmts []string
	for _, d := range going {
		drop := d.drop
		if d.noted {
			drop += db.Remark("its extended properties, such as a description, are not put back")
		}
		stmts = append(stmts, drop)
	}
	stmts = append(stmts, alters...)
	for _, d := range slices.Backward(going) {
		stmts = append(stmts, d.add(name)...)
	}
	return append(stmts, defaults...), nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// dependents reads what uses the columns of a table.
func dependents(ctx context.Context, s *sqlbase.Session, tbl string, ref db.ObjRef) ([]dependent, error) {
	var out []dependent
	t := oid(ref)
	res, err := s.Q(ctx, `SELECT dc.name, dc.definition, c.name, CASE WHEN EXISTS (SELECT 1 FROM sys.extended_properties p WHERE p.class = 1 AND p.major_id = dc.object_id) THEN 1 ELSE 0 END
		FROM sys.default_constraints dc JOIN sys.columns c ON c.object_id = dc.parent_object_id AND c.column_id = dc.parent_column_id
		WHERE dc.parent_object_id = OBJECT_ID(@p1) ORDER BY dc.name`, t)
	if err != nil {
		return nil, err
	}
	dropConstraint := func(on, name string) string { return "ALTER TABLE " + on + " DROP CONSTRAINT " + q(name) }
	for _, r := range res.Rows {
		n, def, col := sqlbase.Str(r[0]), sqlbase.Str(r[1]), sqlbase.Str(r[2])
		out = append(out, dependent{kind: depDefault, name: n, cols: []string{col}, noted: sqlbase.Int(r[3]) == 1, drop: dropConstraint(tbl, n), add: func(name func(string) string) []string {
			return []string{"ALTER TABLE " + tbl + " ADD CONSTRAINT " + q(n) + " DEFAULT " + def + " FOR " + q(name(col))}
		}})
	}
	// a CHECK, and a computed column, which cannot be put back in its place
	res, err = s.Q(ctx, `SELECT cc.name, cc.definition, c.name, CAST(cc.is_not_trusted AS int), CAST(cc.is_disabled AS int), CAST(cc.is_not_for_replication AS int),
			CASE WHEN EXISTS (SELECT 1 FROM sys.extended_properties p WHERE p.class = 1 AND p.major_id = cc.object_id) THEN 1 ELSE 0 END, 0
		FROM sys.check_constraints cc JOIN sys.sql_expression_dependencies d ON d.referencing_id = cc.object_id AND d.referenced_id = cc.parent_object_id
		JOIN sys.columns c ON c.object_id = d.referenced_id AND c.column_id = d.referenced_minor_id
		WHERE cc.parent_object_id = OBJECT_ID(@p1)
		UNION ALL SELECT k.name, '', c.name, 0, 0, 0, 0, 1
		FROM sys.computed_columns k JOIN sys.sql_expression_dependencies d ON d.referencing_class = 1 AND d.referencing_id = k.object_id AND d.referencing_minor_id = k.column_id AND d.referenced_id = k.object_id
		JOIN sys.columns c ON c.object_id = d.referenced_id AND c.column_id = d.referenced_minor_id
		WHERE k.object_id = OBJECT_ID(@p1) ORDER BY 8, 1`, t)
	if err != nil {
		return nil, err
	}
	for _, r := range res.Rows {
		n, def, col := sqlbase.Str(r[0]), sqlbase.Str(r[1]), sqlbase.Str(r[2])
		if sqlbase.Int(r[7]) == 1 {
			out = append(out, dependent{kind: depIndex, cols: []string{col}, filter: []string{col}, stuck: fmt.Sprintf("the computed column %q uses it, drop that one first", n)})
			continue
		}
		if i := len(out) - 1; i >= 0 && out[i].kind == depCheck && out[i].name == n {
			out[i].cols = append(out[i].cols, col)
			continue
		}
		text := "ALTER TABLE " + tbl + trusted(r[3]) + " ADD CONSTRAINT " + q(n) + " CHECK "
		if sqlbase.Int(r[5]) == 1 {
			text += "NOT FOR REPLICATION "
		}
		add := []string{text + def}
		if sqlbase.Int(r[4]) == 1 {
			add = append(add, "ALTER TABLE "+tbl+" NOCHECK CONSTRAINT "+q(n))
		}
		out = append(out, dependent{kind: depCheck, name: n, cols: []string{col}, noted: sqlbase.Int(r[6]) == 1, drop: dropConstraint(tbl, n), add: func(func(string) string) []string { return add }})
	}
	fks, err := foreignKeyDeps(ctx, s, t)
	if err != nil {
		return nil, err
	}
	stats, err := statisticDeps(ctx, s, tbl, t)
	if err != nil {
		return nil, err
	}
	ixs, err := indexDeps(ctx, s, tbl, t)
	return slices.Concat(out, fks, stats, ixs), err
}

func trusted(notTrusted any) string {
	if sqlbase.Int(notTrusted) == 1 {
		return " WITH NOCHECK"
	}
	return " WITH CHECK"
}

// foreignKeyDeps are the foreign keys of the table and those of any table that refer to it.
func foreignKeyDeps(ctx context.Context, s *sqlbase.Session, t string) ([]dependent, error) {
	res, err := s.Q(ctx, `SELECT fk.name, SCHEMA_NAME(pt.schema_id), pt.name, pc.name, SCHEMA_NAME(rt.schema_id), rt.name, rc.name, fk.update_referential_action_desc, fk.delete_referential_action_desc,
			CAST(fk.is_not_trusted AS int), CAST(fk.is_disabled AS int), CAST(fk.is_not_for_replication AS int), CASE WHEN fk.parent_object_id = OBJECT_ID(@p1) THEN 1 ELSE 0 END, CASE WHEN fk.referenced_object_id = OBJECT_ID(@p1) THEN 1 ELSE 0 END,
			CASE WHEN EXISTS (SELECT 1 FROM sys.extended_properties p WHERE p.class = 1 AND p.major_id = fk.object_id) THEN 1 ELSE 0 END,
			(SELECT i.name FROM sys.indexes i WHERE i.object_id = fk.referenced_object_id AND i.index_id = fk.key_index_id)
		FROM sys.foreign_keys fk JOIN sys.foreign_key_columns fkc ON fkc.constraint_object_id = fk.object_id
		JOIN sys.tables pt ON pt.object_id = fk.parent_object_id JOIN sys.tables rt ON rt.object_id = fk.referenced_object_id
		JOIN sys.columns pc ON pc.object_id = fkc.parent_object_id AND pc.column_id = fkc.parent_column_id
		JOIN sys.columns rc ON rc.object_id = fkc.referenced_object_id AND rc.column_id = fkc.referenced_column_id
		WHERE fk.parent_object_id = OBJECT_ID(@p1) OR fk.referenced_object_id = OBJECT_ID(@p1) ORDER BY fk.object_id, fkc.constraint_column_id`, t)
	if err != nil {
		return nil, err
	}
	var out []dependent
	for i := 0; i < len(res.Rows); {
		r := res.Rows[i]
		same := func(x []any) bool {
			return sqlbase.Str(x[0]) == sqlbase.Str(r[0]) && sqlbase.Str(x[1]) == sqlbase.Str(r[1]) && sqlbase.Str(x[2]) == sqlbase.Str(r[2])
		}
		var from, to []string
		for ; i < len(res.Rows) && same(res.Rows[i]); i++ {
			from, to = append(from, sqlbase.Str(res.Rows[i][3])), append(to, sqlbase.Str(res.Rows[i][6]))
		}
		n, child := sqlbase.Str(r[0]), dialect.QualifiedName(db.ObjRef{Schema: sqlbase.Str(r[1]), Name: sqlbase.Str(r[2])})
		ours, refers := sqlbase.Int(r[12]) == 1, sqlbase.Int(r[13]) == 1
		d := dependent{kind: depForeignKey, name: n, noted: sqlbase.Int(r[14]) == 1, drop: "ALTER TABLE " + child + " DROP CONSTRAINT " + q(n)}
		if ours {
			d.cols = append(d.cols, from...)
		}
		if refers {
			d.cols, d.key = append(append(d.cols, to...), ""), sqlbase.Str(r[15])
		}
		d.add = func(name func(string) string) []string {
			list := func(cols []string, here bool) string {
				qs := make([]string, len(cols))
				for i, c := range cols {
					if here {
						c = name(c)
					}
					qs[i] = q(c)
				}
				return "(" + strings.Join(qs, ", ") + ")"
			}
			text := "ALTER TABLE " + child + trusted(r[9]) + " ADD CONSTRAINT " + q(n) + " FOREIGN KEY " + list(from, ours) + " REFERENCES " +
				dialect.QualifiedName(db.ObjRef{Schema: sqlbase.Str(r[4]), Name: sqlbase.Str(r[5])}) + " " + list(to, refers)
			for i, on := range []string{" ON UPDATE ", " ON DELETE "} {
				if a := strings.ReplaceAll(sqlbase.Str(r[7+i]), "_", " "); a != "NO ACTION" {
					text += on + a
				}
			}
			if sqlbase.Int(r[11]) == 1 {
				text += " NOT FOR REPLICATION"
			}
			if sqlbase.Int(r[10]) == 1 {
				return []string{text, "ALTER TABLE " + child + " NOCHECK CONSTRAINT " + q(n)}
			}
			return []string{text}
		}
		out = append(out, d)
	}
	return out, nil
}

// statisticDeps are the statistics someone made; the server drops its own by itself.
func statisticDeps(ctx context.Context, s *sqlbase.Session, tbl, t string) ([]dependent, error) {
	res, err := s.Q(ctx, `SELECT st.name, c.name, st.filter_definition, CAST(st.no_recompute AS int)
		FROM sys.stats st JOIN sys.stats_columns sc ON sc.object_id = st.object_id AND sc.stats_id = st.stats_id
		JOIN sys.columns c ON c.object_id = sc.object_id AND c.column_id = sc.column_id
		WHERE st.object_id = OBJECT_ID(@p1) AND st.user_created = 1 ORDER BY st.stats_id, sc.stats_column_id`, t)
	if err != nil {
		return nil, err
	}
	var out []dependent
	for i := 0; i < len(res.Rows); {
		r := res.Rows[i]
		n := sqlbase.Str(r[0])
		var cols []string
		for ; i < len(res.Rows) && sqlbase.Str(res.Rows[i][0]) == n; i++ {
			cols = append(cols, sqlbase.Str(res.Rows[i][1]))
		}
		out = append(out, dependent{kind: depStatistic, name: n, cols: cols, drop: "DROP STATISTICS " + tbl + "." + q(n), add: func(name func(string) string) []string {
			text := "CREATE STATISTICS " + q(n) + " ON " + tbl + " (" + keyList(cols, nil, name) + ")"
			if r[2] != nil {
				text += " WHERE " + sqlbase.Str(r[2])
			}
			if sqlbase.Int(r[3]) == 1 {
				text += " WITH NORECOMPUTE"
			}
			return []string{text}
		}})
	}
	return out, nil
}

func keyList(cols []string, desc map[string]bool, name func(string) string) string {
	qs := make([]string, len(cols))
	for i, c := range cols {
		if qs[i] = q(name(c)); desc[c] {
			qs[i] += " DESC"
		}
	}
	return strings.Join(qs, ", ")
}

// indexDeps are the row store indexes, with the primary key and the UNIQUE constraints. A column store does not block a
// change, and the server's own message names an XML or a spatial index.
func indexDeps(ctx context.Context, s *sqlbase.Session, tbl, t string) ([]dependent, error) {
	res, err := s.Q(ctx, `SELECT i.name, i.type, CAST(i.is_unique AS int), CAST(i.is_primary_key AS int), CAST(i.is_unique_constraint AS int), i.filter_definition, CAST(i.fill_factor AS int), CAST(i.is_padded AS int),
			CAST(i.ignore_dup_key AS int), CAST(i.allow_row_locks AS int), CAST(i.allow_page_locks AS int), CAST(i.is_disabled AS int), ds.type, ds.name, CAST(ds.is_default AS int),
			(SELECT MIN(p.data_compression_desc) FROM sys.partitions p WHERE p.object_id = i.object_id AND p.index_id = i.index_id),
			(SELECT CAST(st.no_recompute AS int) FROM sys.stats st WHERE st.object_id = i.object_id AND st.stats_id = i.index_id),
			CASE WHEN (SELECT i.* FOR XML RAW) LIKE '% optimize_for_sequential_key="1"%' THEN 1 ELSE 0 END,
			c.name, CAST(ic.is_descending_key AS int), CAST(ic.is_included_column AS int),
			CASE WHEN EXISTS (SELECT 1 FROM sys.extended_properties p WHERE p.class = 7 AND p.major_id = i.object_id AND p.minor_id = i.index_id
				OR p.class = 1 AND p.major_id IN (SELECT kc.object_id FROM sys.key_constraints kc WHERE kc.parent_object_id = i.object_id AND kc.unique_index_id = i.index_id)) THEN 1 ELSE 0 END
		FROM sys.indexes i JOIN sys.data_spaces ds ON ds.data_space_id = i.data_space_id
		JOIN sys.index_columns ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id AND (ic.key_ordinal > 0 OR ic.is_included_column = 1)
		JOIN sys.columns c ON c.object_id = ic.object_id AND c.column_id = ic.column_id
		WHERE i.object_id = OBJECT_ID(@p1) AND i.type IN (1, 2) AND i.is_hypothetical = 0 AND i.name IS NOT NULL
		ORDER BY i.index_id, ic.is_included_column, ic.key_ordinal, ic.index_column_id`, t)
	if err != nil {
		return nil, err
	}
	used, err := s.Q(ctx, `SELECT i.name, c.name FROM sys.sql_expression_dependencies d JOIN sys.indexes i ON i.object_id = d.referencing_id AND i.index_id = d.referencing_minor_id
		JOIN sys.columns c ON c.object_id = d.referenced_id AND c.column_id = d.referenced_minor_id
		WHERE d.referencing_class = 7 AND d.referencing_id = OBJECT_ID(@p1) AND d.referenced_id = d.referencing_id`, t)
	if err != nil {
		return nil, err
	}
	var out []dependent
	for i := 0; i < len(res.Rows); {
		r := res.Rows[i]
		is := func(n int) bool { return sqlbase.Int(r[n]) == 1 }
		n := sqlbase.Str(r[0])
		var keys, included []string
		desc := map[string]bool{}
		for ; i < len(res.Rows) && sqlbase.Str(res.Rows[i][0]) == n; i++ {
			c := sqlbase.Str(res.Rows[i][18])
			if sqlbase.Int(res.Rows[i][20]) == 1 {
				included = append(included, c)
				continue
			}
			keys, desc[c] = append(keys, c), sqlbase.Int(res.Rows[i][19]) == 1
		}
		d := dependent{kind: depIndex, name: n, clustered: is(1), noted: is(21), cols: slices.Concat(keys, included), drop: "DROP INDEX " + q(n) + " ON " + tbl}
		for _, u := range used.Rows {
			if sqlbase.Str(u[0]) == n {
				d.filter = append(d.filter, sqlbase.Str(u[1]))
			}
		}
		d.cols = append(d.cols, d.filter...)
		switch {
		case is(11):
			d.stuck = fmt.Sprintf("the index %q uses it and is disabled, so it cannot be put back as it was: drop or rebuild it first", n)
		case strings.TrimSpace(sqlbase.Str(r[12])) != "FG":
			d.stuck = fmt.Sprintf("the index %q uses it and is partitioned: drop it first and make it again in the SQL editor", n)
		}
		constraint := is(3) || is(4)
		if constraint {
			d.drop = "ALTER TABLE " + tbl + " DROP CONSTRAINT " + q(n)
		}
		d.add = func(name func(string) string) []string {
			kind := "NONCLUSTERED"
			if is(1) {
				kind = "CLUSTERED"
			}
			var text string
			switch {
			case is(3):
				text = "ALTER TABLE " + tbl + " ADD CONSTRAINT " + q(n) + " PRIMARY KEY " + kind
			case is(4):
				text = "ALTER TABLE " + tbl + " ADD CONSTRAINT " + q(n) + " UNIQUE " + kind
			case is(2):
				text = "CREATE UNIQUE " + kind + " INDEX " + q(n) + " ON " + tbl
			default:
				text = "CREATE " + kind + " INDEX " + q(n) + " ON " + tbl
			}
			text += " (" + keyList(keys, desc, name) + ")"
			if len(included) > 0 {
				text += " INCLUDE (" + keyList(included, nil, name) + ")"
			}
			if r[5] != nil {
				text += " WHERE " + sqlbase.Str(r[5])
			}
			var with []string
			for _, o := range []struct {
				on   bool
				text string
			}{
				{is(7), "PAD_INDEX = ON"}, {sqlbase.Int(r[6]) > 0, fmt.Sprintf("FILLFACTOR = %d", sqlbase.Int(r[6]))}, {is(8), "IGNORE_DUP_KEY = ON"}, {is(16), "STATISTICS_NORECOMPUTE = ON"},
				{!is(9), "ALLOW_ROW_LOCKS = OFF"}, {!is(10), "ALLOW_PAGE_LOCKS = OFF"}, {is(17), "OPTIMIZE_FOR_SEQUENTIAL_KEY = ON"},
				{sqlbase.Str(r[15]) == "ROW" || sqlbase.Str(r[15]) == "PAGE", "DATA_COMPRESSION = " + sqlbase.Str(r[15])},
			} {
				if o.on {
					with = append(with, o.text)
				}
			}
			if len(with) > 0 {
				text += " WITH (" + strings.Join(with, ", ") + ")"
			}
			if !is(14) {
				text += " ON " + q(sqlbase.Str(r[13]))
			}
			return []string{text}
		}
		out = append(out, d)
	}
	return out, nil
}
