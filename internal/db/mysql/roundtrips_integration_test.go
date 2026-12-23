package mysql

import (
	"context"
	"strconv"
	"testing"

	"manydb/internal/db"
)

// A batch of an import costs its INSERTs and two savepoint statements, not a question or an answer thrown away for each.
func TestIntegrationBatchRoundTrips(t *testing.T) {
	s := open(t)
	ctx := context.Background()
	name := tempTable(t, s)
	exec(t, s, "CREATE TABLE "+q(name)+" (id INT PRIMARY KEY, v VARCHAR(20), b BIT(8))")
	pin, err := s.Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	run := func(stmt string) *db.Result {
		t.Helper()
		r, err := pin.Exec(ctx, stmt, 0)
		if err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
		return r
	}
	sent := func() int {
		t.Helper()
		n, _ := strconv.Atoi(db.FormatValue(run("SHOW SESSION STATUS LIKE 'Questions'").Rows[0][1]))
		return n
	}
	insert := func(id int) {
		t.Helper()
		stmts, err := pin.Plan([]db.Change{{Kind: db.Insert, ObjRef: ref(name), Set: []db.KeyVal{{Col: "id", Val: strconv.Itoa(id)}, {Col: "v", Val: "x"}, {Col: "b", Val: "5"}}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := pin.Apply(ctx, stmts); err != nil {
			t.Fatal(err)
		}
	}
	batch := func(id int) {
		t.Helper()
		run("SAVEPOINT manydb_import")
		insert(id)
		run("RELEASE SAVEPOINT manydb_import")
	}
	run("BEGIN")
	batch(1)
	before := sent()
	for i := range 5 {
		batch(2 + i)
	}
	if n := sent() - before - 1; n != 15 {
		t.Errorf("5 batches of one INSERT took %d statements, want 15", n)
	}
	if r := run("INSERT INTO " + q(name) + " (id) VALUES (100), (101)"); r.Affected != 2 {
		t.Errorf("affected %d", r.Affected)
	}
	if r := run("ROLLBACK"); r.Affected != 0 || r.Message != "0 rows affected" {
		t.Errorf("%+v", r)
	}
	// what the session knows of the columns ends with a change of the table: '5' for a bit column is the number 5, for a text column the text
	run("BEGIN")
	insert(1)
	run("DELETE FROM " + q(name))
	run("ALTER TABLE " + q(name) + " MODIFY v BIT(8), MODIFY b VARCHAR(20)")
	run("BEGIN")
	stmts, err := pin.Plan([]db.Change{{Kind: db.Insert, ObjRef: ref(name), Set: []db.KeyVal{{Col: "id", Val: "7"}, {Col: "v", Val: "5"}, {Col: "b", Val: "b"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := pin.Apply(ctx, stmts); err != nil {
		t.Fatal(err)
	}
	if r := run("SELECT v + 0, b FROM " + q(name)); db.FormatValue(r.Rows[0][0]) != "5" || db.FormatValue(r.Rows[0][1]) != "b" {
		t.Errorf("after ALTER TABLE: %v", r.Rows)
	}
	run("ROLLBACK")
}
