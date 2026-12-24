package snowflake

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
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

// fake answers the SQL API: reply picks the answer by statement text; everything received is recorded.
type fake struct {
	mu      sync.Mutex
	stmts   []string
	bodies  []map[string]any
	headers []http.Header
	paths   []string
	reply   func(stmt string, w http.ResponseWriter, r *http.Request)
}

const versionRow = `{"code":"090001","statementHandle":"h0","resultSetMetaData":{"rowType":[{"name":"V","type":"text"},{"name":"D","type":"text"},{"name":"S","type":"text"}],"partitionInfo":[{"rowCount":1}]},"data":[["9.1.0","DB1","PUBLIC"]]}`

func newFake(t *testing.T) (*fake, *httptest.Server) {
	f := &fake{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		stmt, _ := body["statement"].(string)
		f.mu.Lock()
		f.stmts, f.bodies, f.headers, f.paths = append(f.stmts, stmt), append(f.bodies, body), append(f.headers, r.Header.Clone()), append(f.paths, r.Method+" "+r.URL.RequestURI())
		reply := f.reply
		f.mu.Unlock()
		if strings.HasPrefix(stmt, "SELECT CURRENT_VERSION()") {
			w.Write([]byte(versionRow))
			return
		}
		if reply != nil {
			reply(stmt, w, r)
			return
		}
		w.Write([]byte(`{"code":"090001","message":"Statement executed successfully.","statementHandle":"h"}`))
	}))
	t.Cleanup(srv.Close)
	return f, srv
}

func (f *fake) last() (string, map[string]any, http.Header) {
	f.mu.Lock()
	defer f.mu.Unlock()
	i := len(f.stmts) - 1
	return f.stmts[i], f.bodies[i], f.headers[i]
}

func open(t *testing.T, srv *httptest.Server, mutate func(*config.Connection)) db.Session {
	t.Helper()
	c := config.Connection{Name: "sf", Driver: config.Snowflake, Host: srv.URL, User: "me", Password: "pat-secret", Options: map[string]string{"warehouse": "WH", "role": "R"}}
	if mutate != nil {
		mutate(&c)
	}
	s, err := (drv{}).Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func rows(types string, data string) string {
	return `{"code":"090001","statementHandle":"h1","resultSetMetaData":{"rowType":` + types + `,"partitionInfo":[{"rowCount":1}]},"data":` + data + `}`
}

func TestEndpoint(t *testing.T) {
	for _, c := range []struct {
		conn          config.Connection
		base, account string
	}{
		{config.Connection{Host: "myorg-acct"}, "https://myorg-acct.snowflakecomputing.com", "myorg-acct"},
		{config.Connection{Host: "xy12345.eu-central-1"}, "https://xy12345.eu-central-1.snowflakecomputing.com", "xy12345.eu-central-1"},
		{config.Connection{Host: "myorg-acct.snowflakecomputing.com"}, "https://myorg-acct.snowflakecomputing.com", "myorg-acct"},
		{config.Connection{Host: "http://127.0.0.1:8080"}, "http://127.0.0.1:8080", "127.0.0.1"},
		{config.Connection{Host: "localhost", Port: 9, Options: map[string]string{"account": "acct"}}, "http://localhost:9", "acct"},
		{config.Connection{Host: "proxy.internal:443", SSLMode: "require"}, "https://proxy.internal:443", "proxy.internal"},
	} {
		base, account, err := endpoint(c.conn)
		if err != nil || base != c.base || account != c.account {
			t.Errorf("%+v: %q %q %v", c.conn, base, account, err)
		}
	}
	for _, bad := range []config.Connection{{}, {Host: "ftp://x"}, {Host: "http://a/b"}} {
		if _, _, err := endpoint(bad); err == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
}

func TestOpenAndRequestShape(t *testing.T) {
	f, srv := newFake(t)
	s := open(t, srv, nil)
	if s.ServerInfo() != "Snowflake 9.1.0" || s.CurrentDatabase() != "DB1" || s.CurrentSchema() != "PUBLIC" {
		t.Errorf("%q %q %q", s.ServerInfo(), s.CurrentDatabase(), s.CurrentSchema())
	}
	if _, ok := s.(db.Pinner); ok {
		t.Error("the SQL API has no session to pin")
	}
	_, body, h := f.last()
	if h.Get("Authorization") != "Bearer pat-secret" || h.Get("X-Snowflake-Authorization-Token-Type") != "" || h.Get("User-Agent") == "" || h.Get("Accept") != "application/json" {
		t.Errorf("headers %v", h)
	}
	if body["warehouse"] != "WH" || body["role"] != "R" || body["database"] != nil {
		t.Errorf("first request %v", body)
	}
	s.Exec(ctx, "SELECT 1;", 0)
	stmt, body, _ := f.last()
	if stmt != "SELECT 1" || body["database"] != "DB1" || body["schema"] != "PUBLIC" || body["parameters"] != nil {
		t.Errorf("later requests carry the current database and schema, and no trailing ';': %q %v", stmt, body)
	}
	for name, c := range map[string]config.Connection{
		"no credentials": {Name: "x", Host: srv.URL, User: "u"},
		"key, no user":   {Name: "x", Host: srv.URL, SSLKey: "/k"},
		"missing key":    {Name: "x", Host: srv.URL, User: "u", SSLKey: "/no/such.p8"},
		"no host":        {Name: "x", Password: "t"},
	} {
		if _, err := (drv{}).Open(ctx, c, nil); err == nil {
			t.Errorf("%s: opened", name)
		}
	}
	f.reply = nil
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		w.Write([]byte(`{"code":"390144","message":"JWT token is invalid."}`))
	}))
	defer bad.Close()
	if _, err := (drv{}).Open(ctx, config.Connection{Name: "x", Host: bad.URL, Password: "very-secret"}, nil); err == nil || !strings.Contains(err.Error(), "JWT token is invalid") || strings.Contains(err.Error(), "very-secret") {
		t.Errorf("auth failure: %v", err)
	}
}

