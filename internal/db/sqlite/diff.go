package sqlite

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// source is what a schema diff plans from: the CREATE TABLE SQLite keeps, then the CREATE INDEX statements. The PRAGMAs lose the
// expression of a generated column or an index, collations, CHECKs, STRICT and WITHOUT ROWID.
func source(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]string, error) {
	res, err := s.Q(ctx, "SELECT sql FROM sqlite_schema WHERE sql IS NOT NULL AND tbl_name = ? AND type IN ('table', 'index') ORDER BY type = 'index', name", ref.Name)
	if err != nil {
		return nil, fmt.Errorf("definition of %s: %w", ref.Name, err)
	}
	out := make([]string, len(res.Rows))
	for i, r := range res.Rows {
		out[i] = sqlbase.Str(r[0])
	}
	return out, nil
}

// rest implements db.SchemaRester. A table's own text (source) holds everything that belongs to it but the triggers.
func rest(ctx context.Context, s *sqlbase.Session, _ string) (*db.SchemaRest, error) {
	res, err := s.Q(ctx, "SELECT type, CASE type WHEN 'trigger' THEN tbl_name ELSE '' END, name, sql FROM sqlite_schema WHERE type IN ('view', 'trigger') ORDER BY type DESC, 2, name")
	if err != nil {
		return nil, fmt.Errorf("views and triggers: %w", err)
	}
	out := &db.SchemaRest{NotCompared: []string{"settings of the file (PRAGMA)"}}
	for _, r := range res.Rows {
		out.Objects = append(out.Objects, db.SchemaObject{Kind: sqlbase.Str(r[0]) + "s", Table: sqlbase.Str(r[1]), Name: sqlbase.Str(r[2]), Def: spelled(tokens(sqlbase.Str(r[3])))})
	}
	return out, nil
}

// table is a definition with its text taken apart.
type table struct {
	*db.TableDef
	body    string // the CREATE TABLE behind the name
	tokens  []token
	cols    []colText
	indexes []indexText
}

type colText struct {
	db.Column
	def string // name, type and constraints as they were written
	t   []token
}

type indexText struct {
	name, body string // body is what follows the table's name
	unique     bool
	key        string // body in one spelling
}

const autoIndex = "sqlite_autoindex_" // the index of a UNIQUE or PRIMARY KEY: it has no statement of its own

func readTable(d *db.TableDef) (*table, error) {
	t := &table{TableDef: d}
	all := tokens(d.Source[0])
	if len(all) > 1 && all[1].is("VIRTUAL") {
		return nil, fmt.Errorf("a virtual table cannot be compared or created by a schema diff: do it by hand, or drop it on one side for the diff")
	}
	if len(all) < 4 || !all[1].is("TABLE") {
		return nil, fmt.Errorf("its definition could not be read: %s", d.Source[0])
	}
	t.body = d.Source[0][all[2].end:]
	t.tokens = tokens(t.body)
	for i, from := 1, 1; i < len(t.tokens); i++ {
		if x := t.tokens[i]; !(x.text == "," && x.depth == 1 || x.text == ")" && x.depth == 0) {
			continue
		}
		item := t.tokens[from:i]
		if len(item) == 0 || slices.ContainsFunc([]string{"CONSTRAINT", "PRIMARY", "UNIQUE", "CHECK", "FOREIGN"}, item[0].is) { // a column of that name is in quotes
			break
		}
		name := bare(item[0].text)
		c := slices.IndexFunc(d.Columns, func(c db.Column) bool { return strings.EqualFold(c.Name, name) })
		if c < 0 {
			return nil, fmt.Errorf("column %q could not be read from its definition: %s", name, d.Source[0])
		}
		t.cols = append(t.cols, colText{d.Columns[c], t.body[item[0].start:item[len(item)-1].end], item})
		if from = i + 1; t.tokens[i].depth == 0 {
			break
		}
	}
	if len(t.cols) != len(d.Columns) {
		return nil, fmt.Errorf("its columns could not be read from its definition: %s", d.Source[0])
	}
	for _, text := range d.Source[1:] {
		x, unique := tokens(text), false // CREATE [UNIQUE] INDEX name ON table (...)
		if len(x) > 1 && x[1].is("UNIQUE") {
			x, unique = x[1:], true
		}
		if len(x) < 6 || !x[1].is("INDEX") || !x[3].is("ON") {
			return nil, fmt.Errorf("the definition of an index could not be read: %s", text)
		}
		name := bare(x[2].text)
		if slices.ContainsFunc(d.Indexes, func(ix db.Index) bool { return ix.Name == name }) { // the caller may have taken it out
			t.indexes = append(t.indexes, indexText{name, text[x[4].end:], unique, spelled(x[5:])})
		}
	}
	return t, nil
}

