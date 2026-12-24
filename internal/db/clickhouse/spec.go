package clickhouse

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"manydb/internal/db"
)

// TableSpec reads what a schema diff compares: the CREATE statement, which has everything system.columns leaves out.
func (s *session) TableSpec(ctx context.Context, ref db.ObjRef) (*db.TableSpec, error) {
	home := s.dbOf(ref)
	rows, err := s.rows(ctx, "SELECT create_table_query, arrayStringConcat(arrayMap(x -> x.2, arrayFilter(x -> x.1 = database, arrayZip(loading_dependencies_database, loading_dependencies_table))), '\n') "+
		"FROM system.tables WHERE database = ? AND name = ?", home, ref.Name)
	if err != nil { // shortcut: a server before 22.x does not say what a table needs
		rows, err = s.rows(ctx, "SELECT create_table_query, '' FROM system.tables WHERE database = ? AND name = ?", home, ref.Name)
	}
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 || str(rows[0][0]) == "" {
		return nil, errors.New("the server does not say how the table is made")
	}
	t := &db.TableSpec{Database: home, Line: str(rows[0][0])}
	if needs := str(rows[0][1]); needs != "" {
		t.Needs = strings.Split(needs, "\n")
	}
	if strings.HasPrefix(t.Line, "CREATE DICTIONARY ") {
		t.Word = "DICTIONARY"
	}
	ddl, err := s.DDL(ctx, ref)
	t.Create = strings.TrimSuffix(ddl, ";")
	return t, err
}

// SchemaRest implements db.SchemaRester: a schema diff names the views that differ. The tables have everything else in their TableSpec.
func (s *session) SchemaRest(ctx context.Context, schema string) (*db.SchemaRest, error) {
	home := s.dbOf(db.ObjRef{Schema: schema})
	rows, err := s.rows(ctx, "SELECT engine, name, create_table_query FROM system.tables WHERE database = ? AND engine IN ('View', 'MaterializedView', 'LiveView', 'WindowView') ORDER BY name", home)
	if err != nil {
		return nil, err
	}
	out := &db.SchemaRest{NotCompared: []string{"passwords in a definition, which ClickHouse does not show", "functions", "users and grants"}}
	for _, r := range rows {
		kind := "views"
		if str(r[0]) != "View" {
			kind = "materialized views"
		}
		out.Objects = append(out.Objects, db.SchemaObject{Kind: kind, Name: str(r[1]), Def: unhome(str(r[2]), home)})
	}
	return out, nil
}

// unhome takes the name of the view's own database out of its text.
func unhome(text, home string) string {
	re := regexp.MustCompile("(^|[^\\w.`])(?:" + regexp.QuoteMeta(home) + "|" + regexp.QuoteMeta(dialect.Quote(home)) + `)\.`)
	var out strings.Builder
	at := 0
	for i := 0; i < len(text); i++ {
		if text[i] == '\'' {
			end := past(text, i)
			out.WriteString(re.ReplaceAllString(text[at:i], "$1") + text[i:end])
			at, i = end, end-1
		} else if text[i] == '`' {
			i = past(text, i) - 1
		}
	}
	return out.String() + re.ReplaceAllString(text[at:], "$1")
}

// past is the place behind what starts at i: a quoted text, everything in a pair of brackets, or one character.
func past(s string, i int) int {
	switch c := s[i]; c {
	case '\'', '`', '"':
		for i++; i < len(s) && s[i] != c; i++ {
			if s[i] == '\\' {
				i++
			}
		}
	case '(', '[', '{':
		for i++; i < len(s) && !strings.ContainsRune(")]}", rune(s[i])); {
			i = past(s, i)
		}
	}
	return min(i+1, len(s))
}

// outer is the first place of word in s from i on, outside of quotes and brackets, or -1.
func outer(s, word string, i int) int {
	for ; i < len(s); i = past(s, i) {
		if strings.HasPrefix(s[i:], word) {
			return i
		}
	}
	return -1
}

