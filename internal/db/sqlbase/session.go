// Package sqlbase is the db.Session that the plain SQL engines share (SQLite, DuckDB, SQL Server, Oracle,
// Snowflake, BigQuery). An Engine says how the engine differs: its dialect, its catalog queries and its DDL
// spelling; a Backend carries statements to the server (database/sql, a command-line tool or an HTTP API).
package sqlbase

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

// ErrReadOnly is what a read_only connection answers to anything that is not a read.
var ErrReadOnly = errors.New("connection is read_only")

// Backend carries statements to one server.
type Backend interface {
	// Query runs one statement and reads at most limit rows (limit <= 0: every row). A statement without a
	// row set answers HasRows false and, where the engine tells, Affected.
	Query(ctx context.Context, text string, args []any, limit int) (*db.Result, error)
	// Run executes the statements in order and reports how many finished. atomic asks for one transaction:
	// a failure then leaves nothing applied.
	Run(ctx context.Context, stmts []db.Statement, atomic bool) (ran int, err error)
	Ping(ctx context.Context) error
	Close() error
}

// PinBackend is a Backend that can lend one dedicated connection (see db.Pinner).
type PinBackend interface {
	Pin(ctx context.Context) (Backend, error)
}

// StreamBackend is a Backend that is no database/sql pool and can still read a whole result bit by bit (see db.RowStreamer).
type StreamBackend interface {
	Stream(ctx context.Context, text string, args []any, each func(*db.Result) error) error
}

// Engine describes one SQL engine. Catalog functions that an engine does not have stay nil.
type Engine struct {
	Label   string // "SQLite", used in messages
	Caps    db.Capabilities
	Dialect db.Dialect

	Databases   func(ctx context.Context, s *Session) ([]string, error)
	Use         func(ctx context.Context, s *Session, name string) error // nil: the connection has one database
	Schemas     func(ctx context.Context, s *Session) ([]string, error)
	System      func(ctx context.Context, s *Session) ([]string, error) // the server's own schemas, see db.SystemSchemaLister
	Objects     func(ctx context.Context, s *Session, schema string) ([]db.Object, error)
	Columns     func(ctx context.Context, s *Session, ref db.ObjRef) ([]db.Column, error)
	Indexes     func(ctx context.Context, s *Session, ref db.ObjRef) ([]db.Index, error)
	Triggers    func(ctx context.Context, s *Session, ref db.ObjRef) ([]db.Trigger, error)
	ForeignKeys func(ctx context.Context, s *Session, ref db.ObjRef) ([]db.ForeignKey, error)
	DDL         func(ctx context.Context, s *Session, ref db.ObjRef) (string, error)
	// Source is db.TableDef.Source; PlanTable plans a change between two tables that have one, handled false falls through to
	// the generic planner.
	Source func(ctx context.Context, s *Session, ref db.ObjRef) ([]string, error)
	// Checks and Rest are what a schema diff reads besides, see db.CheckReader and db.SchemaRester.
	Checks    func(ctx context.Context, s *Session, ref db.ObjRef) ([]db.Check, error)
	Rest      func(ctx context.Context, s *Session, schema string) (*db.SchemaRest, error)
	PlanTable func(s *Session, old, new *db.TableDef) (out []db.Statement, handled bool, err error)
	// Settings is db.TableSettler. PlanSettings adds to plan, which turns old into new (old nil = create), what the settings need.
	Settings     func(ctx context.Context, s *Session, ref db.ObjRef) (*db.TableSettings, error)
	PlanSettings func(s *Session, old, new *db.TableDef, plan []db.Statement) ([]db.Statement, error)
	// Estimate answers a cheap row estimate; ok false falls through to COUNT(*).
	Estimate func(ctx context.Context, s *Session, ref db.ObjRef) (n int64, ok bool)
	// Plan replaces db.PlanSQL for engines whose parameters need the column types (BigQuery).
	Plan func(s *Session, changes []db.Change) ([]db.Statement, error)
	// ReadAs is the expression a table browse reads a column with, "" for the column as it is: for a type the
	// driver cannot read (Oracle XMLTYPE).
	ReadAs func(c db.Column) string
	// ReadAsKeeps: that expression is only another spelling of the value, and the result shows the column's own type.
	ReadAsKeeps bool
	// Warnings says what is wrong after a statement that worked, "" for nothing (Oracle compiles a routine with errors).
	Warnings func(ctx context.Context, s *Session, stmt string) string
	// Printed gives the context to run a statement of the user's with and, for afterwards, what the statement printed on
	// the server (Oracle DBMS_OUTPUT). It joins the result's message. Nil = the engine has nothing of the kind.
	Printed func(ctx context.Context) (context.Context, func() string)
	// Admin answers an operation itself; handled false falls through to the generic statements.
	Admin func(s *Session, op db.AdminOp, ref db.ObjRef, opts map[string]string) (out []db.Statement, handled bool, err error)
	// Autocommit reports a statement that cannot run inside a transaction or commits it implicitly (Oracle DDL,
	// SQL Server CREATE DATABASE): a batch holding one runs statement by statement.
	Autocommit func(stmt string) bool
	// Searchable says whether a column of this type takes part in the "Any column" filter. Nil = all.
	Searchable func(typ string) bool
	// FilterLit renders a filter's value as a literal of the column's type, for engines that do not convert text
	// themselves (Athena answers TYPE_MISMATCH to id = '5'). Nil = the values are bound as text.
	FilterLit func(typ, value string) string
	// Sparse: the API leaves columns out of a result when no row has a value there, or when there are no rows; a browsed
	// table then shows the columns of the catalog.
	Sparse bool
	// CountCosts: COUNT(*) reads the whole table and is billed (Athena), so it only runs when the exact number is asked for.
	CountCosts bool
	// AsStored names the column types whose stored text the driver replaces by a parsed value (SQLite dates), see
	// db.RowQuery.AsStored. Nil = none.
	AsStored func(typ string) bool
	// Cursor says whether a cut result may stay open while others use the database (see db.CursorExecer): its reads
	// must not block writers. Nil = never.
	Cursor func(ctx context.Context, pool *sql.DB) bool
	// PageOrder gives the pages of a table without a key an order: it sets q.Tie to the address of a row, or answers how
	// to change the SELECT where the server then reads the rows in one order without sorting them. ok false (as with a
	// nil PageOrder): there is none, and the UIs say so.
	PageOrder func(ctx context.Context, s *Session, q *db.RowQuery) (edit func(text string) string, ok bool)
	// KeyPages: the server enforces a primary key and honours db.RowQuery.At.
	KeyPages bool
	// WalkBy names an integer that addresses the rows of a table and costs nothing to sort by, "" where there is none:
	// a whole table is then read by it in short statements. For an engine whose readers block its writers.
	WalkBy func(ctx context.Context, s *Session, ref db.ObjRef) string
	// WalkRows is up to how many rows one of those statements reads where each costs more than its rows (DuckDB: a process).
	// 0 = db.StreamBatch.
	WalkRows int
	// Processes / Kill make the session a db.ProcessLister (set both or neither).
	Processes func(ctx context.Context, s *Session) ([]db.ProcessInfo, error)
	Kill      func(ctx context.Context, s *Session, id string) error

	DDLRules
}