func TestValues(t *testing.T) {
	zero, two := 0, 2
	for _, c := range []struct {
		rt   rowType
		in   string
		want any
	}{
		{rowType{Type: "fixed", Scale: &zero}, "42", int64(42)}, {rowType{Type: "fixed", Scale: &two}, "1.50", "1.50"}, {rowType{Type: "FIXED"}, "-7", int64(-7)},
		{rowType{Type: "fixed", Scale: &zero}, "99999999999999999999999999999999999999", "99999999999999999999999999999999999999"},
		{rowType{Type: "real"}, "1.5", 1.5}, {rowType{Type: "real"}, "abc", "abc"}, {rowType{Type: "boolean"}, "true", true}, {rowType{Type: "boolean"}, "FALSE", false},
		{rowType{Type: "date"}, "18262", "2020-01-01"}, {rowType{Type: "date"}, "-1", "1969-12-31"}, {rowType{Type: "date"}, "2020-01-01", "2020-01-01"},
		{rowType{Type: "time"}, "82919.000000000", "23:01:59"}, {rowType{Type: "time"}, "1.500000000", "00:00:01.5"},
		{rowType{Type: "text"}, "18262", "18262"}, {rowType{Type: "variant"}, `{"a":1}`, `{"a":1}`}, {rowType{Type: "binary"}, "00ff", []byte{0, 255}}, {rowType{Type: "binary"}, "zz", "zz"},
		{rowType{Type: "timestamp_ntz"}, "2021-01-20 12:34:56", "2021-01-20 12:34:56"},
	} {
		if got := value(c.rt, c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("value(%s, %q) = %#v, want %#v", c.rt.Type, c.in, got, c.want)
		}
	}
	ts := value(rowType{Type: "timestamp_ntz"}, "1616173619.123456789").(time.Time)
	if ts.UnixNano() != 1616173619123456789 {
		t.Errorf("timestamp %v", ts)
	}
	tz := value(rowType{Type: "timestamp_tz"}, "1616173619.000000000 1500").(time.Time)
	if _, off := tz.Zone(); off != 3600 || tz.Unix() != 1616173619 {
		t.Errorf("timestamp with zone %v", tz)
	}
	if neg := value(rowType{Type: "timestamp_ntz"}, "-1.500000000").(time.Time); neg.UnixNano() != -1500000000 {
		t.Errorf("before the epoch %v", neg)
	}
	if ns := value(rowType{Type: "timestamp_ltz"}, "1611871777123456789").(time.Time); ns.UnixNano() != 1611871777123456789 {
		t.Errorf("nanosecond form %v", ns)
	}
	for v, want := range map[any]string{"it's": "'it''s'", `a\b`: `'a\\b'`, nil: "NULL", true: "TRUE", int64(5): "5"} {
		if got := lit(v); got != want {
			t.Errorf("lit(%#v) = %s", v, got)
		}
	}
	if lit([]byte{0, 255}) != "TO_BINARY('00ff', 'HEX')" {
		t.Error("binary literal")
	}
}

