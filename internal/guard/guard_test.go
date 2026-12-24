package guard

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

var ctx = context.Background()

// stub is a minimal engine: it records what reached it and answers a fixed result.
type stub struct {
	db.Session // nil: the methods a test does not override panic, which is what an unexpected call should do
	caps       db.Capabilities
	execs      []string
	applied    [][]db.Statement
	res        *db.Result
	err        error
}

func (s *stub) Caps() db.Capabilities   { return s.caps }
func (s *stub) CurrentDatabase() string { return "shop" }
func (s *stub) Close() error            { return nil }
func (s *stub) clone() *db.Result {
	if s.res == nil {
		return nil
	}
	c := *s.res
	c.Rows = make([][]any, len(s.res.Rows))
	for i, r := range s.res.Rows {
		c.Rows[i] = append([]any(nil), r...)
	}
	c.Docs = append([]string(nil), s.res.Docs...)
	return &c
}
func (s *stub) Exec(_ context.Context, stmt string, _ int) (*db.Result, error) {
	s.execs = append(s.execs, stmt)
	return s.clone(), s.err
}
func (s *stub) Rows(context.Context, db.RowQuery) (*db.Result, error) { return s.clone(), s.err }
func (s *stub) Plan(c []db.Change) ([]db.Statement, error)            { return db.PlanSQL(db.PG, c) }
func (s *stub) Apply(_ context.Context, st []db.Statement) error {
	s.applied = append(s.applied, st)
	return s.err
}

type pinStub struct{ *stub }

func (p pinStub) Pin(context.Context) (db.Session, error) { return txStub(p), nil }

type txStub struct{ *stub }

func (txStub) InTx() bool { return true }

type fullStub struct{ pinStub }

func (fullStub) SetSchema(context.Context, string) error            { return nil }
func (fullStub) Users(context.Context) ([]db.User, error)           { return []db.User{{Name: "u"}}, nil }
func (fullStub) PlanUser(db.UserChange) ([]db.Statement, error)     { return nil, nil }
func (fullStub) BackupLocationHint() string                         { return "hint" }
func (fullStub) PlanBackup(string, string) ([]db.Statement, error)  { return nil, nil }
func (fullStub) PlanRestore(_, _, _ string) ([]db.Statement, error) { return nil, nil }
func (fullStub) Processes(context.Context) ([]db.ProcessInfo, error) {
	return []db.ProcessInfo{{ID: "1", Query: "SELECT email FROM users WHERE email = 'a@b.c'"}, {ID: "2"}}, nil
}
func (fullStub) ObjectTotal(context.Context) (int64, error) { return 7, nil }
func (fullStub) FindObjects(_ context.Context, text string, _ int) (db.FoundObjects, error) {
	return db.FoundObjects{Objects: []db.Object{{ObjRef: db.ObjRef{Name: text}}}, More: true}, nil
}
func (fullStub) Kill(context.Context, string) error { return nil }

func pgStub() *stub { return &stub{caps: db.Capabilities{Dialect: "postgres", Editor: "sql"}} }

func people() *db.Result {
	return &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "id"}, {Name: "Email"}, {Name: "name"}, {Name: "api_token"}},
		Rows: [][]any{{int64(1), "ann@x.io", "Ann", "tok1"}, {int64(2), nil, "Bob", ""}}}
}

func TestParseRules(t *testing.T) {
	r, err := ParseRules([]string{" email ", "users.token", "hr.staff.salary", "*.secret_*", "", "a?c"})
	if err != nil || len(r) != 5 {
		t.Fatalf("%+v %v", r, err)
	}
	if r[0] != (Rule{"*", "*", "email"}) || r[1] != (Rule{"*", "users", "token"}) || r[2] != (Rule{"hr", "staff", "salary"}) {
		t.Errorf("%+v", r)
	}
	for _, bad := range []string{"a.b.c.d", "a..b", ".a", "a.", "[oops", "t.[a-"} {
		if _, err := ParseRules([]string{bad}); err == nil {
			t.Errorf("%q accepted", bad)
		}
		if err := (config.Connection{Name: "c", Driver: config.Postgres, Mask: []string{bad}}).Validate(); err == nil {
			t.Errorf("the connection file accepted mask %q", bad)
		}
	}
	if err := (config.Connection{Name: "c", Driver: config.Postgres, Mask: []string{"email", "users.*", "s.t.c"}}).Validate(); err != nil {
		t.Errorf("valid masks refused: %v", err)
	}
}

func TestHides(t *testing.T) {
	rules, _ := ParseRules([]string{"email", "users.token", "hr.staff.salary", "*.secret_*"})
	for _, c := range []struct {
		schema, table, col string
		known, want        bool
	}{
		{"", "orders", "email", true, true}, {"", "orders", "EMAIL", true, true}, {"", "orders", "email2", true, false},
		{"", "users", "token", true, true}, {"", "USERS", "Token", true, true}, {"", "orders", "token", true, false},
		{"hr", "staff", "salary", true, true}, {"pay", "staff", "salary", true, false}, {"", "staff", "salary", true, true},
		{"", "x", "secret_key", true, true}, {"", "x", "secret", true, false},
		// a free statement: the table is not known, so a table-scoped rule hides the column wherever it comes from
		{"", "", "token", false, true}, {"", "", "salary", false, true}, {"", "", "name", false, false},
	} {
		if got := hides(rules, c.schema, c.table, c.col, c.known); got != c.want {
			t.Errorf("hides(%q,%q,%q,known=%v) = %v", c.schema, c.table, c.col, c.known, got)
		}
	}
}

