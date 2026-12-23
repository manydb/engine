package mysql

import (
	"context"
	"strings"

	"manydb/internal/db"
)

// addMariaExtras adds to a column what a MODIFY or CHANGE on MariaDB drops when it is not written again: the CHECK that belongs
// to it (in Extra) and a spatial column's reference system (in Type, which it has to follow at once).
func (s *session) addMariaExtras(ctx context.Context, ref db.ObjRef, cols []db.Column, spatial bool) {
	add := func(query string, put func(c *db.Column, v string)) {
		rows, err := s.db().QueryContext(ctx, query, s.schemaOf(ref), ref.Name)
		if err != nil { // shortcut: before 10.5.10 the server does not say which checks belong to a column
			return
		}
		defer rows.Close()
		for rows.Next() {
			var name, v string
			if rows.Scan(&name, &v) != nil {
				return
			}
			for i := range cols {
				if strings.EqualFold(cols[i].Name, name) {
					put(&cols[i], v)
				}
			}
		}
	}
	if spatial {
		add("SELECT G_GEOMETRY_COLUMN, SRID FROM information_schema.geometry_columns WHERE G_TABLE_SCHEMA = ? AND G_TABLE_NAME = ? AND SRID <> 0",
			func(c *db.Column, v string) { c.Type += " REF_SYSTEM_ID=" + v })
	}
	// last, as the grammar wants it; the json type brings its own check
	add("SELECT CONSTRAINT_NAME, CHECK_CLAUSE FROM information_schema.check_constraints WHERE CONSTRAINT_SCHEMA = ? AND TABLE_NAME = ? AND LEVEL = 'Column'", func(c *db.Column, v string) {
		if c.Type != "json" || v != "json_valid("+q(c.Name)+")" {
			c.Extra = strings.TrimSpace(c.Extra + " CHECK (" + v + ")")
		}
	})
}

// renameIn writes a column's new name where sql has the old one, in backticks and outside of strings: a CHECK names its column.
func renameIn(sql, from, to string) string {
	if from == "" || from == to {
		return sql
	}
	var b strings.Builder
	for i := 0; i < len(sql); {
		end := i + 1
		if c := sql[i]; c == '\'' || c == '"' || c == '`' {
			for ; end < len(sql) && sql[end] != c; end++ {
				if sql[end] == '\\' && c != '`' {
					end++
				}
			}
			end = min(end+1, len(sql))
		}
		if t := sql[i:end]; t == q(from) {
			b.WriteString(q(to))
		} else {
			b.WriteString(t)
		}
		i = end
	}
	return b.String()
}
