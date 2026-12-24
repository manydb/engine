// Package oracle is the Oracle Database driver (sijms/go-ora, pure Go, through database/sql). It needs 12c or
// later: row limiting uses OFFSET / FETCH and the catalog queries read the identity and maintained-user columns.
package oracle

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strconv"
	"strings"
	"time"

	goora "github.com/sijms/go-ora/v2"
	"github.com/sijms/go-ora/v2/network"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

func init() { db.Register(drv{}) }

type drv struct{}

func (drv) Name() string { return config.Oracle }

var dialect, _ = db.DialectFor("oracle")

var q = dialect.Quote

var engine = &sqlbase.Engine{
	Label: "Oracle",
	Caps: db.Capabilities{
		Schemas: true, Indexes: true, Triggers: true, ForeignKeys: true, Views: true, MatViews: true, Functions: true, Sequences: true,
		Transactions: true, Editor: "sql", Dialect: "oracle", DatabaseNoun: "database", Explain: "none", Cascade: true,
		NoSchemaDDL: true, NoDatabases: true, NoDropKinds: []db.Kind{db.KindPackage, db.KindTrigger, db.KindType}, // a schema is a user
		Types: []string{"NUMBER", "NUMBER(10)", "NUMBER(10,2)", "FLOAT", "BINARY_DOUBLE", "VARCHAR2(255)", "NVARCHAR2(255)", "CHAR(1)", "CLOB", "NCLOB", "BLOB", "RAW(16)", "DATE", "TIMESTAMP", "TIMESTAMP(6) WITH TIME ZONE", "INTERVAL DAY TO SECOND", "JSON", "BOOLEAN"},
	},
	Dialect:     dialect,
	Schemas:     schemas,
	Objects:     objects,
	Columns:     columns,
	Indexes:     indexes,
	Triggers:    triggers,
	ForeignKeys: foreignKeys,
	DDL:         ddl,
	Estimate:    estimate,
	Admin:       admin,
	Plan:        plan,
	ReadAs:      readAs,
	ReadAsKeeps: true,
	PageOrder:   pageOrder,
	Warnings:    compileErrors,
	Printed:     collectOutput,
	Autocommit:  sqlbase.IsDDL, // DDL commits whatever came before it
	Searchable: func(typ string) bool {
		t := strings.ToUpper(typ)
		for _, p := range []string{"BLOB", "RAW", "LONG", "BFILE", "XMLTYPE", "SDO_", "VECTOR", "ANYDATA"} {
			if strings.HasPrefix(t, p) {
				return false
			}
		}
		return true
	},
	DDLRules: sqlbase.DDLRules{
		AddColumn:    "ADD",
		NoIndexWhere: true,
		NoFKUpdate:   true,
		DropPK:       func(*db.TableDef) (string, error) { return "DROP PRIMARY KEY", nil },
		ColumnSQL:    columnSQL,
		ModifyColumn: modifyColumn,
	},
}

// columnSQL: an identity clause takes the place of the default and comes before NOT NULL; INVISIBLE follows the type.
func columnSQL(c db.Column) string {
	t, extra := q(c.Name)+" "+c.Type, strings.TrimSpace(c.Extra)
	if n := len(extra) - len("INVISIBLE"); n >= 0 && strings.EqualFold(extra[n:], "INVISIBLE") {
		t, extra = t+" INVISIBLE", strings.TrimSpace(extra[:n])
	}
	switch {
	case strings.HasPrefix(strings.ToUpper(extra), "GENERATED"):
		t += " " + extra
	case c.HasDef || c.Default != "":
		t += " DEFAULT " + c.Default
	}
	if !c.Nullable {
		t += " NOT NULL"
	}
	return t
}

var onNullRe = regexp.MustCompile(`(?i)^ON\s+NULL\b`)

