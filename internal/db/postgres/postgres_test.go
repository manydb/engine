package postgres

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"manydb/internal/config"
	"manydb/internal/db"
)

func TestSSLMode(t *testing.T) {
	for _, m := range []string{"", "prefer", "disable", "require", "verify-ca", "verify-full"} {
		if _, err := sslMode(m); err != nil {
			t.Errorf("%q: %v", m, err)
		}
	}
	if _, err := sslMode("verify-identity"); err == nil {
		t.Error("verify-identity should be rejected")
	}
}

func TestConnString(t *testing.T) {
	c := config.Connection{Host: "h", Port: 5433, User: "u@x", Password: "p/w:d", SSLMode: "verify-full",
		Options: map[string]string{"application_name": "manydb"}}
	cs, err := connString(c, "my db")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := pgx.ParseConfig(cs)
	if err != nil {
		t.Fatalf("%s: %v", cs, err)
	}
	if cfg.Host != "h" || cfg.Port != 5433 || cfg.User != "u@x" || cfg.Password != "p/w:d" || cfg.Database != "my db" {
		t.Errorf("parsed %+v", cfg.Config)
	}
	if cfg.RuntimeParams["application_name"] != "manydb" {
		t.Errorf("options lost: %v", cfg.RuntimeParams)
	}
	if cfg.TLSConfig == nil || cfg.TLSConfig.InsecureSkipVerify {
		t.Errorf("verify-full must verify: %+v", cfg.TLSConfig)
	}
	cs, _ = connString(config.Connection{SSLCA: "/ca.pem", SSLCert: "/c.pem", SSLKey: "/k.pem"}, "d")
	for _, p := range []string{"sslrootcert=%2Fca.pem", "sslcert=%2Fc.pem", "sslkey=%2Fk.pem"} {
		if !strings.Contains(cs, p) {
			t.Errorf("%s missing %s", cs, p)
		}
	}
	if _, err := connString(config.Connection{SSLMode: "verify-identity"}, ""); err == nil {
		t.Error("expected ssl error")
	}
	cs, _ = connString(config.Connection{Host: "h", SSLMode: "disable"}, "d")
	if cfg, err = pgx.ParseConfig(cs); err != nil || cfg.TLSConfig != nil {
		t.Errorf("disable: %v %v", err, cfg.TLSConfig)
	}
}

func TestNormalize(t *testing.T) {
	tm := pgtype.NewMap()
	ts := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	cases := []struct {
		oid  uint32
		in   string
		want any
	}{
		{pgtype.BoolOID, "t", true},
		{pgtype.BoolOID, "f", false},
		{pgtype.Int4OID, "-7", int64(-7)},
		{pgtype.Int8OID, "9223372036854775807", int64(9223372036854775807)},
		{pgtype.OIDOID, "4294967295", uint64(4294967295)},
		{pgtype.Float8OID, "1.5", 1.5},
		{pgtype.NumericOID, "12.3400", "12.3400"},
		{pgtype.TextOID, "hi", "hi"},
		{pgtype.JSONBOID, `{"a": 1}`, `{"a": 1}`},
		{pgtype.UUIDOID, "6f9619ff-8b86-d011-b42d-00c04fc964ff", "6f9619ff-8b86-d011-b42d-00c04fc964ff"},
		{pgtype.ByteaOID, `\x6869`, []byte("hi")},
		{pgtype.TimestampOID, "2024-01-02 03:04:05", ts},
		{pgtype.TimestamptzOID, "2024-01-02 03:04:05.5+05:30", "2024-01-02 03:04:05.5+05:30"}, // keeps its offset
		{pgtype.DateOID, "2024-01-02", db.Day(time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC))},
		{pgtype.DateOID, "0044-03-15 BC", "0044-03-15 BC"},
		{pgtype.TimestampOID, "2024-01-02 00:00:00", time.Date(2024, 1, 2, 0, 0, 0, 0, time.UTC)},
		{pgtype.DateOID, "infinity", "infinity"},
	}
	for _, c := range cases {
		got := normalize(tm, c.oid, []byte(c.in))
		if gt, ok := got.(time.Time); ok {
			if !gt.Equal(c.want.(time.Time)) {
				t.Errorf("oid %d %q: %v", c.oid, c.in, got)
			}
			continue
		}
		if g, w := toStr(got), toStr(c.want); g != w {
			t.Errorf("oid %d %q: got %#v want %#v", c.oid, c.in, got, c.want)
		}
	}
	if normalize(tm, pgtype.TextOID, nil) != nil {
		t.Error("NULL must be nil")
	}
}