func TestMaskRowsExecAndDocs(t *testing.T) {
	st := pgStub()
	st.res = people()
	s, err := Wrap(st, config.Connection{Name: "c", Mask: []string{"email", "users.api_token"}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "users"}})
	if r.Rows[0][1] != Masked || r.Rows[0][3] != Masked || r.Rows[0][2] != "Ann" || r.Rows[0][0] != int64(1) {
		t.Errorf("row %v", r.Rows[0])
	}
	if r.Rows[1][1] != nil || r.Rows[1][3] != Masked {
		t.Errorf("NULL stays NULL, an empty string is still a value: %v", r.Rows[1])
	}
	if st.res.Rows[0][1] != "ann@x.io" {
		t.Error("the driver's own result was modified")
	}
	r, _ = s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "orders"}})
	if r.Rows[0][1] != Masked || r.Rows[0][3] != "tok1" {
		t.Errorf("users.api_token does not apply to orders: %v", r.Rows[0])
	}
	// statements: a single-table SELECT is matched by its table, anything else by column name alone
	r, _ = s.Exec(ctx, "SELECT * FROM orders", 0)
	if r.Rows[0][1] != Masked || r.Rows[0][3] != "tok1" {
		t.Errorf("plain select from orders: %v", r.Rows[0])
	}
	r, _ = s.Exec(ctx, "SELECT * FROM orders o JOIN users u ON u.id = o.user_id", 0)
	if r.Rows[0][3] != Masked {
		t.Errorf("a join hides the column whatever table a rule names: %v", r.Rows[0])
	}
	st.res = &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "doc"}}, Rows: [][]any{{"x"}},
		Docs: []string{`{"_id":1,"email":"a@b.c","nested":{"Email":"n@b.c","keep":[{"email":null},{"email":"z"}]},"big":12345678901234567890}`, `not json`}}
	r, _ = s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "people"}})
	if strings.Contains(r.Docs[0], "@b.c") || strings.Contains(r.Docs[0], `"z"`) || !strings.Contains(r.Docs[0], `"email":null`) || !strings.Contains(r.Docs[0], "12345678901234567890") {
		t.Errorf("document masking: %s", r.Docs[0])
	}
	// Elasticsearch: a nested object is JSON text in its cell, and a field of it has a dotted name
	st.res = &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "user"}, {Name: "user.email"}, {Name: "note"}}, Rows: [][]any{{`{"email":"q@b.c","n":1}`, "q@b.c", "{x"}}, Docs: []string{`{}`}}
	if m, _ := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "people"}}); strings.Contains(m.Rows[0][0].(string), "@") || m.Rows[0][1] != Masked || m.Rows[0][2] != "{x" {
		t.Errorf("nested masking: %v", m.Rows[0])
	}
	if r.Docs[1] != "not json" {
		t.Errorf("text that is not JSON is left as it is: %q", r.Docs[1])
	}
	st.res, st.err = nil, errors.New("boom")
	if _, err := s.Rows(ctx, db.RowQuery{}); err == nil {
		t.Error("the driver's error was swallowed")
	}
}

func TestPlanRefusesMaskedValues(t *testing.T) {
	s, _ := Wrap(pgStub(), config.Connection{Name: "c", Mask: []string{"email"}}, Options{})
	ref := db.ObjRef{Name: "users"}
	if _, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "email", Val: Masked}}, Set: []db.KeyVal{{Col: "name", Val: "x"}}}}); err == nil {
		t.Error("a row keyed by a masked value was planned")
	}
	if _, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: int64(1)}}, Set: []db.KeyVal{{Col: "email", Val: Masked}}}}); err == nil {
		t.Error("the placeholder was written back")
	}
	if _, err := s.Plan([]db.Change{{Kind: db.Delete, ObjRef: ref, Key: []db.KeyVal{{Col: "name", Val: "x"}, {Col: "email", Val: Masked}}}}); err == nil {
		t.Error("a delete keyed by a masked value was planned")
	}
	st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "id", Val: int64(1)}}, Set: []db.KeyVal{{Col: "email", Val: "new@x.io"}}}})
	if err != nil || len(st) != 1 {
		t.Errorf("a masked column can be given a new value: %v %v", st, err)
	}
}

