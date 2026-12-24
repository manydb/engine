// Package mssql is the SQL Server / Azure SQL driver (microsoft/go-mssqldb through database/sql).
package mssql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	gomssql "github.com/microsoft/go-mssqldb"
	"github.com/microsoft/go-mssqldb/msdsn"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

func init() { db.Register(drv{}) }

type drv struct{}

func (drv) Name() string { return config.MSSQL }

var dialect, _ = db.DialectFor("mssql")

var q = dialect.Quote

// n renders a Unicode string literal for the statements that take names as strings (sp_rename, OBJECT_ID).
func n(s string) string { return "N'" + strings.ReplaceAll(s, "'", "''") + "'" }

var dbStatement = regexp.MustCompile(`(?i)^\s*(CREATE|ALTER|DROP)\s+DATABASE\b`)

var engine = &sqlbase.Engine{
	Label: "SQL Server",
	Caps: db.Capabilities{
		Schemas: true, Indexes: true, Triggers: true, ForeignKeys: true, Views: true, Functions: true, Sequences: true,
		Transactions: true, ProcessList: true, RenameDB: true,
		Editor: "sql", Dialect: "mssql", DatabaseNoun: "database", Explain: "none",
		Types: strings.Fields("bigint int smallint tinyint bit decimal(18,2) money float real char(10) varchar(255) varchar(max) nchar(10) nvarchar(255) nvarchar(max) date time datetime datetime2 datetimeoffset uniqueidentifier binary(16) varbinary(max) xml"),
	},
	Dialect:      dialect,
	Databases:    databases,
	Use:          use,
	Schemas:      schemas,
	System:       systemSchemas,
	Objects:      objects,
	Columns:      columns,
	Indexes:      indexes,
	Triggers:     triggers,
	ForeignKeys:  foreignKeys,
	Checks:       checks,
	Rest:         rest,
	Settings:     settings,
	PlanSettings: planSettings,
	DDL:          ddl,
	Estimate:     estimate,
	Admin:        admin,
	Processes:    processes,
	Kill:         kill,
	Printed:      collectMessages,
	Autocommit:   dbStatement.MatchString,
	Cursor:       rowVersions,
	PageOrder:    pageOrder,
	Plan:         plan,
	Searchable: func(typ string) bool {
		t := strings.ToLower(typ)
		for _, p := range []string{"binary", "varbinary", "image", "timestamp", "rowversion", "geography", "geometry", "hierarchyid", "xml", "sql_variant"} {
			if strings.HasPrefix(t, p) {
				return false
			}
		}
		return true
	},
	DDLRules: sqlbase.DDLRules{
		KeySQL:    keySQL,
		AddColumn: "ADD",
		RenameColumn: func(_ string, ref db.ObjRef, old, new string) string {
			return "EXEC sp_rename " + n(dotted(ref)+"."+q(old)) + ", " + n(new) + ", N'COLUMN'"
		},
		RenameTable: func(_ string, ref db.ObjRef, newName string) string {
			return "EXEC sp_rename " + n(dotted(ref)) + ", " + n(newName)
		},
		DropIndex:     func(tbl string, _ db.ObjRef, index string) string { return "DROP INDEX " + q(index) + " ON " + tbl },
		ModifyColumns: modifyColumns,
		Clone: func(src, dst string, withData bool) []string {
			t := "SELECT * INTO " + dst + " FROM " + src
			if !withData {
				t += " WHERE 1 = 0"
			}
			return []string{t}
		},
		SelectTop: func(tbl string) string { return "SELECT TOP 100 * FROM " + tbl },
		ColumnSQL: func(c db.Column) string {
			if strings.HasPrefix(c.Extra, "AS ") { // a computed column has no type, default or NULL clause of its own
				return q(c.Name) + " " + c.Extra
			}
			props, rest := columnProps(c)
			if strings.HasPrefix(strings.ToUpper(rest), generatedAlways) { // it stands before DEFAULT and NOT NULL
				props, rest = props+" "+rest, ""
			}
			c.Type, c.Extra = c.Type+props, rest
			return sqlbase.ColumnDef(q, c)
		},
		TableParts: func(t *db.TableDef) []string {
			if from, to := period(t.Columns); from != "" && to != "" {
				return []string{"PERIOD FOR SYSTEM_TIME (" + q(from) + ", " + q(to) + ")"}
			}
			return nil
		},
		FixedExtra: func(extra string) string {
			if strings.HasPrefix(extra, "AS ") { // whether it is stored can change
				return strings.TrimSuffix(extra, persisted)
			}
			_, rest := columnProps(db.Column{Extra: extra})
			return rest
		},
	},
}

