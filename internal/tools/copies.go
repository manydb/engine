package tools

import (
	"fmt"
	"slices"
	"strings"

	"manydb/internal/db"
)

// copies takes the tables out of a SQLite or DuckDB diff that a run which stopped half way may have left: only in from, under the name the
// rows of a table are copied into (db.CopyPrefix), or that they come from (db.AsidePrefix). Such a copy is never dropped, and when its table is gone it may hold the only
// rows, so that one is not made anew either. The answers of why are for those that the plan does not clear away itself.
func copies(from, to []db.TableDef, dialect string) (f, t []db.TableDef, why map[string]string) {
	prefix := map[string]string{"sqlite": db.CopyPrefix, "duckdb": db.AsidePrefix}[dialect]
	if prefix == "" { // copies: leaveOut writes into them
		return slices.Clone(from), slices.Clone(to), nil
	}
	in := func(ts []db.TableDef, name string) bool {
		return slices.ContainsFunc(ts, func(t db.TableDef) bool { return strings.EqualFold(t.Name, name) })
	}
	why = map[string]string{}
	t = to
	f = filter(from, func(c db.TableDef) bool {
		n := len(prefix)
		if len(c.Name) <= n || !strings.EqualFold(c.Name[:n], prefix) || in(to, c.Name) {
			return true
		}
		name := c.Name[n:]
		q := func(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }
		switch {
		case in(from, name):
			why[c.Name] = fmt.Sprintf("%s: it is not dropped: a schema diff that stopped half way may have left it. Look at its rows, then do it by hand: DROP TABLE %s", c.Name, q(c.Name))
		case in(to, name):
			why[c.Name] = fmt.Sprintf("%s: it is not here, but table %q is, where a schema diff that stopped half way may have left its rows. If they are, give it its name back, then compare again: ALTER TABLE %s RENAME TO %s", name, c.Name, q(c.Name), q(name))
			t = filter(t, func(x db.TableDef) bool { return !strings.EqualFold(x.Name, name) })
		default:
			return true
		}
		return false
	})
	return f, t, why
}

// withCopies adds the copies to what is left out, except one that the plan drops or that is named there already.
func (e NotPlanned) withCopies(why map[string]string, sts []db.Statement) NotPlanned {
	var names []string
	for name := range why {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		q := `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
		said := func(l string) bool { return strings.Contains(strings.ToLower(l), strings.ToLower(q)) }
		if !has(sts, func(s db.Statement) bool { return strings.HasPrefix(s.Text, "DROP TABLE IF EXISTS ") && said(s.Text) }) && !has(e, said) {
			e = append(e, why[name])
		}
	}
	return e
}