// The driver names a value that does not fit a column's new type, but not one of a masked column.
func TestApplyHidesMaskedConversions(t *testing.T) {
	in := pgStub()
	s, _ := Wrap(in, config.Connection{Name: "c", Mask: []string{"email"}}, Options{})
	st := []db.Statement{{Text: "a", Convert: &db.Conversion{Ref: db.ObjRef{Name: "users"}, Column: "Email"}}, {Text: "b", Convert: &db.Conversion{Ref: db.ObjRef{Name: "users"}, Column: "name"}}}
	if err := s.Apply(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	if got := in.applied[0]; !got[0].Convert.Hide || got[1].Convert.Hide || st[0].Convert.Hide {
		t.Errorf("masked %v, not masked %v, the caller's %v", got[0].Convert.Hide, got[1].Convert.Hide, st[0].Convert.Hide)
	}
}

func TestWrapKeepsExactlyTheOptionalInterfaces(t *testing.T) {
	conn := config.Connection{Name: "c", Mask: []string{"email"}}
	plain, _ := Wrap(pgStub(), conn, Options{})
	if _, ok := plain.(db.Pinner); ok {
		t.Error("a driver that cannot pin became a Pinner")
	}
	for name, ok := range map[string]bool{
		"SchemaSetter": func() bool { _, ok := plain.(db.SchemaSetter); return ok }(),
		"UserAdmin":    func() bool { _, ok := plain.(db.UserAdmin); return ok }(),
		"SQLBackup":    func() bool { _, ok := plain.(db.SQLBackup); return ok }(),
	} {
		if ok {
			t.Errorf("a plain driver became a %s", name)
		}
	}
	pin, _ := Wrap(pinStub{pgStub()}, conn, Options{})
	p, ok := pin.(db.Pinner)
	if !ok {
		t.Fatal("Pinner lost")
	}
	if _, ok := pin.(db.UserAdmin); ok {
		t.Error("only Pinner was offered")
	}
	tx, err := p.Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if r, ok := tx.(db.TxReporter); !ok || !r.InTx() {
		t.Error("the pinned session lost TxReporter")
	}
	full, _ := Wrap(fullStub{pinStub{pgStub()}}, conn, Options{})
	_, a := full.(db.Pinner)
	_, b := full.(db.SchemaSetter)
	ua, c := full.(db.UserAdmin)
	sb, d := full.(db.SQLBackup)
	pl, e := full.(db.ProcessLister)
	if !a || !b || !c || !d || !e {
		t.Fatalf("interfaces lost: %v %v %v %v %v", a, b, c, d, e)
	}
	if u, _ := ua.Users(ctx); len(u) != 1 || sb.BackupLocationHint() != "hint" {
		t.Error("forwarding")
	}
	procs, _ := pl.Processes(ctx)
	if strings.Contains(procs[0].Query, "a@b.c") || procs[1].Query != "" {
		t.Errorf("a running statement can carry masked values: %+v", procs)
	}
	if _, err := plain.(db.ProcessLister).Processes(ctx); err == nil {
		t.Error("a driver without a process list answered one")
	}
	cut := pgStub()
	cut.caps.ObjectLimit = 1
	cutSess, _ := Wrap(fullStub{pinStub{cut}}, conn, Options{})
	fi, _ := db.Finder(cutSess)
	if n, err := fi.ObjectTotal(ctx); n != 7 || err != nil {
		t.Errorf("total %d %v", n, err)
	}
	if f, err := fi.FindObjects(ctx, "k", 1); err != nil || len(f.Objects) != 1 || f.Objects[0].Name != "k" || !f.More {
		t.Errorf("found %+v %v", f, err)
	}
	if _, ok := db.Finder(plain); ok {
		t.Error("an engine that lists every object is no finder")
	}
	if _, err := plain.(db.ObjectFinder).FindObjects(ctx, "k", 1); err == nil {
		t.Error("a driver without a search answered one")
	}
	// every one of the sixteen combinations reports exactly what its inner session has
	for m := 0; m < 16; m++ {
		var inner db.Session = pgStub()
		base := inner.(*stub)
		type pi struct {
			*stub
			db.Pinner
		}
		switch m { // build the combination by embedding the mixins of fullStub one by one
		default:
			inner = combo(base, m)
		}
		w, _ := Wrap(inner, conn, Options{})
		_, a := w.(db.Pinner)
		_, b := w.(db.SchemaSetter)
		_, c := w.(db.UserAdmin)
		_, d := w.(db.SQLBackup)
		if a != (m&1 != 0) || b != (m&2 != 0) || c != (m&4 != 0) || d != (m&8 != 0) {
			t.Errorf("combination %04b: got pinner=%v schema=%v users=%v backup=%v", m, a, b, c, d)
		}
		_ = pi{}
	}
	if w, _ := Wrap(plain, conn, Options{}); w != plain {
		t.Error("a wrapped session was wrapped again")
	}
	if Unwrap(full) == full || Unwrap(Unwrap(full)) != Unwrap(full) {
		t.Error("Unwrap")
	}
	bare := pgStub()
	if w, err := Wrap(bare, config.Connection{Name: "c"}, Options{}); err != nil || w != db.Session(bare) {
		t.Error("nothing to do: the driver's session is returned as it is")
	}
	if _, err := Wrap(bare, config.Connection{Name: "c", Mask: []string{"a.b.c.d"}}, Options{}); err == nil {
		t.Error("an invalid mask list must refuse the connection")
	}
}

type (
	oPin struct{ db.Pinner }
	oSch struct{ db.SchemaSetter }
	oUsr struct{ db.UserAdmin }
	oBak struct{ db.SQLBackup }
)

// combo builds a session that has exactly the optional interfaces named by the bits of m.
func combo(base *stub, m int) db.Session {
	f := fullStub{pinStub{base}}
	type s = db.Session
	switch m {
	case 0:
		return base
	case 1:
		return struct {
			s
			oPin
		}{base, oPin{f}}
	case 2:
		return struct {
			s
			oSch
		}{base, oSch{f}}
	case 3:
		return struct {
			s
			oPin
			oSch
		}{base, oPin{f}, oSch{f}}
	case 4:
		return struct {
			s
			oUsr
		}{base, oUsr{f}}
	case 5:
		return struct {
			s
			oPin
			oUsr
		}{base, oPin{f}, oUsr{f}}
	case 6:
		return struct {
			s
			oSch
			oUsr
		}{base, oSch{f}, oUsr{f}}
	case 7:
		return struct {
			s
			oPin
			oSch
			oUsr
		}{base, oPin{f}, oSch{f}, oUsr{f}}
	case 8:
		return struct {
			s
			oBak
		}{base, oBak{f}}
	case 9:
		return struct {
			s
			oPin
			oBak
		}{base, oPin{f}, oBak{f}}
	case 10:
		return struct {
			s
			oSch
			oBak
		}{base, oSch{f}, oBak{f}}
	case 11:
		return struct {
			s
			oPin
			oSch
			oBak
		}{base, oPin{f}, oSch{f}, oBak{f}}
	case 12:
		return struct {
			s
			oUsr
			oBak
		}{base, oUsr{f}, oBak{f}}
	case 13:
		return struct {
			s
			oPin
			oUsr
			oBak
		}{base, oPin{f}, oUsr{f}, oBak{f}}
	case 14:
		return struct {
			s
			oSch
			oUsr
			oBak
		}{base, oSch{f}, oUsr{f}, oBak{f}}
	}
	return f
}

func TestAuditEntries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "audit.log")
	log := Open(path)
	st := pgStub()
	st.res = &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "a"}}, Rows: [][]any{{1}, {2}}}
	s, _ := Wrap(st, config.Connection{Name: "prod", Driver: "postgres"}, Options{Audit: log, UI: "web"})
	if _, err := s.Exec(ctx, "SELECT a FROM t", 0); err != nil {
		t.Fatal(err)
	}
	st.res = &db.Result{Affected: 3}
	s.Exec(ctx, "DELETE FROM t", 0)
	st.res, st.err = nil, errors.New("relation \"gone\" does not exist")
	s.Exec(ctx, "DROP TABLE gone", 0)
	st.err = nil
	s.Apply(ctx, []db.Statement{{Text: "UPDATE t SET p = $1", Args: []any{"x"}, Display: "UPDATE t SET p = 'x'"}, {Text: "ALTER USER u PASSWORD 'hunter2'", Display: "ALTER USER u PASSWORD '***'"}})
	s.Apply(ctx, nil) // nothing to log
	es, err := Read(path, "", 0)
	if err != nil || len(es) != 4 {
		t.Fatalf("%+v %v", es, err)
	}
	e := es[0]
	if e.UI != "web" || e.Connection != "prod" || e.Driver != "postgres" || e.Database != "shop" || e.Action != "exec" || e.Statement != "SELECT a FROM t" || !e.OK || e.Rows != 2 || e.User == "" || e.Time.IsZero() {
		t.Errorf("read entry %+v", e)
	}
	if es[1].Rows != 3 || !es[1].OK {
		t.Errorf("write entry %+v", es[1])
	}
	if es[2].OK || !strings.Contains(es[2].Error, "gone") {
		t.Errorf("failed statement %+v", es[2])
	}
	if es[3].Action != "apply" || es[3].Statement != "UPDATE t SET p = 'x';\nALTER USER u PASSWORD '***'" || strings.Contains(es[3].Statement, "hunter2") {
		t.Errorf("apply logs the display form, so a password the planner hides stays hidden: %+v", es[3])
	}
	if got, _ := Read(path, "GONE", 0); len(got) != 1 {
		t.Errorf("filter matches the error text without regard to case: %v", got)
	}
	if got, _ := Read(path, "", 2); len(got) != 2 || got[1].Action != "apply" {
		t.Errorf("limit keeps the newest: %v", got)
	}
	if got, err := Read(filepath.Join(t.TempDir(), "none.log"), "", 0); err != nil || got != nil {
		t.Errorf("a missing log is empty, not an error: %v %v", got, err)
	}
	if st, _ := os.Stat(path); st.Mode().Perm() != 0o600 {
		t.Errorf("log mode %v", st.Mode().Perm())
	}
	os.WriteFile(path, []byte("garbage\n{\"time\":\"2026-01-01T00:00:00Z\",\"statement\":\"ok\"}\n{}\n\n{broken"), 0o600)
	if got, _ := Read(path, "", 0); len(got) != 1 || got[0].Statement != "ok" {
		t.Errorf("damaged lines are skipped: %v", got)
	}
}

