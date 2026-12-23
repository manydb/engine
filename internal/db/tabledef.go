package db

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var keyPartRe = regexp.MustCompile(`(?i)^(.*?)(\(\d+\))?((?: COLLATE (?:"(?:[^"]|"")*"|\w+)(?:\.(?:"(?:[^"]|"")*"|\w+))?)?(?: \w+_ops)?(?: ASC| DESC)?(?: NULLS (?:FIRST|LAST))?)$`)

// KeyPart splits an entry of Index.Columns, "city(10) DESC", into the column and what follows it. An expression has no
// column: the caller finds that base names none.
func KeyPart(entry string) (base, rest string) {
	m := keyPartRe.FindStringSubmatch(entry)
	if m == nil {
		return entry, ""
	}
	return m[1], m[2] + m[3]
}

// JoinKeys writes the columns of an index or a foreign key as one line of text for a form. A name that would not come
// back from SplitKeys is put into double quotes.
func JoinKeys(keys []string, isColumn func(string) bool) string {
	out := make([]string, len(keys))
	for i, k := range keys {
		base, rest := KeyPart(k)
		if isColumn(k) {
			base, rest = k, ""
		}
		if out[i] = k; isColumn(base) && (strings.ContainsAny(base, "\"'`,()[]") || strings.TrimSpace(base) != base) {
			out[i] = `"` + strings.ReplaceAll(base, `"`, `""`) + `"` + rest
		}
	}
	return strings.Join(out, ", ")
}

// SplitKeys reads that line: commas inside brackets and quotes belong to an expression or a name. MySQL's backticks quote a
// name as well.
func SplitKeys(text string, isColumn func(string) bool) []string {
	var out []string
	add := func(s string) {
		if s = strings.TrimSpace(s); s == "" {
			return
		}
		if q := s[0]; q == '"' || q == '`' {
			for i := 1; i < len(s); i++ {
				if s[i] != q {
					continue
				}
				if i+1 < len(s) && s[i+1] == q {
					i++
					continue
				}
				if name := strings.ReplaceAll(s[1:i], string([]byte{q, q}), string(q)); isColumn(name) {
					s = name + s[i+1:]
				}
				break
			}
		}
		out = append(out, s)
	}
	depth, from, quote := 0, 0, byte(0)
	for i := 0; i < len(text); i++ {
		switch c := text[i]; {
		case quote != 0:
			if c == quote {
				quote = 0
			}
		case c == '"' || c == '\'' || c == '`':
			quote = c
		case c == '(' || c == '[':
			depth++
		case c == ')' || c == ']':
			depth--
		case c == ',' && depth <= 0:
			add(text[from:i])
			from = i + 1
		}
	}
	add(text[from:])
	return out
}

// FollowRenames returns both definitions with the columns of indexes and foreign keys under their new names, so that a
// planner compares like with like and writes no name that is gone. In new they may be under either name: a form keeps
// what the server said.
func FollowRenames(old, new *TableDef) (*TableDef, *TableDef) {
	to, isNew := map[string]string{}, map[string]bool{}
	for _, c := range new.Columns {
		isNew[c.Name] = true
		if c.OrigName != "" && c.OrigName != c.Name {
			to[c.OrigName] = c.Name
		}
	}
	o, n := *old, *new
	o.Indexes, n.Indexes = slices.Clone(old.Indexes), slices.Clone(new.Indexes)
	o.ForeignKeys, n.ForeignKeys = slices.Clone(old.ForeignKeys), slices.Clone(new.ForeignKeys)
	follow := func(names []string, all bool) []string {
		out := slices.Clone(names)
		for i, k := range out {
			base, rest := KeyPart(k)
			if _, ok := to[k]; ok {
				base, rest = k, ""
			}
			if nn, ok := to[base]; ok && (all || !isNew[base]) {
				out[i] = nn + rest
			}
		}
		return out
	}
	self := func(d *TableDef, fk ForeignKey) bool {
		return fk.RefTable == d.Name && (fk.RefSchema == "" || fk.RefSchema == d.Schema)
	}
	for i, x := range n.Indexes {
		was := slices.IndexFunc(old.Indexes, func(y Index) bool { return y.Name == x.Name })
		n.Indexes[i].Columns = follow(x.Columns, was >= 0 && slices.Equal(old.Indexes[was].Columns, x.Columns))
		if was >= 0 && x.Options == "" && !new.Exact { // no form edits them
			n.Indexes[i].Options = old.Indexes[was].Options
		}
		n.Indexes[i].Options = followIncluded(n.Indexes[i].Options, follow, was >= 0 && old.Indexes[was].Options == n.Indexes[i].Options)
	}
	for i, x := range n.ForeignKeys {
		was := slices.IndexFunc(old.ForeignKeys, func(y ForeignKey) bool { return y.Name == x.Name })
		n.ForeignKeys[i].Columns = follow(x.Columns, was >= 0 && slices.Equal(old.ForeignKeys[was].Columns, x.Columns))
		if self(old, x) {
			n.ForeignKeys[i].RefColumns = follow(x.RefColumns, was >= 0 && slices.Equal(old.ForeignKeys[was].RefColumns, x.RefColumns))
		}
		if was >= 0 && x.Options == "" && !new.Exact {
			n.ForeignKeys[i].Options = old.ForeignKeys[was].Options
		}
	}
	for i, x := range o.Indexes {
		o.Indexes[i].Columns = follow(x.Columns, true)
		o.Indexes[i].Options = followIncluded(x.Options, follow, true)
	}
	for i, x := range o.ForeignKeys {
		o.ForeignKeys[i].Columns = follow(x.Columns, true)
		if self(old, x) {
			o.ForeignKeys[i].RefColumns = follow(x.RefColumns, true)
		}
	}
	return &o, &n
}

