// Package db is the engine-neutral contract between the UI and the five drivers
// (postgres, mysql, clickhouse, redis, mongodb). The UI only talks to Session and
// consults Capabilities to hide what an engine lacks.
package db

import (
	"context"
	"errors"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"manydb/internal/config"
)

// DialFunc lets drivers connect through an SSH tunnel. Nil means net.Dialer.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Use makes an HTTP transport connect through d. The proxy of the environment (HTTP_PROXY) is left out then: the
// tunnel is the connection's own way to the server.
func (d DialFunc) Use(tr *http.Transport) {
	if d != nil {
		tr.DialContext, tr.Proxy = d, nil
	}
}

// Driver opens sessions. conn.Password is already resolved (password_cmd run by the caller).
type Driver interface {
	Name() string
	Open(ctx context.Context, conn config.Connection, dial DialFunc) (Session, error)
}

type Capabilities struct {
	Schemas        bool // PostgreSQL
	Indexes        bool // Index tab exists
	Triggers       bool // Triggers popover exists
	ForeignKeys    bool
	Views          bool
	MatViews       bool
	Functions      bool // functions + procedures
	Sequences      bool
	ReorderColumns bool // MySQL, ClickHouse, CockroachDB
	MoveRebuilds   bool // ReorderColumns by making the table again (CockroachDB): not worth it for a new column, which goes to the end
	RenameDB       bool
	Transactions   bool // Apply() is atomic
	ProcessList    bool
	Users          bool
	Document       bool     // grid also offers Json/Tree views (MongoDB, Redis, DynamoDB, Elasticsearch)
	Editor         string   // "sql" | "redis" | "mongo"
	Dialect        string   // "postgres" | "mysql" | "clickhouse" | "redis" | "mongo" | "sqlite" | "duckdb" | "cql" | "partiql" | "athena" | "elasticsearch" | "influxql" | "influxsql"
	DatabaseNoun   string   // "database" (SQL, Mongo) or "db index" (Redis)
	Types          []string // column types offered by the structure editor / Set Value; empty = the PostgreSQL list
	// What the menus and buttons must not offer, because the engine or its API has no way to do it.
	NoEdit       bool   // rows are read only: no cell edits, no added, pasted, bulk updated or imported rows
	NoDesign     bool   // no table designer: no new table, structure change, clone or rename
	NoBulkUpdate bool   // no "update every row the filter matches" (it is planned as an SQL UPDATE)
	NoDrop       bool   // tables are not truncated or dropped from the sidebar
	NoDatabases  bool   // databases are not created or dropped
	NoNewDB      bool   // databases are not created; dropping one empties it (Redis: FLUSHDB)
	Cascade      bool   // DROP and TRUNCATE can take what depends on the object along (see CanCascade)
	CloneNote    string // what a clone leaves out, said in its dialog; "" = nothing
	ObjectLimit  int    // Objects stops at this many (0 = it lists all): the session is a db.ObjectFinder then
	NoSchemaDDL  bool   // schemas are listed, but not created or dropped
	NoDropKinds  []Kind // objects of these kinds are not dropped from the sidebar
	Strings      string `json:"-"` // how the session reads strings, "" = as Dialect does by default (LexPlain, ...); see Lexer
	KeepZero     bool   `json:"-"` // the server can be told to store a 0 in an AUTO_INCREMENT column (see the constant KeepZero)
	Explain      string // plan format: "" = by Dialect, "text" = plain EXPLAIN, "none" = unsupported
}

// ExplainMode is the key ExplainStatement and ExplainTree take: the Dialect unless the profile says otherwise.
func (c Capabilities) ExplainMode() string {
	if c.Explain != "" {
		return c.Explain
	}
	return c.Dialect
}

// CanCascade is whether a drop or truncate of a kind may be asked to take the dependents along. Oracle has it for tables only.
func (c Capabilities) CanCascade(k Kind) bool {
	return c.Cascade && (k == KindTable || c.Dialect == "postgres")
}

type Kind string

const (
	KindTable     Kind = "table" // also Mongo collections and Redis keys
	KindView      Kind = "view"
	KindMatView   Kind = "matview"
	KindFunction  Kind = "function"
	KindProcedure Kind = "procedure"
	KindSequence  Kind = "sequence"
	KindType      Kind = "type"
	KindPackage   Kind = "package" // Oracle
	KindTrigger   Kind = "trigger" // Oracle, whose triggers can also belong to a schema or a view; elsewhere they are listed with their table
)

