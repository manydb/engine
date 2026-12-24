package tools

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"manydb/internal/db"
)

// Mark kinds, worst first. They are the words written into the file, so they read on their own.
const (
	LosesData   = "LOSES DATA"
	MayLoseData = "MAY LOSE DATA"
	NotUndone   = "CANNOT BE UNDONE"
	BackEmpty   = "COMES BACK EMPTY"
	MayFail     = "MAY FAIL"
	Note        = "NOTE"
)

// Mark says what a reader must know before running a statement.
type Mark struct {
	Kind string `json:"kind"`
	Text string `json:"text"`
}

// Step is one statement of a schema diff with its marks.
type Step struct {
	db.Statement
	Marks []Mark
}

// want is a mark looking for its statement: the first one that holds clauses[0], else the first with clauses[1], …
type want struct {
	Mark
	clauses []string
}

// mark puts each mark on the statement it is about; a mark whose clause is in no statement is not about this plan.
func (d *differ) mark(steps []Step, wants []want) []Step {
	for _, w := range wants {
	search:
		for _, cl := range w.clauses {
			for i := range steps {
				if strings.Contains(steps[i].Text, cl) {
					steps[i].Marks = append(steps[i].Marks, w.Mark)
					break search
				}
			}
		}
	}
	return steps
}

func (d *differ) other() string {
	if d.down {
		return "up"
	}
	return "down"
}

// numbered: the server fills the column itself.
func numbered(c db.Column) bool {
	x := strings.ToLower(c.Extra + " " + c.Type)
	return strings.Contains(x, "serial") || strings.Contains(x, "identity") || strings.Contains(x, "auto_increment")
}

func computed(c db.Column) bool {
	return strings.HasPrefix(strings.ToUpper(c.Extra), "GENERATED ALWAYS AS (")
}

// unstored: a column of ClickHouse that holds no values. chComputed: one that is written from an expression.
func unstored(c db.Column) bool {
	return strings.HasPrefix(c.Extra, "ALIAS ") || strings.HasPrefix(c.Extra, "EPHEMERAL ")
}

func chComputed(c db.Column) bool { return unstored(c) || strings.HasPrefix(c.Extra, "MATERIALIZED ") }

