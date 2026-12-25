package sqlbase

import (
	"cmp"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"manydb/internal/db"
)

// DDLRules is how an engine spells structure changes. The zero value is the SQL standard spelling.
type DDLRules struct {
	// AddColumn is the keyword of ALTER TABLE t <AddColumn> <definition>. "" = "ADD COLUMN".
	AddColumn string
	// RenameColumn is the whole statement. Nil = ALTER TABLE t RENAME COLUMN a TO b.
	RenameColumn func(tbl string, ref db.ObjRef, old, new string) string
	// ModifyColumn answers the statements that turn old into new (type, NULL, default). Nil = the engine
	// cannot change a column in place.
	ModifyColumn func(tbl string, old, new db.Column) ([]string, error)
	// ModifyColumns takes the place of ModifyColumn where other objects stand in the way of a change (SQL Server). name
	// answers a column's new name; gone holds the constraints and indexes that the plan drops or makes again by itself.
	ModifyColumns func(s *Session, tbl string, ref db.ObjRef, changes []ColumnChange, name func(string) string, gone map[string]bool) ([]string, error)
	// FixedExtra is the part of Column.Extra that ModifyColumn cannot change (identity, computed). Nil = all of it.
	FixedExtra func(extra string) string
	// RenameTable is the whole statement. Nil = ALTER TABLE t RENAME TO new.
	RenameTable func(tbl string, ref db.ObjRef, newName string) string
	// DropIndex is the whole statement. Nil = DROP INDEX name (schema-qualified).
	DropIndex func(tbl string, ref db.ObjRef, index string) string
	// DropPK is the clause after ALTER TABLE t. Nil = DROP CONSTRAINT <name of the primary index>.
	DropPK func(old *db.TableDef) (string, error)
	// FixedConstraints: keys and foreign keys can only be given at CREATE TABLE (SQLite).
	FixedConstraints bool
	// ColumnSQL renders one column definition. Nil = name type [DEFAULT d] [NOT NULL] [extra].
	ColumnSQL func(c db.Column) string
	// TableParts are clauses of CREATE TABLE after the columns and the constraints that follow from the columns (SQL Server's PERIOD).
	TableParts func(t *db.TableDef) []string
	// Truncate empties a table. Nil = TRUNCATE TABLE t.
	Truncate func(tbl string) []string
	// Clone copies a table's structure (and rows). Nil = CREATE TABLE dst AS SELECT * FROM src [WHERE 1 = 0].
	Clone func(src, dst string, withData bool) []string
	// SelectTop is the "first 100 rows" script. Nil = SELECT * with the dialect's row limit.
	SelectTop func(tbl string) string
	// NoIndexWhere: partial indexes do not exist; NoFKActions: ON UPDATE is not accepted (Oracle).
	NoIndexWhere bool
	NoFKUpdate   bool
	// IndexKey refuses an entry of an index that is no column and that the engine would take for something else.
	IndexKey func(entry string) error
	// NoIndexes: there is no CREATE INDEX at all (Snowflake, BigQuery).
	NoIndexes bool
	// KeySQL is the PRIMARY KEY clause of t with what a schema diff read about it, "" = the columns alone. Nil = never more.
	KeySQL func(t *db.TableDef) string
	// KeySuffix follows a PRIMARY KEY or FOREIGN KEY clause: " NOT ENFORCED" on BigQuery, which accepts no other kind.
	KeySuffix string
}

// ColumnChange is a change of an existing column: Old under the name the server has, New under its new one.
type ColumnChange struct{ Old, New db.Column }

var kindKeyword = map[db.Kind]string{db.KindTable: "TABLE", db.KindView: "VIEW", db.KindMatView: "MATERIALIZED VIEW",
	db.KindFunction: "FUNCTION", db.KindProcedure: "PROCEDURE", db.KindSequence: "SEQUENCE"}

func (s *Session) q(name string) string { return s.E.Dialect.Quote(name) }

