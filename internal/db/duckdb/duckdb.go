package duckdb

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

func init() { db.Register(drv{}) }

type drv struct{}

func (drv) Name() string { return config.DuckDB }

var dialect, _ = db.DialectFor("duckdb")

var engine = &sqlbase.Engine{
	Label: "DuckDB",
	Caps: db.Capabilities{
		Schemas: true, Indexes: true, ForeignKeys: true, Views: true, Sequences: true, Transactions: true,
		Editor: "sql", Dialect: "duckdb", DatabaseNoun: "database", NoDatabases: true, Explain: "duckdb",
		CloneNote: "Only the columns and rows are copied: no keys, indexes, defaults or triggers. A generated column becomes an ordinary one with its values.",
		Types:     strings.Fields("BIGINT INTEGER SMALLINT TINYINT HUGEINT DOUBLE FLOAT DECIMAL(18,3) VARCHAR BOOLEAN DATE TIME TIMESTAMP TIMESTAMPTZ INTERVAL UUID BLOB JSON INTEGER[] VARCHAR[]"),
	},
	Dialect:      dialect,
	Schemas:      schemas,
	System:       systemSchemas,
	Objects:      objects,
	Columns:      columns,
	Indexes:      indexes,
	ForeignKeys:  foreignKeys,
	Checks:       checks,
	Rest:         rest,
	Settings:     settings,
	PlanSettings: planSettings,
	DDL:          ddl,
	Estimate:     estimate,
	PageOrder:    pageOrder,
	KeyPages:     true,
	WalkBy:       rowid,
	WalkRows:     50_000,
	ReadAs:       readAs,
	ReadAsKeeps:  true,
	Plan:         plan,
	PlanTable:    planTable,
	Admin:        admin,
	Searchable:   func(typ string) bool { return !strings.EqualFold(typ, "BLOB") },
	DDLRules: sqlbase.DDLRules{
		// shortcut: keys and foreign keys are fixed after CREATE TABLE (DuckDB cannot drop a constraint).
		FixedConstraints: true,
		NoIndexWhere:     true,
		ColumnSQL:        columnSQL,
		IndexKey:         notConstant,
		ModifyColumn: func(tbl string, old, new db.Column) ([]string, error) {
			var out []string
			col := "ALTER TABLE " + tbl + " ALTER COLUMN " + dialect.Quote(new.Name)
			if !strings.EqualFold(strings.TrimSpace(old.Type), strings.TrimSpace(new.Type)) {
				out = append(out, col+" TYPE "+new.Type)
			}
			if old.Nullable != new.Nullable {
				if new.Nullable {
					out = append(out, col+" DROP NOT NULL")
				} else {
					out = append(out, col+" SET NOT NULL")
				}
			}
			od, nd := strings.TrimSpace(old.Default), strings.TrimSpace(new.Default)
			if od != nd {
				if nd == "" {
					out = append(out, col+" DROP DEFAULT")
				} else {
					out = append(out, col+" SET DEFAULT "+nd)
				}
			}
			return out, nil
		},
	},
}

// readAs: a FLOAT is read with the digits a filter compares with (see db.DuckDBRead). In the tool's output a JSON null and no value are the same; as text they are not.
func readAs(c db.Column) string {
	if c.Type != "JSON" {
		return db.DuckDBRead(c.Type, dialect.Quote(c.Name))
	}
	return "CAST(" + dialect.Quote(c.Name) + " AS VARCHAR)"
}

