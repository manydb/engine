package db

import (
	"context"
	"errors"
	"slices"
	"strings"
)

// SchemaSetter is implemented by sessions whose unqualified names resolve through a current schema that can be
// changed (PostgreSQL's search_path). Both UIs call it when the sidebar switches schema, so the SQL editor,
// search in database, completion and the schema diff work in the schema on screen.
type SchemaSetter interface {
	SetSchema(ctx context.Context, name string) error
}

// TxReporter is implemented by pinned sessions that can ask the server whether a transaction is open.
type TxReporter interface {
	InTx() bool
}

type ownTx struct{}

// OwnTx marks the statements of a transaction that manydb opened for itself and takes back when one of them fails: a
// driver may give its connection up to end one. A transaction of the user's is only ended by the user.
func OwnTx(ctx context.Context) context.Context { return context.WithValue(ctx, ownTx{}, true) }

func IsOwnTx(ctx context.Context) bool { return ctx.Value(ownTx{}) != nil }

// TxVerb tells what a statement does to the transaction: +1 starts one (BEGIN, START TRANSACTION), -1 ends it
// (COMMIT, ROLLBACK, END, ABORT; not ROLLBACK TO a savepoint), 0 anything else. A PL/SQL or T-SQL BEGIN … END
// block is not a transaction start: BEGIN must stand alone or be followed by TRANSACTION / WORK / TRAN / ISOLATION.
func TxVerb(dialect, stmt string) int {
	w := upper(scan(dialect, stmt))
	if len(w) == 0 {
		return 0
	}
	next := ""
	if len(w) > 1 {
		next = w[1]
	}
	switch w[0] {
	case "SET": // without autocommit every statement joins a transaction that only COMMIT ends
		switch v := setTo(w, "AUTOCOMMIT"); {
		case dialect == "mysql" && (v == "0" || v == "OFF" || v == "FALSE"):
			return 1
		case dialect == "mysql" && (v == "1" || v == "ON" || v == "TRUE"):
			return -1 // commits what is open
		case dialect == "mssql" && next == "IMPLICIT_TRANSACTIONS" && len(w) > 2 && w[2] == "ON":
			return 1
		}
	case "BEGIN":
		switch next {
		case "NOT": // BEGIN NOT ATOMIC opens a block of MariaDB
			if len(w) > 2 && w[2] == "ATOMIC" {
				return 0
			}
			return 1
		case "", ";", "TRANSACTION", "WORK", "TRAN", "ISOLATION", "READ", "DEFERRABLE", "DEFERRED", "IMMEDIATE", "EXCLUSIVE": // the last three are SQLite's
			return 1
		}
	case "START":
		if next == "TRANSACTION" {
			return 1
		}
	case "COMMIT", "END", "ABORT":
		if w[0] != "COMMIT" && (dialect == "mssql" || dialect == "oracle") { // the end of a block
			return 0
		}
		if next == "" || next == ";" || next == "TRANSACTION" || next == "WORK" || next == "TRAN" || next == "AND" {
			return -1
		}
	case "ROLLBACK":
		for _, x := range w[1:] {
			if x == "TO" { // ROLLBACK TO SAVEPOINT keeps the transaction open
				return 0
			}
		}
		return -1
	}
	return 0
}

// LoneTxVerb is TxVerb for a statement that is the verb and nothing else, 0 for any other: a T-SQL batch or a block may
// begin with BEGIN TRANSACTION and go on, and COMMIT or ROLLBACK may name what they end.
func LoneTxVerb(dialect, stmt string) int {
	w := upper(scan(dialect, stmt))
	for len(w) > 0 && w[len(w)-1] == ";" {
		w = w[:len(w)-1]
	}
	if len(w) == 1 || len(w) == 2 && (w[1] == "TRANSACTION" || w[1] == "TRAN" || w[1] == "WORK") {
		return TxVerb(dialect, stmt)
	}
	return 0
}

// setTo is the value a SET statement gives the session variable name, "" when it does not.
func setTo(w []string, name string) string {
	for i := 1; i+2 < len(w); i++ {
		if w[i] == name && w[i-1] != "GLOBAL" && w[i-1] != "PERSIST" {
			if w[i+1] == ":" && i+3 < len(w) {
				return w[i+3]
			}
			return w[i+2]
		}
	}
	return ""
}