func (s *Session) quoteList(cols []string) string {
	qs := make([]string, len(cols))
	for i, c := range cols {
		qs[i] = s.q(c)
	}
	return strings.Join(qs, ", ")
}

func stmts(texts ...string) []db.Statement {
	out := make([]db.Statement, len(texts))
	for i, t := range texts {
		out[i] = db.Statement{Text: t}
	}
	return out
}

// Stmts wraps statement texts for the engines' own Admin functions.
func Stmts(texts ...string) []db.Statement { return stmts(texts...) }

func (s *Session) truncate(tbl string) []string {
	if s.E.Truncate != nil {
		return s.E.Truncate(tbl)
	}
	return []string{"TRUNCATE TABLE " + tbl}
}

func (s *Session) PlanAdmin(op db.AdminOp, ref db.ObjRef, opts map[string]string) ([]db.Statement, error) {
	if c := s.E.Caps; c.NoDrop && (op == db.OpDropObject || op == db.OpTruncate) || c.NoDesign && (op == db.OpClone || op == db.OpRenameObject) {
		return nil, fmt.Errorf("manydb cannot do this on %s (%s): use a statement in the editor", s.E.Label, op)
	}
	if s.E.Admin != nil {
		if out, handled, err := s.E.Admin(s, op, ref, opts); handled || err != nil {
			return out, err
		}
	}
	d := s.E.Dialect
	name := d.QualifiedName(ref)
	newName := opts["new_name"]
	switch op {
	case db.OpDropObject:
		kw, ok := kindKeyword[ref.Kind]
		if !ok {
			return nil, fmt.Errorf("cannot drop a %s", ref.Kind)
		}
		if opts["cascade"] == "true" {
			return nil, fmt.Errorf("%s has no DROP %s ... CASCADE here: drop what depends on it first", s.E.Label, kw)
		}
		return stmts("DROP " + kw + " " + name), nil
	case db.OpTruncate:
		if opts["cascade"] == "true" {
			return nil, fmt.Errorf("%s has no TRUNCATE ... CASCADE: empty the child tables first", s.E.Label)
		}
		return stmts(s.truncate(name)...), nil
	case db.OpClone:
		if ref.Kind != db.KindTable {
			return nil, errors.New("only tables can be cloned")
		}
		if newName == "" {
			return nil, errors.New("clone needs a new name")
		}
		dst := d.QualifiedName(db.ObjRef{Schema: ref.Schema, Name: newName})
		with := opts["with_data"] == "true"
		if s.E.Clone != nil {
			return stmts(s.E.Clone(name, dst, with)...), nil
		}
		t := "CREATE TABLE " + dst + " AS SELECT * FROM " + name
		if !with {
			t += " WHERE 1 = 0"
		}
		return stmts(t), nil
	case db.OpRenameObject:
		if newName == "" {
			return nil, errors.New("rename needs a new name")
		}
		if ref.Kind != db.KindTable {
			return nil, fmt.Errorf("%s cannot rename a %s here: drop and create it again", s.E.Label, ref.Kind)
		}
		return stmts(s.renameTable(name, ref, newName)), nil
	case db.OpCreateDatabase, db.OpDropDatabase, db.OpRenameDatabase:
		return nil, fmt.Errorf("%s: databases are not created, dropped or renamed from here", s.E.Label)
	case db.OpCreateSchema:
		if !s.E.Caps.Schemas {
			return nil, fmt.Errorf("%s has no schemas", s.E.Label)
		}
		n := ref.Schema
		if n == "" {
			n = ref.Name
		}
		if n == "" {
			return nil, errors.New("create schema needs a name")
		}
		return stmts("CREATE SCHEMA " + s.q(n)), nil
	case db.OpDropSchema:
		if !s.E.Caps.Schemas {
			return nil, fmt.Errorf("%s has no schemas", s.E.Label)
		}
		n := ref.Schema
		if n == "" {
			n = ref.Name
		}
		t := "DROP SCHEMA " + s.q(n)
		if opts["cascade"] == "true" {
			t += " CASCADE"
		}
		return stmts(t), nil
	}
	return nil, fmt.Errorf("unknown admin operation %q", op)
}