// ObjRef names an object. Schema is "" for engines without schemas.
type ObjRef struct {
	Schema string
	Name   string
	Kind   Kind
	Args   string `json:",omitempty"` // PostgreSQL functions and procedures: "(a integer)", which tells overloads apart; empty: not said
}

type Object struct {
	ObjRef
	Detail string // row estimate / size / redis key type, shown dimmed
}

type Column struct {
	Name     string
	OrigName string // set by the UI when loaded from the server; Name != OrigName means rename, "" means new column
	Type     string
	Nullable bool
	Default  string // SQL expression text; "" = none
	HasDef   bool
	PK       bool
	// KeyNotUnique: PK marks a key that several rows can share (the ClickHouse sorting key), so it must not
	// be what an UPDATE or DELETE matches on. See RowKey.
	KeyNotUnique bool
	Extra        string // auto_increment, identity, comment...
	RowID        bool   `json:",omitempty"` // SQLite: another name of the rowid, which SQLite numbers itself
	Invisible    bool   `json:",omitempty"` // Oracle, MySQL, MariaDB, SQL Server (HIDDEN), CockroachDB (NOT VISIBLE), ClickHouse (MATERIALIZED, ALIAS, EPHEMERAL): SELECT * leaves it out, and so do the grid and, unless asked, an export
	NullKey      bool   `json:"-"`          // SQLite: a key column without NOT NULL, which holds any number of NULLs there
	JSONText     bool   `json:"-"`          // MariaDB: a JSON column, which its server keeps and compares as text
	Composite    bool   `json:"-"`          // PostgreSQL: a type made with CREATE TYPE ... AS (...)
	// Bind: CockroachDB: the types that a value sent for the column is cast to, one after the other, and BindKey one that is
	// compared with it. NoList: it has no IN there.
	Bind, BindKey []string `json:"-"`
	NoList        bool     `json:"-"`
	ServerText    bool     `json:"-"` // ClickHouse: a type that the client cannot read, so its cells show the server's own text
	Shown         string   `json:"-"` // Oracle: the expression that shows a value of a user's type, which is read-only here and has no SQL literal
	FK            *ForeignKey
	Props         ColumnProps `json:"-"` // read for a schema diff only, see ColumnDetailer
}

// ColumnProps is what PostgreSQL keeps for a column besides its type. PlanTable compares it when the new side is Exact; a form does
// not know it.
type ColumnProps struct {
	Collation            string // as SQL, with its schema; "" = the one of the type
	Storage, TypeStorage string // PLAIN, EXTERNAL, EXTENDED or MAIN: of the column, and what its type starts with
	Compression          string // pglz or lz4; "" = the server's setting
	Comment              string
	// Type is CockroachDB's own spelling of the type, "INT4" or "GEOMETRY(POINT,4326)", where format_type gives PostgreSQL's names,
	// which mean something else there. "" on every other engine, and for a type of the user's own.
	Type string
}

// ColumnDetailer is implemented by sessions whose columns have ColumnProps; the answer is by column name.
type ColumnDetailer interface {
	ColumnDetails(ctx context.Context, ref ObjRef) (map[string]ColumnProps, error)
}

// RowKey says whether the column is part of a key that identifies exactly one row.
func (c Column) RowKey() bool { return c.PK && !c.KeyNotUnique }

type ForeignKey struct {
	Name       string
	Columns    []string
	RefSchema  string
	RefTable   string
	RefColumns []string
	OnUpdate   string // NO ACTION | RESTRICT | CASCADE | SET NULL | SET DEFAULT
	OnDelete   string
	Options    string // what else the engine says about the key, as SQL (MATCH FULL, DEFERRABLE); kept when the key is made again
	AutoName   bool   `json:"-"` // as in Index
}

type Index struct {
	Name      string
	Columns   []string
	Unique    bool
	Primary   bool
	Algorithm string
	Condition string
	Options   string // what else the engine says about the index, as SQL (INCLUDE, WITH, COMMENT); kept when it is made again
	// Constraint is the definition of the constraint that the index stands behind, as SQL: all of it on PostgreSQL, what comes
	// before the columns ("UNIQUE CLUSTERED") on SQL Server, Oracle and DuckDB. It is read from the server and never taken from a
	// client.
	Constraint string `json:"-"`
	AutoName   bool   `json:"-"` // the server made up the name, which is another one in every schema
}

