package tools

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

// TestConstraintDiff turns every kind of key and index into the others, for new tables and existing ones, with rows. After up and
// after down the server's own definitions have to be the same, and the next diff empty. #803: an exclusion constraint came out
// as an ordinary index, and a deferrable unique constraint as one that does not wait.
func TestConstraintDiff(t *testing.T) {
	kinds := map[string][]string{ // the last ones of a name's list are other forms of it
		"excl": {"EXCLUDE USING gist (during WITH &&)", "EXCLUDE USING gist (during range_ops WITH &&) INCLUDE (room) WITH (fillfactor = 70) WHERE (id > 0 AND code <> ') x (') DEFERRABLE INITIALLY DEFERRED", "EXCLUDE USING btree ((lower(code)) WITH =) DEFERRABLE", "UNIQUE (id)"},
		"uq":   {"UNIQUE (code)", "UNIQUE (code) DEFERRABLE INITIALLY DEFERRED", "UNIQUE NULLS NOT DISTINCT (code, room) INCLUDE (id) WITH (fillfactor = 70) DEFERRABLE", "UNIQUE (code, room)"},
		"pk":   {"PRIMARY KEY (id)", "PRIMARY KEY (id) DEFERRABLE", "PRIMARY KEY (id) INCLUDE (room) WITH (fillfactor = 70)", "PRIMARY KEY (id, code) DEFERRABLE INITIALLY DEFERRED"},
		"fk":   {"FOREIGN KEY (room) REFERENCES r (id)", "FOREIGN KEY (room) REFERENCES r (id) DEFERRABLE", "FOREIGN KEY (room) REFERENCES r (id) ON DELETE CASCADE NOT VALID"},
		"ix": {"INDEX ix ON %s (code)", "INDEX ix ON %s (code text_pattern_ops) WHERE room > 0", "UNIQUE INDEX ix ON %s (lower(code) COLLATE \"C\" DESC, room) INCLUDE (id) WITH (fillfactor = 70)", "UNIQUE INDEX ix ON %s (code) NULLS NOT DISTINCT",
			"INDEX ix ON %s USING gist (during)", "INDEX ix ON %s USING gin (to_tsvector('english', code))"},
	}
	const base = "CREATE TABLE r (id int PRIMARY KEY); "
	made := func(kind, form, table string) string {
		out := "CREATE TABLE " + table + " (id int NOT NULL, room int, during int4range, code text NOT NULL); "
		switch {
		case form == "":
		case kind == "ix":
			out += "CREATE " + strings.Replace(fmt.Sprintf(form, table), "INDEX ix", "INDEX "+table+"_ix", 1) + "; "
		case kind == "pk": // its name is not compared
			out += "ALTER TABLE " + table + " ADD " + form + "; "
		default:
			out += "ALTER TABLE " + table + " ADD CONSTRAINT " + table + "_k " + form + "; "
		}
		return out
	}
	rows := func(table string) string {
		return "INSERT INTO " + table + " VALUES (1, 1, '[1,5)', 'a'), (2, 2, '[5,8)', 'b'); "
	}
	from, to := base+"INSERT INTO r VALUES (1), (2); ", base
	for kind, forms := range kinds {
		for i, a := range append([]string{""}, forms...) {
			for j, b := range append([]string{""}, forms...) {
				if j == 0 && i == 0 {
					continue
				}
				n := fmt.Sprintf("%s_%d_%d", kind, i, j)
				from += made(kind, a, n) + rows(n)
				to += made(kind, b, n)
			}
			if a != "" { // a new one, and one that goes
				to += made(kind, a, fmt.Sprintf("%s_new_%d", kind, i))
				from += made(kind, a, fmt.Sprintf("%s_gone_%d", kind, i))
			}
		}
	}
	// a key that a foreign key points at, one that a partition gets from its table next to its own, a function of the schema
	const inc, own, fn = "CREATE TABLE p (id int, x int, PRIMARY KEY (id)%s); CREATE TABLE c (id int CONSTRAINT c_k REFERENCES p (id)); ",
		"CREATE TABLE part (id int, v int%s) PARTITION BY LIST (id); CREATE TABLE part_1 PARTITION OF part%s FOR VALUES IN (1); ",
		"CREATE FUNCTION f(text) RETURNS text LANGUAGE sql IMMUTABLE AS 'SELECT $1'; CREATE TABLE same_f (code text, CONSTRAINT same_f_x EXCLUDE (f(code) WITH =));"
	from += fmt.Sprintf(inc, " INCLUDE (x)") + "INSERT INTO p VALUES (1); INSERT INTO c VALUES (1); " + fmt.Sprintf(own, "", "") + fn
	to += fmt.Sprintf(inc, "") + fmt.Sprintf(own, ", CONSTRAINT part_u UNIQUE (id, v) DEFERRABLE", " (CONSTRAINT part_x EXCLUDE (v WITH =))") + fn
	from += "CREATE TABLE same (code text, during int4range, CONSTRAINT same_u UNIQUE (code), CONSTRAINT same_x EXCLUDE USING gist (during WITH &&)); CREATE TABLE same_ix (code text); CREATE UNIQUE INDEX same_ix_u ON same_ix (code);"
	to += "CREATE TABLE same (code text, during int4range, CONSTRAINT same_x EXCLUDE USING gist (during WITH &&)); CREATE UNIQUE INDEX same_u ON same (code); CREATE TABLE same_ix (code text, CONSTRAINT same_ix_u UNIQUE (code));"
	s := pgPair(t, from, to)
	defs := func(schema string) (out []string) {
		for _, r := range exec(t, s, `SELECT 'CON ' || c.relname || ' ' || CASE WHEN k.contype = 'p' THEN '' ELSE k.conname || ' ' END || pg_get_constraintdef(k.oid) FROM pg_constraint k JOIN pg_class c ON c.oid = k.conrelid
				WHERE c.relnamespace = '`+schema+`'::regnamespace AND c.relname NOT LIKE 'same%' AND k.contype IN ('p','u','x','f')
			UNION ALL SELECT 'IX ' || indexdef FROM pg_indexes WHERE schemaname = '`+schema+`' AND tablename NOT LIKE 'same%' ORDER BY 1`).Rows {
			out = append(out, strings.ReplaceAll(fmt.Sprint(r[0]), schema+".", ""))
		}
		return out
	}
	equal := func(when string, got, want []string) {
		t.Helper()
		for _, x := range got {
			if !slices.Contains(want, x) {
				t.Errorf("%s: %s", when, x)
			}
		}
		for _, x := range want {
			if !slices.Contains(got, x) {
				t.Errorf("%s, missing: %s", when, x)
			}
		}
	}
	goal := func() []db.TableDef { g := read(t, s, "diff_to"); Rebase(g, "diff_from"); return g }
	before, was := read(t, s, "diff_from"), defs("diff_from")
	m, err := PlanMigration(before, goal(), s.PlanTable, MigrationOptions{Dialect: "postgres", Drops: true})
	if err != nil || len(m.Left) > 0 {
		t.Fatal(err, m)
	}
	for _, st := range append(slices.Clone(m.Up), m.Down...) {
		if strings.Contains(st.Text, "same") {
			t.Errorf("whether a constraint stands before a unique index is not compared: %s", st.Text)
		}
	}
	for i, side := range [][]Step{m.Up, m.Down} {
		if err := s.Apply(context.Background(), statements(side)); err != nil {
			t.Fatalf("%v\n%s", err, m.Text(i == 1))
		}
		if i == 0 {
			equal("up", defs("diff_from"), defs("diff_to"))
			if d := diffText(t, s, read(t, s, "diff_from"), read(t, s, "diff_to")); d != "" {
				t.Errorf("still to do:\n%s", d)
			}
		}
	}
	equal("down", defs("diff_from"), was)
	if d := diffText(t, s, read(t, s, "diff_from"), before); d != "" {
		t.Errorf("down leaves:\n%s", d)
	}
}