// modifyColumn: one MODIFY carries what changed. NULL / NOT NULL is named only when it changes (Oracle refuses
// to set what already holds), and a default is removed by setting it to NULL.
func modifyColumn(tbl string, old, new db.Column) ([]string, error) {
	t := q(new.Name)
	if !strings.EqualFold(strings.TrimSpace(old.Type), strings.TrimSpace(new.Type)) {
		t += " " + new.Type
	}
	if od, nd := strings.TrimSpace(old.Default), strings.TrimSpace(new.Default); od != nd {
		if nd == "" {
			nd = "NULL"
		}
		t += " DEFAULT " + nd
		if onNullRe.MatchString(od) && !onNullRe.MatchString(nd) { // the column's NOT NULL goes with its ON NULL
			out := []string{"ALTER TABLE " + tbl + " MODIFY (" + t + ")"}
			if !new.Nullable {
				out = append(out, "ALTER TABLE "+tbl+" MODIFY ("+q(new.Name)+" NOT NULL)")
			}
			return out, nil
		}
	}
	if old.Nullable != new.Nullable {
		if new.Nullable {
			t += " NULL"
		} else {
			t += " NOT NULL"
		}
	}
	if t == q(new.Name) {
		return nil, nil
	}
	return []string{"ALTER TABLE " + tbl + " MODIFY (" + t + ")"}, nil
}

// nls makes dates and timestamps read and written as ISO text, whatever the server's territory.
var nls = []string{
	"ALTER SESSION SET NLS_DATE_FORMAT = 'YYYY-MM-DD HH24:MI:SS'",
	"ALTER SESSION SET NLS_TIMESTAMP_FORMAT = 'YYYY-MM-DD HH24:MI:SS.FF6'",
	"ALTER SESSION SET NLS_TIMESTAMP_TZ_FORMAT = 'YYYY-MM-DD HH24:MI:SS.FF6 TZH:TZM'",
	"ALTER SESSION SET NLS_NUMERIC_CHARACTERS = '.,'",
}

// URL builds the go-ora connection string. Database is the service name; options.sid names a SID instead.
func URL(c config.Connection) (string, error) {
	if strings.TrimSpace(c.Host) == "" {
		return "", fmt.Errorf("connection %q: host is empty", c.Name)
	}
	o := map[string]string{}
	switch c.SSLMode {
	case "", "disable", "prefer":
	case "require":
		o["SSL"], o["SSL VERIFY"] = "true", "false"
	case "verify-ca", "verify-full", "verify-identity":
		o["SSL"], o["SSL VERIFY"] = "true", "true"
	default:
		return "", fmt.Errorf("unsupported ssl_mode %q for Oracle", c.SSLMode)
	}
	service := c.Database
	for k, v := range c.Options {
		if strings.EqualFold(k, "sid") {
			o["SID"], service = v, ""
			continue
		}
		o[k] = v
	}
	if service == "" && o["SID"] == "" {
		return "", fmt.Errorf("connection %q: database must be the Oracle service name (or set options.sid)", c.Name)
	}
	return goora.BuildUrl(c.Host, c.EffectivePort(), service, c.User, c.Password, o), nil
}

func (drv) Open(ctx context.Context, c config.Connection, dial db.DialFunc) (db.Session, error) {
	text, err := URL(c)
	if err != nil {
		return nil, err
	}
	conn := connector{Connector: goora.NewConnector(text), text: text, dial: dial}
	pool := sql.OpenDB(sqlbase.BootConnector{Connector: conn, Stmts: append(append([]string{}, nls...), c.Bootstrap...)})
	pool.SetMaxOpenConns(8)
	pool.SetMaxIdleConns(8)
	pool.SetConnMaxIdleTime(5 * time.Minute)
	octx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var version, name, schema, zone sql.NullString
	err = pool.QueryRowContext(octx, `SELECT (SELECT banner FROM v$version WHERE ROWNUM = 1), SYS_CONTEXT('USERENV', 'CON_NAME'), SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA'), SESSIONTIMEZONE FROM dual`).
		Scan(&version, &name, &schema, &zone)
	if err != nil {
		pool.Close()
		return nil, fmt.Errorf("connect to %s: %w", net.JoinHostPort(c.Host, strconv.Itoa(c.EffectivePort())), err)
	}
	info := strings.TrimSpace(version.String)
	if info == "" {
		info = "Oracle"
	}
	if name.String == "" {
		name.String = c.Database
	}
	s := sqlbase.Open(engine, c, sqlbase.NewSQL(pool, sqlbase.SQLOptions{Normalize: normalizer(sessionZone(zone.String)), ReturnsRows: returnsRows, TypeName: shownType, HoldTx: true, Locks: forUpdateRe.MatchString, Dialect: "oracle", Answered: answered, OwnTx: true,
		CountsRows: func(context.Context, sqlbase.Queryer, db.ObjRef) (bool, error) { return true, nil }}), info, name.String, schema.String)
	sqlbase.Base(s).Dial = dial
	return s, nil
}