// clauses cuts s at the words, which come in this order and may each be missing: what stands before them, then what follows each.
// A word that ends in a quote or bracket is part of its answer from there on.
func clauses(s string, words ...string) []string {
	out := make([]string, len(words)+1)
	last, from := 0, 0
	for i, w := range words {
		at := outer(s, w, from)
		if at < 0 {
			continue
		}
		out[last] = s[from:at]
		last, from = i+1, at+len(strings.TrimRight(w, "'("))
	}
	out[last] = s[from:]
	return out
}

// spec is a CREATE statement taken apart.
type spec struct {
	dictionary bool
	cols       map[string]colSpec
	parts      map[string]string // "INDEX ix", "PROJECTION p", "CONSTRAINT c": the whole text of each
	names      []string          // of parts, in their order
	engine     string            // the engine with its arguments, or the AS f(...) of a table that is made from a function
	partition, primary, order, sample,
	ttl, comment string
	settings map[string]string
}

type colSpec struct {
	name, typ, kind, expr, comment, codec, stats, ttl, settings string
}

var colKinds = []string{"DEFAULT", "MATERIALIZED", "ALIAS", "EPHEMERAL"}

func parseSpec(line string) (*spec, error) {
	open := outer(line, "(", 0)
	if open < 0 || !strings.HasPrefix(line, "CREATE ") {
		return nil, errors.New("its definition cannot be read")
	}
	end := past(line, open)
	t := &spec{dictionary: strings.HasPrefix(line, "CREATE DICTIONARY "), cols: map[string]colSpec{}, parts: map[string]string{}, settings: map[string]string{}}
	for _, item := range splitKey(line[open+1 : end-1]) {
		if item[0] == '`' {
			n := past(item, 0)
			c := parseCol(strings.TrimSpace(item[n:]))
			c.name = unquote(item[:n])
			t.cols[c.name] = c
			continue
		}
		word, rest, _ := strings.Cut(item, " ")
		if !slices.Contains([]string{"INDEX", "PROJECTION", "CONSTRAINT"}, word) || rest == "" {
			return nil, fmt.Errorf("its definition cannot be read: %s", item)
		}
		n := outer(rest, " ", 0)
		if n < 0 {
			n = len(rest)
		}
		name := word + " " + unquote(rest[:n])
		t.parts[name], t.names = item, append(t.names, name)
	}
	c := clauses(line[end:], " PARTITION BY ", " PRIMARY KEY ", " ORDER BY ", " SAMPLE BY ", " TTL ", " SETTINGS ", " COMMENT '")
	t.engine = strings.TrimPrefix(strings.TrimSpace(c[0]), "ENGINE = ")
	t.partition, t.primary, t.order, t.sample, t.ttl, t.comment = c[1], c[2], c[3], c[4], c[5], c[7]
	for _, set := range splitKey(c[6]) {
		k, v, _ := strings.Cut(set, " = ")
		t.settings[k] = v
	}
	return t, nil
}

func parseCol(def string) colSpec {
	n := outer(def, " ", 0)
	if n < 0 {
		return colSpec{typ: def}
	}
	c := clauses(def[n:], " COMMENT '", " CODEC(", " STATISTICS(", " TTL ", " SETTINGS (")
	kind, expr, _ := strings.Cut(strings.TrimSpace(c[0]), " ")
	if kind == "EPHEMERAL" && " "+expr == emptyOf(def[:n]) {
		expr = ""
	}
	return colSpec{typ: def[:n], kind: kind, expr: expr, comment: c[1], codec: c[2], stats: c[3], ttl: c[4], settings: strings.TrimSpace(c[5])}
}

func unquote(name string) string {
	if len(name) < 2 || name[0] != '`' {
		return name
	}
	return strings.NewReplacer("\\\\", "\\", "\\`", "`", "``", "`").Replace(name[1 : len(name)-1])
}

func (c colSpec) sql() string {
	out := dialect.Quote(c.name) + " " + c.typ
	for _, x := range [][2]string{{c.kind, c.expr}, {"COMMENT", c.comment}, {"CODEC", c.codec}, {"STATISTICS", c.stats}, {"TTL", c.ttl}, {"SETTINGS", c.settings}} {
		if x[1] != "" || x[0] == "EPHEMERAL" {
			out += " " + x[0]
			if x[1] != "" && x[0] != "CODEC" && x[0] != "STATISTICS" {
				out += " "
			}
			out += x[1]
		}
	}
	return out
}

