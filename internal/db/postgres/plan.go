package postgres

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"manydb/internal/db"
)

var ident = db.PG.Quote

func qname(schema, name string) string {
	return db.PG.QualifiedName(db.ObjRef{Schema: schema, Name: name})
}

func stmt(text string) db.Statement { return db.Statement{Text: text} }

func opt(opts map[string]string, key string) bool {
	switch strings.ToLower(opts[key]) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func kindWord(k db.Kind) (string, error) {
	switch k {
	case db.KindTable, "":
		return "TABLE", nil
	case db.KindView:
		return "VIEW", nil
	case db.KindMatView:
		return "MATERIALIZED VIEW", nil
	case db.KindFunction:
		return "FUNCTION", nil
	case db.KindProcedure:
		return "PROCEDURE", nil
	case db.KindSequence:
		return "SEQUENCE", nil
	case db.KindType:
		return "TYPE", nil
	}
	return "", fmt.Errorf("unsupported object kind %q", k)
}

// PlanAdminMany is db.ManyPlanner: CockroachDB empties several tables in one statement (see crdbTruncate).
func (s *session) PlanAdminMany(op db.AdminOp, refs []db.ObjRef, opts map[string]string) ([]db.Statement, error) {
	if !s.crdb || op != db.OpTruncate || len(refs) < 2 {
		return db.PlanEach(s, op, refs, opts)
	}
	var tables []db.ObjRef
	for _, ref := range refs {
		ref = s.ref(ref)
		if word, err := kindWord(ref.Kind); err != nil {
			return nil, err
		} else if word != "TABLE" {
			return nil, fmt.Errorf("cannot truncate a %s", strings.ToLower(word))
		}
		if ref = (db.ObjRef{Schema: ref.Schema, Name: ref.Name, Kind: db.KindTable}); !slices.Contains(tables, ref) {
			tables = append(tables, ref)
		}
	}
	return s.crdbTruncate(tables, opts)
}

func (s *session) PlanAdmin(op db.AdminOp, ref db.ObjRef, opts map[string]string) ([]db.Statement, error) {
	newName := strings.TrimSpace(opts["new_name"])
	if !s.crdb {
		names := []string{newName}
		if op == db.OpCreateDatabase || op == db.OpCreateSchema {
			names = append(names, ref.Name, ref.Schema)
		}
		if err := db.CheckNames("postgres", names...); err != nil {
			return nil, err
		}
	}
	switch op {
	case db.OpCreateDatabase:
		if s.crdb {
			return []db.Statement{crdbCreateDatabase(ref.Name, opts)}, nil
		}
		t := "CREATE DATABASE " + ident(ref.Name)
		if enc := opts["encoding"]; enc != "" {
			t += " ENCODING " + lit(enc)
		}
		if col := opts["collation"]; col != "" {
			t += " LC_COLLATE " + lit(col) + " LC_CTYPE " + lit(col)
		}
		if opts["encoding"] != "" || opts["collation"] != "" {
			t += " TEMPLATE template0" // template1's encoding/locale would otherwise have to match
		}
		return []db.Statement{stmt(t)}, nil
	case db.OpDropDatabase:
		return []db.Statement{stmt("DROP DATABASE " + ident(ref.Name))}, nil
	case db.OpCreateSchema, db.OpDropSchema:
		name := ref.Schema
		if name == "" {
			name = ref.Name
		}
		if name == "" {
			return nil, errors.New("schema name is required")
		}
		if op == db.OpCreateSchema {
			return []db.Statement{stmt("CREATE SCHEMA " + ident(name))}, nil
		}
		t := "DROP SCHEMA " + ident(name)
		if opt(opts, "cascade") {
			t += " CASCADE"
		}
		return []db.Statement{stmt(t)}, nil
	case db.OpRenameDatabase:
		if newName == "" {
			return nil, errors.New("rename database: new_name is required")
		}
		return []db.Statement{stmt("ALTER DATABASE " + ident(ref.Name) + " RENAME TO " + ident(newName))}, nil
	}
	ref = s.ref(ref)
	word, err := kindWord(ref.Kind)
	if err != nil {
		return nil, err
	}
	qn := db.PG.QualifiedName(ref) + ref.Args
	switch op {
	case db.OpDropObject:
		t := "DROP " + word + " " + qn
		if opt(opts, "cascade") {
			t += " CASCADE"
		}
		return []db.Statement{stmt(t)}, nil
	case db.OpTruncate:
		if word != "TABLE" {
			return nil, fmt.Errorf("cannot truncate a %s", strings.ToLower(word))
		}
		if s.crdb {
			return s.crdbTruncate([]db.ObjRef{ref}, opts)
		}
		t := "TRUNCATE TABLE " + qn
		if opt(opts, "restart_identity") {
			t += " RESTART IDENTITY"
		}
		if !opt(opts, "cascade") {
			return []db.Statement{stmt(t)}, nil
		}
		st := stmt(t + " CASCADE")
		if s.p() != nil { // no connection: a unit test
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			more, alone, err := s.referring(ctx, qn)
			if err != nil {
				return nil, err
			}
			if len(more) > 0 {
				st.Empties = s.withRows(more, alone)
				st.Text += db.Remark("also empties " + strings.Join(st.Empties, ", "))
			}
		}
		return []db.Statement{st}, nil
	case db.OpClone:
		if word != "TABLE" || newName == "" {
			return nil, errors.New("clone: needs a table and new_name")
		}
		return s.cloneTable(ref, qn, newName, opt(opts, "with_data"))
	case db.OpRenameObject:
		if newName == "" {
			return nil, errors.New("rename: new_name is required")
		}
		return []db.Statement{stmt("ALTER " + word + " " + qn + " RENAME TO " + ident(newName))}, nil
	}
	return nil, fmt.Errorf("unsupported operation %q", op)
}

// referring lists the tables that TRUNCATE ... CASCADE of rel empties besides it: those that inherit from it, those with a foreign key
// to one of these, those with one to those, and so on. A partition is not named next to the table it is part of. The key that points
// at a partition of the referenced table stands for one at the whole (conparentid, since PostgreSQL 11): the server goes up to that and
// empties every partition that has it. alone are those with rows of their own in tables that inherit from them, which stay.
func (s *session) referring(ctx context.Context, rel string) (out []db.ObjRef, alone map[db.ObjRef]bool, err error) {
	alone = map[db.ObjRef]bool{}
	err = s.query(ctx, `WITH RECURSIVE own (oid) AS (SELECT $1::regclass::oid UNION SELECT i.inhrelid FROM pg_inherits i JOIN own ON i.inhparent = own.oid),
		t (oid, emptied) AS (SELECT oid, true FROM own UNION SELECT x.oid, x.emptied FROM t JOIN pg_constraint k ON k.confrelid = t.oid AND k.contype = 'f' CROSS JOIN LATERAL
			(SELECT k.conrelid, true UNION ALL SELECT up.confrelid, false FROM pg_constraint up WHERE up.oid = (row_to_json(k)->>'conparentid')::oid) x (oid, emptied))
		SELECT n.nspname::text, c.relname::text, c.relkind <> 'p' AND c.relhassubclass FROM t JOIN pg_class c ON c.oid = t.oid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE t.emptied AND t.oid <> $1::regclass::oid AND NOT EXISTS (SELECT 1 FROM pg_inherits i JOIN pg_class w ON w.oid = i.inhparent AND w.relkind = 'p' JOIN t whole ON whole.oid = w.oid AND whole.emptied
			WHERE i.inhrelid = t.oid) ORDER BY 1, 2`, []any{rel}, func(r pgx.Rows) error {
		o, own := db.ObjRef{Kind: db.KindTable}, false
		err := r.Scan(&o.Schema, &o.Name, &own)
		out, alone[o] = append(out, o), own
		return err
	})
	if err != nil {
		return nil, nil, fmt.Errorf("tables that refer to %s: %w", rel, err)
	}
	return out, alone, nil
}

// copyRows is the INSERT that copies every row of ref (qn) into its clone nq. Generated columns are left out: the
// clone computes them again, and an INSERT cannot set them. A NOT VISIBLE column of CockroachDB has to be named.
func (s *session) copyRows(ref db.ObjRef, qn, nq string) (string, error) {
	into, from := "", "*"
	if s.p() != nil { // no connection (unit tests): copy everything
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cols, err := s.columns(ctx, ref)
		if err != nil {
			return "", err
		}
		var names []string
		for _, c := range cols {
			if !c.Generated() {
				names = append(names, c.Name)
			}
		}
		if len(names) == 0 && len(cols) > 0 {
			return "", errors.New("clone: the table has no copyable columns")
		}
		if len(names) < len(cols) || slices.ContainsFunc(cols, func(c db.Column) bool { return c.Invisible }) {
			from = quoteList(names)
			into = " (" + from + ")"
		}
	}
	return "INSERT INTO " + nq + into + " OVERRIDING SYSTEM VALUE SELECT " + from + " FROM " + qn, nil
}

func lit(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

func quoteList(cols []string) string {
	qs := make([]string, len(cols))
	for i, c := range cols {
		qs[i] = ident(c)
	}
	return strings.Join(qs, ", ")
}

// columnSQL is a column definition as the table has it (DDL view): a serial column keeps its nextval default.
func columnSQL(c db.Column) string {
	t := ident(c.Name) + " " + collated(c)
	if c.Invisible {
		t += " " + db.NotVisible
	}
	switch {
	case strings.HasPrefix(c.Extra, "GENERATED"): // identity and stored generated columns carry their own clause
		t += " " + c.Extra
	case c.HasDef || c.Default != "":
		t += " DEFAULT " + c.Default
	}
	if !c.Nullable {
		t += " NOT NULL"
	}
	return t
}

// collated is the type of a column with the collation it has instead of the type's own.
func collated(c db.Column) string {
	if c.Props.Collation == "" {
		return c.Type
	}
	return c.Type + " COLLATE " + c.Props.Collation
}

// propsSQL turns the storage, compression and comment of a column from what was says into what c says.
func propsSQL(tbl string, was, c db.ColumnProps, name string) (out []db.Statement) {
	set := "ALTER TABLE " + tbl + " ALTER COLUMN " + ident(name) + " SET "
	if was.Storage != c.Storage && c.Storage != "" {
		out = append(out, stmt(set+"STORAGE "+c.Storage))
	}
	if was.Compression != c.Compression {
		out = append(out, stmt(set+"COMPRESSION "+cmp.Or(c.Compression, "default")))
	}
	if was.Comment != c.Comment {
		text := "NULL"
		if c.Comment != "" {
			text = lit(c.Comment)
		}
		out = append(out, stmt("COMMENT ON COLUMN "+tbl+"."+ident(name)+" IS "+text))
	}
	return out
}

// newProps are those a column has when it was just made, or its type was just set.
func newProps(c db.Column) db.ColumnProps {
	return db.ColumnProps{Collation: c.Props.Collation, Storage: c.Props.TypeStorage, TypeStorage: c.Props.TypeStorage}
}

var serialTypes = map[string]string{"integer": "serial", "bigint": "bigserial", "smallint": "smallserial", "INT4": "serial4", "INT8": "serial8", "INT2": "serial2"}

// serialOnly refuses a new column that owns its sequence and has a type for which there is no serial: its default would call a
// sequence that is not there.
func serialOnly(cols []db.Column) error {
	for _, c := range cols {
		if c.OrigName == "" && c.Extra == "serial" && serialTypes[c.Type] == "" && nextvalRe.MatchString(strings.TrimSpace(c.Default)) {
			return fmt.Errorf("column %q takes its numbers from a sequence of its own, and there is no serial of the type %s: add it with the type bigint, then change the type", c.Name, c.Type)
		}
	}
	return nil
}

// newColumnSQL is columnSQL for CREATE TABLE / ADD COLUMN planned from a definition (schema diff, designer):
// a serial column is spelled serial again so it gets its own sequence instead of sharing the source's.
func newColumnSQL(c db.Column) string {
	if c.Extra == "serial" {
		if st, ok := serialTypes[c.Type]; ok {
			c.Type, c.Default, c.HasDef = st, "", false
		}
	}
	return columnSQL(c)
}

// setColsRe is how ForeignKeys writes the column list of ON DELETE SET NULL / SET DEFAULT into the options.
var setColsRe = regexp.MustCompile(`ON DELETE COLUMNS ([\d,]+)`)

func fkSQL(fk db.ForeignKey) string {
	t := ""
	if fk.Name != "" {
		t = "CONSTRAINT " + ident(fk.Name) + " "
	}
	t += "FOREIGN KEY (" + quoteList(fk.Columns) + ") REFERENCES " + qname(fk.RefSchema, fk.RefTable) + " (" + quoteList(fk.RefColumns) + ")"
	set := "" // SET NULL (b) leaves the other columns of the key alone
	opts := setColsRe.ReplaceAllStringFunc(fk.Options, func(m string) string {
		var cols []string
		for _, n := range strings.Split(setColsRe.FindStringSubmatch(m)[1], ",") {
			if i, _ := strconv.Atoi(n); i > 0 && i <= len(fk.Columns) {
				cols = append(cols, fk.Columns[i-1])
			}
		}
		if len(cols) > 0 && strings.HasPrefix(fk.OnDelete, "SET ") {
			set = " (" + quoteList(cols) + ")"
		}
		return ""
	})
	rest, full := strings.CutPrefix(strings.TrimSpace(opts), "MATCH FULL")
	if full {
		t += " MATCH FULL"
	}
	if fk.OnUpdate != "" {
		t += " ON UPDATE " + fk.OnUpdate
	}
	if fk.OnDelete != "" {
		t += " ON DELETE " + fk.OnDelete + set
	}
	if rest = strings.TrimSpace(rest); rest != "" {
		t += " " + rest
	}
	return t
}

// indexSQL renders CREATE INDEX; entries that are not table columns are expressions and stay raw.
func indexSQL(t *db.TableDef, ix db.Index) string {
	isCol := map[string]bool{}
	for _, c := range t.Columns {
		isCol[c.Name] = true
	}
	cols := make([]string, len(ix.Columns))
	for i, c := range ix.Columns {
		if cols[i] = c; isCol[c] {
			cols[i] = ident(c)
		} else if base, rest := db.KeyPart(c); isCol[base] { // "city DESC"
			cols[i] = ident(base) + rest
		}
	}
	s := "CREATE "
	if ix.Unique {
		s += "UNIQUE "
	}
	s += "INDEX "
	if ix.Name != "" {
		s += ident(ix.Name) + " "
	}
	s += "ON " + qname(t.Schema, t.Name)
	if ix.Algorithm != "" {
		s += " USING " + ix.Algorithm
	}
	s += " (" + strings.Join(cols, ", ") + ")"
	if ix.Options != "" {
		s += " " + ix.Options
	}
	if ix.Condition != "" {
		s += " WHERE " + ix.Condition
	}
	return s
}

func isColumn(t *db.TableDef, name string) bool {
	return slices.ContainsFunc(t.Columns, func(c db.Column) bool { return c.Name == name })
}

// cutBracket splits s, which starts inside a bracket, at the one that closes it.
func cutBracket(s string) (in, rest string) {
	depth, quote := 1, byte(0)
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'':
			quote = c
		case c == '(':
			depth++
		case c == ')':
			if depth--; depth == 0 {
				return s[:i], strings.TrimSpace(s[i+1:])
			}
		}
	}
	return s, ""
}

