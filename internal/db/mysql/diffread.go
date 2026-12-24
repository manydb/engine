package mysql

import (
	"context"
	"database/sql"
	"fmt"
	"regexp"
	"strings"

	"manydb/internal/db"
)

// What a schema diff reads besides columns, indexes, foreign keys and partitions.

var (
	checkLine = regexp.MustCompile("^  CONSTRAINT `((?:[^`]|``)+)` (CHECK \\(.*\\))( /\\*!80016 NOT ENFORCED \\*/)?,?$")
	inDB      = regexp.MustCompile("`(?:[^`]|``)+`")
)

// Checks reads the CHECK constraints of a table from its CREATE statement, which every version writes the same way. On MariaDB
// those that belong to a column are in its Extra.
func (s *session) Checks(ctx context.Context, ref db.ObjRef) ([]db.Check, error) {
	ddl, err := s.DDL(ctx, db.ObjRef{Schema: ref.Schema, Name: ref.Name, Kind: db.KindTable})
	if err != nil {
		return nil, err
	}
	var out []db.Check
	for _, line := range strings.Split(ddl, "\n") {
		if m := checkLine.FindStringSubmatch(line); m != nil {
			c := db.Check{Name: strings.ReplaceAll(m[1], "``", "`"), Def: m[2]}
			if m[3] != "" {
				c.Def += " NOT ENFORCED"
			}
			out = append(out, c)
		}
	}
	return out, nil
}

// SchemaRest implements db.SchemaRester. The names of the database itself are taken out of the texts: the other one has its own.
func (s *session) SchemaRest(ctx context.Context, schema string) (*db.SchemaRest, error) {
	cur := s.schemaOf(db.ObjRef{Schema: schema})
	out := &db.SchemaRest{NotCompared: []string{"users and grants", "who a view or routine runs as (DEFINER)"}}
	params := map[string]string{}
	read := func(kind, query string) error {
		rows, err := s.db().QueryContext(ctx, query, cur)
		if err != nil {
			return fmt.Errorf("%s of %s: %w", kind, cur, err)
		}
		defer rows.Close()
		for rows.Next() {
			var table, name, def sql.NullString
			if err := rows.Scan(&table, &name, &def); err != nil {
				return err
			}
			if kind == "parameters" {
				params[name.String] += def.String + ", "
				continue
			}
			text := inDB.ReplaceAllStringFunc(def.String, func(n string) string {
				if n == q(cur) {
					return "``"
				}
				return n
			})
			if kind == "routines" {
				text = "(" + params[name.String] + ") " + text
			}
			out.Objects = append(out.Objects, db.SchemaObject{Kind: kind, Table: table.String, Name: name.String, Def: strings.ReplaceAll(text, "``.", ""), Setting: strings.HasSuffix(kind, " settings")})
		}
		return rows.Err()
	}
	for _, x := range [][2]string{
		{"views", `SELECT '', TABLE_NAME, CONCAT_WS(' ', VIEW_DEFINITION, SECURITY_TYPE, CHECK_OPTION) FROM information_schema.views WHERE TABLE_SCHEMA = ? ORDER BY TABLE_NAME`},
		{"triggers", `SELECT EVENT_OBJECT_TABLE, TRIGGER_NAME, CONCAT_WS(' ', ACTION_TIMING, EVENT_MANIPULATION, ACTION_STATEMENT) FROM information_schema.triggers WHERE TRIGGER_SCHEMA = ? ORDER BY EVENT_OBJECT_TABLE, TRIGGER_NAME`},
		{"parameters", `SELECT '', SPECIFIC_NAME, CONCAT_WS(' ', PARAMETER_MODE, PARAMETER_NAME, DTD_IDENTIFIER) FROM information_schema.parameters WHERE SPECIFIC_SCHEMA = ? ORDER BY SPECIFIC_NAME, ORDINAL_POSITION`},
		{"routines", `SELECT '', ROUTINE_NAME, CONCAT_WS(' ', ROUTINE_TYPE, IS_DETERMINISTIC, SQL_DATA_ACCESS, SECURITY_TYPE, ROUTINE_DEFINITION) FROM information_schema.routines WHERE ROUTINE_SCHEMA = ? ORDER BY ROUTINE_NAME`},
		{"events", `SELECT '', EVENT_NAME, CONCAT_WS(' ', EVENT_TYPE, EXECUTE_AT, INTERVAL_VALUE, INTERVAL_FIELD, STARTS, ENDS, ON_COMPLETION, STATUS, EVENT_DEFINITION) FROM information_schema.events WHERE EVENT_SCHEMA = ? ORDER BY EVENT_NAME`},
		{"database settings", `SELECT '', 'default collation', DEFAULT_COLLATION_NAME FROM information_schema.schemata WHERE SCHEMA_NAME = ?`},
		// what a new table has without a word is not there: InnoDB, the collation of the database
		{"table settings", `SELECT t.TABLE_NAME, '', CONCAT_WS(', ', IF(t.ENGINE = 'InnoDB', NULL, CONCAT('ENGINE ', t.ENGINE)), IF(t.TABLE_COLLATION = d.DEFAULT_COLLATION_NAME, NULL, CONCAT('COLLATE ', t.TABLE_COLLATION)),
				NULLIF(TRIM(REPLACE(t.CREATE_OPTIONS, 'partitioned', '')), ''), IF(t.TABLE_COMMENT = '', NULL, CONCAT('COMMENT ', QUOTE(t.TABLE_COMMENT))))
			FROM information_schema.tables t JOIN information_schema.schemata d ON d.SCHEMA_NAME = t.TABLE_SCHEMA WHERE t.TABLE_SCHEMA = ? AND t.TABLE_TYPE IN ('BASE TABLE', 'SYSTEM VERSIONED') ORDER BY t.TABLE_NAME`},
	} {
		if err := read(x[0], x[1]); err != nil {
			return nil, err
		}
	}
	if s.caps.Sequences {
		objs, err := s.Objects(ctx, schema)
		if err != nil {
			return nil, err
		}
		for _, o := range objs {
			if o.Kind != db.KindSequence {
				continue
			}
			ddl, err := s.DDL(ctx, o.ObjRef)
			if err != nil {
				return nil, err
			}
			out.Objects = append(out.Objects, db.SchemaObject{Kind: "sequences", Name: o.Name, Def: strings.ReplaceAll(ddl, q(cur)+".", "")})
		}
	}
	return out, nil
}
