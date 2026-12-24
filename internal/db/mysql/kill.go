package mysql

import (
	"bytes"
	"context"
	"database/sql/driver"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"syscall"
	"time"

	gomysql "github.com/go-sql-driver/mysql"

	"manydb/internal/db"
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
	g := &greeting{}
	c, err := k.Connector.Connect(context.WithValue(ctx, greetingKey{}, g))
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
	return &killConn{fullConn: f, id: id, on: on, direct: g.isFrom(id), side: k.side}, nil
}

// greeting is the connection's id as the first packet of the server names it. A proxy that shares server connections
// among its clients greets with a number of its own; when it is the one CONNECTION_ID() gives, the connection is ours alone.
type greeting struct {
	buf []byte
	id  uint32
	ok  bool
}

type greetingKey struct{} // in the context of a Connect: where to note it

func (g *greeting) isFrom(id string) bool {
	n, err := strconv.ParseUint(id, 10, 64)
	return err == nil && g.ok && uint32(n) == g.id // the packet has room for the lower 32 bits
}

// feed takes what the server sent until the id is known: 3 bytes length, 1 sequence, 10, version, 0, id.
func (g *greeting) feed(b []byte) {
	if g.ok || len(g.buf) > 512 {
		return
	}
	g.buf = append(g.buf, b...)
	if len(g.buf) < 5 || g.buf[4] != 10 {
		return
	}
	if i := bytes.IndexByte(g.buf[5:], 0); i >= 0 && len(g.buf) >= 5+i+5 {
		g.id, g.ok = binary.LittleEndian.Uint32(g.buf[5+i+1:]), true
	}
}

type greetConn struct {
	net.Conn
	g *greeting
}

func (c *greetConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	c.g.feed(b[:n])
	return n, err
}

// rawGreetConn keeps what the driver looks at to find out that the server has closed an idle connection.
type rawGreetConn struct {
	greetConn
	syscall.Conn
}

// hearGreeting makes dial note the greeting for a killConnector that waits for it.
func hearGreeting(dial db.DialFunc) db.DialFunc {
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dial(ctx, network, addr)
		g, _ := ctx.Value(greetingKey{}).(*greeting)
		if err != nil || g == nil {
			return c, err
		}
		if raw, ok := c.(syscall.Conn); ok {
			return &rawGreetConn{greetConn{c, g}, raw}, nil
		}
		return &greetConn{c, g}, nil
	}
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
	s, err := scalar(ctx, c, "SELECT CONCAT(CONNECTION_ID(), ' ', @@hostname, ' ', @@port)")
	id, on, _ = strings.Cut(s, " ")
	return id, on, err
}

func scalar(ctx context.Context, c driver.QueryerContext, q string) (string, error) {
	rows, err := c.QueryContext(ctx, q, nil)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	v := make([]driver.Value, 1)
	if err := rows.Next(v); err != nil {
		return "", err
	}
	b, _ := v[0].([]byte)
	return string(b), nil
}

type killConn struct {
	fullConn
	id, on string
	direct bool      // no proxy shares the connection, see greeting
	since  time.Time // when the statement was sent
	inTx   bool      // manydb began a transaction: what is not committed is rolled back with the connection
	typed  db.TxTrack
	side   driver.Connector
	dead   bool // killed: never give it back to the pool. database/sql uses a connection from one goroutine at a time.
}

func (c *killConn) IsValid() bool { return !c.dead && c.fullConn.IsValid() }

func (c *killConn) ResetSession(ctx context.Context) error {
	if c.dead {
		return driver.ErrBadConn
	}
	c.inTx = false
	return c.fullConn.ResetSession(ctx)
}

func (c *killConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if err := ctx.Err(); err != nil { // nothing is sent
		return nil, err
	}
	c.since = time.Now()
	r, err := c.fullConn.ExecContext(ctx, q, args)
	return r, c.outcome(ctx, q, err)
}

func (c *killConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	c.since = time.Now()
	rows, err := c.query(ctx, q, args)
	if err = c.outcome(ctx, q, err); err != nil {
		return nil, err
	}
	if f, ok := rows.(fullRows); ok {
		return &killRows{fullRows: f, c: c, ctx: ctx, q: q}, nil
	}
	return rows, nil
}

