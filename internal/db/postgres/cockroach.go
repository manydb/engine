package postgres

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"manydb/internal/db"
)

// CockroachDB speaks the PostgreSQL protocol and fills most of pg_catalog; these are the places where it
// does not. crdb_internal is avoided on purpose: recent versions refuse it unless allow_unsafe_internals is set.

var crdbVersionRe = regexp.MustCompile(`CockroachDB \w+ (v\S+)`)

// crdbVersion turns "CockroachDB CCL v25.4.1 (aarch64-unknown-linux-gnu, ...)" into "CockroachDB v25.4.1".
func crdbVersion(full string) string {
	if m := crdbVersionRe.FindStringSubmatch(full); m != nil {
		return "CockroachDB " + m[1]
	}
	if v, _, ok := strings.Cut(full, " ("); ok {
		return v
	}
	return full
}

// crdbHidden names the columns that SELECT * does not return, true for those that the server made itself: listing the implicit
// rowid of a table without a primary key would offer a key the grid never has. The others the user made NOT VISIBLE.
func (s *session) crdbHidden(ctx context.Context, ref db.ObjRef) (map[string]bool, error) {
	m := map[string]bool{}
	err := s.query(ctx, `SELECT column_name::text, coalesce(column_default, '')::text FROM information_schema.columns
		WHERE table_schema = $1 AND table_name = $2 AND is_hidden = 'YES'`, []any{ref.Schema, ref.Name}, func(r pgx.Rows) error {
		var name, def string
		err := r.Scan(&name, &def)
		m[name] = crdbOwn(name, def)
		return err
	})
	return m, err
}

var (
	crdbRowid    = regexp.MustCompile(`^rowid(_\d+)?$`) // rowid_1 where the table has a rowid of the user's
	crdbRowidKey = regexp.MustCompile(` PRIMARY KEY \((rowid(?:_\d+)?) ASC\)$`)
)

// crdbOwn: the server made this hidden column: the key of a table without one, the shard of an index, the expiration of
// row-level TTL, the region of a REGIONAL BY ROW table.
func crdbOwn(name, def string) bool {
	return crdbRowid.MatchString(name) && def == "unique_rowid()" || strings.HasPrefix(name, "crdb_internal_") || name == "crdb_region" && strings.Contains(def, "gateway_region()")
}

// crdbVisible takes NOT VISIBLE, as Columns and the structure editor write it, out of Extra: the planner goes by Invisible.
// PostgreSQL has no such columns.
func crdbVisible(cols []db.Column, crdb bool) []db.Column {
	cols = slices.Clone(cols)
	for i := range cols {
		extra, hidden := cols[i].Own()
		cols[i].Extra, cols[i].Invisible = extra, hidden && crdb
	}
	return cols
}

// crdbViewDef is the column list and the query of a view. pg_get_viewdef gives numbers for sequences and for the values
// of an enum, which mean nothing in another database, and no names for the columns that the view renames.
func (s *session) crdbViewDef(ctx context.Context, ref db.ObjRef, qn string) (list, def string, err error) {
	text, err := s.strings(ctx, "SELECT create_statement FROM [SHOW CREATE VIEW "+qn+"]")
	if err != nil || len(text) == 0 {
		return "", "", err
	}
	cols, err := s.columns(ctx, ref)
	if err != nil {
		return "", "", err
	}
	var names []string
	for _, c := range cols { // not the list of SHOW CREATE, which has the hidden rowid of a materialized view
		names = append(names, c.Name)
	}
	return " (" + quoteList(names) + ")", crdbViewQuery(text[0], s.CurrentDatabase()), nil
}

// crdbViewQuery is what follows AS in a CREATE VIEW statement, without the name of the database that CockroachDB puts in
// front of the tables: the text would read the old database wherever it is run.
func crdbViewQuery(create, database string) string {
	toks, depth, at := db.TextTokens("postgres", create), 0, -1
	word := func(i int) string {
		if i < len(toks) {
			return create[toks[i].Start:toks[i].End]
		}
		return ""
	}
	var b strings.Builder
	for i := 0; i < len(toks); i++ {
		switch w := word(i); {
		case at < 0 && w == "(":
			depth++
		case at < 0 && w == ")":
			depth--
		case at < 0 && depth == 0 && toks[i].Kind == 'w' && strings.EqualFold(w, "AS"):
			at = toks[i].End
		case at >= 0 && depth == 0 && w == ";":
			return strings.TrimSpace(b.String() + create[at:toks[i].Start])
		case at >= 0 && (w == ident(database) || toks[i].Kind == 'w' && w == database) && word(i-1) != "." && word(i+1) == "." && word(i+3) == ".":
			b.WriteString(create[at:toks[i].Start])
			i++ // the point goes too
			at = toks[i].End
		}
	}
	return strings.TrimSpace(b.String() + create[max(at, 0):])
}

// crdbValue is how a value for a column has to be sent.
type crdbValue struct {
	bind, key         []string
	composite, noList bool
}

// crdbValues are the columns of ref that take no parameter as they are: the server cannot read one of a domain or a composite
// type. A value for a domain is cast to the type behind it, not to the domain itself, after which an UPDATE does not check the
// value. Only an enum behind a domain has to become the domain to be compared with it. IN does not work for arrays and for text search.
func (s *session) crdbValues(ctx context.Context, ref db.ObjRef) (map[string]crdbValue, error) {
	out := map[string]crdbValue{}
	err := s.query(ctx, `SELECT a.attname::text, coalesce(e.typtype, t.typtype)::text, e.oid IS NOT NULL OR t.typname IN ('tsvector', 'tsquery'),
			format_type(coalesce(e.typbasetype, t.typbasetype), NULL) || CASE WHEN e.oid IS NULL THEN '' ELSE '[]' END,
			quote_ident(n.nspname) || '.' || quote_ident(coalesce(e.typname, t.typname)) || CASE WHEN e.oid IS NULL THEN '' ELSE '[]' END,
			EXISTS (SELECT 1 FROM pg_type b WHERE b.oid = coalesce(e.typbasetype, t.typbasetype) AND b.typtype = 'e')
		FROM pg_attribute a JOIN pg_type t ON t.oid = a.atttypid LEFT JOIN pg_type e ON e.oid = t.typelem AND t.typcategory = 'A'
		JOIN pg_namespace n ON n.oid = coalesce(e.typnamespace, t.typnamespace)
		JOIN pg_class c ON c.oid = a.attrelid JOIN pg_namespace cn ON cn.oid = c.relnamespace
		WHERE cn.nspname = $1 AND c.relname = $2 AND a.attnum > 0 AND NOT a.attisdropped
		AND (t.typcategory = 'A' OR t.typname IN ('tsvector', 'tsquery') OR t.typtype IN ('c', 'd'))`, []any{ref.Schema, ref.Name}, func(r pgx.Rows) error {
		var col, kind, base, name string
		var enum bool
		var v crdbValue
		if err := r.Scan(&col, &kind, &v.noList, &base, &name, &enum); err != nil {
			return err
		}
		switch v.composite = kind == "c"; kind {
		case "c":
			v.bind = []string{"text", name}
		case "d":
			v.bind = []string{base}
		}
		if v.key = v.bind; enum {
			v.key = append(v.key[:1:1], name)
		}
		out[col] = v
		return nil
	})
	return out, err
}

// crdbEstimate is the row count of the newest table statistics (automatic statistics keep them fresh);
// -1 when the table has none yet.
func (s *session) crdbEstimate(ctx context.Context, ref db.ObjRef) (int64, error) {
	n := int64(-1)
	err := s.query(ctx, `SELECT row_count FROM [SHOW STATISTICS FOR TABLE `+db.PG.QualifiedName(ref)+`] ORDER BY created DESC LIMIT 1`,
		nil, func(r pgx.Rows) error { return r.Scan(&n) })
	return n, err
}

// crdbGrants lists table, view and sequence privileges per grantee.
func (s *session) crdbGrants(ctx context.Context, add func(who, obj, privs string)) error {
	return s.query(ctx, `SELECT grantee::text, table_schema::text, table_name::text, string_agg(privilege_type, ',' ORDER BY privilege_type)
		FROM information_schema.role_table_grants
		WHERE table_schema NOT IN ('pg_catalog', 'information_schema', 'crdb_internal', 'pg_extension')
		GROUP BY 1, 2, 3 ORDER BY 1, 2, 3`, nil, func(r pgx.Rows) error {
		var who, schema, table, privs string
		if err := r.Scan(&who, &schema, &table, &privs); err != nil {
			return err
		}
		add(who, db.ObjectText("postgres", schema, table), privs)
		return nil
	})
}

