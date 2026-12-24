package oracle

import (
	"context"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/importer"
)

func count(t *testing.T, s db.Session, table string) any {
	t.Helper()
	res, err := s.Exec(ctx, "SELECT COUNT(*) FROM "+table, 0)
	if err != nil {
		t.Fatal(err)
	}
	return res.Rows[0][0]
}

func TestIntegrationImport(t *testing.T) {
	s := open(t, nil)
	run := func(csv string, o importer.Options) error {
		o.Source, o.Header, o.Driver, o.Batch = "csv", true, config.Oracle, 2
		return importer.Run(ctx, s, strings.NewReader(csv), o, nil)
	}
	ref := db.ObjRef{Schema: s.CurrentSchema(), Name: "STUFF", Kind: db.KindTable}
	if err := run("ID,NAME\n1,a\n2,b\n3,c\n", importer.Options{Table: ref, CreateTable: true}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, s, "stuff"); n != int64(3) {
		t.Errorf("%v rows", n)
	}
	// a file is imported as a whole or not at all, also when a later batch fails
	if err := run("ID,NAME\n4,d\n5,e\n6,"+strings.Repeat("x", 4001)+"\n", importer.Options{Table: ref}); err == nil || !strings.Contains(err.Error(), "no rows were imported") {
		t.Errorf("%v", err)
	}
	if n := count(t, s, "stuff"); n != int64(3) {
		t.Errorf("%v rows after a failed import", n)
	}
}

