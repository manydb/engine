package mysql

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"manydb/internal/db"
)

var q = db.MySQL.Quote

func qualified(schema, name string) string {
	return db.MySQL.QualifiedName(db.ObjRef{Schema: schema, Name: name})
}

var kindKeyword = map[db.Kind]string{db.KindTable: "TABLE", db.KindView: "VIEW", db.KindFunction: "FUNCTION", db.KindProcedure: "PROCEDURE", db.KindSequence: "SEQUENCE"}

func (s *session) Script(ctx context.Context, kind db.ScriptKind, ref db.ObjRef) (string, error) {
	name := db.MySQL.QualifiedName(ref)
	switch kind {
	case db.ScriptCreate:
		return s.DDL(ctx, ref)
	case db.ScriptDrop:
		kw, ok := kindKeyword[ref.Kind]
		if !ok {
			return "", fmt.Errorf("cannot drop a %s", ref.Kind)
		}
		return "DROP " + kw + " " + name + ";", nil
	case db.ScriptTruncate:
		return strings.Join(s.emptyTable(ref), ";\n") + ";", nil
	case db.ScriptSelectTop:
		return "SELECT * FROM " + name + " LIMIT 100;", nil
	}
	return "", fmt.Errorf("unknown script kind %q", kind)
}

var identRe = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

func (s *session) PlanAdmin(op db.AdminOp, ref db.ObjRef, opts map[string]string) ([]db.Statement, error) {
	name := db.MySQL.QualifiedName(ref)
	newName := opts["new_name"]
	names := []string{newName}
	if op == db.OpCreateDatabase {
		names = append(names, ref.Name)
	}
	if err := db.CheckNames("mysql", names...); err != nil {
		return nil, err
	}
	switch op {
	case db.OpDropObject:
		kw, ok := kindKeyword[ref.Kind]
		if !ok {
			return nil, fmt.Errorf("cannot drop a %s", ref.Kind)
		}
		if opts["cascade"] == "true" { // the server reads the word and does nothing with it
			return nil, fmt.Errorf("%s has no DROP %s ... CASCADE: drop what depends on it first", s.engine(), kw)
		}
		return stmts("DROP " + kw + " " + name), nil
	case db.OpTruncate:
		if opts["cascade"] == "true" {
			return nil, fmt.Errorf("%s has no TRUNCATE ... CASCADE: empty the child tables first", s.engine())
		}
		return stmts(s.emptyTable(ref)...), nil
	case db.OpClone:
		if ref.Kind != db.KindTable {
			return nil, errors.New("only tables can be cloned")
		}
		if newName == "" {
			return nil, errors.New("clone needs a new name")
		}
		dst := qualified(ref.Schema, newName)
		out := stmts("CREATE TABLE " + dst + " LIKE " + name)
		if opts["with_data"] == "true" {
			cols, err := s.copyColumns(ref)
			if err != nil {
				return nil, err
			}
			ins := "INSERT INTO " + dst + " SELECT * FROM " + name
			if cols != "" {
				ins = "INSERT INTO " + dst + " (" + cols + ") SELECT " + cols + " FROM " + name
			}
			out = append(out, stmts(ins)...)
		}
		return out, nil
	case db.OpRenameObject:
		if ref.Kind != db.KindTable && ref.Kind != db.KindView && ref.Kind != db.KindSequence { // RENAME TABLE also renames a MariaDB sequence
			return nil, fmt.Errorf("%s cannot rename a %s", s.engine(), ref.Kind)
		}
		if newName == "" {
			return nil, errors.New("rename needs a new name")
		}
		return stmts("RENAME TABLE " + name + " TO " + qualified(ref.Schema, newName)), nil
	case db.OpCreateDatabase:
		t := "CREATE DATABASE " + q(ref.Name)
		for _, o := range [][2]string{{"encoding", " CHARACTER SET "}, {"collation", " COLLATE "}} {
			if v := opts[o[0]]; v != "" {
				if !identRe.MatchString(v) {
					return nil, fmt.Errorf("bad %s %q", o[0], v)
				}
				t += o[1] + v
			}
		}
		return stmts(t), nil
	case db.OpDropDatabase:
		return stmts("DROP DATABASE " + q(ref.Name)), nil
	case db.OpCreateSchema, db.OpDropSchema:
		return nil, fmt.Errorf("%s has no schemas: a schema is a database, use create / drop database", s.engine())
	case db.OpRenameDatabase:
		return nil, fmt.Errorf("%s cannot rename a database: create a new one and move the tables with RENAME TABLE", s.engine())
	}
	return nil, fmt.Errorf("unknown admin operation %q", op)
}