func (c *killConn) query(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if ctx.Value(exactKey{}) == nil {
		return c.fullConn.QueryContext(ctx, q, args)
	}
	st, err := c.fullConn.PrepareContext(ctx, q)
	var refused *gomysql.MySQLError
	if errors.As(err, &refused) { // a proxy, or too many prepared statements: six digits are better than nothing
		return c.fullConn.QueryContext(ctx, q, args)
	}
	if err != nil {
		return nil, err
	}
	rows, err := st.(driver.StmtQueryContext).QueryContext(ctx, args)
	if f, ok := rows.(fullRows); ok && err == nil {
		return &stmtRows{fullRows: f, st: st}, nil
	}
	st.Close()
	return rows, err
}

// stmtRows closes the prepared statement with its rows.
type stmtRows struct {
	fullRows
	st driver.Stmt
}

func (r *stmtRows) Close() error {
	err := r.fullRows.Close()
	r.st.Close()
	return err
}

func (c *killConn) BeginTx(ctx context.Context, o driver.TxOptions) (driver.Tx, error) {
	c.inTx = true // until the pool hands the connection out again
	return c.fullConn.BeginTx(ctx, o)
}

// outcome ends q on the server when it was cancelled. A write that commits itself and could not be stopped may be saved,
// and its error says so.
func (c *killConn) outcome(ctx context.Context, q string, err error) error {
	kept := (c.inTx || c.typed.Open || c.typed.Manual) && !db.CommitsItself("mysql", q) // a COMMIT decides, or decided against it
	c.typed.Ran("mysql", q, err == nil, ranDDL(err))
	if err != nil && c.stop(ctx, q) && !kept && !db.IsReadOnly("mysql", q) {
		return db.Unconfirmed(err)
	}
	return err
}

// stop ends the connection on the server when ctx was cancelled under q. late says that this was not
// possible, or that the server was already committing, which it does not break off.
func (c *killConn) stop(ctx context.Context, q string) (late bool) {
	if c.dead || c.id == "" || ctx.Err() == nil || errors.Is(context.Cause(ctx), errEnough) {
		return false
	}
	c.dead = true
	kctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killWait)
	defer cancel()
	side, err := c.side.Connect(kctx)
	if err != nil {
		return true // no connection left, or no network: the process list shows what still runs
	}
	defer side.Close()
	s, ok := side.(fullConn)
	if !ok {
		return true
	}
	if _, on, err := whoami(kctx, s); err != nil || on != c.on {
		return true
	}
	// a proxy may have sent the statement elsewhere, and the id is then of a connection that does something else
	row, err := scalar(kctx, s, "SELECT CONCAT(user = SUBSTRING_INDEX(USER(), '@', 1), ' ', time, ' ', REPLACE(IFNULL(state, ''), ' ', '_'), ' ', info) FROM information_schema.processlist WHERE id = "+c.id)
	at, ours := c.ours(row, q)
	if err != nil || !ours {
		return true // it had just ended, or goes on
	}
	s.ExecContext(kctx, "KILL "+c.id, nil)
	state, err := scalar(kctx, s, "SELECT state FROM information_schema.processlist WHERE id = "+c.id)
	return committing(at) || err == nil && committing(state) // before too: a commit that has ended since leaves no row
}

func committing(state string) bool { return strings.Contains(strings.ToLower(state), "commit") }

// ours reports whether row, "is it our account, seconds, state, statement" of the connection's id, is the statement q. A shared
// connection has to show the text of q. Inside a procedure, a function or a trigger the server names the statement there,
// so for those it takes a connection that is ours alone, under our account, at work no longer than we have waited.
func (c *killConn) ours(row, q string) (state string, ok bool) {
	mine, rest, _ := strings.Cut(row, " ")
	secs, rest, _ := strings.Cut(rest, " ")
	state, info, _ := strings.Cut(rest, " ")
	if runs(info, q) {
		return state, true
	}
	n, err := strconv.ParseFloat(secs, 64)
	return state, c.direct && mine == "1" && info != "" && err == nil && n <= time.Since(c.since).Seconds()+1
}

// runs reports whether info, what the server says a connection is doing, is the statement q: its start, up to the first
// parameter, which the driver has filled in, or a letter that the process list may show in another way.
func runs(info, q string) bool {
	q = strings.TrimSpace(q)
	if i := strings.IndexFunc(q, func(r rune) bool { return r == '?' || r < ' ' || r > '~' }); i > 0 {
		q = q[:i]
	}
	return info != "" && strings.HasPrefix(strings.TrimSpace(info), strings.TrimSpace(q[:min(len(q), 60)]))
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
	q   string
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
		r.c.stop(r.ctx, r.q)
	}
	return err
}
