package mssql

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
	"manydb/internal/db/sqlbase"
)

func list(res *db.Result) []string {
	out := make([]string, len(res.Rows))
	for i, r := range res.Rows {
		out[i] = sqlbase.Str(r[0])
	}
	return out
}

func databases(ctx context.Context, s *sqlbase.Session) ([]string, error) {
	res, err := s.Q(ctx, "SELECT name FROM sys.databases WHERE state = 0 AND HAS_DBACCESS(name) = 1 ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("list databases: %w", err)
	}
	return list(res), nil
}

// use reconnects: USE would only change one pooled connection.
func use(ctx context.Context, s *sqlbase.Session, name string) error {
	pool, err := openPool(ctx, s.Conn, s.Dial, name)
	if err != nil {
		return err
	}
	schema := "dbo"
	var sc *string
	if pool.QueryRowContext(ctx, "SELECT SCHEMA_NAME()").Scan(&sc) == nil && sc != nil && *sc != "" {
		schema = *sc
	}
	old := s.SwapBackend(sqlbase.NewSQL(pool, opts))
	s.SetCurrent(name, schema)
	return old.Close()
}

func schemas(ctx context.Context, s *sqlbase.Session) ([]string, error) {
	res, err := s.Q(ctx, "SELECT name FROM sys.schemas WHERE schema_id < 16384 AND name NOT IN ('guest', 'INFORMATION_SCHEMA', 'sys') ORDER BY name")
	if err != nil {
		return nil, fmt.Errorf("list schemas: %w", err)
	}
	return list(res), nil
}

func systemSchemas(context.Context, *sqlbase.Session) ([]string, error) {
	return []string{"INFORMATION_SCHEMA", "sys"}, nil
}

// withSystem has a catalog query about something in schema read the server's own objects too, when schema is one of its own:
// sys.objects and sys.columns are about the user's only.
func withSystem(schema, query string) string {
	if !strings.EqualFold(schema, "sys") && !strings.EqualFold(schema, "INFORMATION_SCHEMA") {
		return query
	}
	return strings.NewReplacer("sys.objects o", "sys.all_objects o", "sys.columns c", "sys.all_columns c", "AND o.is_ms_shipped = 0 ", "").Replace(query)
}

var kinds = map[string]db.Kind{"U": db.KindTable, "V": db.KindView, "P": db.KindProcedure, "FN": db.KindFunction, "IF": db.KindFunction, "TF": db.KindFunction, "SO": db.KindSequence}

func objects(ctx context.Context, s *sqlbase.Session, schema string) ([]db.Object, error) {
	res, err := s.Q(ctx, withSystem(schema, `SELECT o.name, RTRIM(o.type),
			(SELECT SUM(p.rows) FROM sys.partitions p WHERE p.object_id = o.object_id AND p.index_id IN (0, 1)),
			(SELECT COUNT(*) FROM sys.tables m WHERE m.history_table_id = o.object_id)
		FROM sys.objects o JOIN sys.schemas sc ON sc.schema_id = o.schema_id
		WHERE sc.name = @p1 AND o.is_ms_shipped = 0 AND o.type IN ('U', 'V', 'P', 'FN', 'IF', 'TF', 'SO')
		ORDER BY CASE RTRIM(o.type) WHEN 'U' THEN 0 WHEN 'V' THEN 1 ELSE 2 END, o.name`), schema)
	if err != nil {
		return nil, fmt.Errorf("list objects: %w", err)
	}
	out := make([]db.Object, 0, len(res.Rows))
	for _, r := range res.Rows {
		o := db.Object{ObjRef: db.ObjRef{Schema: schema, Name: sqlbase.Str(r[0]), Kind: kinds[sqlbase.Str(r[1])]}}
		if o.Kind == db.KindTable && r[2] != nil {
			o.Detail = fmt.Sprintf("~%d rows", sqlbase.Int(r[2]))
		}
		if sqlbase.Int(r[3]) > 0 { // of a temporal table: the server refuses every change of it. First, as the browser cuts the rest
			o.Detail = strings.TrimSuffix("history, "+o.Detail, ", ")
		}
		out = append(out, o)
	}
	return out, nil
}

// oid is the argument of OBJECT_ID for a reference: [schema].[name].
func oid(ref db.ObjRef) string { return dialect.QualifiedName(ref) }