// alterMarks looks at a table both sides have. sts is its plan, which tells a constraint from a plain index.
func (d *differ) alterMarks(o, t *db.TableDef, sts []db.Statement) []want {
	var out []want
	add := func(kind, text string, clauses ...string) { out = append(out, want{Mark{kind, text}, clauses}) }
	var gone, fresh []db.Column
	for _, c := range o.Columns {
		if column(t, c.Name) == nil {
			gone = append(gone, c)
		}
	}
	for _, c := range t.Columns {
		if column(o, c.Name) == nil {
			fresh = append(fresh, c)
		}
	}
	remade := "DROP TABLE " + d.q(o.Name) // SQLite: the table is copied without the column
	alike := func(cs []db.Column, x db.Column) []db.Column {
		return filter(cs, func(c db.Column) bool { return strings.EqualFold(c.Type, x.Type) && !computed(c) })
	}
	for _, c := range gone {
		drop := "DROP COLUMN " + d.q(c.Name)
		if computed(c) || d.dialect == "clickhouse" && chComputed(c) {
			continue // the server computes it again
		}
		text := fmt.Sprintf("column %q goes with its values; the %s script brings it back empty", c.Name, d.other())
		if d.down {
			text = fmt.Sprintf("column %q goes with the values written since the up script ran", c.Name)
		}
		add(LosesData, text, drop, remade)
		if a := alike(fresh, c); len(a) == 1 && len(alike(gone, c)) == 1 {
			from, to := c.Name, a[0].Name
			add(Note, fmt.Sprintf("a rename looks like a drop and an add: if %q became %q, use RENAME COLUMN in both scripts instead, which keeps the values", from, to), drop, remade)
		}
	}
	for _, c := range fresh {
		adds := []string{"ADD COLUMN " + d.q(c.Name), "ADD " + d.q(c.Name), "INSERT INTO " + d.q(db.CopyPrefix+t.Name), d.q(c.Name)}
		filled := computed(c) || numbered(c) || d.dialect == "clickhouse" // which has an empty value for every type
		if d.down && !computed(c) && !(d.dialect == "clickhouse" && chComputed(c)) {
			text := fmt.Sprintf("column %q comes back without the values the up script dropped", c.Name)
			if numbered(c) {
				text = fmt.Sprintf("column %q comes back with new numbers, not the old ones", c.Name)
			}
			if d.dialect == "postgres" {
				text += ", as the last column"
			}
			add(BackEmpty, text, adds...)
		}
		if !c.Nullable && !filled && !c.HasDef && c.Default == "" {
			text := fmt.Sprintf("column %q is NOT NULL without a default, which is refused when the table has rows", c.Name)
			if d.dialect == "mysql" {
				text = fmt.Sprintf("column %q is NOT NULL without a default: rows already there get 0, '' or a zero date, and strict mode refuses the date", c.Name)
			}
			add(MayFail, text, adds...)
		}
		d.typeMark(t, c, add, adds...)
		d.collationMark(c, add, adds...)
	}
	for _, c := range t.Columns {
		oc := column(o, c.Name)
		if oc == nil {
			continue
		}
		q := d.q(c.Name)
		if !strings.EqualFold(strings.TrimSpace(oc.Type), strings.TrimSpace(c.Type)) {
			clauses := []string{"ALTER COLUMN " + q + " TYPE", "MODIFY COLUMN " + q, "ALTER COLUMN " + q, q}
			if why := narrows(oc.Type, c.Type, d.dialect); why != "" {
				add(MayLoseData, fmt.Sprintf("column %q changes from %s to %s: %s", c.Name, oc.Type, c.Type, why), clauses...)
			}
			d.typeMark(t, c, add, clauses...)
		}
		if oc.Props.Collation != c.Props.Collation {
			if own(c.Props.Collation) && has(t.Indexes, func(ix db.Index) bool { return ix.Unique && slices.Contains(ix.Columns, c.Name) }) { // the built-in ones only sort
				add(MayFail, fmt.Sprintf("column %q is sorted and compared in another way: a unique index on it is refused when two values are the same then", c.Name), "ALTER COLUMN "+q+" TYPE")
			}
			d.collationMark(c, add, "ALTER COLUMN "+q+" TYPE")
		}
		if oc.Nullable && !c.Nullable {
			add(MayFail, fmt.Sprintf("column %q becomes NOT NULL, which is refused while a row holds NULL", c.Name),
				"ALTER COLUMN "+q+" SET NOT NULL", "MODIFY COLUMN "+q, "ALTER COLUMN "+q, q)
		}
	}
	if d.dialect == "clickhouse" {
		add(LosesData, "the server deletes the rows that are past the new TTL", " MODIFY TTL ")
		for _, c := range t.Columns {
			if oc := column(o, c.Name); oc != nil && !unstored(*oc) && unstored(c) {
				add(LosesData, fmt.Sprintf("the values that column %q has are not read any more, and go", c.Name), "MODIFY COLUMN "+d.q(c.Name), "DROP COLUMN "+d.q(c.Name))
			}
		}
	}
	if d.dialect == "mysql" {
		add(MayFail, "the server copies the table into the new partitions, and refuses when a row belongs in none", "\n  PARTITION BY ")
	}
	for _, ix := range o.Indexes {
		drop := "DROP CONSTRAINT " + d.q(ix.Name)
		if ix.Primary || ix.Constraint != "" || d.dialect != "postgres" || d.down || !slices.ContainsFunc(sts, func(s db.Statement) bool { return strings.Contains(s.Text, drop) }) ||
			slices.ContainsFunc(sts, func(s db.Statement) bool { return strings.Contains(s.Text, "ADD CONSTRAINT "+d.q(ix.Name)+" UNIQUE") }) { // changed: it stays a constraint, both ways
			continue
		}
		if ix.Unique {
			add(NotUndone, fmt.Sprintf("unique constraint %q comes back as a unique index: the same rule, but ON CONFLICT ON CONSTRAINT no longer finds it", ix.Name), drop)
		} else {
			add(NotUndone, fmt.Sprintf("exclusion constraint %q comes back as a plain index, which excludes nothing", ix.Name), drop)
		}
	}
	return out
}