// crdbProcesses lists the statements running on every node, except this one's own.
func (s *session) crdbProcesses(ctx context.Context) ([]db.ProcessInfo, error) {
	var out []db.ProcessInfo
	err := s.query(ctx, `SELECT query_id::text, user_name::text, phase::text,
			extract(epoch FROM now() - start)::float8, query::text
		FROM [SHOW CLUSTER QUERIES] WHERE session_id <> (SELECT session_id FROM [SHOW session_id]) ORDER BY start`, nil,
		func(r pgx.Rows) error {
			var p db.ProcessInfo
			var secs float64
			if err := r.Scan(&p.ID, &p.User, &p.State, &secs, &p.Query); err != nil {
				return err
			}
			p.Elapsed = time.Duration(secs * float64(time.Second))
			out = append(out, p)
			return nil
		})
	return out, err
}

// crdbShard: the hidden column behind a hash-sharded index. The server makes it from USING HASH.
func crdbShard(col string) bool {
	return strings.HasPrefix(col, "crdb_internal_") && strings.Contains(col, "_shard_")
}

var crdbQueryID = regexp.MustCompile(`^[0-9a-f]{32}$`)

// crdbKill cancels one running statement (CANCEL QUERY); the session stays open, like pg_cancel_backend.
func (s *session) crdbKill(ctx context.Context, id string) error {
	if !crdbQueryID.MatchString(id) {
		return fmt.Errorf("bad query id %q", id)
	}
	err := s.use(ctx, func(c *conn) error { _, err := c.Exec(ctx, "CANCEL QUERY IF EXISTS '"+id+"'"); return err })
	if err != nil {
		return fmt.Errorf("cancel query: %w", err)
	}
	return nil
}

// crdbAlgo turns CockroachDB's access methods into the names its CREATE INDEX takes.
func crdbAlgo(am string) string {
	switch am {
	case "prefix":
		return "btree"
	case "inverted":
		return "gin"
	}
	return am
}

// Tables are schema_locked by default from CockroachDB 25.1, and the lock can only be lifted in a statement of
// its own outside any transaction. A structure change is therefore planned between an unlock and a lock
// statement; Apply runs those two on their own around the transaction, and skips both when the table was not
// locked to begin with, so the lock ends as it was.
var crdbLockRe = regexp.MustCompile(`^ALTER TABLE (.+) SET \(schema_locked = (true|false)\)$`)

func crdbLock(schema, name string, on bool) db.Statement {
	return stmt(fmt.Sprintf("ALTER TABLE %s SET (schema_locked = %t)", qname(schema, name), on))
}

// crdbSplitLock cuts the unlock statements off the front of a batch and the lock statements off its end.
// crdbPlanAlter writes them in pairs (unlock[i] and lock[i] name the same table, the lock under its final name);
// cloneTable ends with a lock and has no unlock.
// steps are those of crdbAlter, post what a rebuild runs after its transaction.
func crdbSplitLock(stmts []db.Statement) (unlocks, locks []string, steps, body, post []db.Statement) {
	i, j := 0, len(stmts)
	for j > i && strings.HasSuffix(stmts[j-1].Display, crdbAfterCommit) {
		post, j = append([]db.Statement{stmts[j-1]}, post...), j-1
	}
	for i < j {
		m := crdbLockRe.FindStringSubmatch(stmts[i].Text)
		if m == nil || m[2] != "false" {
			break
		}
		unlocks, i = append(unlocks, m[1]), i+1
	}
	for j > i {
		m := crdbLockRe.FindStringSubmatch(stmts[j-1].Text)
		if m == nil || m[2] != "true" {
			break
		}
		locks, j = append([]string{stmts[j-1].Text}, locks...), j-1
	}
	k := i
	for k < j && strings.HasSuffix(stmts[k].Display, crdbBefore) {
		k++
	}
	return unlocks, locks, stmts[i:k], stmts[k:j], post
}

// crdbAfterCommit marks, in the preview, the statements a rebuild runs after its transaction: CockroachDB
// creates triggers only in the declarative schema changer, which an explicit transaction never uses, and cannot
// drop a table whose incoming foreign keys moved in the same transaction (the old copy, already emptied of
// everything that pointed at it).
const crdbAfterCommit = " /* runs after the commit (CockroachDB cannot do it inside the transaction) */"

// crdbPost runs the after-commit statements; one that fails is reported with its text so it can be run by hand.
func (s *session) crdbPost(ctx context.Context, post []db.Statement) error {
	for _, st := range post {
		if err := s.crdbExec(ctx, st.Text); err != nil {
			return fmt.Errorf("the change was committed, but this statement failed (run it again once the cause is fixed): %w\n%s", err, st.Text)
		}
	}
	return nil
}

// crdbRun runs steps one by one and then body in one transaction. When one of them is refused, the steps before it are taken back.
func (s *session) crdbRun(ctx context.Context, steps, body []db.Statement) error {
	if len(steps) == 0 {
		return s.applyBody(ctx, body)
	}
	at := 0
	var err error
	for ; at < len(steps) && err == nil; at++ {
		err = s.applyBody(ctx, steps[at:at+1])
	}
	if err != nil {
		at--
	} else if len(body) > 0 {
		err = s.applyBody(ctx, body)
	}
	all := slices.Concat(steps, body)
	switch {
	case err == nil:
		return nil
	case crdbHalf(err): // a part of body is saved: taking back what it was built on could do harm
		return db.TakeBack(all, at, err, nil)
	case !answered(err):
		return db.Unconfirmed(db.TakeBack(all, at, err, nil))
	}
	return db.TakeBack(all, at, err, func(undo string) error {
		uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), db.UndoTime)
		defer cancel()
		return s.crdbExec(uctx, undo)
	})
}

// crdbHalf: the server committed the transaction, and then a check of its schema change failed.
func crdbHalf(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "XXA00"
}

var crdbNew = regexp.MustCompile(`^(?:ALTER TABLE \S.* (?:ADD (?:COLUMN|CONSTRAINT|FOREIGN KEY) .*|ALTER COLUMN \S.* SET NOT NULL)|CREATE (?:UNIQUE )?INDEX .*)$`)

// crdbTookBack adds to err, for which crdbHalf holds, what became of stmts. The server takes back what is new.
func crdbTookBack(stmts []db.Statement, err error) error {
	if slices.ContainsFunc(stmts, func(st db.Statement) bool { return !crdbNew.MatchString(st.Text) }) {
		return fmt.Errorf("%w\nCockroachDB made this check after the commit. It takes back new columns, indexes and constraints then; what else was changed is saved", err)
	}
	return db.NothingSaved(fmt.Errorf("%w\nCockroachDB made this check after the commit and took the change back: nothing was changed", err))
}

const crdbKeepDDL = "SET LOCAL autocommit_before_ddl = false"

// isUnknownSetting: servers older than the setting have no autocommit before DDL either.
func isUnknownSetting(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "42704"
}

func (s *session) crdbExec(ctx context.Context, sql string) error {
	return s.use(ctx, func(c *conn) error {
		if err := c.wake(ctx); err != nil {
			return err
		}
		_, err := c.Exec(ctx, sql)
		return err
	})
}

// crdbApply runs a batch that carries schema_locked statements: each table that is locked is unlocked on its
// own first, the body runs in one transaction, and exactly those tables are locked again afterwards, whether
// the body worked or not, so a failed edit leaves them as it found them. Tables that were not locked are left
// alone. A batch with only trailing locks (a new table) locks it when the server locks new tables by default.
func (s *session) crdbApply(ctx context.Context, stmts []db.Statement) (bool, error) {
	parts := crdbParts(stmts)
	if len(parts) < 2 {
		return s.crdbApplyPart(ctx, stmts)
	}
	n := 0
	for _, part := range parts {
		done, err := s.crdbApplyPart(ctx, part)
		if !done {
			err = s.applyBody(ctx, part)
		}
		if err != nil {
			return true, crdbStopped(stmts, n, err)
		}
		n += len(part)
	}
	return true, nil
}

// crdbStopped is err, that of the part of stmts that begins at n, with what the parts before it did.
func crdbStopped(stmts []db.Statement, n int, err error) error {
	if n == 0 {
		return err
	}
	last := n - 1
	for last > 0 && crdbLockRe.MatchString(stmts[last].Text) {
		last--
	}
	return db.StoppedAt(n, fmt.Errorf("%w\nWhat came before the change of this table is saved: the first %d of the %d statements, up to %s", err, n, len(stmts), firstLine(stmts[last].Text)))
}