func (t *table) col(name string) *colText {
	for i := range t.cols {
		if strings.EqualFold(t.cols[i].Name, name) {
			return &t.cols[i]
		}
	}
	return nil
}

func (t *table) index(name string) *indexText {
	for i := range t.indexes {
		if strings.EqualFold(t.indexes[i].name, name) {
			return &t.indexes[i]
		}
	}
	return nil
}

// uniques are the column lists of the UNIQUE constraints.
func (t *table) uniques() (out [][]string) {
	for _, ix := range t.Indexes {
		if ix.Unique && !ix.Primary && strings.HasPrefix(ix.Name, autoIndex) {
			out = append(out, ix.Columns)
		}
	}
	return out
}

func (t *table) hasUnique(cols []string) bool {
	return slices.ContainsFunc(t.uniques(), func(u []string) bool { return sameNames(u, cols) })
}

// uniqueIndex is an index that keeps the rule UNIQUE (cols) and is not in other under its name.
func (t *table) uniqueIndex(cols []string, other *table) *indexText {
	key := "( " + strings.ToLower(strings.Join(cols, " , ")) + " )"
	for i, ix := range t.indexes {
		if ix.unique && ix.key == key && other.index(ix.name) == nil {
			return &t.indexes[i]
		}
	}
	return nil
}

func uniqueName(table string, cols []string) string {
	return "uq_" + table + "_" + strings.Join(cols, "_")
}

func (t *table) keys() []string {
	if len(t.PrimaryKey) > 0 {
		return t.PrimaryKey
	}
	var out []string
	for _, c := range t.Columns {
		if c.PK {
			out = append(out, c.Name)
		}
	}
	return out
}

func sameNames(a, b []string) bool { return slices.EqualFunc(a, b, strings.EqualFold) }

func fkText(fk db.ForeignKey) string {
	return strings.ToLower(strings.Join([]string{strings.Join(fk.Columns, "\x01"), fk.RefTable, strings.Join(fk.RefColumns, "\x01"), fk.OnUpdate, fk.OnDelete}, "\x00"))
}

// bare is a name without its quotes.
func bare(s string) string {
	if len(s) < 2 {
		return s
	}
	switch q := s[:1]; q {
	case `"`, "`", "'":
		return strings.ReplaceAll(s[1:len(s)-1], q+q, q)
	case "[":
		return s[1 : len(s)-1]
	}
	return s
}

// spelled writes tokens in one spelling, so that two texts compare equal when only case, blanks, comments or quotes differ.
func spelled(t []token) string {
	out := make([]string, len(t))
	for i, x := range t {
		if out[i] = x.text; x.text[0] != '\'' {
			out[i] = strings.ToLower(bare(x.text))
		}
	}
	return strings.Join(out, " ")
}

// at is the index of a keyword among the column's own constraints, or -1.
func (c *colText) at(word string) int {
	for i, x := range c.t[1:] {
		if x.depth == 1 && x.is(word) {
			return i + 1
		}
	}
	return -1
}

func (c *colText) collation() string {
	if i := c.at("COLLATE"); i > 0 && i+1 < len(c.t) && !strings.EqualFold(bare(c.t[i+1].text), "BINARY") {
		return strings.ToLower(bare(c.t[i+1].text))
	}
	return ""
}