func dotted(ref db.ObjRef) string { return dialect.QualifiedName(ref) }

var (
	collateRe = regexp.MustCompile(`(?i)\bCOLLATE\s+\w+`)
	sparseRe  = regexp.MustCompile(`(?i)\bSPARSE\b`)
	maskedRe  = regexp.MustCompile(`(?i)\bMASKED\s+WITH\s*\(\s*FUNCTION\s*=\s*N?'(?:[^']|'')*'\s*\)`)
	textType  = regexp.MustCompile(`(?i)^\s*n?(var)?(char|text)\b`)
)

// columnProps takes the properties that stand right behind a column's type (COLLATE, SPARSE, MASKED) out of Extra, in the
// only order the server reads, and returns what else Extra holds (IDENTITY, a computed column's expression).
func columnProps(c db.Column) (props, rest string) {
	rest = c.Extra
	if strings.HasPrefix(rest, "AS ") {
		return "", rest
	}
	for _, re := range []*regexp.Regexp{maskedRe, sparseRe, collateRe} { // the mask first: its text may hold the other words
		p := re.FindString(rest)
		rest = strings.Replace(rest, p, "", 1)
		if p == "" || re.MatchString(c.Type) || re == collateRe && !textType.MatchString(c.Type) { // a column that stops being text has no collation to keep
			continue
		}
		props = " " + p + props
	}
	return props, strings.Join(strings.Fields(rest), " ")
}

const persisted = " PERSISTED" // behind the expression of a computed column whose values are stored

// alterColumn sets type and NULL together, "" when neither changes. ALTER COLUMN drops every property of the column that it
// does not repeat (columnProps).
func alterColumn(tbl string, old, new db.Column) string {
	if strings.HasPrefix(old.Extra, "AS ") {
		was, is := strings.HasSuffix(old.Extra, persisted), strings.HasSuffix(new.Extra, persisted)
		if was == is {
			return ""
		}
		return "ALTER TABLE " + tbl + " ALTER COLUMN " + q(new.Name) + map[bool]string{true: " ADD", false: " DROP"}[is] + persisted
	}
	was, _ := columnProps(old)
	props, _ := columnProps(new)
	if strings.EqualFold(strings.TrimSpace(old.Type), strings.TrimSpace(new.Type)) && old.Nullable == new.Nullable && was == props {
		return ""
	}
	null := " NOT NULL"
	if new.Nullable {
		null = " NULL"
	}
	return "ALTER TABLE " + tbl + " ALTER COLUMN " + q(new.Name) + " " + new.Type + props + null
}

type dialer struct{ f db.DialFunc }

func (d dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d.f(ctx, network, addr)
}

// dsn builds the connection URL. ssl_mode maps to encrypt: "" / prefer encrypt the login only (the driver's
// default), disable nothing, require everything without checking the certificate, verify-* everything and checked.
func dsn(c config.Connection, database string) (string, error) {
	qv := url.Values{}
	if database != "" {
		qv.Set("database", database)
	}
	qv.Set("app name", "manydb")
	qv.Set("dial timeout", "10")
	switch c.SSLMode {
	case "", "prefer":
		qv.Set("encrypt", "false")
		qv.Set("TrustServerCertificate", "true")
	case "disable":
		qv.Set("encrypt", "disable")
	case "require":
		qv.Set("encrypt", "true")
		qv.Set("TrustServerCertificate", "true")
	case "verify-ca", "verify-full", "verify-identity":
		qv.Set("encrypt", "true")
		qv.Set("TrustServerCertificate", "false")
		if c.SSLCA != "" {
			qv.Set("certificate", c.SSLCA)
		}
	default:
		return "", fmt.Errorf("unsupported ssl_mode %q for SQL Server", c.SSLMode)
	}
	if c.ReadOnly {
		qv.Set("ApplicationIntent", "ReadOnly") // an availability group routes this to a read-only replica
	}
	for k, v := range c.Options { // e.g. instance, encrypt, connection timeout
		qv.Set(k, v)
	}
	u := url.URL{Scheme: "sqlserver", Host: net.JoinHostPort(c.Host, strconv.Itoa(c.EffectivePort())), RawQuery: qv.Encode()}
	if inst := c.Options["instance"]; inst != "" {
		u.Path, u.Host = "/"+inst, c.Host
		qv.Del("instance")
		u.RawQuery = qv.Encode()
	}
	if c.User != "" {
		u.User = url.UserPassword(c.User, c.Password)
	}
	return u.String(), nil
}

