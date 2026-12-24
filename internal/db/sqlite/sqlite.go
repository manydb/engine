// Package sqlite is the SQLite driver: a local file opened with modernc.org/sqlite (pure Go, no cgo).
package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

func init() { db.Register(drv{}) }

type drv struct{}

func (drv) Name() string { return config.SQLite }

var dialect, _ = db.DialectFor("sqlite")

var engine = &sqlbase.Engine{
	Label: "SQLite",
	Caps: db.Capabilities{
		Indexes: true, Triggers: true, ForeignKeys: true, Views: true, Transactions: true,
		Editor: "sql", Dialect: "sqlite", DatabaseNoun: "database", NoDatabases: true, Explain: "sqlite",
		Types: strings.Fields("INTEGER REAL TEXT BLOB NUMERIC BOOLEAN DATE DATETIME VARCHAR(255) DECIMAL(10,2) JSON"),
	},
	Dialect:     dialect,
	Objects:     objects,
	Columns:     columns,
	Indexes:     indexes,
	Triggers:    triggers,
	ForeignKeys: foreignKeys,
	DDL:         ddl,
	Admin:       admin,
	Searchable:  func(typ string) bool { return !strings.Contains(strings.ToUpper(typ), "BLOB") },
	Cursor:      walMode,
	PageOrder:   pageOrder,
	KeyPages:    true,
	WalkBy:      rowid,
	Plan:        plan,
	Source:      source,
	Rest:        rest,
	PlanTable:   planTable,
	AsStored:    func(typ string) bool { return typ == "DATE" || typ == "DATETIME" || typ == "TIMESTAMP" },
	DDLRules: sqlbase.DDLRules{
		FixedConstraints: true,
		Truncate:         func(tbl string) []string { return []string{"DELETE FROM " + tbl} },
		DropIndex:        func(_ string, _ db.ObjRef, index string) string { return "DROP INDEX " + dialect.Quote(index) },
	},
}

// Engine is the SQLite dialect and catalog for a server that holds a SQLite database behind an API (libSQL, Cloudflare D1).
func Engine(label string) *sqlbase.Engine {
	e := *engine
	e.Label, e.Cursor = label, nil
	return &e
}

// TxControl reports a statement that opens, ends or marks a transaction, which an API without sessions cannot honour.
func TxControl(stmt string) bool {
	switch sqlbase.FirstWord(stmt) {
	case "BEGIN", "COMMIT", "END", "ROLLBACK", "SAVEPOINT", "RELEASE":
		return true
	}
	return false
}

// rowid is a name of the rowid of a table that has one and does not use that name for a column of its own, else "".
func rowid(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) string {
	res, err := s.Q(ctx, "SELECT 1 FROM pragma_table_list(?) WHERE type = 'table' AND wr = 0", ref.Name) // SQLite 3.37 or newer
	if err != nil || len(res.Rows) != 1 {
		return ""
	}
	cols, err := s.CachedColumns(ctx, ref)
	if err != nil {
		return ""
	}
	for _, n := range []string{"rowid", "_rowid_", "oid"} {
		if !slices.ContainsFunc(cols, func(c db.Column) bool { return strings.EqualFold(c.Name, n) && !c.RowID }) {
			return n
		}
	}
	return ""
}

// pageOrder: the rowid is what a table is stored by and what every index entry ends in, so sorting by it is free.
func pageOrder(ctx context.Context, s *sqlbase.Session, q *db.RowQuery) (func(string) string, bool) {
	addr := rowid(ctx, s, q.ObjRef)
	if addr == "" {
		return nil, false
	}
	q.Tie = []string{addr}
	return nil, true
}

// walMode: only with a write-ahead log can others write while a read is open; the other journal modes would answer
// them "database is locked" until the cursor closes.
func walMode(ctx context.Context, pool *sql.DB) bool {
	var mode string
	return pool.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode) == nil && strings.EqualFold(mode, "wal")
}

// Path resolves the file a connection names: ~ expands, a relative path stays relative to the working directory.
func Path(c config.Connection) (string, error) {
	p := strings.TrimSpace(c.Database)
	if p == "" {
		return "", fmt.Errorf("connection %q: database must be the path of the SQLite file", c.Name)
	}
	if p == ":memory:" {
		return p, nil
	}
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		p = filepath.Join(home, strings.TrimPrefix(p, "~"))
	}
	return p, nil
}