func (c *colText) expression() string {
	i := c.at("AS")
	if !c.Generated() || i < 0 {
		return ""
	}
	end := i + 1
	for end < len(c.t) && !(c.t[end].text == ")" && c.t[end].depth == 1) {
		end++
	}
	return spelled(c.t[i+1 : end])
}

// withoutUnique is the definition without UNIQUE: ALTER TABLE takes none, an index of its own does the same. ok is false
// when it cannot be cut out.
func (c *colText) withoutUnique() (def string, ok bool) {
	i := c.at("UNIQUE")
	if i < 0 {
		return c.def, true
	}
	if c.at("CONSTRAINT") > 0 || i+1 < len(c.t) && c.t[i+1].is("ON") {
		return "", false
	}
	base := c.t[0].start
	return strings.TrimSpace(c.def[:c.t[i-1].end-base] + c.def[c.t[i].end-base:]), true
}

// addable: ALTER TABLE ... ADD COLUMN takes the column also when the table has rows.
func (c *colText) addable() bool {
	if _, ok := c.withoutUnique(); !ok || c.at("PRIMARY") > 0 || c.at("REFERENCES") > 0 && c.HasDef {
		return false
	}
	if c.Generated() {
		return !strings.HasSuffix(c.Extra, "STORED")
	}
	d := c.at("DEFAULT")
	return d < 0 || c.t[d+1].text != "(" && !strings.HasPrefix(strings.ToUpper(c.t[d+1].text), "CURRENT_")
}

// changed says what of a column differs, "" for nothing.
func changed(a, b *colText) string {
	switch {
	case !strings.EqualFold(strings.Join(strings.Fields(a.Type), " "), strings.Join(strings.Fields(b.Type), " ")):
		return "the type"
	case a.Nullable != b.Nullable:
		return "NOT NULL"
	case strings.TrimSpace(a.Default) != strings.TrimSpace(b.Default):
		return "the default"
	case !strings.EqualFold(a.Extra, b.Extra) || a.expression() != b.expression():
		if a.Generated() || b.Generated() {
			return "the generated value"
		}
		return "AUTOINCREMENT"
	case a.collation() != b.collation():
		return "the collation"
	}
	return ""
}

// rules are what the text says that no field of a TableDef has, apart from the column's own things that changed looks at: each CHECK
// and conflict clause, when a foreign key is checked, and the options behind the table. Those inside of a column that other lacks
// are left out: they come and go with it.
func (t *table) rules(other *table) (checks, clauses []string, options string) {
	in := func(x token) *colText {
		for i := range t.cols {
			if c := &t.cols[i]; x.start >= c.t[0].start && x.end <= c.t[len(c.t)-1].end {
				return c
			}
		}
		return nil
	}
	last := len(t.tokens)
	for i, x := range t.tokens {
		if x.text == ")" && x.depth == 0 {
			last = i
			break
		}
		if c := in(x); x.depth != 1 || i == 0 || c != nil && other.col(c.Name) == nil {
			continue
		}
		switch {
		case x.is("CHECK"):
			end := i + 1
			for end < len(t.tokens) && !(t.tokens[end].text == ")" && t.tokens[end].depth == 1) {
				end++
			}
			checks = append(checks, spelled(t.tokens[i:min(end+1, len(t.tokens))]))
		case x.is("CONFLICT") && i+1 < len(t.tokens):
			clauses = append(clauses, "on conflict "+strings.ToLower(t.tokens[i+1].text))
		case x.is("DEFERRED"):
			clauses = append(clauses, "deferred")
		}
	}
	slices.Sort(checks)
	slices.Sort(clauses)
	if last < len(t.tokens) {
		o := strings.Split(spelled(t.tokens[last+1:]), " , ")
		slices.Sort(o)
		options = strings.Join(o, ", ")
	}
	return checks, clauses, options
}