// constraintSQL is the constraint that ix stands behind, with the storage parameters that only the index tells.
func constraintSQL(ix db.Index) string {
	if strings.HasPrefix(ix.Constraint, "EXCLUDE ") { // it says them itself
		return ix.Constraint
	}
	head, rest, _ := strings.Cut(ix.Constraint, "(")
	keys, tail := cutBracket(rest)
	out := head + "(" + keys + ")"
	options := ix.Options
	if strings.HasPrefix(options, "INCLUDE (") {
		_, options = cutBracket(options[len("INCLUDE ("):])
	}
	if strings.HasPrefix(tail, "INCLUDE (") {
		in, after := cutBracket(tail[len("INCLUDE ("):])
		out, tail = out+" INCLUDE ("+in+")", after
	}
	for _, x := range []string{strings.TrimSpace(strings.TrimPrefix(options, "NULLS NOT DISTINCT")), tail} {
		if x != "" {
			out += " " + x
		}
	}
	return out
}

// keyIndex is the index of the primary key.
func keyIndex(t *db.TableDef) db.Index {
	for _, ix := range t.Indexes {
		if ix.Primary {
			return ix
		}
	}
	return db.Index{}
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

func (s *session) PlanTable(old, new *db.TableDef) ([]db.Statement, error) {
	if new == nil {
		return nil, errors.New("no table definition")
	}
	n := *new
	if n.Schema == "" {
		n.Schema = s.CurrentSchema()
	}
	if !s.crdb { // CockroachDB has no limit
		if err := db.CheckNames("postgres", db.NewNames(old, new)...); err != nil {
			return nil, err
		}
	}
	n.Columns, n.Settings = crdbVisible(s.fromOther(n.Columns), s.crdb), s.ownSettings(n.Settings)
	if s.crdb {
		n.Indexes = slices.Clone(n.Indexes)
		for i, ix := range n.Indexes {
			if ix.Rule() != "" {
				return nil, fmt.Errorf("its constraint %q is %s in the other schema, which CockroachDB does not have", ix.Name, ix.Constraint)
			}
			n.Indexes[i].Constraint = ""
		}
	}
	if old == nil {
		if s.crdb {
			n.Columns = slices.Clone(n.Columns)
			for i, c := range n.Columns {
				n.Columns[i].Props = db.ColumnProps{Collation: c.Props.Collation}
			}
		}
		_, after, err := planSettings(nil, &n, s.crdb, s.major())
		if err != nil {
			return nil, err
		}
		n.Columns = withOptions(&n, true)
		var pre, own []db.Statement
		for i := range n.Columns {
			if c := &n.Columns[i]; s.crdb {
				if seq := crdbOwnSeq(nil, &n, c); seq != "" {
					pre, own = append(pre, stmt("CREATE SEQUENCE "+seq)), append(own, stmt("ALTER SEQUENCE "+seq+" OWNED BY "+qname(n.Schema, n.Name)+"."+ident(c.Name)))
				}
			}
		}
		out, err := planCreate(&n)
		if err != nil {
			return nil, err
		}
		_, identity, err := replicaByIndex(nil, &n, nil, constraint{})
		return slices.Concat(pre, out, own, after, identity), err
	}
	o := *old
	o.Columns = crdbVisible(o.Columns, s.crdb)
	if o.Schema == "" {
		o.Schema = n.Schema
	}
	if err := partitionStays(&o, &n); err != nil {
		return nil, err
	}
	before, after, err := planSettings(&o, &n, s.crdb, s.major())
	if err != nil {
		return nil, err
	}
	n.Columns = withOptions(&n, false)
	if s.crdb && n.Exact {
		for _, c := range n.Columns {
			if i := slices.IndexFunc(o.Columns, func(oc db.Column) bool { return oc.Name == c.OrigName }); i >= 0 && o.Columns[i].Props.Collation != c.Props.Collation {
				said := func(c db.Column) string { return cmp.Or(c.Props.Collation, "the default") }
				return nil, fmt.Errorf("column %q has the collation %s here and %s in the other schema, which a schema diff does not change on CockroachDB: add a new column and copy the values", c.Name, said(o.Columns[i]), said(c))
			}
		}
	}
	var cons map[string]constraint
	pk := constraint{name: defaultKeyName(o.Name)}
	if o.Offline && !s.crdb {
		var err error
		if cons, pk, err = s.constraintsAfter(&o); err != nil {
			return nil, err
		}
	} else if !o.Offline {
		var err error
		if cons, pk, err = s.constraints(&o); err != nil {
			return nil, err
		}
		if n.Columns, err = s.keepCollations(&o, &n); err != nil {
			return nil, err
		}
	}
	if s.crdb {
		for _, c := range n.Columns {
			if i := slices.IndexFunc(o.Columns, func(oc db.Column) bool { return oc.Name == c.OrigName }); i >= 0 && !strings.EqualFold(strings.TrimSpace(o.Columns[i].Extra), strings.TrimSpace(c.Extra)) {
				return nil, fmt.Errorf("column %q: editing identity/generated attributes is not supported", c.Name)
			}
		}
		return s.crdbPlanAlter(&o, &n, cons, pk, after...)
	}
	out, err := planAlter(&o, &n, cons, pk)
	if err == nil && !o.Offline {
		out, err = s.sayLost(&o, out)
	}
	if err != nil {
		return nil, err
	}
	first, last, err := replicaByIndex(&o, &n, out, pk)
	return slices.Concat(before, first, out, after, last), err
}

// sayLost writes behind each DROP COLUMN what the server drops with it without a word: indexes, also those with the column
// only in an expression or condition, and constraints. What stands in the way of the drop (a view) is the server's to say.
func (s *session) sayLost(old *db.TableDef, plan []db.Statement) ([]db.Statement, error) {
	tbl, by := qname(old.Schema, old.Name), map[string]int{}
	for i, st := range plan {
		if q, ok := strings.CutPrefix(st.Text, "ALTER TABLE "+tbl+" DROP COLUMN "); ok {
			by[q] = i
		}
	}
	if s.p() == nil || len(by) == 0 {
		return plan, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	lost, seen := map[int][]string{}, map[string]bool{}
	err := s.query(ctx, `SELECT a.attname::text, coalesce(con.conname, ic.relname)::text, CASE WHEN con.oid IS NULL THEN 'index ' ELSE 'constraint ' END
		FROM pg_depend d JOIN pg_attribute a ON a.attrelid = d.refobjid AND a.attnum = d.refobjsubid
		LEFT JOIN pg_constraint con ON d.classid = 'pg_constraint'::regclass AND con.oid = d.objid
		LEFT JOIN pg_class ic ON d.classid = 'pg_class'::regclass AND ic.oid = d.objid AND ic.relkind IN ('i', 'I')
		WHERE d.refclassid = 'pg_class'::regclass AND d.refobjid = $1::regclass AND d.deptype = 'a' AND (con.oid IS NOT NULL OR ic.oid IS NOT NULL)
		ORDER BY 3 DESC, 2`, []any{tbl}, func(r pgx.Rows) error {
		var col, name, kind string
		if err := r.Scan(&col, &name, &kind); err != nil {
			return err
		}
		i, ok := by[ident(col)]
		gone := slices.ContainsFunc(plan, func(st db.Statement) bool {
			return st.Text == "DROP INDEX "+qname(old.Schema, name) || st.Text == "ALTER TABLE "+tbl+" DROP CONSTRAINT "+ident(name)
		})
		if ok && !gone && !seen[kind+name] {
			seen[kind+name] = true
			lost[i] = append(lost[i], kind+ident(name))
		}
		return nil
	})
	for i, l := range lost {
		plan[i].Text += db.Remark("the server drops with it: " + strings.Join(l, ", "))
	}
	return plan, err
}

// defaultKeyName is the name ADD PRIMARY KEY gives the constraint: the table's, cut so the whole fits in 63 bytes.
func defaultKeyName(table string) string {
	const room = 63 - len("_pkey")
	if len(table) > room {
		table = strings.ToValidUTF8(table[:room], "")
	}
	return table + "_pkey"
}

// pkName is the name of old's primary key constraint.
func pkName(old *db.TableDef, pk constraint) string {
	name := old.Name + "_pkey"
	for _, ix := range old.Indexes {
		if ix.Primary {
			name = ix.Name
		}
	}
	return cmp.Or(pk.name, name)
}

// constraint is what the server knows about a key beyond its columns: UNIQUE NULLS NOT DISTINCT (a) DEFERRABLE is
// head, columns and tail; def is all of it.
type constraint struct{ name, typ, head, tail, def string }

func (c constraint) sql(cols []string) string {
	return strings.TrimSpace("CONSTRAINT " + ident(c.name) + " " + c.head + " (" + quoteList(cols) + ") " + c.tail)
}

// with is the UNIQUE constraint whose index has these Options. The two write them in another order, and DEFERRABLE is only
// the constraint's.
func (c constraint) with(options string) constraint {
	const nulls = "NULLS NOT DISTINCT"
	deferrable := ""
	if i := strings.Index(c.tail, "DEFERRABLE"); i >= 0 {
		deferrable = c.tail[i:]
	}
	c.head = "UNIQUE"
	if i := strings.Index(options, nulls); i >= 0 {
		c.head += " " + nulls
		options = strings.TrimSpace(options[:i]) + " " + strings.TrimSpace(options[i+len(nulls):])
	}
	c.tail = strings.TrimSpace(strings.TrimSpace(options) + " " + deferrable)
	return c
}

// keepCollations writes the collation of a column behind its new type: ALTER COLUMN TYPE without one resets it.
func (s *session) keepCollations(old, new *db.TableDef) ([]db.Column, error) {
	was := map[string]string{}
	for _, c := range old.Columns {
		was[c.Name] = c.Type
	}
	changed := func(c db.Column) bool {
		return c.OrigName != "" && c.Type != was[c.OrigName] && textTypes.MatchString(c.Type)
	}
	if s.p() == nil || s.crdb || new.Exact || !slices.ContainsFunc(new.Columns, changed) {
		return new.Columns, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	coll, err := s.collations(ctx, qname(old.Schema, old.Name))
	if err != nil {
		return nil, err
	}
	out := slices.Clone(new.Columns)
	for i, c := range out {
		if changed(c) && coll[c.OrigName] != "" {
			out[i].Type += " COLLATE " + coll[c.OrigName]
		}
	}
	return out, nil
}

// textTypes: the types that take a collation, without one of their own.
var textTypes = regexp.MustCompile(`(?i)^\s*(?:text|varchar|character varying|char|character|bpchar|name)\s*(?:\(\s*\d+\s*\))?\s*(?:\[\])*\s*$`)

// collations maps the columns of rel whose collation is not their type's own to it.
func (s *session) collations(ctx context.Context, rel string) (map[string]string, error) {
	out := map[string]string{}
	err := s.query(ctx, `SELECT a.attname::text, quote_ident(n.nspname) || '.' || quote_ident(c.collname) FROM pg_attribute a JOIN pg_type t ON t.oid = a.atttypid
		JOIN pg_collation c ON c.oid = a.attcollation JOIN pg_namespace n ON n.oid = c.collnamespace
		WHERE a.attrelid = $1::regclass AND a.attnum > 0 AND NOT a.attisdropped AND a.attcollation <> t.typcollation`, []any{rel}, func(r pgx.Rows) error {
		var col, name string
		err := r.Scan(&col, &name)
		out[col] = name
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("collations of %s: %w", rel, err)
	}
	return out, nil
}

// constraints maps the indexes behind UNIQUE/EXCLUDE constraints to the constraint and returns the real primary key
// constraint; they are not droppable (or named) the way a plain index is.
func (s *session) constraints(t *db.TableDef) (map[string]constraint, constraint, error) {
	cons, pk := map[string]constraint{}, constraint{}
	if s.p() == nil { // no connection (unit tests): fall back to the default names
		return cons, pk, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := s.query(ctx, `SELECT ic.relname::text, k.conname::text, k.contype::text, pg_get_constraintdef(k.oid) FROM pg_constraint k JOIN pg_class ic ON ic.oid = k.conindid
		WHERE k.conrelid = $1::regclass AND k.contype IN ('p','u','x')`, []any{qname(t.Schema, t.Name)}, func(r pgx.Rows) error {
		var ix, def string
		var con constraint
		if err := r.Scan(&ix, &con.name, &con.typ, &def); err != nil {
			return err
		}
		con.def = def
		if head, rest, ok := strings.Cut(def, "("); ok && con.typ != "x" {
			con.head = strings.TrimSpace(head)
			_, con.tail = cutBracket(rest)
		}
		if con.typ == "p" {
			pk = con
		} else {
			cons[ix] = con
		}
		return nil
	})
	if err != nil {
		return nil, pk, fmt.Errorf("list constraints of %s: %w", t.Name, err)
	}
	return cons, pk, nil
}

// constraintsAfter are the constraints of a table that our own plan from the live table to t has changed: a primary key
// keeps its name and a changed UNIQUE stays a constraint (see planAlter); all else is a plain index, or a key that
// PostgreSQL named.
func (s *session) constraintsAfter(t *db.TableDef) (map[string]constraint, constraint, error) {
	unnamed := constraint{name: defaultKeyName(t.Name)}
	cons, pk, err := s.constraints(t)
	if pe := (*pgconn.PgError)(nil); errors.As(err, &pe) && (pe.Code == "42P01" || pe.Code == "3F000") { // the plan creates it
		return nil, unnamed, nil
	}
	if err != nil {
		return nil, pk, err
	}
	if pk.name == "" {
		pk = unnamed
	}
	stays := map[string]constraint{}
	for _, ix := range t.Indexes {
		if con, ok := cons[ix.Name]; ok && !ix.Primary && con.fits(t, ix) {
			stays[ix.Name] = con
		}
	}
	return stays, pk, nil
}

// fits tells whether the index can still be the one behind a UNIQUE constraint.
func (c constraint) fits(t *db.TableDef, ix db.Index) bool {
	return c.head != "" && ix.Unique && ix.Condition == "" && algo(ix.Algorithm) == "btree" && !slices.ContainsFunc(ix.Columns, func(c string) bool { return !isColumn(t, c) })
}

// partitionStays refuses what PostgreSQL cannot change in a partitioned table or a partition that is there, or only with a
// decision about its rows.
func partitionStays(o, n *db.TableDef) error {
	a, b := o.Partition, n.Partition
	name := qname(o.Schema, o.Name)
	switch {
	case a.By != b.By && a.By == "":
		return fmt.Errorf("it is partitioned by %s in the other schema and an ordinary table here, which PostgreSQL cannot change in place: make a new table and copy the rows", b.By)
	case a.By != b.By && b.By == "":
		return fmt.Errorf("it is partitioned by %s here and an ordinary table in the other schema, which PostgreSQL cannot change in place: make a new table and copy the rows", a.By)
	case a.By != b.By:
		return fmt.Errorf("it is partitioned by %s here and by %s in the other schema, which PostgreSQL cannot change in place: make a new table and copy the rows", a.By, b.By)
	case a.Parent == "" && b.Parent != "":
		return fmt.Errorf("it is a partition of %q in the other schema and a table of its own here: ALTER TABLE %s ATTACH PARTITION %s %s", b.Parent, qname(b.ParentSchema, b.Parent), name, b.Bound)
	case a.Parent != "" && b.Parent == "":
		return fmt.Errorf("it is a partition of %q here and a table of its own in the other schema: ALTER TABLE %s DETACH PARTITION %s", a.Parent, qname(a.ParentSchema, a.Parent), name)
	case a.Parent != b.Parent || a.ParentSchema != b.ParentSchema || a.Bound != b.Bound:
		return fmt.Errorf("it is the partition %s of %q here and %s of %q in the other schema: detach it, move the rows that no longer belong, and attach it again", a.Bound, a.Parent, b.Bound, b.Parent)
	}
	if from, to := parentNames(a.Inherits), parentNames(b.Inherits); !same(from, to) {
		var do []string
		for _, p := range from {
			if !slices.Contains(to, p) {
				do = append(do, "ALTER TABLE "+name+" NO INHERIT "+p)
			}
		}
		for _, p := range to {
			if !slices.Contains(from, p) {
				do = append(do, "ALTER TABLE "+name+" INHERIT "+p)
			}
		}
		if len(do) == 0 {
			do = []string{"take them away with NO INHERIT and add them in that order"}
		}
		said := func(ps []string) string { return cmp.Or(strings.Join(ps, ", "), "no table") }
		return fmt.Errorf("it inherits from %s here and from %s in the other schema: %s", said(from), said(to), strings.Join(do, "; "))
	}
	if len(a.Inherits) > 0 {
		for _, c := range a.Inherited {
			i := slices.IndexFunc(n.Columns, func(x db.Column) bool { return x.OrigName == c })
			if i < 0 || !strings.EqualFold(collated(n.Columns[i]), columnType(o, c)) {
				return fmt.Errorf("column %q comes from %s, whose change is not in this plan", c, strings.Join(parentNames(a.Inherits), ", "))
			}
		}
		for _, c := range b.Inherited {
			if columnType(o, c) == "" {
				return fmt.Errorf("column %q comes from %s, whose change is not in this plan", c, strings.Join(parentNames(a.Inherits), ", "))
			}
		}
	}
	for _, c := range n.Columns {
		i := slices.IndexFunc(o.Columns, func(x db.Column) bool { return x.Name == c.OrigName })
		if a.Parent != "" && (i < 0 || len(n.Columns) != len(o.Columns) || !strings.EqualFold(collated(o.Columns[i]), collated(c))) {
			return fmt.Errorf("its columns are those of %q, whose change is not in this plan", a.Parent)
		}
		if a.By != "" && i >= 0 && !strings.EqualFold(collated(o.Columns[i]), collated(c)) && regexp.MustCompile(`(?:^|\W)`+regexp.QuoteMeta(c.OrigName)+`(?:\W|$)`).MatchString(a.By) {
			return fmt.Errorf("column %q is part of the partition key, and PostgreSQL cannot change its type or collation", c.Name)
		}
	}
	return nil
}

func parentNames(refs []db.ObjRef) []string {
	out := make([]string, len(refs))
	for i, r := range refs {
		out[i] = qname(r.Schema, r.Name)
	}
	return out
}

// columnType is a column's type with its collation, "" for a column that t does not have.
func columnType(t *db.TableDef, name string) string {
	if i := slices.IndexFunc(t.Columns, func(c db.Column) bool { return c.Name == name }); i >= 0 {
		return collated(t.Columns[i])
	}
	return ""
}

func planCreate(t *db.TableDef) ([]db.Statement, error) {
	if strings.TrimSpace(t.Name) == "" || len(t.Columns) == 0 {
		return nil, errors.New("a table needs a name and at least one column")
	}
	by := ""
	if t.Partition.By != "" {
		by = " PARTITION BY " + t.Partition.By
	}
	word, with := createdWith(t)
	if p := t.Partition; p.Foreign {
		return nil, errors.New("it is on a foreign server: create it by hand")
	} else if p.Parent != "" { // the columns and keys come from the table; what is its own is a change of the partition that is there then
		return []db.Statement{stmt("CREATE " + word + "TABLE " + qname(t.Schema, t.Name) + " PARTITION OF " + qname(p.ParentSchema, p.Parent) + " " + p.Bound + by + with)}, nil
	}
	if err := serialOnly(t.Columns); err != nil {
		return nil, err
	}
	var parts []string
	for _, c := range t.Columns {
		if strings.TrimSpace(c.Name) == "" || strings.TrimSpace(c.Type) == "" {
			return nil, fmt.Errorf("column %q needs a name and a type", c.Name)
		}
		if len(t.Partition.Inherits) > 0 && slices.Contains(t.Partition.Inherited, c.Name) { // what it has of its own there is a change of the table that is there then
			continue
		}
		parts = append(parts, "  "+newColumnSQL(c))
	}
	if pk := pkOf(t); len(pk) > 0 {
		if ix := keyIndex(t); ix.Constraint != "" && same(ix.Columns, pk) {
			parts = append(parts, "  "+constraintSQL(ix))
		} else {
			parts = append(parts, "  PRIMARY KEY ("+quoteList(pk)+")")
		}
	}
	var unchecked []db.Statement // CREATE TABLE takes NOT VALID and marks the key or CHECK as checked
	for _, c := range t.Checks {
		if strings.HasSuffix(c.Def, "NOT VALID") {
			unchecked = append(unchecked, stmt("ALTER TABLE "+qname(t.Schema, t.Name)+" ADD "+checkSQL(c)))
			continue
		}
		parts = append(parts, "  "+checkSQL(c))
	}
	for _, fk := range t.ForeignKeys {
		if strings.HasSuffix(fk.Options, "NOT VALID") {
			unchecked = append(unchecked, stmt("ALTER TABLE "+qname(t.Schema, t.Name)+" ADD "+fkSQL(fk)))
			continue
		}
		parts = append(parts, "  "+fkSQL(fk))
	}
	if ps := t.Partition.Inherits; len(ps) > 0 {
		by = " INHERITS (" + strings.Join(parentNames(ps), ", ") + ")" + by
	}
	out := []db.Statement{stmt("CREATE " + word + "TABLE " + qname(t.Schema, t.Name) + " (\n" + strings.Join(parts, ",\n") + "\n)" + by + with)}
	for _, c := range t.Columns {
		if !slices.Contains(t.Partition.Inherited, c.Name) {
			out = append(out, propsSQL(qname(t.Schema, t.Name), newProps(c), c.Props, c.Name)...)
		}
	}
	for _, ix := range t.Indexes {
		if ix.Constraint != "" && !ix.Primary {
			out = append(out, stmt("ALTER TABLE "+qname(t.Schema, t.Name)+" ADD CONSTRAINT "+ident(ix.Name)+" "+constraintSQL(ix)))
		} else if !ix.Primary {
			out = append(out, stmt(indexSQL(t, ix)))
		}
	}
	return append(out, unchecked...), nil
}

func checkSQL(c db.Check) string { return "CONSTRAINT " + ident(c.Name) + " " + c.Def }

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
		action(a.OnUpdate) == action(b.OnUpdate) && action(a.OnDelete) == action(b.OnDelete) && a.Options == b.Options
}

func algo(a string) string {
	if a = strings.ToLower(strings.TrimSpace(a)); a == "" {
		return "btree"
	}
	return a
}

func indexEqual(a, b db.Index) bool {
	return same(a.Columns, b.Columns) && a.Unique == b.Unique && algo(a.Algorithm) == algo(b.Algorithm) &&
		strings.TrimSpace(a.Condition) == strings.TrimSpace(b.Condition) && a.Options == b.Options
}

func defOf(c db.Column) string {
	if c.HasDef || c.Default != "" {
		return strings.TrimSpace(c.Default)
	}
	return ""
}

// identityOf is ALWAYS or BY DEFAULT for an identity column, else "".
func identityOf(c *db.Column) string {
	x, ok := strings.CutPrefix(strings.ToUpper(strings.TrimSpace(c.Extra)), "GENERATED ")
	kind, is := strings.CutSuffix(x, " AS IDENTITY")
	if !ok || !is {
		return ""
	}
	if kind != "ALWAYS" && kind != "BY DEFAULT" {
		return ""
	}
	return kind
}

var nextvalRe = regexp.MustCompile(`^nextval\('((?:[^']|'')+)'::regclass\)$`)

// serialSeq is the sequence that fills a serial column of t, "" when its default does not say. It is always in t's schema.
func serialSeq(t *db.TableDef, c *db.Column) string {
	m := nextvalRe.FindStringSubmatch(strings.TrimSpace(c.Default))
	if c.Extra != "serial" || m == nil {
		return ""
	}
	_, name := db.ParseObject("postgres", strings.ReplaceAll(m[1], "''", "'"))
	return qname(t.Schema, name)
}

// unfill plans the end of what fills oc by itself (an identity, a serial's sequence, a stored expression) where c is filled in
// another way, and leaves in oc what the column is then. It goes before a change of the type, which it can stand in the way of.
func unfill(t *db.TableDef, oc, c *db.Column) ([]db.Statement, error) {
	col := "ALTER TABLE " + qname(t.Schema, t.Name) + " ALTER COLUMN " + ident(c.Name)
	was, isGen := strings.ToUpper(strings.TrimSpace(oc.Extra)), func(x string) bool {
		return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(x)), "GENERATED ALWAYS AS (")
	}
	switch {
	case c.Extra != "" && c.Extra != "serial" && identityOf(c) == "" && !isGen(c.Extra): // typed in the structure editor
		return nil, fmt.Errorf("%q is not an identity: write GENERATED BY DEFAULT AS IDENTITY, GENERATED ALWAYS AS IDENTITY or nothing", c.Extra)
	case c.Extra == "serial" && serialSeq(t, c) == "":
		return nil, fmt.Errorf("the default %s does not name a sequence", c.Default)
	case isGen(c.Extra):
		return nil, errors.New("PostgreSQL cannot change what a generated column is made from, or make one of an existing column")
	case isGen(was) && !strings.HasSuffix(was, " STORED"):
		return nil, errors.New("PostgreSQL cannot turn a virtual generated column into an ordinary one")
	case isGen(was):
		oc.Extra = ""
		return []db.Statement{stmt(col + " DROP EXPRESSION")}, nil // the values stay
	case identityOf(oc) != "" && identityOf(c) == "":
		oc.Extra = ""
		return []db.Statement{stmt(col + " DROP IDENTITY")}, nil
	case was == "SERIAL" && defOf(*oc) != defOf(*c):
		seq := serialSeq(t, oc)
		if seq == "" {
			return nil, fmt.Errorf("the default %s does not name a sequence", oc.Default)
		}
		oc.Extra, oc.Default, oc.HasDef = "", "", false
		return []db.Statement{stmt(col + " DROP DEFAULT"), stmt("DROP SEQUENCE " + seq)}, nil
	}
	return nil, nil
}

// fill plans what makes c fill itself, after its type and NOT NULL are right; done says that there is no default left to set.
// The numbers go on after the largest one in the table.
func fill(t *db.TableDef, oc, c *db.Column) (out []db.Statement, done bool) {
	tbl := qname(t.Schema, t.Name)
	col := "ALTER TABLE " + tbl + " ALTER COLUMN " + ident(c.Name)
	number := stmt("SELECT setval(pg_get_serial_sequence(" + lit(tbl) + ", " + lit(c.Name) + "), greatest(coalesce(max(" + ident(c.Name) + "), 0) + 1, 1), false) FROM " + tbl)
	was, now := identityOf(oc), identityOf(c)
	switch {
	case now != "" && was != "":
		return []db.Statement{stmt(col + " SET GENERATED " + now)}, true
	case now != "":
		if defOf(*oc) != "" {
			out = append(out, stmt(col+" DROP DEFAULT"))
		}
		return append(out, stmt(col+" ADD GENERATED "+now+" AS IDENTITY"), number), true
	case c.Extra == "serial" && defOf(*oc) == defOf(*c): // the default is there, the sequence is not the column's
		return []db.Statement{stmt("ALTER SEQUENCE " + serialSeq(t, c) + " OWNED BY " + tbl + "." + ident(c.Name))}, true
	case c.Extra == "serial":
		seq, as := serialSeq(t, c), ""
		if slices.Contains([]string{"smallint", "integer", "bigint"}, c.Type) {
			as = " AS " + c.Type
		}
		return []db.Statement{stmt("CREATE SEQUENCE " + seq + as + " OWNED BY " + tbl + "." + ident(c.Name)),
			stmt(col + " SET DEFAULT nextval(" + lit(seq) + "::regclass)"), number}, true
	case oc.Extra == "serial": // the same default, from a sequence that is no longer the column's
		return []db.Statement{stmt("ALTER SEQUENCE " + serialSeq(t, oc) + " OWNED BY NONE")}, true
	}
	return nil, false
}

// planAlter orders statements so dependents go first: FKs/PK/indexes drop, columns drop/rename/alter/add,
// then PK/indexes/FKs are added and the table is renamed last (everything before uses the old name).
func planAlter(old, new *db.TableDef, cons map[string]constraint, pkCon constraint) ([]db.Statement, error) {
	old, new = db.FollowRenames(old, new)
	if err := serialOnly(new.Columns); err != nil {
		return nil, err
	}
	var out []db.Statement
	tbl := qname(old.Schema, old.Name)
	alter := func(clause string) { out = append(out, stmt("ALTER TABLE "+tbl+" "+clause)) }

	oldCols := map[string]db.Column{}
	for _, c := range old.Columns {
		oldCols[c.Name] = c
	}
	kept := map[string]bool{}
	renamed := map[string]string{} // old name -> new name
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
	fkNow := map[string]bool{} // foreign keys that only got this new name
	for _, fk := range old.ForeignKeys {
		if nf, ok := newFK[fk.Name]; ok && fkEqual(fk, nf) {
			continue
		} else if !ok {
			i := slices.IndexFunc(new.ForeignKeys, func(n db.ForeignKey) bool {
				if n.Options == "" && !new.Exact {
					n.Options = fk.Options
				}
				return n.Name != "" && !fkNow[n.Name] && !slices.ContainsFunc(old.ForeignKeys, func(o db.ForeignKey) bool { return o.Name == n.Name }) && fkEqual(fk, n)
			})
			if i >= 0 {
				alter("RENAME CONSTRAINT " + ident(fk.Name) + " TO " + ident(new.ForeignKeys[i].Name))
				fkNow[new.ForeignKeys[i].Name] = true
				continue
			}
		}
		alter("DROP CONSTRAINT " + ident(fk.Name))
	}

	for _, c := range old.Checks {
		if new.Exact && !slices.Contains(new.Checks, c) {
			alter("DROP CONSTRAINT " + ident(c.Name))
		}
	}

	if i := slices.IndexFunc(old.Indexes, func(x db.Index) bool { return x.Primary && x.Options != "" }); i >= 0 && pkCon.head != "" {
		pkCon.tail = pkCon.with(old.Indexes[i].Options).tail // INCLUDE under the new names
	}
	oldPK := append([]string(nil), pkOf(old)...)
	for i, c := range oldPK {
		if nn, ok := renamed[c]; ok {
			oldPK[i] = nn
		}
	}
	newPK := pkOf(new)
	pkChanged := !same(oldPK, newPK)
	newKey := db.Index{} // of a schema diff, which knows all of the key
	if new.Exact {
		if oldKey := keyIndex(old); len(newPK) > 0 && same(keyIndex(new).Columns, newPK) {
			newKey = keyIndex(new)
			pkChanged = pkChanged || oldKey.Constraint != "" && newKey.Constraint != "" && (oldKey.Options != newKey.Options || oldKey.Rule() != newKey.Rule())
		}
	}
	if pkChanged && len(oldPK) > 0 {
		alter("DROP CONSTRAINT " + ident(pkName(old, pkCon)))
	}

	newIx := map[string]db.Index{}
	for _, ix := range new.Indexes {
		newIx[ix.Name] = ix
	}
	dropped := map[string]bool{}
	equal, conOf := indexEqual, func(ix db.Index) (constraint, bool) {
		con, ok := cons[ix.Name]
		if !ok && ix.Constraint != "" { // made by our own plan: not on the server yet
			return constraint{name: ix.Name}, true
		}
		return con, ok
	}
	if new.Exact {
		equal = func(a, b db.Index) bool { return indexEqual(a, b) && a.Rule() == b.Rule() }
	}
	ixNow, moved := db.RenamedIndexes(old, new, equal), map[string]bool{}
	for _, ix := range old.Indexes {
		if to, ok := ixNow[ix.Name]; ok {
			if con, ok := conOf(ix); ok {
				alter("RENAME CONSTRAINT " + ident(con.name) + " TO " + ident(to))
			} else {
				out = append(out, stmt("ALTER INDEX "+qname(old.Schema, ix.Name)+" RENAME TO "+ident(to)))
			}
			moved[to] = true
			continue
		}
		if nx, ok := newIx[ix.Name]; !ix.Primary && (!ok || !equal(ix, nx)) {
			if con, isCon := conOf(ix); isCon { // backing index of a UNIQUE/EXCLUDE constraint
				if ok && con.typ == "x" && !new.Exact {
					return nil, fmt.Errorf("index %q belongs to an EXCLUDE constraint: change it in the SQL editor", ix.Name)
				}
				alter("DROP CONSTRAINT " + ident(con.name))
			} else {
				out = append(out, stmt("DROP INDEX "+qname(old.Schema, ix.Name)))
			}
			dropped[ix.Name] = true
		}
	}

	for _, generated := range []bool{true, false} { // they first: the server does not drop a column that one is made from
		for _, c := range old.Columns {
			if !kept[c.Name] && strings.HasPrefix(c.Extra, "GENERATED ALWAYS AS (") == generated {
				alter("DROP COLUMN " + ident(c.Name))
			}
		}
	}
	for _, r := range db.RenameOrder(new) {
		alter("RENAME COLUMN " + ident(r[0]) + " TO " + ident(r[1]))
	}
	for _, c := range new.Columns {
		if c.OrigName == "" {
			if strings.TrimSpace(c.Type) == "" {
				return nil, fmt.Errorf("column %q needs a type", c.Name)
			}
			alter("ADD COLUMN " + newColumnSQL(c))
			out = append(out, propsSQL(tbl, newProps(c), c.Props, c.Name)...)
			continue
		}
		oc, col := oldCols[c.OrigName], ident(c.Name)
		od, nd := defOf(oc), defOf(c)
		extra := !strings.EqualFold(strings.TrimSpace(oc.Extra), strings.TrimSpace(c.Extra))
		if extra {
			sts, err := unfill(old, &oc, &c)
			if err != nil {
				return nil, fmt.Errorf("column %q: %w", c.Name, err)
			}
			out = append(out, sts...)
			od = defOf(oc)
		}
		if retyped := !strings.EqualFold(strings.TrimSpace(oc.Type), strings.TrimSpace(c.Type)); !retyped && new.Exact && oc.Props.Collation != c.Props.Collation {
			alter("ALTER COLUMN " + col + " TYPE " + collated(c))
			oc.Props = db.ColumnProps{Storage: c.Props.TypeStorage, Comment: oc.Props.Comment}
		} else if retyped {
			oc.Props = db.ColumnProps{Storage: c.Props.TypeStorage, Comment: oc.Props.Comment}
			if od != "" && od != nd { // the old default may have no cast to the new type, which fails the whole ALTER
				alter("ALTER COLUMN " + col + " DROP DEFAULT")
				od = ""
			}
			if using, _, _ := strings.Cut(c.Type, " COLLATE "); strings.Contains(c.Extra, " AS (") { // a generated column is computed again; USING is refused there
				alter("ALTER COLUMN " + col + " TYPE " + collated(c))
			} else {
				alter("ALTER COLUMN " + col + " TYPE " + collated(c) + " USING " + col + "::" + using)
			}
		}
		if new.Exact {
			out = append(out, propsSQL(tbl, oc.Props, c.Props, c.Name)...)
		}
		if oc.Nullable != c.Nullable {
			if c.Nullable {
				alter("ALTER COLUMN " + col + " DROP NOT NULL")
			} else {
				alter("ALTER COLUMN " + col + " SET NOT NULL")
			}
		}
		if oc.Invisible != c.Invisible {
			if c.Invisible {
				alter("ALTER COLUMN " + col + " SET " + db.NotVisible)
			} else {
				alter("ALTER COLUMN " + col + " SET VISIBLE")
			}
		}
		if extra {
			sts, done := fill(old, &oc, &c)
			if out = append(out, sts...); done {
				continue
			}
		}
		if od != nd {
			if nd == "" {
				alter("ALTER COLUMN " + col + " DROP DEFAULT")
			} else {
				alter("ALTER COLUMN " + col + " SET DEFAULT " + nd)
			}
		}
	}

	if pkChanged && len(newPK) > 0 {
		if named := len(oldPK) > 0 && pkCon.name != "" && pkCon.name != defaultKeyName(old.Name); newKey.Constraint != "" && named {
			alter("ADD CONSTRAINT " + ident(pkCon.name) + " " + constraintSQL(newKey))
		} else if newKey.Constraint != "" {
			alter("ADD " + constraintSQL(newKey))
		} else if len(oldPK) > 0 && pkCon.head != "" && (pkCon.name != defaultKeyName(old.Name) || pkCon.tail != "") { // its own name, INCLUDE, DEFERRABLE
			alter("ADD " + pkCon.sql(newPK))
		} else {
			alter("ADD PRIMARY KEY (" + quoteList(newPK) + ")")
		}
	}
	oldIx := map[string]bool{}
	for _, ix := range old.Indexes {
		oldIx[ix.Name] = !dropped[ix.Name]
	}
	cur := &db.TableDef{Schema: old.Schema, Name: old.Name, Columns: new.Columns} // still under the old name
	for _, ix := range new.Indexes {
		if ix.Primary || moved[ix.Name] || ix.Name != "" && oldIx[ix.Name] {
			continue
		}
		con, ok := cons[ix.Name]
		if new.Exact { // the other schema says whether it waits
			con.tail = ""
		}
		if new.Exact && ix.Constraint != "" {
			alter("ADD CONSTRAINT " + ident(ix.Name) + " " + constraintSQL(ix))
		} else if ok && con.fits(new, ix) {
			alter("ADD " + con.with(ix.Options).sql(ix.Columns)) // it stays a constraint, which a foreign key or ON CONFLICT may name
		} else {
			out = append(out, stmt(indexSQL(cur, ix)))
		}
	}
	for _, c := range new.Checks {
		if new.Exact && !slices.Contains(old.Checks, c) {
			alter("ADD " + checkSQL(c))
		}
	}
	oldFK := map[string]db.ForeignKey{}
	for _, fk := range old.ForeignKeys {
		oldFK[fk.Name] = fk
	}
	for _, fk := range new.ForeignKeys {
		if fkNow[fk.Name] {
			continue
		}
		if of, ok := oldFK[fk.Name]; !ok || fk.Name == "" || !fkEqual(of, fk) {
			alter("ADD " + fkSQL(fk))
		}
	}
	if new.Name != old.Name {
		alter("RENAME TO " + ident(new.Name))
	}
	return out, nil
}