// Session implements db.Session over an Engine and a Backend.
type Session struct {
	E    *Engine
	Conn config.Connection
	B    Backend
	Info string
	Dial db.DialFunc // how the engine reaches the server (an SSH tunnel), for engines that reconnect to switch database

	mu     sync.RWMutex
	dbname string
	schema string
	cols   map[string][]db.Column
}

// New builds a session. database and schema are what CurrentDatabase and CurrentSchema answer at first.
func New(e *Engine, conn config.Connection, b Backend, info, database, schema string) *Session {
	return &Session{E: e, Conn: conn, B: b, Info: info, dbname: database, schema: schema, cols: map[string][]db.Column{}}
}

func (s *Session) Caps() db.Capabilities {
	c := s.E.Caps
	switch {
	case s.E.Clone != nil || c.NoDesign || c.CloneNote != "":
	case c.Dialect == "sqlite":
		c.CloneNote = "Foreign keys and triggers are not copied."
	default: // CREATE TABLE ... AS SELECT
		c.CloneNote = "Only the columns and rows are copied: no keys, indexes, defaults or triggers."
	}
	return c
}
func (s *Session) ServerInfo() string             { return s.Info }
func (s *Session) Ping(ctx context.Context) error { return s.B.Ping(ctx) }
func (s *Session) Close() error                   { return s.B.Close() }

func (s *Session) CurrentDatabase() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.dbname
}

func (s *Session) CurrentSchema() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.schema
}

// SetCurrent records the database and schema after the engine switched; it also forgets cached columns.
func (s *Session) SetCurrent(database, schema string) {
	s.mu.Lock()
	s.dbname, s.schema, s.cols = database, schema, map[string][]db.Column{}
	s.mu.Unlock()
}

// SwapBackend replaces the backend (an engine that reconnects to switch database) and returns the old one.
func (s *Session) SwapBackend(b Backend) Backend {
	s.mu.Lock()
	old := s.B
	s.B = b
	s.mu.Unlock()
	return old
}

