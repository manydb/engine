package db

import (
	"slices"
	"testing"
)

func TestEscapesReadOnly(t *testing.T) {
	for _, c := range []struct{ dialect, sql, want string }{
		{"postgres", "SELECT dblink_exec('x', 'y')", "dblink_exec"},
		{"postgres", `SELECT public . "dblink_exec" /* c */ ('x', 'y')`, "dblink_exec"},
		{"postgres", "SELECT set_config('default_transaction_read_only', 'off', false)", "set_config"},
		{"postgres", "SELECT lo_export(1, '/x')", "lo_export"},
		{"postgres", "SELECT pg_create_physical_replication_slot('x')", "pg_create_physical_replication_slot"},
		{"postgres", "SELECT * FROM pg_logical_slot_get_changes('x', NULL, NULL)", "pg_logical_slot_get_changes"},
		{"postgres", "SELECT pg_stat_reset()", "pg_stat_reset"},
		{"postgres", "SELECT * FROM pg_replication_slots", ""},
		{"postgres", `SELECT U&"\0064blink"('x')`, "a unicode-escaped identifier"},
		{"postgres", "SELECT 'dblink_exec(1)', dblink FROM t -- dblink(1)", ""},
		{"postgres", "SELECT lo_get(1), nextval('s')", ""}, // reads, and the server stops nextval
		{"mysql", "SELECT sys_exec('x')", "sys_exec"},
		{"mariadb", "SELECT `sys_eval`('x')", "sys_eval"},
		{"mssql", "SELECT * FROM OPENQUERY(s, 'x')", "openquery"},
		{"sqlite", "SELECT dblink_exec('x')", ""},
	} {
		if got := EscapesReadOnly(c.dialect, c.sql); got != c.want {
			t.Errorf("%s %q: %q, want %q", c.dialect, c.sql, got, c.want)
		}
	}
}

func TestCalledNames(t *testing.T) {
	got, ok := CalledNames("postgres", `SELECT Count(*), app."Fn" (1), 'no(1)' FROM t WHERE id IN (1, f$2(3)) -- c(1)`)
	if want := []string{"count", "fn", "in", "f$2"}; !ok || !slices.Equal(got, want) {
		t.Errorf("%q %v, want %q", got, ok, want)
	}
	if _, ok := CalledNames("postgres", `SELECT "my fn"/**/(1)`); ok {
		t.Error("a quoted name with a space cannot be looked up")
	}
	if _, ok := CalledNames("postgres", `SELECT "my col" FROM t`); !ok {
		t.Error("a column is no call")
	}
}

func TestSideEffectsThatOutliveAReadOnlyTransaction(t *testing.T) {
	for _, fn := range []string{"pg_create_logical_replication_slot", "pg_drop_replication_slot", "pg_copy_physical_replication_slot", "pg_sync_replication_slots",
		"pg_replication_slot_advance", "pg_logical_slot_get_binary_changes", "pg_stat_reset_shared", "pg_import_system_collations", "pg_backup_start",
		"pg_try_advisory_lock", "pg_ls_waldir", "pg_stat_file", "lowrite"} {
		if got := SideEffect("postgres", "SELECT "+fn+"('x')"); got != fn {
			t.Errorf("%s: %q", fn, got)
		}
	}
	for _, q := range []string{"SELECT * FROM pg_stat_activity", "SELECT * FROM pg_logical_slot_peek_changes('x', NULL, NULL)", "SELECT pg_stat_get_db_xact_commit(1)"} {
		if got := SideEffect("postgres", q); got != "" {
			t.Errorf("%s: %q", q, got)
		}
	}
}