// keyMarks covers the rules a changed table gets that its rows may already break.
func (d *differ) keyMarks(o, t *db.TableDef) []want {
	var out []want
	add := func(text string, clauses ...string) { out = append(out, want{Mark{MayFail, text}, clauses}) }
	parts := func(t *db.TableDef) (out []string) { // with the length of each, on MySQL
		for _, ix := range t.Indexes {
			if ix.Primary {
				out = ix.Columns
			}
		}
		return out
	}
	if pk := keyColumns(t); len(pk) > 0 && (!sameList(pk, keyColumns(o)) || d.dialect == "mysql" && !sameList(parts(o), parts(t))) {
		add("the new primary key is refused when rows share it or hold NULL in it", "ADD PRIMARY KEY", " PRIMARY KEY (") // the second: a key that keeps its name
	}
	for _, ix := range t.Indexes {
		if !ix.Primary && !has(o.Indexes, func(x db.Index) bool { return x.Name == ix.Name }) && d.taken(t, ix.Name) {
			add(clash(ix.Name), "INDEX "+d.q(ix.Name), "ADD CONSTRAINT "+d.q(ix.Name)+" ")
		}
		if strings.HasPrefix(ix.Rule(), "EXCLUDE ") && !has(o.Indexes, func(x db.Index) bool { return x.Name == ix.Name && x.Rule() == ix.Rule() }) {
			add(fmt.Sprintf("exclusion constraint %q is refused when two rows conflict", ix.Name), "ADD CONSTRAINT "+d.q(ix.Name)+" EXCLUDE")
			continue
		}
		if ix.Primary || !ix.Unique || has(o.Indexes, func(x db.Index) bool { return x.Name == ix.Name && x.Unique && sameList(x.Columns, ix.Columns) }) {
			continue
		}
		if strings.HasPrefix(ix.Name, "sqlite_autoindex_") { // a UNIQUE constraint: the planner gives the index a name
			add(fmt.Sprintf("UNIQUE (%s) is refused when rows share a value", strings.Join(ix.Columns, ", ")), "CREATE UNIQUE INDEX "+d.q("uq_"+t.Name+"_"+strings.Join(ix.Columns, "_")), "INSERT INTO "+d.q(db.CopyPrefix+t.Name))
			continue
		}
		add(fmt.Sprintf("unique index %q is refused when rows share a value", ix.Name), "UNIQUE INDEX "+d.q(ix.Name), "UNIQUE INDEX "+d.q(t.Schema)+"."+d.q(ix.Name), "ADD CONSTRAINT "+d.q(ix.Name)+" UNIQUE")
	}
	for _, c := range t.Checks {
		if !slices.Contains(o.Checks, c) && !strings.HasSuffix(c.Def, "NOT VALID") && !strings.HasSuffix(c.Def, "NOT ENFORCED") {
			add(fmt.Sprintf("CHECK constraint %q is refused when a row breaks it", c.Name), "ADD CONSTRAINT "+d.q(c.Name)+" CHECK")
		}
	}
	for _, fk := range t.ForeignKeys {
		if findFK(o.ForeignKeys, fk) == nil {
			add(fmt.Sprintf("foreign key %q is refused when a row has no match in %q", fk.Name, fk.RefTable), "ADD CONSTRAINT "+d.q(fk.Name))
		}
	}
	return out
}

func (d *differ) createMarks(t *db.TableDef) []want {
	var out []want
	add := func(kind, text string, clauses ...string) { out = append(out, want{Mark{kind, text}, clauses}) }
	if d.down {
		add(BackEmpty, fmt.Sprintf("table %q comes back without its rows, and without what a schema diff does not make (triggers, policies, grants)", t.Name), "CREATE TABLE")
	}
	for _, ix := range t.Indexes {
		if !ix.Primary && d.taken(t, ix.Name) {
			add(MayFail, clash(ix.Name), "INDEX "+d.q(ix.Name), "ADD CONSTRAINT "+d.q(ix.Name)+" ")
		}
	}
	seen := map[string]bool{}
	for _, c := range t.Columns {
		if !seen[c.Type] {
			d.typeMark(t, c, add, "CREATE TABLE")
		}
		seen[c.Type] = true
		if coll := c.Props.Collation; !seen["\x00"+coll] {
			d.collationMark(c, add, "CREATE TABLE")
			seen["\x00"+coll] = true
		}
	}
	return out
}