func (s *Session) renameTable(tbl string, ref db.ObjRef, newName string) string {
	if s.E.RenameTable != nil {
		return s.E.RenameTable(tbl, ref, newName)
	}
	return "ALTER TABLE " + tbl + " RENAME TO " + s.q(newName)
}

// ColumnDef is the standard column definition: name type [DEFAULT d] [NOT NULL] [extra].
func ColumnDef(quote func(string) string, c db.Column) string {
	t := quote(c.Name) + " " + c.Type
	if c.HasDef || c.Default != "" {
		t += " DEFAULT " + c.Default
	}
	if !c.Nullable {
		t += " NOT NULL"
	}
	if c.Extra != "" {
		t += " " + c.Extra
	}
	return t
}

func (s *Session) columnSQL(c db.Column) string {
	if s.E.ColumnSQL != nil {
		return s.E.ColumnSQL(c)
	}
	return ColumnDef(s.E.Dialect.Quote, c)
}

func (s *Session) fkSQL(fk db.ForeignKey) string {
	t := ""
	if fk.Name != "" {
		t = "CONSTRAINT " + s.q(fk.Name) + " "
	}
	t += "FOREIGN KEY (" + s.quoteList(fk.Columns) + ") REFERENCES " +
		s.E.Dialect.QualifiedName(db.ObjRef{Schema: fk.RefSchema, Name: fk.RefTable}) + " (" + s.quoteList(fk.RefColumns) + ")"
	if fk.OnUpdate != "" && !s.E.NoFKUpdate && action(fk.OnUpdate) != "NO ACTION" {
		t += " ON UPDATE " + fk.OnUpdate
	}
	if fk.OnDelete != "" && action(fk.OnDelete) != "NO ACTION" {
		t += " ON DELETE " + fk.OnDelete
	}
	return t
}

// uniqueSQL is the UNIQUE constraint that ix stands behind.
func (s *Session) uniqueSQL(ix db.Index) string {
	return "CONSTRAINT " + s.q(ix.Name) + " " + ix.Constraint + " (" + s.keyList(ix.Columns) + ")"
}

// keyList is quoteList for a key whose parts can have a direction: "a DESC".
func (s *Session) keyList(cols []string) string {
	out := make([]string, len(cols))
	for i, c := range cols {
		base, desc := strings.CutSuffix(c, " DESC")
		if out[i] = s.q(base); desc {
			out[i] += " DESC"
		}
	}
	return strings.Join(out, ", ")
}

func (s *Session) checkSQL(c db.Check) string { return "CONSTRAINT " + s.q(c.Name) + " " + c.Def }

// IndexSQL is indexSQL for the engines' own planners.
func (s *Session) IndexSQL(t *db.TableDef, ix db.Index) (string, error) { return s.indexSQL(t, ix) }