// answered: the server refused the COMMIT, and not because it or the connection went away. ORA-02054 is a distributed
// transaction in doubt.
func answered(err error) bool {
	var oe *network.OracleError
	return errors.As(err, &oe) && !oe.Bad() && oe.ErrCode != 2054
}

// returnsRows: only queries answer rows; CALL and EXECUTE do not, and RETURNING goes INTO a variable.
func returnsRows(stmt string) bool {
	switch sqlbase.FirstWord(stmt) {
	case "SELECT", "WITH":
		return true
	}
	return false
}

var forUpdateRe = regexp.MustCompile(`(?i)\bfor\s+update\b`)

const nameRe = `("[^"]+"|[\w$#]+)`

var routineRe = regexp.MustCompile(`(?is)\b(PROCEDURE|FUNCTION|PACKAGE\s+BODY|PACKAGE|TRIGGER|TYPE\s+BODY|TYPE)\s+(?:IF\s+NOT\s+EXISTS\s+)?(?:` + nameRe + `\s*\.\s*)?` + nameRe)

// compileErrors: CREATE PROCEDURE and its kin succeed when the body does not compile, and the object is then invalid.
func compileErrors(ctx context.Context, s *sqlbase.Session, stmt string) string {
	if w := sqlbase.FirstWord(stmt); w != "CREATE" && w != "ALTER" {
		return ""
	}
	m := routineRe.FindStringSubmatch(stmt)
	if m == nil {
		return ""
	}
	name := func(n string) string {
		if strings.HasPrefix(n, `"`) {
			return strings.Trim(n, `"`)
		}
		return strings.ToUpper(n)
	}
	owner := name(m[2])
	if owner == "" {
		owner = s.CurrentSchema()
	}
	kind := strings.ToUpper(strings.Join(strings.Fields(m[1]), " "))
	res, err := s.Q(ctx, `SELECT line, position, text FROM all_errors WHERE owner = :1 AND name = :2 AND type = :3 AND attribute = 'ERROR' ORDER BY sequence`, owner, name(m[3]), kind)
	if err != nil || len(res.Rows) == 0 {
		return ""
	}
	out := []string{strings.ToLower(kind) + " " + name(m[3]) + " was stored with compilation errors and cannot be used:"}
	for _, r := range res.Rows {
		out = append(out, fmt.Sprintf("line %d, column %d: %s", sqlbase.Int(r[0]), sqlbase.Int(r[1]), strings.TrimSpace(sqlbase.Str(r[2]))))
	}
	return strings.Join(out, "\n")
}

