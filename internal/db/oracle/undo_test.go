package oracle

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/sijms/go-ora/v2/network"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// refuser is a server that takes every statement but those with one of its texts, and keeps the ones it took.
type refuser struct {
	refuse []string
	err    error
	took   []string
}

func (r *refuser) Connect(context.Context) (driver.Conn, error) { return r, nil }
func (r *refuser) Driver() driver.Driver                        { return nil }
func (r *refuser) Prepare(string) (driver.Stmt, error)          { return nil, errors.New("not used") }
func (r *refuser) Close() error                                 { return nil }
func (r *refuser) Begin() (driver.Tx, error)                    { return nil, errors.New("not used") }
func (r *refuser) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return nil, io.EOF
}
func (r *refuser) ExecContext(_ context.Context, text string, _ []driver.NamedValue) (driver.Result, error) {
	for _, t := range r.refuse {
		if strings.Contains(text, t) {
			return nil, r.err
		}
	}
	r.took = append(r.took, text)
	return driver.RowsAffected(0), nil
}

// Oracle commits each ALTER: a key or an index that the server refuses must not cost the table the one it was to replace.
func TestRefusedKeyPutsTheOldOneBack(t *testing.T) {
	old := &db.TableDef{Schema: "S", Name: "F", Columns: []db.Column{{Name: "ID", OrigName: "ID", Type: "NUMBER"}, {Name: "PID", OrigName: "PID", Type: "NUMBER", Nullable: true}}, PrimaryKey: []string{"ID"},
		Indexes:     []db.Index{{Name: "F_PK", Columns: []string{"ID"}, Primary: true, Unique: true}, {Name: "IX", Columns: []string{"PID"}}},
		ForeignKeys: []db.ForeignKey{{Name: "K", Columns: []string{"PID"}, RefSchema: "S", RefTable: "P", RefColumns: []string{"ID"}, OnDelete: "CASCADE"}}}
	next := func() *db.TableDef {
		n := *old
		n.Columns = append([]db.Column(nil), old.Columns...)
		n.Columns[1].Name = "PARENT"
		n.PrimaryKey = []string{"ID", "PARENT"}
		n.Indexes = []db.Index{old.Indexes[0], {Name: "IX", Columns: []string{"PARENT"}, Unique: true}}
		n.ForeignKeys = []db.ForeignKey{{Name: "K", Columns: []string{"PARENT"}, RefSchema: "S", RefTable: "O", RefColumns: []string{"ID"}}}
		return &n
	}
	no := &network.OracleError{ErrCode: 2298, ErrMsg: "ORA-02298: parent keys not found"}
	run := func(r *refuser, n *db.TableDef) ([]db.Statement, error) {
		pool := sql.OpenDB(r)
		defer pool.Close()
		s := sqlbase.Open(engine, config.Connection{}, sqlbase.NewSQL(pool, sqlbase.SQLOptions{Dialect: "oracle", Answered: answered}), "", "", "S")
		st, err := s.PlanTable(old, n)
		if err != nil {
			t.Fatal(err)
		}
		err = s.Apply(context.Background(), st)
		if err != nil && db.MayBePartial(s, st, err) != !strings.Contains(err.Error(), "nothing was changed") {
			t.Errorf("partial or not: %v", err)
		}
		return st, err
	}
	const tb = `ALTER TABLE "S"."F" `
	r := &refuser{refuse: []string{`"O"`}, err: no}
	st, err := run(r, next())
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("%v", err)
	}
	want := []string{tb + `DROP CONSTRAINT "K"`, tb + "DROP PRIMARY KEY", `DROP INDEX "S"."IX"`, tb + `RENAME COLUMN "PID" TO "PARENT"`, tb + `ADD PRIMARY KEY ("ID", "PARENT")`, `CREATE UNIQUE INDEX "IX" ON "S"."F" ("PARENT")`,
		`DROP INDEX "S"."IX"`, tb + "DROP PRIMARY KEY", tb + `RENAME COLUMN "PARENT" TO "PID"`, `CREATE INDEX "IX" ON "S"."F" ("PID")`, tb + `ADD CONSTRAINT "F_PK" PRIMARY KEY ("ID")`,
		tb + `ADD CONSTRAINT "K" FOREIGN KEY ("PID") REFERENCES "S"."P" ("ID") ON DELETE CASCADE`}
	if got := strings.Join(r.took, "\n"); got != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", got, strings.Join(want, "\n"))
	}

	// what stays is counted, and what could not be put back is written down
	n := next()
	n.Columns = append(n.Columns, db.Column{Name: "X", Type: "NUMBER", Nullable: true})
	r = &refuser{refuse: []string{`"O"`, `"P"`}, err: no}
	st, err = run(r, n)
	if err == nil || !strings.Contains(err.Error(), "2 of 8 statements were already applied and stay applied; 5 more taken back; to undo them, run:\n"+st[0].Undo+";  -- ") {
		t.Errorf("%v", err)
	}
	// no answer: nothing more is sent
	r = &refuser{refuse: []string{`"O"`}, err: errors.New("connection reset")}
	if st, err = run(r, next()); err == nil || len(r.took) != 6 || !strings.Contains(err.Error(), st[0].Undo) {
		t.Errorf("%v\n%s", err, strings.Join(r.took, "\n"))
	}
}