func TestAuditRefusesUnloggedWrites(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")
	os.WriteFile(blocker, nil, 0o600)
	log := Open(filepath.Join(blocker, "audit.log")) // its folder is a file: the log can never be written
	st := pgStub()
	st.res = &db.Result{HasRows: true}
	s, _ := Wrap(fullStub{pinStub{st}}, config.Connection{Name: "c"}, Options{Audit: log})
	if _, err := s.Exec(ctx, "DELETE FROM t", 0); err == nil || !strings.Contains(err.Error(), "was not run") || len(st.execs) != 0 {
		t.Errorf("a write ran without its audit entry: %v %v", err, st.execs)
	}
	if err := s.Apply(ctx, []db.Statement{{Text: "DELETE FROM t"}}); err == nil || len(st.applied) != 0 {
		t.Errorf("apply ran without its audit entry: %v", err)
	}
	if err := s.(db.ProcessLister).Kill(ctx, "1"); err == nil {
		t.Error("kill ran without its audit entry")
	}
	if _, err := s.Exec(ctx, "SELECT 1", 0); err == nil {
		t.Error("a read whose entry could not be written was answered as if it were logged")
	}
}

func TestAuditRotationTruncationAndConcurrency(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	log := Open(path)
	log.Limit = 2000
	big := strings.Repeat("é", maxStatement) // cut on a rune boundary, never mid-character
	if err := log.Write(Entry{Statement: big, Error: big}); err != nil {
		t.Fatal(err)
	}
	es, _ := Read(path, "", 0)
	if len(es) != 1 || !strings.HasSuffix(es[0].Statement, "-- (truncated)") || strings.ContainsRune(es[0].Statement, '\uFFFD') {
		t.Errorf("truncation: %d entries", len(es))
	} else if e := es[0].Error; len(e) > maxStatement+20 || !strings.HasSuffix(e, " (truncated)") {
		t.Errorf("error of %d bytes", len(e))
	}
	log.Write(Entry{Statement: "after"})
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Errorf("the full log was not rotated: %v", err)
	}
	if es, _ := Read(path, "", 0); len(es) != 1 || es[0].Statement != "after" {
		t.Errorf("after rotation: %v", es)
	}
	log.Limit = 0
	var wg sync.WaitGroup
	other := Open(path) // a second process (the web server next to the terminal) appends to the same file
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			l := log
			if i%2 == 0 {
				l = other
			}
			if err := l.Write(Entry{Statement: strings.Repeat("x", 3000), Time: time.Unix(int64(i), 0)}); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	if es, _ := Read(path, "xxx", 0); len(es) != 50 {
		t.Errorf("concurrent writers interleaved lines: %d whole entries of 50", len(es))
	}
}

