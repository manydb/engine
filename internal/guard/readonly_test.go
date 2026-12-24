package guard

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// read_only holds in the session every front end shares, for each engine whose driver does not refuse writes itself.
func TestReadOnlyRefusesWritesWhereTheDriverDoesNot(t *testing.T) {
	for _, c := range []struct{ driver, dialect, write, read string }{
		{config.ClickHouse, "clickhouse", "ALTER TABLE t DELETE WHERE 1", "SELECT 1"},
		{config.Cassandra, "cql", "DELETE FROM t WHERE id = 1", "SELECT * FROM t"},
		{config.DynamoDB, "partiql", "DELETE FROM t WHERE id = 1", "SELECT * FROM t"},
		{config.Redis, "redis", "SET k v", "GET k"},
		{config.Mongo, "mongo", "db.t.deleteMany({})", "db.t.find({})"},
		{"a-new-driver", "postgres", "DELETE FROM t", "SELECT 1"},
	} {
		t.Run(c.driver, func(t *testing.T) {
			st := &stub{caps: db.Capabilities{Dialect: c.dialect}}
			path := filepath.Join(t.TempDir(), "audit.log")
			s, err := Wrap(pinStub{st}, config.Connection{Name: "c", Driver: c.driver, ReadOnly: true}, Options{Audit: Open(path), UI: "mcp"})
			if err != nil {
				t.Fatal(err)
			}
			pin, err := s.(db.Pinner).Pin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			for _, sess := range []db.Session{s, pin} {
				if _, err := sess.Exec(ctx, c.write, 0); err == nil || err.Error() != db.ReadOnlyRefusal {
					t.Errorf("exec: %v", err)
				}
				if err := sess.Apply(ctx, []db.Statement{{Text: c.read}, {Text: c.write}}); err == nil || err.Error() != db.ReadOnlyRefusal {
					t.Errorf("apply: %v", err)
				}
			}
			if len(st.execs) != 0 || len(st.applied) != 0 {
				t.Fatalf("a write reached the server: %v %v", st.execs, st.applied)
			}
			if es, err := Read(path, "", 0); err != nil || len(es) != 4 || es[0].OK {
				t.Errorf("refused writes are logged as failed: %+v %v", es, err)
			}
			want := []string{c.read}
			if _, err := s.Exec(ctx, c.read, 0); err != nil {
				t.Errorf("read: %v", err)
			}
			if !slices.Equal(st.execs, want) {
				t.Errorf("sent %v, want %v", st.execs, want)
			}
		})
	}
}

// The driver runs the bootstrap statements while it opens the connection, out of the guard's sight: they are logged when the
// session is wrapped, and a log that cannot be written refuses the connection before it opens.
func TestBootstrapIsAudited(t *testing.T) {
	conn := config.Connection{Name: "c", Driver: config.SQLite, Bootstrap: []string{"INSERT INTO t VALUES (1)", "SET x = 1"}}
	log := Open(filepath.Join(t.TempDir(), "audit.log"))
	st := &stub{}
	if err := log.ReadyFor(conn); err != nil {
		t.Fatal(err)
	}
	if _, err := Wrap(st, conn, Options{Audit: log, UI: "tui"}); err != nil {
		t.Fatal(err)
	}
	es, err := Read(log.Path, "", 0)
	if err != nil || len(es) != 2 || es[0].Statement != conn.Bootstrap[0] || !es[0].OK || es[0].UI != "tui" || len(st.execs) != 0 {
		t.Fatalf("%+v, %v, ran %v", es, err, st.execs)
	}
	dir := Open(t.TempDir()) // a folder cannot be written as a log
	if err := dir.ReadyFor(conn); err == nil {
		t.Error("an unwritable log must refuse the connection")
	}
	if _, err := Wrap(st, conn, Options{Audit: dir}); err == nil {
		t.Error("a log that fails later must refuse the session")
	}
	conn.Bootstrap = nil
	if err := dir.ReadyFor(conn); err != nil {
		t.Errorf("nothing to log: %v", err)
	}
	if err := (*Log)(nil).ReadyFor(config.Connection{Bootstrap: []string{"x"}}); err != nil {
		t.Errorf("auditing is off: %v", err)
	}
}