// indexSQL renders CREATE INDEX; entries that are not table columns are expressions and stay raw.
func (s *Session) indexSQL(t *db.TableDef, ix db.Index) (string, error) {
	if s.E.NoIndexes {
		return "", fmt.Errorf("%s has no indexes", s.E.Label)
	}
	if len(ix.Columns) == 0 {
		return "", fmt.Errorf("index %q has no columns", ix.Name)
	}
	if ix.Name == "" {
		return "", errors.New("an index needs a name")
	}
	isCol := map[string]bool{}
	for _, c := range t.Columns {
		isCol[c.Name] = true
	}
	cols := make([]string, len(ix.Columns))
	for i, c := range ix.Columns {
		base, rest := db.KeyPart(c)
		if isCol[c] {
			base, rest = c, ""
		}
		if cols[i] = c; isCol[base] {
			cols[i] = s.q(base) + rest
		} else if s.E.IndexKey != nil {
			if err := s.E.IndexKey(c); err != nil {
				return "", fmt.Errorf("index %q: %w", ix.Name, err)
			}
		}
	}
	out := "CREATE "
	if ix.Unique {
		out += "UNIQUE "
	}
	if clustered(ix) {
		out += "CLUSTERED "
	}
	carried, with := s.indexOptions(ix)
	out += "INDEX " + s.q(ix.Name) + " ON " + s.E.Dialect.QualifiedName(db.ObjRef{Schema: t.Schema, Name: t.Name}) + " (" + strings.Join(cols, ", ") + ")" + carried
	if strings.TrimSpace(ix.Condition) != "" {
		if s.E.NoIndexWhere {
			return "", fmt.Errorf("%s has no partial indexes (index %q has a condition)", s.E.Label, ix.Name)
		}
		out += " WHERE " + ix.Condition
	}
	return out + with, nil
}

var carriedRe = regexp.MustCompile(`^INCLUDE \(((?:"(?:[^"]|"")*"|[^")])*)\) ?`)

// indexOptions are the parts of the Options of an index that stand before and behind its WHERE: the columns that it only carries,
// under the engine's own quotes, and what follows WITH.
func (s *Session) indexOptions(ix db.Index) (carried, with string) {
	m := carriedRe.FindStringSubmatch(ix.Options)
	if m == nil {
		m = []string{"", ""}
	}
	cols := slices.DeleteFunc(db.SplitKeys(m[1], func(string) bool { return true }), func(c string) bool { // one that a form made part of the key
		return slices.ContainsFunc(ix.Columns, func(k string) bool { base, _ := db.KeyPart(k); return k == c || base == c })
	})
	if len(cols) > 0 {
		carried = " INCLUDE (" + s.quoteList(cols) + ")"
	}
	if rest := strings.TrimSpace(ix.Options[len(m[0]):]); rest != "" {
		with = " " + rest
	}
	return carried, with
}

func pkOf(t *db.TableDef) []string {
	if len(t.PrimaryKey) > 0 {
		return t.PrimaryKey
	}
	var pk []string
	for _, c := range t.Columns {
		if c.PK {
			pk = append(pk, c.Name)
		}
	}
	return pk
}

func (s *Session) PlanTable(old, new *db.TableDef) ([]db.Statement, error) {
	old, new = plainKind(old), plainKind(new)
	out, err := s.planTable(old, new)
	if err != nil || s.E.PlanSettings == nil || new.Settings == nil || old != nil && (old.Settings == nil || !new.Exact) {
		return out, err
	}
	n := *new
	n.Schema = cmp.Or(n.Schema, s.CurrentSchema())
	return s.E.PlanSettings(s, old, &n, out)
}

// plainKind is t with those indexes NONCLUSTERED whose kind a schema diff leaves as it is, on both of its sides.
func plainKind(t *db.TableDef) *db.TableDef {
	if t == nil || len(t.Keep) == 0 {
		return t
	}
	n := *t
	n.Indexes = slices.Clone(t.Indexes)
	for i, x := range n.Indexes {
		if t.Keep["CLUSTERED "+x.Name] {
			n.Indexes[i].Algorithm = "nonclustered"
		}
	}
	return &n
}

func clustered(x db.Index) bool { return strings.EqualFold(x.Algorithm, "clustered") }

func (s *Session) primaryKey(t *db.TableDef, cols []string) string {
	if s.E.KeySQL != nil {
		if text := s.E.KeySQL(t); text != "" {
			return text
		}
	}
	return "PRIMARY KEY (" + s.quoteList(cols) + ")"
}

// keyNamed is "CONSTRAINT name " for the primary key of t, "" when its name is not known. auto: also one that the server made up.
func (s *Session) keyNamed(t *db.TableDef, auto bool) string {
	for _, x := range t.Indexes {
		if x.Primary && x.Name != "" && (auto || !x.AutoName) {
			return "CONSTRAINT " + s.q(x.Name) + " "
		}
	}
	return ""
}