// copyColumns lists the table's columns without the generated ones, which INSERT cannot set.
func (s *session) copyColumns(ref db.ObjRef) (string, error) {
	if s.db() == nil { // no connection (unit tests): copy everything
		return "", nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cols, err := s.loadColumns(ctx, ref)
	if err != nil {
		return "", err
	}
	var names []string
	for _, c := range cols {
		if !strings.HasPrefix(strings.ToUpper(c.Extra), "GENERATED ALWAYS AS") {
			names = append(names, c.Name)
		}
	}
	if len(names) == 0 {
		return "", errors.New("clone: the table has no copyable columns")
	}
	return colList(names), nil
}

func stmts(texts ...string) []db.Statement {
	out := make([]db.Statement, len(texts))
	for i, t := range texts {
		out[i] = db.Statement{Text: t}
	}
	return out
}

var (
	simpleDefault = regexp.MustCompile(`(?i)^(?:'(?:[^'\\]|\\.|'')*'|-?\d+(?:\.\d+)?(?:e[+-]?\d+)?|null|true|false|(?:current_timestamp|now|localtime|localtimestamp)(?:\(\d*\))?|b'[01]*'|0x[0-9a-f]+)$`)
)

// defaultSQL parenthesizes expression defaults: MySQL only accepts them as DEFAULT (expr).
func defaultSQL(d string) string {
	if simpleDefault.MatchString(d) {
		return d
	}
	return "(" + d + ")"
}

func columnSQL(c db.Column) (string, error) {
	if c.Name == "" || strings.TrimSpace(c.Type) == "" {
		return "", fmt.Errorf("column %q needs a name and a type", c.Name)
	}
	c.Extra = renameIn(c.Extra, c.OrigName, c.Name)
	t := q(c.Name) + " " + c.Type
	if strings.HasPrefix(strings.ToUpper(c.Extra), "GENERATED ALWAYS AS") { // the AS clause goes first; no DEFAULT allowed
		t += " " + c.Extra
		if !c.Nullable {
			t += " NOT NULL"
		}
		return t, nil
	}
	if c.Nullable {
		t += " NULL"
	} else {
		t += " NOT NULL"
	}
	if c.Default != "" {
		t += " DEFAULT " + defaultSQL(c.Default)
	}
	if c.Extra != "" {
		t += " " + c.Extra
	}
	return t, nil
}

func colList(cols []string) string {
	qs := make([]string, len(cols))
	for i, c := range cols {
		qs[i] = q(c)
	}
	return strings.Join(qs, ", ")
}

var keyPart = regexp.MustCompile(`^(.*?)(\(\d+\))?( DESC)?$`)

func indexSQL(ix db.Index) (string, error) {
	if len(ix.Columns) == 0 {
		return "", fmt.Errorf("index %q has no columns", ix.Name)
	}
	kw := "INDEX"
	switch strings.ToUpper(ix.Algorithm) {
	case "FULLTEXT":
		kw = "FULLTEXT INDEX"
	case "SPATIAL":
		kw = "SPATIAL INDEX"
	default:
		if ix.Unique {
			kw = "UNIQUE INDEX"
		}
	}
	if ix.Name != "" {
		kw += " " + q(ix.Name)
	}
	parts := make([]string, len(ix.Columns))
	for i, c := range ix.Columns {
		if parts[i] = c; !strings.HasPrefix(c, "(") { // "(expr)" is a functional key part, emitted raw
			m := keyPart.FindStringSubmatch(c) // "col", "col(10)", "col DESC"
			parts[i] = q(m[1]) + m[2] + m[3]
		}
	}
	t := kw + " (" + strings.Join(parts, ", ") + ")"
	if ix.Options != "" {
		t += " " + ix.Options
	}
	return t, nil
}

var fkRules = map[string]bool{"": true, "NO ACTION": true, "RESTRICT": true, "CASCADE": true, "SET NULL": true, "SET DEFAULT": true}

func fkSQL(fk db.ForeignKey) (string, error) {
	on := func(kind, rule string) (string, error) {
		rule = strings.ToUpper(rule)
		if !fkRules[rule] {
			return "", fmt.Errorf("bad foreign key rule %q", rule)
		}
		if rule == "" {
			return "", nil
		}
		return " ON " + kind + " " + rule, nil
	}
	if len(fk.Columns) == 0 || len(fk.Columns) != len(fk.RefColumns) || fk.RefTable == "" {
		return "", fmt.Errorf("foreign key %q needs matching columns and a referenced table", fk.Name)
	}
	t := "FOREIGN KEY (" + colList(fk.Columns) + ") REFERENCES " + qualified(fk.RefSchema, fk.RefTable) + " (" + colList(fk.RefColumns) + ")"
	if fk.Name != "" {
		t = "CONSTRAINT " + q(fk.Name) + " " + t
	}
	for _, r := range [][2]string{{"DELETE", fk.OnDelete}, {"UPDATE", fk.OnUpdate}} {
		s, err := on(r[0], r[1])
		if err != nil {
			return "", err
		}
		t += s
	}
	return t, nil
}

func (s *session) PlanTable(old, new *db.TableDef) ([]db.Statement, error) {
	if err := db.CheckNames("mysql", db.NewNames(old, new)...); err != nil {
		return nil, err
	}
	out, err := planTable(old, new, renamesIndexes(s.info))
	if err == nil && old != nil && len(out) > 0 {
		l, err := lostWithColumns(old, new, s.maria)
		if err != nil {
			return nil, err
		}
		if len(l) > 0 {
			i := slices.IndexFunc(out, func(st db.Statement) bool { return strings.Contains(st.Text, "DROP COLUMN ") })
			out[max(i, 0)].Text += db.Remark(strings.Join(l, "; "))
		}
	}
	if err == nil && old != nil && s.isVersioned(old.Schema, old.Name) {
		// MariaDB refuses every ALTER of a system-versioned table unless history is kept (error 4119).
		for i := range out {
			const keep = "SET STATEMENT system_versioning_alter_history=KEEP FOR "
			out[i].Text = keep + out[i].Text
			if out[i].Undo != "" {
				out[i].Undo = keep + out[i].Undo
			}
		}
	}
	return out, err
}

// lostWithColumns says what the server does to the indexes that name a dropped column: it takes the column out of them, so
// a unique key gets stricter, and one without columns is gone. MariaDB refuses the first of these with a misleading message.
func lostWithColumns(old, new *db.TableDef, maria bool) ([]string, error) {
	kept, isOld := map[string]bool{}, map[string]bool{}
	for _, c := range new.Columns {
		kept[c.OrigName] = true
	}
	for _, c := range old.Columns {
		isOld[c.Name] = true
	}
	var out []string
	for _, ix := range old.Indexes {
		if i := slices.IndexFunc(new.Indexes, func(n db.Index) bool { return n.Name == ix.Name }); ix.Primary || i < 0 || !slices.Equal(new.Indexes[i].Columns, ix.Columns) {
			continue // the plan itself drops or replaces it
		}
		left := slices.DeleteFunc(slices.Clone(ix.Columns), func(k string) bool {
			base, _ := db.KeyPart(k)
			if isOld[k] {
				base = k
			}
			return isOld[base] && !kept[base]
		})
		word := "index "
		if ix.Unique {
			word = "unique key "
		}
		switch {
		case len(left) == len(ix.Columns):
		case len(left) == 0:
			out = append(out, word+q(ix.Name)+" goes with it")
		case maria && ix.Unique:
			return nil, fmt.Errorf("unique key %s names a column you drop: change its columns or drop it too", q(ix.Name))
		default:
			out = append(out, word+q(ix.Name)+" is left on ("+strings.Join(left, ", ")+") alone")
		}
	}
	return out, nil
}

// emptyTable is TRUNCATE, which a system-versioned table refuses (error 4137): its rows are deleted
// and then their history is purged, so the table ends up as empty as after a TRUNCATE.
func (s *session) emptyTable(ref db.ObjRef) []string {
	name := db.MySQL.QualifiedName(ref)
	if s.isVersioned(ref.Schema, ref.Name) {
		return []string{"DELETE FROM " + name, "DELETE HISTORY FROM " + name}
	}
	return []string{"TRUNCATE TABLE " + name}
}

func primaryKey(t *db.TableDef) []string {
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

// renamesIndexes: MariaDB knows RENAME INDEX from 10.5.2 on, every MySQL since 5.7. info is session.info.
func renamesIndexes(info string) bool {
	v, maria := strings.CutPrefix(info, "MariaDB ")
	var a, b, c int
	n, _ := fmt.Sscanf(v, "%d.%d.%d", &a, &b, &c)
	return !maria || n < 2 || a > 10 || a == 10 && (b > 5 || b == 5 && c >= 2)
}

func planTable(old, new *db.TableDef, renameIx bool) ([]db.Statement, error) {
	if new == nil || new.Name == "" {
		return nil, errors.New("table needs a name")
	}
	if old == nil {
		return planCreate(new)
	}
	was := old // with the names the columns have now
	old, new = db.FollowRenames(old, new)
	tbl := qualified(old.Schema, old.Name)
	renames := map[string]string{} // old column name -> new name
	kept := map[string]bool{}
	oldCols := map[string]db.Column{}
	for _, c := range old.Columns {
		oldCols[c.Name] = c
	}
	for _, c := range new.Columns {
		if c.OrigName != "" {
			if _, ok := oldCols[c.OrigName]; !ok {
				return nil, fmt.Errorf("column %q was renamed from unknown column %q", c.Name, c.OrigName)
			}
			kept[c.OrigName] = true
			renames[c.OrigName] = c.Name
		}
	}
	mapNames := func(names []string) []string { // for the key; FollowRenames did the rest
		out := make([]string, len(names))
		for i, n := range names {
			if r, ok := renames[n]; ok {
				n = r
			}
			out[i] = n
		}
		return out
	}

	var clauses []string
	var dropped []db.ForeignKey
	self := func(fk db.ForeignKey) bool {
		return fk.RefTable == old.Name && (fk.RefSchema == "" || fk.RefSchema == old.Schema)
	}
	newFK := map[string]db.ForeignKey{}
	for _, fk := range new.ForeignKeys {
		newFK[fk.Name] = fk
	}
	oldFK := map[string]db.ForeignKey{}
	for i, fk := range old.ForeignKeys {
		oldFK[fk.Name] = fk
		if n, ok := newFK[fk.Name]; !ok || !sameFK(old.Schema, fk, n) {
			dropped = append(dropped, was.ForeignKeys[i])
		}
	}
	newIx := map[string]db.Index{}
	for _, ix := range new.Indexes {
		if !ix.Primary {
			newIx[ix.Name] = ix
		}
	}
	oldIx := map[string]db.Index{}
	ixNow, moved := map[string]string{}, map[string]bool{}
	if renameIx {
		ixNow = db.RenamedIndexes(old, new, sameIndex)
	}
	for _, ix := range old.Indexes {
		if ix.Primary {
			continue
		}
		oldIx[ix.Name] = ix
		if to, ok := ixNow[ix.Name]; ok {
			clauses = append(clauses, "RENAME INDEX "+q(ix.Name)+" TO "+q(to))
			moved[to] = true
			continue
		}
		if n, ok := newIx[ix.Name]; !ok || !sameIndex(ix, n) {
			clauses = append(clauses, "DROP INDEX "+q(ix.Name))
		}
	}
	for _, fk := range new.ForeignKeys {
		if o, ok := oldFK[fk.Name]; ok && !equalStrings(o.Columns, fk.Columns) {
			name, err := staleIndex(old, new, o, fk)
			if err != nil {
				return nil, err
			}
			if x, ok := oldIx[name]; ok && ixNow[name] == "" && sameIndex(x, newIx[name]) {
				clauses = append(clauses, "DROP INDEX "+q(name))
			}
		}
	}
	for _, c := range old.Checks {
		if new.Exact && !slices.Contains(new.Checks, c) {
			clauses = append(clauses, "DROP CONSTRAINT "+q(c.Name))
		}
	}
	for _, c := range old.Columns {
		if !kept[c.Name] {
			clauses = append(clauses, "DROP COLUMN "+q(c.Name))
		}
	}

	var cur []string // simulated column order, so positions are only emitted where needed
	for _, c := range old.Columns {
		if kept[c.Name] {
			cur = append(cur, renames[c.Name])
		}
	}
	for i, c := range new.Columns {
		def, err := columnSQL(c)
		if err != nil {
			return nil, err
		}
		pos := ""
		if i == 0 {
			pos = " FIRST"
		} else {
			pos = " AFTER " + q(new.Columns[i-1].Name)
		}
		if c.OrigName == "" {
			if i >= len(cur) {
				pos = ""
			}
			clauses = append(clauses, "ADD COLUMN "+def+pos)
			cur = append(cur[:i], append([]string{c.Name}, cur[i:]...)...)
			continue
		}
		moved := cur[i] != c.Name
		if moved {
			j := indexOf(cur, c.Name)
			cur = append(cur[:j], cur[j+1:]...)
			cur = append(cur[:i], append([]string{c.Name}, cur[i:]...)...)
		}
		oc := oldCols[c.OrigName]
		changed := oc.Type != c.Type || oc.Nullable != c.Nullable || oc.Default != c.Default || oc.Extra != c.Extra
		switch {
		case c.OrigName != c.Name:
			clauses = append(clauses, "CHANGE COLUMN "+q(c.OrigName)+" "+def+movePos(moved, pos))
		case changed || moved:
			clauses = append(clauses, "MODIFY COLUMN "+def+movePos(moved, pos))
		}
	}

	if oldPK, newPK := mapNames(primaryKey(old)), primaryKey(new); !equalStrings(oldPK, newPK) {
		if len(oldPK) > 0 {
			clauses = append(clauses, "DROP PRIMARY KEY")
		}
		if len(newPK) > 0 {
			clauses = append(clauses, "ADD PRIMARY KEY ("+colList(newPK)+")")
		}
	}
	for _, ix := range new.Indexes {
		if o, ok := oldIx[ix.Name]; ix.Primary || moved[ix.Name] || ok && sameIndex(o, ix) {
			continue
		}
		t, err := indexSQL(ix)
		if err != nil {
			return nil, err
		}
		clauses = append(clauses, "ADD "+t)
	}
	for _, c := range new.Checks {
		if new.Exact && !slices.Contains(old.Checks, c) {
			clauses = append(clauses, "ADD "+checkSQL(c))
		}
	}
	spread := "" // it comes last, without a comma, and has to be done before a foreign key: a partitioned table has none
	if a, b := partitionText(old.Partition.By), partitionText(new.Partition.By); a != b && b == "" {
		spread = "REMOVE PARTITIONING"
	} else if a != b {
		spread = "PARTITION BY " + new.Partition.By
	}
	var out []db.Statement
	alter := func(parts []string) {
		if len(parts) > 0 {
			out = append(out, db.Statement{Text: alterTable(tbl, parts)})
		}
	}
	// Some need an ALTER of their own before the rest: the server lets go of the index that a key of the table to itself points
	// to only after it, and MariaDB does not take it together with PARTITION BY.
	var first, back, fkDrops []string
	taken := map[string]bool{} // names of foreign keys
	gone := map[string]bool{}  // those that are free only after the ALTER that drops them
	for _, fk := range dropped {
		if drop := "DROP FOREIGN KEY " + q(fk.Name); strings.HasPrefix(spread, "PARTITION BY") || self(fk) && len(clauses) > 0 {
			first = append(first, drop)
			if t, err := fkSQL(fk); err == nil {
				back = append(back, "ADD "+t)
			}
		} else {
			fkDrops, gone[strings.ToLower(fk.Name)] = append(fkDrops, drop), true
		}
	}
	if len(first) > 0 {
		out = append(out, db.Statement{Text: alterTable(tbl, first)})
		if len(back) == len(first) {
			out[0].Undo = alterTable(tbl, back)
		}
	}
	for _, fk := range slices.Concat(old.ForeignKeys, new.ForeignKeys) {
		taken[strings.ToLower(fk.Name)] = true
	}

	// A foreign key cannot be dropped and added under the same name in one ALTER, and one dropped in an ALTER of its own is
	// lost when the server refuses the new one. So the new one gets another name first, and its own in a second ALTER.
	var fkAdds, named []string
	selfAdd := false
	for _, fk := range new.ForeignKeys {
		if o, ok := oldFK[fk.Name]; ok && sameFK(old.Schema, o, fk) {
			continue
		}
		t, err := fkSQL(fk)
		if err != nil {
			return nil, err
		}
		selfAdd = selfAdd || self(fk)
		if gone[strings.ToLower(fk.Name)] {
			tmp := fk
			tmp.Name = asideName(fk.Name, taken)
			named = append(named, "DROP FOREIGN KEY "+q(tmp.Name), "ADD "+t)
			t, _ = fkSQL(tmp)
		}
		fkAdds = append(fkAdds, "ADD "+t)
	}
	clauses = append(fkDrops, clauses...)
	if spread != "REMOVE PARTITIONING" {
		clauses, fkAdds = append(clauses, fkAdds...), nil
	}
	var rename []string
	if new.Name != old.Name || new.Schema != old.Schema {
		rename = []string{"RENAME TO " + qualified(new.Schema, new.Name)}
		if !selfAdd { // MariaDB leaves a new foreign key of the table to itself on the old name
			clauses, rename = append(clauses, rename...), nil
		}
	}
	alter(clauses)
	if spread != "" && len(clauses) > 0 {
		out[len(out)-1].Text += "\n  " + spread
	} else if spread != "" {
		alter([]string{spread})
	}
	if rename == nil {
		tbl = qualified(new.Schema, new.Name)
	}
	alter(fkAdds)
	alter(named)
	alter(rename)
	return out, nil
}

func alterTable(tbl string, parts []string) string {
	return "ALTER TABLE " + tbl + "\n  " + strings.Join(parts, ",\n  ")
}

// staleIndex is the index that the server made for the foreign key old, when nothing else has an index for the columns that
// the key is on now: the server makes one again, under the same name, and refuses the key while the first is there.
func staleIndex(oldT, t *db.TableDef, old, now db.ForeignKey) (string, error) {
	made := func(x db.Index) bool { // by the server for another key: it does not count
		return slices.ContainsFunc(oldT.ForeignKeys, func(k db.ForeignKey) bool { return k.Name == x.Name && equalStrings(k.Columns, x.Columns) })
	}
	covers := func(cols []string) bool {
		return len(cols) >= len(now.Columns) && equalStrings(cols[:len(now.Columns)], now.Columns)
	}
	if covers(primaryKey(t)) || slices.ContainsFunc(t.Indexes, func(x db.Index) bool { return covers(x.Columns) && !made(x) }) {
		return "", nil
	}
	for _, x := range t.Indexes {
		if strings.EqualFold(x.Name, now.Name) {
			if !equalStrings(x.Columns, old.Columns) || x.Unique {
				return "", fmt.Errorf("foreign key %s needs an index on (%s), which would get the name of the index %s: add one, or give the key another name", q(now.Name), strings.Join(now.Columns, ", "), q(x.Name))
			}
			return x.Name, nil
		}
	}
	return "", nil
}

// asideName is a name for a foreign key until the one it replaces is gone: a name has 64 characters at most.
func asideName(name string, taken map[string]bool) string {
	for n := 1; ; n++ {
		end := "_manydb_new"
		if n > 1 {
			end += strconv.Itoa(n)
		}
		r := []rune(name)
		out := string(r[:min(len(r), 64-len(end))]) + end
		if !taken[strings.ToLower(out)] {
			taken[strings.ToLower(out)] = true
			return out
		}
	}
}

var (
	partitionBy = regexp.MustCompile(`(?s)\n\).*?\n(?:/\*!\d+ *)? *PARTITION BY (.*)$`)
	engineOrStr = regexp.MustCompile("(?:'(?:[^'\\\\]|\\\\.|'')*')|(?:`(?:[^`]|``)*`)| ENGINE = \\w+")
	quotedName  = regexp.MustCompile("'(?:[^'\\\\]|\\\\.|'')*'|`(\\w+)`|\\s+")
)

// partitionClause is what follows PARTITION BY in the text of SHOW CREATE TABLE, without the engine, which is the table's.
func partitionClause(ddl string) string {
	m := partitionBy.FindStringSubmatch(ddl)
	if m == nil {
		return ""
	}
	by := strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(m[1]), ";")), "*/"))
	return engineOrStr.ReplaceAllStringFunc(by, func(s string) string {
		if strings.HasPrefix(s, " ENGINE") {
			return ""
		}
		return s
	})
}