// Forget drops the cached column lists (after DDL).
func (s *Session) Forget() {
	s.mu.Lock()
	s.cols = map[string][]db.Column{}
	s.mu.Unlock()
}

// Q runs a catalog query and returns every row.
func (s *Session) Q(ctx context.Context, text string, args ...any) (*db.Result, error) {
	return s.B.Query(ctx, text, args, 0)
}

func (s *Session) Databases(ctx context.Context) ([]string, error) {
	if s.E.Databases == nil {
		return []string{s.CurrentDatabase()}, nil
	}
	return s.E.Databases(ctx, s)
}

func (s *Session) UseDatabase(ctx context.Context, name string) error {
	if name == s.CurrentDatabase() {
		return nil
	}
	if s.E.Use == nil {
		return fmt.Errorf("%s: a connection holds one database; open another connection for %q", s.E.Label, name)
	}
	return s.E.Use(ctx, s, name)
}

func (s *Session) Schemas(ctx context.Context) ([]string, error) {
	if s.E.Schemas == nil || !s.E.Caps.Schemas {
		return nil, nil
	}
	return s.E.Schemas(ctx, s)
}

// SystemSchemas implements db.SystemSchemaLister.
func (s *Session) SystemSchemas(ctx context.Context) ([]string, error) {
	if s.E.System == nil {
		return nil, nil
	}
	return s.E.System(ctx, s)
}

// SchemaOf is the schema a reference means: its own, else the current one.
func (s *Session) SchemaOf(ref db.ObjRef) string {
	if ref.Schema != "" {
		return ref.Schema
	}
	return s.CurrentSchema()
}

// Full fills in the current schema for engines that have schemas.
func (s *Session) Full(ref db.ObjRef) db.ObjRef {
	if s.E.Caps.Schemas {
		ref.Schema = s.SchemaOf(ref)
	}
	return ref
}

func (s *Session) Objects(ctx context.Context, schema string) ([]db.Object, error) {
	if s.E.Objects == nil {
		return nil, nil
	}
	if schema == "" {
		schema = s.CurrentSchema()
	}
	return s.E.Objects(ctx, s, schema)
}

func (s *Session) Columns(ctx context.Context, ref db.ObjRef) ([]db.Column, error) {
	if s.E.Columns == nil {
		return nil, fmt.Errorf("%s: columns cannot be listed", s.E.Label)
	}
	ref = s.Full(ref)
	cols, err := s.E.Columns(ctx, s, ref)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.cols[ref.Schema+"\x00"+ref.Name] = cols
	s.mu.Unlock()
	return cols, nil
}

// CachedColumns answers Columns from the cache when the table was listed before (DDL clears the cache).
func (s *Session) CachedColumns(ctx context.Context, ref db.ObjRef) ([]db.Column, error) {
	ref = s.Full(ref)
	s.mu.RLock()
	cols, ok := s.cols[ref.Schema+"\x00"+ref.Name]
	s.mu.RUnlock()
	if ok {
		return cols, nil
	}
	return s.Columns(ctx, ref)
}

func (s *Session) Indexes(ctx context.Context, ref db.ObjRef) ([]db.Index, error) {
	if s.E.Indexes == nil {
		return nil, nil
	}
	return s.E.Indexes(ctx, s, s.Full(ref))
}

func (s *Session) TableSource(ctx context.Context, ref db.ObjRef) ([]string, error) {
	if s.E.Source == nil {
		return nil, nil
	}
	return s.E.Source(ctx, s, s.Full(ref))
}

func (s *Session) Checks(ctx context.Context, ref db.ObjRef) ([]db.Check, error) {
	if s.E.Checks == nil {
		return nil, nil
	}
	return s.E.Checks(ctx, s, s.Full(ref))
}

func (s *Session) TableSettings(ctx context.Context, ref db.ObjRef) (*db.TableSettings, error) {
	if s.E.Settings == nil {
		return nil, nil
	}
	return s.E.Settings(ctx, s, s.Full(ref))
}

func (s *Session) SchemaRest(ctx context.Context, schema string) (*db.SchemaRest, error) {
	if s.E.Rest == nil {
		return nil, nil
	}
	return s.E.Rest(ctx, s, schema)
}

func (s *Session) Triggers(ctx context.Context, ref db.ObjRef) ([]db.Trigger, error) {
	if s.E.Triggers == nil {
		return nil, nil
	}
	return s.E.Triggers(ctx, s, s.Full(ref))
}

func (s *Session) ForeignKeys(ctx context.Context, ref db.ObjRef) ([]db.ForeignKey, error) {
	if s.E.ForeignKeys == nil {
		return nil, nil
	}
	return s.E.ForeignKeys(ctx, s, s.Full(ref))
}

