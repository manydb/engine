package db

import (
	"context"
	"fmt"
	"strconv"
)

// Pinner is implemented by sessions that can lend one dedicated connection. Every Exec on the returned
// Session runs on that connection, so BEGIN, SET and temp tables carry over and ROLLBACK works; Close
// returns the connection (and ends an open transaction) instead of closing the parent session.
type Pinner interface {
	Pin(ctx context.Context) (Session, error)
}

type scriptKey struct{}

// ForScript asks Pin for a connection that runs a whole script, such as a SQL dump, and not the statements of a user
// who may have a transaction open there: Apply then takes structure changes too, and commits each batch.
func ForScript(ctx context.Context) context.Context { return context.WithValue(ctx, scriptKey{}, true) }

// IsForScript is for the drivers' Pin.
func IsForScript(ctx context.Context) bool { return ctx.Value(scriptKey{}) != nil }

// PageStatement wraps a plain read-only SELECT/WITH so one page can be fetched without re-running a
// doubled LIMIT: SELECT * FROM (<stmt>) AS manydb_page LIMIT n OFFSET m. It reports false for anything
// else (several statements, a LIMIT/OFFSET/FETCH/INTO/FOR or top-level ORDER BY present, other verbs, unknown dialect);
// the caller then falls back to the doubled limit.
// shortcut: the subquery re-runs the statement per page; it serves results without an open Cursor.
func PageStatement(dialect, stmt string, limit, offset int) (string, bool) {
	d, ok := DialectFor(dialect)
	if !ok || limit <= 0 || offset < 0 || !IsReadOnly(dialect, stmt) {
		return "", false
	}
	ts := scan(dialect, stmt)
	up := upper(ts)
	if len(up) == 0 || up[0] != "SELECT" && up[0] != "WITH" || hasAny(up, "INTO", "FOR", "LOCK") {
		return "", false
	}
	// A top-level ORDER BY inside the derived table is not binding for the outer query (it may be dropped or
	// merged away), so pages could overlap or skip rows. shortcut: such statements are not paged, hoist it later.
	// A top-level LIMIT/OFFSET/FETCH is the user's own paging; one inside a subquery is fine to wrap.
	for depth, i := 0, 0; i < len(up); i++ {
		switch {
		case up[i] == "(":
			depth++
		case up[i] == ")":
			depth--
		case depth == 0 && (up[i] == "ORDER" || up[i] == "LIMIT" || up[i] == "OFFSET" || up[i] == "FETCH"):
			return "", false
		}
	}
	parts := Split(dialect, stmt)
	if len(parts) != 1 {
		return "", false
	}
	body := parts[0].Text
	as := "AS "
	if d.BareAlias {
		as = ""
	}
	if d.Page != nil {
		return fmt.Sprintf("SELECT * FROM (%s\n) %s%s%s", body, as, d.Quote("manydb_page"), d.Page(limit, offset, false)), true
	}
	return fmt.Sprintf("SELECT * FROM (%s\n) %s%s LIMIT %d OFFSET %d", body, as, d.Quote("manydb_page"), limit, offset), true
}

// LimitStatement adds LIMIT n to a plain read-only SELECT or WITH that has no row limit of its own, for APIs that send
// every row of a result at once. ok is false (and the statement must run as it is) for anything else.
func LimitStatement(dialect, stmt string, n int) (string, bool) {
	if n <= 0 || !IsReadOnly(dialect, stmt) {
		return stmt, false
	}
	up := upper(scan(dialect, stmt))
	if len(up) == 0 || up[0] != "SELECT" && up[0] != "WITH" {
		return stmt, false
	}
	for depth, i := 0, 0; i < len(up); i++ {
		switch {
		case up[i] == "(":
			depth++
		case up[i] == ")":
			depth--
		case depth == 0 && (up[i] == "LIMIT" || up[i] == "OFFSET" || up[i] == "FETCH" || up[i] == "FOR"):
			return stmt, false
		case dialect == "influxql" && depth == 0 && (up[i] == "SLIMIT" || up[i] == "SOFFSET" || up[i] == "TZ"): // LIMIT goes before them
			return stmt, false
		}
	}
	parts := Split(dialect, stmt)
	if len(parts) != 1 {
		return stmt, false
	}
	return parts[0].Text + "\nLIMIT " + strconv.Itoa(n), true // on its own line: the statement may end in a comment
}
