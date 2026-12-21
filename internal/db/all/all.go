// Package all registers the capability-profile drivers; main blank-imports it next to the real ones.
package all

import (
	_ "manydb/internal/db/cockroach"
	_ "manydb/internal/db/greenplum"
	_ "manydb/internal/db/redshift"
	_ "manydb/internal/db/singlestore"
	_ "manydb/internal/db/vertica"
)