func (s *Session) planTable(old, new *db.TableDef) ([]db.Statement, error) {
	if s.E.Caps.NoDesign {
		return nil, fmt.Errorf("%s has no table designer: use a statement in the editor", s.E.Label)
	}
	if new == nil {
		return nil, errors.New("no table definition")
	}
	if s.E.PlanTable != nil {
		if out, handled, err := s.E.PlanTable(s, old, new); handled || err != nil {
			return out, err
		}
	}
	if old != nil {
		return s.PlanAlter(old, new)
	}
	n := *new
	if n.Schema == "" && s.E.Caps.Schemas {
		n.Schema = s.CurrentSchema()
	}
	return s.planCreate(&n, true)
}

// PlanAlter is the part of PlanTable for a table that is there, without the engine's own PlanTable, which calls it.
func (s *Session) PlanAlter(old, new *db.TableDef) ([]db.Statement, error) {
	n := *new
	if n.Schema == "" && s.E.Caps.Schemas {
		n.Schema = s.CurrentSchema()
	}
	o := *old
	if o.Schema == "" {
		o.Schema = n.Schema
	}
	return s.planAlter(&o, &n)
}

// planCreate renders CREATE TABLE and its indexes. strict refuses what the engine cannot create (a plan that
// will run); the DDL view passes false and leaves such parts out.
func (s *Session) planCreate(t *db.TableDef, strict bool) ([]db.Statement, error) {
	if strings.TrimSpace(t.Name) == "" || len(t.Columns) == 0 {
		return nil, errors.New("a table needs a name and at least one column")
	}
	var parts []string
	for _, c := range t.Columns {
		if strings.TrimSpace(c.Name) == "" || strings.TrimSpace(c.Type) == "" {
			return nil, fmt.Errorf("column %q needs a name and a type", c.Name)
		}
		parts = append(parts, "  "+s.columnSQL(c))
	}
	if pk := pkOf(t); len(pk) > 0 {
		named := ""
		if s.E.KeySQL != nil && s.E.KeySQL(t) != "" { // one that somebody gave, in a schema diff
			named = s.keyNamed(t, false)
		}
		parts = append(parts, "  "+named+s.primaryKey(t, pk)+s.E.KeySuffix)
	}
	for _, ix := range t.Indexes {
		if ix.Constraint != "" && !ix.Primary {
			parts = append(parts, "  "+s.uniqueSQL(ix))
		}
	}
	for _, fk := range t.ForeignKeys {
		parts = append(parts, "  "+s.fkSQL(fk)+s.E.KeySuffix)
	}
	for _, c := range t.Checks {
		parts = append(parts, "  "+s.checkSQL(c))
	}
	if s.E.TableParts != nil {
		for _, p := range s.E.TableParts(t) {
			parts = append(parts, "  "+p)
		}
	}
	out := stmts("CREATE TABLE " + s.E.Dialect.QualifiedName(db.ObjRef{Schema: t.Schema, Name: t.Name}) + " (\n" + strings.Join(parts, ",\n") + "\n)")
	for _, ix := range t.Indexes {
		if ix.Primary || ix.Constraint != "" {
			continue
		}
		text, err := s.indexSQL(t, ix)
		if err != nil {
			if strict {
				return nil, err
			}
			continue
		}
		out = append(out, db.Statement{Text: text})
	}
	return out, nil
}

