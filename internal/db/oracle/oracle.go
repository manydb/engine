// Package oracle is the Oracle Database driver (sijms/go-ora, pure Go, through database/sql). It needs 12c or
// later: row limiting uses OFFSET / FETCH and the catalog queries read the identity and maintained-user columns.
package oracle

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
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
		Types: strings.Fields("NUMBER NUMBER(10) NUMBER(10,2) FLOAT BINARY_DOUBLE VARCHAR2(255) NVARCHAR2(255) CHAR(1) CLOB NCLOB BLOB RAW(16) DATE TIMESTAMP TIMESTAMP(6)_WITH_TIME_ZONE INTERVAL_DAY_TO_SECOND JSON BOOLEAN"),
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
	Autocommit:  sqlbase.IsDDL, // DDL commits whatever came before it
	Searchable: func(typ string) bool {
		t := strings.ToUpper(typ)
		for _, p := range []string{"BLOB", "RAW", "LONG", "BFILE", "XMLTYPE", "SDO_"} {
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

func init() {
	for i, t := range engine.Caps.Types {
		engine.Caps.Types[i] = strings.ReplaceAll(t, "_", " ")
	}
}

// columnSQL: an identity clause takes the place of the default and comes before NOT NULL.
func columnSQL(c db.Column) string {
	t := q(c.Name) + " " + c.Type
	switch {
	case strings.HasPrefix(strings.ToUpper(c.Extra), "GENERATED"):
		t += " " + c.Extra
	case c.HasDef || c.Default != "":
		t += " DEFAULT " + c.Default
	}
	if !c.Nullable {
		t += " NOT NULL"
	}
	return t
}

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

type dialer struct{ f db.DialFunc }

func (d dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d.f(ctx, network, addr)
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
	conn := goora.NewConnector(text)
	if oc, ok := conn.(*goora.OracleConnector); ok && dial != nil {
		oc.Dialer(dialer{dial})
	}
	pool := sql.OpenDB(sqlbase.BootConnector{Connector: conn, Stmts: append(append([]string{}, nls...), c.Bootstrap...)})
	pool.SetMaxOpenConns(8)
	pool.SetMaxIdleConns(8)
	pool.SetConnMaxIdleTime(5 * time.Minute)
	octx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var version, name, schema sql.NullString
	err = pool.QueryRowContext(octx, `SELECT (SELECT banner FROM v$version WHERE ROWNUM = 1), SYS_CONTEXT('USERENV', 'CON_NAME'), SYS_CONTEXT('USERENV', 'CURRENT_SCHEMA') FROM dual`).
		Scan(&version, &name, &schema)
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
	s := sqlbase.Open(engine, c, sqlbase.NewSQL(pool, sqlbase.SQLOptions{Normalize: normalize, ReturnsRows: returnsRows, Dialect: "oracle", Answered: answered, OwnTx: true}), info, name.String, schema.String)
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

// normalize: NUMBER arrives as text when it does not fit a float exactly; whole numbers become int64 so the
// grid sorts and aligns them as numbers.
func normalize(v any, typ string) any {
	switch x := v.(type) {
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

func admin(s *sqlbase.Session, op db.AdminOp, ref db.ObjRef, opts map[string]string) ([]db.Statement, bool, error) {
	name := dialect.QualifiedName(ref)
	switch op {
	case db.OpCreateSchema, db.OpDropSchema:
		return nil, true, errors.New("an Oracle schema is a user: use CREATE USER / DROP USER in the SQL editor")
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