func (s *Session) DDL(ctx context.Context, ref db.ObjRef) (string, error) {
	ref = s.Full(ref)
	if s.E.DDL != nil {
		return s.E.DDL(ctx, s, ref)
	}
	if ref.Kind != db.KindTable && ref.Kind != "" {
		return "", fmt.Errorf("%s: the definition of a %s cannot be read", s.E.Label, ref.Kind)
	}
	def, err := s.TableDef(ctx, ref)
	if err != nil {
		return "", err
	}
	st, err := s.planCreate(def, false)
	if err != nil {
		return "", err
	}
	parts := make([]string, len(st))
	for i, x := range st {
		parts[i] = x.Text + ";"
	}
	return strings.Join(parts, "\n"), nil
}

// TableDef reads a table's structure through the catalog functions.
func (s *Session) TableDef(ctx context.Context, ref db.ObjRef) (*db.TableDef, error) {
	ref = s.Full(ref)
	cols, err := s.Columns(ctx, ref)
	if err != nil {
		return nil, err
	}
	if len(cols) == 0 {
		return nil, fmt.Errorf("%s not found", s.E.Dialect.QualifiedName(ref))
	}
	def := &db.TableDef{Schema: ref.Schema, Name: ref.Name, Columns: cols}
	for _, c := range cols {
		if c.PK {
			def.PrimaryKey = append(def.PrimaryKey, c.Name)
		}
	}
	if def.Indexes, err = s.Indexes(ctx, ref); err != nil {
		return nil, err
	}
	for _, ix := range def.Indexes {
		if ix.Primary && len(ix.Columns) > 0 {
			def.PrimaryKey = ix.Columns // the index has the key order, the column list only the membership
		}
	}
	if def.ForeignKeys, err = s.ForeignKeys(ctx, ref); err != nil {
		return nil, err
	}
	return def, nil
}

func (s *Session) Script(ctx context.Context, kind db.ScriptKind, ref db.ObjRef) (string, error) {
	name := s.E.Dialect.QualifiedName(ref)
	switch kind {
	case db.ScriptCreate:
		return s.DDL(ctx, ref)
	case db.ScriptDrop:
		kw, ok := kindKeyword[ref.Kind]
		if !ok {
			return "", fmt.Errorf("cannot drop a %s", ref.Kind)
		}
		return "DROP " + kw + " " + name + ";", nil
	case db.ScriptTruncate:
		return strings.Join(s.truncate(name), ";\n") + ";", nil
	case db.ScriptSelectTop:
		if s.E.SelectTop != nil {
			return s.E.SelectTop(name) + ";", nil
		}
		return "SELECT * FROM " + name + s.E.Dialect.PageTail(100, 0, false) + ";", nil
	}
	return "", fmt.Errorf("unknown script kind %q", kind)
}

// filterCols lists the columns an "Any column" filter searches.
func (s *Session) filterCols(ctx context.Context, q db.RowQuery) ([]string, error) {
	if len(q.Filters.Active()) == 0 {
		return nil, nil
	}
	cols, err := s.CachedColumns(ctx, q.ObjRef)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, c := range cols {
		if c.Shown == "" && !c.Invisible && (s.E.Searchable == nil || s.E.Searchable(c.Type)) { // a match in a column that is not shown looks like none
			names = append(names, c.Name)
		}
	}
	return names, nil
}

// filterDialect is the engine's dialect, told the column types where the filters of q need them.
func (s *Session) filterDialect(ctx context.Context, q db.RowQuery) db.Dialect {
	if len(q.Filters.Active()) == 0 {
		return s.E.Dialect
	}
	cols, _ := s.CachedColumns(ctx, q.ObjRef) // filterCols read them already
	return s.E.Dialect.WithColumns(cols)
}

// typedFilters renders each filter with literals of its column's type when the engine asks for that (FilterLit).
func (s *Session) typedFilters(ctx context.Context, q db.RowQuery, names []string) (db.FilterSet, error) {
	active := q.Filters.Active()
	if s.E.FilterLit == nil || len(active) == 0 {
		return q.Filters, nil
	}
	cols, err := s.CachedColumns(ctx, q.ObjRef)
	if err != nil {
		return q.Filters, err
	}
	out := db.FilterSet{Or: q.Filters.Or}
	for _, f := range active {
		if f.Column != db.RawColumn {
			text, args, err := db.FilterSet{Filters: []db.Filter{f}}.Where(s.E.Dialect, names, 1)
			if err != nil {
				return q.Filters, err
			}
			lit := func(v any) string { return Lit(v, s.E.Dialect.BackslashEscapes, nil) }
			if db.ComparesValues(f.Op) {
				for _, c := range cols {
					if c.Name == f.Column {
						lit = func(v any) string { return s.E.FilterLit(c.Type, Str(v)) }
					}
				}
			}
			if text, err = Inline(text, args, s.E.Dialect.Param, lit); err != nil {
				return q.Filters, err
			}
			f = db.Filter{Column: db.RawColumn, Value: text, Enabled: true}
		}
		out.Filters = append(out.Filters, f)
	}
	return out, nil
}