// Rule is what the constraint behind the index asks for beyond unique columns, "" for nothing: an exclusion, a check that waits
// for the end of the transaction. A plain index cannot stand in for it.
func (ix Index) Rule() string {
	c := ix.Constraint
	if strings.HasPrefix(c, "EXCLUDE ") || strings.Contains(c, " WITHOUT OVERLAPS)") {
		return c
	}
	if i := strings.LastIndex(c, ") DEFERRABLE"); i >= 0 {
		return c[i+2:]
	}
	return ""
}

type Trigger struct {
	Name      string
	Timing    string // BEFORE | AFTER | INSTEAD OF
	Event     string // INSERT | UPDATE | DELETE...
	Statement string

	OrigName   string `json:",omitempty"` // the name before an edit, when the editor changed it
	Constraint bool   `json:",omitempty"` // PostgreSQL: CREATE CONSTRAINT TRIGGER
	State      string `json:",omitempty"` // PostgreSQL: DISABLE | ENABLE REPLICA | ENABLE ALWAYS, empty for a trigger that is on
}

// TableDef is the editable structure of a table.
type TableDef struct {
	Schema      string
	Name        string
	Columns     []Column
	PrimaryKey  []string
	Indexes     []Index
	ForeignKeys []ForeignKey
	// Exact: as the new side of PlanTable, an index or a key without Options has none. A form does not know them and leaves
	// them empty, which keeps what is there.
	Exact bool `json:"-"`
	// Offline: as the old side of PlanTable, this structure is not what the server has now (the state a migration
	// leaves behind), so what the planner finds there is only the start of it.
	Offline bool `json:"-"`
	// KeysGone: as the old side of PlanTable, the foreign keys of other tables to this one that the plan drops before this change
	// (Schema and Name of the table, Args the key). The server still has them while it is planned.
	KeysGone []ObjRef `json:"-"`
	// KeyedBy: as the old side of PlanTable, the columns that foreign keys of other tables of a schema diff point to and that are there
	// during this change. The server may not have these keys yet.
	KeyedBy []string `json:"-"`
	// Source: the statements the engine keeps for the table and its indexes, when a diff is planned from them (SQLite, see
	// TableSourcer). The other fields say the same, less exactly.
	Source []string `json:"-"`
	// Checks: the CHECK constraints, read for a schema diff only (see CheckReader). Elsewhere it is empty on both sides of
	// PlanTable, which leaves them alone.
	Checks []Check `json:"-"`
	// Partition: read for a schema diff only. Everywhere else it is empty on both sides of PlanTable, which leaves it alone.
	Partition Partition `json:"-"`
	// Spec: read for a schema diff only, see TableSpecer. Keep: the parts that the diff leaves as they are, see LeftOut.
	Spec *TableSpec      `json:"-"`
	Keep map[string]bool `json:"-"`
	// Settings: read for a schema diff only, see TableSettler. nil on one side: not compared.
	Settings *TableSettings `json:"-"`
	// Sequences: read for a schema diff only, see SequenceOwner.
	Sequences []OwnSequence `json:"-"`
}

// OwnSequence is a sequence that belongs to a column of a table and goes with it, whether the column's default calls it or not. It is
// in the table's schema. Options is all that follows the name in its CREATE SEQUENCE. Identity: the server makes it with the column.
type OwnSequence struct {
	Column, Name, Options string
	Identity              bool
}

var (
	cacheRe    = regexp.MustCompile(`(PER (?:NODE|SESSION) )?CACHE (\d+)`)
	cacheEndRe = regexp.MustCompile(`PER (?:NODE|SESSION) CACHE (\d+)$`) // the last option there; a name before it can hold anything
)