// plan writes the values of lists, structs, maps and unions as the JSON that cells show (see db.DuckDBNested).
func plan(s *sqlbase.Session, changes []db.Change) ([]db.Statement, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	nested := func(kv db.KeyVal) bool {
		t, _ := kv.Val.(string)
		return strings.HasPrefix(strings.TrimSpace(t), "[") || strings.HasPrefix(strings.TrimSpace(t), "{")
	}
	out := slices.Clone(changes)
	for i := range out {
		c := &out[i]
		if !slices.ContainsFunc(c.Set, nested) && !slices.ContainsFunc(c.Key, nested) {
			continue
		}
		cols, err := s.CachedColumns(ctx, c.ObjRef)
		if err != nil {
			return nil, err
		}
		types := db.ColumnTypes(cols)
		for _, list := range []*[]db.KeyVal{&c.Set, &c.Key} {
			*list = slices.Clone(*list)
			for j, kv := range *list {
				if t, ok := kv.Val.(string); ok {
					if x, ok := db.DuckDBNested(types[kv.Col], t); ok {
						(*list)[j].Val = x
					}
				}
			}
		}
	}
	return db.PlanSQL(dialect, out)
}

// Tool finds the duckdb command-line tool: the connection's tools.duckdb, else the PATH.
func Tool(c config.Connection) (string, error) {
	if p := strings.TrimSpace(c.Tools["duckdb"]); p != "" {
		if _, err := os.Stat(p); err != nil {
			return "", fmt.Errorf("tools.duckdb: %w", err)
		}
		return p, nil
	}
	p, err := exec.LookPath("duckdb")
	if err != nil {
		return "", fmt.Errorf("DuckDB connections run the duckdb command-line tool, which was not found on the PATH: install it (https://duckdb.org/docs/installation) or set the connection's tools.duckdb")
	}
	return p, nil
}

func (drv) Open(ctx context.Context, c config.Connection, _ db.DialFunc) (db.Session, error) {
	path := strings.TrimSpace(c.Database)
	switch {
	case path == "":
		return nil, fmt.Errorf("connection %q: database must be the path of the DuckDB file", c.Name)
	case path == ":memory:":
		return nil, fmt.Errorf("connection %q: an in-memory DuckDB database cannot be kept between statements; name a file", c.Name)
	case path == "~" || strings.HasPrefix(path, "~/"):
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		path = filepath.Join(home, strings.TrimPrefix(path, "~"))
	}
	if st, err := os.Stat(path); err == nil && st.IsDir() {
		return nil, db.Advise(fmt.Errorf("%s is a folder, not a DuckDB file", path), "That path is a folder. Give the path of the DuckDB file.")
	} else if err != nil && c.ReadOnly {
		return nil, fmt.Errorf("open %s: %w", path, err)
	} else if err != nil {
		if _, derr := os.Stat(filepath.Dir(path)); derr != nil {
			return nil, db.Advise(fmt.Errorf("open %s: the folder does not exist", path), "The folder of that path does not exist. Check the path of the file.")
		}
	}
	bin, err := Tool(c)
	if err != nil {
		return nil, err
	}
	b := &cli{bin: bin, path: path, readOnly: c.ReadOnly, file: lockOf(path)}
	res, err := b.Query(ctx, "SELECT version(), current_database(), current_schema(), (SELECT count(*) FROM duckdb_settings() WHERE name = 'enable_logging'), "+
		"(SELECT count(*) FROM duckdb_functions() WHERE function_name = 'duckdb_triggers')", nil, 0)
	if err != nil {
		err = fmt.Errorf("open %s: %w", path, err)
		if strings.Contains(err.Error(), "not a valid DuckDB database file") {
			err = db.Advise(err, "That file is not a DuckDB database.")
		}
		var used errInUse
		if errors.As(err, &used) {
			err = db.Advise(err, "Another program has that file open. "+used.advice)
		}
		return nil, err
	}
	if len(res.Rows) != 1 || len(res.Rows[0]) != 5 {
		return nil, fmt.Errorf("open %s: %s did not answer like the duckdb tool", path, bin)
	}
	b.quiet, b.triggers = sqlbase.Int(res.Rows[0][3]) > 0, sqlbase.Int(res.Rows[0][4]) > 0
	if len(c.Bootstrap) > 0 { // each call is its own process: only statements that change the file have an effect
		if _, err := b.Run(ctx, sqlbase.Stmts(c.Bootstrap...), false); err != nil {
			return nil, fmt.Errorf("bootstrap: %w", err)
		}
	}
	r := res.Rows[0]
	return sqlbase.Open(engine, c, b, "DuckDB "+sqlbase.Str(r[0]), sqlbase.Str(r[1]), sqlbase.Str(r[2])), nil
}

