// Package greenplum is a capability profile of the postgres driver: same protocol and dialect, its own name
// and the capabilities it really has.
package greenplum

import (
	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/postgres"
)

func init() { db.Register(postgres.New(config.Greenplum, nil)) }