func TestExecStillMasksWithAudit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "audit.log")
	st := pgStub()
	st.res = people()
	s, _ := Wrap(st, config.Connection{Name: "c", Mask: []string{"email"}}, Options{Audit: Open(path), UI: "mcp"})
	r, err := s.Exec(ctx, "SELECT * FROM users", 0)
	if err != nil || r.Rows[0][1] != Masked {
		t.Fatalf("%v %v", r, err)
	}
	es, _ := Read(path, "", 0)
	if len(es) != 1 || es[0].UI != "mcp" || !reflect.DeepEqual(st.execs, []string{"SELECT * FROM users"}) {
		t.Errorf("%+v %v", es, st.execs)
	}
}

// cursorStub answers the first row and keeps the second one open.
type cursorStub struct {
	*stub
	closed int
}

func (s *cursorStub) ExecCursor(ctx context.Context, stmt string, limit int) (*db.Result, db.Cursor, error) {
	r, err := s.Exec(ctx, stmt, limit)
	return r, s, err
}
func (s *cursorStub) Next(context.Context, int) (*db.Result, error) { return s.clone(), s.err }
func (s *cursorStub) Close() error                                  { s.closed++; return nil }

func TestCursorPagesAreMaskedAndLogged(t *testing.T) {
	log := &Log{Path: filepath.Join(t.TempDir(), "audit.log")}
	st := &cursorStub{stub: pgStub()}
	st.res = people()
	s, err := Wrap(st, config.Connection{Name: "c", Mask: []string{"email", "users.api_token"}}, Options{Audit: log})
	if err != nil {
		t.Fatal(err)
	}
	res, cur, err := db.ExecCursor(ctx, s, "SELECT * FROM users", 2)
	if err != nil || cur == nil || res.Rows[0][1] != Masked {
		t.Fatalf("%v %v", res, err)
	}
	for range 2 {
		if res, err = cur.Next(ctx, 2); err != nil || res.Rows[0][1] != Masked || res.Rows[0][3] != Masked || res.Rows[0][2] != "Ann" {
			t.Fatalf("a later page: %v %v", res, err)
		}
	}
	b, _ := os.ReadFile(log.Path)
	if strings.Count(string(b), `"action":"exec"`) != 1 || strings.Count(string(b), `"action":"fetch"`) != 2 || strings.Contains(string(b), "ann@x.io") {
		t.Errorf("audit log:\n%s", b)
	}
	// rows that cannot be logged are not shown, and the cursor does not stay open
	log.Path = t.TempDir()
	if _, err := cur.Next(ctx, 2); err == nil || st.closed != 1 {
		t.Errorf("%v, closed %d", err, st.closed)
	}
	if _, cur, err := db.ExecCursor(ctx, s, "SELECT * FROM users", 2); err == nil || cur != nil || st.closed != 2 {
		t.Errorf("%v %v, closed %d", cur, err, st.closed)
	}
}

