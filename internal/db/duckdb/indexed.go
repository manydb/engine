package duckdb

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// DuckDB changes no column of a table that something depends on, and an index does, whichever column it is on. So the plan drops
// the indexes and makes them again. Inside that transaction the storage still knows them: a column that one of them is on, or that
// stands before such a column, cannot go, and an indexed one cannot get another type. Then the rows move to a new table as well.

const (
	noteDrop   = " /* DuckDB changes no column of a table that has an index: it is made again below */"
	noteGone   = " /* DuckDB changes no column of a table that has an index; this one is on a column that goes and is not made again */"
	noteAgain  = " /* the index that was dropped above */"
	noteAside  = " /* DuckDB cannot drop or change a column with an index on it or behind it in the transaction that drops the index: the rows move to a new table */"
	noteFilled = " /* its rows are in the new table */"
)

// dependents is what the server says about a table and a db.TableDef does not.
type dependents struct {
	sql, comment string
	columns      map[string]string // comments
	indexes      map[string]string
	checks       []db.Check
	blocked      string // why nothing can be changed at all: what the plan cannot take away and put back
}

func readDependents(s *sqlbase.Session, t *db.TableDef) (*dependents, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	q := `SELECT 'table' AS k, '' AS n, sql AS d, comment AS c FROM duckdb_tables() WHERE database_name = current_database() AND schema_name = $1 AND table_name = $2
		UNION ALL SELECT 'column', column_name, NULL, comment FROM duckdb_columns() WHERE database_name = current_database() AND schema_name = $1 AND table_name = $2 AND comment IS NOT NULL
		UNION ALL SELECT 'index', index_name, sql, comment FROM duckdb_indexes() WHERE database_name = current_database() AND schema_name = $1 AND table_name = $2
		UNION ALL SELECT 'key', table_name, NULL, NULL FROM duckdb_constraints() WHERE database_name = current_database() AND schema_name = $1 AND lower(table_name) <> lower($2) AND lower(referenced_table) = lower($2) AND constraint_type = 'FOREIGN KEY'
		UNION ALL SELECT 'check', '', constraint_text, NULL FROM duckdb_constraints() WHERE database_name = current_database() AND schema_name = $1 AND table_name = $2 AND constraint_type = 'CHECK'`
	if b, ok := s.B.(*cli); ok && b.triggers {
		q += ` UNION ALL SELECT 'trigger', trigger_name, NULL, NULL FROM duckdb_triggers() WHERE database_name = current_database() AND schema_name = $1 AND table_name = $2`
	}
	res, err := s.Q(ctx, q+" ORDER BY 1, 2", cmp.Or(t.Schema, s.CurrentSchema()), t.Name)
	if err != nil {
		return nil, fmt.Errorf("what depends on %s: %w", t.Name, err)
	}
	d := &dependents{columns: map[string]string{}, indexes: map[string]string{}}
	for _, r := range res.Rows {
		name, sql, comment := sqlbase.Str(r[1]), sqlbase.Str(r[2]), sqlbase.Str(r[3])
		switch sqlbase.Str(r[0]) {
		case "table":
			d.sql, d.comment = sql, comment
		case "column":
			d.columns[name] = comment
		case "index":
			d.indexes[name] = comment
			if using, _ := indexParts(sql); using != "art" {
				d.blocked = fmt.Sprintf("has an index of the kind %s (%q); drop it, make the change and create it again", strings.ToUpper(using), name)
			}
		case "check":
			d.checks = append(d.checks, db.Check{Def: sql})
		case "key":
			d.blocked = fmt.Sprintf("is referenced by a foreign key of another one (%q)"+byHand, name)
		case "trigger":
			d.blocked = fmt.Sprintf("has a trigger (%q); drop it, make the change and create it again", name)
		}
	}
	if t.Offline {
		d.checks = t.Checks
	}
	return d, nil
}

// alters: a change of a column that DuckDB refuses while something depends on the table. A default is none.
func alters(a, b db.Column) bool {
	return a.Name != b.Name || typeChanged(a, b) || a.Nullable != b.Nullable
}

func refersTo(k db.ForeignKey, t *db.TableDef) bool {
	return strings.EqualFold(k.RefTable, t.Name) && (k.RefSchema == "" || t.Schema == "" || strings.EqualFold(k.RefSchema, t.Schema))
}

