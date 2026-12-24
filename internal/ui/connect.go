package ui

import (
	"context"
	"errors"
	"fmt"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/guard"
)

// Opened is a live connection plus whatever must be closed with it.
type Opened struct {
	Sess     db.Session
	Password string // resolved password, used by Safe Mode 1/2 to re-authenticate
	closer   func()
}

func (o *Opened) Close() {
	if o.Sess != nil {
		o.Sess.Close()
	}
	if o.closer != nil {
		o.closer()
	}
}

// askSecret prompts for a connection password (password = "ask"); set by NewApp.
var askSecret func(c config.Connection) (string, error)

// ConnectFunc opens a connection. Tests replace it with a fake.
type ConnectFunc func(ctx context.Context, c config.Connection) (*Opened, error)

// DefaultConnect resolves password_cmd, opens the SSH tunnel when configured, then the driver.
func DefaultConnect(ctx context.Context, c config.Connection) (*Opened, error) {
	if err := c.CheckUsable(); err != nil {
		return nil, err
	}
	rctx, rcancel := context.WithTimeout(ctx, 30*time.Second) // password_cmd only
	pw, err := c.ResolvePassword(rctx)
	rcancel()
	if errors.Is(err, config.ErrPasswordAsk) && askSecret != nil {
		pw, err = askSecret(c) // before the connect timeout starts: typing a password must not eat the 30 s
	}
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	c.Password = pw
	drv, err := db.Lookup(c.Driver)
	if err != nil {
		return nil, err
	}
	o := &Opened{Password: pw}
	dial, closer, err := db.DialFor(ctx, c)
	if err != nil {
		return nil, db.TunnelFailed(c, err)
	}
	o.closer = closer
	if o.Sess, err = drv.Open(ctx, c, dial); err != nil {
		o.Close()
		return nil, fmt.Errorf("connect %s: %w", c.Name, db.OpenFailed(c, err))
	}
	return o, nil
}

// GuardConnect makes every session f opens carry the connection's mask rules and, when [security] audit is on,
// the audit log. name says which front end opened it (tui, web). Both front ends wrap their ConnectFunc with it,
// so a fake Connect in a test is guarded the same way.
func GuardConnect(f ConnectFunc, audit bool, auditFile, name string) ConnectFunc {
	var log *guard.Log
	if audit {
		log = guard.Open(auditFile)
	}
	return func(ctx context.Context, c config.Connection) (*Opened, error) {
		if err := log.ReadyFor(c); err != nil {
			return nil, err
		}
		o, err := f(ctx, c)
		if err != nil || o == nil {
			return o, err
		}
		sess, err := guard.Wrap(o.Sess, c, guard.Options{Audit: log, UI: name})
		if err != nil {
			o.Close()
			return nil, err
		}
		o.Sess = sess
		return o, nil
	}
}

// logBootstrap puts the connection's bootstrap statements in the console. The driver ran them while it opened the
// connection, and a failing one refused it: running them here too would insert twice or attach a file twice.
func (w *Workspace) logBootstrap() {
	for _, s := range w.conn.Bootstrap {
		w.log(s, 0, nil)
	}
}