func (t *spec) mergeTree() bool {
	name, _, _ := strings.Cut(t.engine, "(")
	return strings.HasSuffix(name, "MergeTree")
}

// keyList is a key without the brackets around it and without the ones of tuple().
func keyList(key string) []string {
	if key == "tuple()" {
		return nil
	}
	if strings.HasPrefix(key, "(") && past(key, 0) == len(key) {
		key = key[1 : len(key)-1]
	}
	return splitKey(key)
}

// primaryKey is the sorting key where the table names no other.
func (t *spec) primaryKey() []string {
	if t.primary != "" {
		return keyList(t.primary)
	}
	return keyList(t.order)
}

// made is what a table is made with once and for all, as SQL; the order can get longer.
func (t *spec) made() string {
	out := t.engine
	for _, c := range [][2]string{{"PARTITION BY", t.partition}, {"PRIMARY KEY", t.primary}, {"ORDER BY", t.order}, {"SAMPLE BY", t.sample}} {
		if c[1] != "" {
			out += " " + c[0] + " " + c[1]
		}
	}
	return out
}

func (t *spec) sameMade(u *spec) bool {
	return t.engine == u.engine && t.partition == u.partition && t.sample == u.sample && slices.Equal(t.primaryKey(), u.primaryKey()) && slices.Equal(keyList(t.order), keyList(u.order))
}

// mentions says whether an expression names the column, or a part of it.
func mentions(expr, col string) bool {
	for i := 0; i < len(expr); {
		switch c := expr[i]; {
		case c == '\'':
			i = past(expr, i)
		case c == '`':
			end := past(expr, i)
			if n := unquote(expr[i:end]); n == col {
				return true
			}
			i = end
		case wordByte(c):
			end := i
			for end < len(expr) && (wordByte(expr[end]) || expr[end] == '.') {
				end++
			}
			if w := expr[i:end]; (w == col || strings.HasPrefix(w, col+".")) && (end == len(expr) || expr[end] != '(') { // not a function
				return true
			}
			i = end
		default:
			i++
		}
	}
	return false
}

func wordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c|0x20 >= 'a' && c|0x20 <= 'z' || c >= 0x80
}

var (
	engineArgs = regexp.MustCompile(`\bENGINE = (Distributed|Buffer|Merge|Replicated\w*MergeTree)\(`)
	dictSource = regexp.MustCompile(`\bSOURCE\(CLICKHOUSE\(`)
	dictHost   = regexp.MustCompile(`\bHOST '([^']*)'`)
)

// rehome makes a definition that was read in one database one for another: where the text names its own database, it names the
// new one. As with a foreign key into its own schema, a table that reads its neighbour goes on reading its neighbour.
func rehome(text, from, to string) string {
	if from == to {
		return text
	}
	was, now := dialect.Literal(from), dialect.Literal(to)
	if m := engineArgs.FindStringSubmatchIndex(text); m != nil {
		end := past(text, m[1]-1) - 1
		args := splitKey(text[m[1]:end])
		at := 0
		if text[m[2]:m[3]] == "Distributed" {
			at = 1
		}
		if at < len(args) {
			if args[at] == was {
				args[at] = now
			} else if strings.HasPrefix(text[m[2]:m[3]], "Replicated") {
				args[at] = strings.ReplaceAll(args[at]+"\x00", "/"+from+"/", "/"+to+"/")
				args[at] = strings.TrimSuffix(strings.ReplaceAll(args[at], "/"+from+"'\x00", "/"+to+"'"), "\x00")
			}
			text = text[:m[1]] + strings.Join(args, ", ") + text[end:]
		}
	}
	if m := dictSource.FindStringIndex(text); m != nil && strings.HasPrefix(text, "CREATE DICTIONARY ") {
		end := past(text, m[1]-1)
		src := text[m[1]:end]
		if h := dictHost.FindStringSubmatch(src); h == nil || slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, h[1]) {
			text = text[:m[1]] + strings.Replace(src, "DB "+was, "DB "+now, 1) + text[end:]
		}
	}
	own := regexp.MustCompile(`(\b(?:dict(?:Get|Has|Is)\w*|joinGet\w*)\(')` + regexp.QuoteMeta(from) + `\.`)
	return own.ReplaceAllString(text, "${1}"+strings.ReplaceAll(to, "$", "$$")+".")
}

