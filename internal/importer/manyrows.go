package importer

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"

	"manydb/internal/config"
	"manydb/internal/db"
)

var rowsPerInsert = 100 // 1 in a test sends every row on its own

const bytesPerInsert = 512 << 10 // of values; a longer row gets a statement of its own

// rowsSession sends the planned INSERTs of an import several rows to a statement, inside the import's transaction. When
// such a statement fails, the batch is taken back and sent again row by row: the import then fails with the error of that
// row alone, or goes on (an upsert whose file names a key twice, a limit of the server that only a long statement meets).
type rowsSession struct {
	db.Session
	dialect  db.Dialect
	params   int    // the most values one statement can bind
	bytes    int    // the most bytes of values in one statement
	auto     string // MySQL: the AUTO_INCREMENT column
	upsert   bool
	failures int                                   // batches in a row that had to be sent again
	same     func(context.Context, db.ObjRef) bool // asks the server about the table, before the first batch of several rows
	ref      db.ObjRef
	ok       bool // its answer
}

const (
	setPoint   = "SAVEPOINT manydb_import"
	undoPoint  = "ROLLBACK TO SAVEPOINT manydb_import"
	clearPoint = "RELEASE SAVEPOINT manydb_import"
)

// manyRows is sess, the session of an open transaction, as a rowsSession where several rows in one INSERT can mean the same
// as one INSERT each. The other engines keep one row to a statement: SQL Server gives the values of one column in all rows
// a common type first, and Oracle before 23ai has no such INSERT.
func manyRows(sess db.Session, o Options) db.Session {
	d, _ := db.DialectFor(sess.Caps().Dialect)
	m := &rowsSession{Session: sess, dialect: d, params: 65535, bytes: bytesPerInsert, upsert: o.OnConflict == "update" || o.OnConflict == "replace", ref: o.Table}
	switch {
	case d.Name == "postgres" && o.Driver == config.Postgres:
		m.same = m.postgres
	case d.Name == "mysql" && (o.Driver == config.MySQL || o.Driver == config.MariaDB):
		m.same = m.mysql
	case d.Name == "sqlite" && o.Driver == config.SQLite:
		m.params, m.same = 32766, m.sqlite
	default:
		return sess
	}
	return m
}

// allowed asks once whether the target table is one for which several rows in one INSERT mean the same.
func (m *rowsSession) allowed(ctx context.Context) bool {
	if m.same == nil {
		return m.ok
	}
	if _, err := m.Exec(ctx, setPoint, 0); err == nil {
		m.ok = m.same(ctx, m.ref)
		m.Exec(ctx, undoPoint, 0) // a question PostgreSQL refused leaves the transaction failed
		m.Exec(ctx, clearPoint, 0)
	}
	m.same = nil
	return m.ok
}

// ask runs a query of one row and returns it as text, nil when it fails or finds nothing.
func (m *rowsSession) ask(ctx context.Context, q string) []string {
	res, err := m.Exec(ctx, q, 0)
	if err != nil || len(res.Rows) != 1 {
		return nil
	}
	var out []string
	for _, v := range res.Rows[0] {
		if v == nil {
			v = ""
		}
		out = append(out, db.FormatValue(v))
	}
	return out
}

// postgres: a trigger can run once for a statement, a rule and a row security policy can read the table, and a foreign key
// to the table itself is checked at the end of the statement, when a later row may already be there. Its relatives answer
// to the same driver.
func (m *rowsSession) postgres(ctx context.Context, ref db.ObjRef) bool {
	r := m.ask(ctx, `WITH RECURSIVE r (oid) AS (SELECT `+m.dialect.Literal(m.dialect.QualifiedName(ref))+`::regclass::oid
	UNION SELECT i.inhrelid FROM pg_inherits i JOIN r ON i.inhparent = r.oid)
	SELECT CASE WHEN current_setting('server_version_num')::int >= 100000 AND version() ~ '^PostgreSQL ' AND version() !~* 'redshift|greenplum|cloudberry|yugabyte|-yb-'
		AND NOT EXISTS (SELECT 1 FROM pg_class c JOIN r ON c.oid = r.oid WHERE c.relkind NOT IN ('r', 'p') OR c.relrowsecurity)
		AND NOT EXISTS (SELECT 1 FROM pg_trigger t JOIN r ON t.tgrelid = r.oid WHERE NOT t.tgisinternal)
		AND NOT EXISTS (SELECT 1 FROM pg_rewrite w JOIN r ON w.ev_class = r.oid WHERE w.ev_type <> '1')
		AND NOT EXISTS (SELECT 1 FROM pg_constraint c JOIN r ON c.conrelid = r.oid JOIN r p ON c.confrelid = p.oid WHERE c.contype = 'f')
	THEN 'yes' ELSE 'no' END`)
	return len(r) == 1 && r[0] == "yes"
}

