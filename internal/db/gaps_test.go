package db

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"webtuidb/internal/config"
)

// Tests of behaviour that had none: each is something a front end relies on.

func TestWritesRefused(t *testing.T) {
	for _, c := range []struct {
		dialect string
		stmts   []Statement
		want    bool
	}{
		{"postgres", nil, false},
		{"postgres", []Statement{{Text: "SELECT 1"}, {Text: "SHOW x"}}, false},
		{"postgres", []Statement{{Text: "SELECT 1"}, {Text: "DELETE FROM t"}}, true},
		{"postgres", []Statement{{Text: "SET x = 1", ReadOnly: true}}, false}, // the planner vouches for it
		{"postgres", []Statement{{Text: "SELECT 1; DROP TABLE t"}}, true},
		{"mysql", []Statement{{Text: "/*! DROP TABLE t */"}}, true}, // an executable comment is code
		{"redis", []Statement{{Text: "GET k"}}, false},
		{"redis", []Statement{{Text: "DEL k"}}, true},
		{"mongo", []Statement{{Text: "db.c.find({})"}}, false},
		{"mongo", []Statement{{Text: "db.c.deleteMany({})"}}, true},
	} {
		if got := WritesRefused(c.dialect, c.stmts); got != c.want {
			t.Errorf("WritesRefused(%s, %v) = %v", c.dialect, c.stmts, got)
		}
	}
}

