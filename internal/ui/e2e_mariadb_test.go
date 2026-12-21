package ui

import (
	"testing"

	_ "manydb/internal/db/mariadb"
)

func TestE2EMariaDB(t *testing.T) {
	e2eSQL(t, "mariadb", "MANYDB_TEST_URL_MARIADB", "mariadb://manydb:manydb@127.0.0.1:53307/manydb")
}
