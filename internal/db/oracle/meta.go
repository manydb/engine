package oracle

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

func schemas(ctx context.Context, s *sqlbase.Session) ([]string, error) {
	res, err := s.Q(ctx, `SELECT username FROM all_users WHERE oracle_maintained = 'N' OR username = SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA') ORDER BY username`)
	if err != nil {
		return nil, fmt.Errorf("list schemas: %w", err)
	}
	out := make([]string, len(res.Rows))
	for i, r := range res.Rows {
		out[i] = sqlbase.Str(r[0])
	}
	return out, nil
}

// systemSchemas is the rest of schemas: the users that Oracle made and maintains itself.
func systemSchemas(ctx context.Context, s *sqlbase.Session) ([]string, error) {
	res, err := s.Q(ctx, `SELECT username FROM all_users WHERE oracle_maintained = 'Y' AND username <> SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA') ORDER BY username`)
	if err != nil {
		return nil, fmt.Errorf("list system schemas: %w", err)
	}
	out := make([]string, len(res.Rows))
	for i, r := range res.Rows {
		out[i] = sqlbase.Str(r[0])
	}
	return out, nil
}

var kinds = map[string]db.Kind{"TABLE": db.KindTable, "VIEW": db.KindView, "MATERIALIZED VIEW": db.KindMatView,
	"PROCEDURE": db.KindProcedure, "FUNCTION": db.KindFunction, "SEQUENCE": db.KindSequence, "PACKAGE": db.KindPackage, "TRIGGER": db.KindTrigger, "TYPE": db.KindType}

func objects(ctx context.Context, s *sqlbase.Session, schema string) ([]db.Object, error) {
	// A materialized view is listed twice (its container table too): keep the MATERIALIZED VIEW row only.
	res, err := s.Q(ctx, `SELECT o.object_name, o.object_type, t.num_rows, g.table_name
		FROM all_objects o LEFT JOIN all_tables t ON t.owner = o.owner AND t.table_name = o.object_name AND o.object_type = 'TABLE'
		LEFT JOIN all_triggers g ON g.owner = o.owner AND g.trigger_name = o.object_name AND o.object_type = 'TRIGGER'
		WHERE o.owner = :1 AND o.object_type IN ('TABLE', 'VIEW', 'MATERIALIZED VIEW', 'PROCEDURE', 'FUNCTION', 'SEQUENCE', 'PACKAGE', 'TRIGGER', 'TYPE')
			AND o.generated = 'N' AND o.object_name NOT LIKE 'BIN$%' AND NOT (o.object_type = 'TYPE' AND (o.object_name LIKE 'SYS\_PLSQL\_%' ESCAPE '\' OR o.object_name LIKE 'SYSTP%=='))
			AND NOT (o.object_type = 'TABLE' AND EXISTS (SELECT 1 FROM all_mviews m WHERE m.owner = o.owner AND m.mview_name = o.object_name))
		ORDER BY CASE o.object_type WHEN 'TABLE' THEN 0 WHEN 'VIEW' THEN 1 WHEN 'MATERIALIZED VIEW' THEN 2 ELSE 3 END, o.object_name`, schema)
	if err != nil {
		return nil, fmt.Errorf("list objects: %w", err)
	}
	out := make([]db.Object, 0, len(res.Rows))
	for _, r := range res.Rows {
		o := db.Object{ObjRef: db.ObjRef{Schema: schema, Name: sqlbase.Str(r[0]), Kind: kinds[sqlbase.Str(r[1])]}}
		if r[2] != nil {
			o.Detail = fmt.Sprintf("~%d rows", sqlbase.Int(r[2]))
		}
		if r[3] != nil {
			o.Detail = "on " + sqlbase.Str(r[3])
		}
		out = append(out, o)
	}
	return out, nil
}