func (drv) Open(ctx context.Context, c config.Connection, _ db.DialFunc) (db.Session, error) {
	path, err := Path(c)
	if err != nil {
		return nil, err
	}
	memory := path == ":memory:"
	if !memory {
		if st, err := os.Stat(path); err == nil && st.IsDir() {
			return nil, db.Advise(fmt.Errorf("%s is a folder, not a SQLite file", path), "That path is a folder. Give the path of the SQLite file.")
		} else if err != nil && c.ReadOnly {
			return nil, fmt.Errorf("open %s: %w", path, err)
		} else if err != nil {
			if _, derr := os.Stat(filepath.Dir(path)); derr != nil { // a new file is fine, a missing folder is a typo
				return nil, db.Advise(fmt.Errorf("open %s: the folder does not exist", path), "The folder of that path does not exist. Check the path of the file.")
			}
		}
	}
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "foreign_keys(1)")
	if c.ReadOnly && !memory {
		q.Set("mode", "ro") // the file is opened read-only as well, not only the client keyword check
	}
	dsn := "file:" + (&url.URL{Path: path}).EscapedPath() + "?" + q.Encode()
	if memory {
		dsn = "file::memory:?" + q.Encode()
	}
	pool, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	if memory {
		pool.SetMaxOpenConns(1) // every connection would get its own empty database
	} else {
		pool.SetMaxOpenConns(4 + db.MaxCursors)
	}
	pool.SetConnMaxIdleTime(5 * time.Minute)
	var version string
	// Reading the schema is what proves the file is a database: opening alone succeeds on any file.
	if err := pool.QueryRowContext(ctx, "SELECT sqlite_version() FROM (SELECT count(*) FROM sqlite_schema)").Scan(&version); err != nil {
		pool.Close()
		err = fmt.Errorf("open %s: %w", path, err)
		if strings.Contains(err.Error(), "file is not a database") {
			err = db.Advise(err, "That file is not a SQLite database, or it is encrypted.")
		}
		return nil, err
	}
	for _, st := range c.Bootstrap {
		if _, err := pool.ExecContext(ctx, st); err != nil {
			pool.Close()
			return nil, fmt.Errorf("bootstrap (%s): %w", st, err)
		}
	}
	name := "main"
	if !memory {
		name = filepath.Base(path)
	}
	return sqlbase.Open(engine, c, sqlbase.NewSQL(pool, sqlbase.SQLOptions{Normalize: normalize, Arg: arg, Affects: affects, CountsRows: countsRows, Dialect: "sqlite",
		Savepoint: &sqlbase.Savepoint{Set: "SAVEPOINT manydb_batch", Release: "RELEASE manydb_batch", Rollback: "ROLLBACK TO manydb_batch; RELEASE manydb_batch"}}), "SQLite "+version, name, ""), nil
}

// affects: after CREATE, DROP, BEGIN and the like SQLite still answers the row count of the last INSERT, UPDATE or DELETE.
func affects(stmt string) bool {
	switch sqlbase.FirstWord(stmt) {
	case "INSERT", "UPDATE", "DELETE", "REPLACE", "WITH": // a WITH that is asked about writes
		return true
	}
	return false
}

// normalize: the driver parses DATE / DATETIME / TIMESTAMP columns into time.Time; a DATE goes back to its text,
// unless it holds a time of day as well. An offset in the text becomes a zone without a name, also when it is the one
// of this machine: db.FormatValue shows those.
func normalize(v any, typ string) any {
	if t, ok := v.(time.Time); ok {
		if _, off := t.Zone(); off != 0 {
			return t.In(time.FixedZone("", off))
		}
		if strings.EqualFold(typ, "DATE") && t.Equal(t.Truncate(24*time.Hour)) {
			return t.Format("2006-01-02")
		}
	}
	return sqlbase.Widen(v)
}

