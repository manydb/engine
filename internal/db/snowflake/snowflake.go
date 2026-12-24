package snowflake

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

func init() { db.Register(drv{}) }

type drv struct{}

func (drv) Name() string { return config.Snowflake }

var dialect, _ = db.DialectFor("snowflake")

var q = dialect.Quote

var engine = &sqlbase.Engine{
	Label: "Snowflake",
	Caps: db.Capabilities{
		Schemas: true, Views: true, MatViews: true, ForeignKeys: true, Sequences: true, Transactions: true, RenameDB: true,
		Editor: "sql", Dialect: "snowflake", DatabaseNoun: "database", Explain: "snowflake",
		Types: strings.Fields("NUMBER NUMBER(38,0) NUMBER(10,2) FLOAT VARCHAR VARCHAR(255) BOOLEAN DATE TIME TIMESTAMP_NTZ TIMESTAMP_LTZ TIMESTAMP_TZ BINARY VARIANT OBJECT ARRAY"),
	},
	Dialect:     dialect,
	Databases:   databases,
	Use:         use,
	Schemas:     schemas,
	System:      systemSchemas,
	Objects:     objects,
	Columns:     columns,
	ForeignKeys: foreignKeys,
	DDL:         ddl,
	Estimate:    estimate,
	Admin:       admin,
	Autocommit:  sqlbase.IsDDL, // DDL commits the open transaction
	Searchable: func(typ string) bool {
		t := strings.ToUpper(typ)
		return t != "BINARY" && t != "VARIANT" && t != "OBJECT" && t != "ARRAY" && t != "GEOGRAPHY"
	},
	DDLRules: sqlbase.DDLRules{
		NoIndexes:    true,
		DropPK:       func(*db.TableDef) (string, error) { return "DROP PRIMARY KEY", nil },
		ModifyColumn: modifyColumn,
		Clone: func(src, dst string, withData bool) []string {
			if withData {
				return []string{"CREATE TABLE " + dst + " CLONE " + src}
			}
			return []string{"CREATE TABLE " + dst + " LIKE " + src}
		},
	},
}

func modifyColumn(tbl string, old, new db.Column) ([]string, error) {
	var out []string
	col := "ALTER TABLE " + tbl + " ALTER COLUMN " + q(new.Name)
	if !strings.EqualFold(strings.TrimSpace(old.Type), strings.TrimSpace(new.Type)) {
		out = append(out, col+" SET DATA TYPE "+new.Type)
	}
	if old.Nullable != new.Nullable {
		if new.Nullable {
			out = append(out, col+" DROP NOT NULL")
		} else {
			out = append(out, col+" SET NOT NULL")
		}
	}
	if od, nd := strings.TrimSpace(old.Default), strings.TrimSpace(new.Default); od != nd {
		if nd != "" {
			return nil, fmt.Errorf("Snowflake cannot change the default of an existing column (%q); it can only drop it", new.Name)
		}
		out = append(out, col+" DROP DEFAULT")
	}
	return out, nil
}

// endpoint: host is the account identifier (myorg-myaccount), a full Snowflake host, or a custom endpoint.
func endpoint(c config.Connection) (base, account string, err error) {
	h := strings.TrimSpace(c.Host)
	if h == "" {
		return "", "", fmt.Errorf("connection %q: host must be the Snowflake account identifier (myorg-myaccount)", c.Name)
	}
	if !strings.Contains(h, "://") && !strings.Contains(h, ":") && c.Port == 0 {
		if strings.HasSuffix(strings.ToLower(h), ".snowflakecomputing.com") {
			return "https://" + h, h[:len(h)-len(".snowflakecomputing.com")], nil
		}
		if h != "localhost" && net.ParseIP(h) == nil {
			return "https://" + h + ".snowflakecomputing.com", h, nil
		}
	}
	scheme, host, port, err := config.SplitEndpointHost(h)
	if err != nil {
		return "", "", fmt.Errorf("connection %q: host: %w", c.Name, err)
	}
	if scheme == "" {
		scheme = "http"
		switch c.SSLMode {
		case "require", "verify-ca", "verify-full", "verify-identity":
			scheme = "https"
		}
	}
	if port == "" && c.Port != 0 {
		port = strconv.Itoa(c.Port)
	}
	account = c.Options["account"]
	if account == "" {
		account = host
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	}
	return scheme + "://" + host, account, nil
}