// selectText is the SELECT for q.
func (s *Session) selectText(ctx context.Context, q db.RowQuery) (string, []any, error) {
	cols, err := s.filterCols(ctx, q)
	if err != nil {
		return "", nil, err
	}
	if q.Filters, err = s.typedFilters(ctx, q, cols); err != nil {
		return "", nil, err
	}
	text, args, err := db.BuildSelect(s.filterDialect(ctx, q), q, cols)
	if err != nil {
		return "", nil, err
	}
	if s.E.ReadAs != nil {
		if all, err := s.CachedColumns(ctx, q.ObjRef); err == nil {
			text = s.readAs(text, q.Columns, all)
		}
	}
	return text, args, nil
}

func (s *Session) Rows(ctx context.Context, q db.RowQuery) (*db.Result, error) {
	unique := s.E.KeyPages && q.Key == nil
	if q.Key == nil {
		if all, err := s.CachedColumns(ctx, q.ObjRef); err == nil { // no key known: see PageOrder
			for _, c := range all {
				if c.RowKey() {
					q.Key, unique = append(q.Key, c.Name), unique && !c.Nullable && !c.NullKey
				}
			}
		}
	}
	order := q.KeyOrder(s.E.Dialect, unique)
	var edit func(string) string
	fixed := len(q.Key) > 0 || q.Limit <= 0
	if !fixed && s.E.PageOrder != nil {
		edit, fixed = s.E.PageOrder(ctx, s, &q)
	}
	text, args, err := s.selectText(ctx, q)
	if err != nil {
		return nil, err
	}
	if edit != nil {
		text = edit(text)
	}
	start := time.Now()
	text, types := s.asStored(ctx, q, text)
	res, err := s.B.Query(ctx, text, args, 0)
	if err != nil {
		return nil, err
	}
	if s.E.Sparse && len(q.Columns) == 0 {
		if all, err := s.CachedColumns(ctx, q.ObjRef); err == nil {
			res = Fill(res, all)
		}
	}
	for i := range res.Columns {
		if t := types[res.Columns[i].Name]; t != "" {
			res.Columns[i].Type = t
		}
	}
	s.keepTypes(ctx, q, res)
	res.Unordered = !fixed && db.Loose(q, res)
	res.Ordered(s.E.Dialect, q, order)
	res.Duration = time.Since(start)
	return res, nil
}

// keepTypes gives the columns that ReadAs spelled differently their own type back (see ReadAsKeeps).
func (s *Session) keepTypes(ctx context.Context, q db.RowQuery, res *db.Result) {
	if !s.E.ReadAsKeeps {
		return
	}
	all, err := s.CachedColumns(ctx, q.ObjRef)
	if err != nil {
		return
	}
	for _, c := range all {
		if s.E.ReadAs(c) == "" {
			continue
		}
		for i := range res.Columns {
			if res.Columns[i].Name == c.Name {
				res.Columns[i].Type = c.Type
			}
		}
	}
}

// Fill gives res every column of cols, in their order; columns the catalog does not know follow.
func Fill(res *db.Result, cols []db.Column) *db.Result {
	at := map[string]int{}
	for i, c := range res.Columns {
		at[c.Name] = i
	}
	from := make([]int, 0, len(cols))
	out := *res
	out.Columns, out.Rows, out.HasRows = nil, make([][]any, len(res.Rows)), true
	for _, c := range cols {
		i, ok := at[c.Name]
		if delete(at, c.Name); !ok {
			i = -1
		}
		from = append(from, i)
		out.Columns = append(out.Columns, db.ResultColumn{Name: c.Name, Type: c.Type})
	}
	for i, c := range res.Columns {
		if _, left := at[c.Name]; left {
			from, out.Columns = append(from, i), append(out.Columns, c)
		}
	}
	for r, row := range res.Rows {
		out.Rows[r] = make([]any, len(from))
		for i, src := range from {
			if src >= 0 && src < len(row) {
				out.Rows[r][i] = row[src]
			}
		}
	}
	return &out
}