// remake is the first change from o to n that ALTER TABLE cannot make, "" when it can make them all. altered: o is what an up
// script left behind without making the table again, so its new UNIQUE constraints are indexes with a name.
func remake(o, n *table, altered bool) string {
	for i := range n.cols {
		c := &n.cols[i]
		if was := o.col(c.Name); was == nil {
			if !c.addable() {
				return fmt.Sprintf("add column %q as it is defined", c.Name)
			}
		} else if what := changed(was, c); what != "" {
			return fmt.Sprintf("change %s of column %q", what, c.Name)
		}
	}
	if !sameNames(o.keys(), n.keys()) {
		return "change the primary key"
	}
	var was, is []string
	for _, fk := range o.ForeignKeys {
		was = append(was, fkText(fk))
	}
	for _, fk := range n.ForeignKeys {
		if c := n.col(fk.Columns[0]); len(fk.Columns) == 1 && c != nil && o.col(c.Name) == nil && c.at("REFERENCES") > 0 {
			continue // comes with its column
		}
		is = append(is, fkText(fk))
	}
	slices.Sort(was)
	slices.Sort(is)
	if !slices.Equal(was, is) {
		return "change the foreign keys"
	}
	oc, ol, oo := o.rules(n)
	nc, nl, no := n.rules(o)
	switch {
	case !slices.Equal(oc, nc):
		return "change the CHECK constraints"
	case !altered && !slices.Equal(ol, nl): // a UNIQUE that became an index has none
		return "change ON CONFLICT or DEFERRABLE"
	case oo != no:
		return "change the options of the table (STRICT, WITHOUT ROWID)"
	}
	for _, u := range o.uniques() {
		if !altered && !n.hasUnique(u) && n.uniqueIndex(u, o) == nil {
			return fmt.Sprintf("drop UNIQUE (%s)", strings.Join(u, ", "))
		}
	}
	for i := range o.cols {
		c := &o.cols[i]
		if n.col(c.Name) != nil {
			continue
		}
		used := c.at("PRIMARY") > 0 || c.at("REFERENCES") > 0 || c.at("UNIQUE") > 0 && !altered
		for _, x := range o.tokens { // in a CHECK, a key or the expression of another column: always inside parentheses
			inside := x.start >= c.t[0].start && x.end <= c.t[len(c.t)-1].end
			used = used || !inside && x.depth > 1 && strings.EqualFold(bare(x.text), c.Name)
		}
		if used {
			return fmt.Sprintf("drop column %q, which a key or an expression of the table uses", c.Name)
		}
	}
	return ""
}