const hidden = "[HIDDEN]"

// createSpec is the CREATE of a table as the one it is copied from was written.
func (s *session) createSpec(t *db.TableDef) ([]db.Statement, error) {
	text, err := s.homed(t, "CREATE")
	return stmts(text), err
}

// homed is the CREATE statement of t for the schema that it is in now; verb is CREATE or CREATE OR REPLACE.
func (s *session) homed(t *db.TableDef, verb string) (string, error) {
	home := s.dbOf(db.ObjRef{Schema: t.Schema})
	text := rehome(t.Spec.Create, t.Spec.Database, home)
	if strings.Contains(text, hidden) {
		return "", errors.New("its definition has a password that ClickHouse does not show ([HIDDEN]): create it by hand")
	}
	if m := engineArgs.FindStringSubmatchIndex(text); m != nil && t.Spec.Database != home && strings.HasPrefix(text[m[2]:m[3]], "Replicated") {
		if args := splitKey(text[m[1] : past(text, m[1]-1)-1]); len(args) > 0 && !strings.Contains(args[0], "{uuid}") && strings.Contains(t.Spec.Create, args[0]) {
			return "", fmt.Errorf("it is replicated under %s, where a second table would be one more replica of the first: create it by hand with a path of its own", args[0])
		}
	}
	word := "TABLE"
	if t.Spec.Word != "" {
		word = t.Spec.Word
	}
	head := "CREATE " + word + " "
	if !strings.HasPrefix(text, head) {
		return "", errors.New("its definition cannot be read")
	}
	end := len(head)
	for end < len(text) && text[end] != ' ' && text[end] != '\n' && text[end] != '(' {
		end = past(text, end)
	}
	return verb + " " + word + " " + dialect.QualifiedName(db.ObjRef{Schema: t.Schema, Name: t.Name}) + text[end:], nil
}

// fixedSettings cannot be changed once the table is there; a storage policy only to one that has the old disks too.
var fixedSettings = map[string]bool{"index_granularity": true, "index_granularity_bytes": true, "enable_mixed_granularity_parts": true, "storage_policy": true, "disk": true}

// columnEngines are the engines besides the MergeTree family that take ADD, MODIFY and DROP COLUMN.
var columnEngines = map[string]bool{"Null": true, "Distributed": true, "Buffer": true, "Merge": true, "Memory": true}