var includedRe = regexp.MustCompile(`^((?:INCLUDE|STORING) \()((?:"(?:[^"]|"")*"|[^")])*)\)`)

// followIncluded puts the new names into the columns that an index only carries: INCLUDE (a, "b c").
func followIncluded(options string, follow func([]string, bool) []string, all bool) string {
	m := includedRe.FindStringSubmatch(options)
	if m == nil {
		return options
	}
	was := SplitKeys(m[2], func(string) bool { return true })
	now := follow(was, all)
	if slices.Equal(was, now) {
		return options
	}
	for i, c := range now {
		now[i] = PG.Quote(c)
	}
	return m[1] + strings.Join(now, ", ") + ")" + options[len(m[0]):]
}

// RenameOrder lists the column renames of new as statements can run them one after the other: a name that is still in
// use is waited for, and a swap goes through a name of its own.
func RenameOrder(new *TableDef) [][2]string {
	var todo, out [][2]string
	taken := map[string]bool{}
	for _, c := range new.Columns {
		if c.OrigName == "" {
			continue
		}
		taken[c.OrigName] = true
		if c.OrigName != c.Name {
			todo = append(todo, [2]string{c.OrigName, c.Name})
		}
	}
	for len(todo) > 0 {
		i := slices.IndexFunc(todo, func(r [2]string) bool { return !taken[r[1]] })
		if i < 0 {
			tmp := "manydb_swap"
			for taken[tmp] {
				tmp += "_"
			}
			out = append(out, [2]string{todo[0][0], tmp})
			delete(taken, todo[0][0])
			taken[tmp], todo[0][0] = true, tmp
			continue
		}
		out = append(out, todo[i])
		delete(taken, todo[i][0])
		taken[todo[i][1]] = true
		todo = slices.Delete(todo, i, i+1)
	}
	return out
}

// RenamedIndexes maps the name of each old index that new has only under another name to that name.
func RenamedIndexes(old, new *TableDef, equal func(a, b Index) bool) map[string]string {
	has := func(d *TableDef, name string) bool {
		return slices.ContainsFunc(d.Indexes, func(x Index) bool { return x.Name == name })
	}
	out, used := map[string]string{}, map[string]bool{}
	for _, a := range old.Indexes {
		if a.Primary || has(new, a.Name) {
			continue
		}
		for _, b := range new.Indexes {
			if c := b; !b.Primary && b.Name != "" && !used[b.Name] && !has(old, b.Name) {
				if c.Options == "" && !new.Exact {
					c.Options = a.Options
				}
				if equal(a, c) {
					out[a.Name], used[b.Name] = b.Name, true
					break
				}
			}
		}
	}
	return out
}