// typeName renders a column type the way it is written in DDL.
func typeName(typ string, length, charLen int64, charUsed string, precision, scale any) string {
	switch typ {
	case "VARCHAR2", "CHAR":
		if charUsed == "C" {
			return fmt.Sprintf("%s(%d CHAR)", typ, charLen)
		}
		return fmt.Sprintf("%s(%d)", typ, length)
	case "NVARCHAR2", "NCHAR":
		return fmt.Sprintf("%s(%d)", typ, charLen)
	case "RAW":
		return fmt.Sprintf("RAW(%d)", length)
	case "NUMBER":
		switch {
		case precision == nil && scale == nil:
			return "NUMBER"
		case precision == nil: // INTEGER is NUMBER(*,0)
			return fmt.Sprintf("NUMBER(*,%d)", sqlbase.Int(scale))
		case scale == nil || sqlbase.Int(scale) == 0:
			return fmt.Sprintf("NUMBER(%d)", sqlbase.Int(precision))
		}
		return fmt.Sprintf("NUMBER(%d,%d)", sqlbase.Int(precision), sqlbase.Int(scale))
	case "FLOAT":
		if precision != nil && sqlbase.Int(precision) != 126 {
			return fmt.Sprintf("FLOAT(%d)", sqlbase.Int(precision))
		}
	}
	return typ
}

func columns(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.Column, error) {
	// An INVISIBLE column is a hidden one that the server did not make itself, and has no column_id.
	// virtual_column is YES for an XMLTYPE and a nested table too, which Oracle keeps in a hidden column. Those types have
	// an owner, and no column of such a type can be computed.
	res, err := s.Q(ctx, `SELECT c.column_name, c.data_type, c.data_length, c.char_length, c.char_used, c.data_precision, c.data_scale, c.nullable,
			c.data_default, c.identity_column, CASE WHEN c.virtual_column = 'YES' AND c.data_type_owner IS NULL THEN 'YES' END,
			(SELECT COUNT(*) FROM all_constraints k JOIN all_cons_columns kc ON kc.owner = k.owner AND kc.constraint_name = k.constraint_name
				WHERE k.owner = c.owner AND k.table_name = c.table_name AND k.constraint_type = 'P' AND kc.column_name = c.column_name),
			(SELECT MAX(i.generation_type) FROM all_tab_identity_cols i WHERE i.owner = c.owner AND i.table_name = c.table_name AND i.column_name = c.column_name),
			c.default_on_null, c.data_type_owner, c.data_type_mod, c.hidden_column
		FROM all_tab_cols c WHERE c.owner = :1 AND c.table_name = :2 AND (c.hidden_column = 'NO' OR c.user_generated = 'YES') ORDER BY c.column_id, c.internal_column_id`, ref.Schema, ref.Name)
	if err != nil {
		return nil, fmt.Errorf("columns of %s: %w", ref.Name, err)
	}
	fks, err := foreignKeys(ctx, s, ref)
	if err != nil {
		return nil, err
	}
	onUpdate := map[string]bool{} // 23ai; earlier versions do not have the catalog column
	if slices.ContainsFunc(res.Rows, func(r []any) bool { return sqlbase.Str(r[13]) == "YES" }) {
		if upd, err := s.Q(ctx, "SELECT column_name FROM all_tab_cols WHERE owner = :1 AND table_name = :2 AND default_on_null_upd = 'YES'", ref.Schema, ref.Name); err == nil {
			for _, r := range upd.Rows {
				onUpdate[sqlbase.Str(r[0])] = true
			}
		}
	}
	out := make([]db.Column, len(res.Rows))
	for i, r := range res.Rows {
		c := db.Column{Name: sqlbase.Str(r[0]), Type: typeName(sqlbase.Str(r[1]), sqlbase.Int(r[2]), sqlbase.Int(r[3]), sqlbase.Str(r[4]), r[5], r[6]),
			Nullable: sqlbase.Str(r[7]) == "Y", PK: sqlbase.Int(r[11]) > 0, Invisible: sqlbase.Str(r[16]) == "YES"}
		if typ := sqlbase.Str(r[1]); r[14] != nil && typ != "XMLTYPE" && typ != "ANYDATA" {
			c.Shown = shown(ctx, s, c.Name, sqlbase.Str(r[14]), typ, sqlbase.Str(r[15]))
		}
		def, onNull := strings.TrimSpace(sqlbase.Str(r[8])), ""
		if sqlbase.Str(r[13]) == "YES" {
			if onNull = "ON NULL "; onUpdate[c.Name] {
				onNull = "ON NULL FOR INSERT AND UPDATE "
			}
		}
		switch {
		case sqlbase.Str(r[9]) == "YES":
			gen := sqlbase.Str(r[12])
			if gen == "" {
				gen = "ALWAYS"
			}
			c.Extra = "GENERATED " + gen + " " + onNull + "AS IDENTITY"
		case sqlbase.Str(r[10]) == "YES":
			c.Extra = "GENERATED ALWAYS AS (" + def + ") VIRTUAL"
		case def != "" && !strings.EqualFold(def, "NULL"):
			c.Default, c.HasDef = onNull+def, true
		}
		if c.Invisible {
			c.Extra = strings.TrimSpace(c.Extra + " INVISIBLE")
		}
		for j := range fks {
			if len(fks[j].Columns) == 1 && fks[j].Columns[0] == c.Name {
				c.FK = &fks[j]
			}
		}
		out[i] = c
	}
	return out, nil
}