func TestBulkUpdate(t *testing.T) {
	ref := ObjRef{Schema: "s", Name: "t"}
	fs := FilterSet{Filters: []Filter{{Column: "status", Op: "=", Value: "new", Enabled: true}, {Column: "n", Op: "IN", Value: "1, 2", Enabled: true}, {Column: "off", Op: "=", Value: "x"}}}
	st, err := BulkUpdate(PG, ref, fs, []KeyVal{{Col: "status", Val: "o'ld"}, {Col: "at", Val: Expr("now()")}, {Col: "note", Val: Null}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if st.Text != `UPDATE "s"."t" SET "status" = $1, "at" = now(), "note" = NULL WHERE "status" = $2 AND "n" IN ($3, $4)` {
		t.Errorf("text %s", st.Text)
	}
	if st.Display != `UPDATE "s"."t" SET "status" = 'o''ld', "at" = now(), "note" = NULL WHERE "status" = 'new' AND "n" IN ('1', '2')` {
		t.Errorf("display %s", st.Display)
	}
	if len(st.Args) != 4 || st.Args[0] != "o'ld" || st.Args[3] != "2" {
		t.Errorf("args %v", st.Args)
	}
	ch, _ := BulkUpdate(ClickHouse, ObjRef{Name: "t"}, fs, []KeyVal{{Col: "a", Val: "x"}}, nil)
	if !strings.HasPrefix(ch.Text, "ALTER TABLE `t` UPDATE `a` = ? WHERE ") {
		t.Errorf("clickhouse mutates: %s", ch.Text)
	}
	or := FilterSet{Or: true, Filters: []Filter{{Column: AnyColumn, Op: "Contains", Value: "x", Enabled: true}}}
	if st, err := BulkUpdate(MySQL, ObjRef{Name: "t"}, or, []KeyVal{{Col: "a", Val: "v"}}, []string{"a", "b"}); err != nil || !strings.Contains(st.Display, "LIKE '%x%'") || len(st.Args) != 3 {
		t.Errorf("any-column filter: %+v %v", st, err)
	}
	// updating every row has to be typed as a statement: the dialog never does it
	none := FilterSet{Filters: []Filter{{Column: "a", Op: "=", Value: "1"}}}
	if _, err := BulkUpdate(PG, ref, none, []KeyVal{{Col: "a", Val: "x"}}, nil); err == nil {
		t.Error("a bulk update without an active filter was planned")
	}
	if _, err := BulkUpdate(PG, ref, fs, nil, nil); err == nil {
		t.Error("a bulk update without columns was planned")
	}
	if _, err := BulkUpdate(PG, ref, FilterSet{Filters: []Filter{{Column: "a", Op: "BETWEEN", Value: "1", Enabled: true}}}, []KeyVal{{Col: "a", Val: "x"}}, nil); err == nil {
		t.Error("a broken filter was planned")
	}
}

type named struct {
	Driver
	name string
}

func (n named) Name() string { return n.name }

func TestRegistryLookup(t *testing.T) {
	Register(named{name: "zz-test-engine"})
	if d, err := Lookup("zz-test-engine"); err != nil || d.Name() != "zz-test-engine" {
		t.Errorf("%v %v", d, err)
	}
	_, err := Lookup("no-such-engine")
	if err == nil || !strings.Contains(err.Error(), `no driver "no-such-engine"`) || !strings.Contains(err.Error(), "zz-test-engine") {
		t.Errorf("the error lists what is compiled in: %v", err)
	}
}

func TestSmallContracts(t *testing.T) {
	if !(Column{PK: true}).RowKey() || (Column{PK: true, KeyNotUnique: true}).RowKey() || (Column{}).RowKey() {
		t.Error("RowKey: a sorting key that rows can share does not identify a row")
	}
	if (Statement{Text: "a", Display: "b"}).Shown() != "b" || (Statement{Text: "a"}).Shown() != "a" {
		t.Error("Shown falls back to Text")
	}
	if (Capabilities{Dialect: "mysql"}).ExplainMode() != "mysql" || (Capabilities{Dialect: "postgres", Explain: "text"}).ExplainMode() != "text" {
		t.Error("ExplainMode")
	}
	for _, c := range []struct {
		stmts []string
		open  bool
		want  bool
	}{
		{[]string{"BEGIN"}, false, true}, {[]string{"BEGIN", "COMMIT"}, false, false}, {[]string{"SELECT 1"}, true, true}, {[]string{"ROLLBACK"}, true, false},
		{[]string{"ROLLBACK TO SAVEPOINT s"}, true, true}, {[]string{"START TRANSACTION", "select 1"}, false, true}, {[]string{"BEGIN\n  x := 1;\nEND"}, false, false}, {nil, true, true},
	} {
		if got := TxAfter("postgres", c.open, c.stmts); got != c.want {
			t.Errorf("TxAfter(%v, %v) = %v", c.open, c.stmts, got)
		}
	}
	if !InTx(reporter{true}, false) || InTx(reporter{false}, true) || !InTx(nil, true) || InTx(nil, false) {
		t.Error("InTx: the server's answer wins over the guess; without one the guess stands")
	}
	when := time.Date(2024, 2, 29, 12, 0, 0, 123456000, time.UTC)
	for _, c := range []struct {
		d    Dialect
		v    any
		want string
	}{
		{PG, nil, "NULL"}, {PG, Null, "NULL"}, {PG, Default, "DEFAULT"}, {PG, Empty, "''"}, {PG, Expr("now()"), "now()"}, {PG, "a'b\\c", `'a''b\c'`}, {MySQL, "a'b\\c", `'a''b\\c'`},
		{PG, []byte{0xde, 0xad}, `'\xdead'`}, {PG, true, "TRUE"}, {PG, false, "FALSE"}, {PG, when, "'2024-02-29 12:00:00.123456'"}, {PG, int64(-3), "-3"}, {PG, 1.5, "1.5"},
	} {
		if got := c.d.Literal(c.v); got != c.want {
			t.Errorf("%s.Literal(%#v) = %s, want %s", c.d.Name, c.v, got, c.want)
		}
	}
}

type reporter struct{ in bool }

func (r reporter) InTx() bool { return r.in }

// reporter must be a Session for InTx's parameter; only InTx is ever called on it.
func (reporter) Caps() Capabilities                                                { return Capabilities{} }
func (reporter) ServerInfo() string                                                { return "" }
func (reporter) Ping(context.Context) error                                        { return nil }
func (reporter) Close() error                                                      { return nil }
func (reporter) Databases(context.Context) ([]string, error)                       { return nil, nil }
func (reporter) CurrentDatabase() string                                           { return "" }
func (reporter) UseDatabase(context.Context, string) error                         { return nil }
func (reporter) Schemas(context.Context) ([]string, error)                         { return nil, nil }
func (reporter) CurrentSchema() string                                             { return "" }
func (reporter) Objects(context.Context, string) ([]Object, error)                 { return nil, nil }
func (reporter) Columns(context.Context, ObjRef) ([]Column, error)                 { return nil, nil }
func (reporter) Indexes(context.Context, ObjRef) ([]Index, error)                  { return nil, nil }
func (reporter) Triggers(context.Context, ObjRef) ([]Trigger, error)               { return nil, nil }
func (reporter) ForeignKeys(context.Context, ObjRef) ([]ForeignKey, error)         { return nil, nil }
func (reporter) DDL(context.Context, ObjRef) (string, error)                       { return "", nil }
func (reporter) Script(context.Context, ScriptKind, ObjRef) (string, error)        { return "", nil }
func (reporter) Rows(context.Context, RowQuery) (*Result, error)                   { return nil, nil }
func (reporter) Count(context.Context, RowQuery, bool) (Count, error)              { return Count{}, nil }
func (reporter) Exec(context.Context, string, int) (*Result, error)                { return nil, nil }
func (reporter) Plan([]Change) ([]Statement, error)                                { return nil, nil }
func (reporter) PlanAdmin(AdminOp, ObjRef, map[string]string) ([]Statement, error) { return nil, nil }
func (reporter) PlanTable(*TableDef, *TableDef) ([]Statement, error)               { return nil, nil }
func (reporter) Apply(context.Context, []Statement) error                          { return nil }

func TestDialForWithoutATunnel(t *testing.T) {
	dial, closer, err := DialFor(context.Background(), config.Connection{Name: "c"})
	if err != nil || dial != nil || closer == nil {
		t.Fatalf("no SSH and no proxy means the driver's own dialer: %v %v", dial, err)
	}
	closer() // must be callable
	// an SSH block without a host is not a tunnel
	if dial, _, err := DialFor(context.Background(), config.Connection{SSH: &config.SSH{User: "u"}}); err != nil || dial != nil {
		t.Errorf("%v %v", dial, err)
	}
	dial, closer, err = DialFor(context.Background(), config.Connection{SocksProxy: "127.0.0.1:1"})
	if err != nil || dial == nil {
		t.Fatalf("a SOCKS proxy gives a dialer: %v", err)
	}
	closer()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := dial(ctx, "tcp", "db.internal:5432"); err == nil {
		t.Error("dialled through a proxy that is not there")
	}
}

func TestSSHKeyLoading(t *testing.T) {
	dir := t.TempDir()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(dir, "id_plain")
	os.WriteFile(plain, pem.EncodeToMemory(block), 0o600)
	if s, err := loadSigner(&config.SSH{Key: plain}); err != nil || s == nil {
		t.Fatalf("a plain key: %v", err)
	}
	enc, _ := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("hunter2"))
	locked := filepath.Join(dir, "id_locked")
	os.WriteFile(locked, pem.EncodeToMemory(enc), 0o600)
	old := AskPassphrase
	defer func() { AskPassphrase = old }()
	AskPassphrase = nil
	if _, err := loadSigner(&config.SSH{Key: locked}); err == nil || !strings.Contains(err.Error(), "encrypted") {
		t.Errorf("an encrypted key with nobody to ask: %v", err)
	}
	asked := ""
	AskPassphrase = func(path string) (string, error) { asked = path; return "hunter2", nil }
	if s, err := loadSigner(&config.SSH{Key: locked}); err != nil || s == nil || asked != locked {
		t.Errorf("the passphrase is asked for by key path: %v (asked %q)", err, asked)
	}
	AskPassphrase = func(string) (string, error) { return "wrong", nil }
	if _, err := loadSigner(&config.SSH{Key: locked}); err == nil || strings.Contains(err.Error(), "wrong") {
		t.Errorf("a wrong passphrase (and it is not echoed): %v", err)
	}
	if _, err := loadSigner(&config.SSH{Key: filepath.Join(dir, "missing")}); err == nil {
		t.Error("a missing key file")
	}
	os.WriteFile(filepath.Join(dir, "junk"), []byte("not a key"), 0o600)
	if _, err := loadSigner(&config.SSH{Key: filepath.Join(dir, "junk")}); err == nil {
		t.Error("a file that is not a key")
	}
	t.Setenv("HOME", dir)
	if expandHome("~/id_plain") != plain || expandHome("/abs/x") != "/abs/x" || expandHome("~user/x") != "~user/x" {
		t.Error("expandHome expands only a leading ~/")
	}
	if u, h, p := splitJump("me@bastion:2222"); u != "me" || h != "bastion" || p != 2222 {
		t.Errorf("splitJump %q %q %d", u, h, p)
	}
	if u, h, p := splitJump("bastion"); u != "" || h != "bastion" || p != 0 {
		t.Errorf("splitJump bare host %q %q %d", u, h, p)
	}
}

func TestBuildSelectSeek(t *testing.T) {
	ref := ObjRef{Kind: KindTable, Name: "t"}
	or := FilterSet{Or: true, Filters: []Filter{{Column: "a", Op: "=", Value: "1", Enabled: true}, {Column: "b", Op: "=", Value: "2", Enabled: true}}}
	sql, _, err := BuildSelect(PG, RowQuery{ObjRef: ref, Filters: or, Sort: []Sort{{Column: "id"}}, Limit: 10, Seek: &Seek{Column: "id", After: -7}}, []string{"id", "a", "b"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sql, `) AND "id" > -7 ORDER BY "id"`) || !strings.Contains(sql, " OR ") || !strings.Contains(sql, "WHERE (") {
		t.Errorf("the key condition must be ANDed with the whole OR group: %s", sql)
	}
	sql, _, _ = BuildSelect(MySQL, RowQuery{ObjRef: ref, Limit: 10, Seek: &Seek{Column: "we`ird", After: 9223372036854775807}}, nil)
	if !strings.Contains(sql, "WHERE `we``ird` > 9223372036854775807") {
		t.Errorf("no filters: %s", sql)
	}
	sql, _, _ = BuildSelect(CQL, RowQuery{ObjRef: ref, Limit: 10, Seek: &Seek{Column: "id", After: 1}}, nil)
	if strings.Contains(sql, ">") {
		t.Errorf("CQL cannot range over a partition key: %s", sql)
	}
	for _, d := range []string{"mongo", "redis", "partiql", "cql", ""} {
		if CanSeek(d) {
			t.Errorf("CanSeek(%q)", d)
		}
	}
}
