package ui

import (
	"slices"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/menus"
)

// families are the capabilities of one engine of each kind, as its driver reports them.
var families = []struct {
	driver string
	caps   db.Capabilities
}{
	{config.Postgres, db.Capabilities{Schemas: true, Indexes: true, Triggers: true, ForeignKeys: true, Views: true, MatViews: true, Functions: true, Sequences: true, RenameDB: true, Transactions: true, ProcessList: true, Users: true, Editor: "sql", Dialect: "postgres", DatabaseNoun: "database", Cascade: true}},
	{config.MySQL, db.Capabilities{Indexes: true, Triggers: true, ForeignKeys: true, Views: true, Functions: true, ReorderColumns: true, Transactions: true, ProcessList: true, Users: true, Editor: "sql", Dialect: "mysql", DatabaseNoun: "database"}},
	{config.ClickHouse, db.Capabilities{Views: true, MatViews: true, ReorderColumns: true, RenameDB: true, ProcessList: true, Editor: "sql", Dialect: "clickhouse", DatabaseNoun: "database"}},
	{config.SQLite, db.Capabilities{Indexes: true, Triggers: true, ForeignKeys: true, Views: true, Transactions: true, Editor: "sql", Dialect: "sqlite", DatabaseNoun: "database", NoDatabases: true, Explain: "sqlite"}},
	{config.DuckDB, db.Capabilities{Schemas: true, Indexes: true, ForeignKeys: true, Views: true, Sequences: true, Transactions: true, Editor: "sql", Dialect: "duckdb", DatabaseNoun: "database", NoDatabases: true, Explain: "duckdb"}},
	{config.MSSQL, db.Capabilities{Schemas: true, Indexes: true, Triggers: true, ForeignKeys: true, Views: true, Functions: true, Sequences: true, Transactions: true, ProcessList: true, RenameDB: true, Editor: "sql", Dialect: "mssql", DatabaseNoun: "database", Explain: "none"}},
	{config.Oracle, db.Capabilities{Schemas: true, Indexes: true, Triggers: true, ForeignKeys: true, Views: true, MatViews: true, Functions: true, Sequences: true, Transactions: true, Editor: "sql", Dialect: "oracle", DatabaseNoun: "database", Explain: "none", Cascade: true, NoSchemaDDL: true, NoDatabases: true}},
	{config.BigQuery, db.Capabilities{Schemas: true, Views: true, MatViews: true, ForeignKeys: true, Editor: "sql", Dialect: "bigquery", DatabaseNoun: "project", NoDatabases: true, Explain: "none"}},
	{config.Cassandra, db.Capabilities{Indexes: true, Triggers: true, MatViews: true, Functions: true, Editor: "sql", Dialect: "cql", DatabaseNoun: "keyspace"}},
	{config.Athena, db.Capabilities{Views: true, NoEdit: true, NoDesign: true, NoDrop: true, NoDatabases: true, Editor: "sql", Dialect: "athena", DatabaseNoun: "database", Explain: "text"}},
	{config.DynamoDB, db.Capabilities{Indexes: true, Transactions: true, Document: true, Editor: "sql", Dialect: "partiql", DatabaseNoun: "region", NoDatabases: true, NoBulkUpdate: true}},
	{config.Mongo, db.Capabilities{Indexes: true, Views: true, Document: true, ProcessList: true, NoBulkUpdate: true, Editor: "mongo", Dialect: "mongo", DatabaseNoun: "database"}},
	{config.Redis, db.Capabilities{Transactions: true, ProcessList: true, Document: true, Editor: "redis", Dialect: "redis", DatabaseNoun: "db index", NoNewDB: true, NoBulkUpdate: true}},
	{config.Elastic, db.Capabilities{Document: true, Editor: "sql", Dialect: "elasticsearch", DatabaseNoun: "cluster", Explain: "none", NoDesign: true, NoDatabases: true, NoBulkUpdate: true}},
	{config.InfluxDB, db.Capabilities{Editor: "sql", Dialect: "influxql", DatabaseNoun: "database", Explain: "text", NoEdit: true, NoDesign: true, NoDrop: true, NoDatabases: true, NoBulkUpdate: true}},
}

// TestParityRefused: what an engine has no use for is answered with the sentence of menus.Refused before anything opens, and
// nothing else is. The web gets the same list with the session (web.TestParityRefused).
func TestParityRefused(t *testing.T) {
	var actions []string // everything that any connection refuses
	for a := range menus.Refused(config.Connection{Driver: config.Athena, ReadOnly: true}, db.Capabilities{NoEdit: true, NoDesign: true, NoDatabases: true, Explain: "none"}, false) {
		actions = append(actions, a)
	}
	slices.Sort(actions)
	for _, f := range families {
		t.Run(f.driver, func(t *testing.T) {
			h := newHarness(t, nil)
			h.connect()
			h.openCustomers()
			w := h.a.ws()
			w.caps, w.conn.Driver = f.caps, f.driver
			want := menus.Refused(w.conn, w.caps, false)
			said := map[string]bool{}
			for _, why := range want {
				said[why] = true
			}
			direct := map[string]func(){ // menu entries without an action of the keymap, and one that is the sidebar's
				"new_schema": func() { h.pump(w.sb.newSchema()) }, "drop_schema": func() { h.pump(w.sb.dropSchema()) }, "new_database": func() { h.pump(w.sb.newDatabase()) }, "new_table": func() { h.pump(w.newTableDialog()) },
			}
			for _, a := range actions {
				if a == "explain" { // answered by an SQL editor
					h.run("new_query_tab")
					w.tab().(*queryTab).ed.SetText("SELECT 1")
				}
				h.a.toast = ""
				tabs, view := len(w.tabs), 0
				if tt, ok := w.tab().(*tableTab); ok {
					view = tt.view
				}
				if do := direct[a]; do != nil {
					do()
				} else {
					h.run(a)
				}
				got, opened := h.a.toast, len(h.a.overlays) > 0 || len(w.tabs) != tabs
				if tt, ok := w.tab().(*tableTab); ok && tt.view != view {
					opened = true
					h.run("show_data")
				}
				if why := want[a]; why != "" && (got != why || opened) {
					t.Errorf("%s: said %q (opened: %v), want %q", a, got, opened, why)
				} else if why == "" && said[got] {
					t.Errorf("%s is refused with %q", a, got)
				}
				for i := 0; len(h.a.overlays) > 0 && i < 5; i++ {
					h.press("esc")
				}
				if a == "explain" || a == "query_builder" && opened {
					h.run("close_tab")
				}
			}
			// what a menu offers is not refused. New table… is the exception: on MongoDB and Redis it says where to create one instead
			for name, list := range menus.All() {
				for _, kind := range []string{"table", "view", "database"} {
					for _, it := range menus.Filter(list, menus.Env{Kind: kind, Caps: menus.KindCaps(capsMap(w.caps), kind, nil), Editable: !w.caps.NoEdit}) {
						if why := want[it.Action]; why != "" && it.Action != "new_table" {
							t.Errorf("menus.%s offers %s, which is refused: %s", name, it.Label, why)
						}
					}
				}
			}
		})
	}
}
