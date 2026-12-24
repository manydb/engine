package db

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const useGap = `(?:\s|--[^\n]*(?:\n|$)|#[^\n]*(?:\n|$)|/\*(?:[^*]|\*+[^*/])*\*+/)`

// useRe is one USE with comments around it. The name may be quoted the MySQL way, in brackets or in double quotes.
var useRe = regexp.MustCompile("(?i)^" + useGap + "*use" + useGap + "+(?:`((?:[^`]|``)+)`|\\[((?:[^\\]]|\\]\\])+)\\]|\"((?:[^\"]|\"\")+)\"|([^\\s;`\"\\[/]+))(?:;|" + useGap + ")*$")

// UseTarget is the database a USE statement of MySQL or SQL Server names. The drivers switch the whole session to it:
// sent as it is, it would change one connection of the pool, and the next statement would run in the database before.
func UseTarget(stmt string) (string, bool) {
	m := useRe.FindStringSubmatch(stmt)
	if m == nil {
		return "", false
	}
	return strings.ReplaceAll(m[1], "``", "`") + strings.ReplaceAll(m[2], "]]", "]") + strings.ReplaceAll(m[3], `""`, `"`) + m[4], true
}

// SwitchesDatabase reports a statement that moves the session to another database when it does not run on a connection
// of its own: what the other tabs show then belongs to the database before.
func SwitchesDatabase(dialect, stmt string) bool {
	if dialect == "snowflake" { // each request is its own session there
		return false
	}
	w := upper(scan(dialect, stmt))
	return len(w) > 1 && (w[0] == "USE" || dialect == "redis" && w[0] == "SELECT")
}

// LostSetting is the note under a SET that ran alone on a pooled connection: it is over with that run, which matters
// most when it was meant to change where the next statement looks for its tables. "" when there is nothing to say.
func LostSetting(dialect string, stmts []Stmt) string {
	if len(stmts) == 0 || !ChangesSession(dialect, stmts[len(stmts)-1].Text) || TxVerb(dialect, stmts[len(stmts)-1].Text) != 0 {
		return ""
	}
	last := stmts[len(stmts)-1].Text
	w := upper(scan(dialect, last))
	if w[0] != "SET" || dialect == "mysql" && hasAny(w, "GLOBAL", "PERSIST", "PERSIST_ONLY", "PASSWORD", "DEFAULT") { // those stay
		return ""
	}
	if MovesNames(dialect, last) {
		return "This held for this run only: the next one looks for its tables where it did before. Switch the schema in the sidebar, or pin the tab and run it again."
	}
	return "This held for this run only. Pin the tab and run it again to keep it."
}

// ChangesObjects reports a statement after which the list of tables, or a table's columns, may not be what it was. The
// end of a transaction counts too: that is when the others see the DDL in it.
func ChangesObjects(dialect, stmt string) bool {
	w := upper(scan(dialect, stmt))
	if len(w) == 0 {
		return false
	}
	switch w[0] {
	case "CREATE", "ALTER", "DROP", "RENAME", "UNDROP", "EXEC", "EXECUTE", "CALL", "DO":
		return true
	case "SELECT", "WITH":
		return (dialect == "postgres" || dialect == "mssql") && hasAny(w, "INTO")
	}
	if dialect == "mongo" {
		return hasAny(w, "CREATECOLLECTION", "CREATEVIEW", "RENAMECOLLECTION", "DROP", "DROPDATABASE")
	}
	if Compound(dialect, stmt) {
		return hasAny(w, "CREATE", "ALTER", "DROP", "RENAME", "EXEC", "EXECUTE", "CALL", "INTO", "COMMIT", "ROLLBACK")
	}
	return TxVerb(dialect, stmt) == -1
}

// CopyPrefix starts the name of the table SQLite's rows are copied into when a schema diff has to make a table again.
const CopyPrefix = "manydb_new_"

// AsidePrefix starts the name that a DuckDB table has while its rows move to a new one, which takes its name: a column that an index
// is on cannot be dropped in the transaction that drops the index.
const AsidePrefix = "manydb_old_"

// fillsCopy reports a statement that makes or fills that copy. The DROP TABLE of the original comes after it.
func fillsCopy(dialect, stmt string) bool {
	if dialect == "duckdb" && strings.Contains(stmt, `"`+AsidePrefix) {
		w := upper(scanN(dialect, stmt, 1))
		return len(w) > 0 && w[0] == "INSERT"
	}
	if dialect != "sqlite" || !strings.Contains(stmt, `"`+CopyPrefix) {
		return false
	}
	w := upper(scanN(dialect, stmt, 1))
	return len(w) > 0 && (w[0] == "CREATE" || w[0] == "INSERT")
}

var makesCopyRe = regexp.MustCompile("(?i)^" + useGap + `*(create\s+table|insert\s+into)\s+("` + CopyPrefix + `(?:[^"]|"")*")`)

// DropFailedCopy drops the empty copy that a run leaves behind when filling it fails, so that the same statements can be run
// again. before is the statement that ran just ahead of failed in the same run: only a copy that it made is dropped. The answer
// is for the reader, "" when there was nothing to do.
func DropFailedCopy(sess Session, before, failed string) string {
	if d := sess.Caps().Dialect; !fillsCopy(d, before) || !fillsCopy(d, failed) {
		return ""
	}
	made, filled := makesCopyRe.FindStringSubmatch(before), makesCopyRe.FindStringSubmatch(failed)
	if made == nil || filled == nil || made[2] != filled[2] || !strings.EqualFold(made[1][:6], "create") || !strings.EqualFold(filled[1][:6], "insert") {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // of its own: the run may have been cancelled
	defer cancel()
	if _, err := sess.Exec(ctx, "DROP TABLE "+made[2], 0); err != nil {
		return fmt.Sprintf("The copy %s is still there (%v): drop it before you run this again.", made[2], err)
	}
	return fmt.Sprintf("The copy %s was dropped again.", made[2])
}

// HaltsRun reports a statement whose failure ends the run, whatever return_on_error says: the ones after it would run in
// the database or schema before, or drop a table whose rows were not copied.
func HaltsRun(dialect, stmt string) bool {
	return MovesNames(dialect, stmt) || SwitchesDatabase(dialect, stmt) || fillsCopy(dialect, stmt)
}

// NotRun is what a run says about the n statements it did not send after stmt failed (HaltsRun).
func NotRun(dialect, stmt string, n int) string {
	what, why := fmt.Sprintf("The %d statements after it were", n), "they would have run in the wrong place."
	if n == 1 {
		what, why = "The statement after it was", "it would have run in the wrong place."
	}
	if fillsCopy(dialect, stmt) {
		why = "the table would have been dropped without a copy of its rows."
		if dialect == "duckdb" {
			why += " They are in the table that the statement reads: drop the new, empty one and give that one its name back."
		}
	}
	return what + " not run: " + why
}
