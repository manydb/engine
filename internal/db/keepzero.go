package db

import "strings"

// MySQL and MariaDB take a 0 for an AUTO_INCREMENT column as "the next number". These two stand around the INSERT that copies a
// row which has a 0 there, as mysqldump does it, and around the ALTER that gives a column AUTO_INCREMENT: the session's own sql_mode is
// back after them, and so is the variable.
const (
	KeepZero    = "SET @manydb_sql_mode = @@SESSION.sql_mode, SESSION sql_mode = CONCAT(@@SESSION.sql_mode, ',NO_AUTO_VALUE_ON_ZERO')"
	KeepZeroEnd = "SET SESSION sql_mode = @manydb_sql_mode, @manydb_sql_mode = NULL"
)

// AutoIncrement: MySQL or MariaDB numbers the column for a row that has no number, or a 0, there.
func (c Column) AutoIncrement() bool {
	return strings.HasPrefix(strings.ToLower(c.Extra), "auto_increment")
}
