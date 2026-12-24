// Package redshift is a capability profile of the postgres driver: same protocol and dialect, its own
// name and the capabilities it really has.
package redshift

import (
	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/postgres"
)

func init() { db.Register(postgres.New(config.Redshift, adjust)) }

// No indexes, no pg_stat_activity, EXPLAIN is plain text, and a backslash always escapes in a string.
func adjust(c *db.Capabilities) {
	c.Triggers, c.MatViews, c.Indexes, c.ProcessList, c.Explain, c.Strings = false, false, false, false, "text", db.LexRedshift
	// Not PostgreSQL's list: Redshift has no serial, money, uuid, json, bytea, network types or xml, an interval column has to say
	// which kind it is, and text would be a varchar(256).
	c.Types = []string{"bigint", "integer", "smallint", "varchar(255)", "varchar(max)", "char(1)", "boolean", "numeric(10,2)", "real", "double precision", "date", "time", "timetz", "timestamp", "timestamptz",
		"interval year to month", "interval day to second", "super", "varbyte", "geometry", "geography", "hllsketch"}
}