func TestQueryRowsPartitionsAndLimit(t *testing.T) {
	f, srv := newFake(t)
	s := open(t, srv, nil)
	f.reply = func(stmt string, w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if r.URL.Query().Get("partition") != "1" || !strings.HasSuffix(r.URL.Path, "/h1") {
				t.Errorf("partition request %s", r.URL)
			}
			w.Write([]byte(`{"data":[["3",null]]}`))
			return
		}
		w.Write([]byte(`{"code":"090001","statementHandle":"h1","resultSetMetaData":{"rowType":[{"name":"ID","type":"fixed","scale":0},{"name":"N","type":"text"}],"partitionInfo":[{"rowCount":2},{"rowCount":1}]},"data":[["1","a"],["2",null]]}`))
	}
	r, err := s.Exec(ctx, "SHOW TABLES", 0)
	if err != nil || len(r.Rows) != 3 || r.Rows[0][0] != int64(1) || r.Rows[1][1] != nil || r.Rows[2][0] != int64(3) || r.Columns[0].Type != "FIXED" {
		t.Fatalf("%+v %v", r, err)
	}
	gets := 0
	for _, p := range f.paths {
		if strings.HasPrefix(p, "GET") {
			gets++
		}
	}
	r, _ = s.Exec(ctx, "SHOW TABLES", 2)
	after := 0
	for _, p := range f.paths {
		if strings.HasPrefix(p, "GET") {
			after++
		}
	}
	if len(r.Rows) != 2 || !r.Truncated || after != gets {
		t.Errorf("a limit reached in the first partition fetches no more: rows %d truncated %v, %d extra requests", len(r.Rows), r.Truncated, after-gets)
	}
	s.Exec(ctx, "SELECT * FROM t", 10)
	stmt := ""
	for _, x := range f.stmts {
		if x != "" {
			stmt = x
		}
	}
	if stmt != "SELECT * FROM (SELECT * FROM t\n) AS \"manydb_page\" LIMIT 11 OFFSET 0" {
		t.Errorf("a plain SELECT is limited on the server: %q", stmt)
	}
}

func TestDMLStatsAndMessages(t *testing.T) {
	f, srv := newFake(t)
	s := open(t, srv, nil)
	f.reply = func(stmt string, w http.ResponseWriter, _ *http.Request) {
		switch {
		case strings.HasPrefix(stmt, "UPDATE"):
			w.Write([]byte(`{"code":"090001","statementHandle":"h","stats":{"numRowsInserted":0,"numRowsUpdated":4,"numRowsDeleted":0},"data":[["4","0"]],"resultSetMetaData":{"rowType":[{"name":"number of rows updated","type":"fixed"},{"name":"number of multi-joined rows updated","type":"fixed"}]}}`))
		case strings.HasPrefix(stmt, "DELETE"):
			w.Write([]byte(`{"code":"090001","statementHandle":"h","data":[["3"]],"resultSetMetaData":{"rowType":[{"name":"number of rows deleted","type":"fixed"}]}}`))
		default:
			w.Write([]byte(`{"code":"090001","statementHandle":"h","data":[["Table T successfully created."]],"resultSetMetaData":{"rowType":[{"name":"status","type":"text"}]}}`))
		}
	}
	if r, err := s.Exec(ctx, "UPDATE t SET a = 1", 0); err != nil || r.HasRows || r.Affected != 4 || r.Message != "4 rows affected" {
		t.Errorf("%+v %v", r, err)
	}
	if r, _ := s.Exec(ctx, "DELETE FROM t", 0); r.Affected != 3 {
		t.Errorf("count from the result row: %+v", r)
	}
	if r, _ := s.Exec(ctx, "CREATE TABLE t (a INT)", 0); r.Message != "Table T successfully created." {
		t.Errorf("ddl message: %+v", r)
	}
}

