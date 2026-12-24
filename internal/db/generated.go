package db

import "strings"

// Generated: the server computes the column, from others or as a period of a SQL Server temporal or ledger table, and refuses a value for it.
func (c Column) Generated() bool {
	x := strings.ToUpper(c.Extra)
	for _, p := range []string{"GENERATED ALWAYS AS (", "AS ", "MATERIALIZED ", "ALIAS ", "GENERATED ALWAYS AS ROW ", "GENERATED ALWAYS AS TRANSACTION_ID ", "GENERATED ALWAYS AS SEQUENCE_NUMBER "} { // SQL Server says AS and the last three, ClickHouse MATERIALIZED and ALIAS
		if strings.HasPrefix(x, p) {
			return true
		}
	}
	return false
}

// AlwaysIdentity: the server numbers the column itself and refuses a value unless it is told to keep it
// (Change.KeepIdentity).
func (c Column) AlwaysIdentity() bool {
	x := strings.ToUpper(c.Extra)
	return strings.HasPrefix(x, "GENERATED ALWAYS AS IDENTITY") || strings.HasPrefix(x, "IDENTITY(")
}