// rowVersions: with READ_COMMITTED_SNAPSHOT a read keeps row versions instead of locks. Without it an open read holds
// locks on the pages it stopped at, and other people's writes would wait for our cursor.
func rowVersions(ctx context.Context, pool *sql.DB) bool {
	var ok bool
	err := pool.QueryRowContext(ctx, `SELECT CAST(CASE WHEN d.is_read_committed_snapshot_on = 1 AND s.transaction_isolation_level = 2 THEN 1 ELSE 0 END AS bit)
		FROM sys.databases d, sys.dm_exec_sessions s WHERE d.database_id = DB_ID() AND s.session_id = @@SPID`).Scan(&ok)
	return err == nil && ok
}

func openPool(ctx context.Context, c config.Connection, dial db.DialFunc, database string) (*sql.DB, error) {
	if strings.TrimSpace(c.Host) == "" {
		return nil, fmt.Errorf("connection %q: host is empty", c.Name)
	}
	text, err := dsn(c, database)
	if err != nil {
		return nil, err
	}
	cfg, err := msdsn.Parse(text)
	if err != nil {
		return nil, fmt.Errorf("sql server config: %w", err)
	}
	cfg.LogFlags = msdsn.LogMessages | msdsn.LogRows // for collectMessages
	conn := gomssql.NewConnectorConfig(cfg)
	if dial != nil {
		conn.Dialer = dialer{dial}
	}
	pool := sql.OpenDB(sqlbase.BootConnector{Connector: conn, Stmts: c.Bootstrap})
	pool.SetMaxOpenConns(8 + db.MaxCursors)
	pool.SetMaxIdleConns(8)
	pool.SetConnMaxIdleTime(5 * time.Minute)
	if err := pool.PingContext(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to %s: %w", net.JoinHostPort(c.Host, strconv.Itoa(c.EffectivePort())), err)
	}
	return pool, nil
}

var opts = sqlbase.SQLOptions{Normalize: normalize, CountsRows: countsRows, Dialect: "mssql", Answered: answered, OpenTx: openTx, LateCancel: true, Send: db.EndMerge, Refuse: refuse, Affects: db.CountsRows, NoCount: true,
	Counted:   counted,
	Savepoint: &sqlbase.Savepoint{Open: "SELECT CAST(CASE WHEN @@TRANCOUNT > 0 THEN 1 ELSE 0 END AS bit)", Set: "SAVE TRANSACTION manydb_batch", Rollback: "ROLLBACK TRANSACTION manydb_batch"}}

// answered: the server refused the COMMIT, and not by dropping the connection.
func answered(err error) bool {
	var refused gomssql.Error
	var dropped gomssql.ServerError
	return errors.As(err, &refused) && !errors.As(err, &dropped)
}

// openTx reads the transaction the driver sends its next request in. The server announces every beginning and end of
// one with its answers, whatever batch, trigger or error it came from, and the driver keeps the last word, but in a
// private field. TestTransactionField fails when an update of the driver moves it.
func openTx(driverConn any) bool {
	id, ok := transactionID(driverConn)
	return ok && id != 0
}

func transactionID(driverConn any) (id uint64, ok bool) {
	c := reflect.ValueOf(driverConn)
	if c.Kind() != reflect.Pointer || c.Elem().Kind() != reflect.Struct {
		return 0, false
	}
	sess := c.Elem().FieldByName("sess")
	if sess.Kind() != reflect.Pointer || sess.IsNil() {
		return 0, false
	}
	f := sess.Elem().FieldByName("tranid")
	if f.Kind() != reflect.Uint64 {
		return 0, false
	}
	return f.Uint(), true
}

// countsRows: SET NOCOUNT ON hides the count, and an INSTEAD OF trigger may do something else with the row.
func countsRows(ctx context.Context, q sqlbase.Queryer, ref db.ObjRef) (bool, error) {
	rows, err := q.QueryContext(ctx, `SELECT CASE WHEN @@OPTIONS & 512 <> 0 OR EXISTS (SELECT 1 FROM sys.triggers
		WHERE parent_id = OBJECT_ID(@p1) AND is_instead_of_trigger = 1 AND is_disabled = 0) THEN 0 ELSE 1 END`, dotted(ref))
	if err != nil {
		return false, err
	}
	defer rows.Close()
	var ok int64
	for rows.Next() {
		if err := rows.Scan(&ok); err != nil {
			return false, err
		}
	}
	return ok == 1, rows.Err()
}