// planTable plans a schema diff from the texts of both tables. What ALTER TABLE cannot do is done by SQLite's own recipe: make the
// table under another name, copy the rows, drop the old one and rename the new one.
func planTable(s *sqlbase.Session, old, new *db.TableDef) (out []db.Statement, handled bool, err error) {
	if len(new.Source) == 0 || old != nil && len(old.Source) == 0 {
		return nil, false, nil
	}
	if old != nil && slices.Equal(old.Source, new.Source) && len(old.Indexes) == len(new.Indexes) {
		return nil, true, nil
	}
	n, err := readTable(new)
	if err != nil {
		return nil, true, err
	}
	tbl := dialect.Quote(new.Name)
	add := func(format string, a ...any) { out = append(out, db.Statement{Text: fmt.Sprintf(format, a...)}) }
	createIndex := func(ix indexText) {
		kind := "INDEX"
		if ix.unique {
			kind = "UNIQUE INDEX"
		}
		add("CREATE %s %s ON %s%s", kind, dialect.Quote(ix.name), tbl, ix.body)
	}
	if old == nil {
		add("CREATE TABLE %s%s", tbl, n.body)
		for _, ix := range n.indexes {
			createIndex(ix)
		}
		return out, true, nil
	}
	o, err := readTable(old)
	if err != nil {
		return nil, true, err
	}
	altered := old.Offline && remake(n, o, false) == ""
	if why := remake(o, n, altered); why != "" {
		triggers, err := standsAlone(s, o, n)
		if err != nil {
			return nil, true, fmt.Errorf("SQLite can %s only by making the table again, and %w", why, err)
		}
		copied := db.CopyPrefix + new.Name
		tmp := dialect.Quote(copied)
		create := fmt.Sprintf("CREATE TABLE %s%s", tmp, n.renamedInside(tmp))
		if !old.Offline {
			if there, err := leftover(s, copied, create); err != nil {
				return nil, true, fmt.Errorf("SQLite can %s only by making the table again, and %w", why, err)
			} else if there {
				add("DROP TABLE IF EXISTS %s", tmp)
			}
		}
		add("%s", create)
		var cols []string
		for _, c := range n.cols {
			if was := o.col(c.Name); was != nil && !c.Generated() {
				cols = append(cols, dialect.Quote(c.Name))
			}
		}
		if len(cols) == 0 {
			return nil, true, fmt.Errorf("SQLite can %s only by making the table again, and no column is left to copy the rows with: do it by hand", why)
		}
		list := strings.Join(cols, ", ")
		add("INSERT INTO %s (%s) SELECT %s FROM %s", tmp, list, list, tbl)
		auto := func(c colText) bool { return c.Extra == "AUTOINCREMENT" }
		if slices.ContainsFunc(o.cols, auto) && slices.ContainsFunc(n.cols, auto) { // or the numbers of deleted rows are given out again
			name, was := sqlText(copied), sqlText(old.Name)
			add("DELETE FROM sqlite_sequence WHERE name = %s", name)
			add("INSERT INTO sqlite_sequence (name, seq) SELECT %s, seq FROM sqlite_sequence WHERE name = %s", name, was)
		}
		add("DROP TABLE %s", tbl)
		add("ALTER TABLE %s RENAME TO %s", tmp, tbl)
		for _, ix := range n.indexes {
			createIndex(ix)
		}
		for _, t := range triggers {
			add("%s", t)
		}
		return out, true, nil
	}

	for _, ix := range o.indexes {
		if x := n.index(ix.name); x != nil && x.key == ix.key && x.unique == ix.unique || x == nil && n.keepsAsUnique(ix, o) {
			continue
		}
		add("DROP INDEX %s", dialect.Quote(ix.name))
	}
	for _, u := range o.uniques() {
		if altered && !n.hasUnique(u) && n.uniqueIndex(u, o) == nil {
			add("DROP INDEX %s", dialect.Quote(uniqueName(old.Name, u)))
		}
	}
	for i := range n.cols { // first, or a table could be left without a column
		if c := &n.cols[i]; o.col(c.Name) == nil {
			def, _ := c.withoutUnique()
			add("ALTER TABLE %s ADD COLUMN %s", tbl, dialect.Quote(c.Name)+def[len(c.t[0].text):])
		}
	}
	for _, c := range o.cols {
		if n.col(c.Name) == nil {
			add("ALTER TABLE %s DROP COLUMN %s", tbl, dialect.Quote(c.Name))
		}
	}
	for _, u := range n.uniques() {
		if !o.hasUnique(u) && o.uniqueIndex(u, n) == nil {
			quoted := make([]string, len(u))
			for i, c := range u {
				quoted[i] = dialect.Quote(c)
			}
			add("CREATE UNIQUE INDEX %s ON %s (%s)", dialect.Quote(uniqueName(new.Name, u)), tbl, strings.Join(quoted, ", "))
		}
	}
	for _, ix := range n.indexes {
		if x := o.index(ix.name); x != nil && x.key == ix.key && x.unique == ix.unique || x == nil && o.keepsAsUnique(ix, n) {
			continue
		}
		createIndex(ix)
	}
	return out, true, nil
}

// keepsAsUnique: ix, an index of other only, is the same rule as a UNIQUE constraint that only t has.
func (t *table) keepsAsUnique(ix indexText, other *table) bool {
	return slices.ContainsFunc(t.uniques(), func(u []string) bool {
		x := other.uniqueIndex(u, t)
		return x != nil && x.name == ix.name && !other.hasUnique(u)
	})
}