func schemas(ctx context.Context, s *sqlbase.Session) ([]string, error) {
	res, err := s.Q(ctx, `SELECT schema_name FROM duckdb_schemas() WHERE database_name = current_database()
		AND schema_name NOT IN ('information_schema', 'pg_catalog') ORDER BY schema_name`)
	if err != nil {
		return nil, fmt.Errorf("list schemas: %w", err)
	}
	out := make([]string, len(res.Rows))
	for i, r := range res.Rows {
		out[i] = sqlbase.Str(r[0])
	}
	return out, nil
}

func systemSchemas(context.Context, *sqlbase.Session) ([]string, error) {
	return []string{"information_schema", "pg_catalog"}, nil
}

// inCatalog is the database that schema $1 is in: DuckDB's own schemas are in one called system, readable from every other.
const inCatalog = `database_name = CASE WHEN $1 IN ('information_schema', 'pg_catalog') THEN 'system' ELSE current_database() END`

func objects(ctx context.Context, s *sqlbase.Session, schema string) ([]db.Object, error) {
	res, err := s.Q(ctx, `SELECT table_name AS name, 'table' AS kind, estimated_size AS n FROM duckdb_tables() WHERE database_name = current_database() AND schema_name = $1 AND NOT internal
		UNION ALL SELECT view_name, 'view', NULL FROM duckdb_views() WHERE `+inCatalog+` AND schema_name = $1 AND (NOT internal OR database_name = 'system')
		UNION ALL SELECT sequence_name, 'sequence', NULL FROM duckdb_sequences() WHERE database_name = current_database() AND schema_name = $1
		ORDER BY 2, 1`, schema)
	if err != nil {
		return nil, fmt.Errorf("list objects: %w", err)
	}
	out := make([]db.Object, 0, len(res.Rows))
	for _, r := range res.Rows {
		o := db.Object{ObjRef: db.ObjRef{Schema: schema, Name: sqlbase.Str(r[0]), Kind: db.Kind(sqlbase.Str(r[1]))}}
		if r[2] != nil {
			o.Detail = fmt.Sprintf("~%d rows", sqlbase.Int(r[2]))
		}
		out = append(out, o)
	}
	return out, nil
}

// names reads a LIST(VARCHAR) cell, which arrives as JSON text.
func names(v any) []string {
	var out []string
	json.Unmarshal([]byte(sqlbase.Str(v)), &out)
	return out
}

type constraint struct {
	kind, name, refTable string
	text                 string
	cols, refCols        []string
}

func constraints(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]constraint, error) {
	res, err := s.Q(ctx, `SELECT constraint_type, constraint_name, constraint_column_names, referenced_table, referenced_column_names, constraint_text
		FROM duckdb_constraints() WHERE database_name = current_database() AND schema_name = $1 AND table_name = $2 ORDER BY constraint_index`, ref.Schema, ref.Name)
	if err != nil {
		return nil, fmt.Errorf("constraints of %s: %w", ref.Name, err)
	}
	out := make([]constraint, len(res.Rows))
	for i, r := range res.Rows {
		out[i] = constraint{kind: sqlbase.Str(r[0]), name: sqlbase.Str(r[1]), cols: names(r[2]), refTable: sqlbase.Str(r[3]), refCols: names(r[4]), text: sqlbase.Str(r[5])}
	}
	return out, nil
}