func same(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func action(a string) string {
	if a = strings.ToUpper(strings.TrimSpace(a)); a == "" {
		return "NO ACTION"
	}
	return a
}

func fkEqual(a, b db.ForeignKey) bool {
	return same(a.Columns, b.Columns) && same(a.RefColumns, b.RefColumns) && a.RefTable == b.RefTable &&
		(a.RefSchema == "" || b.RefSchema == "" || a.RefSchema == b.RefSchema) &&
		action(a.OnUpdate) == action(b.OnUpdate) && action(a.OnDelete) == action(b.OnDelete)
}

func indexEqual(a, b db.Index) bool {
	return same(a.Columns, b.Columns) && a.Unique == b.Unique && strings.TrimSpace(a.Condition) == strings.TrimSpace(b.Condition) && a.Options == b.Options
}

func defOf(c db.Column) string {
	if c.HasDef || c.Default != "" {
		return strings.TrimSpace(c.Default)
	}
	return ""
}

// ColumnChanged says whether type, NULL or default differ.
func ColumnChanged(a, b db.Column) bool {
	return !strings.EqualFold(strings.TrimSpace(a.Type), strings.TrimSpace(b.Type)) || a.Nullable != b.Nullable || defOf(a) != defOf(b)
}

// planAlter orders statements so dependents go first: foreign keys, key and indexes drop, columns drop, rename,
// change and add, then key, indexes and foreign keys are added and the table is renamed last.
//
// A constraint or an index that is dropped, renamed columns and what is added after them have an Undo, for an engine where each
// statement commits: a refused new key must not cost the table the old one. An Undo runs when those after it are undone, so it
// writes the columns as they were called at that point.
func (s *Session) planAlter(old, new *db.TableDef) ([]db.Statement, error) {
	was := old // with the names the columns have now
	old, new = db.FollowRenames(old, new)
	var out []db.Statement
	ref := db.ObjRef{Schema: old.Schema, Name: old.Name, Kind: db.KindTable}
	tbl := s.E.Dialect.QualifiedName(ref)
	add := func(text string) { out = append(out, db.Statement{Text: text}) }
	alter := func(clause string) { add("ALTER TABLE " + tbl + " " + clause) }
	undo := func(text string) { out[len(out)-1].Undo = text }
	dropIndex := func(name string) string {
		if s.E.DropIndex != nil {
			return s.E.DropIndex(tbl, ref, name)
		}
		return "DROP INDEX " + s.E.Dialect.QualifiedName(db.ObjRef{Schema: old.Schema, Name: name})
	}
	fixed := func(what string) error {
		return fmt.Errorf("%s cannot change %s of an existing table: create a new table and copy the rows", s.E.Label, what)
	}

	oldCols := map[string]db.Column{}
	for _, c := range old.Columns {
		oldCols[c.Name] = c
	}
	kept := map[string]bool{}
	renamed := map[string]string{}
	gone := map[string]bool{} // constraints and indexes dropped here (see ModifyColumns)
	for _, c := range new.Columns {
		if c.OrigName == "" {
			continue
		}
		if _, ok := oldCols[c.OrigName]; !ok {
			return nil, fmt.Errorf("column %q was renamed from %q, which does not exist", c.Name, c.OrigName)
		}
		kept[c.OrigName] = true
		renamed[c.OrigName] = c.Name
	}

	newFK := map[string]db.ForeignKey{}
	for _, fk := range new.ForeignKeys {
		newFK[fk.Name] = fk
	}
	for i, fk := range old.ForeignKeys {
		if nf, ok := newFK[fk.Name]; !ok || !fkEqual(fk, nf) {
			if s.E.FixedConstraints {
				return nil, fixed("the foreign keys")
			}
			if fk.Name == "" {
				return nil, errors.New("a foreign key without a name cannot be dropped")
			}
			alter("DROP CONSTRAINT " + s.q(fk.Name))
			undo("ALTER TABLE " + tbl + " ADD " + s.fkSQL(was.ForeignKeys[i]) + s.E.KeySuffix)
			gone[fk.Name] = true
		}
	}

	oldPK := append([]string(nil), pkOf(old)...)
	for i, c := range oldPK {
		if nn, ok := renamed[c]; ok {
			oldPK[i] = nn
		}
	}
	newPK := pkOf(new)
	pkChanged := !same(oldPK, newPK)
	if pkChanged && s.E.FixedConstraints {
		return nil, fixed("the primary key")
	}
	if pkChanged && len(oldPK) > 0 {
		if s.E.DropPK != nil {
			clause, err := s.E.DropPK(old)
			if err != nil {
				return nil, err
			}
			alter(clause)
			named := ""
			if i := slices.IndexFunc(old.Indexes, func(x db.Index) bool { return x.Primary }); i >= 0 && old.Indexes[i].Name != "" && !strings.HasPrefix(old.Indexes[i].Name, "SYS_") {
				named = "CONSTRAINT " + s.q(old.Indexes[i].Name) + " "
			}
			undo("ALTER TABLE " + tbl + " ADD " + named + "PRIMARY KEY (" + s.quoteList(pkOf(was)) + ")" + s.E.KeySuffix)
		} else {
			name := ""
			for _, ix := range old.Indexes {
				if ix.Primary {
					name = ix.Name
				}
			}
			if name == "" {
				return nil, errors.New("the primary key's constraint name is not known: drop it in the SQL editor")
			}
			alter("DROP CONSTRAINT " + s.q(name))
			undo("ALTER TABLE " + tbl + " ADD CONSTRAINT " + s.q(name) + " PRIMARY KEY (" + s.quoteList(pkOf(was)) + ")" + s.E.KeySuffix)
			gone[name] = true
		}
	}

	for _, c := range old.Checks {
		if new.Exact && !slices.Contains(new.Checks, c) {
			alter("DROP CONSTRAINT " + s.q(c.Name))
			undo("ALTER TABLE " + tbl + " ADD " + s.checkSQL(c))
			gone[c.Name] = true
		}
	}

	newIx := map[string]db.Index{}
	for _, ix := range new.Indexes {
		newIx[ix.Name] = ix
	}
	dropped := map[string]bool{}
	stays := map[string]string{} // a UNIQUE constraint with other columns is made as one again
	for i, ix := range old.Indexes {
		if nx, ok := newIx[ix.Name]; !ix.Primary && (!ok || !indexEqual(ix, nx) || new.Exact && ix.Constraint == "" && clustered(ix) != clustered(nx)) {
			if ix.Constraint != "" { // its index goes with it, and only so
				if s.E.FixedConstraints {
					return nil, fixed("the unique constraints")
				}
				alter("DROP CONSTRAINT " + s.q(ix.Name))
				undo("ALTER TABLE " + tbl + " ADD " + s.uniqueSQL(was.Indexes[i]))
				if dropped[ix.Name], gone[ix.Name] = true, true; ok && nx.Unique && nx.Condition == "" {
					stays[ix.Name] = ix.Constraint
				}
				continue
			}
			add(dropIndex(ix.Name))
			if text, err := s.indexSQL(was, was.Indexes[i]); err == nil {
				undo(text)
			}
			dropped[ix.Name], gone[ix.Name] = true, true
		}
	}

	for _, c := range old.Columns {
		if !kept[c.Name] {
			alter("DROP COLUMN " + s.q(c.Name))
		}
	}
	renameColumn := func(from, to string) string {
		if s.E.RenameColumn != nil {
			return s.E.RenameColumn(tbl, ref, from, to)
		}
		return "ALTER TABLE " + tbl + " RENAME COLUMN " + s.q(from) + " TO " + s.q(to)
	}
	for _, r := range db.RenameOrder(new) {
		add(renameColumn(r[0], r[1]))
		undo(renameColumn(r[1], r[0]))
	}
	addKW := s.E.AddColumn
	if addKW == "" {
		addKW = "ADD COLUMN"
	}
	var changes []ColumnChange
	for _, c := range new.Columns {
		if c.OrigName == "" {
			if strings.TrimSpace(c.Name) == "" || strings.TrimSpace(c.Type) == "" {
				return nil, fmt.Errorf("column %q needs a name and a type", c.Name)
			}
			alter(addKW + " " + s.columnSQL(c))
			continue
		}
		oc := oldCols[c.OrigName]
		fixedExtra := s.E.FixedExtra
		if fixedExtra == nil {
			fixedExtra = strings.TrimSpace
		}
		if !strings.EqualFold(fixedExtra(oc.Extra), fixedExtra(c.Extra)) {
			return nil, fmt.Errorf("column %q: editing identity/generated attributes is not supported", c.Name)
		}
		if !ColumnChanged(oc, c) && (s.E.FixedExtra == nil || strings.TrimSpace(oc.Extra) == strings.TrimSpace(c.Extra)) {
			continue
		}
		if s.E.ModifyColumns != nil {
			changes = append(changes, ColumnChange{oc, c})
			continue
		}
		if s.E.ModifyColumn == nil {
			return nil, fmt.Errorf("%s cannot change the type, NULL or default of an existing column (%q): add a new column and copy the values", s.E.Label, c.Name)
		}
		oc.Name = c.Name // the rename already ran
		texts, err := s.E.ModifyColumn(tbl, oc, c)
		if err != nil {
			return nil, err
		}
		for _, t := range texts {
			add(t)
		}
	}

	if len(changes) > 0 {
		texts, err := s.E.ModifyColumns(s, tbl, ref, changes, func(col string) string { return cmp.Or(renamed[col], col) }, gone)
		if err != nil {
			return nil, err
		}
		out = append(out, stmts(texts...)...)
	}

	if pkChanged && len(newPK) > 0 {
		named := "" // so that a down script knows it
		if new.Exact && s.E.KeySQL != nil {
			named = s.keyNamed(new, true)
		}
		alter("ADD " + named + s.primaryKey(new, newPK))
		if s.E.DropPK != nil {
			if clause, err := s.E.DropPK(old); err == nil {
				undo("ALTER TABLE " + tbl + " " + clause)
			}
		}
	}
	oldIx := map[string]bool{}
	for _, ix := range old.Indexes {
		oldIx[ix.Name] = !dropped[ix.Name]
	}
	cur := &db.TableDef{Schema: old.Schema, Name: old.Name, Columns: new.Columns} // still under the old name
	for _, ix := range new.Indexes {
		if !ix.Primary && !(ix.Name != "" && oldIx[ix.Name]) {
			if ix.Constraint = cmp.Or(ix.Constraint, stays[ix.Name]); ix.Constraint != "" {
				if s.E.FixedConstraints {
					return nil, fixed("the unique constraints")
				}
				alter("ADD " + s.uniqueSQL(ix))
				undo("ALTER TABLE " + tbl + " DROP CONSTRAINT " + s.q(ix.Name))
				continue
			}
			text, err := s.indexSQL(cur, ix)
			if err != nil {
				return nil, err
			}
			add(text)
			undo(dropIndex(ix.Name))
		}
	}
	for _, c := range new.Checks {
		if new.Exact && !slices.Contains(old.Checks, c) {
			alter("ADD " + s.checkSQL(c))
			undo("ALTER TABLE " + tbl + " DROP CONSTRAINT " + s.q(c.Name))
		}
	}
	oldFK := map[string]db.ForeignKey{}
	for _, fk := range old.ForeignKeys {
		oldFK[fk.Name] = fk
	}
	for _, fk := range new.ForeignKeys {
		if of, ok := oldFK[fk.Name]; !ok || fk.Name == "" || !fkEqual(of, fk) {
			if s.E.FixedConstraints {
				return nil, fixed("the foreign keys")
			}
			alter("ADD " + s.fkSQL(fk))
			if fk.Name != "" {
				undo("ALTER TABLE " + tbl + " DROP CONSTRAINT " + s.q(fk.Name))
			}
		}
	}
	if new.Name != old.Name {
		add(s.renameTable(tbl, ref, new.Name))
	}
	return out, nil
}
