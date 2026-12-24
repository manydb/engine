package menus

import (
	"fmt"

	"manydb/internal/backup"
	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/querybuild"
)

// EngineName is the display name of each driver.
var EngineName = map[string]string{
	config.Postgres: "Postgres", config.MySQL: "MySQL", config.MariaDB: "MariaDB", config.ClickHouse: "ClickHouse", config.Cassandra: "Cassandra",
	config.DynamoDB: "DynamoDB", config.Redis: "Redis", config.Mongo: "MongoDB",
	config.Redshift: "Redshift", config.Greenplum: "Greenplum", config.Vertica: "Vertica", config.SingleStore: "SingleStore",
	config.Cockroach: "CockroachDB",
	config.SQLite:    "SQLite", config.DuckDB: "DuckDB", config.MSSQL: "SQL Server", config.Oracle: "Oracle", config.Snowflake: "Snowflake", config.BigQuery: "BigQuery",
	config.LibSQL: "libSQL", config.Turso: "Turso", config.D1: "Cloudflare D1", config.Athena: "Athena", config.Elastic: "Elasticsearch", config.InfluxDB: "InfluxDB",
}

// Cannot is the sentence for something manydb has no way to do on an engine.
func Cannot(driver, what string) string {
	return fmt.Sprintf("manydb cannot %s on %s", what, EngineName[driver])
}

// Refused is what a connection has no use for: the action, and the sentence that answers it in place of its dialog. It is the
// one list of both UIs: the terminal asks it before it opens a form, the web gets it with the session. serverBackup is whether
// the session is a db.SQLBackup.
func Refused(conn config.Connection, c db.Capabilities, serverBackup bool) map[string]string {
	d, out := conn.Driver, map[string]string{}
	no := func(refuse bool, why string, actions ...string) {
		for _, a := range actions {
			if refuse && out[a] == "" { // the first reason is the one that is said
				out[a] = why
			}
		}
	}
	no(!c.Users, "user management is not supported by "+d, "users")
	no(!c.ProcessList, "the process list is not supported by "+d, "process_list")
	no(c.Editor != "sql", "schema diff is for SQL engines", "schema_diff")
	no(c.NoDesign, Cannot(d, "change tables"), "schema_diff")
	no(c.NoEdit, Cannot(d, "change rows"), "data_diff")
	no(c.NoEdit, Cannot(d, "add rows"), "fake_rows")
	no(c.NoEdit, Cannot(d, "import rows"), "import")
	no(c.NoEdit || c.NoBulkUpdate, Cannot(d, "update rows in bulk"), "bulk_update")
	no(c.NoDesign, Cannot(d, "design tables"), "new_table")
	no(c.Editor != "sql", d+" has no table designer; use the editor to create keys/collections", "new_table")
	switch {
	case c.Schemas:
		no(c.NoSchemaDDL, db.SchemaIsUser, "new_schema", "drop_schema")
	case c.NoDatabases || c.NoNewDB:
		no(true, d+" has no schemas", "new_schema", "drop_schema")
	default:
		no(true, d+" has no schemas: a schema is a "+c.DatabaseNoun+" here", "new_schema", "drop_schema")
	}
	no(c.NoDatabases || c.NoNewDB, Cannot(d, "create a "+c.DatabaseNoun), "new_database")
	no(!c.Triggers, d+" has no triggers", "triggers")
	no(!c.Indexes, d+" has no Index tab", "show_index")
	no(!c.Document, "Json and Tree views are for document engines (MongoDB, Redis, DynamoDB, Elasticsearch)", "show_json", "show_tree")
	no(db.ExplainStatement(c.ExplainMode(), "SELECT 1") == "", "explain is not available for "+d, "explain")
	no(!querybuild.Supported(c.Dialect), "the query builder needs an engine with SQL joins", "query_builder")
	no(conn.ReadOnly, db.ReadOnlyRefusal, "new_table", "import") // after the reasons above: they are the engine's
	if !serverBackup {
		no(backup.ToolFor(d, false).Name == "", "backup is not supported for "+d, "backup", "restore")
	}
	no(d == config.Redis, backup.ErrRedisRestore.Error(), "restore")
	// the dump tools log in on their own, so the driver-level read-only guard does not apply
	no(conn.ReadOnly, conn.Name+" is read-only: backup and restore are refused", "backup", "restore")
	if err := backup.CheckRoute(conn); err != nil && !serverBackup {
		no(true, err.Error(), "backup", "restore")
	}
	return out
}
