package mssql

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/guard"
	"manydb/internal/importer"
)

func TestIntegrationImportAndPinnedTransaction(t *testing.T) {
	s := open(t, nil)
	if _, err := s.Exec(ctx, "CREATE TABLE imp (id INT PRIMARY KEY, s NVARCHAR(5))", 0); err != nil {
		t.Fatal(err)
	}
	ref := db.ObjRef{Schema: "dbo", Name: "imp", Kind: db.KindTable}
	run := func(csv string) error {
		return importer.Run(ctx, s, strings.NewReader(csv), importer.Options{Source: "csv", Header: true, Table: ref, Batch: 2, Driver: config.MSSQL}, nil)
	}
	count := func(x db.Session) int64 {
		t.Helper()
		res, err := x.Exec(ctx, "SELECT COUNT(*) FROM imp WITH (READPAST)", 0)
		if err != nil {
			t.Fatal(err)
		}
		return res.Rows[0][0].(int64)
	}
	if err := run("id,s\n1,a\n2,b\n3,c\n"); err != nil || count(s) != 3 {
		t.Fatalf("%v, %d rows", err, count(s))
	}
	if err := run("id,s\n4,a\n5,b\n6,too long\n"); err == nil || count(s) != 3 {
		t.Fatalf("a failed import left something: %v, %d rows", err, count(s))
	}

	p, err := s.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, q := range []string{"BEGIN TRANSACTION", "DELETE FROM imp WHERE id = 1"} {
		if _, err := p.Exec(ctx, q, 0); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// a grid save inside the user's transaction, one that works and one that fails half way
	if err := p.Apply(ctx, []db.Statement{{Text: "UPDATE imp SET s = 'x' WHERE id = 2"}, {Text: "DELETE FROM imp WHERE id = 3"}}); err != nil {
		t.Error(err)
	}
	if err := p.Apply(ctx, []db.Statement{{Text: "INSERT INTO imp VALUES (9, 'n')"}, {Text: "INSERT INTO imp VALUES (9, 'n')"}}); err == nil {
		t.Error("the duplicate went through")
	}
	if n := count(p); n != 1 {
		t.Errorf("%d rows inside", n)
	}
	if _, err := p.Exec(ctx, "ROLLBACK", 0); err != nil || count(s) != 3 {
		t.Errorf("%v, %d rows after ROLLBACK", err, count(s))
	}
}

// Every statement of a script reaches the server as it is written, and the tab knows whether a transaction is open.
func TestIntegrationScriptsAreSent(t *testing.T) {
	s := open(t, nil)
	for _, c := range []struct {
		script, want string
		open         bool
	}{
		{"BEGIN TRANSACTION\nUPDATE acc SET v = v - 1 WHERE id = 1\nUPDATE acc SET v = v + 1 WHERE id = 2\nCOMMIT", "0,1", false},
		{"BEGIN TRANSACTION\nUPDATE acc SET v = 7", "1,0", true}, // closing the tab takes it back
		{"BEGIN TRAN;\nUPDATE acc SET v = 7 WHERE id = 1;\nIF @@ROWCOUNT > 50\nBEGIN\n  PRINT 'too many'\nEND;\nROLLBACK;", "1,0", false},
		{"BEGIN TRAN t1;\nUPDATE acc SET v = 7;\nROLLBACK TRAN t1;\nUPDATE acc SET v = 5 WHERE id = 2;", "1,5", false},
		{"BEGIN TRAN;\nBEGIN TRAN;\nUPDATE acc SET v = 7;\nCOMMIT;\nROLLBACK;", "1,0", false}, // the inner COMMIT ends nothing
		{"BEGIN\n  UPDATE acc SET v = 3 WHERE id = 1\nEND", "3,0", false},
		{"IF 1 = 1\nBEGIN\n  UPDATE acc SET v = 3 WHERE id = 1\nEND", "3,0", false},
		{"BEGIN TRY\n  UPDATE acc SET v = 3\n  SELECT 1 / 0\nEND TRY\nBEGIN CATCH\n  UPDATE acc SET v = 4 WHERE id = 1\nEND CATCH", "4,3", false},
		{"BEGIN TRAN;\nUPDATE acc SET v = 7;\nSAVE TRAN a;\nUPDATE acc SET v = 8;\nROLLBACK TRAN a;\nCOMMIT;", "7,7", false},
		{"IF 1 = 1 BEGIN TRANSACTION\nUPDATE acc SET v = 7", "1,0", true},
	} {
		for _, q := range []string{"DROP TABLE IF EXISTS acc", "CREATE TABLE acc (id INT PRIMARY KEY, v INT)", "INSERT INTO acc VALUES (1, 1), (2, 0)"} {
			if _, err := s.Exec(ctx, q, 0); err != nil {
				t.Fatal(err)
			}
		}
		p, err := s.(db.Pinner).Pin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range db.Split("mssql", c.script) {
			if _, err := p.Exec(ctx, st.Text, 0); err != nil {
				t.Errorf("%q: %s: %v", c.script, st.Text, err)
			}
		}
		if got := p.(db.TxReporter).InTx(); got != c.open {
			t.Errorf("%q: transaction open %v, want %v", c.script, got, c.open)
		}
		p.Close()
		res, err := s.Exec(ctx, "SELECT STRING_AGG(CAST(v AS VARCHAR(9)), ',') WITHIN GROUP (ORDER BY id) FROM acc", 0)
		if err != nil || res.Rows[0][0] != c.want {
			t.Errorf("%q left %v (%v), want %s", c.script, res, err, c.want)
		}
	}
	p, err := s.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	for _, q := range []string{"END", "BEGIN", "BEGIN ATOMIC SELECT 1 END", "COMMIT", "BEGIN TRANSACTION UPDATE nosuch SET a = 1"} {
		if _, err := p.Exec(ctx, q, 0); err == nil {
			t.Errorf("%q was answered as if it had run", q)
		}
	}
	// the splitter cuts a block at the ; inside it: the server refuses the pieces, and the END is no COMMIT
	if _, err := s.Exec(ctx, "UPDATE acc SET v = 1", 0); err != nil {
		t.Fatal(err)
	}
	for _, st := range db.Split("mssql", "BEGIN TRAN;\nUPDATE acc SET v = 7;\nIF @@ROWCOUNT > 50\nBEGIN\n  PRINT 'too many';\nEND;\nROLLBACK;") {
		p.Exec(ctx, st.Text, 0)
	}
	if res, err := s.Exec(ctx, "SELECT COUNT(*) FROM acc WHERE v = 1", 0); err != nil || res.Rows[0][0] != int64(2) || p.(db.TxReporter).InTx() {
		t.Errorf("%v %v", res, err)
	}
	// a failed save that costs the user the whole transaction says so
	for _, q := range []string{"IF @@TRANCOUNT > 0 ROLLBACK", "SET XACT_ABORT ON", "BEGIN TRANSACTION"} {
		if _, err := p.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Apply(ctx, []db.Statement{{Text: "INSERT INTO acc VALUES (1, 1)"}, {Text: "DELETE FROM acc"}}); err == nil || !strings.Contains(err.Error(), "open on this connection is lost") {
		t.Errorf("%v", err)
	}
}

func TestIntegrationBatchInTheAuditLog(t *testing.T) {
	s := open(t, nil)
	log := &guard.Log{Path: filepath.Join(t.TempDir(), "audit.log")}
	g, err := guard.Wrap(s, config.Connection{Name: "t", Driver: config.MSSQL}, guard.Options{Audit: log})
	if err != nil {
		t.Fatal(err)
	}
	p, err := g.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	p.Exec(ctx, "BEGIN TRANSACTION\nUPDATE nosuch SET a = 1\nCOMMIT", 0)
	p.Close()
	if b, err := os.ReadFile(log.Path); err != nil || !strings.Contains(string(b), "nosuch") || !strings.Contains(string(b), "Invalid object name") {
		t.Errorf("a batch that failed must not look as if it had run: %s %v", b, err)
	}
}