func (drv) Open(ctx context.Context, c config.Connection, dial db.DialFunc) (db.Session, error) {
	base, account, err := endpoint(c)
	if err != nil {
		return nil, err
	}
	cl := &client{base: base, warehouse: c.Options["warehouse"], role: c.Options["role"]}
	switch {
	case c.SSLKey != "":
		if c.User == "" {
			return nil, fmt.Errorf("connection %q: key-pair authentication needs the user", c.Name)
		}
		key, err := loadKey(c.SSLKey)
		if err != nil {
			return nil, fmt.Errorf("connection %q: %w", c.Name, err)
		}
		cl.token = (&keyPair{key: key, account: account, user: c.User, now: time.Now}).token
	case c.Password != "":
		tok := c.Password
		cl.token = func() (string, string, error) { return tok, "", nil } // Snowflake tells a PAT from an OAuth token itself
	default:
		return nil, fmt.Errorf("connection %q: Snowflake's SQL API takes no password login: put a programmatic access token (or OAuth token) in the password field, or set ssl_key to a key-pair private key", c.Name)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	dial.Use(tr)
	cl.hc = &http.Client{Transport: tr, Timeout: 10 * time.Minute}
	database, schema := c.Database, c.Options["schema"]
	cl.database, cl.schema = func() string { return database }, func() string { return schema }
	octx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	res, err := cl.Query(octx, "SELECT CURRENT_VERSION(), CURRENT_DATABASE(), CURRENT_SCHEMA()", nil, 0)
	if err != nil {
		return nil, fmt.Errorf("connect to Snowflake %s: %w", account, errors.New(strings.TrimPrefix(err.Error(), "query: ")))
	}
	info := "Snowflake"
	if len(res.Rows) == 1 && len(res.Rows[0]) == 3 {
		r := res.Rows[0]
		info += " " + sqlbase.Str(r[0])
		if database == "" {
			database = sqlbase.Str(r[1])
		}
		if schema == "" {
			schema = sqlbase.Str(r[2])
		}
	}
	s := sqlbase.Open(engine, c, cl, info, database, schema)
	b := sqlbase.Base(s)
	cl.database, cl.schema = b.CurrentDatabase, b.CurrentSchema
	for _, st := range c.Bootstrap { // each request is its own session: only statements with a lasting effect matter
		if _, err := cl.Query(octx, st, nil, 1); err != nil {
			return nil, fmt.Errorf("bootstrap (%s): %w", st, err)
		}
	}
	return s, nil
}

// col finds a column of a SHOW result by name (their order differs between Snowflake versions).
func col(res *db.Result, name string) int {
	for i, c := range res.Columns {
		if strings.EqualFold(c.Name, name) {
			return i
		}
	}
	return -1
}

func databases(ctx context.Context, s *sqlbase.Session) ([]string, error) {
	res, err := s.Q(ctx, "SHOW DATABASES")
	if err != nil {
		return nil, fmt.Errorf("list databases: %w", err)
	}
	i := col(res, "name")
	if i < 0 {
		return nil, errors.New("list databases: unexpected answer")
	}
	out := make([]string, len(res.Rows))
	for j, r := range res.Rows {
		out[j] = sqlbase.Str(r[i])
	}
	return out, nil
}

func use(ctx context.Context, s *sqlbase.Session, name string) error {
	prevDB, prevSchema := s.CurrentDatabase(), s.CurrentSchema()
	s.SetCurrent(name, "PUBLIC")
	if _, err := s.Q(ctx, "SELECT 1 FROM "+q(name)+".INFORMATION_SCHEMA.SCHEMATA LIMIT 1"); err != nil {
		s.SetCurrent(prevDB, prevSchema)
		return fmt.Errorf("use %s: %w", name, err)
	}
	return nil
}

func info(s *sqlbase.Session) string { return q(s.CurrentDatabase()) + ".INFORMATION_SCHEMA" }

func schemas(ctx context.Context, s *sqlbase.Session) ([]string, error) {
	res, err := s.Q(ctx, "SELECT SCHEMA_NAME FROM "+info(s)+".SCHEMATA WHERE SCHEMA_NAME <> 'INFORMATION_SCHEMA' ORDER BY SCHEMA_NAME")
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
	return []string{"INFORMATION_SCHEMA"}, nil
}

func objects(ctx context.Context, s *sqlbase.Session, schema string) ([]db.Object, error) {
	res, err := s.Q(ctx, "SELECT TABLE_NAME, TABLE_TYPE, ROW_COUNT FROM "+info(s)+".TABLES WHERE TABLE_SCHEMA = ?"+
		" UNION ALL SELECT SEQUENCE_NAME, 'SEQUENCE', NULL FROM "+info(s)+".SEQUENCES WHERE SEQUENCE_SCHEMA = ? ORDER BY 2, 1", schema, schema)
	if err != nil {
		return nil, fmt.Errorf("list objects: %w", err)
	}
	out := make([]db.Object, 0, len(res.Rows))
	for _, r := range res.Rows {
		k := db.KindTable
		switch sqlbase.Str(r[1]) {
		case "VIEW":
			k = db.KindView
		case "MATERIALIZED VIEW":
			k = db.KindMatView
		case "SEQUENCE":
			k = db.KindSequence
		}
		o := db.Object{ObjRef: db.ObjRef{Schema: schema, Name: sqlbase.Str(r[0]), Kind: k}}
		if r[2] != nil && k == db.KindTable {
			o.Detail = fmt.Sprintf("%d rows", sqlbase.Int(r[2]))
		}
		out = append(out, o)
	}
	return out, nil
}

func full(s *sqlbase.Session, ref db.ObjRef) string {
	return q(s.CurrentDatabase()) + "." + q(ref.Schema) + "." + q(ref.Name)
}

func typeName(typ string, length, precision, scale any) string {
	switch typ {
	case "TEXT":
		if length == nil || sqlbase.Int(length) >= 16777216 {
			return "VARCHAR"
		}
		return fmt.Sprintf("VARCHAR(%d)", sqlbase.Int(length))
	case "NUMBER":
		if precision != nil {
			return fmt.Sprintf("NUMBER(%d,%d)", sqlbase.Int(precision), sqlbase.Int(scale))
		}
	}
	return typ
}

func columns(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.Column, error) {
	res, err := s.Q(ctx, "SELECT COLUMN_NAME, DATA_TYPE, CHARACTER_MAXIMUM_LENGTH, NUMERIC_PRECISION, NUMERIC_SCALE, IS_NULLABLE, COLUMN_DEFAULT, IS_IDENTITY FROM "+
		info(s)+".COLUMNS WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ? ORDER BY ORDINAL_POSITION", ref.Schema, ref.Name)
	if err != nil {
		return nil, fmt.Errorf("columns of %s: %w", ref.Name, err)
	}
	if len(res.Rows) == 0 {
		return nil, nil
	}
	pk := map[string]bool{}
	if keys, err := s.Q(ctx, "SHOW PRIMARY KEYS IN TABLE "+full(s, ref)); err == nil { // a view has none: the error is the answer
		if i := col(keys, "column_name"); i >= 0 {
			for _, r := range keys.Rows {
				pk[sqlbase.Str(r[i])] = true
			}
		}
	}
	fks, _ := foreignKeys(ctx, s, ref)
	out := make([]db.Column, len(res.Rows))
	for i, r := range res.Rows {
		c := db.Column{Name: sqlbase.Str(r[0]), Type: typeName(sqlbase.Str(r[1]), r[2], r[3], r[4]), Nullable: sqlbase.Str(r[5]) == "YES", PK: pk[sqlbase.Str(r[0])]}
		switch {
		case sqlbase.Str(r[7]) == "YES":
			c.Extra = "AUTOINCREMENT"
		case r[6] != nil:
			c.Default, c.HasDef = sqlbase.Str(r[6]), true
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

func foreignKeys(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.ForeignKey, error) {
	res, err := s.Q(ctx, "SHOW IMPORTED KEYS IN TABLE "+full(s, ref))
	if err != nil {
		return nil, fmt.Errorf("foreign keys of %s: %w", ref.Name, err)
	}
	name, from, sch, tbl, to, upd, del := col(res, "fk_name"), col(res, "fk_column_name"), col(res, "pk_schema_name"), col(res, "pk_table_name"), col(res, "pk_column_name"), col(res, "update_rule"), col(res, "delete_rule")
	if name < 0 || from < 0 || tbl < 0 || to < 0 {
		return nil, nil
	}
	var out []db.ForeignKey
	for _, r := range res.Rows {
		n := sqlbase.Str(r[name])
		if len(out) == 0 || out[len(out)-1].Name != n {
			fk := db.ForeignKey{Name: n, RefTable: sqlbase.Str(r[tbl])}
			if sch >= 0 {
				fk.RefSchema = sqlbase.Str(r[sch])
			}
			if upd >= 0 {
				fk.OnUpdate = sqlbase.Str(r[upd])
			}
			if del >= 0 {
				fk.OnDelete = sqlbase.Str(r[del])
			}
			out = append(out, fk)
		}
		fk := &out[len(out)-1]
		fk.Columns, fk.RefColumns = append(fk.Columns, sqlbase.Str(r[from])), append(fk.RefColumns, sqlbase.Str(r[to]))
	}
	return out, nil
}

var ddlType = map[db.Kind]string{db.KindTable: "TABLE", "": "TABLE", db.KindView: "VIEW", db.KindMatView: "VIEW", db.KindSequence: "SEQUENCE", db.KindFunction: "FUNCTION", db.KindProcedure: "PROCEDURE"}

func ddl(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (string, error) {
	typ, ok := ddlType[ref.Kind]
	if !ok {
		return "", fmt.Errorf("Snowflake: the definition of a %s cannot be read", ref.Kind)
	}
	res, err := s.Q(ctx, "SELECT GET_DDL(?, ?)", typ, full(s, ref))
	if err != nil {
		return "", fmt.Errorf("definition of %s: %w", ref.Name, err)
	}
	if len(res.Rows) == 0 || res.Rows[0][0] == nil {
		return "", fmt.Errorf("definition of %s: not found", ref.Name)
	}
	return db.QualifyCreate("snowflake", strings.TrimSpace(sqlbase.Str(res.Rows[0][0])), ref.Schema), nil // GET_DDL names no schema
}

func estimate(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (int64, bool) {
	res, err := s.Q(ctx, "SELECT ROW_COUNT FROM "+info(s)+".TABLES WHERE TABLE_SCHEMA = ? AND TABLE_NAME = ?", ref.Schema, ref.Name)
	if err != nil || len(res.Rows) != 1 || res.Rows[0][0] == nil {
		return 0, false
	}
	return sqlbase.Int(res.Rows[0][0]), true
}

func admin(s *sqlbase.Session, op db.AdminOp, ref db.ObjRef, opts map[string]string) ([]db.Statement, bool, error) {
	switch op {
	case db.OpCreateDatabase:
		if strings.TrimSpace(ref.Name) == "" {
			return nil, true, errors.New("create database needs a name")
		}
		return sqlbase.Stmts("CREATE DATABASE " + q(ref.Name)), true, nil
	case db.OpDropDatabase:
		return sqlbase.Stmts("DROP DATABASE " + q(ref.Name)), true, nil
	case db.OpRenameDatabase:
		if opts["new_name"] == "" {
			return nil, true, errors.New("rename needs a new name")
		}
		return sqlbase.Stmts("ALTER DATABASE " + q(ref.Name) + " RENAME TO " + q(opts["new_name"])), true, nil
	case db.OpRenameObject:
		if opts["new_name"] == "" {
			return nil, true, errors.New("rename needs a new name")
		}
		if kw, ok := map[db.Kind]string{db.KindView: "VIEW", db.KindSequence: "SEQUENCE", db.KindMatView: "MATERIALIZED VIEW"}[ref.Kind]; ok {
			return sqlbase.Stmts("ALTER " + kw + " " + dialect.QualifiedName(ref) + " RENAME TO " + q(opts["new_name"])), true, nil
		}
	}
	return nil, false, nil
}
