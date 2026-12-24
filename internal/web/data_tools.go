package web

import (
	"context"
	"errors"
	"fmt"
	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/tools"
	"net/http"
	"time"
)

// tableDef reads one table's structure.
func (ss *session) tableDef(ctx context.Context, ref db.ObjRef, schema string) (db.TableDef, error) {
	sess := ss.o.Sess
	cols, err := sess.Columns(ctx, ref)
	if err != nil {
		return db.TableDef{}, fmt.Errorf("%s: %w", ref.Name, err)
	}
	d := db.TableDef{Schema: schema, Name: ref.Name, Columns: cols}
	for _, c := range cols {
		if c.PK {
			d.PrimaryKey = append(d.PrimaryKey, c.Name)
		}
	}
	if sess.Caps().Indexes { // an engine without index metadata has none to diff
		if d.Indexes, err = sess.Indexes(ctx, ref); err != nil { // missing indexes would plan DROP INDEX
			return d, fmt.Errorf("%s indexes: %w", ref.Name, err)
		}
	}
	if sess.Caps().ForeignKeys {
		if d.ForeignKeys, err = sess.ForeignKeys(ctx, ref); err != nil {
			return d, fmt.Errorf("%s foreign keys: %w", ref.Name, err)
		}
	}
	return d, nil
}

type schemaDiffReq struct {
	From, To string
	With     string // the saved connection TO is in; "" = this one
	Text     bool   // answer the text for an editor tab instead of a plan
	Drops    bool   // in Text and in migration files: drop what only From has
}

// schemaDiffTargets lists the other connections a schema of this one can be compared with: those of the same SQL family.
func (s *Server) schemaDiffTargets(ss *session, r *http.Request) (any, error) {
	names := []string{}
	s.connMu.Lock()
	defer s.connMu.Unlock()
	for _, c := range s.o.Conns {
		if c.Name != ss.name() && tools.SQLFamily(c.Driver) == tools.SQLFamily(ss.conn.Driver) && c.Password != config.PasswordAsk {
			names = append(names, c.Name)
		}
	}
	return map[string]any{"connections": names}, nil
}

// diffSides reads the two schemas ({from, to, with}, default: the current schema for both), with TO rebased into FROM,
// where the statements run.
func (s *Server) diffSides(ss *session, r *http.Request, req schemaDiffReq) (from, to tools.Schema, err error) {
	sess := ss.o.Sess
	if err := ss.refuse("schema_diff"); err != nil {
		return from, to, err
	}
	other, here := sess, req.With == "" || req.With == ss.name()
	if !here {
		c, ok := s.findConn(req.With)
		if !ok {
			return from, to, bad("no connection named %q", req.With)
		}
		if tools.SQLFamily(c.Driver) != tools.SQLFamily(ss.conn.Driver) {
			return from, to, bad("%s is not the same SQL dialect as %s", c.Name, ss.name())
		}
		if err := askPassword(&c, ""); err != nil {
			return from, to, err
		}
		o, err := s.o.Connect(r.Context(), c)
		if err != nil {
			return from, to, bad("%s: %v", c.Name, err)
		}
		defer o.Close()
		other = o.Sess
	}
	if req.From == "" {
		req.From = sess.CurrentSchema()
	}
	if req.To == "" {
		req.To = other.CurrentSchema()
	}
	if here && req.From == req.To {
		return from, to, bad("pick two different schemas to compare")
	}
	read := func(se db.Session, schema string) (tools.Schema, error) {
		ctx, cancel := ss.ctx(r)
		defer cancel()
		defs, err := tools.ReadSchema(ctx, se, schema, nil)
		if err != nil {
			return defs, bad("%v", err)
		}
		return defs, nil
	}
	if from, err = read(sess, req.From); err == nil {
		to, err = read(other, req.To)
	}
	return from, to, err
}

// schemaDiff plans the statements that turn schema `from` into schema `to`. The plan is stored: send its planId to
// /apply, which holds the safe-mode gate, to run it against `from`.
func (s *Server) schemaDiff(ss *session, r *http.Request) (any, error) {
	var req schemaDiffReq
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	from, to, err := s.diffSides(ss, r, req)
	if err != nil {
		return nil, err
	}
	sess := ss.o.Sess
	stmts, drops, err := tools.Compare(from, to, sess.PlanTable, sess.Caps().Dialect)
	var left tools.NotPlanned
	keep := stmts
	stmts = append(stmts[:len(stmts):len(stmts)], drops...)
	if err != nil && (!errors.As(err, &left) || len(stmts) == 0) {
		return nil, bad("%v", err)
	}
	if req.Text && len(stmts) > 0 {
		return map[string]any{"text": tools.EditorText(keep, drops, req.Drops, left)}, nil
	}
	plan, err := ss.storePlan(stmts, "", nil)
	if err != nil {
		return nil, err
	}
	out := plan.(map[string]any)
	if len(stmts) == 0 {
		out["same"] = tools.SameText(from, to)
	}
	out["ask"] = tools.ConfirmDrops(tools.TablesDropped(drops), len(stmts))
	if len(left) == 0 {
		return out, nil
	}
	warnings := make([]string, len(left))
	for i, l := range left {
		warnings[i] = "Not in this plan: " + l
	}
	out["warnings"] = warnings
	return out, nil
}