// CacheChange are the options that turn the cache of a sequence with the options was into that of is. A CACHE without its kind, of
// PostgreSQL or of a sequence that the user may not look into, is the same as one of either kind with that number.
func CacheChange(was, is string) (out []string) {
	read := func(s string) (kind, n string) {
		if m := cacheRe.FindStringSubmatch(s); m != nil && m[2] != "1" {
			return m[1], m[2]
		}
		return "", "1"
	}
	const node, session = "PER NODE ", "PER SESSION "
	kindA, a := read(was)
	kindB, b := read(is)
	if a == b && (kindA == kindB || kindA == "" || kindB == "") {
		return nil
	}
	switch {
	case kindA == session && kindB != session: // it goes first, and may hide one per node
		out = append(out, session+"CACHE 1")
		if b == "1" {
			kindB = node
		}
	case kindA == node && kindB == session:
		out = append(out, node+"CACHE 1")
	case b == "1":
		kindB = kindA
	}
	return append(out, kindB+"CACHE "+b)
}

// PlainCache is the options, or the CREATE SEQUENCE, of a sequence without the kind of its cache.
func PlainCache(s string) string { return cacheEndRe.ReplaceAllString(s, "CACHE $1") }

// SequenceOwner is implemented by sessions whose columns can own sequences.
type SequenceOwner interface {
	OwnSequences(ctx context.Context, ref ObjRef) ([]OwnSequence, error)
}

// Check is a CHECK constraint: Def is what follows its name, "CHECK (qty > 0) NOT VALID".
type Check struct{ Name, Def string }

// CheckReader is implemented by sessions that read a table's own CHECK constraints for a schema diff; those that belong to a
// column's definition (Extra) or come from another table are not among them.
type CheckReader interface {
	Checks(ctx context.Context, ref ObjRef) ([]Check, error)
}

// SchemaRest is what a schema holds besides its tables, for a schema diff. Enums are compared and planned, Objects compared and
// named. NotCompared are the kinds of objects that could not be read, in words.
type SchemaRest struct {
	Enums       []Enum
	Objects     []SchemaObject
	NotCompared []string
	Domains     map[string]Domain // by name; each is one of Objects, too
	CacheKinds  bool              // the CACHE of a sequence says PER NODE or PER SESSION, which only CockroachDB takes
}

// Domain is a PostgreSQL domain in the parts that ALTER DOMAIN changes. Inside: an array, a composite type or a range is made of it, and
// the server then checks no values of it.
type Domain struct {
	Base, Default string // Base with its collation
	NotNull       bool
	Checks        []Check
	Inside        bool
}

// Enum is a PostgreSQL enum type. UsedBy names what else than a table of its schema uses it: the server does not drop it then.
type Enum struct {
	Name   string
	Values []string
	UsedBy string
}

// SchemaObject is one object that a schema diff does not plan. Table is the one it belongs to, Kind its kind in the plural
// ("triggers"). Two of the same Kind, Table and Name are the same when their Def is, and one without a Def is as none. Setting:
// it is not an object but a property of the table, or of its column Name, and Def says which.
type SchemaObject struct {
	Kind, Table, Name, Def string
	Setting                bool
}

// SchemaRester is implemented by sessions that read a SchemaRest; nil = the engine does not.
type SchemaRester interface {
	SchemaRest(ctx context.Context, schema string) (*SchemaRest, error)
}

// Qualifier is implemented by sessions that leave the schema out of a name inside an expression when their search path finds it.
// Qualified runs f on a session that writes every one.
type Qualifier interface {
	Qualified(ctx context.Context, f func(Session) error) error
}

// Partition says how the engine spreads the rows of a table; the zero value is an ordinary one.
type Partition struct {
	By string // what follows PARTITION BY: with the partitions on MySQL, without them on PostgreSQL, where each is a table
	// PostgreSQL: the table is a partition of Parent, for the rows of Bound (FOR VALUES ... or DEFAULT). Its columns are Parent's, but
	// for defaults and NOT NULL.
	ParentSchema, Parent, Bound string
	Foreign                     bool     // the partition is a foreign table
	Indexes, ForeignKeys        []string // names of those that are part of Parent's (a foreign key also: of a key into a partitioned table)
	Outside                     int      // how many partitions it has in other schemas

	Inherits  []ObjRef // PostgreSQL: the tables this ordinary one inherits from, in their order
	Inherited []string // the columns it has only from them: a change there reaches them, and no statement for this table can
}

// TablePartitioner is implemented by sessions whose tables can be partitioned.
type TablePartitioner interface {
	TablePartition(ctx context.Context, ref ObjRef) (Partition, error)
}