func TestIntegrationPinnedTransaction(t *testing.T) {
	s := open(t, nil)
	one(t, s, "NUMBER", "1")
	p, err := s.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	do := func(q string) {
		t.Helper()
		if _, err := p.Exec(ctx, q, 0); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	do("BEGIN")
	do("INSERT INTO stuff VALUES (2, 'x')")
	ins := db.Statement{Text: "INSERT INTO stuff VALUES (3, 'y')"}
	if err := p.Apply(ctx, []db.Statement{ins, {Text: "INSERT INTO nosuch VALUES (1)"}}); err == nil {
		t.Error("the bad batch went through")
	}
	if count(t, s, "stuff") != int64(1) || count(t, p, "stuff") != int64(2) {
		t.Errorf("outside %v, inside %v", count(t, s, "stuff"), count(t, p, "stuff"))
	}
	do("ROLLBACK")
	if n := count(t, p, "stuff"); n != int64(1) {
		t.Errorf("%v rows after ROLLBACK", n)
	}
	do("BEGIN")
	do("INSERT INTO stuff VALUES (2, 'x')")
	do("COMMIT")
	if n := count(t, s, "stuff"); n != int64(2) {
		t.Errorf("%v rows after COMMIT", n)
	}
}

// Every statement of a script reaches the server: nothing is answered for its first words.
func TestIntegrationScriptsAreSent(t *testing.T) {
	s := open(t, nil)
	for _, c := range []struct{ script, want string }{
		{"BEGIN;\nUPDATE stuff SET v = 'new';\nCOMMIT;", "new"},
		{"BEGIN;\nUPDATE stuff SET v = 'new';\nROLLBACK;", "old"},
		{"BEGIN\n  UPDATE stuff SET v = 'new';\nEND;\n/", "new"},
		{"BEGIN\n  IF 1 = 1 THEN\n    BEGIN UPDATE stuff SET v = 'new'; COMMIT; END;\n  END IF;\nEND;\n/\nROLLBACK;", "new"},
		{"BEGIN;\nBEGIN UPDATE stuff SET v = 'new'; END;\n/\nROLLBACK;", "old"},
		{"DECLARE n NUMBER := 1; BEGIN UPDATE stuff SET v = 'new' WHERE k = n; END;\n/", "new"},
	} {
		one(t, s, "NUMBER", "1")
		p, err := s.(db.Pinner).Pin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range db.Split("oracle", c.script) {
			if _, err := p.Exec(ctx, st.Text, 0); err != nil {
				t.Errorf("%q: %s: %v", c.script, st.Text, err)
			}
		}
		p.Close()
		if res, err := s.Exec(ctx, "SELECT v FROM stuff", 0); err != nil || res.Rows[0][0] != c.want {
			t.Errorf("%q left %v (%v), want %s", c.script, res, err, c.want)
		}
	}
	// what is not a transaction verb is the server's to judge
	p, err := s.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, q := range []string{"END;", "BEGIN UPDATE stuff SET v = 'x' COMMIT", "BEGIN ATOMIC SELECT 1; END;"} {
		if _, err := p.Exec(ctx, q, 0); err == nil {
			t.Errorf("%q was answered as if it had run", q)
		}
	}
}

// The server needs about as long to undo a cancelled statement as it ran. The user's transaction outlives that.
func TestIntegrationCancelKeepsTheTransaction(t *testing.T) {
	s := open(t, nil)
	defer func(d time.Duration) { cancelGrace = d }(cancelGrace)
	cancelGrace = 100 * time.Millisecond
	one(t, s, "NUMBER", "1")
	defer s.Exec(ctx, "DROP TABLE things PURGE", 0)
	if _, err := s.Exec(ctx, "CREATE TABLE things AS SELECT LEVEL AS id, RPAD('x', 200, 'x') AS pad FROM dual CONNECT BY LEVEL <= 500000", 0); err != nil {
		t.Fatal(err)
	}
	p, err := s.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, q := range []string{"BEGIN", "UPDATE stuff SET v = 'mine'"} {
		if _, err := p.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	short, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := p.Exec(short, "UPDATE things SET pad = RPAD('y', 200, 'y')", 0); err == nil {
		t.Skip("the statement was done before the cancel")
	}
	t.Logf("answered %v after the cancel", time.Since(start)-1500*time.Millisecond)
	if res, err := p.Exec(ctx, "SELECT v FROM stuff", 0); err != nil || res.Rows[0][0] != "mine" {
		t.Errorf("the earlier change of the transaction: %+v %v", res, err)
	}
	if _, err := p.Exec(ctx, "COMMIT", 0); err != nil {
		t.Error(err)
	}
	if res, err := s.Exec(ctx, "SELECT v FROM stuff", 0); err != nil || res.Rows[0][0] != "mine" {
		t.Errorf("after COMMIT: %+v %v", res, err)
	}
}

// A result the driver cannot read costs an open transaction, which the message says, and leaves the tab usable enough to end.
func TestIntegrationPanicInsideATransaction(t *testing.T) {
	s := open(t, nil)
	defer s.Exec(ctx, "DROP TYPE manydb_ty", 0)
	if _, err := s.Exec(ctx, "CREATE OR REPLACE TYPE manydb_ty AS OBJECT (a NUMBER, b VARCHAR2(5))", 0); err != nil {
		t.Fatal(err)
	}
	for _, last := range []string{"ROLLBACK", "COMMIT", ""} {
		one(t, s, "NUMBER", "1")
		p, err := s.(db.Pinner).Pin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range []string{"BEGIN", "UPDATE stuff SET v = 'mine'"} {
			if _, err := p.Exec(ctx, q, 0); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := p.Exec(ctx, "SELECT CURSOR(SELECT manydb_ty(1, 'x') FROM dual) FROM dual", 0); err == nil || !strings.Contains(err.Error(), "rolled the open transaction back") {
			t.Errorf("%v", err)
		}
		end := make(chan error, 1)
		go func() {
			var err error
			if last != "" {
				_, err = p.Exec(ctx, last, 0)
			}
			p.Close()
			end <- err
		}()
		select {
		case err := <-end:
			if last == "COMMIT" && err == nil {
				t.Error("COMMIT said it worked")
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("%q or closing the tab hangs", last)
		}
		// the server lets go of the row: nothing of the transaction is left
		w, cancel := context.WithTimeout(ctx, 10*time.Second)
		if _, err := s.Exec(w, "UPDATE stuff SET v = 'next' WHERE v = 'old'", 0); err != nil {
			t.Errorf("after %q: %v", last, err)
		}
		cancel()
		if res, err := s.Exec(ctx, "SELECT v FROM stuff", 0); err != nil || res.Rows[0][0] != "next" {
			t.Errorf("after %q: %+v %v", last, res, err)
		}
	}
}