// leftover reports a copy that a run before made and did not fill: the same definition, and no rows. Anything else under that name
// may be somebody's table, or hold the only copy of the rows, and is not touched.
func leftover(s *sqlbase.Session, name, create string) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := s.Q(ctx, "SELECT name, sql FROM sqlite_schema WHERE name = ? COLLATE NOCASE", name)
	if err != nil {
		return false, fmt.Errorf("whether %q is free could not be read: %w", name, err)
	}
	if len(res.Rows) == 0 {
		return false, nil
	}
	if spelled(tokens(sqlbase.Str(res.Rows[0][1]))) == spelled(tokens(create)) {
		rows, err := s.Q(ctx, "SELECT 1 FROM "+dialect.Quote(sqlbase.Str(res.Rows[0][0]))+" LIMIT 1")
		if err != nil {
			return false, fmt.Errorf("%q could not be read: %w", name, err)
		}
		if len(rows.Rows) == 0 {
			return true, nil
		}
	}
	return false, fmt.Errorf("the name it needs for that, %q, is taken: by what a run that stopped half way left, or by a table of yours. Look at its rows, then drop or rename it by hand", name)
}

func sqlText(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// renamedInside is the body with the table's references to itself under the new name, which the rename turns back: a copy whose
// foreign key points at the old table would lose its rows with it.
func (t *table) renamedInside(name string) string {
	var b strings.Builder
	kept := 0
	for i, x := range t.tokens {
		if !strings.EqualFold(bare(x.text), t.Name) || i == 0 || !(t.tokens[i-1].is("REFERENCES") || i+1 < len(t.tokens) && t.tokens[i+1].text == ".") {
			continue
		}
		b.WriteString(t.body[kept:x.start] + name)
		kept = x.end
	}
	return b.String() + t.body[kept:]
}

// standsAlone answers the table's triggers when it can be dropped and made again: DROP TABLE deletes the rows, which runs the
// ON DELETE of the tables that reference it (foreign keys cannot be turned off inside a transaction), and the rename fails
// while a view or a trigger elsewhere names a table that is not there.
func standsAlone(s *sqlbase.Session, o, n *table) (triggers []string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := s.Q(ctx, `SELECT m.name FROM sqlite_schema m, pragma_foreign_key_list(m.name) f WHERE m.type = 'table' AND f."table" = ? COLLATE NOCASE AND m.name <> ? COLLATE NOCASE LIMIT 1`, o.Name, o.Name)
	if err != nil {
		return nil, fmt.Errorf("the foreign keys to it could not be read: %w", err)
	}
	if len(res.Rows) > 0 {
		return nil, fmt.Errorf("table %q references it, whose rows could go with it: do it by hand with PRAGMA foreign_keys = OFF", sqlbase.Str(res.Rows[0][0]))
	}
	if res, err = s.Q(ctx, "SELECT type, name, tbl_name, sql FROM sqlite_schema WHERE type IN ('view', 'trigger') ORDER BY name"); err != nil {
		return nil, fmt.Errorf("the views and triggers could not be read: %w", err)
	}
	for _, r := range res.Rows {
		kind, name, text := sqlbase.Str(r[0]), sqlbase.Str(r[1]), sqlbase.Str(r[3])
		t := tokens(text)
		names := func(what string) bool {
			return slices.ContainsFunc(t, func(x token) bool { return strings.EqualFold(bare(x.text), what) })
		}
		if kind == "trigger" && strings.EqualFold(sqlbase.Str(r[2]), o.Name) {
			for _, c := range o.cols {
				if n.col(c.Name) == nil && names(c.Name) {
					return nil, fmt.Errorf("its trigger %q uses column %q, which goes: change the trigger first", name, c.Name)
				}
			}
			triggers = append(triggers, text)
			continue
		}
		if names(o.Name) {
			return nil, fmt.Errorf("%s %q uses it: drop that first and create it again afterwards", kind, name)
		}
		if kind == "view" {
			if _, err := s.Q(ctx, "SELECT 1 FROM "+dialect.Quote(name)+" LIMIT 0"); err != nil {
				return nil, fmt.Errorf("no table can be renamed while a view is broken: view %q: %w", name, err)
			}
		}
	}
	return triggers, nil
}