// TableSourcer is implemented by sessions that may keep the text of a table's definition; nil = the engine does not.
type TableSourcer interface {
	TableSource(ctx context.Context, ref ObjRef) ([]string, error)
}

type ResultColumn struct {
	Name string
	Type string
}

// Result is one statement's outcome. Rows hold normalized values: nil, string, []byte,
// bool, int64, uint64, float64, time.Time, or json-ish text for nested documents.
type Result struct {
	Columns   []ResultColumn
	Rows      [][]any
	Docs      []string // optional raw JSON per row for Json/Tree views (Document engines)
	Affected  int64    // for statements without a row set
	HasRows   bool     // false for INSERT/UPDATE/DDL: show Message view
	Message   string   // server notices, "3 rows affected"
	Printed   string   // the end of Message that is the server's own text (PRINT, RAISE NOTICE, DBMS_OUTPUT), which may hold any value
	Duration  time.Duration
	Truncated bool // stopped at the row limit

	// Unordered is set by Rows on one page of several when nothing gives them an order: another page may hold some of
	// its rows again, and a row may be on none. The UIs say so.
	Unordered bool

	// PageSort is set by Rows on one page of several that is in the asked order only by itself, because the server cannot
	// sort by that column: what the UIs tell the user about it.
	PageSort string

	// Order is set by Rows on a page whose rows are in the order of a unique key without NULL: the page next to it can be
	// found by that key (see Beside). Walked is set when the page itself was.
	Order  []Sort
	Walked *Walked

	// More are the results after this one, of a procedure or a batch that answers with several. They have no cursor and
	// cannot be edited.
	More []*Result

	From *ObjRef // the table the rows were read from, where the driver asked the server for it (NameWhatWasRead)
}

type Sort struct {
	Column string
	Desc   bool
}

type RowQuery struct {
	ObjRef
	Filters FilterSet
	Sort    []Sort
	Columns []string // visible columns; empty = all
	Limit   int
	Offset  int
	Key     []string // primary key columns in key order; they come last in the order of the rows, so that pages are stable
	Tie     []string // SQL expressions that order rows with equal values where there is no Key: a row address. Only drivers set it
	// Seek reads the page after a key value instead of skipping Offset rows, which makes walking a whole table
	// linear: OFFSET n re-reads the n rows before it on every page. Only the engines CanSeek names honour it, and
	// only with rows sorted by that one column ascending.
	Seek *Seek
	// At finds the page by the key of the row next to it. Set it for ReadPage only: that asks for one row more, turns the
	// rows of a page before a key round, and goes back to Offset where the driver does not honour it (it says so in Result.Walked).
	At *PageKey
	// AsStored asks for the text a table holds where the driver would parse it (SQLite dates): for rows that are
	// edited or restored. An export wants the parsed value.
	AsStored bool
}

// Cut says whether a page with that many rows is one of several.
func (q RowQuery) Cut(rows int) bool { return q.Limit > 0 && (q.Offset > 0 || rows >= q.Limit) }

// RowID is a key cell that carries the version of the row it was read from, for an engine that makes a write conditional
// on it (Elasticsearch). It reads and prints as ID. Rows returns it when RowQuery.AsStored is set.
type RowID struct {
	ID      string
	Version any // the driver's own; comparable
}

func (r RowID) String() string { return r.ID }

// TableResolver is implemented by sessions whose table names can stand for other tables.
type TableResolver interface {
	// OneTable says whether name is certainly one table, and that table's own name.
	OneTable(ctx context.Context, name string) bool
}

// ObjectFinder is implemented by sessions that can hold more objects than Objects lists (Caps.ObjectLimit): Redis keys.
type ObjectFinder interface {
	// ObjectTotal is how many objects there are, listed or not.
	ObjectTotal(ctx context.Context) (int64, error)
	// FindObjects asks the server for the objects with text in their name, in any case, at most limit of them. ^ and $
	// anchor it as in the sidebar's filter; text with a * is a pattern for the whole name.
	FindObjects(ctx context.Context, text string, limit int) (FoundObjects, error)
}

type FoundObjects struct {
	Objects []Object
	More    bool // stopped at the limit: there are more matches
	Partial bool // stopped after some time: not every name was looked at
}

// Finder is sess as an ObjectFinder, when its list of objects can be cut.
func Finder(sess Session) (ObjectFinder, bool) {
	f, ok := sess.(ObjectFinder)
	return f, ok && sess.Caps().ObjectLimit > 0
}