func toStr(v any) string {
	return strings.TrimSpace(strings.Join([]string{typeName(v), db.FormatValue(v)}, ":"))
}

func typeName(v any) string {
	switch v.(type) {
	case string:
		return "s"
	case []byte:
		return "b"
	case int64:
		return "i"
	case uint64:
		return "u"
	case float64:
		return "f"
	case bool:
		return "t"
	}
	return "?"
}

func TestParseTrigger(t *testing.T) {
	tr := parseTrigger("orders_audit", "CREATE TRIGGER orders_audit AFTER INSERT ON public.orders FOR EACH ROW EXECUTE FUNCTION log_order()")
	if tr.Timing != "AFTER" || tr.Event != "INSERT" || tr.Statement != "FOR EACH ROW EXECUTE FUNCTION log_order()" {
		t.Errorf("%+v", tr)
	}
	tr = parseTrigger("c", `CREATE CONSTRAINT TRIGGER c AFTER UPDATE OF "x ON y" ON "s ch"."t ON b" FROM other DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION f()`)
	if !tr.Constraint || tr.Event != `UPDATE OF "x ON y"` || tr.Statement != "FROM other DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION f()" {
		t.Errorf("constraint trigger: %+v", tr)
	}
	tr = parseTrigger("x", `CREATE TRIGGER "my trg" INSTEAD OF INSERT OR UPDATE OF a ON "my view" FOR EACH ROW EXECUTE FUNCTION f()`)
	if tr.Timing != "INSTEAD OF" || tr.Event != "INSERT OR UPDATE OF a" {
		t.Errorf("%+v", tr)
	}
}

func TestNoTx(t *testing.T) {
	for in, want := range map[string]bool{"create database x": true, "DROP  DATABASE x": true, "CREATE INDEX CONCURRENTLY i ON t(a)": true,
		"CREATE INDEX i ON t(a)": false, "DROP TABLE t": false} {
		if noTx(in) != want {
			t.Errorf("%q", in)
		}
	}
}

func texts(sts []db.Statement) []string {
	out := make([]string, len(sts))
	for i, s := range sts {
		out[i] = s.Text
	}
	return out
}

func TestPlanAdmin(t *testing.T) {
	s := &session{schema: "public"}
	tbl := db.ObjRef{Schema: "public", Name: "t", Kind: db.KindTable}
	cases := []struct {
		op   db.AdminOp
		ref  db.ObjRef
		opts map[string]string
		want []string
	}{
		{db.OpDropObject, tbl, map[string]string{"cascade": "true"}, []string{`DROP TABLE "public"."t" CASCADE`}},
		{db.OpDropObject, db.ObjRef{Name: "f", Kind: db.KindFunction}, nil, []string{`DROP FUNCTION "public"."f"`}},
		{db.OpDropObject, db.ObjRef{Name: "v", Kind: db.KindMatView}, nil, []string{`DROP MATERIALIZED VIEW "public"."v"`}},
		{db.OpTruncate, tbl, map[string]string{"restart_identity": "true", "cascade": "1"}, []string{`TRUNCATE TABLE "public"."t" RESTART IDENTITY CASCADE`}},
		{db.OpClone, tbl, map[string]string{"new_name": "t2", "with_data": "true"}, []string{`CREATE TABLE "public"."t2" (LIKE "public"."t" INCLUDING ALL)`, `INSERT INTO "public"."t2" OVERRIDING SYSTEM VALUE SELECT * FROM "public"."t"`, resyncSequences("public", "t2", `"public"."t2"`)}},
		{db.OpClone, tbl, map[string]string{"new_name": "t2"}, []string{`CREATE TABLE "public"."t2" (LIKE "public"."t" INCLUDING ALL)`}},
		{db.OpRenameObject, tbl, map[string]string{"new_name": "t3"}, []string{`ALTER TABLE "public"."t" RENAME TO "t3"`}},
		{db.OpCreateDatabase, db.ObjRef{Name: "d"}, map[string]string{"encoding": "UTF8", "collation": "C"}, []string{`CREATE DATABASE "d" ENCODING 'UTF8' LC_COLLATE 'C' LC_CTYPE 'C' TEMPLATE template0`}},
		{db.OpDropDatabase, db.ObjRef{Name: "d"}, nil, []string{`DROP DATABASE "d"`}},
		{db.OpRenameDatabase, db.ObjRef{Name: "d"}, map[string]string{"new_name": "e"}, []string{`ALTER DATABASE "d" RENAME TO "e"`}},
	}
	for _, c := range cases {
		got, err := s.PlanAdmin(c.op, c.ref, c.opts)
		if err != nil || strings.Join(texts(got), "|") != strings.Join(c.want, "|") {
			t.Errorf("%s: %v %q", c.op, err, texts(got))
		}
	}
	if _, err := s.PlanAdmin(db.OpTruncate, db.ObjRef{Name: "v", Kind: db.KindView}, nil); err == nil {
		t.Error("truncate view must fail")
	}
	if _, err := s.PlanAdmin(db.OpRenameObject, tbl, nil); err == nil {
		t.Error("rename needs new_name")
	}
}

