package web

import (
	"context"
	"net/http"
	"slices"

	"manydb/internal/db"
	"manydb/internal/menus"
	"manydb/internal/querybuild"
)

// clientCaps is what the client gets as caps: the driver's capabilities and those that follow from its dialect.
type clientCaps struct {
	db.Capabilities
	QueryBuilder bool
}

func capsFor(c db.Capabilities) clientCaps {
	return clientCaps{Capabilities: c, QueryBuilder: querybuild.Supported(c.Dialect)}
}

// refused is what this connection has no use for, action by action (menus.Refused): the browser says the sentence, as the terminal does.
func (ss *session) refused() map[string]string {
	_, server := ss.o.Sess.(db.SQLBackup)
	return menus.Refused(ss.connection(), ss.o.Sess.Caps(), server)
}

// refuse is refused for the routes behind those actions.
func (ss *session) refuse(action string) error {
	if why := ss.refused()[action]; why != "" {
		return bad("%s", why)
	}
	return nil
}

// builderInfo loads the columns (from the session's cache) and, with fks, the foreign keys of the query's tables.
// A table that cannot be described has none: the query can still be written.
func (ss *session) builderInfo(ctx context.Context, fks bool, tables []querybuild.Table) func(db.ObjRef) querybuild.Info {
	known := map[db.ObjRef]querybuild.Info{}
	for _, t := range tables {
		ref := t.Ref()
		if _, ok := known[ref]; ok {
			continue
		}
		var i querybuild.Info
		i.Columns, _ = ss.columns(ctx, ref)
		if fks && ss.o.Sess.Caps().ForeignKeys {
			i.FKs, _ = ss.o.Sess.ForeignKeys(ctx, ref)
		}
		known[ref] = i
	}
	return func(ref db.ObjRef) querybuild.Info { return known[ref] }
}

// builderTables adds a table to the query when one is given, and answers what the builder shows about its tables:
// their columns, the joins their foreign keys suggest, and what the dialect offers.
func (s *Server) builderTables(ss *session, r *http.Request) (any, error) {
	var req struct {
		Query querybuild.Query
		Add   *db.ObjRef
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	dialect := ss.o.Sess.Caps().Dialect
	if !querybuild.Supported(dialect) {
		return nil, bad("the query builder does not work with %s", ss.conn.Driver)
	}
	ctx, cancel := ss.ctx(r)
	defer cancel()
	q := req.Query
	tables := q.Tables
	if req.Add != nil {
		t := querybuild.Table{Schema: req.Add.Schema, Name: req.Add.Name, Kind: req.Add.Kind}
		if _, err := ss.columns(ctx, t.Ref()); err != nil {
			return nil, bad("%v", err)
		}
		tables = append(slices.Clone(tables), t)
	}
	info := ss.builderInfo(ctx, true, tables)
	if req.Add != nil {
		q = querybuild.Add(q, *req.Add, info)
	}
	cols, joins := map[string][]db.Column{}, map[string][][]querybuild.On{}
	for i, t := range q.Tables {
		cols[t.Alias], joins[t.Alias] = info(t.Ref()).Columns, querybuild.Suggest(q, i, info)
		if cols[t.Alias] == nil {
			cols[t.Alias] = []db.Column{}
		}
	}
	return map[string]any{"query": q, "columns": cols, "joins": joins, "kinds": querybuild.JoinKinds(dialect), "aggregates": querybuild.Aggregates, "operators": db.Operators(dialect)}, nil
}

// builderSQL writes the query. What is still missing in it is an answer, not a failure: the client shows it where
// the SQL would be.
func (s *Server) builderSQL(ss *session, r *http.Request) (any, error) {
	var req struct{ Query querybuild.Query }
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	ctx, cancel := ss.ctx(r)
	defer cancel()
	sql, warnings, err := querybuild.SQL(ss.o.Sess.Caps().Lexer(), req.Query, querybuild.TypesOf(req.Query, ss.builderInfo(ctx, false, req.Query.Tables)))
	if err != nil {
		return map[string]any{"sql": "", "warnings": []string{}, "error": err.Error()}, nil
	}
	if warnings == nil {
		warnings = []string{}
	}
	return map[string]any{"sql": sql, "warnings": warnings, "error": ""}, nil
}