// mysql: only InnoDB takes back the rows of a failed statement, and without strict mode a NULL for a NOT NULL column is an
// error in an INSERT of one row and a 0 or ” in one of several.
func (m *rowsSession) mysql(ctx context.Context, ref db.ObjRef) bool {
	schema := "DATABASE()"
	if ref.Schema != "" {
		schema = m.dialect.Literal(ref.Schema)
	}
	name := m.dialect.Literal(ref.Name)
	r := m.ask(ctx, `SELECT CONCAT(VERSION(), ' ', @@version_comment), @@SESSION.sql_mode, @@SESSION.max_allowed_packet, t.ENGINE,
		(SELECT COUNT(*) FROM information_schema.triggers g WHERE g.EVENT_OBJECT_SCHEMA = t.TABLE_SCHEMA AND g.EVENT_OBJECT_TABLE = t.TABLE_NAME),
		(SELECT MAX(c.COLUMN_NAME) FROM information_schema.columns c WHERE c.TABLE_SCHEMA = t.TABLE_SCHEMA AND c.TABLE_NAME = t.TABLE_NAME AND c.EXTRA LIKE '%auto_increment%')
		FROM information_schema.tables t WHERE t.TABLE_SCHEMA = `+schema+` AND t.TABLE_NAME = `+name+` AND t.TABLE_TYPE = 'BASE TABLE'`)
	if len(r) != 6 || !strings.EqualFold(r[3], "InnoDB") || r[4] != "0" || !strings.Contains(r[1], "STRICT_") {
		return false
	}
	version := strings.ToLower(r[0])
	if slices.ContainsFunc([]string{"tidb", "vitess", "planetscale", "oceanbase", "singlestore"}, func(s string) bool { return strings.Contains(version, s) }) {
		return false
	}
	packet, err := strconv.Atoi(r[2])
	if err != nil {
		return false
	}
	m.bytes = min(m.bytes, packet/4) // a value can double when it is escaped
	m.auto = r[5]
	return true
}

// sqlite: a trigger or a constraint can roll the whole transaction back, and a foreign key to the table itself is checked
// at the end of the statement.
func (m *rowsSession) sqlite(ctx context.Context, ref db.ObjRef) bool {
	name := m.dialect.Literal(ref.Name)
	r := m.ask(ctx, `SELECT (SELECT COUNT(*) FROM sqlite_schema WHERE type = 'table' AND lower(name) = lower(`+name+`) AND sql LIKE 'CREATE TABLE%' AND sql NOT LIKE '%ROLLBACK%'),
		(SELECT COUNT(*) FROM (SELECT type, tbl_name FROM sqlite_schema UNION ALL SELECT type, tbl_name FROM sqlite_temp_schema) WHERE type = 'trigger' AND lower(tbl_name) = lower(`+name+`)),
		(SELECT COUNT(*) FROM pragma_foreign_key_list(`+name+`) WHERE lower("table") = lower(`+name+`))`)
	return slices.Equal(r, []string{"1", "0", "0"})
}

// numbering is how the row gets its AUTO_INCREMENT value: MySQL numbers the rows of one statement differently when only some
// of them bring their own number, and those of an upsert that updates some of them.
func (m *rowsSession) numbering(row *db.InsertRow) string {
	if m.auto == "" {
		return ""
	}
	i := slices.IndexFunc(row.Vals, func(kv db.KeyVal) bool { return strings.EqualFold(kv.Col, m.auto) })
	if i < 0 || row.Vals[i].Val == nil || db.IsNull(row.Vals[i].Val) {
		if m.upsert {
			return "unsure"
		}
		return "server"
	}
	if s, ok := row.Vals[i].Val.(string); ok {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n != 0 {
			return "file"
		}
	}
	return "unsure"
}

// size is about how many bytes the values of a statement take.
func size(st db.Statement) int {
	n := 0
	for _, a := range st.Args {
		switch x := a.(type) {
		case string:
			n += len(x)
		case []byte:
			n += len(x)
		}
		n += 8
	}
	return n
}

func (m *rowsSession) join(stmts []db.Statement) []db.Statement {
	var out []db.Statement
	for len(stmts) > 0 {
		n, params, bytes := 1, len(stmts[0].Args), size(stmts[0])
		if stmts[0].Row != nil {
			numbering := m.numbering(stmts[0].Row)
			for n < min(len(stmts), rowsPerInsert) && numbering != "unsure" {
				st := stmts[n]
				params, bytes = params+len(st.Args), bytes+size(st)
				if params > m.params || bytes > m.bytes || !db.JoinsRow(stmts[0], st) || m.numbering(st.Row) != numbering {
					break
				}
				n++
			}
		}
		out = append(out, db.JoinRows(m.dialect, stmts[:n]))
		stmts = stmts[n:]
	}
	return out
}

func (m *rowsSession) Apply(ctx context.Context, stmts []db.Statement) error {
	if len(stmts) < 2 || m.failures >= 3 || !m.allowed(ctx) {
		return m.Session.Apply(ctx, stmts)
	}
	joined := m.join(stmts)
	if len(joined) == len(stmts) {
		return m.Session.Apply(ctx, stmts)
	}
	if _, err := m.Exec(ctx, setPoint, 0); err != nil {
		return err
	}
	if err := m.Session.Apply(ctx, joined); err == nil {
		m.failures = 0
	} else {
		if ctx.Err() != nil {
			return err
		}
		// without the savepoint the transaction is gone (a deadlock, a full disk, a lost connection): rows sent now would stay
		if _, uerr := m.Exec(ctx, undoPoint, 0); uerr != nil {
			if short := errors.Unwrap(err); short != nil { // without the text of a hundred rows
				return short
			}
			return err
		}
		if err := m.Session.Apply(ctx, stmts); err != nil {
			return err
		}
		m.failures++
	}
	_, err := m.Exec(ctx, clearPoint, 0)
	return err
}