func TestPlanTableCreate(t *testing.T) {
	s := &session{schema: "public"}
	got, err := s.PlanTable(nil, &db.TableDef{Name: "t",
		Columns:     []db.Column{{Name: "id", Type: "integer", Extra: "GENERATED ALWAYS AS IDENTITY"}, {Name: "n", Type: "text", Nullable: true, Default: "'x'", HasDef: true}, {Name: "o", Type: "int", Nullable: true}},
		PrimaryKey:  []string{"id"},
		Indexes:     []db.Index{{Name: "t_n_idx", Columns: []string{"n"}, Unique: true, Algorithm: "btree", Condition: "n IS NOT NULL"}, {Name: "t_pkey", Primary: true, Columns: []string{"id"}}, {Name: "lower_idx", Columns: []string{"lower(n)"}}},
		ForeignKeys: []db.ForeignKey{{Name: "t_o_fk", Columns: []string{"o"}, RefTable: "other", RefColumns: []string{"id"}, OnDelete: "CASCADE"}}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"CREATE TABLE \"public\".\"t\" (\n  \"id\" integer GENERATED ALWAYS AS IDENTITY NOT NULL,\n  \"n\" text DEFAULT 'x',\n  \"o\" int,\n  PRIMARY KEY (\"id\"),\n  CONSTRAINT \"t_o_fk\" FOREIGN KEY (\"o\") REFERENCES \"other\" (\"id\") ON DELETE CASCADE\n)",
		`CREATE UNIQUE INDEX "t_n_idx" ON "public"."t" USING btree ("n") WHERE n IS NOT NULL`,
		`CREATE INDEX "lower_idx" ON "public"."t" (lower(n))`,
	}
	if g := texts(got); strings.Join(g, "\n") != strings.Join(want, "\n") {
		t.Errorf("got:\n%s", strings.Join(g, "\n"))
	}
	if _, err := s.PlanTable(nil, &db.TableDef{Name: "t", Columns: []db.Column{{Name: "a"}}}); err == nil {
		t.Error("column without type must fail")
	}
}

func TestPlanTableAlter(t *testing.T) {
	s := &session{schema: "public"}
	old := &db.TableDef{Schema: "public", Name: "t",
		Columns:     []db.Column{{Name: "id", Type: "integer", PK: true}, {Name: "a", Type: "text", Nullable: true}, {Name: "gone", Type: "int", Nullable: true}, {Name: "o", Type: "int", Nullable: true}},
		PrimaryKey:  []string{"id"},
		Indexes:     []db.Index{{Name: "t_pkey", Primary: true, Columns: []string{"id"}, Unique: true}, {Name: "old_idx", Columns: []string{"a"}}},
		ForeignKeys: []db.ForeignKey{{Name: "old_fk", Columns: []string{"o"}, RefTable: "p", RefColumns: []string{"id"}}}}
	nw := &db.TableDef{Schema: "public", Name: "t2",
		Columns: []db.Column{
			{Name: "id", OrigName: "id", Type: "integer"},
			{Name: "b", OrigName: "a", Type: "varchar(20)", Default: "'z'", HasDef: true},
			{Name: "o", OrigName: "o", Type: "int", Nullable: true},
			{Name: "fresh", Type: "int", Nullable: true}},
		PrimaryKey:  []string{"id", "fresh"},
		Indexes:     []db.Index{{Name: "t_pkey", Primary: true, Columns: []string{"id"}}, {Name: "new_idx", Columns: []string{"b"}}},
		ForeignKeys: []db.ForeignKey{{Name: "new_fk", Columns: []string{"o"}, RefSchema: "public", RefTable: "p", RefColumns: []string{"id"}, OnDelete: "SET NULL"}}}
	got, err := s.PlanTable(old, nw)
	if err != nil {
		t.Fatal(err)
	}
	T := `ALTER TABLE "public"."t" `
	want := []string{
		T + `DROP CONSTRAINT "old_fk"`,
		T + `DROP CONSTRAINT "t_pkey"`,
		`ALTER INDEX "public"."old_idx" RENAME TO "new_idx"`,
		T + `DROP COLUMN "gone"`,
		T + `RENAME COLUMN "a" TO "b"`,
		T + `ALTER COLUMN "b" TYPE varchar(20) USING "b"::varchar(20)`,
		T + `ALTER COLUMN "b" SET NOT NULL`,
		T + `ALTER COLUMN "b" SET DEFAULT 'z'`,
		T + `ADD COLUMN "fresh" int`,
		T + `ADD PRIMARY KEY ("id", "fresh")`,
		T + `ADD CONSTRAINT "new_fk" FOREIGN KEY ("o") REFERENCES "public"."p" ("id") ON DELETE SET NULL`,
		T + `RENAME TO "t2"`,
	}
	// "id" lost nullability info in the fixture (Nullable false both sides), so no NOT NULL change for it.
	if g := texts(got); strings.Join(g, "\n") != strings.Join(want, "\n") {
		t.Errorf("got:\n%s\nwant:\n%s", strings.Join(g, "\n"), strings.Join(want, "\n"))
	}
	if _, err := s.PlanTable(old, &db.TableDef{Name: "t", Columns: []db.Column{{Name: "x", OrigName: "nope", Type: "int"}}}); err == nil {
		t.Error("unknown OrigName must fail")
	}
	cp := *old
	cp.Columns = nil
	for _, c := range old.Columns {
		c.OrigName = c.Name
		cp.Columns = append(cp.Columns, c)
	}
	same, _ := s.PlanTable(old, &cp)
	if len(same) != 0 {
		t.Errorf("no-op diff produced %q", texts(same))
	}
}

func TestSearchableSkipsBinary(t *testing.T) {
	for typ, want := range map[string]bool{"text": true, "jsonb": true, "integer": true, "bytea": false, "tsvector": false} {
		if got := searchable(typ); got != want {
			t.Errorf("searchable(%q) = %v, want %v", typ, got, want)
		}
	}
}

// T-P2-08: the DDL view shows a serial as the table has it; a planned CREATE spells it serial so it gets its own sequence.
func TestColumnSQLSerialKeepsDefault(t *testing.T) {
	serial := db.Column{Name: "id", Type: "integer", Default: "nextval('shop.orders_id_seq'::regclass)", HasDef: true, Extra: "serial"}
	if got := columnSQL(serial); got != `"id" integer DEFAULT nextval('shop.orders_id_seq'::regclass) NOT NULL` {
		t.Errorf("serial: %s", got)
	}
	if got := newColumnSQL(serial); got != `"id" serial NOT NULL` {
		t.Errorf("planned serial: %s", got)
	}
	ident := db.Column{Name: "id", Type: "bigint", Extra: "GENERATED BY DEFAULT AS IDENTITY"}
	if got := newColumnSQL(ident); got != `"id" bigint GENERATED BY DEFAULT AS IDENTITY NOT NULL` {
		t.Errorf("identity: %s", got)
	}
	own := db.Column{Name: "id", Type: "integer", Default: "nextval('shared_seq'::regclass)", HasDef: true}
	if got := columnSQL(own); got != `"id" integer DEFAULT nextval('shared_seq'::regclass) NOT NULL` {
		t.Errorf("explicit sequence: %s", got)
	}
}

func TestPlanAlterFilledColumns(t *testing.T) {
	const always, byDefault, seq = "GENERATED ALWAYS AS IDENTITY", "GENERATED BY DEFAULT AS IDENTITY", "nextval('t_id_seq'::regclass)"
	const alter, number = `ALTER TABLE "public"."t" ALTER COLUMN "id" `, `SELECT setval(pg_get_serial_sequence('"public"."t"', 'id'), greatest(coalesce(max("id"), 0) + 1, 1), false) FROM "public"."t"`
	id := func(extra, def string, null bool) db.Column {
		return db.Column{Name: "id", OrigName: "id", Type: "integer", Extra: extra, Default: def, HasDef: def != "", Nullable: null}
	}
	for name, c := range map[string]struct {
		from, to db.Column
		want     []string // nil: refused
	}{
		"same":     {id(always, "", false), id("generated always as identity ", "", false), []string{}},
		"add":      {id("", "7", true), id(byDefault, "", false), []string{alter + "SET NOT NULL", alter + "DROP DEFAULT", alter + "ADD GENERATED BY DEFAULT AS IDENTITY", number}},
		"switch":   {id(always, "", false), id(byDefault, "", false), []string{alter + "SET GENERATED BY DEFAULT"}},
		"drop":     {id(always, "", false), id("", "3", true), []string{alter + "DROP IDENTITY", alter + "DROP NOT NULL", alter + "SET DEFAULT 3"}},
		"serial":   {id("serial", seq, false), id(always, "", false), []string{alter + "DROP DEFAULT", `DROP SEQUENCE "public"."t_id_seq"`, alter + "ADD GENERATED ALWAYS AS IDENTITY", number}},
		"toserial": {id("", "", false), id("serial", seq, false), []string{`CREATE SEQUENCE "public"."t_id_seq" AS integer OWNED BY "public"."t"."id"`, alter + `SET DEFAULT nextval('"public"."t_id_seq"'::regclass)`, number}},
		"owned":    {id("", seq, false), id("serial", seq, false), []string{`ALTER SEQUENCE "public"."t_id_seq" OWNED BY "public"."t"."id"`}},
		"notowned": {id("serial", seq, false), id("", seq, false), []string{`ALTER SEQUENCE "public"."t_id_seq" OWNED BY NONE`}},
		"plain":    {id("GENERATED ALWAYS AS (a) STORED", "", false), id("", "", false), []string{alter + "DROP EXPRESSION"}},
		"typo":     {id("", "", false), id("GENERATED SOMETIMES AS IDENTITY", "", false), nil},
		"computed": {id("", "", false), id("GENERATED ALWAYS AS (a) STORED", "", false), nil},
		"other":    {id("GENERATED ALWAYS AS (a) STORED", "", false), id("GENERATED ALWAYS AS (b) STORED", "", false), nil},
	} {
		st, err := (&session{schema: "public"}).PlanTable(&db.TableDef{Name: "t", Columns: []db.Column{c.from}}, &db.TableDef{Name: "t", Columns: []db.Column{c.to}})
		if (err != nil) != (c.want == nil) || !slices.Equal(texts(st), c.want) {
			t.Errorf("%s: %v\n%s", name, err, strings.Join(texts(st), "\n"))
		}
	}
	old, nw := id(always, "", false), id("", "", false)
	if _, err := (&session{schema: "public", crdb: true}).PlanTable(&db.TableDef{Name: "t", Columns: []db.Column{old}}, &db.TableDef{Name: "t", Columns: []db.Column{nw}}); err == nil {
		t.Error("planned on CockroachDB")
	}
}

func TestPlanAlterConstraintNames(t *testing.T) {
	old := &db.TableDef{Schema: "public", Name: "t", PrimaryKey: []string{"id"},
		Columns: []db.Column{{Name: "id", Type: "int", PK: true}, {Name: "email", Type: "text", Nullable: true}},
		Indexes: []db.Index{{Name: "t_email_key", Unique: true, Columns: []string{"email"}}, {Name: "plain", Columns: []string{"email"}}}}
	nw := &db.TableDef{Schema: "public", Name: "t", PrimaryKey: []string{"email"},
		Columns: []db.Column{{Name: "id", OrigName: "id", Type: "int"}, {Name: "email", OrigName: "email", Type: "text", Nullable: true}}}
	got, err := planAlter(old, nw, map[string]constraint{"t_email_key": {name: "email_uniq"}}, constraint{name: "my_pk"})
	if err != nil {
		t.Fatal(err)
	}
	g := strings.Join(texts(got), "\n")
	for _, w := range []string{`DROP CONSTRAINT "my_pk"`, `DROP CONSTRAINT "email_uniq"`, `DROP INDEX "public"."plain"`} {
		if !strings.Contains(g, w) {
			t.Errorf("missing %s in:\n%s", w, g)
		}
	}
	if strings.Contains(g, `DROP INDEX "public"."t_email_key"`) || strings.Contains(g, "t_pkey") {
		t.Errorf("wrong drops:\n%s", g)
	}
}

func TestReadOnlyRefusesWrites(t *testing.T) {
	s := &session{c: config.Connection{ReadOnly: true}}
	if _, err := s.Exec(context.Background(), "DROP TABLE t", 10); !errors.Is(err, errReadOnly) {
		t.Errorf("Exec: %v", err)
	}
	if err := s.Apply(context.Background(), []db.Statement{{Text: "DELETE FROM t"}}); !errors.Is(err, errReadOnly) {
		t.Errorf("Apply: %v", err)
	}
}

func TestDroppedClassification(t *testing.T) {
	if !dropped(fmt.Errorf("read: %w", io.EOF)) || !dropped(syscall.EPIPE) {
		t.Error("lost socket not detected")
	}
	if dropped(&pgconn.PgError{Code: "42P01"}) || dropped(errors.New("syntax")) {
		t.Error("server error treated as a dropped connection")
	}
}

func TestRetryOnlyWhenNothingWasSent(t *testing.T) {
	if retryable(fmt.Errorf("read: %w", io.EOF), 0) || retryable(syscall.EPIPE, 0) {
		t.Error("an EOF after the write must not replay a statement")
	}
	if retryable(errors.New("syntax"), 0) {
		t.Error("classification")
	}
}

func TestRetryOnTerminatedBackend(t *testing.T) {
	kill := fmt.Errorf("query: %w", &pgconn.PgError{Severity: "FATAL", Code: "57P01"})
	if !retryable(kill, 10*time.Millisecond) {
		t.Error("a backend terminated while idle must be retried")
	}
	if retryable(kill, 5*time.Second) {
		t.Error("a long-running statement killed by an administrator must not be replayed")
	}
	if retryable(&pgconn.PgError{Code: "42P01"}, 0) || retryable(&pgconn.PgError{Code: "40P01"}, 0) {
		t.Error("an ordinary server error is not a dropped connection")
	}
}

func TestEncodingOnlyUTF8(t *testing.T) {
	for enc, ok := range map[string]bool{"": true, "utf8": true, "UTF-8": true, "latin1": false, "SJIS": false} {
		_, err := connString(config.Connection{Host: "h", Encoding: enc}, "d")
		if (err == nil) != ok {
			t.Errorf("encoding %q: %v", enc, err)
		}
	}
}

func TestWantTx(t *testing.T) {
	plain := []db.Statement{{Text: "ALTER TABLE t ADD c int"}, {Text: "UPDATE t SET c = 1"}}
	if !wantTx(true, plain) || wantTx(false, plain) {
		t.Error("Transactions capability not honoured")
	}
	if wantTx(true, plain[:1]) {
		t.Error("one statement is its own implicit transaction: no BEGIN needed")
	}
	if wantTx(true, append(plain, db.Statement{Text: "CREATE INDEX CONCURRENTLY i ON t (c)"})) {
		t.Error("CONCURRENTLY cannot run in a transaction")
	}
}

func TestAtomic(t *testing.T) {
	pg := &session{caps: db.Capabilities{Transactions: true}}
	crdb, vertica := &session{caps: pg.caps, crdb: true}, &session{}
	for _, c := range []struct {
		s     *session
		stmts []string
		want  bool
	}{
		{pg, []string{"ALTER TABLE t RENAME a TO b", "ALTER TABLE t ALTER b TYPE int"}, true},
		{pg, []string{"ALTER TABLE t ADD c int", "CREATE INDEX CONCURRENTLY i ON t (c)"}, false},
		{pg, []string{"CREATE INDEX\nCONCURRENTLY i ON t (c)"}, false}, // leaves an invalid index
		{pg, []string{"CREATE DATABASE a"}, true},
		{pg, []string{"CREATE DATABASE a", "CREATE DATABASE b"}, false},
		{crdb, []string{"UPDATE t SET a = 1", "UPDATE t SET a = 2"}, true},
		{crdb, []string{"UPDATE t SET a = 1", "ALTER TABLE t ADD c int"}, false},
		{vertica, []string{"UPDATE t SET a = 1"}, true},
		{vertica, []string{"UPDATE t SET a = 1", "UPDATE t SET a = 2"}, false},
	} {
		var stmts []db.Statement
		for _, x := range c.stmts {
			stmts = append(stmts, db.Statement{Text: x})
		}
		if got := db.Atomic(c.s, stmts); got != c.want {
			t.Errorf("%q: %v", c.stmts, got)
		}
	}
}

func TestResetSQL(t *testing.T) {
	for name, want := range map[string]string{"": "DISCARD ALL", "postgres": "DISCARD ALL", "greenplum": "DISCARD ALL", "redshift": "RESET ALL", "vertica": ""} {
		if got := resetSQL(name); got != want {
			t.Errorf("%q: %q", name, got)
		}
	}
}

func TestConnStringIAM(t *testing.T) {
	c := config.Connection{Host: "h", User: "u", IAMAuth: true, Options: map[string]string{"region": "eu-west-1"}}
	cs, err := connString(c, "d")
	if err != nil || strings.Contains(cs, "region") || !strings.Contains(cs, "sslmode=require") {
		t.Errorf("%q %v", cs, err)
	}
	for _, m := range []string{"disable", "prefer"} {
		c.SSLMode = m
		if _, err := connString(c, "d"); err == nil {
			t.Errorf("iam + %s accepted", m)
		}
	}
}

func TestReadOnlyGatesKillAndPin(t *testing.T) {
	s := &session{c: config.Connection{ReadOnly: true}}
	if err := s.Kill(context.Background(), "1"); !errors.Is(err, errReadOnly) {
		t.Errorf("Kill: %v", err)
	}
	if _, err := (&pinned{session: s, c: &conn{}}).Exec(context.Background(), "DROP TABLE t", 10); !errors.Is(err, errReadOnly) {
		t.Errorf("pinned Exec: %v", err)
	}
}

// What PostgreSQL cannot change in a partitioned table is refused, and a partition is made from its table.
func TestPlanPartitions(t *testing.T) {
	def := func(p db.Partition, typ string) *db.TableDef {
		return &db.TableDef{Schema: "s", Name: "t", Columns: []db.Column{{Name: "a", OrigName: "a", Type: typ}}, Partition: p}
	}
	s, part := &session{}, db.Partition{ParentSchema: "s", Parent: "p", Bound: "DEFAULT"}
	for _, c := range [][2]*db.TableDef{
		{def(db.Partition{}, "int"), def(db.Partition{By: "LIST (a)"}, "int")}, {def(db.Partition{By: "LIST (a)"}, "int"), def(db.Partition{}, "int")},
		{def(db.Partition{By: "LIST (a)"}, "int"), def(db.Partition{By: "HASH (a)"}, "int")}, {def(db.Partition{By: "LIST (a)"}, "int"), def(db.Partition{By: "LIST (a)"}, "bigint")},
		{def(part, "int"), def(db.Partition{}, "int")}, {def(db.Partition{}, "int"), def(part, "int")}, {def(part, "int"), def(part, "bigint")},
		{def(part, "int"), def(db.Partition{ParentSchema: "s", Parent: "p", Bound: "FOR VALUES IN (1)"}, "int")}, {nil, def(db.Partition{Parent: "p", Foreign: true}, "int")},
	} {
		if st, err := s.PlanTable(c[0], c[1]); err == nil {
			t.Errorf("%+v to %+v: %v", c[0], c[1], texts(st))
		}
	}
	part.By = "LIST (a)"
	if st, err := s.PlanTable(nil, def(part, "int")); err != nil || !slices.Equal(texts(st), []string{`CREATE TABLE "s"."t" PARTITION OF "s"."p" DEFAULT PARTITION BY LIST (a)`}) {
		t.Errorf("%v %v", texts(st), err)
	}
}