// typeName renders a column type the way it is written in DDL.
func typeName(name string, maxLen, precision, scale int64) string {
	switch strings.ToLower(name) {
	case "varchar", "char", "varbinary", "binary":
		if maxLen == -1 {
			return name + "(max)"
		}
		return fmt.Sprintf("%s(%d)", name, maxLen)
	case "nvarchar", "nchar":
		if maxLen == -1 {
			return name + "(max)"
		}
		return fmt.Sprintf("%s(%d)", name, maxLen/2)
	case "decimal", "numeric":
		return fmt.Sprintf("%s(%d,%d)", name, precision, scale)
	case "datetime2", "time", "datetimeoffset":
		if scale != 7 {
			return fmt.Sprintf("%s(%d)", name, scale)
		}
	}
	return name
}

// unwrap strips the parentheses SQL Server stores around a default: ((0)) -> 0, ('x') -> 'x', (getdate()) -> getdate().
func unwrap(def string) string {
	d := strings.TrimSpace(def)
	for len(d) >= 2 && d[0] == '(' && d[len(d)-1] == ')' {
		depth, whole := 0, true
		for i := 0; i < len(d)-1; i++ {
			switch d[i] {
			case '(':
				depth++
			case ')':
				depth--
			case '\'':
				j := strings.IndexByte(d[i+1:], '\'')
				for j >= 0 && i+1+j+1 < len(d) && d[i+1+j+1] == '\'' { // a doubled quote inside the literal
					k := strings.IndexByte(d[i+1+j+2:], '\'')
					if k < 0 {
						j = -1
						break
					}
					j += 2 + k
				}
				if j < 0 {
					return d
				}
				i += j + 1
			}
			if depth == 0 {
				whole = false
				break
			}
		}
		if !whole {
			break
		}
		d = strings.TrimSpace(d[1 : len(d)-1])
	}
	return d
}

