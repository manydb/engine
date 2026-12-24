package db

import (
	"context"
	"strings"
)

// SystemSchemaLister lists the server's own schemas (pg_catalog, information_schema, ...), which Session.Schemas leaves out:
// what walks every schema (search, diagram, schema diff, export) never meets them. Only the UIs' schema lists ask for
// them, for [sidebar] load_system_schemas. Schemas that never hold anything to read (pg_toast, the temporary ones of other
// sessions) are in neither list.
type SystemSchemaLister interface {
	SystemSchemas(ctx context.Context) ([]string, error)
}

// SystemSchemas is the server's own schemas, nil for an engine that has none.
func SystemSchemas(ctx context.Context, sess Session) ([]string, error) {
	l, ok := sess.(SystemSchemaLister)
	if !ok || !sess.Caps().Schemas {
		return nil, nil
	}
	return l.SystemSchemas(ctx)
}

// SystemNote is why a change of something in schema is not offered.
func SystemNote(schema string) string {
	return schema + " belongs to the server: its tables are only read here"
}

// SystemTables says that what is in schema is the server's own and is only read here: no edits, no other structure, no drop.
// The servers refuse all of that, but for a few things that PostgreSQL lets a superuser do; the SQL editor still sends what is
// typed. Oracle is not here: its own users include SYSTEM, which people work in. The browser has the same rule (utils/system.ts).
func SystemTables(dialect, schema string) bool {
	switch dialect {
	case "postgres": // a temporary table is the user's
		return strings.HasPrefix(schema, "pg_") && !strings.HasPrefix(schema, "pg_temp") || schema == "information_schema" || schema == "crdb_internal"
	case "duckdb":
		return schema == "information_schema" || schema == "pg_catalog"
	case "mssql":
		return schema == "INFORMATION_SCHEMA" || schema == "sys"
	case "snowflake":
		return schema == "INFORMATION_SCHEMA"
	}
	return false
}