// ChangesSession reports a statement that leaves something behind on its connection: a setting, a transaction, a
// lock, a temporary table, a prepared statement or a variable. A pooled connection must not carry that to the next
// statement, which can be a grid save, and a script that relies on it needs one connection for all its statements.
func ChangesSession(dialect, stmt string) bool {
	if dialect != "mysql" && dialect != "postgres" && dialect != "mssql" {
		return false
	}
	w := upper(scan(dialect, stmt))
	if len(w) == 0 {
		return false
	}
	switch w[0] {
	case "SET", "BEGIN", "PREPARE", "DECLARE", "LISTEN", "LOAD":
		return dialect != "mysql" || w[0] != "LOAD" // MySQL's LOAD DATA is an import
	case "START", "XA", "LOCK", "CALL", "FLUSH", "HANDLER", "EXECUTE":
		return dialect == "mysql" || w[0] == "START"
	case "CREATE":
		for i := 1; i < len(w) && i < 5; i++ {
			switch {
			case w[i] == "TEMPORARY" || w[i] == "TEMP", dialect == "mssql" && strings.HasPrefix(w[i], "#"):
				return true
			case w[i] == "(" || w[i] == "AS":
				return false
			}
		}
	}
	if Compound(dialect, stmt) { // it may hold any of these
		return true
	}
	for i := 0; i+1 < len(w); i++ {
		switch {
		case dialect == "mysql" && (w[i] == ":" && w[i+1] == "=" || w[i] == "INTO" && w[i+1] == "@" || w[i] == "GET_LOCK" && w[i+1] == "("):
			return true
		case dialect == "postgres" && w[i+1] == "(" && (w[i] == "SET_CONFIG" || strings.HasPrefix(w[i], "PG_ADVISORY_LOCK") || strings.HasPrefix(w[i], "PG_TRY_ADVISORY_LOCK")):
			return true
		case dialect == "mssql" && w[i] == "INTO" && strings.HasPrefix(w[i+1], "#"):
			return true
		}
	}
	return false
}

// MovesNames reports a statement after which a table name can mean another table on its connection: a temporary table
// hides the one of the same name, and USE or the search path change where names are looked up.
// shortcut: what a function or procedure does inside is not seen.
func MovesNames(dialect, stmt string) bool {
	w := upper(scan(dialect, stmt))
	for i, x := range w {
		switch x {
		case "USE":
			if i == 0 || dialect == "mssql" && !(i+1 < len(w) && (w[i+1] == "HINT" || w[i+1] == "PLAN")) { // a batch may have one anywhere
				return true
			}
		case "TEMP", "TEMPORARY":
			if i > 0 && (w[i-1] == "INTO" || w[0] == "CREATE" && slices.Contains([]string{"CREATE", "REPLACE", "GLOBAL", "LOCAL"}, w[i-1])) {
				return true
			}
		case "SEARCH_PATH", "SCHEMA", "CURRENT_SCHEMA", "ROLE", "AUTHORIZATION":
			if w[0] == "SET" || w[0] == "RESET" || w[0] == "ALTER" && w[1] == "SESSION" {
				return true
			}
		case "ALL":
			if w[0] == "RESET" || w[0] == "DISCARD" {
				return true
			}
		case "SET_CONFIG":
			if i+1 < len(w) && w[i+1] == "(" {
				return true
			}
		}
	}
	return false
}

// ErrOtherNames is the answer to saving an edit on a connection where the table's name may mean another table.
var ErrOtherNames = errors.New("this tab's connection changed what table names mean (USE, the search path or a temporary table), so the edit could reach another table: release the connection first, or write the UPDATE yourself")

// SameNames is whether pin, a connection taken from sess, looks names up in the same database and schema.
func SameNames(pin, sess Session) bool {
	return pin.CurrentDatabase() == sess.CurrentDatabase() && pin.CurrentSchema() == sess.CurrentSchema()
}

// SameTable is whether ref means the same table on pin as on sess, whatever names mean there: it carries its schema, and both are on
// one database. A temporary table never hides a name that has its schema.
func SameTable(ref ObjRef, pin, sess Session) bool {
	return ref.Schema != "" && pin.CurrentDatabase() == sess.CurrentDatabase()
}