// crdbParts cuts the plans of several tables (a schema diff) apart: a table can only be unlocked and locked between two
// transactions. A part is one plan, from its first unlock to its last lock and what runs after that, or the statements between
// two of those.
func crdbParts(stmts []db.Statement) [][]db.Statement {
	var out [][]db.Statement
	start, locked := 0, false // locked: the part has come to its locks
	for i, st := range stmts {
		m := crdbLockRe.FindStringSubmatch(st.Text)
		unlock, lock := m != nil && m[2] == "false", m != nil && m[2] == "true"
		var cut bool
		if unlock {
			cut = i > start && !crdbUnlocks(stmts[i-1])
		} else {
			cut = locked && !lock && !strings.HasSuffix(st.Display, crdbAfterCommit)
		}
		if cut {
			out, start, locked = append(out, stmts[start:i]), i, false
		}
		locked = locked || lock
	}
	return append(out, stmts[start:])
}

func crdbUnlocks(st db.Statement) bool {
	m := crdbLockRe.FindStringSubmatch(st.Text)
	return m != nil && m[2] == "false"
}

func (s *session) crdbApplyPart(ctx context.Context, stmts []db.Statement) (bool, error) {
	unlocks, locks, steps, body, post := crdbSplitLock(stmts)
	if len(locks) == 0 {
		return false, nil
	}
	if len(unlocks) == 0 {
		var on string
		if err := s.readAgain(ctx, new(bool), func(c *conn) error { return c.QueryRow(ctx, "SHOW create_table_with_schema_locked").Scan(&on) }); err != nil {
			on = "off" // versions without the setting have no schema_locked default
		}
		if err := s.applyBody(ctx, body); err != nil || on != "on" {
			return true, err
		}
		for _, l := range locks {
			if err := s.crdbExec(ctx, l); err != nil {
				return true, fmt.Errorf("the table was created, but could not be locked: %w\nStatement: %s", err, l)
			}
		}
		return true, nil
	}
	if len(locks) != len(unlocks) {
		return true, errors.New("schema_locked statements do not pair up")
	}
	var was []int // indexes of the tables that were locked
	for i, table := range unlocks {
		var create string
		if err := s.readAgain(ctx, new(bool), func(c *conn) error {
			return c.QueryRow(ctx, "SELECT create_statement FROM [SHOW CREATE TABLE "+table+"]").Scan(&create)
		}); err != nil {
			return true, fmt.Errorf("read schema_locked of %s: %w", table, err)
		}
		if strings.Contains(create, "schema_locked = true") {
			was = append(was, i)
		}
	}
	relock := func(stmts []string) error {
		lctx, cancel := context.WithTimeout(context.Background(), 30*time.Second) // a cancelled request must not leave tables unlocked
		defer cancel()
		var first error
		for _, i := range was {
			if err := s.crdbExec(lctx, stmts[i]); err != nil && first == nil {
				first = fmt.Errorf("%w\nStatement: %s", err, stmts[i])
			}
		}
		return first
	}
	before := make([]string, len(unlocks)) // the lock statements under the names the tables have now
	for i, table := range unlocks {
		before[i] = "ALTER TABLE " + table + " SET (schema_locked = true)"
	}
	for k, i := range was {
		if err := s.crdbExec(ctx, "ALTER TABLE "+unlocks[i]+" SET (schema_locked = false)"); err != nil {
			was = was[:k]
			relock(before)
			return true, fmt.Errorf("unlock %s: %w", unlocks[i], err)
		}
	}
	if err := s.crdbRun(ctx, steps, body); err != nil {
		if relock(before) != nil && crdbHalf(err) { // else rolled back: the tables still have their old names
			relock(locks)
		}
		return true, err
	}
	perr := s.crdbPost(ctx, post)
	if err := relock(locks); err != nil && perr != nil {
		return true, fmt.Errorf("%w\nA table could not be locked again: %v", perr, err)
	} else if err != nil {
		return true, fmt.Errorf("the change was committed, but a table could not be locked again: %w", err)
	}
	return true, perr
}

var crdbNextvalRe = regexp.MustCompile(`(?i)\bnextval\(e'((?:[^'\\]|\\['\\])+)'::regclass\)`)

// crdbNextval writes the name of a sequence as PostgreSQL does: the server has e'it\'s' for one with a quote.
func crdbNextval(def string) string {
	return crdbNextvalRe.ReplaceAllStringFunc(def, func(call string) string {
		name := crdbNextvalRe.FindStringSubmatch(call)[1]
		return "nextval('" + strings.NewReplacer(`\'`, "''", `\\`, `\`).Replace(name) + "'::regclass)"
	})
}

// crdbSerials marks the columns that draw from a sequence of their own. The server's pg_get_serial_sequence also answers for one
// that the default only calls.
func (s *session) crdbSerials(ctx context.Context, ref db.ObjRef, cols []db.Column) error {
	calls := func(c db.Column) string {
		if m := nextvalRe.FindStringSubmatch(c.Default); m != nil {
			return seqRef(m[1])
		}
		return ""
	}
	if !slices.ContainsFunc(cols, func(c db.Column) bool { return calls(c) != "" }) {
		return nil
	}
	seqs, err := s.ownedSeqs(ctx, qname(ref.Schema, ref.Name))
	if err != nil {
		return err
	}
	for i, c := range cols {
		if own := calls(c); own != "" && slices.ContainsFunc(seqs, func(q ownedSeq) bool { return q.col == c.Name && seqRef(q.name) == own }) {
			cols[i].Extra = "serial"
		}
	}
	return nil
}

// crdbOwnSeq turns a new serial column c of n into one with a default and gives the sequence to make for it, "" for any other
// column. The server's own serial draws from no sequence, unless serial_normalization says so. o is the table before; a copy of one
// of its columns names that one's sequence and stays a serial.
func crdbOwnSeq(o, n *db.TableDef, c *db.Column) string {
	seq := serialSeq(n, c)
	if seq == "" || o != nil && slices.ContainsFunc(o.Columns, func(x db.Column) bool { return x.Default == c.Default }) {
		return ""
	}
	c.Extra = ""
	return seq
}

// crdbNeedsRebuild: CockroachDB cannot change a column type that rewrites data inside a transaction, and
// has no way to move a column. Both are done by rebuilding the table.
func crdbNeedsRebuild(o, n *db.TableDef) bool {
	oldType := map[string]string{}
	for _, c := range o.Columns {
		oldType[c.Name] = c.Type
	}
	return crdbMoved(o, n) || crdbDraws(o, n) || slices.ContainsFunc(n.Columns, func(c db.Column) bool {
		return c.OrigName != "" && !strings.EqualFold(strings.TrimSpace(c.Type), strings.TrimSpace(oldType[c.OrigName]))
	})
}

// crdbDraws: a new column takes its numbers from a sequence, which the server refuses in ADD COLUMN.
func crdbDraws(o, n *db.TableDef) bool {
	return slices.ContainsFunc(n.Columns, func(c db.Column) bool {
		return c.OrigName == "" && (crdbOwnSeq(o, n, &c) != "" || c.Extra != "serial" && nextvalCall.MatchString(c.Default))
	})
}

// crdbMoved: the columns that stay are in another order. A schema diff does not compare it, and a new column among them is no
// move: all rows are not copied for its place.
func crdbMoved(o, n *db.TableDef) bool {
	var was, now []string
	for _, c := range n.Columns {
		if c.OrigName != "" {
			now = append(now, c.OrigName)
		}
	}
	for _, c := range o.Columns {
		if slices.Contains(now, c.Name) {
			was = append(was, c.Name)
		}
	}
	return !n.Exact && !slices.Equal(was, now)
}

// crdbSayPlace says in the preview that a new column goes to the end, where the draft has it before another one.
func crdbSayPlace(plan []db.Statement, n *db.TableDef) {
	for i, c := range n.Columns {
		if n.Exact || c.OrigName != "" || !slices.ContainsFunc(n.Columns[i:], func(x db.Column) bool { return x.OrigName != "" }) {
			continue
		}
		for j := range plan {
			if st := &plan[j]; strings.HasSuffix(st.Text, " ADD COLUMN "+newColumnSQL(c)) {
				text := st.Text + db.Remark("at the end of the table: CockroachDB cannot place a new column")
				if st.Display != "" {
					st.Display = text + strings.TrimPrefix(st.Display, st.Text)
				}
				st.Text = text
			}
		}
	}
}

func (s *session) crdbPlanAlter(o, n *db.TableDef, cons map[string]constraint, pk constraint, settings ...db.Statement) ([]db.Statement, error) {
	var body []db.Statement
	var err error
	if crdbNeedsRebuild(o, n) {
		body, err = s.crdbRebuild(o, n)
	} else {
		body, err = crdbAlter(o, n, cons, pk)
		crdbOwnIndexes(body, o)
		crdbSayPlace(body, n)
	}
	if err != nil || len(body)+len(settings) == 0 {
		return body, err
	}
	var after []db.Statement // triggers: they run after the transaction and its locks
	for len(body) > 0 && strings.HasSuffix(body[len(body)-1].Display, crdbAfterCommit) {
		after, body = append([]db.Statement{body[len(body)-1]}, after...), body[:len(body)-1]
	}
	body = append(body, settings...)
	pre, post := []db.Statement{crdbLock(o.Schema, o.Name, false)}, []db.Statement{crdbLock(n.Schema, n.Name, true)}
	touched := crdbTouched(body, qname(o.Schema, o.Name)) // tables whose foreign keys the rebuild re-creates
	for _, t := range crdbReferenced(append(slices.Clone(body), after...)) {
		if t != qname(o.Schema, o.Name) && t != qname(n.Schema, n.Name) && !slices.Contains(touched, t) {
			touched = append(touched, t)
		}
	}
	for _, t := range touched {
		pre, post = append(pre, stmt("ALTER TABLE "+t+" SET (schema_locked = false)")), append(post, stmt("ALTER TABLE "+t+" SET (schema_locked = true)"))
	}
	return append(append(append(pre, body...), post...), after...), nil
}

var crdbAlterRe = regexp.MustCompile(`^ALTER TABLE (\S+) (?:DROP|ADD) CONSTRAINT `)

// crdbTouched lists, once each, the other tables a batch alters.
func crdbTouched(body []db.Statement, self string) []string {
	var out []string
	for _, st := range body {
		if m := crdbAlterRe.FindStringSubmatch(st.Text); m != nil && m[1] != self && !slices.Contains(out, m[1]) {
			out = append(out, m[1])
		}
	}
	return out
}

// crdbDeps is what a rebuild has to put back on the new table: everything that hangs off the old one.
type crdbDeps struct {
	views     [][2]string // kind keyword, CREATE statement
	viewNames []string    // qualified, in drop order
	viewAttrs []string    // what puts back the grants and owners of the views
	viewLater []string    // after the commit: their comments, and the grants of materialized ones, which are filled then
	inFKs     []crdbInFK
	triggers  []string
	pk        string              // definition of the primary key; "" when it is the hidden rowid
	checks    [][2]string         // name, definition
	checkCols map[string][]string // check name -> its columns
	indexes   map[string]string   // name -> CREATE INDEX
	comment   string
	colNotes  map[string]string
	ixNotes   map[string]string // index name -> comment
	conNotes  map[string]string // constraint name -> comment
	pkName    string
	attrs     []string            // what puts back the grants and, last, the owner
	ownedSeqs map[string][]string // column -> sequences it owns (serial)
	identity  map[string]crdbIdentity
	types     map[string]string // column -> its type as SHOW CREATE TABLE has it: format_type leaves out the shape of a geometry and calls INT4 integer, which here is INT8
	taken     []string          // names of relations in the schema that look like those a rebuild makes
}

// crdbIdentity is the sequence of an identity column. It belongs to the column, so the new table has one of its own, which
// goes on where this one is.
type crdbIdentity struct {
	name    string   // without its schema
	options string   // " (START 100 INCREMENT 10)", as SHOW CREATE TABLE has them
	attrs   []string // what puts back the grants and the owner: an INSERT needs USAGE on the sequence
}

var (
	crdbIdentityRe = regexp.MustCompile(` AS IDENTITY( \([^)]*\))`)
	crdbTypeRe     = regexp.MustCompile(`^(.+?)(?: NOT VISIBLE)?(?: NOT)? NULL\b`)
)

// crdbColumnLines maps the columns in a SHOW CREATE TABLE text to what stands behind their names.
func crdbColumnLines(create string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(create, "\n") {
		l, ok := strings.CutPrefix(line, "\t")
		if !ok {
			continue
		}
		if q := crdbFirst.FindString(l); q != "" {
			out[strings.ReplaceAll(q[1:len(q)-1], `""`, `"`)] = strings.TrimSpace(l[len(q):])
		} else if name, rest, _ := strings.Cut(l, " "); name == strings.ToLower(name) { // else CONSTRAINT, INDEX, ...
			out[name] = rest
		}
	}
	return out
}