var releaseRe = regexp.MustCompile(`Release (\d+)`)

// plainType finds the user's type t(i) of describeQuery if it is a list of plain values, or a record of them.
const plainType = `SELECT 1 FROM all_types y WHERE y.owner = t(i).col_schema_name AND y.type_name = t(i).col_type_name AND y.final = 'YES' AND (
			y.typecode = 'COLLECTION' AND EXISTS (SELECT 1 FROM all_coll_types c WHERE c.owner = y.owner AND c.type_name = y.type_name AND c.elem_type_owner IS NULL AND c.elem_type_name IN ` + plainNames + `)
			OR y.typecode = 'OBJECT' AND NOT EXISTS (SELECT 1 FROM all_type_attrs a WHERE a.owner = y.owner AND a.type_name = y.type_name AND (a.attr_type_owner IS NOT NULL OR a.attr_type_name NOT IN ` + plainNames + `)))`

const plainNames = "('NUMBER', 'INTEGER', 'SMALLINT', 'DECIMAL', 'FLOAT', 'REAL', 'DOUBLE PRECISION', 'BINARY_FLOAT', 'BINARY_DOUBLE', 'CHAR', 'VARCHAR', 'VARCHAR2', 'NCHAR', 'NVARCHAR2', 'CLOB', 'DATE', 'TIMESTAMP')"

func shown(ctx context.Context, s *sqlbase.Session, col, owner, typ, mod string) string {
	plain := false
	if m := releaseRe.FindStringSubmatch(s.Info); mod == "" && m != nil {
		res, err := s.Q(ctx, strings.NewReplacer("t(i).col_schema_name", ":1", "t(i).col_type_name", ":2").Replace(plainType), owner, typ)
		release, _ := strconv.Atoi(m[1])
		plain = release >= 19 && err == nil && len(res.Rows) == 1
	}
	return shownAs(col, owner, typ, mod, plain)
}

// shownAs is the expression that a column of a user's type is read with: go-ora decodes no object, VARRAY or nested table.
// A list of plain values, or a record of them, is read as JSON, which Oracle writes since 19c; for any other type the
// expression only names it.
func shownAs(col, owner, typ, mod string, plain bool) string {
	name := owner + "." + typ
	if mod != "" { // REF
		name = mod + " " + name
	}
	text := dialect.Literal(name + " (not shown)")
	if plain {
		text = "JSON_QUERY(JSON_OBJECT('v' VALUE " + q(col) + " NULL ON NULL RETURNING CLOB), '$.v' RETURNING CLOB)"
	}
	return "CASE WHEN " + q(col) + " IS NOT NULL THEN " + text + " END"
}