// admin plans the rename of a table as the structure editor does: with its indexes out of the way, and not at all where DuckDB would leave
// the old name in another table.
func admin(s *sqlbase.Session, op db.AdminOp, ref db.ObjRef, opts map[string]string) ([]db.Statement, bool, error) {
	to := opts["new_name"]
	if op != db.OpRenameObject || ref.Kind != db.KindTable || to == "" || to == ref.Name {
		return nil, false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	old, err := s.TableDef(ctx, ref)
	if err != nil {
		return nil, true, err
	}
	for i := range old.Columns {
		old.Columns[i].OrigName = old.Columns[i].Name
	}
	n := *old
	n.Name = to
	out, err := s.PlanTable(old, &n)
	return out, true, err
}

// movesRows: the change of column c of t to what it becomes (nil: it goes) needs a new table, because of a plain index.
func movesRows(t *db.TableDef, c db.Column, becomes *db.Column) bool {
	if c.Generated() || becomes != nil && !typeChanged(c, *becomes) {
		return false
	}
	at := slices.IndexFunc(t.Columns, func(x db.Column) bool { return x.Name == c.Name })
	return slices.ContainsFunc(t.Indexes, func(x db.Index) bool {
		return plainIndex(x) && slices.ContainsFunc(t.Columns[at:], func(y db.Column) bool { return (becomes == nil || y.Name == c.Name) && indexOn(t, x, y.Name) })
	})
}

// indexParts reads the kind of an index and what follows its columns out of the CREATE INDEX of duckdb_indexes().
func indexParts(sql string) (using, options string) {
	using = "art" // which DuckDB does not write
	toks := db.TextTokens("duckdb", sql)
	text := func(i int) string { return sql[toks[i].Start:toks[i].End] }
	depth := 0
	for i := range toks {
		if toks[i].Kind != 'p' {
			continue
		}
		switch text(i) {
		case "(":
			if depth++; depth == 1 && i > 1 && strings.EqualFold(text(i-2), "USING") {
				using = strings.ToLower(bare(text(i - 1)))
			}
		case ")":
			if depth--; depth == 0 {
				return using, strings.TrimRight(strings.TrimSpace(sql[toks[i].End:]), "; ")
			}
		}
	}
	return using, ""
}

func plainIndex(x db.Index) bool { return !x.Primary && x.Constraint == "" }

// indexOn: x needs the column of t, as one of its own or in an expression.
func indexOn(t *db.TableDef, x db.Index, col string) bool {
	return slices.ContainsFunc(x.Columns, func(k string) bool {
		if slices.ContainsFunc(t.Columns, func(c db.Column) bool { return c.Name == k }) {
			return k == col
		}
		return mentions(k, col)
	})
}

// renamedIn is an expression of an index with the new names of the columns in it.
func renamedIn(expr string, to map[string]string) string {
	toks := db.TextTokens("duckdb", expr)
	for i := len(toks) - 1; i >= 0; i-- {
		x := expr[toks[i].Start:toks[i].End]
		if toks[i].Kind != 'w' && x[0] != '"' || strings.HasPrefix(expr[toks[i].End:], "(") || strings.HasSuffix(expr[:toks[i].Start], ".") { // a function, a field of a struct
			continue
		}
		for from, name := range to {
			if strings.EqualFold(bare(x), from) {
				expr = expr[:toks[i].Start] + dialect.Quote(name) + expr[toks[i].End:]
				break
			}
		}
	}
	return expr
}

// planIndexed is the plan from o to n, which changes columns of a table with plain indexes; old is o with its columns in the order that the table has.
func planIndexed(s *sqlbase.Session, old, o, n *db.TableDef, d *dependents) ([]db.Statement, error) {
	schema := cmp.Or(old.Schema, n.Schema, s.CurrentSchema())
	tbl := dialect.QualifiedName(db.ObjRef{Schema: schema, Name: old.Name})
	to, dropped := map[string]string{}, map[string]bool{}
	move := false
	for _, c := range old.Columns {
		var is *db.Column
		if i := slices.IndexFunc(n.Columns, func(x db.Column) bool { return x.OrigName == c.Name }); i < 0 {
			dropped[c.Name] = true
		} else if is = &n.Columns[i]; is.Name != c.Name {
			to[c.Name] = is.Name
		}
		move = move || movesRows(old, c, is)
	}
	goes := func(x db.Index) bool {
		return slices.ContainsFunc(old.Columns, func(c db.Column) bool { return dropped[c.Name] && indexOn(old, x, c.Name) })
	}

	var out []db.Statement
	add := func(text, note string) {
		st := db.Statement{Text: text}
		if note != "" {
			st.Display = text + note
		}
		out = append(out, st)
	}
	was := map[string]db.Index{}
	bareOld, bareNew := *o, *n
	bareOld.Schema, bareNew.Schema = schema, schema
	bareOld.Indexes, bareNew.Indexes = nil, nil
	for _, x := range o.Indexes {
		if was[x.Name] = x; !plainIndex(x) {
			bareOld.Indexes = append(bareOld.Indexes, x)
			continue
		}
		note := ""
		i := slices.IndexFunc(n.Indexes, func(y db.Index) bool { return y.Name == x.Name })
		if goes(x) && (i < 0 || slices.Equal(n.Indexes[i].Columns, x.Columns)) {
			note = noteGone
		} else if i >= 0 {
			note = noteDrop
		}
		add("DROP INDEX "+dialect.QualifiedName(db.ObjRef{Schema: schema, Name: x.Name}), note)
	}
	if move {
		if err := moveRows(s, old, tbl, schema, d, add); err != nil {
			return nil, err
		}
	}

	_, named := db.FollowRenames(o, n)
	var again []db.Index
	for i, x := range named.Indexes {
		w, there := was[x.Name]
		if x.Primary || there && !plainIndex(w) || x.Constraint != "" {
			bareNew.Indexes = append(bareNew.Indexes, n.Indexes[i])
			continue
		}
		if there && slices.Equal(n.Indexes[i].Columns, w.Columns) {
			if goes(w) {
				continue
			}
			for k, c := range w.Columns {
				if !slices.ContainsFunc(old.Columns, func(y db.Column) bool { return y.Name == c }) {
					x.Columns[k] = renamedIn(c, to)
				}
			}
		}
		again = append(again, x)
	}
	alters, err := s.PlanAlter(&bareOld, &bareNew)
	if err != nil {
		return nil, err
	}
	out = append(out, alters...)

	comment := func(what, text string) { add("COMMENT ON "+what+" IS "+quoteText(text), "") }
	now := &db.TableDef{Schema: schema, Name: n.Name, Columns: n.Columns}
	if move { // the new table has none
		tbl = dialect.QualifiedName(db.ObjRef{Schema: schema, Name: n.Name})
		if d.comment != "" {
			comment("TABLE "+tbl, d.comment)
		}
		for _, c := range n.Columns {
			if text := d.columns[c.OrigName]; text != "" {
				comment("COLUMN "+tbl+"."+dialect.Quote(c.Name), text)
			}
		}
	}
	for _, x := range again {
		text, err := s.IndexSQL(now, x)
		if err != nil {
			return nil, err
		}
		_, there := was[x.Name]
		note := ""
		if there {
			note = noteAgain
		}
		add(text, note)
		if c := d.indexes[x.Name]; there && c != "" {
			comment("INDEX "+dialect.QualifiedName(db.ObjRef{Schema: schema, Name: x.Name}), c)
		}
	}
	return out, nil
}

// moveRows gives t a new storage: the table is set aside, made again as it is and filled. The new one is not the one that is renamed:
// DuckDB 2.0 leaves the old name in the tables that a renamed one references, and refuses every DELETE from them from then on.
func moveRows(s *sqlbase.Session, t *db.TableDef, tbl, schema string, d *dependents, add func(text, note string)) error {
	create := db.QualifyCreate("duckdb", strings.TrimRight(strings.TrimSpace(runnable(d.sql)), ";"), schema)
	if t.Offline { // the server has another one now
		def := *t
		def.Schema, def.Offline, def.Indexes, def.Columns = schema, false, slices.DeleteFunc(slices.Clone(t.Indexes), plainIndex), slices.Clone(t.Columns)
		for _, x := range columnTexts(d.sql) {
			if i := slices.IndexFunc(def.Columns, func(c db.Column) bool { return c.Name == x.name && !c.Generated() }); i >= 0 && x.compression != "" {
				def.Columns[i].Extra = "USING COMPRESSION " + x.compression
			} else if i < 0 { // a CHECK went with its column
				def.Checks = slices.DeleteFunc(slices.Clone(def.Checks), func(k db.Check) bool { return mentions(k.Def, x.name) })
			}
		}
		sts, err := s.PlanTable(nil, &def)
		if err != nil {
			return err
		}
		create = sts[0].Text
	} else if d.sql == "" {
		return fmt.Errorf("table %q is not there", t.Name)
	}
	aside := db.AsidePrefix + t.Name
	from := dialect.QualifiedName(db.ObjRef{Schema: schema, Name: aside})
	var cols []string
	for _, c := range t.Columns {
		if !c.Generated() {
			cols = append(cols, dialect.Quote(c.Name))
		}
	}
	list := strings.Join(cols, ", ")
	add("ALTER TABLE "+tbl+" RENAME TO "+dialect.Quote(aside), noteAside)
	add(create, "")
	add("INSERT INTO "+tbl+" ("+list+") SELECT "+list+" FROM "+from, "")
	add("DROP TABLE "+from, noteFilled)
	return nil
}

func quoteText(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func typeChanged(a, b db.Column) bool {
	return !strings.EqualFold(strings.TrimSpace(a.Type), strings.TrimSpace(b.Type))
}