func TestCursorRefusedAndMissing(t *testing.T) {
	st := &cursorStub{stub: pgStub()}
	s, _ := Wrap(st, config.Connection{Name: "c", ReadOnly: true}, Options{})
	if _, cur, err := db.ExecCursor(ctx, s, "DELETE FROM users", 2); err == nil || cur != nil || len(st.execs) != 0 {
		t.Errorf("a write reached a read-only connection: %v", st.execs)
	}
	plain := pgStub()
	plain.res = people()
	s, _ = Wrap(plain, config.Connection{Name: "c", Mask: []string{"email"}}, Options{})
	if res, cur, err := db.ExecCursor(ctx, s, "SELECT * FROM users", 2); err != nil || cur != nil || res.Rows[0][1] != Masked {
		t.Errorf("a driver without cursors: %v %v", cur, err)
	}
}

func wrap(t *testing.T, s db.Session, mask []string) db.Session {
	t.Helper()
	w, err := Wrap(s, config.Connection{Name: "c", Mask: mask}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// aliasStub is an engine whose names can stand for other tables.
type aliasStub struct{ *stub }

func (aliasStub) OneTable(_ context.Context, name string) bool { return name == "people" }

func TestMaskedDocuments(t *testing.T) {
	st := &stub{caps: db.Capabilities{Dialect: "mongo"}, res: &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "_id"}, {Name: "address"}},
		Rows: [][]any{{"1", `{"city":"Oslo","zip":1.10}`}}, Docs: []string{`{"_id":"1","address":{"city":"Oslo","zip":1.10}}`}}}
	s := wrap(t, st, []string{"city"})
	r, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "people"}})
	if err != nil || strings.Contains(r.Rows[0][1].(string)+r.Docs[0], "Oslo") {
		t.Fatalf("%+v %v", r, err)
	}
	cell := r.Rows[0][1]
	for _, c := range []db.Change{
		{Kind: db.Update, Key: []db.KeyVal{{Col: "_id", Val: "1"}}, Set: []db.KeyVal{{Col: "address", Val: strings.Replace(cell.(string), "1.10", "2", 1)}}},
		{Kind: db.Insert, Set: []db.KeyVal{{Col: "address", Val: cell}}},
		{Kind: db.Delete, Key: []db.KeyVal{{Col: "address", Val: cell}}},
	} {
		if _, err := s.Plan([]db.Change{c}); err == nil || !strings.Contains(err.Error(), "masked") {
			t.Errorf("%+v: %v", c, err)
		}
	}
	if _, err := s.Plan([]db.Change{{Kind: db.Insert, Set: []db.KeyVal{{Col: "address", Val: `{"city":"Rome"}`}}}}); err != nil {
		t.Error(err)
	}
}

func TestMaskWhenANameIsSeveralTables(t *testing.T) {
	st := &stub{caps: db.Capabilities{Dialect: "elasticsearch"}, res: &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "email"}, {Name: "address"}}, Rows: [][]any{{"a@b.c", `{"email":"d@b.c"}`}}}}
	s := wrap(t, aliasStub{st}, []string{"logs.email"})
	hidden := func(r *db.Result, err error) bool {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return r.Rows[0][0] == Masked && !strings.Contains(r.Rows[0][1].(string), "@")
	}
	for q, want := range map[string]bool{`SELECT * FROM people`: false, `SELECT * FROM "lo*"`: true, `SELECT * FROM "logs,people"`: true, `SELECT * FROM everything`: true} {
		if got := hidden(s.Exec(ctx, q, 5)); got != want {
			t.Errorf("%s: hidden %v", q, got)
		}
	}
	for n, want := range map[string]bool{"people": false, "everything": true} {
		if got := hidden(s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: n}})); got != want {
			t.Errorf("%s: hidden %v", n, got)
		}
	}
	if !hidden(wrap(t, st, []string{"logs.email"}).Exec(ctx, `SELECT * FROM people`, 5)) {
		t.Error("a session that cannot tell hides")
	}
}

// InfluxQL calls the second column of one name city_1: a tag and a field called alike, or a column selected twice.
func TestMaskRenamedColumns(t *testing.T) {
	st := &stub{caps: db.Capabilities{Dialect: "influxql"}, res: &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "city"}, {Name: "city_1"}, {Name: "n_1"}}, Rows: [][]any{{"Oslo", "Rome", int64(1)}}}}
	for _, rule := range []string{"city", "air.city"} {
		s, err := Wrap(st, config.Connection{Name: "i", Mask: []string{rule}}, Options{})
		if err != nil {
			t.Fatal(err)
		}
		want := []any{Masked, Masked, int64(1)}
		if r, err := s.Rows(context.Background(), db.RowQuery{ObjRef: db.ObjRef{Name: "air"}}); err != nil || !reflect.DeepEqual(r.Rows[0], want) {
			t.Errorf("%s: rows %v %v", rule, r, err)
		}
		for _, q := range []string{"SELECT city, city, n_1 FROM air", "SELECT * FROM air, sea"} {
			if r, err := s.Exec(context.Background(), q, 0); err != nil || !reflect.DeepEqual(r.Rows[0], want) {
				t.Errorf("%s: %s %v %v", rule, q, r, err)
			}
		}
	}
}