// OneConnection reports a batch that has to run on one connection: it opens a transaction, or a later statement may
// rely on what an earlier one left behind.
func OneConnection(dialect string, stmts []Stmt) bool {
	for i, s := range stmts {
		if TxVerb(dialect, s.Text) == 1 || opensTx(dialect, s.Text) || i < len(stmts)-1 && ChangesSession(dialect, s.Text) {
			return true
		}
	}
	return false
}

// opensTx reports a T-SQL batch with a BEGIN TRANSACTION somewhere in it, which may be open when the batch is over.
func opensTx(dialect, stmt string) bool {
	if dialect != "mssql" || !joinRe.MatchString(stmt) {
		return false
	}
	w := upper(scan(dialect, stmt))
	for i := 1; i+1 < len(w); i++ {
		if w[i] == "BEGIN" && (w[i+1] == "TRAN" || w[i+1] == "TRANSACTION") {
			return bodyOf(dialect, w) != batchBody
		}
	}
	return false
}

// CopyFromStdin reports PostgreSQL's COPY t FROM STDIN: the server then waits for data that no statement carries.
func CopyFromStdin(stmt string) bool {
	w := upper(scan("postgres", stmt))
	depth := 0
	for i, x := range w {
		switch x {
		case "(":
			depth++
		case ")":
			depth--
		case "FROM":
			if depth == 0 && w[0] == "COPY" && i+1 < len(w) && w[i+1] == "STDIN" {
				return true
			}
		}
	}
	return false
}

// ErrCopyFromStdin is the answer to it.
var ErrCopyFromStdin = errors.New("COPY … FROM stdin waits for data that cannot be sent this way: write the dump with pg_dump --inserts, use Restore with psql, or import the rows from a file")

// CommitsItself reports a MySQL statement that commits the open transaction before it runs, which cannot be taken back.
// shortcut: a CALL whose procedure does so is not seen.
func CommitsItself(dialect, stmt string) bool {
	if base, _ := cutLexer(dialect); base != "mysql" {
		return false
	}
	w := upper(scanN(dialect, stmt, 5))
	if len(w) < 2 {
		return false
	}
	switch w[0] {
	case "ALTER", "RENAME", "TRUNCATE", "GRANT", "REVOKE", "LOCK", "FLUSH", "RESET", "CHANGE", "STOP", "INSTALL", "UNINSTALL", "CACHE", "IMPORT":
		return true
	case "CREATE", "DROP": // a temporary table leaves the transaction open
		return !slices.Contains(w, "TEMPORARY") && w[1] != "PREPARE"
	case "ANALYZE", "CHECK", "OPTIMIZE", "REPAIR":
		return slices.Contains(w[:min(len(w), 3)], "TABLE") || w[len(w)-1] == "TABLES"
	case "START":
		return w[1] != "TRANSACTION"
	case "SET":
		return w[1] == "PASSWORD"
	case "LOAD":
		return w[1] == "INDEX"
	}
	return false
}

// TxTrack follows the transaction of a connection by the statements that ran on it, for drivers that cannot ask.
type TxTrack struct {
	Open   bool
	Manual bool // SET autocommit = 0: each statement joins a transaction that only COMMIT ends
}

// Ran notes a statement: ok when it succeeded, began when the server at least started on it.
func (t *TxTrack) Ran(dialect, stmt string, ok, began bool) {
	set := false
	if w := upper(scanN(dialect, stmt, 1)); len(w) > 0 {
		set = w[0] == "SET"
	}
	switch v := TxVerb(dialect, stmt); {
	case CommitsItself(dialect, stmt):
		if began {
			t.Open = false
		}
	case !ok:
	case v != 0:
		t.Open = v > 0
		if set {
			t.Manual = v > 0
		}
	case t.Manual && !set:
		t.Open = true
	}
}

// TxAfter is whether a transaction is open after stmts ran, starting from open (a client-side guess for drivers
// that are not TxReporters).
func TxAfter(dialect string, open bool, stmts []string) bool {
	t := TxTrack{Open: open}
	for _, s := range stmts {
		t.Ran(dialect, s, true, true)
	}
	return t.Open
}

// InTx is whether sess holds an open transaction: the server's answer when sess can give one, else guess.
func InTx(sess Session, guess bool) bool {
	if r, ok := sess.(TxReporter); ok {
		return r.InTx()
	}
	return guess
}