// planSpec plans a change from the definitions of both sides. What has no statement is in the error: the whole table, or a
// db.LeftOut with the parts that stay as they are.
func (s *session) planSpec(old, nw *db.TableDef) ([]db.Statement, error) {
	home := s.dbOf(db.ObjRef{Schema: old.Schema})
	was, now := rehome(old.Spec.Line, old.Spec.Database, home), rehome(nw.Spec.Line, nw.Spec.Database, home)
	a, err := parseSpec(was)
	if err != nil {
		return nil, err
	}
	b, err := parseSpec(now)
	if err != nil {
		return nil, err
	}
	body := func(line string) string { return line[outer(line, "(", 0):] }
	if a.dictionary != b.dictionary {
		return nil, errors.New("one side is a dictionary and the other a table: drop it and create it by hand")
	}
	if body(was) == body(now) {
		return nil, nil
	}
	if a.dictionary { // it holds nothing of its own
		text, err := s.homed(nw, "CREATE OR REPLACE")
		if err != nil {
			return nil, err
		}
		return stmts(text), nil
	}
	remade := func() string {
		return fmt.Sprintf("it is %s and would be %s, which ClickHouse cannot change in place: the table has to be made again by hand", a.made(), b.made())
	}
	tree := a.mergeTree() && b.mergeTree()
	if !tree && a.made() != b.made() {
		return nil, errors.New(remade())
	}

	var left db.LeftOut
	kept := func(part string) bool { return old.Keep[part] || nw.Keep[part] }
	leave := func(part, why string) { left = append(left, db.LeftPart{Part: part, Why: why}) }
	longer, shorter, stays := false, false, false
	if tree && !a.sameMade(b) {
		x, y := keyList(a.order), keyList(b.order)
		onlyOrder := a.engine == b.engine && a.partition == b.partition && a.sample == b.sample && slices.Equal(a.primaryKey(), b.primaryKey())
		starts := func(long, short []string) bool {
			return len(long) >= len(short) && slices.Equal(long[:len(short)], short)
		}
		fresh := func(key string) bool { // only a new column without values of its own can go into the key
			c, ok := b.cols[unquote(key)]
			_, there := a.cols[unquote(key)]
			return ok && !there && c.kind == ""
		}
		switch {
		case onlyOrder && starts(x, y):
			shorter = true
		case onlyOrder && starts(y, x) && !slices.ContainsFunc(y[len(x):], func(k string) bool { return !fresh(k) }):
			longer = true
		default:
			if stays = true; !kept("engine") {
				leave("engine", remade())
			}
		}
	}
	is := a // what the server has of a part that stays
	if old.Offline {
		is = b
	}
	base := a
	if stays {
		base = is
	}
	keys := strings.Join([]string{base.partition, base.primary, base.order, base.sample}, " , ")
	isNew := func(expr string) string { // a column that the rows there have no value for
		for _, c := range nw.Columns {
			if _, ok := a.cols[c.Name]; !ok && b.cols[c.Name].expr == "" && mentions(expr, c.Name) {
				return c.Name
			}
		}
		return ""
	}
	ttlStays := tree && a.ttl != b.ttl && kept("TTL")
	if c := isNew(b.ttl); tree && a.ttl != b.ttl && !ttlStays && c != "" {
		ttlStays = true
		leave("TTL", fmt.Sprintf("its TTL is %s and would be %s, by the new column %q: the rows that are there have no value in it, so the server would delete them. Fill the column, then set the TTL by hand", orNone(a.ttl), b.ttl, c))
	}

	// The server deletes what is past a TTL the moment it is set. A diff that is made again after the new column was added would do it.
	expire := db.Remark("the server deletes or moves the rows that are past it")
	if tree && !ttlStays && b.ttl != "" && a.ttl != b.ttl {
		if n, all, ok := s.expired(old, b.ttl, a.ttl); ok && n > 0 && n == all {
			ttlStays = true
			leave("TTL", fmt.Sprintf("its TTL is %s and would be %s, and every row that is there (%d) is past it, so the server would delete them all: set it by hand if that is meant", orNone(a.ttl), b.ttl, all))
		} else if ok && n == 0 {
			expire = "" // nothing goes
		} else if ok {
			expire = db.Remark(fmt.Sprintf("%d of the %d rows are past it now, and the server deletes them", n, all))
		}
	}

	retyped, dropped, fresh, changed := map[string]bool{}, []string{}, false, false
	for _, o := range old.Columns {
		part := "column " + o.Name
		x := a.cols[o.Name]
		y, ok := b.cols[o.Name]
		if kept(part) {
			continue
		}
		if !ok {
			if stays && mentions(keys+" , "+is.engine, o.Name) || ttlStays && mentions(is.ttl, o.Name) {
				leave(part, fmt.Sprintf("column %q stays, because the table still needs it", o.Name))
				continue
			}
			dropped = append(dropped, o.Name)
			continue
		}
		if x.comment = y.comment; x == y {
			continue
		}
		changed = true
		if x.typ != y.typ && mentions(keys, o.Name) && !moreValues(x.typ, y.typ) {
			leave(part, fmt.Sprintf("column %q stays %s and does not become %s, because it is part of a key of the table", o.Name, x.typ, y.typ))
		} else if c := isNew(y.ttl); c != "" && x.ttl != y.ttl {
			leave(part, fmt.Sprintf("column %q is left as it is: its new TTL goes by the new column %q, which the rows that are there have no value in, so the server would empty it", o.Name, c))
		} else if n, all, ok := s.expired(old, y.ttl, x.ttl); ok && n > 0 && n == all {
			leave(part, fmt.Sprintf("column %q is left as it is: its new TTL is %s, and every row that is there (%d) is past it, so the server would empty the column", o.Name, y.ttl, all))
		} else if x.stats != y.stats {
			leave(part, fmt.Sprintf("column %q has other statistics (%s and %s): change them by hand", o.Name, orNone(x.stats), orNone(y.stats)))
		} else if (x.kind == "EPHEMERAL" || y.kind == "EPHEMERAL") && (x.kind != y.kind || x.expr != y.expr || x.typ != y.typ) {
			if user := usedBy(o.Name, a, b); user != "" || mentions(keys+" , "+a.ttl, o.Name) {
				if user == "" {
					user = "a clause of the table"
				}
				leave(part, fmt.Sprintf("column %q is %s and would be %s, for which it has to be dropped and added, and %s uses it: do it by hand", o.Name, x.what(), y.what(), user))
			}
		} else if x.typ != y.typ {
			retyped[o.Name] = true
		}
	}
	for _, c := range nw.Columns {
		if _, ok := a.cols[c.Name]; !ok && !kept("column "+c.Name) {
			fresh = true
		}
	}
	engine, _, _ := strings.Cut(a.engine, "(")
	if !tree && (!maps.Equal(a.parts, b.parts) || a.ttl != b.ttl || (len(dropped) > 0 || fresh || changed) && !columnEngines[engine]) {
		return nil, fmt.Errorf("ClickHouse cannot make this change in a table with the engine %s, only in its comments: the table has to be made again by hand", engine)
	}
	var set, reset []string
	for _, k := range slices.Sorted(maps.Keys(b.settings)) {
		if a.settings[k] != b.settings[k] {
			set = append(set, k)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(a.settings)) {
		if _, ok := b.settings[k]; !ok {
			reset = append(reset, k)
		}
	}
	for _, list := range []*[]string{&set, &reset} {
		*list = slices.DeleteFunc(*list, func(k string) bool {
			if tree && !fixedSettings[k] {
				return false
			}
			if part := "setting " + k; !kept(part) {
				leave(part, fmt.Sprintf("the setting %s is %s and would be %s, which cannot be planned for a table that is there", k, orNone(a.settings[k]), orNone(b.settings[k])))
			}
			return true
		})
	}
	if len(left) > 0 {
		return nil, left
	}

	alter := "ALTER TABLE " + dialect.QualifiedName(db.ObjRef{Schema: old.Schema, Name: old.Name}) + " "
	var out []db.Statement
	add := func(parts ...string) {
		if len(parts) > 0 {
			out = append(out, db.Statement{Text: alter + strings.Join(parts, ", ")})
		}
	}
	if len(set) > 0 { // first: a projection may need one of them
		for i, k := range set {
			set[i] = k + " = " + b.settings[k]
		}
		add("MODIFY SETTING " + strings.Join(set, ", "))
	}
	if shorter {
		add("MODIFY ORDER BY " + b.order)
	}
	moving := append(slices.Clone(dropped), slices.Collect(maps.Keys(retyped))...) // columns that nothing may hold on to
	held := func(expr string) bool {
		return slices.ContainsFunc(moving, func(c string) bool { return mentions(expr, c) })
	}
	var ends []string
	again := map[string]bool{}
	for _, n := range a.names {
		if a.parts[n] != b.parts[n] || !strings.HasPrefix(n, "CONSTRAINT ") && held(a.parts[n]) {
			kind, name, _ := strings.Cut(n, " ")
			ends, again[n] = append(ends, "DROP "+kind+" "+dialect.Quote(name)), true
		}
	}
	add(ends...)
	if ttlStays {
		b.ttl = a.ttl
	}
	if a.ttl != "" && a.ttl != b.ttl && (b.ttl == "" || held(a.ttl)) {
		add("REMOVE TTL")
	}

	// Columns: the new ones, then the changed ones, whose expressions may name them, then away with those that nothing names now.
	place := func(cur []string, i int) (string, []string) { // of nw.Columns[i], which is not in cur
		name := nw.Columns[i].Name
		if i == 0 {
			return " FIRST", append([]string{name}, cur...)
		}
		prev := nw.Columns[i-1].Name
		at := slices.Index(cur, prev) + 1
		if at == len(cur) {
			return "", append(cur, name)
		}
		return " AFTER " + dialect.Quote(prev), slices.Insert(cur, at, name)
	}
	var cur, adds []string
	for _, c := range old.Columns {
		cur = append(cur, c.Name)
	}
	for i, c := range nw.Columns {
		if _, ok := a.cols[c.Name]; ok {
			continue
		}
		var pos string
		pos, cur = place(cur, i)
		if !kept("column " + c.Name) {
			adds = append(adds, "ADD COLUMN "+b.cols[c.Name].at(pos))
		}
	}
	if longer {
		adds = append(adds, "MODIFY ORDER BY "+b.order)
	}
	add(adds...)
	cur = slices.DeleteFunc(cur, func(n string) bool { _, ok := b.cols[n]; return !ok })
	for i, c := range nw.Columns {
		x, ok := a.cols[c.Name]
		if !ok {
			continue
		}
		y, pos := b.cols[c.Name], ""
		moved := cur[i] != c.Name
		if moved {
			cur = slices.DeleteFunc(cur, func(n string) bool { return n == c.Name })
			pos, cur = place(cur, i)
		}
		if kept("column " + c.Name) {
			said := y.comment
			y = x
			y.comment = said
		}
		if x == y && !moved {
			continue
		}
		name := dialect.Quote(c.Name)
		if (x.kind == "EPHEMERAL" || y.kind == "EPHEMERAL") && (x.kind != y.kind || x.expr != y.expr || x.typ != y.typ) {
			// not MODIFY: from one without an expression, 24.8 writes a definition that it cannot read again
			drop := alter + "DROP COLUMN " + name
			if x.kind != "EPHEMERAL" && x.kind != "ALIAS" {
				drop += db.Remark("the column holds no values any more")
			}
			if pos = " FIRST"; i > 0 {
				pos = " AFTER " + dialect.Quote(nw.Columns[i-1].Name)
			}
			out = append(out, db.Statement{Text: drop})
			add("ADD COLUMN " + y.at(pos))
			continue
		}
		if x == y && x.kind == "EPHEMERAL" {
			add("MODIFY COLUMN " + name + " " + x.typ + pos)
			continue
		}
		modify := func(what string) { add("MODIFY COLUMN " + name + " REMOVE " + what) }
		if x.kind != "" && y.kind == "" {
			modify(x.kind)
			if x.kind == "ALIAS" {
				out[len(out)-1].Text += db.Remark("the rows that are there read an empty value then")
			}
		}
		if x.codec != "" && y.codec == "" {
			modify("CODEC")
		}
		if x.ttl != "" && y.ttl == "" {
			modify("TTL")
		}
		if x.settings != "" && x.settings != y.settings {
			modify("SETTINGS")
			x.settings = ""
		}
		differs := func(p, q string) bool { return q != "" && p != q }
		if moved || x.typ != y.typ || y.kind != "" && (x.kind != y.kind || x.expr != y.expr) || differs(x.codec, y.codec) || differs(x.ttl, y.ttl) || differs(x.settings, y.settings) {
			st := db.Statement{Text: alter + "MODIFY COLUMN " + y.at(pos)}
			if x.typ != y.typ && y.typ != "Nullable("+x.typ+")" && x.kind != "ALIAS" && y.kind != "ALIAS" {
				back := x
				st.Convert = &db.Conversion{Ref: db.ObjRef{Schema: old.Schema, Name: old.Name}, Column: c.Name, Type: y.typ, Undo: []string{alter + "MODIFY COLUMN " + back.sql()}}
				if y.kind != "" && x.kind == "" {
					st.Convert.Undo = append(st.Convert.Undo, alter+"MODIFY COLUMN "+name+" REMOVE "+y.kind)
				}
			}
			if y.kind == "ALIAS" && x.kind != "ALIAS" {
				st.Text += db.Remark("the values that the column has are not read any more, and the next merge removes them")
			}
			if differs(x.ttl, y.ttl) {
				st.Text += db.Remark("the server empties the values that are past the TTL")
			}
			if y.comment != "" {
				x.comment = y.comment
			}
			out = append(out, st)
		}
		if x.comment != y.comment {
			add("COMMENT COLUMN " + name + " " + orEmpty(y.comment))
		}
	}
	if b.ttl != "" && a.ttl != b.ttl {
		add("MODIFY TTL " + b.ttl + expire)
	}
	var drops []string
	for len(dropped) > 0 { // first the ones that no other one's expression names
		i := max(0, slices.IndexFunc(dropped, func(c string) bool {
			return !slices.ContainsFunc(dropped, func(o string) bool { return o != c && mentions(a.cols[o].expr+" , "+a.cols[o].ttl, c) })
		}))
		drops = append(drops, "DROP COLUMN "+dialect.Quote(dropped[i]))
		dropped = slices.Delete(dropped, i, i+1)
	}
	add(drops...)
	for _, n := range b.names {
		if a.parts[n] == b.parts[n] && !again[n] {
			continue
		}
		text := "ADD " + b.parts[n]
		if kind, name, _ := strings.Cut(n, " "); kind != "CONSTRAINT" {
			text += db.Remark("for new rows; those that are there get it with " + alter + "MATERIALIZE " + kind + " " + dialect.Quote(name))
		}
		add(text)
	}
	if len(reset) > 0 {
		add("RESET SETTING " + strings.Join(reset, ", "))
	}
	if a.comment != b.comment {
		add("MODIFY COMMENT " + orEmpty(b.comment))
	}
	return out, nil
}

func orNone(s string) string {
	if s == "" {
		return "not set"
	}
	return s
}

func orEmpty(comment string) string {
	if comment == "" {
		return "''"
	}
	return comment
}

// emptyOf is what the server writes behind EPHEMERAL when it writes a column without an expression again.
func emptyOf(typ string) string { return " defaultValueOfTypeName(" + dialect.Literal(typ) + ")" }

// at is the column with its place. Behind an EPHEMERAL without an expression the parser takes the FIRST or AFTER for one.
func (c colSpec) at(pos string) string {
	if pos != "" && strings.HasSuffix(c.sql(), " EPHEMERAL") {
		return c.sql() + emptyOf(c.typ) + pos
	}
	return c.sql() + pos
}

func (c colSpec) what() string { return strings.TrimSpace(c.typ + " " + c.kind + " " + c.expr) }

// usedBy is another column, an index, a projection or a constraint of either side that names the column, or "".
func usedBy(col string, sides ...*spec) string {
	for _, t := range sides {
		for _, n := range slices.Sorted(maps.Keys(t.cols)) {
			if c := t.cols[n]; n != col && mentions(c.expr+" , "+c.ttl, col) {
				return fmt.Sprintf("column %q", n)
			}
		}
		for _, n := range t.names {
			if mentions(t.parts[n], col) {
				return n
			}
		}
	}
	return ""
}

// moreValues: a key column may get more values of its enum, and no other type.
func moreValues(from, to string) bool {
	x, a, _ := strings.Cut(from, "(")
	y, b, _ := strings.Cut(to, "(")
	if x != y || !strings.HasPrefix(x, "Enum") {
		return false
	}
	has := splitKey(strings.TrimSuffix(b, ")"))
	return !slices.ContainsFunc(splitKey(strings.TrimSuffix(a, ")")), func(v string) bool { return !slices.Contains(has, v) })
}

// expired counts the rows that are past a TTL now, when it is not the one there was; ok is false where it cannot be known: no server, a table that is not there as
// described, a TTL that does more than delete, or a count that takes too long.
func (s *session) expired(t *db.TableDef, ttl, was string) (n, all uint64, ok bool) {
	if s.c() == nil || t.Offline || ttl == "" || ttl == was {
		return 0, 0, false
	}
	var past []string
	for _, e := range splitKey(ttl) {
		if c := clauses(e, " DELETE", " TO DISK ", " TO VOLUME ", " RECOMPRESS ", " GROUP BY ", " WHERE "); c[2]+c[3]+c[4]+c[5]+c[6] == "" {
			past = append(past, "("+c[0]+") <= now()")
		}
	}
	if len(past) == 0 {
		return 0, 0, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	rows, err := s.rows(ctx, "SELECT countIf("+strings.Join(past, " OR ")+"), count() FROM "+dialect.QualifiedName(db.ObjRef{Schema: t.Schema, Name: t.Name}))
	if err != nil || len(rows) != 1 {
		return 0, 0, false
	}
	n, _ = rows[0][0].(uint64)
	all, _ = rows[0][1].(uint64)
	return n, all, true
}
