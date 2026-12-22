package guard

import (
	"path/filepath"
	"slices"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// read_only holds in the session every front end shares, for each engine whose driver does not refuse writes itself.
func TestReadOnlyRefusesWritesWhereTheDriverDoesNot(t *testing.T) {
	for _, c := range []struct{ driver, dialect, write, read, boot string }{
		{config.ClickHouse, "clickhouse", "ALTER TABLE t DELETE WHERE 1", "SELECT 1", "SET max_threads = 1"},
		{config.Cassandra, "cql", "DELETE FROM t WHERE id = 1", "SELECT * FROM t", "USE ks"},
		{config.DynamoDB, "partiql", "DELETE FROM t WHERE id = 1", "SELECT * FROM t", ""},
		{config.Redis, "redis", "SET k v", "GET k", "CLIENT SETNAME x"},
		{config.Mongo, "mongo", "db.t.deleteMany({})", "db.t.find({})", ""},
		{"a-new-driver", "postgres", "DELETE FROM t", "SELECT 1", "SET x = 1"},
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
			if c.boot != "" {
				if _, err := s.Exec(Bootstrap(ctx), c.boot, 0); err != nil {
					t.Errorf("bootstrap: %v", err)
				}
				want = append(want, c.boot)
			}
			if !slices.Equal(st.execs, want) {
				t.Errorf("sent %v, want %v", st.execs, want)
			}
		})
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
