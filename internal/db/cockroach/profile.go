// Package cockroach is a profile of the postgres driver: CockroachDB speaks the PostgreSQL wire protocol and
// most of pg_catalog. Where its catalog differs the postgres session branches on its name (crdb_internal,
// SHOW QUERIES, its EXPLAIN tree).
package cockroach

import (
	"slices"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/postgres"
)

func init() { db.Register(postgres.New(config.Cockroach, adjust)) }

// Every capability is on: CockroachDB has triggers (24.3+), functions, procedures, sequences, schemas,
// matviews, roles and a cancellable query list. Columns are reordered by rebuilding the table (see
// crdbRebuild in the postgres package). Its EXPLAIN is a text tree, parsed by ExplainTree("cockroach").
func adjust(c *db.Capabilities) {
	c.ReorderColumns, c.MoveRebuilds, c.Explain = true, true, "cockroach"
	c.Types = slices.DeleteFunc(db.DefaultTypes("postgres"), func(t string) bool { // PostgreSQL's that CockroachDB does not have
		return slices.Contains([]string{"money", "cidr", "macaddr", "xml"}, t)
	})
}
