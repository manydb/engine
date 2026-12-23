package oracle

import (
	"context"
	"strings"
	"testing"
	"time"

	"manydb/internal/db"
)

// A CALL outside a transaction is committed when it ends, like DML and blocks. Inside one it waits for the COMMIT.
func TestIntegrationCallCommits(t *testing.T) {
	s, other := open(t, nil), open(t, nil) // two sessions; the second one seeds the tables again
	drop := func() {
		s.Exec(ctx, "DROP PROCEDURE manydb_call", 0)
		s.Exec(ctx, "DROP TABLE manydb_called PURGE", 0)
	}
	drop()
	t.Cleanup(drop)
	for _, st := range []string{
		"CREATE TABLE manydb_called (n NUMBER, CONSTRAINT manydb_called_max CHECK (n < 100) DEFERRABLE INITIALLY DEFERRED)",
		"INSERT INTO manydb_called VALUES (0)",
		"CREATE OR REPLACE PROCEDURE manydb_call(d NUMBER) AS BEGIN UPDATE manydb_called SET n = n + d; IF d < 0 THEN RAISE_APPLICATION_ERROR(-20001, 'negative'); END IF; END;",
	} {
		if _, err := s.Exec(ctx, st, 0); err != nil {
			t.Fatal(err)
		}
	}
	pin, err := s.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pin.Close()
	call := func(s db.Session, stmt string) error { // one that waits for a lock must not hang the test
		short, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		_, err := s.Exec(short, stmt, 0)
		return err
	}
	seen := func(when string, want int64) {
		t.Helper()
		if res, err := other.Exec(ctx, "SELECT n FROM manydb_called", 0); err != nil || res.Rows[0][0] != want {
			t.Errorf("%s the others see %+v %v, want %d", when, res, err, want)
		}
	}
	for i, x := range []db.Session{s, other, pin} { // the next one does not wait for the one before
		if err := call(x, "/* n */ call manydb_call(1)"); err != nil {
			t.Fatalf("CALL %d: %v", i, err)
		}
		seen("after a CALL", int64(i+1))
	}
	// a CALL that fails changes nothing and blocks nobody
	if err := call(s, "CALL manydb_call(-5)"); err == nil || !strings.Contains(err.Error(), "negative") {
		t.Errorf("%v", err)
	}
	seen("after a failed CALL", 3)
	if err := call(other, "CALL manydb_call(1)"); err != nil {
		t.Errorf("a failed CALL left a lock: %v", err)
	}
	// nor does one whose COMMIT the server refuses
	if err := call(s, "CALL manydb_call(100)"); err == nil || !strings.Contains(err.Error(), "ORA-02290") || db.OutcomeUnknown(err) {
		t.Errorf("a refused commit: %v", err)
	}
	seen("after a refused commit", 4)
	// in a transaction it is taken back, or committed, with the rest
	for _, st := range []struct {
		stmt string
		want int64
	}{{"BEGIN", 4}, {"CALL manydb_call(1)", 4}, {"ROLLBACK", 4}, {"BEGIN", 4}, {"CALL manydb_call(1)", 4}, {"COMMIT", 5}, {"CALL manydb_call(1)", 6}} {
		if err := call(pin, st.stmt); err != nil {
			t.Fatalf("%s: %v", st.stmt, err)
		}
		seen("after "+st.stmt, st.want)
	}
	// a batch of statements is one transaction
	if err := s.Apply(ctx, []db.Statement{{Text: "CALL manydb_call(1)"}, {Text: "UPDATE manydb_called SET n = 'x'"}}); err == nil {
		t.Error("the batch should fail")
	}
	seen("after a failed batch", 6)
}