// asStored wraps the SELECT of q so that the engine's AsStored columns arrive unparsed: an expression such as +"col"
// has no declared type for the driver to act on. The inner SELECT keeps the filters and the sorting, and with them the
// index of a date column. types holds the declared types the result then lacks.
func (s *Session) asStored(ctx context.Context, q db.RowQuery, text string) (string, map[string]string) {
	if s.E.AsStored == nil || !q.AsStored {
		return text, nil
	}
	cols, err := s.Columns(ctx, q.ObjRef) // not the cached ones: the list below would hide a column added since
	if err != nil {
		return text, nil
	}
	all, names := db.ColumnTypes(cols), q.Columns
	if len(names) == 0 {
		for _, c := range cols {
			names = append(names, c.Name)
		}
	}
	types := map[string]string{}
	list := make([]string, len(names))
	for i, n := range names {
		list[i] = s.E.Dialect.Quote(n)
		if t := strings.ToUpper(all[n]); s.E.AsStored(t) {
			types[n] = t
			list[i] = "+" + list[i] + " AS " + list[i]
		}
	}
	if len(types) == 0 {
		return text, nil
	}
	return "SELECT " + strings.Join(list, ", ") + " FROM (" + text + ")", types
}

// readAs puts Engine.ReadAs into the select list of a BuildSelect text; names are the columns it asked for, none = *.
func (s *Session) readAs(text string, names []string, all []db.Column) string {
	expr := map[string]string{}
	for _, c := range all {
		if e := s.E.ReadAs(c); e != "" {
			expr[c.Name] = e
		}
	}
	if len(expr) == 0 {
		return text
	}
	was := "*"
	if len(names) == 0 {
		for _, c := range all {
			if !c.Invisible {
				names = append(names, c.Name)
			}
		}
	} else {
		was = strings.Join(quoteAll(s.E.Dialect, names), ", ")
	}
	list := quoteAll(s.E.Dialect, names)
	for i, n := range names {
		if e := expr[n]; e != "" {
			list[i] = e + " AS " + list[i]
		}
	}
	return "SELECT " + strings.Join(list, ", ") + strings.TrimPrefix(text, "SELECT "+was)
}

func quoteAll(d db.Dialect, names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = d.Quote(n)
	}
	return out
}

func (s *Session) Count(ctx context.Context, q db.RowQuery, estimate bool) (db.Count, error) {
	if estimate && len(q.Filters.Active()) == 0 && s.E.Estimate != nil {
		if n, ok := s.E.Estimate(ctx, s, s.Full(q.ObjRef)); ok && n > 0 {
			return db.Count{N: n}, nil
		}
	}
	if estimate && s.E.CountCosts && len(q.Filters.Active()) == 0 {
		return db.Count{}, fmt.Errorf("%s has no row estimate for this table; an exact count reads all of it", s.E.Label)
	}
	cols, err := s.filterCols(ctx, q)
	if err != nil {
		return db.Count{}, err
	}
	if q.Filters, err = s.typedFilters(ctx, q, cols); err != nil {
		return db.Count{}, err
	}
	text, args, err := db.BuildCount(s.filterDialect(ctx, q), q, cols)
	if err != nil {
		return db.Count{}, err
	}
	res, err := s.B.Query(ctx, text, args, 0)
	if err != nil {
		return db.Count{}, fmt.Errorf("count: %w", err)
	}
	if len(res.Rows) == 0 || len(res.Rows[0]) == 0 {
		return db.Count{}, errors.New("count: no result")
	}
	return db.Count{N: Int(res.Rows[0][0]), Exact: true}, nil
}

func (s *Session) Exec(ctx context.Context, stmt string, limit int) (*db.Result, error) {
	if res := db.NothingToRun(s.Caps().Lexer(), stmt); res != nil {
		return res, nil
	}
	name, use := db.UseTarget(stmt)
	use = use && s.E.Dialect.Name == "mssql"
	if s.Conn.ReadOnly && !use && !db.IsReadOnly(s.E.Dialect.Name, stmt) {
		return nil, ErrReadOnly
	}
	db.YieldFor(db.CursorServer(s.Conn), s.E.Dialect.Name, stmt)
	start := time.Now()
	if b, _ := s.B.(*SQLBackend); use && (b == nil || !b.pinned) { // a pinned connection keeps what USE does to it
		if err := s.UseDatabase(ctx, name); err != nil {
			return nil, err
		}
		return &db.Result{Message: "Database changed", Duration: time.Since(start)}, nil
	}
	run, printed := ctx, func() string { return "" }
	if s.E.Printed != nil {
		run, printed = s.E.Printed(ctx)
	}
	res, err := s.B.Query(run, stmt, nil, limit)
	if err != nil {
		if p := printed(); p != "" {
			err = fmt.Errorf("%w%s%s", err, PrintedBefore, p)
		}
		return nil, err
	}
	if use {
		s.SetCurrent(name, s.CurrentSchema())
	}
	if !res.HasRows {
		if res.Message == "" {
			res.Message = AffectedMessage(res.Affected)
		}
		if !db.IsReadOnly(s.E.Dialect.Name, stmt) {
			s.Forget() // it may have been DDL
			if s.E.Warnings != nil {
				if w := s.E.Warnings(ctx, s, stmt); w != "" {
					res.Message = w
				}
			}
		}
	}
	if p := printed(); p != "" {
		res.Printed = p
		if res.Message != "" {
			p = res.Message + "\n" + p
		}
		res.Message = p
	}
	res.Duration = time.Since(start)
	return res, nil
}