// normalize: NUMBER arrives as text when it does not fit a float exactly; whole numbers become int64 so the
// grid sorts and aligns them as numbers.
func normalize(v any, typ string) any {
	switch x := v.(type) {
	case goora.BFile: // as it is written in SQL
		if !x.Valid {
			return nil
		}
		return "BFILENAME(" + dialect.Literal(x.GetDirName()) + ", " + dialect.Literal(x.GetFileName()) + ")"
	case float32: // BINARY_FLOAT: its shortest form, so 0.1 stays 0.1
		f, _ := strconv.ParseFloat(strconv.FormatFloat(float64(x), 'g', -1, 32), 64)
		return f
	case []byte:
		if typ == "OCIBlobLocator" && json.Valid(x) { // a JSON column
			return string(x)
		}
	case string:
		if typ == "NUMBER" || typ == "FLOAT" {
			if n, err := strconv.ParseInt(x, 10, 64); err == nil {
				return n
			}
		}
		return x
	case float64:
		if typ == "NUMBER" && x == float64(int64(x)) && x < 9e15 && x > -9e15 {
			return int64(x)
		}
	case time.Time: // text with the offset, which a time.Time is shown without; the session's NLS format reads it back
		if strings.HasPrefix(strings.ToUpper(typ), "TIMESTAMPTZ") {
			if x.Nanosecond()%1000 != 0 {
				return x.Format("2006-01-02 15:04:05.000000000 -07:00")
			}
			return x.Format("2006-01-02 15:04:05.000000 -07:00")
		}
	}
	return sqlbase.Widen(v)
}

// normalizer is normalize plus the session's zone: a TIMESTAMP WITH LOCAL TIME ZONE is shown in it, as a typed value is
// read in it; the driver gives it in UTC, so what was typed came back shifted.
func normalizer(zone *time.Location) func(v any, typ string) any {
	return func(v any, typ string) any {
		if t, ok := v.(time.Time); ok && strings.HasPrefix(typ, "TimeStampLTZ") {
			return t.In(zone)
		}
		return normalize(v, typ)
	}
}

// sessionZone reads SESSIONTIMEZONE: an offset (+05:30) or a region name.
func sessionZone(s string) *time.Location {
	if t, err := time.Parse("-07:00", strings.TrimSpace(s)); err == nil {
		_, off := t.Zone()
		return time.FixedZone(s, off)
	}
	if loc, err := time.LoadLocation(strings.TrimSpace(s)); err == nil {
		return loc
	}
	return time.UTC
}

var shownTypes = map[string]string{"NCHAR": "VARCHAR2", "LongVarChar": "CLOB", "LongRaw": "BLOB", "OCIBlobLocator": "JSON", "OCIClobLocator": "CLOB", "IBFloat": "BINARY_FLOAT", "IBDouble": "BINARY_DOUBLE",
	"TimeStampDTY": "TIMESTAMP", "TimeStampTZ_DTY": "TIMESTAMP WITH TIME ZONE", "TimeStampLTZ_DTY": "TIMESTAMP WITH LOCAL TIME ZONE",
	"IntervalYM_DTY": "INTERVAL YEAR TO MONTH", "IntervalDS_DTY": "INTERVAL DAY TO SECOND", "XMLType": "XMLTYPE", "OCIFileLocator": "BFILE"}

// shownType: go-ora names a column after its wire type.
func shownType(typ string) string {
	if t, ok := shownTypes[typ]; ok {
		return t
	}
	return typ
}

var fineInterval = regexp.MustCompile(`^INTERVAL DAY.* TO SECOND\([789]\)$`)

