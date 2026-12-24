package mcp

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"manydb/internal/db"
	"manydb/internal/guard"
)

// answer is the result of the last statement of a call, as the client gets it.
func answer(last *db.Result, notice, dialect string) any {
	if last == nil {
		return "no statements"
	}
	room := maxAnswer / (1 + len(last.More))
	rows, size := sizedRows(last, room, dialect)
	message, cut := sizedValue(last.Message, maxValue)
	if cut {
		size = joinNotice(size, "the message is cut and says its full length")
	}
	out := map[string]any{"columns": colNames(last), "rows": rows, "affected": last.Affected, "message": message, "truncated": last.Truncated || size != ""}
	if len(last.More) > 0 { // a procedure or a batch that answers with several
		more := make([]map[string]any, len(last.More))
		for i, m := range last.More {
			rows, cut := sizedRows(m, room, dialect)
			more[i] = map[string]any{"columns": colNames(m), "rows": rows, "truncated": m.Truncated || cut != ""}
			if cut != "" {
				more[i]["notice"] = cut
			}
		}
		out["more_results"] = more
	}
	if notice = joinNotice(notice, size); notice != "" {
		out["notice"] = notice
	}
	return out
}

// runApproved runs an execute_query call. With approval_for_unsafe on, whatever may write is asked first:
//   - a statement that is not read-only, or that calls something known or not known to be harmless (mayWrite);
//   - on servers with a read-only transaction, a call that looks read-only runs inside one, and is asked only when the
//     server finds that it writes after all: a view, an operator or a trigger can hide a function from its text;
//   - in a call that does write, that check is not possible, so there its other statements are asked too.
func (s *Server) runApproved(ctx context.Context, sess db.Session, dialect string, stmts []db.Stmt, connReadOnly bool, ask func(db.Stmt, string) error) (*db.Result, string, error) {
	limit := s.cfg.General.RowLimit
	timed := func() (context.Context, context.CancelFunc) { // the time a person takes to answer does not count
		if t := s.cfg.General.QueryTimeoutSecs; t > 0 {
			return context.WithTimeout(ctx, time.Duration(t)*time.Second)
		}
		return ctx, func() {}
	}
	if s.cfg.MCP.ApprovalForUnsafe {
		_, pins := sess.(db.Pinner)
		// a read_only connection is in the server's read-only mode already
		checked := pins && readOnlyBegin[dialect] != "" && sess.Caps().Transactions && !connReadOnly
		why, writes := make([]string, len(stmts)), false
		for i, st := range stmts {
			c, cancel := timed()
			why[i] = mayWrite(c, sess, dialect, st.Text)
			cancel()
			writes = writes || why[i] != ""
		}
		if checked && !writes {
			c, cancel := timed()
			last, err := runReadOnly(c, sess, dialect, stmts, limit)
			cancel()
			if !refusedAsWrite(err) {
				return last, "", err
			}
			writes = true
		}
		for i, st := range stmts {
			if why[i] == "" && checked && writes {
				why[i] = "is in a call that changes data"
			}
			if why[i] == "" {
				continue
			}
			if err := ask(st, why[i]); err != nil {
				return nil, "", err
			}
		}
	}
	c, cancel := timed()
	defer cancel()
	if connReadOnly && serverReadOnly[dialect] {
		sess = poolOnly{sess} // the read-only mode is a setting of the connection: a function that turned it off must not reach the next statement
	}
	return runStatements(c, sess, dialect, stmts, limit)
}

func runReadOnly(ctx context.Context, sess db.Session, dialect string, stmts []db.Stmt, limit int) (last *db.Result, err error) {
	runner, done, err := ReadOnlyTx(ctx, sess, dialect, false)
	if err != nil {
		return nil, err
	}
	defer done()
	for i, st := range stmts {
		if last, err = runner.Exec(ctx, st.Text, limit); err != nil {
			return nil, failedRead(stmts, i, err)
		}
	}
	return last, nil
}

// refusedAsWrite is the server's answer to a write in a read-only transaction: SQLSTATE 25006 on PostgreSQL and its
// relatives, error 1792 on MySQL and MariaDB.
func refusedAsWrite(err error) bool {
	var pg interface{ SQLState() string }
	if errors.As(err, &pg) {
		return pg.SQLState() == "25006"
	}
	return err != nil && strings.Contains(err.Error(), "Error 1792")
}

// harmless are PostgreSQL's own volatile functions that change nothing. Any other volatile one, and one that a newer
// server adds, is asked.
var harmless = regexp.MustCompile(`^(random|random_normal|setseed|clock_timestamp|timeofday|gen_random_uuid|uuidv4|uuidv7|currval|lastval|array_sample|array_shuffle|` +
	`pg_sleep|pg_sleep_for|pg_sleep_until|current_query|txid_status|pg_xact_\w+|pg_last_\w+|pg_blocking_pids|pg_safe_snapshot_blocking_pids|` +
	`pg_(database|indexes|relation|table|tablespace|total_relation)_size|pg_is_\w+|pg_current_\w+|pg_stat_get_\w+|pg_stat_have_stats|pg_control_\w+|` +
	`pg_lock_status|pg_partition_\w+|pg_sequence_last_value|pg_(database_)?collation_actual_version|pg_get_\w+|pg_jit_available|bernoulli|system)$`)

// runsText are functions that run SQL given to them as text, declared stable by their extension or volatile.
var runsText = regexp.MustCompile(`^(crosstab\w*|connectby|xpath_table|ts_stat|ts_rewrite)$`)

// mayWrite says why a statement has to be treated as a write ("" = it reads, as far as its text and the catalog tell).
func mayWrite(ctx context.Context, sess db.Session, dialect, stmt string) string {
	lexer := sess.Caps().Lexer()
	if !db.IsReadOnly(lexer, stmt) {
		return "is not read-only"
	}
	fn, err := db.SideEffectReached(ctx, sess, stmt)
	if err != nil {
		return "may change data (" + err.Error() + ")"
	}
	if fn != "" {
		return "uses " + fn + ", which can change data,"
	}
	if dialect != "postgres" || !sess.Caps().Transactions { // no pg_proc: Vertica
		return ""
	}
	names, ok := db.CalledNames(lexer, stmt)
	if !ok {
		return "calls a function that cannot be looked up"
	}
	if len(names) == 0 {
		return ""
	}
	for _, n := range names {
		if runsText.MatchString(n) {
			return "uses " + n + ", which can change data,"
		}
	}
	// names holds only identifier characters. Past the guard: a lookup of ours is not the client's statement.
	res, err := guard.Unwrap(sess).Exec(ctx, "SELECT DISTINCT p.proname, n.nspname FROM pg_catalog.pg_proc p JOIN pg_catalog.pg_namespace n ON n.oid = p.pronamespace "+
		"WHERE p.provolatile = 'v' AND lower(p.proname) IN ('"+strings.Join(names, "', '")+"')", 0)
	if err != nil {
		return "calls functions that could not be looked up (" + err.Error() + ")"
	}
	for _, r := range res.Rows {
		if len(r) == 2 && !(fmt.Sprint(r[1]) == "pg_catalog" && harmless.MatchString(fmt.Sprint(r[0]))) {
			return fmt.Sprintf("calls %v, which is declared volatile and can change data,", r[0])
		}
	}
	return ""
}