// crdbTypes maps the columns of a table to their types and, for an identity, its options, as SHOW CREATE TABLE has them. A type of
// the user's own is not among them: format_type writes that one right, with its schema.
func (s *session) crdbTypes(ctx context.Context, ref db.ObjRef) (types, options map[string]string, err error) {
	create, err := s.strings(ctx, "SELECT create_statement FROM [SHOW CREATE TABLE "+db.PG.QualifiedName(ref)+"]")
	if err != nil || len(create) != 1 {
		return nil, nil, notFound("definition of "+ref.Name, err)
	}
	types, options = map[string]string{}, map[string]string{}
	for name, line := range crdbColumnLines(create[0]) {
		if m := crdbTypeRe.FindStringSubmatch(line); m != nil && !crdbOwnType.MatchString(m[1]) {
			types[name] = m[1]
		}
		if m := crdbIdentityRe.FindStringSubmatch(line); m != nil {
			options[name] = m[1]
		}
	}
	return types, options, nil
}

var crdbOwnType = regexp.MustCompile(`^(?:"(?:[^"]|"")*"|\w+)\.`)

// fromOther writes the types that a schema diff brings from the other of PostgreSQL and CockroachDB, where the two differ.
func (s *session) fromOther(cols []db.Column) []db.Column {
	cols = slices.Clone(cols)
	for i := range cols {
		c := &cols[i]
		switch base, rest := crdbBase(c.Type); {
		case !s.crdb && base == "STRING" && strings.HasPrefix(rest, "("):
			c.Type = "varchar" + rest
		case !s.crdb && base == "STRING":
			c.Type = "text" + rest
		case !s.crdb && base == "BYTES":
			c.Type = "bytea" + rest
		case s.crdb && base == "integer" && c.Props.TypeStorage != "": // read from PostgreSQL; INT8 here
			c.Type = "INT4" + rest
		}
	}
	return cols
}

func crdbBase(typ string) (base, rest string) {
	n := strings.IndexAny(typ, "([ ")
	if n < 0 {
		return typ, ""
	}
	return typ[:n], typ[n:]
}

// crdbNoKey: pk is the key that the server gave a table without one, a hidden column that t does not list.
func crdbNoKey(t *db.TableDef, pk []string) bool {
	return len(pk) == 1 && crdbRowid.MatchString(pk[0]) && !isColumn(t, pk[0])
}

// crdbInFK is a foreign key of another table to the one that is rebuilt.
type crdbInFK struct {
	table, name, def string
	from             db.ObjRef
}

var crdbWithRe = regexp.MustCompile(`(\w+) = `)

// crdbNotCarried names what SHOW CREATE TABLE holds and a rebuild cannot put on the new table.
func crdbNotCarried(create string) []string {
	var out []string
	for _, line := range strings.Split(create, "\n") {
		l := strings.TrimSpace(line)
		name, _, _ := strings.Cut(l, " ")
		switch {
		case strings.HasPrefix(l, ")"):
			for _, m := range crdbWithRe.FindAllStringSubmatch(l, -1) {
				if m[1] != "schema_locked" {
					out = append(out, "the setting "+m[1])
				}
			}
			for _, w := range []string{"PARTITION BY", "LOCALITY"} {
				if strings.Contains(l, w) {
					out = append(out, w)
				}
			}
		case strings.HasPrefix(l, "CONSTRAINT ") || strings.HasPrefix(l, "INDEX ") || strings.HasPrefix(l, "UNIQUE INDEX ") || strings.HasPrefix(l, "INVERTED INDEX "):
			if strings.Contains(l, "WITHOUT INDEX") {
				out = append(out, "a unique constraint WITHOUT INDEX")
			}
		case strings.HasPrefix(l, "FAMILY "):
			if !slices.Contains(out, "the column families") {
				out = append(out, "the column families")
			}
		case strings.HasPrefix(l, "ALTER TABLE ") && strings.Contains(l, "ROW LEVEL SECURITY"), strings.HasPrefix(l, "CREATE POLICY "):
			if !slices.Contains(out, "row-level security") {
				out = append(out, "row-level security")
			}
		case strings.HasPrefix(line, "ALTER "): // of the table, an index or a partition
			what := "what this sets: " + l
			if strings.Contains(l, " CONFIGURE ZONE ") {
				what = "the zone configuration"
			}
			if !slices.Contains(out, what) {
				out = append(out, what)
			}
		case strings.HasPrefix(line, "\t") && name != "rowid" && !strings.HasPrefix(name, "crdb_internal_"): // a column
			for _, w := range []string{"ON UPDATE", "COLLATE"} {
				if strings.Contains(l, " "+w+" ") {
					out = append(out, w+" of the column "+name)
				}
			}
		}
	}
	return out
}

