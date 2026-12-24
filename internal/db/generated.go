package db

import "strings"

// NotVisible ends the Extra of a column that SELECT * leaves out on CockroachDB.
const NotVisible = "NOT VISIBLE"

// Own is Extra without NotVisible, and says whether that was there.
func (c Column) Own() (extra string, notVisible bool) {
	x := strings.TrimSpace(c.Extra)
	if n := len(x) - len(NotVisible); n >= 0 && strings.EqualFold(x[n:], NotVisible) && (n == 0 || x[n-1] == ' ') {
		return strings.TrimSpace(x[:n]), true
	}
	return c.Extra, false
}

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

// Unreadable: an EPHEMERAL column of ClickHouse is only there for an INSERT to name. It holds nothing, and a SELECT of it is an error.
func (c Column) Unreadable() bool { return strings.HasPrefix(c.Extra, "EPHEMERAL ") }

// Derived: a column of ClickHouse that SELECT * leaves out and that adds nothing to a row: a copy of the row gets it from the
// server, and an edit finds the row by the others.
func (c Column) Derived() bool {
	return c.Unreadable() || strings.HasPrefix(c.Extra, "MATERIALIZED ") || strings.HasPrefix(c.Extra, "ALIAS ")
}

// AlwaysIdentity: the server numbers the column itself and refuses a value unless it is told to keep it
// (Change.KeepIdentity).
func (c Column) AlwaysIdentity() bool {
	x := strings.ToUpper(c.Extra)
	return strings.HasPrefix(x, "GENERATED ALWAYS AS IDENTITY") || strings.HasPrefix(x, "IDENTITY(")
}