func indexes(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.Index, error) {
	// The column of an expression, or of a DESC column, is a hidden one named SYS_NC00006$: show what it stands for.
	res, err := s.Q(ctx, `SELECT i.index_name, i.uniqueness, i.index_type, ic.column_name,
			(SELECT COUNT(*) FROM all_constraints k WHERE k.owner = i.table_owner AND k.table_name = i.table_name AND k.constraint_type = 'P' AND k.index_name = i.index_name),
			ic.descend, ie.column_expression,
			(SELECT MAX(k.generated) FROM all_constraints k WHERE k.owner = i.table_owner AND k.table_name = i.table_name AND k.constraint_type = 'U' AND k.constraint_name = i.index_name AND k.index_name = i.index_name)
		FROM all_indexes i JOIN all_ind_columns ic ON ic.index_owner = i.owner AND ic.index_name = i.index_name
		LEFT JOIN all_ind_expressions ie ON ie.index_owner = ic.index_owner AND ie.index_name = ic.index_name AND ie.column_position = ic.column_position
		WHERE i.table_owner = :1 AND i.table_name = :2 AND i.index_type <> 'LOB'
		ORDER BY 5 DESC, i.index_name, ic.column_position`, ref.Schema, ref.Name)
	if err != nil {
		return nil, fmt.Errorf("indexes of %s: %w", ref.Name, err)
	}
	var out []db.Index
	for _, r := range res.Rows {
		name := sqlbase.Str(r[0])
		if len(out) == 0 || out[len(out)-1].Name != name {
			out = append(out, db.Index{Name: name, Unique: sqlbase.Str(r[1]) == "UNIQUE", Algorithm: strings.ToLower(sqlbase.Str(r[2])), Primary: sqlbase.Int(r[4]) > 0})
			if g := sqlbase.Str(r[7]); g != "" { // of the same name: an index that was there before stays when the constraint goes
				out[len(out)-1].Constraint, out[len(out)-1].AutoName = "UNIQUE", g == "GENERATED NAME"
			}
		}
		col := sqlbase.Str(r[3])
		if e := strings.TrimSpace(sqlbase.Str(r[6])); e != "" {
			if col = e; sqlbase.Str(r[5]) == "DESC" {
				col += " DESC"
			}
		}
		out[len(out)-1].Columns = append(out[len(out)-1].Columns, col)
	}
	return out, nil
}

func triggers(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.Trigger, error) {
	res, err := s.Q(ctx, `SELECT trigger_name, trigger_type, triggering_event, description, trigger_body FROM all_triggers
		WHERE table_owner = :1 AND table_name = :2 ORDER BY trigger_name`, ref.Schema, ref.Name)
	if err != nil {
		return nil, fmt.Errorf("triggers of %s: %w", ref.Name, err)
	}
	out := make([]db.Trigger, len(res.Rows))
	for i, r := range res.Rows {
		t := db.Trigger{Name: sqlbase.Str(r[0]), Event: sqlbase.Str(r[2]), Timing: "BEFORE",
			Statement: "CREATE OR REPLACE TRIGGER " + strings.TrimSpace(sqlbase.Str(r[3])) + "\n" + strings.TrimSpace(sqlbase.Str(r[4]))}
		typ := sqlbase.Str(r[1])
		switch {
		case strings.HasPrefix(typ, "AFTER"):
			t.Timing = "AFTER"
		case strings.HasPrefix(typ, "INSTEAD"):
			t.Timing = "INSTEAD OF"
		}
		out[i] = t
	}
	return out, nil
}

func foreignKeys(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.ForeignKey, error) {
	res, err := s.Q(ctx, `SELECT k.constraint_name, kc.column_name, r.owner, r.table_name, rc.column_name, k.delete_rule
		FROM all_constraints k
		JOIN all_cons_columns kc ON kc.owner = k.owner AND kc.constraint_name = k.constraint_name
		JOIN all_constraints r ON r.owner = k.r_owner AND r.constraint_name = k.r_constraint_name
		JOIN all_cons_columns rc ON rc.owner = r.owner AND rc.constraint_name = r.constraint_name AND rc.position = kc.position
		WHERE k.owner = :1 AND k.table_name = :2 AND k.constraint_type = 'R' ORDER BY k.constraint_name, kc.position`, ref.Schema, ref.Name)
	if err != nil {
		return nil, fmt.Errorf("foreign keys of %s: %w", ref.Name, err)
	}
	var out []db.ForeignKey
	for _, r := range res.Rows {
		name := sqlbase.Str(r[0])
		if len(out) == 0 || out[len(out)-1].Name != name {
			out = append(out, db.ForeignKey{Name: name, RefSchema: sqlbase.Str(r[2]), RefTable: sqlbase.Str(r[3]), OnDelete: sqlbase.Str(r[5]), OnUpdate: "NO ACTION"})
		}
		fk := &out[len(out)-1]
		fk.Columns = append(fk.Columns, sqlbase.Str(r[1]))
		fk.RefColumns = append(fk.RefColumns, sqlbase.Str(r[4]))
	}
	return out, nil
}