// Seek is "rows whose Column is greater than After". Column is a single integer key.
type Seek struct {
	Column string
	After  int64
}

// CanSeek reports whether an engine's Rows honours RowQuery.Seek: the SQL engines that build their SELECT with
// BuildSelect. CQL is left out (a range on a partition key is not allowed there), and so are the document and
// key-value engines.
func CanSeek(dialect string) bool {
	switch dialect {
	case "postgres", "mysql", "sqlite", "duckdb", "clickhouse", "mssql", "oracle", "snowflake", "bigquery", "athena":
		return true
	}
	return false
}

type Count struct {
	N     int64
	Exact bool
}

// Special cell values the UI hands to Plan.
type special int

const (
	Null    special = iota // SQL NULL
	Default                // column DEFAULT
	Empty                  // empty string
)

// JSONValue is a new cell value written as one JSON value, for the document engines (see DocumentJSON): unlike the text of
// an edited cell it says whether 5 is a number or a string, and holds what the engine's own JSON form has a spelling for,
// such as {"$oid": "..."} or {"$ss": [...]}.
type JSONValue string

// DocValue is a value cut out of a Result.Docs document, in the engine's own JSON form: it is stored exactly as it was
// there. A JSONValue may come from a program that knows no dates or 64-bit numbers, so the field's type helps to read it.
type DocValue string

// DocumentJSON reports whether an engine's rows are documents that Result.Docs holds in full and Plan takes back as
// JSONValue cells: MongoDB, DynamoDB and Elasticsearch. Their JSON exports and imports use that form, so nothing is lost on
// the way.
func DocumentJSON(dialect string) bool {
	return dialect == "mongo" || dialect == "partiql" || dialect == "elasticsearch"
}

// Expr is a raw SQL expression such as NOW(); engines translate where needed.
type Expr string

type ChangeKind int

const (
	Insert ChangeKind = iota
	Update
	Delete
)

type KeyVal struct {
	Col string
	Val any // string | nil/Null/Default/Empty | Expr | []byte | other driver values
}

// Change is one pending GUI edit. Key identifies the row (PK columns with original values,
// or every original value when the table has no PK).
type Change struct {
	Kind ChangeKind
	ObjRef
	Key []KeyVal
	Set []KeyVal
	// Like is the document (in the form of Result.Docs) that a new row is a copy of, "" for any other change. The document
	// engines (see DocumentJSON) take the types of the copied values from it, which their text does not show: 5 or "5".
	Like string
	// KeepIdentity: an Insert whose Set holds values for a column the server always generates itself (an identity
	// column of PostgreSQL or SQL Server) or generates for a 0 (AUTO_INCREMENT of MySQL): undoing a delete puts the row back
	// under its old key. A row that is new, a duplicate too, does not say it.
	KeepIdentity bool
	// Was is the row that an update or a delete was made on, as it was loaded (masked values as the placeholder); nil when it is not
	// known. Cols has the names of all columns of the table, when they are known. Redis needs both: a list element is only named by
	// its place, which another client can give to another element, and a key can have become one of another type.
	Was  []KeyVal
	Cols []string
	// Seen are the values of Was that the statement compares, so that it does not write over what someone else has stored since, and
	// Unseen the columns where that cannot be done. CheckChanged sets both; nil = the key alone finds the row.
	Seen   []Seen
	Unseen []string
	held   int // how many entries at the end of Key are those of Seen (see WithSeen)
}

// Statement is something Apply can run. Text is shown in Preview and the console log.
// SQL engines run Text with Args; Redis and Mongo parse Text themselves and leave Args nil.
type Statement struct {
	Text     string
	Args     []any
	Display  string // Text with args inlined, for Preview/history; falls back to Text
	ReadOnly bool
	Check    *RowCheck   `json:"-"` // set on a planned change of one row: how to tell that the row is gone
	Row      *InsertRow  `json:"-"` // set on a planned insert: see JoinRows
	Change   int         `json:"-"` // which of the changes given to Plan it is for, counted from 1; 0 = it is for none
	Undo     string      `json:"-"` // on an engine that keeps what is done when a later statement fails: takes this one back (see TakeBack)
	Empties  []string    `json:"-"` // set on a truncate that cascades: the other tables it empties, as text with their row counts
	Convert  *Conversion `json:"-"` // set on a planned change of a column's type where the server does not check the values first (ClickHouse)
}