// A block is one statement for the server, and what it returns is a result and not a message (#583).
func TestBlockResult(t *testing.T) {
	f, srv := newFake(t)
	f.reply = func(_ string, w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"code":"090001","statementHandle":"h","resultSetMetaData":{"rowType":[{"name":"anonymous block","type":"text"}],"partitionInfo":[{"rowCount":1}]},"data":[["ann@example.com"]]}`))
	}
	s := open(t, srv, nil)
	const block = "BEGIN LET x := (SELECT email FROM c LIMIT 1); RETURN x; END"
	res, err := s.Exec(ctx, block, 10)
	if err != nil || !res.HasRows || len(res.Rows) != 1 || res.Rows[0][0] != "ann@example.com" || res.Message != "" {
		t.Fatalf("%+v %v", res, err)
	}
	if got, body, _ := f.last(); got != block || body["parameters"] != nil {
		t.Errorf("sent %q %v", got, body)
	}
}

func TestWaitThrottleErrorsAndCancel(t *testing.T) {
	f, srv := newFake(t)
	s := open(t, srv, nil)
	var n int
	f.reply = func(stmt string, w http.ResponseWriter, r *http.Request) {
		n++
		switch {
		case n == 1:
			w.WriteHeader(429)
			w.Write([]byte(`{"code":"000001","message":"Too many requests"}`))
		case n == 2:
			w.WriteHeader(202)
			w.Write([]byte(`{"code":"333334","message":"Asynchronous execution in progress.","statementHandle":"slow"}`))
		case n == 3:
			if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/slow") {
				t.Errorf("poll %s %s", r.Method, r.URL)
			}
			w.WriteHeader(202)
			w.Write([]byte(`{"code":"333334","statementHandle":"slow"}`))
		default:
			w.Write([]byte(rows(`[{"name":"A","type":"fixed","scale":0}]`, `[["1"]]`)))
		}
	}
	if r, err := s.Exec(ctx, "SELECT 1", 0); err != nil || len(r.Rows) != 1 || n != 4 {
		t.Fatalf("%+v %v after %d requests", r, err, n)
	}
	f.reply = func(_ string, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(422)
		w.Write([]byte(`{"code":"000904","message":"SQL compilation error: invalid identifier 'NOPE'","sqlState":"42000","statementHandle":"e"}`))
	}
	if _, err := s.Exec(ctx, "SELECT nope", 0); err == nil || !strings.Contains(err.Error(), "invalid identifier 'NOPE'") {
		t.Errorf("sql error: %v", err)
	}
	f.reply = func(_ string, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(408)
		w.Write([]byte(`{"code":"000630","message":"Statement reached its statement or warehouse timeout"}`))
	}
	if _, err := s.Exec(ctx, "SELECT 1", 0); err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Errorf("timeout: %v", err)
	}
	f.reply = func(_ string, w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(503)
		w.Write([]byte(`<html>unavailable</html>`))
	}
	if _, err := s.Exec(ctx, "SELECT 1", 0); err == nil || strings.Contains(err.Error(), "<html>") {
		t.Errorf("gateway error: %v", err)
	}
	cancelled := make(chan string, 1)
	f.reply = func(_ string, w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/cancel") {
			cancelled <- r.URL.Path
			w.Write([]byte(`{"code":"000604","message":"SQL execution canceled"}`))
			return
		}
		w.WriteHeader(202)
		w.Write([]byte(`{"code":"333334","statementHandle":"long"}`))
	}
	cctx, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	defer cancel()
	if _, err := s.Exec(cctx, "SELECT slow()", 0); err == nil {
		t.Fatal("no error after the deadline")
	}
	select {
	case p := <-cancelled:
		if p != "/api/v2/statements/long/cancel" {
			t.Errorf("cancel path %s", p)
		}
	case <-time.After(3 * time.Second):
		t.Error("the statement was left running on the server")
	}
}

func TestApplyTransactionAndInlining(t *testing.T) {
	f, srv := newFake(t)
	s := open(t, srv, nil)
	ref := db.ObjRef{Schema: "PUBLIC", Name: "T"}
	odd := "it's a\\b ? \"q\"\n漢"
	st, err := s.Plan([]db.Change{
		{Kind: db.Insert, ObjRef: ref, Set: []db.KeyVal{{Col: "A", Val: odd}, {Col: "B", Val: db.Null}, {Col: "C", Val: []byte{1, 255}}, {Col: "D", Val: db.Expr("CURRENT_DATE()")}}},
		{Kind: db.Update, ObjRef: ref, Key: []db.KeyVal{{Col: "ID", Val: int64(7)}, {Col: "X", Val: db.Null}}, Set: []db.KeyVal{{Col: "A", Val: db.Empty}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	stmt, body, _ := f.last()
	want := "BEGIN TRANSACTION;\n" +
		`INSERT INTO "PUBLIC"."T" ("A", "B", "C", "D") VALUES ('it''s a\\b ? "q"` + "\n" + `漢', NULL, TO_BINARY('01ff', 'HEX'), CURRENT_DATE());` + "\n" +
		`UPDATE "PUBLIC"."T" SET "A" = '' WHERE "ID" = 7 AND "X" IS NULL;` + "\nCOMMIT"
	if stmt != want {
		t.Errorf("script\n got %q\nwant %q", stmt, want)
	}
	if body["parameters"].(map[string]any)["MULTI_STATEMENT_COUNT"] != "4" || body["bindings"] != nil {
		t.Errorf("request %v", body)
	}
	// one statement needs no transaction wrapper; DDL in the batch runs statement by statement
	before := len(f.stmts)
	s.Apply(ctx, st[1:])
	if got, body, _ := f.last(); strings.Contains(got, "BEGIN") || body["parameters"] != nil || len(f.stmts) != before+1 {
		t.Errorf("single statement: %q", got)
	}
	n := 0
	f.reply = func(stmt string, w http.ResponseWriter, _ *http.Request) {
		if n++; n == 2 {
			w.WriteHeader(422)
			w.Write([]byte(`{"message":"Object 'GONE' does not exist"}`))
			return
		}
		w.Write([]byte(`{"code":"090001","statementHandle":"h"}`))
	}
	err = s.Apply(ctx, []db.Statement{{Text: "CREATE TABLE A (X INT)"}, {Text: "DROP TABLE GONE"}, {Text: "CREATE TABLE B (X INT)"}})
	if err == nil || !strings.Contains(err.Error(), "statement 2") || !strings.Contains(err.Error(), "1 of 3 statements were already applied") || n != 2 {
		t.Errorf("ddl batch: %v after %d requests", err, n)
	}
	if _, err := s.Plan([]db.Change{{Kind: db.Insert, ObjRef: ref}}); err == nil {
		t.Error("an empty insert must be refused: Snowflake has no DEFAULT VALUES")
	}
}

func TestCatalog(t *testing.T) {
	f, srv := newFake(t)
	s := open(t, srv, nil)
	f.reply = func(stmt string, w http.ResponseWriter, _ *http.Request) {
		text := `[{"name":"X","type":"text"}]`
		switch {
		case stmt == "SHOW DATABASES":
			w.Write([]byte(rows(`[{"name":"created_on","type":"timestamp_ltz"},{"name":"name","type":"text"}]`, `[["1.000000000","DB1"],["2.000000000","Other Db"]]`)))
		case strings.Contains(stmt, ".SCHEMATA WHERE"):
			w.Write([]byte(rows(text, `[["PUBLIC"],["STAGE"]]`)))
		case strings.Contains(stmt, ".SCHEMATA LIMIT"):
			if strings.Contains(stmt, `"GONE"`) {
				w.WriteHeader(422)
				w.Write([]byte(`{"message":"Database 'GONE' does not exist or not authorized."}`))
				return
			}
			w.Write([]byte(rows(text, `[["1"]]`)))
		case strings.Contains(stmt, ".TABLES WHERE TABLE_SCHEMA = 'PUBLIC' UNION"):
			w.Write([]byte(rows(`[{"name":"N","type":"text"},{"name":"T","type":"text"},{"name":"R","type":"fixed","scale":0}]`, `[["T","BASE TABLE","12"],["MV","MATERIALIZED VIEW",null],["S1","SEQUENCE",null],["V","VIEW",null]]`)))
		case strings.Contains(stmt, ".COLUMNS WHERE"):
			if strings.Contains(stmt, "'GHOST'") {
				w.Write([]byte(rows(text, `[]`)))
				return
			}
			w.Write([]byte(rows(`[{"name":"a","type":"text"},{"name":"b","type":"text"},{"name":"c","type":"fixed","scale":0},{"name":"d","type":"fixed","scale":0},{"name":"e","type":"fixed","scale":0},{"name":"f","type":"text"},{"name":"g","type":"text"},{"name":"h","type":"text"}]`,
				`[["ID","NUMBER",null,"38","0","NO",null,"YES"],["NAME","TEXT","100",null,null,"YES","'x'","NO"],["BODY","TEXT","16777216",null,null,"YES",null,"NO"],["OWNER","NUMBER",null,"10","2","YES",null,"NO"]]`)))
		case strings.HasPrefix(stmt, "SHOW PRIMARY KEYS"):
			w.Write([]byte(rows(`[{"name":"table_name","type":"text"},{"name":"column_name","type":"text"},{"name":"key_sequence","type":"fixed","scale":0}]`, `[["T","ID","1"]]`)))
		case strings.HasPrefix(stmt, "SHOW IMPORTED KEYS"):
			w.Write([]byte(rows(`[{"name":"pk_schema_name","type":"text"},{"name":"pk_table_name","type":"text"},{"name":"pk_column_name","type":"text"},{"name":"fk_column_name","type":"text"},{"name":"update_rule","type":"text"},{"name":"delete_rule","type":"text"},{"name":"fk_name","type":"text"}]`,
				`[["PUBLIC","U","ID","OWNER","NO ACTION","CASCADE","FK1"]]`)))
		case strings.HasPrefix(stmt, "SELECT GET_DDL("):
			w.Write([]byte(rows(text, `[["create or replace TABLE T (ID NUMBER);"]]`)))
		case strings.Contains(stmt, "SELECT ROW_COUNT"):
			w.Write([]byte(rows(`[{"name":"R","type":"fixed","scale":0}]`, `[["12"]]`)))
		default:
			w.Write([]byte(rows(text, `[]`)))
		}
	}
	if d, err := s.Databases(ctx); err != nil || !reflect.DeepEqual(d, []string{"DB1", "Other Db"}) {
		t.Errorf("databases %v %v", d, err)
	}
	if sc, err := s.Schemas(ctx); err != nil || !reflect.DeepEqual(sc, []string{"PUBLIC", "STAGE"}) {
		t.Errorf("schemas %v %v", sc, err)
	}
	objs, err := s.Objects(ctx, "")
	if err != nil || len(objs) != 4 || objs[0].Detail != "12 rows" || objs[1].Kind != db.KindMatView || objs[2].Kind != db.KindSequence || objs[3].Kind != db.KindView {
		t.Errorf("objects %+v %v", objs, err)
	}
	cols, err := s.Columns(ctx, db.ObjRef{Name: "T"})
	if err != nil || len(cols) != 4 {
		t.Fatalf("%+v %v", cols, err)
	}
	if !cols[0].PK || cols[0].Type != "NUMBER(38,0)" || cols[0].Extra != "AUTOINCREMENT" || cols[0].Nullable || cols[1].Type != "VARCHAR(100)" || cols[1].Default != "'x'" ||
		cols[2].Type != "VARCHAR" || cols[3].Type != "NUMBER(10,2)" || cols[3].FK == nil || cols[3].FK.RefTable != "U" || cols[3].FK.OnDelete != "CASCADE" {
		t.Errorf("columns %+v", cols)
	}
	if c, err := s.Columns(ctx, db.ObjRef{Name: "GHOST"}); err != nil || len(c) != 0 {
		t.Errorf("missing table: %v %v", c, err)
	}
	if d, err := s.DDL(ctx, db.ObjRef{Name: "T", Kind: db.KindTable}); err != nil || d != `create or replace TABLE "PUBLIC".T (ID NUMBER);` {
		t.Errorf("ddl %q %v", d, err)
	}
	if stmt, _, _ := f.last(); stmt != `SELECT GET_DDL('TABLE', '"DB1"."PUBLIC"."T"')` {
		t.Errorf("GET_DDL call %q", stmt)
	}
	if n, err := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "T"}}, true); err != nil || n.N != 12 || n.Exact {
		t.Errorf("estimate %+v %v", n, err)
	}
	if err := s.UseDatabase(ctx, "GONE"); err == nil || s.CurrentDatabase() != "DB1" || s.CurrentSchema() != "PUBLIC" {
		t.Errorf("a failed switch keeps the database: %v %q", err, s.CurrentDatabase())
	}
	if err := s.UseDatabase(ctx, "Other Db"); err != nil || s.CurrentDatabase() != "Other Db" {
		t.Fatalf("%v %q", err, s.CurrentDatabase())
	}
	s.Exec(ctx, "SELECT 1", 0)
	if _, body, _ := f.last(); body["database"] != "Other Db" {
		t.Errorf("requests follow the switch: %v", body)
	}
}

func TestDDLPlanningAndAdmin(t *testing.T) {
	_, srv := newFake(t)
	s := open(t, srv, nil)
	old := &db.TableDef{Schema: "PUBLIC", Name: "T", Columns: []db.Column{{Name: "ID", Type: "NUMBER(38,0)", PK: true}, {Name: "N", Type: "VARCHAR(10)", Nullable: true, Default: "'x'"}},
		ForeignKeys: []db.ForeignKey{{Name: "FK1", Columns: []string{"N"}, RefTable: "U", RefColumns: []string{"ID"}}}}
	next := &db.TableDef{Schema: "PUBLIC", Name: "T2", Columns: []db.Column{{Name: "ID", OrigName: "ID", Type: "NUMBER(38,0)"}, {Name: "LABEL", OrigName: "N", Type: "VARCHAR(50)"}, {Name: "X", Type: "FLOAT", Nullable: true, PK: true}}}
	st, err := s.PlanTable(old, next)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, x := range st {
		got = append(got, x.Text)
	}
	tb := `ALTER TABLE "PUBLIC"."T" `
	want := []string{tb + `DROP CONSTRAINT "FK1"`, tb + "DROP PRIMARY KEY", tb + `RENAME COLUMN "N" TO "LABEL"`, tb + `ALTER COLUMN "LABEL" SET DATA TYPE VARCHAR(50)`,
		tb + `ALTER COLUMN "LABEL" SET NOT NULL`, tb + `ALTER COLUMN "LABEL" DROP DEFAULT`, tb + `ADD COLUMN "X" FLOAT`, tb + `ADD PRIMARY KEY ("X")`, tb + `RENAME TO "T2"`}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("alter\n got %q\nwant %q", got, want)
	}
	if _, err := s.PlanTable(old, &db.TableDef{Schema: "PUBLIC", Name: "T", ForeignKeys: old.ForeignKeys, Columns: []db.Column{{Name: "ID", OrigName: "ID", Type: "NUMBER(38,0)", PK: true}, {Name: "N", OrigName: "N", Type: "VARCHAR(10)", Nullable: true, Default: "'y'"}}}); err == nil {
		t.Error("changing a default was planned")
	}
	if _, err := s.PlanTable(nil, &db.TableDef{Name: "T", Columns: old.Columns, Indexes: []db.Index{{Name: "I", Columns: []string{"N"}}}}); err == nil {
		t.Error("an index was planned")
	}
	for _, c := range []struct {
		op   db.AdminOp
		ref  db.ObjRef
		opts map[string]string
		want string
	}{
		{db.OpCreateDatabase, db.ObjRef{Name: `we"ird`}, nil, `CREATE DATABASE "we""ird"`},
		{db.OpRenameDatabase, db.ObjRef{Name: "A"}, map[string]string{"new_name": "B"}, `ALTER DATABASE "A" RENAME TO "B"`},
		{db.OpDropDatabase, db.ObjRef{Name: "A"}, nil, `DROP DATABASE "A"`},
		{db.OpClone, db.ObjRef{Schema: "S", Name: "T", Kind: db.KindTable}, map[string]string{"new_name": "C", "with_data": "true"}, `CREATE TABLE "S"."C" CLONE "S"."T"`},
		{db.OpClone, db.ObjRef{Schema: "S", Name: "T", Kind: db.KindTable}, map[string]string{"new_name": "C"}, `CREATE TABLE "S"."C" LIKE "S"."T"`},
		{db.OpRenameObject, db.ObjRef{Schema: "S", Name: "V", Kind: db.KindView}, map[string]string{"new_name": "W"}, `ALTER VIEW "S"."V" RENAME TO "W"`},
		{db.OpRenameObject, db.ObjRef{Schema: "S", Name: "T", Kind: db.KindTable}, map[string]string{"new_name": "W"}, `ALTER TABLE "S"."T" RENAME TO "W"`},
		{db.OpDropSchema, db.ObjRef{Schema: "S"}, map[string]string{"cascade": "true"}, `DROP SCHEMA "S" CASCADE`},
	} {
		st, err := s.PlanAdmin(c.op, c.ref, c.opts)
		if err != nil || len(st) != 1 || st[0].Text != c.want {
			t.Errorf("%s: %v %v, want %s", c.op, st, err, c.want)
		}
	}
	for _, op := range []db.AdminOp{db.OpCreateDatabase, db.OpRenameDatabase, db.OpRenameObject} {
		if _, err := s.PlanAdmin(op, db.ObjRef{Kind: db.KindTable}, nil); err == nil {
			t.Errorf("%s without a name was planned", op)
		}
	}
}