func columns(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.Column, error) {
	res, err := s.Q(ctx, withSystem(ref.Schema, `SELECT c.name, t.name, c.max_length, c.precision, c.scale, c.is_nullable, dc.definition, c.is_identity, c.is_computed, cc.definition,
			CASE WHEN EXISTS (SELECT 1 FROM sys.indexes i JOIN sys.index_columns ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id
				WHERE i.object_id = c.object_id AND i.is_primary_key = 1 AND ic.column_id = c.column_id) THEN 1 ELSE 0 END,
			CAST(ISNULL(ic2.seed_value, 1) AS bigint), CAST(ISNULL(ic2.increment_value, 1) AS bigint),
			CASE WHEN c.collation_name <> CAST(DATABASEPROPERTYEX(DB_NAME(), 'Collation') AS nvarchar(128)) THEN c.collation_name END, c.is_sparse, mc.masking_function,
			c.is_hidden, c.generated_always_type_desc, CAST(cc.is_persisted AS int)
		FROM sys.columns c
		JOIN sys.types t ON t.user_type_id = c.user_type_id
		LEFT JOIN sys.default_constraints dc ON dc.object_id = c.default_object_id
		LEFT JOIN sys.computed_columns cc ON cc.object_id = c.object_id AND cc.column_id = c.column_id
		LEFT JOIN sys.identity_columns ic2 ON ic2.object_id = c.object_id AND ic2.column_id = c.column_id
		LEFT JOIN sys.masked_columns mc ON mc.object_id = c.object_id AND mc.column_id = c.column_id AND mc.is_masked = 1
		WHERE c.object_id = OBJECT_ID(@p1) ORDER BY c.column_id`), oid(ref))
	if err != nil {
		return nil, fmt.Errorf("columns of %s: %w", ref.Name, err)
	}
	fks, err := foreignKeys(ctx, s, ref)
	if err != nil {
		return nil, err
	}
	out := make([]db.Column, len(res.Rows))
	for i, r := range res.Rows {
		c := db.Column{Name: sqlbase.Str(r[0]), Type: typeName(sqlbase.Str(r[1]), sqlbase.Int(r[2]), sqlbase.Int(r[3]), sqlbase.Int(r[4])),
			Nullable: sqlbase.Bool(r[5]), PK: sqlbase.Int(r[10]) == 1}
		if r[6] != nil {
			c.Default, c.HasDef = unwrap(sqlbase.Str(r[6])), true
		}
		switch {
		case sqlbase.Bool(r[7]):
			c.Extra = fmt.Sprintf("IDENTITY(%d,%d)", sqlbase.Int(r[11]), sqlbase.Int(r[12]))
		case sqlbase.Bool(r[8]):
			c.Extra = "AS " + sqlbase.Str(r[9])
			if sqlbase.Int(r[18]) == 1 {
				c.Extra += persisted
			}
		}
		if g := sqlbase.Str(r[17]); g != "" && g != "NOT_APPLICABLE" { // AS_ROW_START, AS_TRANSACTION_ID_START
			c.Extra = generatedAlways + strings.NewReplacer("AS_", "AS ", "_START", " START", "_END", " END").Replace(g)
		}
		if c.Invisible = sqlbase.Bool(r[16]); c.Invisible {
			c.Extra += " HIDDEN"
		}
		if !sqlbase.Bool(r[8]) { // what ALTER COLUMN would drop without a word (columnProps)
			if r[13] != nil {
				c.Extra += " COLLATE " + sqlbase.Str(r[13])
			}
			if sqlbase.Bool(r[14]) {
				c.Extra += " SPARSE"
			}
			if r[15] != nil {
				c.Extra += " MASKED WITH (FUNCTION = '" + sqlbase.Str(r[15]) + "')" // kept by the server as it was typed, quotes doubled
			}
			c.Extra = strings.TrimSpace(c.Extra)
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

// generatedAlways starts the Extra of a column that the server writes: the period of a temporal table, the columns of a ledger table.
const generatedAlways = "GENERATED ALWAYS "

// period names the two columns of PERIOD FOR SYSTEM_TIME, "" for one that is not there.
func period(cols []db.Column) (from, to string) {
	for _, c := range cols {
		switch x := strings.ToUpper(c.Extra); {
		case strings.HasPrefix(x, generatedAlways+"AS ROW START"):
			from = c.Name
		case strings.HasPrefix(x, generatedAlways+"AS ROW END"):
			to = c.Name
		}
	}
	return from, to
}

// versioning is what sys.tables says of a temporal table: the clause of its CREATE TABLE, or, for a history table, the name of
// the table it belongs to.
func versioning(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (clause, historyOf string, err error) {
	res, err := s.Q(ctx, `SELECT SCHEMA_NAME(h.schema_id), h.name, t.history_retention_period, t.history_retention_period_unit_desc, SCHEMA_NAME(m.schema_id), m.name
		FROM sys.tables t LEFT JOIN sys.tables h ON h.object_id = t.history_table_id LEFT JOIN sys.tables m ON m.history_table_id = t.object_id
		WHERE t.object_id = OBJECT_ID(@p1)`, oid(ref))
	if err != nil || len(res.Rows) == 0 {
		return "", "", err
	}
	r := res.Rows[0]
	if r[5] != nil {
		historyOf = oid(db.ObjRef{Schema: sqlbase.Str(r[4]), Name: sqlbase.Str(r[5])})
	}
	if r[1] != nil {
		clause = "SYSTEM_VERSIONING = ON (HISTORY_TABLE = " + oid(db.ObjRef{Schema: sqlbase.Str(r[0]), Name: sqlbase.Str(r[1])})
		if n := sqlbase.Int(r[2]); r[2] != nil && n > 0 { // -1 is for ever
			clause += fmt.Sprintf(", HISTORY_RETENTION_PERIOD = %d %s", n, sqlbase.Str(r[3]))
		}
		clause += ")"
	}
	return clause, historyOf, nil
}

// indexes: the server lists the columns that an index only carries (INCLUDE) with those of its key. The texts are put together here
// and not by the query, because STRING_AGG and CONCAT_WS came with SQL Server 2017.
func indexes(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.Index, error) {
	res, err := s.Q(ctx, `SELECT i.name, i.is_unique, i.is_primary_key, i.type_desc, i.filter_definition, c.name, i.is_unique_constraint,
			(SELECT kc.is_system_named FROM sys.key_constraints kc WHERE kc.parent_object_id = i.object_id AND kc.unique_index_id = i.index_id),
			ic.is_descending_key, ic.is_included_column, i.fill_factor, i.is_padded, i.ignore_dup_key,
			(SELECT MAX(p.data_compression_desc) FROM sys.partitions p WHERE p.object_id = i.object_id AND p.index_id = i.index_id AND p.data_compression IN (1, 2))
		FROM sys.indexes i
		JOIN sys.index_columns ic ON ic.object_id = i.object_id AND ic.index_id = i.index_id
		JOIN sys.columns c ON c.object_id = ic.object_id AND c.column_id = ic.column_id
		WHERE i.object_id = OBJECT_ID(@p1) AND i.name IS NOT NULL AND i.is_hypothetical = 0
		ORDER BY i.is_primary_key DESC, i.name, ic.is_included_column, ic.key_ordinal, c.name`, oid(ref))
	if err != nil {
		return nil, fmt.Errorf("indexes of %s: %w", ref.Name, err)
	}
	return readIndexes(res.Rows), nil
}

func readIndexes(rows [][]any) (out []db.Index) {
	var carried, options []string
	done := func() {
		if len(out) == 0 {
			return
		}
		var o []string
		if len(carried) > 0 {
			o = append(o, "INCLUDE ("+strings.Join(carried, ", ")+")")
		}
		if len(options) > 0 {
			o = append(o, "WITH ("+strings.Join(options, ", ")+")")
		}
		out[len(out)-1].Options, carried, options = strings.Join(o, " "), nil, nil
	}
	for _, r := range rows {
		name, col, included := sqlbase.Str(r[0]), sqlbase.Str(r[5]), sqlbase.Bool(r[9])
		if same := len(out) > 0 && out[len(out)-1].Name == name; !same && included { // a column store has no key
			continue
		} else if !same {
			done()
			ix := db.Index{Name: name, Unique: sqlbase.Bool(r[1]), Primary: sqlbase.Bool(r[2]),
				Algorithm: strings.ToLower(sqlbase.Str(r[3])), Condition: unwrap(sqlbase.Str(r[4])), AutoName: sqlbase.Bool(r[7])}
			if sqlbase.Bool(r[6]) {
				ix.Constraint = "UNIQUE " + sqlbase.Str(r[3])
			}
			out = append(out, ix)
			if !ix.Primary && ix.Constraint == "" { // those of a constraint are in the settings of the table
				if options = with(sqlbase.Int(r[10]), sqlbase.Bool(r[11]), ix.Algorithm == "clustered", sqlbase.Str(r[13])); sqlbase.Bool(r[12]) {
					options = append(options, "IGNORE_DUP_KEY = ON")
				}
			}
		}
		ix := &out[len(out)-1]
		if included {
			carried = append(carried, db.PG.Quote(col)) // as the other engines have it, see db.FollowRenames
			continue
		}
		if sqlbase.Bool(r[8]) && !ix.Primary {
			col += " DESC"
		}
		ix.Columns = append(ix.Columns, col)
	}
	done()
	return out
}

func triggers(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.Trigger, error) {
	res, err := s.Q(ctx, `SELECT t.name, t.is_instead_of_trigger, m.definition,
			(SELECT STRING_AGG(te.type_desc, ', ') FROM sys.trigger_events te WHERE te.object_id = t.object_id)
		FROM sys.triggers t LEFT JOIN sys.sql_modules m ON m.object_id = t.object_id
		WHERE t.parent_id = OBJECT_ID(@p1) ORDER BY t.name`, oid(ref))
	if err != nil {
		return nil, fmt.Errorf("triggers of %s: %w", ref.Name, err)
	}
	out := make([]db.Trigger, len(res.Rows))
	for i, r := range res.Rows {
		out[i] = db.Trigger{Name: sqlbase.Str(r[0]), Timing: "AFTER", Statement: sqlbase.Str(r[2]), Event: sqlbase.Str(r[3])}
		if sqlbase.Bool(r[1]) {
			out[i].Timing = "INSTEAD OF"
		}
	}
	return out, nil
}

func foreignKeys(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.ForeignKey, error) {
	res, err := s.Q(ctx, `SELECT fk.name, pc.name, SCHEMA_NAME(rt.schema_id), rt.name, rc.name, fk.update_referential_action_desc, fk.delete_referential_action_desc, fk.is_system_named
		FROM sys.foreign_keys fk
		JOIN sys.foreign_key_columns fkc ON fkc.constraint_object_id = fk.object_id
		JOIN sys.columns pc ON pc.object_id = fkc.parent_object_id AND pc.column_id = fkc.parent_column_id
		JOIN sys.tables rt ON rt.object_id = fk.referenced_object_id
		JOIN sys.columns rc ON rc.object_id = fkc.referenced_object_id AND rc.column_id = fkc.referenced_column_id
		WHERE fk.parent_object_id = OBJECT_ID(@p1) ORDER BY fk.name, fkc.constraint_column_id`, oid(ref))
	if err != nil {
		return nil, fmt.Errorf("foreign keys of %s: %w", ref.Name, err)
	}
	var out []db.ForeignKey
	for _, r := range res.Rows {
		name := sqlbase.Str(r[0])
		if len(out) == 0 || out[len(out)-1].Name != name {
			out = append(out, db.ForeignKey{Name: name, RefSchema: sqlbase.Str(r[2]), RefTable: sqlbase.Str(r[3]),
				OnUpdate: strings.ReplaceAll(sqlbase.Str(r[5]), "_", " "), OnDelete: strings.ReplaceAll(sqlbase.Str(r[6]), "_", " "), AutoName: sqlbase.Bool(r[7])})
		}
		fk := &out[len(out)-1]
		fk.Columns = append(fk.Columns, sqlbase.Str(r[1]))
		fk.RefColumns = append(fk.RefColumns, sqlbase.Str(r[4]))
	}
	return out, nil
}

// ddl: views, routines and triggers keep their text; a table's CREATE is rebuilt from the catalog, and a
// sequence's from sys.sequences.
func ddl(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (string, error) {
	switch ref.Kind {
	case db.KindTable, "":
		def, err := s.TableDef(ctx, ref)
		if err != nil {
			return "", err
		}
		st, err := s.PlanTable(nil, def)
		if err != nil {
			return "", err
		}
		clause, historyOf, err := versioning(ctx, s, ref)
		if err != nil {
			return "", fmt.Errorf("definition of %s: %w", ref.Name, err)
		}
		var with []string
		if clause != "" {
			with = append(with, clause)
		}
		is := func(mark string) bool {
			return slices.ContainsFunc(def.Columns, func(c db.Column) bool { return strings.HasPrefix(c.Extra, generatedAlways+mark) })
		}
		if is("AS TRANSACTION_ID END") {
			with = append(with, "LEDGER = ON")
		} else if is("AS TRANSACTION_ID START") {
			with = append(with, "LEDGER = ON (APPEND_ONLY = ON)")
		}
		if len(with) > 0 {
			st[0].Text += " WITH (" + strings.Join(with, ", ") + ")"
		}
		parts := make([]string, len(st))
		for i, x := range st {
			parts[i] = x.Text + ";"
		}
		if historyOf != "" {
			parts[0] = "-- History table of " + strings.NewReplacer("\n", " ", "\r", " ").Replace(historyOf) + ": the server writes its rows, and nothing else can\n" + parts[0]
		}
		return strings.Join(parts, "\n"), nil
	case db.KindSequence:
		res, err := s.Q(ctx, `SELECT TYPE_NAME(user_type_id), CAST(start_value AS bigint), CAST(increment AS bigint) FROM sys.sequences WHERE object_id = OBJECT_ID(@p1)`, oid(ref))
		if err != nil || len(res.Rows) == 0 {
			return "", fmt.Errorf("definition of %s: not found", ref.Name)
		}
		r := res.Rows[0]
		return fmt.Sprintf("CREATE SEQUENCE %s AS %s START WITH %d INCREMENT BY %d;", oid(ref), sqlbase.Str(r[0]), sqlbase.Int(r[1]), sqlbase.Int(r[2])), nil
	}
	res, err := s.Q(ctx, "SELECT OBJECT_DEFINITION(OBJECT_ID(@p1))", oid(ref))
	if err != nil {
		return "", fmt.Errorf("definition of %s: %w", ref.Name, err)
	}
	if len(res.Rows) == 0 || res.Rows[0][0] == nil {
		return "", fmt.Errorf("definition of %s: not found (or it is encrypted)", ref.Name)
	}
	return strings.TrimSpace(sqlbase.Str(res.Rows[0][0])), nil
}

func estimate(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (int64, bool) {
	res, err := s.Q(ctx, "SELECT SUM(p.rows) FROM sys.partitions p WHERE p.object_id = OBJECT_ID(@p1) AND p.index_id IN (0, 1)", oid(ref))
	if err != nil || len(res.Rows) != 1 || res.Rows[0][0] == nil {
		return 0, false
	}
	return sqlbase.Int(res.Rows[0][0]), true
}

// pageOrder: a heap or a clustered index is read in the order it is stored in, unless several threads share the work, so
// that costs nothing. Another sort, or a filter, for which an index may be used for one page and not for the next, is
// settled by the place of the row on disk. Column stores and memory-optimized tables have no such place.
func pageOrder(ctx context.Context, s *sqlbase.Session, q *db.RowQuery) (func(string) string, bool) {
	res, err := s.Q(ctx, `SELECT 1 FROM sys.indexes i JOIN sys.tables t ON t.object_id = i.object_id
		WHERE i.object_id = OBJECT_ID(@p1) AND i.type IN (0, 1) AND t.is_external = 0 AND t.is_memory_optimized = 0`, oid(s.Full(q.ObjRef)))
	if err != nil || len(res.Rows) != 1 {
		return nil, false
	}
	if len(q.Sort) == 0 && len(q.Filters.Active()) == 0 {
		return func(text string) string { return text + " OPTION (MAXDOP 1)" }, true
	}
	q.Tie = []string{"%%physloc%%"}
	return nil, true
}

var collationRe = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

func admin(s *sqlbase.Session, op db.AdminOp, ref db.ObjRef, opts map[string]string) ([]db.Statement, bool, error) {
	switch op {
	case db.OpCreateDatabase:
		if strings.TrimSpace(ref.Name) == "" {
			return nil, true, errors.New("create database needs a name")
		}
		t := "CREATE DATABASE " + q(ref.Name)
		if c := opts["collation"]; c != "" {
			if !collationRe.MatchString(c) {
				return nil, true, fmt.Errorf("bad collation %q", c)
			}
			t += " COLLATE " + c
		}
		if opts["encoding"] != "" {
			return nil, true, errors.New("SQL Server has no database encoding: the collation decides it")
		}
		return sqlbase.Stmts(t), true, nil
	case db.OpDropDatabase:
		if strings.EqualFold(ref.Name, s.CurrentDatabase()) {
			return nil, true, fmt.Errorf("cannot drop %s while connected to it: switch to another database first", ref.Name)
		}
		return sqlbase.Stmts("DROP DATABASE " + q(ref.Name)), true, nil
	case db.OpRenameDatabase:
		if opts["new_name"] == "" {
			return nil, true, errors.New("rename needs a new name")
		}
		return sqlbase.Stmts("ALTER DATABASE " + q(ref.Name) + " MODIFY NAME = " + q(opts["new_name"])), true, nil
	case db.OpDropSchema:
		if opts["cascade"] == "true" {
			return nil, true, errors.New("SQL Server has no DROP SCHEMA ... CASCADE: drop the schema's objects first")
		}
	case db.OpRenameObject:
		if opts["new_name"] == "" {
			return nil, true, errors.New("rename needs a new name")
		}
		if ref.Kind == db.KindSequence {
			return nil, true, errors.New("SQL Server cannot rename a sequence here: drop and create it again")
		}
		return sqlbase.Stmts("EXEC sp_rename " + n(dotted(ref)) + ", " + n(opts["new_name"])), true, nil // tables, views and routines alike
	}
	return nil, false, nil
}

func processes(ctx context.Context, s *sqlbase.Session) ([]db.ProcessInfo, error) {
	res, err := s.Q(ctx, `SELECT se.session_id, se.login_name, DB_NAME(se.database_id), ISNULL(r.status, se.status), ISNULL(r.total_elapsed_time, 0), ISNULL(t.text, '')
		FROM sys.dm_exec_sessions se
		LEFT JOIN sys.dm_exec_requests r ON r.session_id = se.session_id
		OUTER APPLY sys.dm_exec_sql_text(r.sql_handle) t
		WHERE se.is_user_process = 1 ORDER BY se.session_id`)
	if err != nil {
		return nil, fmt.Errorf("process list: %w", err)
	}
	out := make([]db.ProcessInfo, len(res.Rows))
	for i, r := range res.Rows {
		out[i] = db.ProcessInfo{ID: sqlbase.Str(r[0]), User: sqlbase.Str(r[1]), DB: sqlbase.Str(r[2]), State: sqlbase.Str(r[3]),
			Elapsed: time.Duration(sqlbase.Int(r[4])) * time.Millisecond, Query: sqlbase.Str(r[5])}
	}
	return out, nil
}

func kill(ctx context.Context, s *sqlbase.Session, id string) error {
	nid, err := strconv.ParseUint(id, 10, 32)
	if err != nil {
		return fmt.Errorf("bad process id %q", id)
	}
	if _, err := s.B.Query(ctx, "KILL "+strconv.FormatUint(nid, 10), nil, 0); err != nil {
		return fmt.Errorf("kill %d: %w", nid, err)
	}
	return nil
}