const maxMigrations = 20 // previewed and not saved, per session

// planMigration previews the diff as an up and a down file; nothing is written until /tools/migration/save names its id.
func (s *Server) planMigration(ss *session, r *http.Request) (any, error) {
	var req struct {
		schemaDiffReq
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	from, to, err := s.diffSides(ss, r, req.schemaDiffReq)
	if err != nil {
		return nil, err
	}
	sess := ss.o.Sess
	m, err := tools.Migrate(from, to, sess.PlanTable, tools.MigrationOptions{Dialect: sess.Caps().Dialect, Drops: req.Drops})
	if err != nil {
		return nil, bad("%v", err)
	}
	kept := append([]string{}, m.Kept...)
	if m.Empty() {
		return map[string]any{"empty": true, "kept": kept, "same": tools.SameText(from, to)}, nil
	}
	id := randID(6)
	ss.mu.Lock()
	if len(ss.migs) >= maxMigrations {
		clear(ss.migs)
	}
	ss.migs[id] = m
	ss.mu.Unlock()
	dir := ss.migrationsDir()
	return map[string]any{
		"id": id, "kept": kept, "folder": dir, "style": tools.MigrationStyle(dir),
		"up":   map[string]string{"text": m.Text(false), "summary": tools.Summary(m.Up)},
		"down": map[string]string{"text": m.Text(true), "summary": tools.Summary(m.Down)},
	}, nil
}

func (ss *session) migrationsDir() string {
	return config.MigrationsDirFor(ss.srv.cfg().General.MigrationsDir, ss.name())
}

// saveMigration writes a previewed pair ({id, name, style}). The browser names the migration, never the folder: that is
// [general] migrations_dir or the data folder.
func (s *Server) saveMigration(ss *session, r *http.Request) (any, error) {
	var req struct{ ID, Name, Style string }
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	ss.mu.Lock()
	m := ss.migs[req.ID]
	delete(ss.migs, req.ID) // one save per preview: a double click must not write the pair twice
	ss.mu.Unlock()
	if m == nil {
		return nil, bad("unknown or already saved migration; compare again")
	}
	up, down, err := tools.SaveMigration(ss.migrationsDir(), req.Style, req.Name, m, time.Now())
	if err != nil {
		ss.mu.Lock()
		ss.migs[req.ID] = m
		ss.mu.Unlock()
		return nil, bad("%v", err)
	}
	s.mu.Lock()
	if s.saved == nil {
		s.saved = map[string]bool{}
	}
	s.saved[up], s.saved[down] = true, true
	s.mu.Unlock()
	return map[string]any{"up": up, "down": down}, nil
}

type dataDiffReq struct {
	From, To db.ObjRef
	PK       []string // default: the primary key of From
	Columns  []string // default: the columns both tables have; for documents, every field
}

// dataDiff compares two tables of this connection and plans the changes that turn From into To.
// shortcut: each side is read up to the connection's row limit (the response says when that cut it short); stream both sorted by key to lift it.
func (s *Server) dataDiff(ss *session, r *http.Request) (any, error) {
	var req dataDiffReq
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	if err := ss.refuse("data_diff"); err != nil {
		return nil, err
	}
	if req.From.Name == "" || req.To.Name == "" {
		return nil, bad("from.name and to.name are required")
	}
	ctx, cancel := ss.ctx(r)
	defer cancel()
	fc, err := ss.columns(ctx, req.From)
	if err != nil {
		return nil, bad("%v", err)
	}
	tc, err := ss.columns(ctx, req.To)
	if err != nil {
		return nil, bad("%v", err)
	}
	key, cols, err := tools.DiffColumns(ss.o.Sess.Caps().Dialect, fc, tc, req.PK)
	if err != nil && len(req.Columns) == 0 {
		return nil, bad("%v", err)
	}
	if len(req.Columns) > 0 {
		cols = req.Columns
	}
	limit := ss.rowLimit()
	if limit <= 0 {
		limit = 100000
	}
	sort := tools.DiffSort(ss.o.Sess.Caps().Dialect, key)
	read := func(ref db.ObjRef) (*db.Result, error) { // limit+1, as the TUI: a table of exactly limit rows is whole
		return ss.o.Sess.Rows(ctx, db.RowQuery{ObjRef: ref, Sort: sort, Columns: cols, Limit: limit + 1})
	}
	a, err := read(req.From)
	if err != nil {
		return nil, bad("%v", err)
	}
	b, err := read(req.To)
	if err != nil {
		return nil, bad("%v", err)
	}
	// A table cut at the row limit would show its unread rows as missing and plan DELETEs for them.
	if len(a.Rows) > limit || len(b.Rows) > limit {
		return nil, bad("a table has more than %d rows, the row limit: raise the limit or diff a smaller table", limit)
	}
	if len(req.Columns) > 0 { // only these are compared, so not the whole documents
		a.Docs, b.Docs = nil, nil
	}
	changes, left, err := tools.DataDiffChecked(a, b, key, ss.o.Sess.Caps().Dialect, fc)
	if err != nil {
		return nil, bad("%v", err)
	}
	for i := range changes {
		changes[i].ObjRef = req.From
	}
	notes := left.Notes(req.From.Name, req.To.Name)
	if len(changes) == 0 {
		return map[string]any{"changes": 0, "statements": []stmtJSON{}, "warnings": notes}, nil
	}
	stmts, err := ss.o.Sess.Plan(changes)
	if err != nil {
		return nil, bad("%v", err)
	}
	plan, err := ss.storePlan(stmts, "", nil) // a read-only connection refuses here (403), not with a nil-map panic
	if err != nil {
		return nil, err
	}
	out := plan.(map[string]any)
	out["changes"], out["ask"], out["done"], out["tables"] = len(changes), tools.Confirm(changes, len(stmts), false), "data diff: "+tools.Did(changes), tools.Tables(changes)
	if len(notes) > 0 {
		out["warnings"] = notes
	}
	return out, nil
}

// bulkUpdate plans UPDATE ref SET ... WHERE filters ({ref, filters, set: [{col, val}]}); an empty
// filter set is refused. A null val sets NULL; strings are literals.
func (s *Server) bulkUpdate(ss *session, r *http.Request) (any, error) {
	var req struct {
		Ref     db.ObjRef
		Filters db.FilterSet
		Set     []db.KeyVal
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	if req.Ref.Name == "" || len(req.Set) == 0 {
		return nil, bad("ref.name and at least one column to set are required")
	}
	if err := ss.refuse("bulk_update"); err != nil {
		return nil, err
	}
	cols, err := ss.columns(r.Context(), req.Ref)
	if err != nil {
		return nil, err
	}
	if req.Set, err = db.TypeValues(ss.o.Sess.Caps().Dialect, db.ColumnTypes(cols), req.Set); err != nil {
		return nil, bad("%v", err)
	}
	st, err := tools.BulkUpdate(req.Ref, req.Filters, req.Set, ss.o.Sess.Caps().Dialect, cols)
	if err != nil {
		return nil, bad("%v", err)
	}
	return ss.storePlan([]db.Statement{st}, "", nil)
}

const maxFakeRows = 5000

// fakeRows plans n INSERTs of generated values ({ref, n, seed}); the same seed gives the same rows.
func (s *Server) fakeRows(ss *session, r *http.Request) (any, error) {
	var req struct {
		Ref  db.ObjRef
		N    int
		Seed int64
	}
	if err := decode(r, &req); err != nil {
		return nil, err
	}
	if req.Ref.Name == "" || req.N < 1 || req.N > maxFakeRows {
		return nil, bad("ref.name is required and n must be 1..%d", maxFakeRows)
	}
	ctx, cancel := ss.ctx(r)
	defer cancel()
	cols, err := ss.columns(ctx, req.Ref)
	if err != nil {
		return nil, bad("%v", err)
	}
	if req.Seed == 0 {
		req.Seed = time.Now().UnixNano()
	}
	changes, err := tools.FakeFor(ctx, ss.o.Sess, req.Ref, cols, req.N, req.Seed)
	if err != nil {
		return nil, bad("%v", err)
	}
	stmts, err := ss.o.Sess.Plan(changes)
	if err != nil {
		return nil, bad("%v", err)
	}
	plan, err := ss.storePlan(stmts, "", nil)
	if err != nil {
		return nil, err
	}
	out := plan.(map[string]any)
	out["seed"], out["ask"], out["done"], out["tables"] = req.Seed, tools.Confirm(changes, len(stmts), false), tools.Inserted(req.N, req.Ref.Name), tools.Tables(changes)
	return out, nil
}