// ExecCursor is Exec that leaves a cut SELECT open for the next page (see db.CursorExecer). A pinned session never
// does: its connection may hold the user's transaction.
func (s *Session) ExecCursor(ctx context.Context, stmt string, limit int) (*db.Result, db.Cursor, error) {
	b, ok := s.B.(*SQLBackend)
	if !ok || b.pinned || s.E.Cursor == nil || limit <= 0 || b.DB.Stats().MaxOpenConnections == 1 || !db.CursorStatement(s.E.Dialect.Name, stmt) {
		res, err := s.Exec(ctx, stmt, limit)
		return res, nil, err
	}
	start := time.Now()
	res, cur, err := QueryCursor(ctx, b.DB, db.CursorServer(s.Conn), stmt, limit, b.Opts.Normalize, func(ctx context.Context) bool { return s.E.Cursor(ctx, b.DB) })
	if err != nil {
		return nil, nil, err
	}
	res.Duration = time.Since(start)
	return res, cur, nil
}

func (s *Session) Plan(changes []db.Change) ([]db.Statement, error) {
	if s.E.Caps.NoEdit {
		return nil, fmt.Errorf("%s: rows cannot be edited here", s.E.Label)
	}
	changes = db.WithSeen(changes)
	if s.E.Plan != nil {
		return s.E.Plan(s, changes)
	}
	return db.PlanSQL(s.E.Dialect, changes)
}

// Atomic is db.AtomicSession: one transaction, unless the engine has none or one of the statements commits by itself.
func (s *Session) Atomic(stmts []db.Statement) bool {
	return s.E.Caps.Transactions && (s.E.Autocommit == nil || !slices.ContainsFunc(stmts, func(st db.Statement) bool { return s.E.Autocommit(st.Text) }))
}

func (s *Session) Apply(ctx context.Context, stmts []db.Statement) error {
	if s.Conn.ReadOnly {
		for _, st := range stmts {
			if !st.ReadOnly && !db.IsReadOnly(s.E.Dialect.Name, st.Text) {
				return ErrReadOnly
			}
		}
	}
	defer s.Forget()
	db.YieldCursors(db.CursorServer(s.Conn))
	atomic := s.Atomic(stmts)
	clean := make([]db.Statement, len(stmts))
	for i, st := range stmts {
		clean[i] = st
		clean[i].Args = convertArgs(st.Args)
		if st.Check != nil {
			ck := *st.Check
			ck.Args = convertArgs(ck.Args)
			clean[i].Check = &ck
		}
	}
	ran, err := s.B.Run(ctx, clean, atomic)
	if err == nil {
		return nil
	}
	shown := ""
	if ran < len(stmts) {
		shown = stmts[ran].Shown()
	}
	sb, ok := s.B.(*SQLBackend)
	if atomic || ran == 0 || ok && sb.script != nil { // a script counts what stays itself
		failed := fmt.Errorf("statement %d (%s): %w", ran+1, shown, err)
		if !atomic && s.E.Caps.Transactions && ok && sb.script == nil && sb.Opts.Answered != nil && sb.Opts.Answered(err) { // the server refused the first one
			return db.NothingSaved(failed)
		}
		return failed
	}
	if db.CanTakeBack(stmts[:ran]) {
		failed := fmt.Errorf("statement %d (%s): %w", ran+1, shown, err)
		if !ok || sb.Opts.Answered == nil || !sb.Opts.Answered(err) {
			return db.TakeBack(stmts, ran, failed, nil)
		}
		return db.TakeBack(stmts, ran, failed, func(undo string) error {
			uctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), db.UndoTime)
			defer cancel()
			_, err := s.B.Run(uctx, []db.Statement{{Text: undo}}, false)
			return err
		})
	}
	return db.StoppedAt(ran, fmt.Errorf("statement %d (%s): %w (%d of %d statements were already applied and stay applied: %s cannot roll them back)",
		ran+1, shown, err, ran, len(stmts), s.E.Label))
}