// taken: another table that stays holds an index of that name, which PostgreSQL and SQLite allow once per schema.
func (d *differ) taken(self *db.TableDef, index string) bool {
	return (d.dialect == "postgres" || d.dialect == "sqlite") && has(d.from, func(o db.TableDef) bool {
		t := d.new[tableKey(o)]
		holds := func(x db.Index) bool { return x.Name == index }
		return t != nil && tableKey(o) != tableKey(*self) && has(o.Indexes, holds) && has(t.Indexes, holds)
	})
}

func clash(index string) string {
	return fmt.Sprintf("another table that stays already has an index named %q, and the name can be used once per schema", index)
}

// typeMark warns about a PostgreSQL type of the user's own (an enum, a domain) that the changed schema may not have.
func (d *differ) typeMark(t *db.TableDef, c db.Column, add func(kind, text string, clauses ...string), clauses ...string) {
	if d.dialect != "postgres" {
		return
	}
	base := parseType(respell(c.Type, t.Schema, "")).base
	if d.types != nil && respell(c.Type, t.Schema, "") != c.Type { // one of its own schema, which is there, is made here, or leaves the table out
		return
	}
	if builtinPG[base] || d.fromTypes[base] || strings.HasPrefix(base, "pg_catalog.") {
		return
	}
	add(MayFail, fmt.Sprintf("type %s is not built in, and a schema diff creates only the enum types of its own schema: create it first", c.Type), clauses...)
}

func (d *differ) collationMark(c db.Column, add func(kind, text string, clauses ...string), clauses ...string) {
	if own(c.Props.Collation) {
		add(MayFail, fmt.Sprintf("collation %s is not built in, and a schema diff does not create collations: create it first", c.Props.Collation), clauses...)
	}
}

// own says that a PostgreSQL collation is one that somebody made.
func own(collation string) bool {
	return strings.Contains(collation, ".") && !strings.HasPrefix(collation, "pg_catalog.")
}

func (d *differ) dropMarks(t *db.TableDef, added []db.TableDef) []Mark {
	text := fmt.Sprintf("table %q goes with its rows; the %s script brings it back empty", t.Name, d.other())
	if d.down {
		text = fmt.Sprintf("table %q goes with the rows written since the up script ran", t.Name)
	}
	out := []Mark{{LosesData, text}}
	shape := func(t *db.TableDef) string {
		var s []string
		for _, c := range t.Columns {
			s = append(s, c.Name+" "+strings.ToLower(c.Type))
		}
		return strings.Join(s, "\x00")
	}
	if twins := filter(added, func(a db.TableDef) bool { return len(a.Columns) > 0 && shape(&a) == shape(t) }); len(twins) == 1 {
		out = append(out, Mark{Note, fmt.Sprintf("a rename looks like a drop and a create: if %q became %q, use RENAME in both scripts instead, which keeps the rows", t.Name, twins[0].Name)})
	}
	return out
}

var builtinPG = func() map[string]bool {
	m := map[string]bool{}
	for _, t := range strings.Split("smallint,integer,bigint,int,int2,int4,int8,serial,bigserial,smallserial,numeric,decimal,real,double precision,float4,float8,money,text,character varying,varchar,character,char,bpchar,\"char\",name,"+
		"bytea,boolean,bool,date,time without time zone,time with time zone,time,timetz,timestamp without time zone,timestamp with time zone,timestamp,timestamptz,interval,uuid,json,jsonb,jsonpath,xml,inet,cidr,macaddr,macaddr8,"+
		"string,bytes,geometry,geography,box2d,bit,bit varying,varbit,point,line,lseg,box,path,polygon,circle,tsvector,tsquery,oid,regclass,int4range,int8range,numrange,tsrange,tstzrange,daterange,int4multirange,int8multirange,nummultirange,tsmultirange,tstzmultirange,datemultirange", ",") {
		m[t] = true
	}
	return m
}()

