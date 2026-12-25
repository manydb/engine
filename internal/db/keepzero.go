package db

import "strings"

// MySQL and MariaDB take a 0 for an AUTO_INCREMENT column as "the next number". These two stand around the INSERT that copies a
// row which has a 0 there, as mysqldump does it, and around the ALTER that gives a column AUTO_INCREMENT: the session's own sql_mode is
// back after them, and so is the variable.
const (
	KeepZero    = "SET @manydb_sql_mode = @@SESSION.sql_mode, SESSION sql_mode = CONCAT(@@SESSION.sql_mode, ',NO_AUTO_VALUE_ON_ZERO')"
	KeepZeroEnd = "SET SESSION sql_mode = @manydb_sql_mode, @manydb_sql_mode = NULL"
)

// These two stand around the ALTER that does nothing but give a column AUTO_INCREMENT or take it away: MySQL refuses it for a column of a
// foreign key (errors 1832 and 1833), on either side, while the keys are checked. The keys and the values stay as they are, and the
// server still refuses a type that does not fit the key.
const (
	KeysOff = "SET @manydb_key_checks = @@SESSION.foreign_key_checks, SESSION foreign_key_checks = 0"
	KeysOn  = "SET SESSION foreign_key_checks = @manydb_key_checks, @manydb_key_checks = NULL"
)

// AutoIncrement: MySQL or MariaDB numbers the column for a row that has no number, or a 0, there.
func (c Column) AutoIncrement() bool {
	return strings.HasPrefix(strings.ToLower(c.Extra), "auto_increment")
}
