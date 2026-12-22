package db

import "strings"

// Generated: the server computes the column from others and refuses a value for it.
func (c Column) Generated() bool {
	x := strings.ToUpper(c.Extra)
	for _, p := range []string{"GENERATED ALWAYS AS (", "AS ", "MATERIALIZED ", "ALIAS "} { // SQL Server says AS, ClickHouse the last two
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