func TestReadOnly(t *testing.T) {
	f, srv := newFake(t)
	s := open(t, srv, func(c *config.Connection) { c.ReadOnly = true })
	before := len(f.stmts)
	for _, w := range []string{"DELETE FROM t", "CREATE TABLE x (a INT)", "COPY INTO t FROM @s", "CALL p()", "SELECT 1; DROP TABLE t", "PUT file:///x @s"} {
		if _, err := s.Exec(ctx, w, 0); err == nil {
			t.Errorf("read_only ran %q", w)
		}
	}
	if err := s.Apply(ctx, []db.Statement{{Text: "DELETE FROM t"}}); err == nil {
		t.Error("read_only applied a delete")
	}
	if len(f.stmts) != before {
		t.Errorf("%d write statements reached the server", len(f.stmts)-before)
	}
	if _, err := s.Exec(ctx, "SELECT $$ a ; b $$ // note", 0); err != nil {
		t.Errorf("a read with a dollar-quoted string and a // comment: %v", err)
	}
}

func TestKeyPairJWT(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	dir := t.TempDir()
	p8 := filepath.Join(dir, "key.p8")
	os.WriteFile(p8, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}), 0o600)
	f, srv := newFake(t)
	s := open(t, srv, func(c *config.Connection) {
		c.Password, c.SSLKey, c.User = "", p8, "my.user"
		c.Options = map[string]string{"account": "xy12345.eu-central-1"}
	})
	_ = s
	_, _, h := f.last()
	if h.Get("X-Snowflake-Authorization-Token-Type") != "KEYPAIR_JWT" {
		t.Errorf("token type %q", h.Get("X-Snowflake-Authorization-Token-Type"))
	}
	parts := strings.Split(strings.TrimPrefix(h.Get("Authorization"), "Bearer "), ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %v", parts)
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, 5, sum[:], sig); err != nil {
		t.Errorf("signature: %v", err)
	}
	raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]any
	json.Unmarshal(raw, &claims)
	pub, _ := x509.MarshalPKIXPublicKey(&key.PublicKey)
	fp := sha256.Sum256(pub)
	if claims["sub"] != "XY12345.MY.USER" || claims["iss"] != "XY12345.MY.USER.SHA256:"+base64.StdEncoding.EncodeToString(fp[:]) || claims["exp"].(float64)-claims["iat"].(float64) != 59*60 {
		t.Errorf("claims %v", claims)
	}
	for in, want := range map[string]string{"myorg-acct": "MYORG-ACCT", "xy12345.us-east-1.aws": "XY12345", "acct-xyz.global": "ACCT", "plain": "PLAIN"} {
		if got := jwtAccount(in); got != want {
			t.Errorf("jwtAccount(%q) = %q, want %q", in, got, want)
		}
	}
	kp := &keyPair{key: key, account: "a", user: "u"}
	now := time.Unix(1700000000, 0)
	kp.now = func() time.Time { return now }
	t1, _, _ := kp.token()
	now = now.Add(57 * time.Minute)
	t2, _, _ := kp.token()
	now = now.Add(2 * time.Minute)
	t3, _, _ := kp.token()
	if t1 != t2 || t3 == t1 {
		t.Error("the JWT is reused until a minute before it expires, then renewed")
	}
	os.WriteFile(filepath.Join(dir, "junk.p8"), []byte("nope"), 0o600)
	os.WriteFile(filepath.Join(dir, "enc.p8"), pem.EncodeToMemory(&pem.Block{Type: "ENCRYPTED PRIVATE KEY", Bytes: []byte{1}}), 0o600)
	for _, name := range []string{"junk.p8", "enc.p8", "missing.p8"} {
		if _, err := loadKey(filepath.Join(dir, name)); err == nil {
			t.Errorf("%s loaded", name)
		}
	}
	os.WriteFile(filepath.Join(dir, "pkcs1.pem"), pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}), 0o600)
	if _, err := loadKey(filepath.Join(dir, "pkcs1.pem")); err != nil {
		t.Errorf("a PKCS#1 key: %v", err)
	}
}