var metaType = map[db.Kind]string{db.KindTable: "TABLE", "": "TABLE", db.KindView: "VIEW", db.KindMatView: "MATERIALIZED_VIEW",
	db.KindProcedure: "PROCEDURE", db.KindFunction: "FUNCTION", db.KindSequence: "SEQUENCE"}

// ddl asks DBMS_METADATA; when the account may not use it, a table's CREATE is rebuilt from the catalog.
func ddl(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (string, error) {
	switch ref.Kind {
	case db.KindPackage, db.KindTrigger, db.KindType:
		return source(ctx, s, ref)
	}
	typ, ok := metaType[ref.Kind]
	if !ok {
		return "", fmt.Errorf("Oracle: the definition of a %s cannot be read", ref.Kind)
	}
	res, err := s.Q(ctx, "SELECT DBMS_METADATA.GET_DDL(:1, :2, :3) FROM dual", typ, ref.Name, ref.Schema)
	if err == nil && len(res.Rows) == 1 && res.Rows[0][0] != nil {
		return strings.TrimSpace(sqlbase.Str(res.Rows[0][0])) + ";", nil
	}
	if typ != "TABLE" {
		if err == nil {
			err = fmt.Errorf("not found")
		}
		return "", fmt.Errorf("definition of %s: %w", ref.Name, err)
	}
	def, derr := s.TableDef(ctx, ref)
	if derr != nil {
		return "", derr
	}
	st, derr := s.PlanTable(nil, def)
	if derr != nil {
		return "", derr
	}
	parts := make([]string, len(st))
	for i, x := range st {
		parts[i] = x.Text + ";"
	}
	return strings.Join(parts, "\n"), nil
}

// pageOrder: one process reads a table in the order its rows are stored in, so that costs nothing. Another sort, or a
// filter, for which an index may be used for one page and not for the next, is settled by the ROWID.
func pageOrder(ctx context.Context, s *sqlbase.Session, q *db.RowQuery) (func(string) string, bool) {
	ref := s.Full(q.ObjRef)
	res, err := s.Q(ctx, `SELECT 1 FROM all_tables t WHERE t.owner = :1 AND t.table_name = :2
		AND NOT EXISTS (SELECT 1 FROM all_external_tables x WHERE x.owner = t.owner AND x.table_name = t.table_name)`, ref.Schema, ref.Name)
	if err != nil || len(res.Rows) != 1 {
		return nil, false
	}
	if len(q.Sort) == 0 && len(q.Filters.Active()) == 0 {
		return func(text string) string { return "SELECT /*+ NO_PARALLEL */ " + strings.TrimPrefix(text, "SELECT ") }, true
	}
	q.Tie = []string{"ROWID"}
	return nil, true
}

// source is the text a package, trigger or type was created with, its body after it. Unlike DBMS_METADATA it needs no
// right beyond seeing the object. Each unit ends with the / that runs it.
func source(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (string, error) {
	typ := strings.ToUpper(string(ref.Kind))
	res, err := s.Q(ctx, "SELECT type, text FROM all_source WHERE owner = :1 AND name = :2 AND type IN (:3, :4) ORDER BY type, line", ref.Schema, ref.Name, typ, typ+" BODY")
	if err != nil {
		return "", fmt.Errorf("source of %s: %w", ref.Name, err)
	}
	var out []string
	last := ""
	for _, r := range res.Rows {
		if t := sqlbase.Str(r[0]); t != last {
			last, out = t, append(out, "CREATE OR REPLACE ")
		}
		out[len(out)-1] += sqlbase.Str(r[1])
	}
	if len(out) == 0 {
		return "", fmt.Errorf("source of %s: not found, or this account may not see it", ref.Name)
	}
	for i := range out {
		out[i] = strings.TrimRight(out[i], " \t\r\n\x00") + "\n/"
	}
	return strings.Join(out, "\n\n"), nil
}

func estimate(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (int64, bool) {
	res, err := s.Q(ctx, "SELECT num_rows FROM all_tables WHERE owner = :1 AND table_name = :2", ref.Schema, ref.Name)
	if err != nil || len(res.Rows) != 1 || res.Rows[0][0] == nil {
		return 0, false
	}
	return sqlbase.Int(res.Rows[0][0]), true
}