// Conversion says which values a statement gives another type, and how to take that back.
type Conversion struct {
	Ref          ObjRef
	Column, Type string   // the column as it is called before the plan runs, and its new type
	Undo         []string // statements that give it the old type again
	Hide         bool     // the column is masked: an error must not show its values
}

func (s Statement) Shown() string {
	if s.Display != "" {
		return s.Display
	}
	return s.Text
}

// SchemaIsUser is the answer to creating or dropping a schema with Capabilities.NoSchemaDDL; the web says the same.
const SchemaIsUser = "an Oracle schema is a user: use CREATE USER / DROP USER in the SQL editor"

type AdminOp string

const (
	OpDropObject     AdminOp = "drop"            // opts: cascade
	OpTruncate       AdminOp = "truncate"        // opts: cascade, restart_identity
	OpClone          AdminOp = "clone"           // opts: new_name, with_data
	OpRenameObject   AdminOp = "rename"          // opts: new_name
	OpCreateDatabase AdminOp = "create_database" // ref.Name; opts: encoding, collation
	OpDropDatabase   AdminOp = "drop_database"
	OpRenameDatabase AdminOp = "rename_database" // opts: new_name
	OpCreateSchema   AdminOp = "create_schema"   // ref.Schema (or ref.Name); PostgreSQL. MySQL / ClickHouse: schema = database, use OpCreateDatabase
	OpDropSchema     AdminOp = "drop_schema"     // opts: cascade
)

type ScriptKind string

const (
	ScriptCreate    ScriptKind = "create"
	ScriptDrop      ScriptKind = "drop"
	ScriptTruncate  ScriptKind = "truncate"
	ScriptSelectTop ScriptKind = "select100"
)

// Session is one open connection. All methods are safe to call from different goroutines
// than the one that opened it; Exec/Rows must honor ctx cancellation (that is how Cancel works).
type Session interface {
	Caps() Capabilities
	ServerInfo() string // e.g. "PostgreSQL 16.2"
	Ping(ctx context.Context) error
	Close() error

	Databases(ctx context.Context) ([]string, error)
	CurrentDatabase() string
	UseDatabase(ctx context.Context, name string) error

	Schemas(ctx context.Context) ([]string, error) // without the server's own (SystemSchemas); nil when !Caps.Schemas
	CurrentSchema() string
	Objects(ctx context.Context, schema string) ([]Object, error)
	Columns(ctx context.Context, ref ObjRef) ([]Column, error)
	Indexes(ctx context.Context, ref ObjRef) ([]Index, error)
	Triggers(ctx context.Context, ref ObjRef) ([]Trigger, error)
	ForeignKeys(ctx context.Context, ref ObjRef) ([]ForeignKey, error)
	DDL(ctx context.Context, ref ObjRef) (string, error)
	Script(ctx context.Context, kind ScriptKind, ref ObjRef) (string, error) // "Copy Script As"

	Rows(ctx context.Context, q RowQuery) (*Result, error)
	Count(ctx context.Context, q RowQuery, estimate bool) (Count, error)
	// Exec runs ONE statement (the UI splits with Split). limit<=0 means no limit.
	Exec(ctx context.Context, stmt string, limit int) (*Result, error)

	Plan(changes []Change) ([]Statement, error)
	PlanAdmin(op AdminOp, ref ObjRef, opts map[string]string) ([]Statement, error)
	// PlanTable diffs old->new (old nil = create). Errors for engines without structure editing.
	PlanTable(old, new *TableDef) ([]Statement, error)
	// Apply runs the statements, in one transaction when Caps.Transactions.
	Apply(ctx context.Context, stmts []Statement) error
}

// ManyPlanner is a session that does not plan every operation on several objects one object at a time.
type ManyPlanner interface {
	PlanAdminMany(op AdminOp, refs []ObjRef, opts map[string]string) ([]Statement, error)
}

// PlanAdminMany is PlanAdmin for several objects (the marked ones): one batch for all of them.
func PlanAdminMany(sess Session, op AdminOp, refs []ObjRef, opts map[string]string) ([]Statement, error) {
	if m, ok := sess.(ManyPlanner); ok {
		return m.PlanAdminMany(op, refs, opts)
	}
	return PlanEach(sess, op, refs, opts)
}

