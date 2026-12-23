package postgres

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"manydb/internal/db"
)

// A role that has rights is dropped after they are taken back; one that owns something is refused with the names of it.
func TestIntegrationDropRole(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	n := tempName()
	run := func(q string, args ...any) { t.Helper(); must(s.Exec(ctx, fmt.Sprintf(q, args...), 0)) }
	db2 := n + "_other"
	t.Cleanup(func() {
		for _, q := range []string{"DROP DATABASE IF EXISTS " + db2, "DROP SCHEMA IF EXISTS " + n + " CASCADE", `DROP OWNED BY "` + n + ` R"`, `DROP ROLE IF EXISTS "` + n + ` R"`} {
			s.Exec(ctx, q, 0)
		}
	})
	role := `"` + n + ` R"`
	run("CREATE ROLE %s", role)
	run("CREATE SCHEMA %s", n)
	run(`CREATE TABLE %s."a ""t" (id serial PRIMARY KEY, v text)`, n)
	run(`CREATE VIEW %s.v AS SELECT 1 AS x`, n)
	run(`CREATE TYPE %s.mood AS ENUM ('a')`, n)
	run(`CREATE FUNCTION %s.f(a int, b text) RETURNS int LANGUAGE sql AS 'SELECT 1'`, n)
	run(`CREATE PROCEDURE %s.p(a int) LANGUAGE sql AS 'SELECT 1'`, n)
	for _, on := range []string{"SELECT, INSERT ON %[1]s.\"a \"\"t\"", "UPDATE (v) ON %[1]s.\"a \"\"t\"", "SELECT ON %[1]s.v", "USAGE ON SCHEMA %[1]s", "USAGE ON ALL SEQUENCES IN SCHEMA %[1]s", "EXECUTE ON FUNCTION %[1]s.f(int, text)",
		"EXECUTE ON PROCEDURE %[1]s.p(int)", "USAGE ON TYPE %[1]s.mood", "TEMPORARY ON DATABASE \"" + s.CurrentDatabase() + "\""} {
		run("GRANT "+on+" TO %[2]s", n, role)
	}
	drop := func() ([]db.Statement, error) {
		return s.(db.UserAdmin).PlanUser(db.UserChange{Kind: "drop", User: db.User{Name: n + " R"}})
	}
	refused := func(want ...string) {
		t.Helper()
		st, err := drop()
		for _, w := range want {
			if err == nil || !strings.Contains(err.Error(), w) {
				t.Errorf("%v %v, want %s", st, err, w)
			}
		}
	}
	run("CREATE TABLE %s.mine (id int)", n)
	run("ALTER TABLE %s.mine OWNER TO %s", n, role)
	run("ALTER DEFAULT PRIVILEGES IN SCHEMA %s GRANT SELECT ON TABLES TO %s", n, role)
	refused("it owns (REASSIGN OWNED BY "+role+" TO another role hands them over): table "+n+".mine; ", "it is named in", "default acl")
	run("DROP TABLE %s.mine", n)
	run("ALTER DEFAULT PRIVILEGES IN SCHEMA %s REVOKE SELECT ON TABLES FROM %s", n, role)
	run("CREATE DATABASE %s OWNER %s", db2, role)
	refused("database " + db2)
	run("DROP DATABASE %s", db2)

	// the server's own word for what is in the way
	err := s.Apply(ctx, []db.Statement{{Text: "DROP ROLE " + role}})
	if err == nil || !strings.Contains(err.Error(), "\nDETAIL: privileges for ") {
		t.Errorf("no detail: %v", err)
	}
	st, err := drop()
	if err != nil || len(st) != 9 { // the two grants on the table are one REVOKE
		t.Fatalf("%v %v", err, texts(st))
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatalf("%v\n%v", err, texts(st))
	}
}