// partitionText is a clause to compare: MySQL and MariaDB differ in what they quote and where they break a line.
func partitionText(by string) string {
	return quotedName.ReplaceAllStringFunc(by, func(s string) string {
		switch s[0] {
		case '\'':
			return s
		case '`':
			return s[1 : len(s)-1]
		}
		return " "
	})
}

// movePos keeps the position clause only for columns that actually moved.
func movePos(moved bool, pos string) string {
	if moved {
		return pos
	}
	return ""
}

func planCreate(t *db.TableDef) ([]db.Statement, error) {
	if len(t.Columns) == 0 {
		return nil, errors.New("table needs at least one column")
	}
	var parts []string
	for _, c := range t.Columns {
		def, err := columnSQL(c)
		if err != nil {
			return nil, err
		}
		parts = append(parts, def)
	}
	if pk := primaryKey(t); len(pk) > 0 {
		parts = append(parts, "PRIMARY KEY ("+colList(pk)+")")
	}
	for _, ix := range t.Indexes {
		if ix.Primary {
			continue
		}
		s, err := indexSQL(ix)
		if err != nil {
			return nil, err
		}
		parts = append(parts, s)
	}
	for _, c := range t.Checks {
		parts = append(parts, checkSQL(c))
	}
	for _, fk := range t.ForeignKeys {
		s, err := fkSQL(fk)
		if err != nil {
			return nil, err
		}
		parts = append(parts, s)
	}
	text := "CREATE TABLE " + qualified(t.Schema, t.Name) + " (\n  " + strings.Join(parts, ",\n  ") + "\n)"
	if t.Partition.By != "" {
		text += "\nPARTITION BY " + t.Partition.By
	}
	return stmts(text), nil
}

