package mssql

import (
	"database/sql"
	"fmt"
	"reflect"
	"testing"

	gomssql "github.com/microsoft/go-mssqldb"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// openTx reads a private field of the driver: an update that moves it must fail here, not say "no transaction" for ever.
func TestTransactionField(t *testing.T) {
	f, ok := reflect.TypeFor[gomssql.Conn]().FieldByName("sess")
	if !ok || f.Type.Kind() != reflect.Pointer {
		t.Fatal("no sess in the driver's connection")
	}
	if f, ok = f.Type.Elem().FieldByName("tranid"); !ok || f.Type.Kind() != reflect.Uint64 {
		t.Fatal("no tranid in the driver's session")
	}
	if _, ok := transactionID("no connection"); ok {
		t.Error("read a transaction out of a string")
	}
}

// What a statement leaves in @@ROWCOUNT, @@ERROR, SCOPE_IDENTITY() and @@IDENTITY reaches the user's next statement of a
// pinned tab as it does on a bare connection.
func TestIntegrationGlobalsReachTheNextStatement(t *testing.T) {
	s := open(t, nil)
	pool := sqlbase.Base(s).B.(*sqlbase.SQLBackend).DB
	setup := func() {
		t.Helper()
		for _, q := range []string{"DROP TABLE IF EXISTS glob", "DROP TABLE IF EXISTS glob_log", "CREATE TABLE glob (id INT IDENTITY PRIMARY KEY, v INT CHECK (v < 1000))", "CREATE TABLE glob_log (id INT IDENTITY(500, 1), v INT)",
			"CREATE TRIGGER glob_t ON glob AFTER INSERT AS INSERT INTO glob_log SELECT v FROM inserted"} { // sets SCOPE_IDENTITY() and @@IDENTITY apart
			if _, err := s.Exec(ctx, q, 0); err != nil {
				t.Fatal(err)
			}
		}
	}
	defer s.Exec(ctx, "DROP TABLE IF EXISTS glob, glob_log", 0)
	const read = "SELECT @@ROWCOUNT, @@ERROR, SCOPE_IDENTITY(), @@IDENTITY, @@TRANCOUNT"
	stmts := []string{"INSERT INTO glob (v) VALUES (1), (2), (3)", "UPDATE glob SET v = v + 1 WHERE id < 3", "INSERT INTO glob (v) VALUES (5000)", "SELECT 1 / 0", "SELECT * FROM glob", "DELETE FROM glob", "IF 1 = 1 PRINT 'x'"}
	for _, begin := range []string{"", "BEGIN TRANSACTION"} {
		var want, got []string
		setup()
		c, err := pool.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if begin != "" {
			c.ExecContext(ctx, begin)
		}
		for _, q := range stmts {
			if rows, err := c.QueryContext(ctx, q); err == nil {
				for rows.Next() {
				}
				rows.Close()
			}
			var n, e, tran int
			var scope, last sql.NullInt64
			if err := c.QueryRowContext(ctx, read).Scan(&n, &e, &scope, &last, &tran); err != nil {
				t.Fatal(err)
			}
			want = append(want, fmt.Sprint(n, e, scope.Int64, last.Int64, tran))
		}
		c.ExecContext(ctx, "IF @@TRANCOUNT > 0 ROLLBACK")
		c.Close()

		setup()
		p, err := s.(db.Pinner).Pin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if begin != "" {
			if _, err := p.Exec(ctx, begin, 0); err != nil {
				t.Fatal(err)
			}
		}
		for i, q := range stmts {
			p.Exec(ctx, q, 0)
			p.(db.TxReporter).InTx()
			res, err := p.Exec(ctx, read, 0)
			if err != nil {
				t.Fatal(err)
			}
			got = append(got, fmt.Sprintf("%v %v %v %v %v", res.Rows[0]...))
			if got[i] != want[i] {
				t.Errorf("%s %s: %s, on a bare connection %s", begin, q, got[i], want[i])
			}
			if p.(db.TxReporter).InTx() != (begin != "") {
				t.Errorf("%s %s: wrong transaction state", begin, q)
			}
		}
		t.Logf("%q: %q", begin, got)
		p.Close()
	}
}

func TestIntegrationScriptDecidesByRowCount(t *testing.T) {
	s := open(t, nil)
	defer s.Exec(ctx, "DROP TABLE IF EXISTS guarded", 0)
	for where, want := range map[string]int64{"": 0, " WHERE id = 1": 1} {
		for _, q := range []string{"DROP TABLE IF EXISTS guarded", "CREATE TABLE guarded (id INT, v VARCHAR(9))", "INSERT INTO guarded VALUES (1, 'a'), (2, 'b'), (3, 'c')"} {
			if _, err := s.Exec(ctx, q, 0); err != nil {
				t.Fatal(err)
			}
		}
		p, err := s.(db.Pinner).Pin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, st := range db.Split("mssql", "BEGIN TRAN;\nUPDATE guarded SET v = 'x'"+where+";\nIF @@ROWCOUNT <> 1 ROLLBACK ELSE COMMIT;") {
			if _, err := p.Exec(ctx, st.Text, 0); err != nil {
				t.Error(err)
			}
		}
		if p.(db.TxReporter).InTx() {
			t.Error("still in a transaction")
		}
		p.Close()
		if res, err := s.Exec(ctx, "SELECT COUNT(*) FROM guarded WHERE v = 'x'", 0); err != nil || res.Rows[0][0] != want {
			t.Errorf("UPDATE%s: %v %v, want %d", where, res, err, want)
		}
	}
}
