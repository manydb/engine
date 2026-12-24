package cockroach

import (
	"os"
	"slices"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// CockroachDB is opened with either driver, and neither lists its virtual schemas among the user's (engine#913).
func TestCockroachSystemSchemas(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") == "" {
		t.Skip("set MANYDB_INTEGRATION=1")
	}
	for _, driver := range []string{config.Cockroach, config.Postgres} {
		d, err := db.Lookup(driver)
		if err != nil {
			t.Fatal(err)
		}
		s, err := d.Open(t.Context(), config.Connection{Name: "c", Driver: driver, Host: "127.0.0.1", Port: 56257, User: "manydb", Database: "manydb", SSLMode: "disable"}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		own := []string{"crdb_internal", "information_schema", "pg_catalog", "pg_extension"}
		if got, err := db.SystemSchemas(t.Context(), s); err != nil || !slices.Equal(got, own) {
			t.Errorf("%s: system schemas %v %v", driver, got, err)
		}
		got, err := s.Schemas(t.Context())
		if err != nil || !slices.Contains(got, "public") || slices.ContainsFunc(got, func(n string) bool { return slices.Contains(own, n) }) {
			t.Errorf("%s: schemas %v %v", driver, got, err)
		}
	}
}