// RowStillThere looks for the row stmts[i] should have changed, for a backend that runs the statements one by one.
func RowStillThere(ctx context.Context, b Backend, stmts []db.Statement, i int, affected int64) error {
	ck := db.CheckAfter(stmts, i, affected)
	if ck == nil {
		return nil
	}
	res, err := b.Query(ctx, ck.Text, ck.Args, 0)
	if err != nil {
		return fmt.Errorf("look for the row: %w", err)
	}
	if len(res.Rows) != 1 {
		return nil
	}
	return Judge(ck, res.Rows[0])
}

// Judge is ck.Judge for the row that its Text answered.
func Judge(ck *db.RowCheck, row []any) error {
	n := make([]int64, len(row))
	for i, v := range row {
		n[i] = Int(v)
	}
	return ck.Judge(n)
}

// pinSession is a Session whose backend can lend a connection; only it satisfies db.Pinner, so the UIs do not
// offer to hold a transaction open on engines that cannot.
type pinSession struct{ *Session }

func (s pinSession) Pin(ctx context.Context) (db.Session, error) {
	b, err := s.B.(PinBackend).Pin(ctx)
	if err != nil {
		return nil, err
	}
	p := &Session{E: s.E, Conn: s.Conn, B: b, Info: s.Info, Dial: s.Dial, dbname: s.CurrentDatabase(), schema: s.CurrentSchema(), cols: map[string][]db.Column{}}
	if sb, ok := b.(*SQLBackend); ok && sb.Opts.OpenTx != nil {
		return pinnedTx{p, sb}, nil
	}
	return p, nil
}

// pinnedTx is a pinned session of an engine that tells whether a transaction is open.
type pinnedTx struct {
	*Session
	b *SQLBackend
}

func (s pinnedTx) InTx() bool { return s.b.inTx.Load() }

// Base unwraps the *Session of a session this package opened (nil for any other).
func Base(s db.Session) *Session {
	switch x := s.(type) {
	case *Session:
		return x
	case pinSession:
		return x.Session
	case pinnedTx:
		return x.Session
	}
	return nil
}

// Open is New as a db.Session: one that can be pinned when the backend can.
func Open(e *Engine, conn config.Connection, b Backend, info, database, schema string) db.Session {
	s := New(e, conn, b, info, database, schema)
	if _, ok := b.(PinBackend); ok {
		return pinSession{s}
	}
	return s
}

// Processes and Kill make every sqlbase session satisfy db.ProcessLister; Caps.ProcessList says whether they work.
func (s *Session) Processes(ctx context.Context) ([]db.ProcessInfo, error) {
	if s.E.Processes == nil {
		return nil, fmt.Errorf("%s has no process list", s.E.Label)
	}
	return s.E.Processes(ctx, s)
}

func (s *Session) Kill(ctx context.Context, id string) error {
	if s.E.Kill == nil {
		return fmt.Errorf("%s cannot stop a running statement", s.E.Label)
	}
	if s.Conn.ReadOnly {
		return ErrReadOnly
	}
	return s.E.Kill(ctx, s, id)
}

var (
	_ db.Session       = (*Session)(nil)
	_ db.Pinner        = pinSession{}
	_ db.TxReporter    = pinnedTx{}
	_ db.ProcessLister = (*Session)(nil)
)

// PrintedBefore stands between an error and what the statement printed before it.
const PrintedBefore = "\nprinted before the error:\n"

// AffectedMessage is the message for a statement without a row set.
func AffectedMessage(n int64) string {
	if n == 1 {
		return "1 row affected"
	}
	return fmt.Sprintf("%d rows affected", n)
}

func convertArgs(in []any) []any {
	out := make([]any, len(in))
	for i, a := range in {
		out[i] = ConvertArg(a)
	}
	return out
}

// ConvertArg turns the UI's special cell values into driver values.
func ConvertArg(a any) any {
	switch a {
	case db.Null:
		return nil
	case db.Empty:
		return ""
	}
	if e, ok := a.(db.Expr); ok {
		return string(e)
	}
	return a
}

// IsDDL reports a statement that changes structure (the first keyword decides).
func IsDDL(text string) bool {
	f := strings.Fields(text)
	if len(f) == 0 {
		return false
	}
	switch strings.ToUpper(f[0]) {
	case "CREATE", "ALTER", "DROP", "RENAME", "TRUNCATE", "COMMENT", "GRANT", "REVOKE":
		return true
	}
	return false
}