// plan writes the times of datetime and time columns as text, which the server converts to the column's type. The
// driver would send a datetimeoffset: a datetime of .123 seconds holds .1233333 then and equals no key. The key of a real
// column is sent as the server holds it, not as it is shown.
func plan(s *sqlbase.Session, changes []db.Change) ([]db.Statement, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	isTime := func(kv db.KeyVal) bool { _, ok := kv.Val.(time.Time); return ok }
	isFloat := func(kv db.KeyVal) bool { _, ok := kv.Val.(float64); return ok }
	out := slices.Clone(changes)
	for i := range out {
		c := &out[i]
		if !slices.ContainsFunc(c.Key, isTime) && !slices.ContainsFunc(c.Key, isFloat) && !slices.ContainsFunc(c.Set, isTime) {
			continue
		}
		cols, err := s.CachedColumns(ctx, c.ObjRef)
		if err != nil {
			return nil, err
		}
		types := db.ColumnTypes(cols)
		c.Key = sqlbase.RealKeys(c.Key, func(col string) bool { return strings.EqualFold(types[col], "real") })
		c.Set = slices.Clone(c.Set)
		for _, kvs := range [][]db.KeyVal{c.Key, c.Set} {
			for j, kv := range kvs {
				t, ok := kv.Val.(time.Time)
				if !ok {
					continue
				}
				switch typ, _, _ := strings.Cut(strings.ToLower(types[kv.Col]), "("); typ {
				case "datetime":
					kvs[j].Val = t.Format("2006-01-02T15:04:05.000")
				case "time":
					kvs[j].Val = t.Format("15:04:05.9999999")
				}
			}
		}
	}
	return db.PlanSQL(dialect, out)
}

func (drv) Open(ctx context.Context, c config.Connection, dial db.DialFunc) (db.Session, error) {
	pool, err := openPool(ctx, c, dial, c.Database)
	if err != nil {
		return nil, err
	}
	var version, edition, cur, schema sql.NullString
	if err := pool.QueryRowContext(ctx, "SELECT CAST(SERVERPROPERTY('ProductVersion') AS nvarchar(64)), CAST(SERVERPROPERTY('Edition') AS nvarchar(128)), DB_NAME(), SCHEMA_NAME()").
		Scan(&version, &edition, &cur, &schema); err != nil {
		pool.Close()
		return nil, fmt.Errorf("read server version: %w", err)
	}
	info := "SQL Server " + version.String
	if strings.Contains(edition.String, "Azure") {
		info = "Azure SQL " + version.String
	}
	if schema.String == "" {
		schema.String = "dbo"
	}
	s := sqlbase.Open(engine, c, sqlbase.NewSQL(pool, opts), info, cur.String, schema.String)
	sqlbase.Base(s).Dial = dial
	return s, nil
}

// normalize: decimals and money arrive as text bytes, a uniqueidentifier as 16 bytes in SQL Server's mixed
// byte order.
func normalize(v any, typ string) any {
	if b, ok := v.([]byte); ok {
		switch typ {
		case "DECIMAL", "NUMERIC", "MONEY", "SMALLMONEY":
			return string(b)
		case "UNIQUEIDENTIFIER":
			if len(b) == 16 {
				return fmt.Sprintf("%02X%02X%02X%02X-%02X%02X-%02X%02X-%02X%02X-%X", b[3], b[2], b[1], b[0], b[5], b[4], b[7], b[6], b[8], b[9], b[10:])
			}
		}
		return b
	}
	if t, ok := v.(time.Time); ok && typ == "DATE" {
		return db.Day(t)
	}
	if t, ok := v.(time.Time); ok && typ == "DATETIMEOFFSET" { // text, as PostgreSQL's timestamptz: a time.Time is shown without its offset
		return t.Format("2006-01-02 15:04:05.9999999 -07:00")
	}
	if t, ok := v.(time.Time); ok && typ == "TIME" { // the driver adds the year 1
		return t.Format("15:04:05.9999999")
	}
	if f, ok := v.(float64); ok && typ == "REAL" { // the driver widens it
		return sqlbase.Short(float32(f))
	}
	return sqlbase.Widen(v)
}