// readAs: go-ora loses its place in the answer behind a NULL XMLTYPE (an error, or a wait that never ends), and gives
// a BOOLEAN as a number and an ANYDATA as NULL.
func readAs(c db.Column) string {
	if c.Shown != "" {
		return c.Shown
	}
	switch c.Type {
	case "VECTOR": // go-ora reads 32 KB of the plain FROM_VECTOR
		return "JSON_SERIALIZE(FROM_VECTOR(" + q(c.Name) + " RETURNING CLOB) RETURNING CLOB)"
	case "XMLTYPE":
		return "XMLSERIALIZE(CONTENT " + q(c.Name) + " AS CLOB)"
	case "ANYDATA":
		return "CASE WHEN " + q(c.Name) + " IS NOT NULL THEN 'ANYDATA ' || SYS.ANYDATA.GETTYPENAME(" + q(c.Name) + ") END"
	case "JSON": // go-ora stops after 32 KB
		return "JSON_SERIALIZE(" + q(c.Name) + " RETURNING CLOB)"
	case "BOOLEAN":
		return "CASE WHEN " + q(c.Name) + " THEN 'true' WHEN NOT " + q(c.Name) + " THEN 'false' END"
	}
	if fineInterval.MatchString(c.Type) { // go-ora drops the digits after the sixth
		return "TO_CHAR(" + q(c.Name) + ")"
	}
	if strings.HasPrefix(c.Type, "TIMESTAMP") && strings.HasSuffix(c.Type, "WITH TIME ZONE") {
		// with a region for a zone, go-ora works the offset out from the wall clock, which is wrong in the hour that
		// comes twice in autumn: ask for the same instant with its offset
		return q(c.Name) + " AT TIME ZONE TO_CHAR(" + q(c.Name) + ", 'TZH:TZM')"
	}
	return ""
}

const stampLayout = "2006-01-02 15:04:05.999999999"

// stamp is a TIMESTAMP literal: text would be read by NLS_TIMESTAMP_FORMAT, which has six digits.
func stamp(t time.Time) db.Expr { return db.Expr("TIMESTAMP '" + t.Format(stampLayout) + "'") }

// plan spells the values Oracle does not find or read as they are bound: a time is sent with a zone, which never
// equals a DATE or TIMESTAMP key, and \x00ff, the way binary cells are shown, is no hex to Oracle.
func plan(s *sqlbase.Session, changes []db.Change) ([]db.Statement, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out := make([]db.Change, len(changes))
	for i, c := range changes {
		cols, err := s.CachedColumns(ctx, c.ObjRef)
		if err != nil {
			return nil, err
		}
		types := map[string]string{}
		for _, col := range cols {
			types[col.Name] = col.Type
			if col.Shown == "" && col.Type != "ANYDATA" {
				continue
			}
			for _, k := range c.Set {
				if _, own := k.Val.(db.Expr); k.Col == col.Name && !own && !db.IsNull(k.Val) && k.Val != db.Default {
					return nil, fmt.Errorf("column %s is of type %s, whose values cannot be written here: leave it out or set it to NULL, and write it with a statement in the SQL editor", col.Name, col.Type)
				}
			}
			for _, k := range c.Key {
				if k.Col == col.Name && !db.IsNull(k.Val) {
					return nil, fmt.Errorf("the table has no primary key, and column %s of type %s cannot be compared to find the row: change it with a statement in the SQL editor", col.Name, col.Type)
				}
			}
		}
		conv := func(in []db.KeyVal) []db.KeyVal {
			kv := make([]db.KeyVal, len(in))
			for j, x := range in {
				kv[j] = db.KeyVal{Col: x.Col, Val: long(types[x.Col], bound(types[x.Col], x.Val))}
			}
			return kv
		}
		c.Key, c.Set = conv(c.Key), conv(c.Set)
		for j, k := range c.Key {
			c.Key[j].Val = keyed(types[k.Col], q(k.Col), k.Val)
		}
		for j, k := range c.Set {
			if _, ok := k.Val.(db.BoundAs); ok && types[k.Col] == "XMLTYPE" { // it takes text, but no CLOB
				c.Set[j].Val = db.Match{Pre: "XMLTYPE(", Val: k.Val, Post: ")"}
			} else if ok && types[k.Col] == "VECTOR" {
				c.Set[j].Val = db.Match{Pre: "TO_VECTOR(", Val: k.Val, Post: ")"}
			}
		}
		out[i] = c
	}
	return db.PlanSQL(dialect, out)
}

