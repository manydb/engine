package oracle

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"time"

	goora "github.com/sijms/go-ora/v2"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// cancelGrace is how long the server gets to answer a cancel before its connection is closed.
var cancelGrace = 5 * time.Second

// connector opens go-ora connections whose statements end when they are cancelled. go-ora asks the server to stop and
// then waits for its answer without a limit, but a session that waits for a row lock only hears an out-of-band
// signal, which a proxy, a tunnel or a container's port forward does not pass on.
type connector struct {
	driver.Connector
	text string
	dial db.DialFunc
}

func (c connector) Connect(ctx context.Context) (driver.Conn, error) {
	d := &lastDial{f: c.dial}
	if d.f == nil {
		d.f = (&net.Dialer{}).DialContext
	}
	own := goora.NewConnector(c.text) // the dialer belongs to a connector, and each connection needs its own
	if oc, ok := own.(*goora.OracleConnector); ok {
		oc.Dialer(d)
	}
	dc, err := own.Connect(ctx)
	if err != nil {
		return nil, err
	}
	oc, ok := dc.(*goora.Connection)
	if !ok {
		return dc, nil
	}
	c2 := &conn{Connection: oc, raw: d.conn}
	_, err = c2.exec(ctx, enableOutput, nil)
	c2.prints = err == nil // an account without the right to DBMS_OUTPUT works as before
	return c2, nil
}

// lastDial remembers the connection it made (the last one: a listener may redirect).
type lastDial struct {
	f    db.DialFunc
	conn net.Conn
}

func (d *lastDial) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	c, err := d.f(ctx, network, addr)
	if err == nil {
		d.conn = c
	}
	return c, err
}

type conn struct {
	*goora.Connection
	raw    net.Conn
	closed atomic.Bool
	inTx   atomic.Bool
	prints bool        // DBMS_OUTPUT is on
	reader *goora.Stmt // readOutput
	open   bool        // a statement outside inTx may have left a transaction open
	stale  bool        // its buffer may hold lines of a statement whose output nobody took
}

// IsValid keeps a closed connection out of the pool.
func (c *conn) IsValid() bool { return !c.closed.Load() }

// Abort ends the connection under a running statement; the server rolls its transaction back.
func (c *conn) Abort() {
	c.closed.Store(true)
	c.raw.Close()
}

var errNoAnswer = errors.New("cancelled, but the server did not answer, so its connection was closed. It takes the statement back; one that was waiting for a lock may still run")

// watch closes the connection when ctx ended and the statement is still not back after cancelGrace. In a transaction
// of the user's it does not: the server answers once it has undone the statement, which takes about as long as the
// statement ran, and nothing it sends before tells that it heard the cancel. Closing would throw the user's other
// changes away, so that is left to them (closing the tab). The function it returns ends the watch and gives the error
// to report.
func (c *conn) watch(ctx context.Context) func(error) error {
	if c.inTx.Load() && !db.IsOwnTx(ctx) {
		return func(err error) error { return err }
	}
	done, grace := make(chan struct{}), cancelGrace
	go func() {
		select {
		case <-done:
			return
		case <-ctx.Done():
		}
		select {
		case <-done:
		case <-time.After(grace):
			c.Abort()
		}
	}()
	return func(err error) error {
		close(done)
		if err != nil && ctx.Err() != nil && c.closed.Load() {
			return fmt.Errorf("%w (%w)", errNoAnswer, ctx.Err())
		}
		return err
	}
}

// panicked turns a panic of go-ora (it has no code for some values of object types) into an error. The connection is
// lost with it: the answer was read half way.
func (c *conn) panicked(err *error) {
	if p := recover(); p != nil {
		c.Abort()
		lost := ""
		if c.inTx.Load() {
			lost = "; its connection was closed, which rolled the open transaction back"
		}
		*err = fmt.Errorf("the driver failed on this result (%v): leave out or convert the columns of unusual types%s", p, lost)
	}
}

func (c *conn) exec(ctx context.Context, query string, args []driver.NamedValue) (r driver.Result, err error) {
	defer c.panicked(&err)
	return c.Connection.ExecContext(ctx, query, args)
}

func (c *conn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	end, p := c.watch(ctx), printedOf(ctx)
	c.before(p)
	r, err := c.exec(ctx, query, args)
	if err == nil {
		err = c.commitCall(ctx, query)
	}
	c.after(p, query, err)
	return r, end(err)
}

// commitCall commits a CALL outside a transaction. go-ora has the server do that for DML and blocks, but not for a CALL:
// its changes stayed open on the pooled connection, unseen by others and with their rows locked.
func (c *conn) commitCall(ctx context.Context, query string) error {
	if c.inTx.Load() || sqlbase.FirstWord(query) != "CALL" {
		return nil
	}
	t, err := c.Connection.BeginTx(context.WithoutCancel(ctx), driver.TxOptions{}) // sends nothing; the CALL has run, so a cancel comes too late for it
	if err == nil {
		err = t.Commit()
	}
	if err != nil && !answered(err) {
		c.Abort() // whatever is still open must not go on with the pool's next statement
	}
	return db.CommitError(err, answered)
}

func (c *conn) query(ctx context.Context, query string, args []driver.NamedValue) (r driver.Rows, err error) {
	defer c.panicked(&err)
	return c.Connection.QueryContext(ctx, query, args)
}

func (c *conn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	end, p := c.watch(ctx), printedOf(ctx)
	c.before(p)
	r, err := c.query(ctx, query, args)
	if err != nil {
		c.after(p, query, err)
	} else if p == nil {
		c.after(nil, query, nil)
	} else { // its output is read when its rows were
		c.track(query, nil)
	}
	if err != nil && (strings.HasPrefix(err.Error(), "TTC error") || strings.Contains(err.Error(), "invalid size for GetInt64")) {
		err = fmt.Errorf("%w (the driver cannot read this result: a NULL in an XMLTYPE column does that, select the column as XMLSERIALIZE(CONTENT col AS CLOB))", err)
	}
	d, ok := r.(*goora.DataSet)
	var own *rows
	if err == nil && ok {
		own = &rows{DataSet: d, c: c, p: p}
		err = c.whole(ctx, query, args, own)
	}
	if err = end(err); err != nil { // go-ora hands out an empty result beside its error
		return nil, err
	}
	if own != nil {
		return own, nil
	}
	return r, nil
}

// rows reads the later rows of a result, where the driver can panic as well.
type rows struct {
	*goora.DataSet
	c *conn
	p *printed
	// Set by whole: what the user's own query calls its columns and their types, what it printed, and that it may cut values.
	names, types []string
	printed      string
	cut          bool
}

// Close reads the output of a query too: a function it calls may print.
func (r *rows) Close() error {
	err := r.DataSet.Close()
	if r.p != nil {
		end := r.c.watch(r.p.ctx)
		if r.p.text = r.c.takeOutput(r.p.ctx); r.printed != "" {
			r.p.text = strings.TrimSuffix(r.printed+"\n"+r.p.text, "\n")
		}
		end(nil)
	}
	return err
}

func (c *conn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	t, err := c.Connection.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.inTx.Store(true)
	return &tx{Tx: t, c: c}, nil
}

type tx struct {
	driver.Tx
	c *conn
}

func (t *tx) Commit() error   { t.c.inTx.Store(false); t.c.open = false; return t.Tx.Commit() }
func (t *tx) Rollback() error { t.c.inTx.Store(false); t.c.open = false; return t.Tx.Rollback() }
