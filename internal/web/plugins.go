package web

import (
	"context"
	"errors"
	"fmt"
	"manydb/internal/db"
	"manydb/internal/keymap"
	"manydb/internal/mcp"
	"manydb/internal/plugin"
	"net/http"
	"slices"
	"strings"
)

// pluginBindings are the shortcuts of the installed plugins as keymap bindings (action "plugin:<name>").
func pluginBindings() []keymap.Binding { return plugin.Bindings() }

// pluginHost lets a .js plugin run read-only SQL on the session it was started from.
type pluginHost struct {
	ss *session
}

func (h pluginHost) Query(ctx context.Context, sql string) ([]string, [][]string, error) {
	sess := h.ss.o.Sess
	dialect := sess.Caps().Dialect
	st := db.Split(sess.Caps().Lexer(), sql)
	if len(st) != 1 || !db.IsReadOnly(sess.Caps().Lexer(), st[0].Text) {
		return nil, nil, errors.New("query(): only a single read-only statement is allowed")
	}
	if fn := mcp.SideEffect(sess.Caps().Lexer(), st[0].Text); fn != "" {
		return nil, nil, fmt.Errorf("query(): %s is not allowed in a plugin query", fn)
	}
	run, release, err := mcp.ReadOnlyTx(ctx, sess, dialect, h.ss.conn.ReadOnly) // a read-only transaction, so a side effect cannot commit
	if err != nil {
		return nil, nil, err
	}
	defer release()
	res, err := run.Exec(ctx, st[0].Text, plugin.MaxRows)
	if err != nil {
		return nil, nil, err
	}
	if res.Truncated { // a partial result would look complete to the plugin and to whatever it does with it
		return nil, nil, plugin.ErrTooManyRows
	}
	cols := make([]string, len(res.Columns))
	for i, c := range res.Columns {
		cols[i] = c.Name
	}
	rows := make([][]string, len(res.Rows))
	for i, r := range res.Rows {
		rows[i] = make([]string, len(r))
		for k, v := range r {
			rows[i][k] = db.FormatValue(v)
		}
	}
	return cols, rows, nil
}

func effectsJSON(l []plugin.Effect) []map[string]any {
	out := make([]map[string]any, 0, len(l))
	for _, e := range l {
		out = append(out, map[string]any{"kind": e.Kind, "text": e.Text, "ref": e.Ref})
	}
	return out
}

func (s *Server) plugins(r *http.Request) (any, error) {
	l, err := plugin.List()
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	for _, p := range l {
		e := ""
		if p.Err != nil {
			e = p.Err.Error()
		}
		out = append(out, map[string]any{"name": p.Name, "contexts": nonNil(p.Contexts), "output": p.Output, "key": p.Key, "js": p.JS, "error": e})
	}
	return out, nil
}

func (s *Server) pluginRun(ss *session, r *http.Request) (any, error) {
	var req struct {
		Name, Context, Selection, Cell string
		Object                         *db.ObjRef
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	l, err := plugin.List() // the command comes from the plugin file, never from the browser
	if err != nil {
		return nil, err
	}
	for _, p := range l {
		if p.Name != req.Name || p.Err != nil {
			continue
		}
		if len(p.Contexts) > 0 && !slices.Contains(p.Contexts, req.Context) { // the same scoping the menus apply
			return nil, bad("plugin %s does not apply here (%s)", p.Name, strings.Join(p.Contexts, ", "))
		}
		ctx, cancel := ss.ctx(r)
		defer cancel()
		out, err := p.Run(ctx, plugin.Context{Connection: ss.conn.Name, Driver: ss.conn.Driver, Database: ss.o.Sess.CurrentDatabase(), Context: req.Context, Object: req.Object, Selection: req.Selection, Cell: req.Cell}, pluginHost{ss})
		if err != nil {
			return nil, bad("%v", err)
		}
		return map[string]any{"output": p.Output, "text": out.Text, "effects": effectsJSON(out.Effects)}, nil
	}
	return nil, bad("no plugin named %q", req.Name)
}