// colType is a type taken apart: "timestamp(3) with time zone" is base "timestamp with time zone", args [3].
type colType struct {
	base, collate string
	args          []int
	values        []string // enum / set
	unsigned      bool
	array         string // "[]" per dimension
}

var (
	typeArgsRe = regexp.MustCompile(`\(\s*(-?\d+)\s*(?:,\s*(-?\d+)\s*)?\)`)
	enumRe     = regexp.MustCompile(`(?i)^\s*(enum|set)\s*\((.*)\)`)
	valueRe    = regexp.MustCompile(`'(?:[^']|'')*'`)
	collateRe  = regexp.MustCompile(`(?i)\s+(?:character set \S+\s*)?collate\s+(\S+)`)
)

func parseType(s string) colType {
	var t colType
	s = strings.TrimSpace(s)
	if m := enumRe.FindStringSubmatch(s); m != nil {
		t.base, t.values = strings.ToLower(m[1]), valueRe.FindAllString(m[2], -1)
	}
	if m := collateRe.FindStringSubmatchIndex(s); m != nil {
		t.collate = strings.ToLower(s[m[2]:m[3]])
		s = s[:m[0]] + s[m[1]:]
	}
	if t.base != "" {
		return t
	}
	for strings.HasSuffix(s, "[]") {
		s, t.array = strings.TrimSuffix(s, "[]"), t.array+"[]"
	}
	if m := typeArgsRe.FindStringSubmatchIndex(s); m != nil {
		for _, g := range [][2]int{{m[2], m[3]}, {m[4], m[5]}} {
			if g[0] >= 0 {
				n, _ := strconv.Atoi(s[g[0]:g[1]])
				t.args = append(t.args, n)
			}
		}
		s = s[:m[0]] + s[m[1]:]
	}
	var words []string
	for _, w := range strings.Fields(s) {
		switch strings.ToLower(w) {
		case "unsigned":
			t.unsigned = true
		case "signed", "zerofill":
		default:
			words = append(words, w)
		}
	}
	t.base = strings.Join(words, " ")
	if !strings.Contains(t.base, `"`) {
		t.base = strings.ToLower(t.base)
	}
	if n, ok := typeAlias[t.base]; ok {
		t.base = n
	}
	return t
}

var typeAlias = map[string]string{"int": "integer", "int4": "integer", "int8": "bigint", "int2": "smallint", "varchar": "character varying", "char": "character", "bpchar": "character",
	"decimal": "numeric", "double": "double precision", "float8": "double precision", "float4": "real", "bool": "boolean", "datetime": "timestamp without time zone", "timestamptz": "timestamp with time zone"}

// intDigits are the decimal digits the widest value needs; intRank orders the types.
var (
	intRank   = map[string]int{"tinyint": 1, "smallint": 2, "mediumint": 3, "integer": 4, "bigint": 5}
	intDigits = map[string]int{"tinyint": 3, "smallint": 5, "mediumint": 8, "integer": 10, "bigint": 20}
	textBytes = map[string]int{"tinytext": 255, "text": 65535, "mediumtext": 1<<24 - 1, "longtext": 1<<32 - 1}
	blobBytes = map[string]int{"tinyblob": 255, "blob": 65535, "mediumblob": 1<<24 - 1, "longblob": 1<<32 - 1}
)

const doesNotFit = "values that do not fit are cut, rounded or refused"