// checks and rest are what a schema diff reads besides, see db.CheckReader and db.SchemaRester.
func checks(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.Check, error) {
	cons, err := constraints(ctx, s, ref)
	var out []db.Check
	for _, k := range cons {
		if k.kind == "CHECK" {
			out = append(out, db.Check{Name: k.name, Def: k.text})
		}
	}
	return out, err
}

// settings are the comments of a table and its columns, "COMMENT" and "COMMENT column".
func settings(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (*db.TableSettings, error) {
	res, err := s.Q(ctx, `SELECT 'COMMENT' AS k, comment AS c FROM duckdb_tables() WHERE database_name = current_database() AND schema_name = $1 AND table_name = $2 AND comment IS NOT NULL
		UNION ALL SELECT 'COMMENT ' || column_name, comment FROM duckdb_columns() WHERE database_name = current_database() AND schema_name = $1 AND table_name = $2 AND comment IS NOT NULL`, ref.Schema, ref.Name)
	if err != nil {
		return nil, fmt.Errorf("comments of %s: %w", ref.Name, err)
	}
	out := &db.TableSettings{Engine: "duckdb", Is: map[string]string{}}
	for _, r := range res.Rows {
		if text := sqlbase.Str(r[1]); text != "" {
			out.Is[sqlbase.Str(r[0])] = text
		}
	}
	return out, nil
}

// planSettings writes the comments that differ behind the other changes. A table that was made again has got its old ones back by then.
func planSettings(_ *sqlbase.Session, old, new *db.TableDef, plan []db.Statement) ([]db.Statement, error) {
	was := map[string]string{}
	if old != nil {
		was = old.Settings.Is
	}
	tbl := dialect.QualifiedName(db.ObjRef{Schema: new.Schema, Name: new.Name})
	set := func(key, on string) {
		text := new.Settings.Is[key]
		if text == was[key] {
			return
		}
		to := "NULL"
		if text != "" {
			to = quoteText(text)
		}
		plan = append(plan, db.Statement{Text: "COMMENT ON " + on + " IS " + to})
	}
	set("COMMENT", "TABLE "+tbl)
	for _, c := range new.Columns {
		set("COMMENT "+c.Name, "COLUMN "+tbl+"."+dialect.Quote(c.Name))
	}
	return plan, nil
}

func rest(ctx context.Context, s *sqlbase.Session, schema string) (*db.SchemaRest, error) {
	res, err := s.Q(ctx, `SELECT 'views' AS k, '' AS t, view_name AS n, sql AS d FROM duckdb_views() WHERE database_name = current_database() AND schema_name = $1 AND NOT internal
		UNION ALL SELECT 'sequences', '', sequence_name, sql FROM duckdb_sequences() WHERE database_name = current_database() AND schema_name = $1
		UNION ALL SELECT 'macros', '', function_name, string_agg(parameters::VARCHAR || ' ' || macro_definition, '; ' ORDER BY function_oid) FROM duckdb_functions() WHERE database_name = current_database() AND schema_name = $1 AND NOT internal GROUP BY function_name
		UNION ALL SELECT 'types', '', type_name, logical_type || ' ' || coalesce(labels::VARCHAR, '') FROM duckdb_types() WHERE database_name = current_database() AND schema_name = $1 AND NOT internal
		UNION ALL SELECT 'column settings', table_name, '', sql FROM duckdb_tables() WHERE database_name = current_database() AND schema_name = $1 AND contains(sql, ' USING COMPRESSION ')
		ORDER BY 1, 2, 3`, schema)
	if err != nil {
		return nil, fmt.Errorf("objects of schema %s: %w", schema, err)
	}
	out := &db.SchemaRest{NotCompared: []string{"comments on views and indexes"}}
	for _, r := range res.Rows {
		o := db.SchemaObject{Kind: sqlbase.Str(r[0]), Table: sqlbase.Str(r[1]), Name: sqlbase.Str(r[2]), Def: sqlbase.Str(r[3])}
		if o.Kind == "column settings" { // a collation and a generated column are part of the column
			var l []string
			for _, c := range columnTexts(o.Def) {
				if c.compression != "" {
					l = append(l, dialect.Quote(c.name)+" USING COMPRESSION "+c.compression)
				}
			}
			if o.Def = strings.Join(l, ", "); o.Def == "" {
				continue
			}
		}
		o.Setting = strings.HasSuffix(o.Kind, " settings")
		out.Objects = append(out.Objects, o)
	}
	return out, nil
}

func columns(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.Column, error) {
	res, err := s.Q(ctx, `SELECT column_name, data_type, is_nullable, column_default,
		CASE WHEN row_number() OVER (ORDER BY column_index) = 1 THEN (SELECT sql FROM duckdb_tables() WHERE `+inCatalog+` AND schema_name = $1 AND table_name = $2) END
		FROM duckdb_columns() WHERE `+inCatalog+` AND schema_name = $1 AND table_name = $2 ORDER BY column_index`, ref.Schema, ref.Name)
	if err != nil {
		return nil, fmt.Errorf("columns of %s: %w", ref.Name, err)
	}
	cons, err := constraints(ctx, s, ref)
	if err != nil {
		return nil, err
	}
	fks := fksOf(ref, cons)
	var texts []colText // none for a view
	if len(res.Rows) > 0 {
		texts = columnTexts(sqlbase.Str(res.Rows[0][4]))
	}
	out := make([]db.Column, len(res.Rows))
	for i, r := range res.Rows {
		c := db.Column{Name: sqlbase.Str(r[0]), Type: sqlbase.Str(r[1]), Nullable: sqlbase.Bool(r[2])}
		var x colText
		if i < len(texts) && texts[i].name == c.Name {
			x = texts[i]
		}
		if x.collation != "" { // in the type, as on MySQL
			c.Type += " COLLATE " + x.collation
		}
		if x.expr != "" {
			c.Extra = "GENERATED ALWAYS AS (" + x.expr + ") VIRTUAL" // it has no STORED
		} else if r[3] != nil {
			c.Default, c.HasDef = sqlbase.Str(r[3]), true
		}
		for _, k := range cons {
			if k.kind == "PRIMARY KEY" {
				for _, n := range k.cols {
					c.PK = c.PK || n == c.Name
				}
			}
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

func fksOf(ref db.ObjRef, cons []constraint) []db.ForeignKey {
	var out []db.ForeignKey
	for _, k := range cons {
		if k.kind == "FOREIGN KEY" {
			out = append(out, db.ForeignKey{Name: k.name, Columns: k.cols, RefSchema: ref.Schema, RefTable: k.refTable, RefColumns: k.refCols})
		}
	}
	return out
}

func foreignKeys(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.ForeignKey, error) {
	cons, err := constraints(ctx, s, ref)
	if err != nil {
		return nil, err
	}
	return fksOf(ref, cons), nil
}

func indexes(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.Index, error) {
	cons, err := constraints(ctx, s, ref)
	if err != nil {
		return nil, err
	}
	var out []db.Index
	for _, k := range cons {
		switch k.kind {
		case "PRIMARY KEY":
			out = append(out, db.Index{Name: k.name, Columns: k.cols, Unique: true, Primary: true, Algorithm: "art"})
		case "UNIQUE":
			out = append(out, db.Index{Name: k.name, Columns: k.cols, Unique: true, Algorithm: "art", Constraint: "UNIQUE", AutoName: true})
		}
	}
	res, err := s.Q(ctx, `SELECT index_name, is_unique, expressions::VARCHAR[], sql FROM duckdb_indexes()
		WHERE database_name = current_database() AND schema_name = $1 AND table_name = $2 ORDER BY index_name`, ref.Schema, ref.Name)
	if err != nil {
		return nil, fmt.Errorf("indexes of %s: %w", ref.Name, err)
	}
	for _, r := range res.Rows {
		ix := db.Index{Name: sqlbase.Str(r[0]), Unique: sqlbase.Bool(r[1])}
		ix.Algorithm, ix.Options = indexParts(sqlbase.Str(r[3]))
		for _, e := range names(r[2]) { // id, "my col", (lower("name")): a column, in quotes where it needs them, or an expression
			if len(e) > 1 && e[0] == '"' {
				e = strings.ReplaceAll(e[1:len(e)-1], `""`, `"`)
			}
			ix.Columns = append(ix.Columns, e)
		}
		out = append(out, ix)
	}
	return out, nil
}

// notConstant: DuckDB takes 'name' as a column of an index and indexes that text, the same for every row.
func notConstant(entry string) error {
	toks := db.TextTokens("duckdb", entry)
	toks = slices.DeleteFunc(toks, func(t db.TextToken) bool { return strings.Contains("()", entry[t.Start:t.End]) })
	if len(toks) == 1 && entry[toks[0].Start] == '\'' {
		return fmt.Errorf("%s is a text and not a column: write a column's name without quotes or in double quotes", entry)
	}
	return nil
}

func ddl(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (string, error) {
	res, err := s.Q(ctx, `SELECT sql FROM (
		SELECT sql, 0 AS o FROM duckdb_tables() WHERE database_name = current_database() AND schema_name = $1 AND table_name = $2
		UNION ALL SELECT sql, 0 FROM duckdb_views() WHERE `+inCatalog+` AND schema_name = $1 AND view_name = $2
		UNION ALL SELECT sql, 0 FROM duckdb_sequences() WHERE database_name = current_database() AND schema_name = $1 AND sequence_name = $2
		UNION ALL SELECT sql, 1 FROM duckdb_indexes() WHERE database_name = current_database() AND schema_name = $1 AND table_name = $2) ORDER BY o, sql`, ref.Schema, ref.Name)
	if err != nil {
		return "", fmt.Errorf("definition of %s: %w", ref.Name, err)
	}
	var parts []string
	for _, r := range res.Rows {
		if t := strings.TrimSpace(sqlbase.Str(r[0])); t != "" {
			if strings.HasPrefix(t, "CREATE TABLE ") {
				t = runnable(t)
			}
			parts = append(parts, db.QualifyCreate("duckdb", t, ref.Schema)) // it leaves out main, whichever schema is the open one
		}
	}
	if len(parts) == 0 {
		return "", fmt.Errorf("%s not found", ref.Name)
	}
	return strings.Join(parts, "\n"), nil
}

func rowid(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) string {
	res, err := s.Q(ctx, `SELECT 1 FROM duckdb_tables() t WHERE t.schema_name = $1 AND t.table_name = $2 AND t.database_name = current_database()
		AND NOT EXISTS (SELECT 1 FROM duckdb_columns() c WHERE c.table_oid = t.table_oid AND c.database_name = t.database_name AND lower(c.column_name) = 'rowid')`, ref.Schema, ref.Name)
	if err != nil || len(res.Rows) != 1 {
		return ""
	}
	return "rowid"
}

// pageOrder: DuckDB answers in the order the rows are stored in (preserve_insertion_order); among rows that sort alike the
// rowid decides.
func pageOrder(ctx context.Context, s *sqlbase.Session, q *db.RowQuery) (func(string) string, bool) {
	addr := rowid(ctx, s, s.Full(q.ObjRef))
	if addr == "" {
		return nil, false
	}
	if len(q.Sort) > 0 {
		q.Tie = []string{addr}
	}
	return nil, true
}

func estimate(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (int64, bool) {
	res, err := s.Q(ctx, `SELECT estimated_size FROM duckdb_tables() WHERE database_name = current_database() AND schema_name = $1 AND table_name = $2`, ref.Schema, ref.Name)
	if err != nil || len(res.Rows) != 1 || res.Rows[0][0] == nil {
		return 0, false
	}
	return sqlbase.Int(res.Rows[0][0]), true
}