func TestReadOnlyRefusesKill(t *testing.T) {
	s, err := Wrap(fullStub{pinStub{&stub{caps: db.Capabilities{Dialect: "clickhouse"}}}}, config.Connection{Driver: config.ClickHouse, ReadOnly: true}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.(db.ProcessLister).Kill(ctx, "1"); err == nil || err.Error() != db.ReadOnlyRefusal {
		t.Errorf("kill: %v", err)
	}
}

// A driver listed in driverReadOnly must really be one: the list and config.Drivers cannot drift silently.
func TestEveryDriverIsReadOnlySomewhere(t *testing.T) {
	var here []string
	for _, d := range config.Drivers {
		if refusesWrites(config.Connection{Driver: d, ReadOnly: true}) {
			here = append(here, d)
		}
	}
	if want := []string{config.ClickHouse, config.Cassandra, config.DynamoDB, config.Redis, config.Mongo,
		config.LibSQL, config.Turso, config.D1, config.Athena, config.Elastic, config.InfluxDB}; !slices.Equal(here, want) {
		t.Errorf("guarded here: %v, want %v; a new driver needs its own read_only check before it goes in driverReadOnly", here, want)
	}
	if refusesWrites(config.Connection{Driver: config.Redis}) {
		t.Error("a normal connection is not guarded")
	}
}

// The server's read-only mode does not stop these, so the guard refuses them for the drivers that rely on it too.
func TestReadOnlyRefusesWhatTheServerDoesNotStop(t *testing.T) {
	const write = "SELECT dblink_exec('x', 'DELETE FROM t')"
	st := &stub{caps: db.Capabilities{Dialect: "postgres"}}
	open := func(ro bool) db.Session {
		s, err := Wrap(pinStub{st}, config.Connection{Name: "c", Driver: config.Postgres, ReadOnly: ro}, Options{})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open(true)
	pin, err := s.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	raw := db.RowQuery{Filters: db.FilterSet{Filters: []db.Filter{{Column: db.RawColumn, Value: "dblink_exec('x', 'y') = ''", Enabled: true}}}}
	for _, x := range []db.Session{s, pin} {
		if _, err := x.Exec(ctx, write, 0); err == nil {
			t.Error("exec")
		}
		if _, _, err := db.ExecCursor(ctx, x, write, 0); err == nil {
			t.Error("cursor")
		}
		if err := x.Apply(ctx, []db.Statement{{Text: write}}); err == nil {
			t.Error("apply")
		}
		if _, err := x.Rows(ctx, raw); err == nil {
			t.Error("rows with a filter typed as SQL")
		}
		if _, err := x.Count(ctx, raw, false); err == nil {
			t.Error("count with a filter typed as SQL")
		}
	}
	if len(st.execs) != 0 || len(st.applied) != 0 {
		t.Fatalf("sent %v %v", st.execs, st.applied)
	}
	if _, err := open(false).Exec(ctx, write, 0); err != nil {
		t.Errorf("a connection that is not read_only: %v", err)
	}
}

// catalogStub is a server whose view "v" and function "fn" call dblink, and whose object "broken" cannot be read.
type catalogStub struct{ pinStub }

func (c catalogStub) Definitions(_ context.Context, n db.Names) (defs []*db.Definition, ok bool, err error) {
	bad := db.NewDefinition("postgres", "1", "view public.v", "SELECT dblink_exec('x', 'DELETE FROM t')", db.LangQuery)
	if slices.Contains(n.Relations, "v") || slices.Contains(n.Functions, "fn") {
		defs = append(defs, bad)
	}
	if slices.Contains(n.Relations, "broken") {
		defs = append(defs, &db.Definition{ID: "2", Object: "view public.broken", Unreadable: "permission denied"})
	}
	return defs, true, nil
}

// The same one step away: inside a view or a function, however the view is read.
func TestReadOnlyRefusesWhatAViewDoes(t *testing.T) {
	st := &stub{caps: db.Capabilities{Dialect: "postgres"}}
	path := filepath.Join(t.TempDir(), "audit.log")
	open := func(ro bool) db.Session {
		s, err := Wrap(catalogStub{pinStub{st}}, config.Connection{Name: "c", Driver: config.Postgres, ReadOnly: ro}, Options{Audit: Open(path), UI: "tui"})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open(true)
	raw := func(cond string) db.RowQuery {
		return db.RowQuery{ObjRef: db.ObjRef{Name: "t"}, Filters: db.FilterSet{Filters: []db.Filter{{Column: db.RawColumn, Value: cond, Enabled: true}}}}
	}
	refused := func(what string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "read-only") {
			t.Errorf("%s: %v", what, err)
		}
	}
	for _, q := range []string{"SELECT * FROM v", "SELECT fn()", "SELECT * FROM broken"} {
		_, err := s.Exec(ctx, q, 0)
		refused(q, err)
		_, _, err = db.ExecCursor(ctx, s, q, 0)
		refused("cursor "+q, err)
		refused("apply "+q, s.Apply(ctx, []db.Statement{{Text: q}}))
	}
	for _, q := range []db.RowQuery{{ObjRef: db.ObjRef{Schema: "public", Name: "v"}}, raw("fn() = 'x'"), raw("a = 1 OR id IN (SELECT id FROM v)")} {
		_, err := s.Rows(ctx, q)
		refused("rows", err)
		_, err = s.Count(ctx, q, false)
		refused("count", err)
		refused("stream", db.StreamRows(ctx, s, q, func(*db.Result) error { return nil })) // the rows of a table tab can come this way too
	}
	if len(st.execs) != 0 || len(st.applied) != 0 {
		t.Fatalf("sent %v %v", st.execs, st.applied)
	}
	if es, err := Read(path, "", 0); err != nil || len(es) != 18 || es[0].OK {
		t.Errorf("refusals are logged as failed: %d %v", len(es), err)
	}
	if _, err := s.Exec(ctx, "SELECT * FROM t", 0); err != nil {
		t.Errorf("a harmless read: %v", err)
	}
	if _, err := s.Rows(ctx, raw("a = 1")); err != nil {
		t.Errorf("a harmless browse: %v", err)
	}
	if _, err := open(false).Exec(ctx, "SELECT * FROM v", 0); err != nil {
		t.Errorf("a connection that is not read_only: %v", err)
	}
}

// A connection that is made read-only or gets a mask while a session is open: also where the driver is the one that refuses
// writes, for it was opened without knowing.
func TestAgainAppliesLaterRules(t *testing.T) {
	st := &stub{caps: db.Capabilities{Dialect: "postgres"}}
	conn := config.Connection{Name: "c", Driver: config.Postgres}
	for name, o := range map[string]Options{"not wrapped": {}, "wrapped": {Audit: Open(filepath.Join(t.TempDir(), "audit.log")), UI: "tui"}} {
		s, err := Wrap(pinStub{st}, conn, o)
		if err != nil {
			t.Fatal(err)
		}
		pin, err := s.(db.Pinner).Pin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		later := conn
		later.ReadOnly = true
		for what, sess := range map[string]db.Session{"session": s, "pin": pin} {
			again, err := Again(sess, later)
			if err != nil {
				t.Fatal(err)
			}
			_, was := sess.(db.Pinner)
			if _, is := again.(db.Pinner); is != was {
				t.Errorf("%s, %s: Pinner %v, was %v", name, what, is, was)
			}
			if _, err := again.Exec(ctx, "DELETE FROM t", 0); err == nil || err.Error() != db.ReadOnlyRefusal {
				t.Errorf("%s, %s: exec: %v", name, what, err)
			}
			if err := again.Apply(ctx, []db.Statement{{Text: "DELETE FROM t"}}); err == nil || err.Error() != db.ReadOnlyRefusal {
				t.Errorf("%s, %s: apply: %v", name, what, err)
			}
		}
	}
	if len(st.execs) != 0 || len(st.applied) != 0 {
		t.Fatalf("a write reached the server: %v %v", st.execs, st.applied)
	}
}