// narrows says why a type change can cost data, or "" when every value of from fits in to. It only answers "" for
// changes it knows: an unknown pair is reported.
func narrows(from, to, dialect string) string {
	a, b := parseType(from), parseType(to)
	if a.array != b.array {
		return "an array and a single value do not convert into each other"
	}
	if a.collate != b.collate && dialect == "mysql" {
		cs := func(c string) string { cs, _, _ := strings.Cut(c, "_"); return cs }
		if x := cs(b.collate); x != cs(a.collate) && x != "utf8mb4" {
			return "characters the new character set lacks are lost"
		}
	}
	if len(a.values) > 0 && a.base == b.base {
		var lost []string
		for _, v := range a.values {
			if !slices.Contains(b.values, v) {
				lost = append(lost, v)
			}
		}
		if len(lost) > 0 {
			return "rows with " + strings.Join(lost, ", ") + " lose the value or stop the change"
		}
		return ""
	}
	arg := func(t colType, i, def int) int {
		if i < len(t.args) {
			return t.args[i]
		}
		return def
	}
	char := func(t colType) (chars int, ok bool) { // how many characters fit (-1 = no limit)
		switch t.base {
		case "character varying":
			return arg(t, 0, -1), true
		case "character":
			return arg(t, 0, 1), true
		}
		if n, ok := textBytes[t.base]; ok && dialect == "mysql" {
			return n / 4, true // a utf8mb4 character takes up to 4 bytes
		} else if t.base == "text" {
			return -1, true
		}
		return 0, false
	}
	fits := func(need, room int) string {
		if room < 0 || need >= 0 && need <= room {
			return ""
		}
		return doesNotFit
	}
	ra, rb := intRank[a.base], intRank[b.base]
	toChars, toText := char(b)
	switch {
	case ra > 0 && rb > 0:
		if a.unsigned == b.unsigned && rb >= ra || a.unsigned && !b.unsigned && rb > ra {
			return ""
		}
	case ra > 0 && b.base == "numeric":
		if len(b.args) == 0 || arg(b, 0, 0)-arg(b, 1, 0) >= intDigits[a.base] {
			return ""
		}
	case ra > 0 && b.base == "double precision":
		if ra < 5 {
			return ""
		}
	case ra > 0 && toText:
		return fits(intDigits[a.base]+1, toChars)
	case a.base == "numeric" && b.base == "numeric":
		if len(b.args) == 0 || len(a.args) > 0 && arg(b, 1, 0) >= arg(a, 1, 0) && arg(b, 0, 0)-arg(b, 1, 0) >= arg(a, 0, 0)-arg(a, 1, 0) {
			return ""
		}
	case a.base == "real" && b.base == "double precision":
		return ""
	case toText:
		if n, ok := char(a); ok {
			if _, isText := textBytes[a.base]; isText && dialect == "mysql" && textBytes[b.base] >= textBytes[a.base] {
				return ""
			}
			return fits(n, toChars)
		}
		if len(a.values) > 0 && a.base == "enum" {
			longest := 0
			for _, v := range a.values {
				longest = max(longest, len([]rune(v))-2)
			}
			return fits(longest, toChars)
		}
		if dialect == "postgres" && toChars < 0 && builtinPG[a.base] { // every built-in type has a text form that reads back
			return ""
		}
	case a.base == b.base && (a.base == "varbinary" || a.base == "bit varying"):
		return fits(arg(a, 0, -1), arg(b, 0, -1))
	case blobBytes[a.base] > 0 && blobBytes[b.base] >= blobBytes[a.base]:
		return ""
	case a.base == "varbinary" && blobBytes[b.base] >= arg(a, 0, 1<<31):
		return ""
	case a.base == b.base && strings.HasPrefix(a.base, "time"):
		def := 6
		if dialect == "mysql" {
			def = 0
		}
		return fits(arg(a, 0, def), arg(b, 0, def))
	case a.base == "date" && strings.HasPrefix(b.base, "timestamp"):
		if dialect == "mysql" && strings.EqualFold(strings.TrimSpace(to), "timestamp") {
			return "a TIMESTAMP starts in 1970 and ends in 2038"
		}
		return ""
	case strings.HasPrefix(a.base, "timestamp with") && strings.HasPrefix(b.base, "timestamp with"):
		return "the values are read in the time zone of the session that runs this"
	}
	if a.base == b.base && a.unsigned == b.unsigned && slices.Equal(a.args, b.args) {
		return ""
	}
	return doesNotFit
}

// oneLine keeps a name with a line break in it from ending a comment.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, s)
}