func checkSQL(c db.Check) string { return "CONSTRAINT " + q(c.Name) + " " + c.Def }

func sameIndex(a, b db.Index) bool {
	special := func(x db.Index) string {
		u := strings.ToUpper(x.Algorithm)
		if u == "FULLTEXT" || u == "SPATIAL" {
			return u
		}
		return ""
	}
	return a.Unique == b.Unique && special(a) == special(b) && equalStrings(a.Columns, b.Columns) && a.Options == b.Options
}

func sameFK(schema string, a, b db.ForeignKey) bool {
	ref := func(s string) string { // a key into its own database has none
		if s == "" {
			return schema
		}
		return s
	}
	rule := func(r string) string {
		if r = strings.ToUpper(r); r == "" {
			return "NO ACTION"
		}
		return r
	}
	return a.RefTable == b.RefTable && ref(a.RefSchema) == ref(b.RefSchema) && rule(a.OnDelete) == rule(b.OnDelete) && rule(a.OnUpdate) == rule(b.OnUpdate) &&
		equalStrings(a.Columns, b.Columns) && equalStrings(a.RefColumns, b.RefColumns)
}

func equalStrings(a, b []string) bool {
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

func indexOf(s []string, v string) int {
	for i, x := range s {
		if x == v {
			return i
		}
	}
	return -1
}