func objects(ctx context.Context, s *sqlbase.Session, _ string) ([]db.Object, error) {
	res, err := s.Q(ctx, `SELECT name, type FROM sqlite_schema WHERE type IN ('table', 'view') AND name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list objects: %w", err)
	}
	out := make([]db.Object, 0, len(res.Rows))
	for _, r := range res.Rows {
		k := db.KindTable
		if sqlbase.Str(r[1]) == "view" {
			k = db.KindView
		}
		out = append(out, db.Object{ObjRef: db.ObjRef{Name: sqlbase.Str(r[0]), Kind: k}})
	}
	return out, nil
}

func tableSQL(ctx context.Context, s *sqlbase.Session, name string) string {
	res, err := s.Q(ctx, "SELECT sql FROM sqlite_schema WHERE name = ? AND type IN ('table', 'view')", name)
	if err != nil || len(res.Rows) == 0 {
		return ""
	}
	return sqlbase.Str(res.Rows[0][0])
}

var autoincRe = regexp.MustCompile(`(?i)\bAUTOINCREMENT\b`)

func columns(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.Column, error) {
	res, err := s.Q(ctx, "SELECT name, type, \"notnull\", dflt_value, pk, hidden FROM pragma_table_xinfo(?) ORDER BY cid", ref.Name)
	if err != nil {
		return nil, fmt.Errorf("columns of %s: %w", ref.Name, err)
	}
	fks, err := foreignKeys(ctx, s, ref)
	if err != nil {
		return nil, err
	}
	// INTEGER PRIMARY KEY is the rowid, but not with DESC or WITHOUT ROWID: those have an index for the key
	keyIndex, err := s.Q(ctx, "SELECT 1 FROM pragma_index_list(?) WHERE origin = 'pk'", ref.Name)
	if err != nil {
		return nil, fmt.Errorf("columns of %s: %w", ref.Name, err)
	}
	keys := 0
	for _, r := range res.Rows {
		if sqlbase.Int(r[4]) > 0 {
			keys++
		}
	}
	auto := autoincRe.MatchString(tableSQL(ctx, s, ref.Name))
	var out []db.Column
	for _, r := range res.Rows {
		hidden := sqlbase.Int(r[5])
		if hidden == 1 { // a virtual table's hidden column
			continue
		}
		c := db.Column{Name: sqlbase.Str(r[0]), Type: sqlbase.Str(r[1]), Nullable: sqlbase.Int(r[2]) == 0, PK: sqlbase.Int(r[4]) > 0}
		if r[3] != nil {
			c.Default, c.HasDef = sqlbase.Str(r[3]), true
		}
		if c.PK {
			c.Nullable = false
			c.RowID = keys == 1 && len(keyIndex.Rows) == 0 && strings.EqualFold(c.Type, "INTEGER")
			c.NullKey = sqlbase.Int(r[2]) == 0 && !c.RowID
		}
		switch {
		case hidden == 2:
			c.Extra = "GENERATED ALWAYS AS (...) VIRTUAL"
		case hidden == 3:
			c.Extra = "GENERATED ALWAYS AS (...) STORED"
		case c.PK && auto && strings.EqualFold(c.Type, "INTEGER"):
			c.Extra = "AUTOINCREMENT"
		}
		for i := range fks {
			if len(fks[i].Columns) == 1 && fks[i].Columns[0] == c.Name {
				c.FK = &fks[i]
			}
		}
		out = append(out, c)
	}
	return out, nil
}

var whereRe = regexp.MustCompile(`(?is)\)\s*WHERE\s+(.+?)\s*;?\s*$`)

func indexes(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.Index, error) {
	res, err := s.Q(ctx, `SELECT l.name, l."unique", l.origin, l.partial, (SELECT sql FROM sqlite_schema m WHERE m.type = 'index' AND m.name = l.name)
		FROM pragma_index_list(?) l ORDER BY l.seq DESC`, ref.Name)
	if err != nil {
		return nil, fmt.Errorf("indexes of %s: %w", ref.Name, err)
	}
	var out []db.Index
	for _, r := range res.Rows {
		ix := db.Index{Name: sqlbase.Str(r[0]), Unique: sqlbase.Int(r[1]) == 1, Primary: sqlbase.Str(r[2]) == "pk", Algorithm: "btree"}
		cols, err := s.Q(ctx, "SELECT name FROM pragma_index_info(?) ORDER BY seqno", ix.Name)
		if err != nil {
			return nil, fmt.Errorf("index %s: %w", ix.Name, err)
		}
		for _, c := range cols.Rows {
			if c[0] == nil {
				ix.Columns = append(ix.Columns, "<expression>") // an expression index: the DDL has the text
				continue
			}
			ix.Columns = append(ix.Columns, sqlbase.Str(c[0]))
		}
		if sqlbase.Int(r[3]) == 1 {
			if m := whereRe.FindStringSubmatch(sqlbase.Str(r[4])); m != nil {
				ix.Condition = m[1]
			}
		}
		out = append(out, ix)
	}
	return out, nil
}

func foreignKeys(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.ForeignKey, error) {
	res, err := s.Q(ctx, `SELECT id, "table", "from", "to", on_update, on_delete FROM pragma_foreign_key_list(?) ORDER BY id, seq`, ref.Name)
	if err != nil {
		return nil, fmt.Errorf("foreign keys of %s: %w", ref.Name, err)
	}
	var out []db.ForeignKey
	last := int64(-1)
	for _, r := range res.Rows {
		id := sqlbase.Int(r[0])
		if id != last {
			// SQLite keeps no constraint names: the id is stable for an unchanged table and names the key in the UI.
			out = append(out, db.ForeignKey{Name: fmt.Sprintf("fk_%s_%d", ref.Name, id), RefTable: sqlbase.Str(r[1]),
				OnUpdate: sqlbase.Str(r[4]), OnDelete: sqlbase.Str(r[5])})
			last = id
		}
		fk := &out[len(out)-1]
		fk.Columns = append(fk.Columns, sqlbase.Str(r[2]))
		if r[3] != nil { // NULL: the parent's primary key is meant
			fk.RefColumns = append(fk.RefColumns, sqlbase.Str(r[3]))
		}
	}
	return out, nil
}

var triggerRe = regexp.MustCompile(`(?is)^\s*CREATE\s+(?:TEMP\s+|TEMPORARY\s+)?TRIGGER\s+(?:IF\s+NOT\s+EXISTS\s+)?\S+\s+(BEFORE|AFTER|INSTEAD\s+OF)?\s*(INSERT|DELETE|UPDATE(?:\s+OF\s+[^\n]+?)?)\s+ON\b`)

func triggers(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.Trigger, error) {
	res, err := s.Q(ctx, "SELECT name, sql FROM sqlite_schema WHERE type = 'trigger' AND tbl_name = ? ORDER BY name", ref.Name)
	if err != nil {
		return nil, fmt.Errorf("triggers of %s: %w", ref.Name, err)
	}
	var out []db.Trigger
	for _, r := range res.Rows {
		t := db.Trigger{Name: sqlbase.Str(r[0]), Statement: sqlbase.Str(r[1]), Timing: "BEFORE"}
		if m := triggerRe.FindStringSubmatch(t.Statement); m != nil {
			if m[1] != "" {
				t.Timing = strings.ToUpper(strings.Join(strings.Fields(m[1]), " "))
			}
			t.Event = strings.ToUpper(strings.Join(strings.Fields(m[2]), " "))
		}
		out = append(out, t)
	}
	return out, nil
}

// ddl is the text SQLite keeps: the object's CREATE statement, then its indexes and triggers.
func ddl(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (string, error) {
	res, err := s.Q(ctx, `SELECT sql FROM sqlite_schema WHERE sql IS NOT NULL AND (name = ? OR tbl_name = ?)
		ORDER BY CASE type WHEN 'table' THEN 0 WHEN 'view' THEN 0 WHEN 'index' THEN 1 ELSE 2 END, name`, ref.Name, ref.Name)
	if err != nil {
		return "", fmt.Errorf("definition of %s: %w", ref.Name, err)
	}
	if len(res.Rows) == 0 {
		return "", fmt.Errorf("%s not found", ref.Name)
	}
	parts := make([]string, len(res.Rows))
	for i, r := range res.Rows {
		parts[i] = strings.TrimRight(sqlbase.Str(r[0]), "; \n") + ";"
	}
	return strings.Join(parts, "\n\n"), nil
}