// The SELECT of a batch is masked like one that runs alone, also under an alias (#387).
func TestMaskInABatch(t *testing.T) {
	st := &stub{caps: db.Capabilities{Dialect: "mssql", Editor: "sql"}, res: &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "e"}, {Name: "id"}}, Rows: [][]any{{"ann@x.io", int64(1)}}}}
	s, err := Wrap(st, config.Connection{Name: "c", Mask: []string{"email"}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	r, err := s.Exec(ctx, "DECLARE @n int = 1; SELECT email AS e, id FROM users WHERE id = @n", 0)
	if err != nil || r.Rows[0][0] != Masked || r.Rows[0][1] != int64(1) {
		t.Errorf("%+v %v", r, err)
	}
	st.res = &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "n"}, {Name: "m"}}, Rows: [][]any{{int64(1), int64(2)}}, // and in every result after the first
		More: []*db.Result{{HasRows: true, Columns: []db.ResultColumn{{Name: "email"}}, Rows: [][]any{{"ann@x.io"}}}, {HasRows: true, Columns: []db.ResultColumn{{Name: "e"}}, Rows: [][]any{{"ann@x.io"}}}}}
	r, err = s.Exec(ctx, "SELECT 1 AS n, 2 AS m SELECT email FROM users SELECT email AS e FROM users", 0)
	if err != nil || r.Rows[0][0] != int64(1) || r.More[0].Rows[0][0] != Masked || r.More[1].Rows[0][0] != Masked {
		t.Errorf("%v %v %v %v", r.Rows, r.More[0].Rows, r.More[1].Rows, err)
	}
}

// #962: PIVOT makes columns of a value that a CTE or a subquery gave a new name.
func TestMaskPivotOfNewNames(t *testing.T) {
	for stmt, shown := range map[string]bool{
		"WITH q(a, b) AS (SELECT * FROM u) SELECT [1] FROM q PIVOT (MAX(b) FOR a IN ([1])) p":        false,
		"SELECT * FROM (SELECT * FROM u) t(a, b) PIVOT (MAX(b) FOR a IN ([1])) p":                    false,
		"SELECT * FROM (SELECT * FROM u) t(a, b) PIVOT (COUNT(a) FOR b IN ([1])) p":                  false,
		"SELECT * FROM (SELECT id, name FROM u) t(a, b) PIVOT (MAX(b) FOR a IN ([1])) p":             true,
		"WITH q(a, b) AS (SELECT id, name FROM u) SELECT [1] FROM q PIVOT (MAX(b) FOR a IN ([1])) p": true,
	} {
		st := &stub{caps: db.Capabilities{Dialect: "mssql", Editor: "sql"}, res: &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "1"}}, Rows: [][]any{{"ann@x.io"}}}}
		r, err := wrap(t, st, []string{"email"}).Exec(ctx, stmt, 0)
		if err != nil || (r.Rows[0][0] != Masked) != shown {
			t.Errorf("%s: %v %v, want shown %v", stmt, r, err, shown)
		}
	}
}

// #627: a statement in parentheses with something behind it ended the program.
func TestMaskParenthesesAndDepth(t *testing.T) {
	st := &stub{caps: db.Capabilities{Dialect: "postgres"}, res: &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "id"}, {Name: "e"}}, Rows: [][]any{{1, "a@b.c"}}}}
	s, err := Wrap(st, config.Connection{Name: "p", Driver: config.Postgres, Mask: []string{"email"}}, Options{})
	if err != nil {
		t.Fatal(err)
	}
	for stmt, want := range map[string]string{
		"(SELECT id, email AS e FROM users LIMIT 2) ORDER BY 1": "[1 " + Masked + "]",
		"(SELECT id, name AS e FROM users) LIMIT 2":             "[1 a@b.c]",
		"SELECT id, name AS e FROM users WHERE a = 'open":       "[" + Masked + " " + Masked + "]",
	} {
		res, err := s.Exec(ctx, stmt, 10)
		if err != nil || fmt.Sprint(res.Rows[0]) != want {
			t.Errorf("%s: %v %v, want %s", stmt, res.Rows, err, want)
		}
	}
	ran := len(st.execs)
	if _, err := s.Exec(ctx, strings.Repeat("(", 2000)+"SELECT 1"+strings.Repeat(")", 2000), 10); err == nil || !strings.Contains(err.Error(), "too deep") || len(st.execs) != ran {
		t.Errorf("too deep: %v, sent %d", err, len(st.execs)-ran)
	}
}