// long sends a value that does not fit into a bound text as a LOB. go-ora makes a LONG of it, which stands in no WHERE and
// only once in an INSERT.
func long(typ string, v any) any {
	switch typ {
	case "CLOB", "NCLOB", "BLOB", "JSON", "XMLTYPE", "VECTOR":
	default:
		return v
	}
	switch x := v.(type) {
	case string:
		if len(x) > 32767 {
			return db.BoundAs{Val: v, Arg: goora.Clob{String: x, Valid: true}}
		}
	case []byte:
		if len(x) > 32767 {
			return db.BoundAs{Val: v, Arg: goora.Blob{Data: x, Valid: true}}
		}
	}
	return v
}

// keyed is a value of a row without a key, all of whose values say which row it is: = compares no CLOB and its like.
func keyed(typ, col string, v any) any {
	if strings.HasSuffix(typ, "LOB") && db.IsNull(v) { // an empty one is read as NULL
		return db.Match{Pre: "(" + col + " IS NULL OR DBMS_LOB.GETLENGTH(" + col + ") = 0)"}
	}
	switch v.(type) {
	case string, []byte, db.BoundAs:
		if cond, ok := db.OracleCompare(typ, col, "=", "\x00"); ok {
			pre, post, _ := strings.Cut(cond, "\x00")
			return db.Match{Pre: pre, Val: v, Post: post}
		}
	}
	return v
}

// negZoneRe: without a fraction Oracle takes the minus of the offset for a separator and stores 01:02:03 -03:00 as +03:00.
var negZoneRe = regexp.MustCompile(`^(.*\d:\d\d:\d\d)( -\d.*)$`)

func bound(typ string, v any) any {
	switch x := v.(type) {
	case time.Time:
		if typ == "DATE" {
			return x.Format(time.DateTime)
		}
		if strings.HasPrefix(typ, "TIMESTAMP") && !strings.HasSuffix(typ, "WITH TIME ZONE") {
			return stamp(x)
		}
	case string:
		if strings.HasSuffix(typ, "WITH TIME ZONE") {
			if t, err := time.Parse(stampLayout+" -07:00", x); err == nil && t.Nanosecond()%1000 != 0 {
				return db.Expr("TIMESTAMP '" + t.Format(stampLayout+" -07:00") + "'")
			}
			return negZoneRe.ReplaceAllString(x, "$1.0$2")
		}
		if _, frac, ok := strings.Cut(x, "."); ok && len(frac) > 6 && strings.HasPrefix(typ, "TIMESTAMP") {
			if t, err := time.Parse(stampLayout, x); err == nil {
				return stamp(t)
			}
		}
		if h, ok := strings.CutPrefix(x, `\x`); ok && (strings.HasPrefix(typ, "RAW") || typ == "BLOB" || typ == "LONG RAW") {
			if b, err := hex.DecodeString(h); err == nil {
				return b
			}
		}
	}
	return v
}

func admin(s *sqlbase.Session, op db.AdminOp, ref db.ObjRef, opts map[string]string) ([]db.Statement, bool, error) {
	name := dialect.QualifiedName(ref)
	switch op {
	case db.OpCreateSchema, db.OpDropSchema:
		return nil, true, errors.New(db.SchemaIsUser)
	case db.OpDropObject:
		if ref.Kind == db.KindTable && opts["cascade"] == "true" {
			return sqlbase.Stmts("DROP TABLE " + name + " CASCADE CONSTRAINTS"), true, nil
		}
	case db.OpTruncate:
		if opts["cascade"] == "true" {
			return sqlbase.Stmts("TRUNCATE TABLE " + name + " CASCADE"), true, nil // 12c: needs ON DELETE CASCADE foreign keys
		}
	case db.OpRenameObject:
		if opts["new_name"] == "" {
			return nil, true, errors.New("rename needs a new name")
		}
		if ref.Kind == db.KindView || ref.Kind == db.KindSequence {
			if ref.Schema != "" && !strings.EqualFold(ref.Schema, s.CurrentSchema()) {
				return nil, true, fmt.Errorf("Oracle renames a %s only in your own schema", ref.Kind)
			}
			return sqlbase.Stmts("RENAME " + q(ref.Name) + " TO " + q(opts["new_name"])), true, nil
		}
	}
	return nil, false, nil
}