// ChangedSince names the first column, index or foreign key that differs between the definition a draft started from and
// the live table, "" when they agree: the draft does not know it, so a plan would drop it or put it back. A client that
// sends no columns in old has nothing to compare.
func ChangedSince(old, live *TableDef) string {
	if old == nil || len(old.Columns) == 0 {
		return ""
	}
	was := map[string]Column{}
	for _, c := range old.Columns {
		was[c.Name] = c
	}
	eq := func(a, b string) bool { return strings.TrimSpace(a) == strings.TrimSpace(b) }
	null := map[bool]string{true: "NULL", false: "NOT NULL"}
	for _, c := range live.Columns {
		o, ok := was[c.Name]
		switch {
		case !ok:
			return "column " + c.Name + " is new"
		case !eq(o.Type, c.Type):
			return "column " + c.Name + " is now " + c.Type
		case o.Nullable != c.Nullable:
			return "column " + c.Name + " is now " + null[c.Nullable]
		case !eq(o.Default, c.Default):
			return "the default of column " + c.Name + " is another one"
		case !eq(o.Extra, c.Extra):
			return "column " + c.Name + " is now " + strings.TrimSpace(c.Type+" "+c.Extra)
		}
		delete(was, c.Name)
	}
	for _, c := range old.Columns {
		if _, gone := was[c.Name]; gone {
			return "column " + c.Name + " is gone"
		}
	}
	if !slices.Equal(keyOf(old), keyOf(live)) {
		return "the primary key is another one"
	}
	type part struct{ name, text string }
	parts := func(d *TableDef) (ix, fk []part) {
		for _, x := range d.Indexes {
			if !x.Primary {
				ix = append(ix, part{x.Name, strings.Join(x.Columns, "\x00") + "\x00" + strings.TrimSpace(x.Condition) + null[x.Unique]})
			}
		}
		for _, x := range d.ForeignKeys {
			fk = append(fk, part{x.Name, strings.Join(append(append(slices.Clone(x.Columns), x.RefTable), x.RefColumns...), "\x00") + x.OnUpdate + "\x00" + x.OnDelete})
		}
		return
	}
	oi, of := parts(old)
	li, lf := parts(live)
	for _, x := range []struct {
		kind     string
		old, now []part
	}{{"index", oi, li}, {"foreign key", of, lf}} {
		for _, n := range x.now {
			i := slices.IndexFunc(x.old, func(o part) bool { return o.name == n.name })
			if i < 0 {
				return strings.TrimSpace(x.kind+" "+n.name) + " is new"
			}
			if x.old[i] != n && n.name != "" {
				return x.kind + " " + n.name + " is another one"
			}
		}
		for _, n := range x.old {
			if !slices.ContainsFunc(x.now, func(o part) bool { return o.name == n.name }) {
				return strings.TrimSpace(x.kind+" "+n.name) + " is gone"
			}
		}
	}
	return ""
}

func keyOf(d *TableDef) []string {
	if len(d.PrimaryKey) > 0 {
		return d.PrimaryKey
	}
	var out []string
	for _, c := range d.Columns {
		if c.PK {
			out = append(out, c.Name)
		}
	}
	return out
}

// CheckNames refuses names a server would take and store as another one without an error: PostgreSQL cuts a name after
// 63 bytes, MySQL and MariaDB write ? for a character outside the basic plane (an emoji).
func CheckNames(dialect string, names ...string) error {
	for _, n := range names {
		switch {
		case dialect == "postgres" && len(n) > 63:
			return fmt.Errorf("the name %q is %d bytes long: PostgreSQL keeps 63 and cuts the rest off", n, len(n))
		case dialect == "mysql" && strings.ContainsFunc(n, func(r rune) bool { return r > 0xFFFF }):
			return fmt.Errorf("the name %q has an emoji or another character that MySQL and MariaDB cannot keep in a name", n)
		}
	}
	return nil
}

// NewNames lists the names in new that old does not have.
func NewNames(old, new *TableDef) []string {
	names := func(d *TableDef) []string {
		if d == nil {
			return nil
		}
		out := []string{d.Name}
		for _, c := range d.Columns {
			out = append(out, c.Name)
		}
		for _, x := range d.Indexes {
			out = append(out, x.Name)
		}
		for _, f := range d.ForeignKeys {
			out = append(out, f.Name)
		}
		return out
	}
	had := names(old)
	return slices.DeleteFunc(names(new), func(n string) bool { return slices.Contains(had, n) })
}

// Remark is a comment behind a planned statement: what the server does with it without saying so. It is sent along, so the
// preview stays what is sent.
func Remark(text string) string {
	return " /* " + strings.ReplaceAll(strings.ReplaceAll(text, "*/", "* /"), "/*", "/ *") + " */"
}