// FuzzMaskSources feeds statements to the walk that finds masked columns. Parentheses around a query, with a LIMIT behind
// them, change nothing about where its columns come from.
func FuzzMaskSources(f *testing.F) {
	for _, s := range []string{"(SELECT id, email FROM customers LIMIT 2) ORDER BY 1", "SELECT a, (SELECT max(email) FROM t) x FROM (SELECT * FROM u) v", "WITH a AS (SELECT email AS e FROM t) (SELECT e, 1 FROM a) UNION ALL (SELECT 1, 2)",
		"IF 1 = 1 BEGIN SELECT email FROM t END ELSE SELECT 1", "UPDATE t SET a = 1 RETURNING id, email AS e", "PIVOT t ON email USING sum(a)", "SELECT mean(email) FROM a GROUP BY *", "SELECT `a`, \"b\", [c], 'd' /* e */ -- f\nFROM t",
		"SELECT * EXCLUDE (a) REPLACE (upper(email) AS b) RENAME (c AS d) FROM t", "SELECT * EXCEPT a APPLY(max) FROM t", "SELECT * EXCEPT SELECT email FROM t", "FROM t SELECT upper(email)", "FROM (SELECT lower(email) FROM t)", "SELECT min(COLUMNS('e.*')) x FROM t",
		"SELECT a FROM t AS u(a, b)", "WITH u(a, b) AS (SELECT * FROM t UNION SELECT email, 1 FROM v) SELECT a FROM u", "VALUES (1, 2), ((SELECT email FROM t), 3)", "SELECT x.* FROM (SELECT lower(email) FROM t) x JOIN u ON 1", "SELECT #1, $2 FROM f(a) WITH ORDINALITY AS g(a, b)", "WITH upper(email) AS a SELECT a, 1"} {
		f.Add(s)
	}
	rules := []Rule{{"*", "*", "email"}}
	f.Fuzz(func(t *testing.T, stmt string) {
		for _, d := range []string{"postgres", "mysql", "mysql+ansi", "sqlite", "duckdb", "mssql", "oracle", "snowflake", "bigquery", "clickhouse", "cql", "elasticsearch", "athena", "influxql", "influxsql"} {
			hidden := func(stmt string) string {
				res := &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "a"}, {Name: "b"}}, Rows: [][]any{{1, 2}}}
				maskSources(rules, res, d, stmt)
				return fmt.Sprint(res.Rows[0])
			}
			got := hidden(stmt)
			if up := strings.ToUpper(stmt); d != "postgres" || !strings.HasPrefix(up, "SELECT ") || strings.ContainsAny(stmt, "();'\"$/-\\") {
				continue
			}
			if in := hidden("(" + stmt + ") LIMIT 1"); in != got {
				t.Fatalf("%q hides %s, in parentheses %s", stmt, got, in)
			}
		}
	})
}

func TestMaskMongoOtherNames(t *testing.T) {
	res := func() *db.Result {
		return &db.Result{HasRows: true, Columns: []db.ResultColumn{{Name: "_id"}, {Name: "n"}}, Rows: [][]any{{`{"e":"a@b.c","s":"paid"}`, int64(2)}},
			Docs: []string{`{"_id":{"e":"a@b.c","s":"paid"},"n":2}`}}
	}
	for stmt, want := range map[string]string{
		`db.c.aggregate([{$group: {_id: {e: "$email", s: "$s"}, n: {$sum: 1}}}])`: `[[{"e":"••••••","s":"paid"} 2]] [{"_id":{"e":"••••••","s":"paid"},"n":2}] Hidden, because made from a masked field or from what may hold one: _id.e.`,
		`db.c.aggregate([{$group: {_id: "$email", n: {$sum: 1}}}])`:               `[[•••••• 2]] [{"_id":"••••••","n":2}] Hidden, because made from a masked field or from what may hold one: _id.`,
		`db.c.find().map(d => d)`: `[[•••••• ••••••]] [{"_id":"••••••","n":"••••••"}] The values are not shown: this connection has masked fields, and they cannot be followed through this statement.`,
		`db.c.find()`:             `[[{"e":"a@b.c","s":"paid"} 2]] [{"_id":{"e":"a@b.c","s":"paid"},"n":2}] `,
	} {
		r, err := wrap(t, &stub{caps: db.Capabilities{Dialect: "mongo"}, res: res()}, []string{"c.email"}).Exec(ctx, stmt, 5)
		if got := fmt.Sprint(r.Rows, r.Docs, " ", r.Message); err != nil || got != want {
			t.Errorf("%s:\n%s\nwant\n%s %v", stmt, got, want, err)
		}
	}
	for stmt, want := range map[string]string{`db.c.find().forEach(d => print(d.email))`: "The statement ran.", `db.c.insertOne({email: "a@b.c"})`: "a@b.c"} {
		r, err := wrap(t, &stub{caps: db.Capabilities{Dialect: "mongo"}, res: &db.Result{Message: "a@b.c"}}, []string{"email"}).Exec(ctx, stmt, 5)
		if err != nil || !strings.HasPrefix(r.Message, want) {
			t.Errorf("%s: %q %v", stmt, r.Message, err)
		}
	}
}

// The order of the fields is part of a MongoDB document, so masking one must leave the others where they are.
func TestMaskedDocumentKeepsItsText(t *testing.T) {
	rules, err := ParseRules([]string{"email", "p.k"})
	if err != nil {
		t.Fatal(err)
	}
	const m = `"` + Masked + `"`
	for doc, want := range map[string]string{
		`{"z":1, "email" : {"b":[1,2]} ,"a":{"y":1.50,"b":"<é>"}}`:     `{"z":1, "email" : ` + m + ` ,"a":{"y":1.50,"b":"<é>"}}`,
		`{"z":[{"email":"x"},{"b":2,"email":null,"a":1}],"email":1e3}`: `{"z":[{"email":` + m + `},{"b":2,"email":null,"a":1}],"email":` + m + `}`,
		`{"b":{"email":-12.5,"a":true},"\u0065mail":false}`:            `{"b":{"email":` + m + `,"a":true},"\u0065mail":` + m + `}`,
		`[{"email":[ ]},"email"]`:                                      `[{"email":` + m + `},"email"]`,
		`{"z":1,"a":2}`:                                                `{"z":1,"a":2}`, `"email"`: `"email"`, `not json`: `not json`,
	} {
		if got := maskDoc(rules, doc, "", "t", true); got != want {
			t.Errorf("%s\n got %s\nwant %s", doc, got, want)
		}
	}
}
