package mysql

import (
	"context"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
)

// A cancelled context only makes the driver close its socket, which the server does not notice before it has something to
// send: a slow query goes on, and an UPDATE is even committed. So the connection is ended from a second one.

// killWait bounds the KILL: a network that is gone must not hold up the cancel.
const killWait = 3 * time.Second

// errEnough is the cause of a cancel that only drops the rows nobody asked for; the closed socket is enough for that.
var errEnough = errors.New("enough rows")

type killConnector struct {
	driver.Connector
	side driver.Connector // opens the connection that sends the KILL
}

func (k killConnector) Connect(ctx context.Context) (driver.Conn, error) {
	c, err := k.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	f, ok := c.(fullConn)
	if !ok {
		return c, nil
	}
	id, on, err := whoami(ctx, f)
	var refused *gomysql.MySQLError
	if errors.As(err, &refused) { // a server without these names: it is cancelled the driver's way
		return c, nil
	}
	if err != nil {
		c.Close()
		return nil, err
	}
	return &killConn{fullConn: f, id: id, on: on, side: k.side}, nil
}

// fullConn is what the driver's connection can do; database/sql asks for each of these.
type fullConn interface {
	driver.Conn
	driver.ConnBeginTx
	driver.ConnPrepareContext
	driver.ExecerContext
	driver.QueryerContext
	driver.NamedValueChecker
	driver.Pinger
	driver.SessionResetter
	driver.Validator
}

// whoami returns the connection's id and the server it is on: behind a load balancer the KILL may reach another server,
// where the same id is somebody else's.
func whoami(ctx context.Context, c driver.QueryerContext) (id, on string, err error) {
	rows, err := c.QueryContext(ctx, "SELECT CONCAT(CONNECTION_ID(), ' ', @@hostname, ' ', @@port)", nil)
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	v := make([]driver.Value, 1)
	if err := rows.Next(v); err != nil {
		return "", "", err
	}
	b, _ := v[0].([]byte)
	id, on, _ = strings.Cut(string(b), " ")
	return id, on, nil
}

type killConn struct {
	fullConn
	id, on string
	side   driver.Connector
	dead   bool // killed: never give it back to the pool. database/sql uses a connection from one goroutine at a time.
}

func (c *killConn) IsValid() bool { return !c.dead && c.fullConn.IsValid() }

func (c *killConn) ResetSession(ctx context.Context) error {
	if c.dead {
		return driver.ErrBadConn
	}
	return c.fullConn.ResetSession(ctx)
}

func (c *killConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	r, err := c.fullConn.ExecContext(ctx, q, args)
	if err != nil {
		c.stop(ctx)
	}
	return r, err
}

func (c *killConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	rows, err := c.fullConn.QueryContext(ctx, q, args)
	if err != nil {
		c.stop(ctx)
		return nil, err
	}
	if f, ok := rows.(fullRows); ok {
		return &killRows{fullRows: f, c: c, ctx: ctx}, nil
	}
	return rows, nil
}

// stop ends the connection on the server when ctx was cancelled under a statement.
func (c *killConn) stop(ctx context.Context) {
	if c.dead || c.id == "" || ctx.Err() == nil || errors.Is(context.Cause(ctx), errEnough) {
		return
	}
	c.dead = true
	kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killWait)
	defer cancel()
	side, err := c.side.Connect(kctx)
	if err != nil {
		return // no connection left, or no network: the process list shows what still runs
	}
	defer side.Close()
	s, ok := side.(fullConn)
	if !ok {
		return
	}
	if _, on, err := whoami(kctx, s); err != nil || on != c.on {
		return
	}
	s.ExecContext(kctx, "KILL "+c.id, nil)
}

type fullRows interface {
	driver.Rows
	driver.RowsNextResultSet
	driver.RowsColumnTypeDatabaseTypeName
	driver.RowsColumnTypeNullable
	driver.RowsColumnTypePrecisionScale
	driver.RowsColumnTypeScanType
}

// killRows ends the statement when its rows are closed by a cancel before the last one was read.
type killRows struct {
	fullRows
	c   *killConn
	ctx context.Context
	end bool
}

func (r *killRows) Next(dest []driver.Value) error {
	err := r.fullRows.Next(dest)
	r.end = err == io.EOF
	return err
}

func (r *killRows) Close() error {
	err := r.fullRows.Close()
	if !r.end {
		r.c.stop(r.ctx)
	}
	return err
}