func (s *session) crdbDepsOf(ctx context.Context, t *db.TableDef) (*crdbDeps, error) {
	d := &crdbDeps{colNotes: map[string]string{}, ixNotes: map[string]string{}, conNotes: map[string]string{}, ownedSeqs: map[string][]string{}, identity: map[string]crdbIdentity{}, types: map[string]string{}, checkCols: map[string][]string{}, indexes: map[string]string{}}
	rel := qname(t.Schema, t.Name)
	q := func(sql string, scan func(pgx.Rows) error) error { return s.query(ctx, sql, []any{rel}, scan) }
	create, err := s.strings(ctx, "SELECT create_statement FROM [SHOW CREATE TABLE "+rel+"]")
	if err != nil || len(create) != 1 {
		return nil, notFound("definition of "+t.Name, err)
	}
	if lost := crdbNotCarried(create[0]); len(lost) > 0 {
		return nil, fmt.Errorf("a new column type or order needs %s to be rebuilt, which would lose: %s. Change a type with ALTER TABLE ... ALTER COLUMN ... SET DATA TYPE in the SQL editor instead", t.Name, strings.Join(lost, ", "))
	}
	if err := q(`SELECT k.conname::text, k.contype::text, pg_get_constraintdef(k.oid), obj_description(k.oid, 'pg_constraint'), ARRAY(SELECT a.attname::text FROM pg_attribute a WHERE a.attrelid = k.conrelid AND a.attnum = ANY (k.conkey))::text[]
		FROM pg_constraint k WHERE k.conrelid = $1::regclass AND k.contype IN ('p', 'c', 'u', 'f') ORDER BY 1`, func(r pgx.Rows) error {
		var name, kind, def string
		var note *string
		var cols []string
		if err := r.Scan(&name, &kind, &def, &note, &cols); err != nil {
			return err
		}
		if note != nil {
			d.conNotes[name] = *note
		}
		if kind == "p" {
			d.pkName = name
		}
		switch {
		case kind == "p" && !crdbNoKey(t, cols):
			d.pk = def
		case kind == "c" && !slices.ContainsFunc(cols, crdbShard):
			d.checks = append(d.checks, [2]string{name, def})
			d.checkCols[name] = cols
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("constraints of %s: %w", t.Name, err)
	}
	if err := q(`SELECT c.relname::text, pg_get_indexdef(i.indexrelid), obj_description(i.indexrelid, 'pg_class') FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid WHERE i.indrelid = $1::regclass`, func(r pgx.Rows) error {
		var name, def string
		var note *string
		err := r.Scan(&name, &def, &note)
		d.indexes[name] = def
		if note != nil {
			d.ixNotes[name] = *note
		}
		return err
	}); err != nil {
		return nil, fmt.Errorf("indexes of %s: %w", t.Name, err)
	}
	err = q(`SELECT DISTINCT dn.nspname::text, dc.relname::text, dc.relkind::text FROM pg_depend d JOIN pg_rewrite r ON r.oid = d.objid
		JOIN pg_class dc ON dc.oid = r.ev_class JOIN pg_namespace dn ON dn.oid = dc.relnamespace
		WHERE d.refobjid = $1::regclass AND dc.oid <> d.refobjid ORDER BY 1, 2`, func(r pgx.Rows) error {
		var sc, name, kind string
		if err := r.Scan(&sc, &name, &kind); err != nil {
			return err
		}
		k := db.KindView
		if kind == "m" {
			k = db.KindMatView
		}
		d.viewNames = append(d.viewNames, string(k)+" "+qname(sc, name))
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("views on %s: %w", t.Name, err)
	}
	for _, v := range d.viewNames {
		kind, qn, _ := strings.Cut(v, " ")
		sc, name, _ := strings.Cut(qn, ".")
		ref := db.ObjRef{Schema: strings.Trim(sc, `"`), Name: strings.Trim(name, `"`), Kind: db.Kind(kind)}
		ddl, err := s.DDL(ctx, ref)
		if err != nil {
			return nil, err
		}
		d.views = append(d.views, [2]string{map[string]string{"view": "VIEW", "matview": "MATERIALIZED VIEW"}[kind], ddl})
		attrs, err := s.crdbOwnerAndGrants(ctx, ref.Schema, ref.Name)
		if err != nil {
			return nil, err
		}
		if err := s.query(ctx, `SELECT obj_description($1::regclass, 'pg_class')`, []any{qname(ref.Schema, ref.Name)}, func(r pgx.Rows) error {
			var note *string
			err := r.Scan(&note)
			if note != nil {
				d.viewLater = append(d.viewLater, "COMMENT ON VIEW "+qname(ref.Schema, ref.Name)+" IS "+lit(*note))
			}
			return err
		}); err != nil {
			return nil, fmt.Errorf("comment on %s: %w", ref.Name, err)
		}
		if ref.Kind == db.KindMatView {
			d.viewLater = append(d.viewLater, attrs...)
		} else {
			d.viewAttrs = append(d.viewAttrs, attrs...)
		}
	}
	if err := q(`SELECT k.conrelid::regclass::text, k.conname::text, pg_get_constraintdef(k.oid), n.nspname::text, c.relname::text FROM pg_constraint k
		JOIN pg_class c ON c.oid = k.conrelid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE k.confrelid = $1::regclass AND k.conrelid <> k.confrelid AND k.contype = 'f' ORDER BY 1, 2`, func(r pgx.Rows) error {
		var f crdbInFK
		err := r.Scan(&f.table, &f.name, &f.def, &f.from.Schema, &f.from.Name)
		key := db.ObjRef{Schema: f.from.Schema, Name: f.from.Name, Args: f.name}
		if !slices.Contains(t.KeysGone, key) {
			d.inFKs = append(d.inFKs, f)
		}
		return err
	}); err != nil {
		return nil, fmt.Errorf("foreign keys to %s: %w", t.Name, err)
	}
	if err := q(`SELECT pg_get_triggerdef(oid) FROM pg_trigger WHERE tgrelid = $1::regclass AND NOT tgisinternal ORDER BY tgname`, func(r pgx.Rows) error {
		var def string
		err := r.Scan(&def)
		d.triggers = append(d.triggers, def)
		return err
	}); err != nil {
		return nil, fmt.Errorf("triggers of %s: %w", t.Name, err)
	}
	if d.attrs, err = s.crdbOwnerAndGrants(ctx, t.Schema, t.Name); err != nil {
		return nil, err
	}
	if err := q(`SELECT coalesce(obj_description($1::regclass, 'pg_class'), '')`, func(r pgx.Rows) error { return r.Scan(&d.comment) }); err != nil {
		return nil, err
	}
	if err := q(`SELECT a.attname::text, col_description(a.attrelid, a.attnum::int) FROM pg_attribute a WHERE a.attrelid = $1::regclass AND a.attnum > 0 AND NOT a.attisdropped`, func(r pgx.Rows) error {
		var name string
		var note *string
		if err := r.Scan(&name, &note); err != nil {
			return err
		}
		if note != nil {
			d.colNotes[name] = *note
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("columns of %s: %w", t.Name, err)
	}
	seqs, err := s.ownedSeqs(ctx, rel) // a shared one stays nobody's: dropping the old table would take it along
	if err != nil {
		return nil, err
	}
	idSeq := map[string]string{}
	for _, q := range seqs {
		if q.identity != "" {
			idSeq[q.col] = q.name
		} else {
			d.ownedSeqs[q.col] = append(d.ownedSeqs[q.col], q.name)
		}
	}
	lines := crdbColumnLines(create[0])
	for _, c := range t.Columns {
		if m := crdbTypeRe.FindStringSubmatch(lines[c.Name]); m != nil {
			d.types[c.Name] = m[1]
		}
		if identityOf(&c) == "" || idSeq[c.Name] == "" {
			continue
		}
		_, name := db.ParseObject("postgres", idSeq[c.Name])
		id := crdbIdentity{name: name}
		if m := crdbIdentityRe.FindStringSubmatch(lines[c.Name]); m != nil {
			id.options = m[1]
		}
		if id.attrs, err = s.crdbOwnerAndGrants(ctx, t.Schema, name); err != nil {
			return nil, err
		}
		d.identity[c.Name] = id
	}
	if d.taken, err = s.strings(ctx, `SELECT c.relname::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = $1 AND c.relname LIKE '%\_manydb\_%'`, t.Schema); err != nil {
		return nil, fmt.Errorf("names in %s: %w", t.Schema, err)
	}
	return d, nil
}

// crdbOwnerAndGrants are the statements that give a new relation of this name the grants and the owner of the old one.
func (s *session) crdbOwnerAndGrants(ctx context.Context, schema, name string) ([]string, error) {
	rel := qname(schema, name)
	var out []string
	var owner, me string
	if err := s.query(ctx, `SELECT pg_get_userbyid(relowner)::text, current_user::text FROM pg_class WHERE oid = $1::regclass`, []any{rel}, func(r pgx.Rows) error { return r.Scan(&owner, &me) }); err != nil {
		return nil, fmt.Errorf("owner of %s: %w", name, err)
	}
	if err := s.query(ctx, `SELECT grantee::text, string_agg(privilege_type, ', ' ORDER BY privilege_type), is_grantable = 'YES' FROM information_schema.role_table_grants
		WHERE table_schema = $1 AND table_name = $2 AND grantee NOT IN ('admin', 'root', $3) GROUP BY 1, 3 ORDER BY 1, 3`, []any{schema, name, owner}, func(r pgx.Rows) error {
		var who, what string
		var pass bool
		err := r.Scan(&who, &what, &pass)
		g := "GRANT " + what + " ON TABLE " + rel + " TO " + ident(who)
		if pass {
			g += " WITH GRANT OPTION"
		}
		out = append(out, g)
		return err
	}); err != nil {
		return nil, fmt.Errorf("grants on %s: %w", name, err)
	}
	if owner != me {
		out = append(out, "ALTER TABLE "+rel+" OWNER TO "+ident(owner))
	}
	return out, nil
}

// crdbRebuild replaces the table with a new one in the wanted shape, inside the batch's transaction, the way
// SSMS rebuilds a SQL Server table: views, incoming foreign keys and owned sequences are detached, the rows are
// copied with a cast per column, the old table steps aside and the new one takes its name; then indexes,
// triggers, grants, comments, foreign keys and views are put back and the old table is dropped. A rename is done last, as planAlter does,
// so every recreated object can use the name it was written with.
func (s *session) crdbRebuild(o, n *db.TableDef) ([]db.Statement, error) {
	if len(n.Columns) == 0 {
		return nil, errors.New("a table needs at least one column")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	d, err := s.crdbDepsOf(ctx, o)
	if err != nil {
		return nil, err
	}
	_, n = db.FollowRenames(o, n)
	old := qname(o.Schema, o.Name)
	tmpName := o.Name + "_manydb_rebuild"
	for slices.ContainsFunc(d.taken, func(x string) bool { return strings.HasPrefix(x, tmpName) }) { // the server names its sequences after it
		tmpName += "_"
	}
	tmp := qname(o.Schema, tmpName)
	oldName := o.Name + "_manydb_old"
	var out []db.Statement
	add := func(sql string) { out = append(out, stmt(sql)) }
	for i := len(d.viewNames) - 1; i >= 0; i-- {
		kind, qn, _ := strings.Cut(d.viewNames[i], " ")
		add("DROP " + map[string]string{"view": "VIEW", "matview": "MATERIALIZED VIEW"}[kind] + " " + qn)
	}
	for _, f := range d.inFKs { // renamed, not dropped: a name dropped in this transaction cannot be used again in it
		add("ALTER TABLE " + f.table + " RENAME CONSTRAINT " + ident(f.name) + " TO " + ident(f.name+"_manydb_old"))
	}
	for _, c := range n.Columns {
		for _, seq := range d.ownedSeqs[c.OrigName] {
			add("ALTER SEQUENCE " + seq + " OWNED BY NONE")
		}
	}
	var parts, into, from []string
	fresh := map[string]string{} // new column -> the sequence made for it
	for _, c := range n.Columns {
		if strings.TrimSpace(c.Name) == "" || strings.TrimSpace(c.Type) == "" {
			return nil, fmt.Errorf("column %q needs a name and a type", c.Name)
		}
		if c.OrigName == "" {
			if seq := crdbOwnSeq(o, n, &c); seq != "" {
				add("CREATE SEQUENCE " + seq)
				fresh[c.Name] = seq
			}
			parts = append(parts, "  "+newColumnSQL(c))
			continue
		}
		if typ := d.types[c.OrigName]; typ != "" && strings.EqualFold(c.Type, columnType(o, c.OrigName)) {
			c.Type = typ
		}
		if id, ok := d.identity[c.OrigName]; ok {
			c.Extra += id.options
		}
		parts = append(parts, "  "+columnSQL(c))
		if strings.HasPrefix(c.Extra, "GENERATED ALWAYS AS (") { // computed: the new table computes it again
			continue
		}
		into = append(into, ident(c.Name))
		from = append(from, "CAST("+ident(c.OrigName)+" AS "+collated(c)+")")
	}
	newName := map[string]string{} // of every column that is kept
	for _, c := range n.Columns {
		if c.OrigName != "" {
			newName[c.OrigName] = c.Name
		}
	}
	renamed := func(cols []string) bool {
		return slices.ContainsFunc(cols, func(c string) bool { return newName[c] != c && newName[c] != "" })
	}
	retyped := func(cols []string) bool { // names of n
		return slices.ContainsFunc(n.Columns, func(c db.Column) bool {
			return slices.Contains(cols, c.Name) && !strings.EqualFold(c.Type, columnType(o, c.OrigName))
		})
	}
	if pk := pkOf(n); d.pk != "" && slices.Equal(pk, pkOf(o)) && !renamed(pk) { // as it was: its order and hash sharding too
		parts = append(parts, "  CONSTRAINT "+ident(o.Name+"_pkey")+" "+d.pk)
	} else if d.pk == "" && crdbNoKey(o, pk) { // hidden, and made again by the server
	} else if len(pk) > 0 {
		parts = append(parts, "  CONSTRAINT "+ident(o.Name+"_pkey")+" PRIMARY KEY ("+quoteList(pk)+")")
	}
	for _, ck := range d.checks {
		cols := d.checkCols[ck[0]]
		if n.Exact && !slices.ContainsFunc(n.Checks, func(c db.Check) bool { return c.Name == ck[0] }) { // a schema diff drops it before, or adds it anew after
			continue
		}
		if renamed(cols) {
			return nil, fmt.Errorf("rename a column of the check constraint %s in a change of its own, before or after this one", ck[0])
		}
		if !slices.ContainsFunc(cols, func(c string) bool { return newName[c] == "" }) { // it goes with a dropped column
			parts = append(parts, "  CONSTRAINT "+ident(ck[0])+" "+ck[1])
		}
	}
	why := ""
	if crdbMoved(o, n) {
		why = db.Remark("the table is rebuilt and all its rows are copied: CockroachDB cannot move a column")
	} else if crdbDraws(o, n) {
		why = db.Remark("the table is rebuilt and all its rows are copied: CockroachDB cannot add a column that a sequence fills")
	}
	add("CREATE TABLE " + tmp + " (\n" + strings.Join(parts, ",\n") + "\n) WITH (schema_locked = false)" + why)
	if len(into) > 0 {
		add("INSERT INTO " + tmp + " (" + strings.Join(into, ", ") + ") OVERRIDING SYSTEM VALUE SELECT " + strings.Join(from, ", ") + " FROM " + old)
	}
	for _, c := range n.Columns {
		id, ok := d.identity[c.OrigName]
		if !ok {
			continue
		}
		made, was, aside := tmpName+"_"+c.Name+"_seq", qname(o.Schema, id.name), id.name+"_manydb_old"
		for slices.Contains(d.taken, aside) {
			aside += "_"
		}
		add("SELECT setval(" + lit(qname(o.Schema, made)) + ", last_value, is_called) FROM " + was)
		add("ALTER SEQUENCE " + was + " RENAME TO " + ident(aside)) // it goes with the old table
		add("ALTER SEQUENCE " + qname(o.Schema, made) + " RENAME TO " + ident(id.name))
		for _, a := range id.attrs {
			add(a)
		}
	}
	// the old table moves aside before the new one takes its name, and is dropped at the end: dropping it first
	// and reusing its name in the same transaction leaves CockroachDB's DROP job running forever.
	add("ALTER TABLE " + old + " RENAME TO " + ident(oldName))
	add("ALTER TABLE " + tmp + " RENAME TO " + ident(o.Name))
	var valid []db.Statement
	for _, fk := range n.ForeignKeys { // not in CREATE TABLE: a table with a foreign key takes no rows before the transaction ends
		if fk.Name == "" {
			fk.Name = o.Name + "_" + strings.Join(fk.Columns, "_") + "_fkey"
		}
		if fk.RefTable == n.Name && (fk.RefSchema == "" || fk.RefSchema == o.Schema) { // to itself; its new name comes last
			fk.RefTable = o.Name
		}
		add("ALTER TABLE " + old + " ADD " + fkSQL(fk))
		if retyped(fk.Columns) || retyped(fk.RefColumns) && fk.RefTable == o.Name || !slices.ContainsFunc(o.ForeignKeys, func(x db.ForeignKey) bool { return x.Name == fk.Name && fkEqual(x, fk) }) {
			add(crdbCheckKey(old, fk))
		}
		v := "ALTER TABLE " + qname(n.Schema, n.Name) + " VALIDATE CONSTRAINT " + ident(fk.Name) // made with the table, it is NOT VALID
		valid = append(valid, db.Statement{Text: v, Display: v + crdbAfterCommit})
	}
	at := &db.TableDef{Schema: o.Schema, Name: o.Name, Columns: n.Columns}
	for _, ix := range n.Indexes {
		if ix.Primary {
			continue
		}
		was := slices.ContainsFunc(o.Indexes, func(x db.Index) bool { return reflect.DeepEqual(x, ix) })
		if def := d.indexes[ix.Name]; was && def != "" && !renamed(ix.Columns) { // as it was: STORING, DESC and USING HASH too
			add(def)
			continue
		}
		add(indexSQL(at, crdbIndex(ix)))
	}
	if d.comment != "" {
		add("COMMENT ON TABLE " + old + " IS " + lit(d.comment))
	}
	for col, note := range d.colNotes {
		if nn, ok := newName[col]; ok {
			add("COMMENT ON COLUMN " + old + "." + ident(nn) + " IS " + lit(note))
		}
	}
	for _, ix := range n.Indexes {
		if note, ok := d.ixNotes[ix.Name]; ok && !ix.Primary {
			add("COMMENT ON INDEX " + old + "@" + ident(ix.Name) + " IS " + lit(note))
		}
	}
	for con, note := range d.conNotes {
		switch {
		case con == d.pkName:
			if len(pkOf(n)) == 0 {
				continue
			}
			con = o.Name + "_pkey"
		case !slices.ContainsFunc(n.Indexes, func(x db.Index) bool { return x.Name == con }) && !slices.ContainsFunc(n.ForeignKeys, func(f db.ForeignKey) bool { return f.Name == con }) &&
			!slices.ContainsFunc(parts, func(p string) bool { return strings.HasPrefix(p, "  CONSTRAINT "+ident(con)+" CHECK") }):
			continue // it goes with the constraint
		}
		add("COMMENT ON CONSTRAINT " + ident(con) + " ON " + old + " IS " + lit(note))
	}
	if note, ok := d.ixNotes[d.pkName]; ok && len(pkOf(n)) > 0 {
		add("COMMENT ON INDEX " + old + "@" + ident(o.Name+"_pkey") + " IS " + lit(note))
	}
	for _, c := range n.Columns {
		for _, seq := range d.ownedSeqs[c.OrigName] {
			add("ALTER SEQUENCE " + seq + " OWNED BY " + old + "." + ident(c.Name))
		}
	}
	for _, c := range n.Columns {
		if seq := fresh[c.Name]; seq != "" {
			add("ALTER SEQUENCE " + seq + " OWNED BY " + old + "." + ident(c.Name))
		}
	}
	for _, f := range d.inFKs {
		add("ALTER TABLE " + f.table + " ADD CONSTRAINT " + ident(f.name) + " " + f.def)
		add("ALTER TABLE " + f.table + " DROP CONSTRAINT " + ident(f.name+"_manydb_old"))
		if !slices.ContainsFunc(n.Columns, func(c db.Column) bool { return retyped([]string{c.Name}) && c.OrigName != "" }) {
			continue
		}
		fks, err := s.ForeignKeys(ctx, f.from)
		if err != nil {
			return nil, err
		}
		for _, fk := range fks {
			if fk.Name == f.name && retyped(fk.RefColumns) { // a cast can have made other values of the ones it points to
				add(crdbCheckKey(f.table, fk))
			}
		}
	}
	for _, v := range d.views {
		add(strings.TrimSuffix(strings.TrimSpace(v[1]), ";"))
	}
	for _, a := range append(d.viewAttrs, d.attrs...) {
		add(a)
	}
	dropOld := "DROP TABLE " + qname(o.Schema, oldName)
	if len(d.inFKs) == 0 {
		add(dropOld)
	}
	if n.Name != o.Name {
		add("ALTER TABLE " + old + " RENAME TO " + ident(n.Name))
	}
	if len(d.inFKs) > 0 { // CockroachDB fails to drop a table whose foreign keys were moved in the same transaction
		out = append(out, db.Statement{Text: dropOld, Display: dropOld + crdbAfterCommit})
	}
	out = append(out, valid...)
	for _, a := range d.viewLater {
		out = append(out, db.Statement{Text: a, Display: a + crdbAfterCommit})
	}
	for _, t := range d.triggers { // after the rename: written with the table's final name
		if n.Name != o.Name {
			t = crdbTrigOnRe.ReplaceAllString(t, " ON "+qname(n.Schema, n.Name)+" $1 ")
		}
		out = append(out, db.Statement{Text: t, Display: t + crdbAfterCommit})
	}
	return out, nil
}

// crdbCheckKey stops the transaction of a rebuild when a row of table has no match for the foreign key: the server looks only
// after the COMMIT, when the old table is gone.
func crdbCheckKey(table string, fk db.ForeignKey) string {
	var null, match []string
	for i, c := range fk.Columns {
		null, match = append(null, "c."+ident(c)+" IS NULL"), append(match, "p."+ident(fk.RefColumns[i])+" = c."+ident(c))
	}
	skip := " OR "
	if strings.HasPrefix(fk.Options, "MATCH FULL") {
		skip = " AND "
	}
	ref := qname(fk.RefSchema, fk.RefTable)
	return "DO $manydb$ BEGIN IF EXISTS (SELECT 1 FROM " + table + " c WHERE NOT (" + strings.Join(null, skip) + ") AND NOT EXISTS (SELECT 1 FROM " + ref + " p WHERE " + strings.Join(match, " AND ") +
		")) THEN RAISE EXCEPTION " + lit(strings.ReplaceAll("foreign key "+ident(fk.Name)+": a row of "+table+" has no match in "+ref, "%", "%%")) + " USING ERRCODE = '23503'; END IF; END $manydb$"
}

var crdbTrigOnRe = regexp.MustCompile(` ON \S+ (FOR|REFERENCING|EXECUTE|WHEN) `)

// crdbIndex makes an index read from the catalog creatable again: btree is CockroachDB's default.
func crdbIndex(ix db.Index) db.Index {
	if a := crdbAlgo(strings.ToLower(ix.Algorithm)); a == "btree" {
		ix.Algorithm = ""
	} else {
		ix.Algorithm = a
	}
	return ix
}

// crdbShared says which sequences the defaults of the tables rels call although no column of them owns those, and which other tables
// draw from each: a truncate leaves those alone.
func (s *session) crdbShared(ctx context.Context, rels []string, own []ownedSeq) ([]string, error) {
	type call struct{ table, expr string }
	var here, all []call
	if err := s.query(ctx, `SELECT d.adrelid::regclass::text, pg_get_expr(d.adbin, d.adrelid), d.adrelid IN (SELECT r::regclass FROM unnest($1::text[]) AS u (r)) FROM pg_attrdef d
		WHERE pg_get_expr(d.adbin, d.adrelid) LIKE '%nextval(%' ORDER BY 1, d.adnum`, []any{rels}, func(r pgx.Rows) error {
		var c call
		var mine bool
		err := r.Scan(&c.table, &c.expr, &mine)
		if mine {
			here = append(here, c)
		}
		all = append(all, c)
		return err
	}); err != nil {
		return nil, fmt.Errorf("sequences that %s shares: %w", strings.Join(rels, ", "), err)
	}
	of := "this table"
	if len(rels) > 1 {
		of = "these tables"
	}
	var out, seen []string
	for _, c := range here {
		for _, m := range nextvalCall.FindAllStringSubmatch(c.expr, -1) {
			name, err := s.calledSeq(ctx, m)
			if err != nil {
				return nil, err
			}
			if name == "" || slices.Contains(seen, name) || slices.ContainsFunc(own, func(q ownedSeq) bool { return q.name == name }) {
				continue
			}
			seen = append(seen, name)
			var with []string
			for _, o := range all {
				if o.table != c.table && strings.Contains(o.expr, m[0]) && !slices.Contains(with, o.table) {
					with = append(with, o.table)
				}
			}
			switch n := len(with); {
			case n == 0:
				out = append(out, "sequence "+name+" belongs to no column of "+of+": not restarted")
			case n == 1:
				out = append(out, "sequence "+name+" is shared with table "+with[0]+": not restarted")
			case n > 3:
				with = append(with[:3], fmt.Sprintf("%d more", n-3))
				fallthrough
			default:
				out = append(out, "sequence "+name+" is shared with tables "+strings.Join(with, ", ")+": not restarted")
			}
		}
	}
	return out, nil
}

// crdbReferring lists the tables that TRUNCATE ... CASCADE of rel empties besides it: those with a foreign key to it, those with one
// to these, and so on.
func (s *session) crdbReferring(ctx context.Context, rel string) ([]db.ObjRef, error) {
	var out []db.ObjRef
	if err := s.query(ctx, `WITH RECURSIVE t (oid) AS (SELECT $1::regclass::oid UNION SELECT k.conrelid FROM pg_constraint k JOIN t ON k.confrelid = t.oid WHERE k.contype = 'f')
		SELECT n.nspname::text, c.relname::text FROM t JOIN pg_class c ON c.oid = t.oid JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE t.oid <> $1::regclass::oid ORDER BY 1, 2`, []any{rel}, func(r pgx.Rows) error {
		o := db.ObjRef{Kind: db.KindTable}
		err := r.Scan(&o.Schema, &o.Name)
		out = append(out, o)
		return err
	}); err != nil {
		return nil, fmt.Errorf("tables that refer to %s: %w", rel, err)
	}
	return out, nil
}

// withRows names each table with how many rows it has, for a preview: counted, as the statistics can be old, unless they say that it
// is large. A count that fails or takes long does not stop the plan. alone: count without the tables that inherit from it.
func (s *session) withRows(refs []db.ObjRef, alone map[db.ObjRef]bool) []string {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var out []string
	for _, ref := range refs {
		text := "rows not counted"
		n, err := s.Count(ctx, db.RowQuery{ObjRef: ref}, true)
		if small := err == nil && !n.Exact && n.N <= 100_000; alone[ref] && (small || n.Exact) {
			err = s.query(ctx, "SELECT count(*) FROM ONLY "+qname(ref.Schema, ref.Name), nil, func(r pgx.Rows) error { return r.Scan(&n.N) })
			n.Exact = true
		} else if small {
			n, err = s.Count(ctx, db.RowQuery{ObjRef: ref}, false)
		}
		if err == nil {
			if text = fmt.Sprintf("%d rows", n.N); n.N == 1 {
				text = "1 row"
			}
			if !n.Exact {
				text = "about " + text
			}
		}
		out = append(out, qname(ref.Schema, ref.Name)+" ("+text+")")
	}
	return out
}

// crdbTruncate: CockroachDB's TRUNCATE has no RESTART IDENTITY, so the sequences that belong to the tables it empties, and only
// those as on PostgreSQL, are restarted in the same transaction. Several tables go into one TRUNCATE: the server unlocks them for it
// when it is sent alone, not in a transaction, and empties all of them or none.
func (s *session) crdbTruncate(tables []db.ObjRef, opts map[string]string) ([]db.Statement, error) {
	var names []string
	for _, r := range tables {
		names = append(names, qname(r.Schema, r.Name))
	}
	t := "TRUNCATE TABLE " + strings.Join(names, ", ")
	cascade, restart := opt(opts, "cascade"), opt(opts, "restart_identity")
	if !cascade && !restart {
		return []db.Statement{stmt(t)}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	refs := slices.Clone(tables)
	var remarks, also []string
	if cascade {
		t += " CASCADE"
	}
	if cascade && s.p() != nil { // no connection: a unit test
		for _, name := range names {
			more, err := s.crdbReferring(ctx, name)
			if err != nil {
				return nil, err
			}
			for _, r := range more {
				if !slices.ContainsFunc(refs, func(o db.ObjRef) bool { return o.Schema == r.Schema && o.Name == r.Name }) {
					refs = append(refs, r)
				}
			}
		}
		if more := refs[len(tables):]; len(more) > 0 {
			also = s.withRows(more, nil)
			remarks = append(remarks, "also empties "+strings.Join(also, ", "))
		}
	}
	var own []ownedSeq
	if restart {
		var rels []string
		for _, r := range refs {
			rels = append(rels, qname(r.Schema, r.Name))
			seqs, err := s.ownedSeqs(ctx, rels[len(rels)-1])
			if err != nil {
				return nil, err
			}
			own = append(own, seqs...)
		}
		shared, err := s.crdbShared(ctx, rels, own)
		if err != nil {
			return nil, err
		}
		remarks = append(remarks, shared...)
	}
	if len(remarks) > 0 {
		t += db.Remark(strings.Join(remarks, "; "))
	}
	st := stmt(t)
	st.Empties = also
	out := []db.Statement{st}
	for _, q := range own {
		out = append(out, stmt("ALTER SEQUENCE "+q.name+" RESTART"))
	}
	if len(own) == 0 {
		return out, nil
	}
	// TRUNCATE is a schema change: inside the batch's transaction it needs each table that it empties unlocked (see crdbApply)
	var unlocks, locks []db.Statement
	for _, r := range refs {
		unlocks, locks = append(unlocks, crdbLock(r.Schema, r.Name, false)), append(locks, crdbLock(r.Schema, r.Name, true))
	}
	return slices.Concat(unlocks, out, locks), nil
}

// crdbCreateDatabase: CockroachDB stores everything as UTF-8 and takes no TEMPLATE; ENCODING and the collation
// are passed only when given, and the server refuses values it does not support.
func crdbCreateDatabase(name string, opts map[string]string) db.Statement {
	t := "CREATE DATABASE " + ident(name)
	if enc := opts["encoding"]; enc != "" {
		t += " ENCODING " + lit(enc)
	}
	if col := opts["collation"]; col != "" {
		t += " LC_COLLATE " + lit(col) + " LC_CTYPE " + lit(col)
	}
	return stmt(t)
}

// crdbSession adds what only CockroachDB has to the shared session: SQL backup and restore.
type crdbSession struct{ *session }

var _ db.SQLBackup = crdbSession{}

func (crdbSession) BackupLocationHint() string {
	return "a location the cluster can reach: nodelocal://1/backups/name, userfile:///name, s3://bucket/path?AUTH=implicit, gs://..., azure://..."
}

func crdbLocation(loc string) (string, error) {
	loc = strings.TrimSpace(loc)
	if loc == "" || strings.ContainsAny(loc, "\x00\r\n") || !strings.Contains(loc, "://") {
		return "", fmt.Errorf("backup location %q must be a URI the cluster can reach, such as nodelocal://1/backups/name or s3://bucket/path", loc)
	}
	return lit(loc), nil
}

// PlanBackup takes a full backup of one database into a new subdirectory of the collection at location.
func (crdbSession) PlanBackup(database, location string) ([]db.Statement, error) {
	l, err := crdbLocation(location)
	if err != nil {
		return nil, err
	}
	return []db.Statement{stmt("BACKUP DATABASE " + ident(database) + " INTO " + l)}, nil
}

// PlanRestore restores the latest backup in location. RESTORE refuses a database that exists, so a restore
// over the current database goes into a new one first; only once it worked is the current copy renamed aside
// (kept, never dropped) and the restored one given its name.
func (s crdbSession) PlanRestore(database, location, into string) ([]db.Statement, error) {
	l, err := crdbLocation(location)
	if err != nil {
		return nil, err
	}
	into = strings.TrimSpace(into)
	if into != "" && into != database {
		return []db.Statement{stmt("RESTORE DATABASE " + ident(database) + " FROM LATEST IN " + l + " WITH new_db_name = " + lit(into))}, nil
	}
	stamp := time.Now().Format("20060102_150405")
	restored, aside := database+"_restored_"+stamp, database+"_before_restore_"+stamp
	return []db.Statement{
		stmt("RESTORE DATABASE " + ident(database) + " FROM LATEST IN " + l + " WITH new_db_name = " + lit(restored)),
		stmt("ALTER DATABASE " + ident(database) + " RENAME TO " + ident(aside)),
		stmt("ALTER DATABASE " + ident(restored) + " RENAME TO " + ident(database)),
	}, nil
}