// PlanEach puts the plans of the objects one after the other.
func PlanEach(sess Session, op AdminOp, refs []ObjRef, opts map[string]string) ([]Statement, error) {
	var stmts []Statement
	for _, ref := range refs {
		one, err := sess.PlanAdmin(op, ref, opts)
		if err != nil {
			return nil, err
		}
		stmts = append(stmts, one...)
	}
	return stmts, nil
}

// Optional interfaces (M2/M3), found by type assertion.
type ProcessInfo struct {
	ID      string
	User    string
	DB      string
	State   string
	Elapsed time.Duration
	Query   string
	Ends    bool   // it runs nothing that Kill could stop, but may hold a transaction open: EndProcess ends the session
	Idle    bool   // it runs no statement: nothing that a cancel has left running (set by PostgreSQL and MySQL, where the UIs look after one)
	Note    string // what a kill does to it, which the UIs add to their question; "" when there is nothing to say
}

type ProcessLister interface {
	Processes(ctx context.Context) ([]ProcessInfo, error)
	Kill(ctx context.Context, id string) error
}

// SessionEnder is implemented by a ProcessLister whose Processes can set Ends.
type SessionEnder interface {
	EndSession(ctx context.Context, id string) error
}

// EndsNote is the Note of a process with Ends that has a transaction open for certain.
const EndsNote = "runs nothing: Kill ends the session and rolls its transaction back"

// EndProcess kills a process as the list showed it. The two are kept apart, because the state may have changed since:
// nobody who was asked about a statement agreed to lose a transaction.
func EndProcess(ctx context.Context, pl ProcessLister, id string, ends bool) error {
	if !ends {
		return pl.Kill(ctx, id)
	}
	if e, ok := pl.(SessionEnder); ok {
		return e.EndSession(ctx, id)
	}
	return errors.New("this engine cannot end a session")
}

// User is a database role (PostgreSQL) or account (MySQL).
type User struct {
	Name   string
	Host   string         // MySQL only ("%", "localhost"); "" for PostgreSQL
	Attrs  []string       // PG: SUPERUSER, CREATEDB, CREATEROLE, LOGIN, REPLICATION...; MySQL: global privileges (SELECT, INSERT, ..., ALL)
	Grants []Grant        // table/database privileges
	Limits map[string]int // MySQL: MAX_QUERIES_PER_HOUR, MAX_UPDATES_PER_HOUR, MAX_CONNECTIONS_PER_HOUR, MAX_USER_CONNECTIONS; PG: CONNECTION_LIMIT
}

// Grant is a set of privileges on one object: "schema.table" (PG) or "db.*" / "db.table" (MySQL).
type Grant struct {
	Object  string
	Privs   []string
	Columns []string // column-level privilege (SELECT, INSERT, UPDATE, REFERENCES) on just these columns; empty = whole object
}

// UserChange is one administrative edit. Kind: create | drop | password | attrs | limits | grant | revoke.
// attrs on PostgreSQL is ALTER ROLE ... WITH <Attrs> (NOSUPERUSER etc. turn a flag off); on MySQL it
// grants User.Attrs globally (GRANT ... ON *.*).
type UserChange struct {
	Kind     string
	User     User
	Password string
	Grant    Grant
}

// UserAdmin is implemented by sessions that can list and edit users; PlanUser returns statements for
// Apply, so safe mode and Preview see them. Statement.Display hides the password.
type UserAdmin interface {
	Users(ctx context.Context) ([]User, error)
	PlanUser(c UserChange) ([]Statement, error)
}

// SQLBackup is implemented by engines that back up and restore with statements the server runs, to a
// location the server reaches (a URI or a server-side path), instead of a dump tool writing a local file:
// CockroachDB BACKUP / RESTORE. The UIs ask for the location, show the statements, gate them like a
// destructive statement and run them one by one as a cancellable job.
type SQLBackup interface {
	// BackupLocationHint says what a location looks like for this engine, shown under the field.
	BackupLocationHint() string
	PlanBackup(database, location string) ([]Statement, error)
	// PlanRestore restores database from location; into names a new database to restore into ("" = replace
	// database, which an engine must do without destroying the current copy before the restore has worked).
	PlanRestore(database, location, into string) ([]Statement, error)
}
