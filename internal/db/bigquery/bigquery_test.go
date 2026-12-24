package bigquery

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
	"math"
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

// fake is a scripted BigQuery API: handlers by "METHOD path-suffix".
type fake struct {
	t     *testing.T
	mu    sync.Mutex
	calls []string
	auth  []string
	bodys []map[string]any
	h     map[string]func(w http.ResponseWriter, r *http.Request, body map[string]any)
}

func newFake(t *testing.T) (*fake, *httptest.Server) {
	f := &fake{t: t, h: map[string]func(http.ResponseWriter, *http.Request, map[string]any){}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		json.Unmarshal(raw, &body)
		key := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/bigquery/v2/projects/p")
		f.mu.Lock()
		f.calls = append(f.calls, key+"?"+r.URL.RawQuery)
		f.auth = append(f.auth, r.Header.Get("Authorization"))
		f.bodys = append(f.bodys, body)
		h := f.h[key]
		f.mu.Unlock()
		if h == nil {
			w.WriteHeader(404)
			w.Write([]byte(`{"error":{"code":404,"message":"Not found: ` + key + `"}}`))
			return
		}
		h(w, r, body)
	}))
	t.Cleanup(srv.Close)
	f.h["GET /datasets"] = func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		w.Write([]byte(`{"datasets":[{"datasetReference":{"datasetId":"main"}},{"datasetReference":{"datasetId":"other"}}]}`))
	}
	return f, srv
}

func (f *fake) open(t *testing.T, srv *httptest.Server, mutate func(*config.Connection)) db.Session {
	t.Helper()
	c := config.Connection{Name: "bq", Driver: config.BigQuery, Host: srv.URL, Database: "p", Password: "tok-123"}
	if mutate != nil {
		mutate(&c)
	}
	s, err := (drv{}).Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestOpenAndAuthHeader(t *testing.T) {
	f, srv := newFake(t)
	s := f.open(t, srv, nil)
	if s.CurrentDatabase() != "p" || s.CurrentSchema() != "main" || s.ServerInfo() != "BigQuery" {
		t.Errorf("db %q schema %q", s.CurrentDatabase(), s.CurrentSchema())
	}
	if f.auth[0] != "Bearer tok-123" {
		t.Errorf("auth header %q", f.auth[0])
	}
	if sc, err := s.Schemas(ctx); err != nil || !reflect.DeepEqual(sc, []string{"main", "other"}) {
		t.Errorf("%v %v", sc, err)
	}
	if _, ok := s.(db.Pinner); ok {
		t.Error("an HTTP API cannot pin a connection")
	}
	s2 := f.open(t, srv, func(c *config.Connection) { c.Options = map[string]string{"dataset": "other"}; c.Password = "" })
	if s2.CurrentSchema() != "other" {
		t.Errorf("options.dataset: %q", s2.CurrentSchema())
	}
	if last := f.auth[len(f.auth)-1]; last != "" && !strings.HasPrefix(last, "Bearer ") {
		t.Errorf("unexpected auth %q", last)
	}
	for name, c := range map[string]config.Connection{
		"no project": {Name: "x", Host: srv.URL},
		"bad host":   {Name: "x", Host: "ftp://h", Database: "p"},
		"bad creds":  {Name: "x", Host: srv.URL, Database: "p", Options: map[string]string{"credentials": "/no/such/file.json"}},
	} {
		if _, err := (drv{}).Open(ctx, c, nil); err == nil {
			t.Errorf("%s: opened", name)
		}
	}
	f.h["GET /datasets"] = func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.WriteHeader(403)
		w.Write([]byte(`{"error":{"code":403,"message":"Access Denied: Project p"}}`))
	}
	if _, err := (drv{}).Open(ctx, config.Connection{Name: "x", Host: srv.URL, Database: "p", Password: "secret-token"}, nil); err == nil ||
		!strings.Contains(err.Error(), "Access Denied") || strings.Contains(err.Error(), "secret-token") {
		t.Errorf("denied: %v", err)
	}
}

func TestEndpoint(t *testing.T) {
	for _, c := range []struct {
		conn config.Connection
		want string
	}{
		{config.Connection{}, "https://bigquery.googleapis.com/bigquery/v2"},
		{config.Connection{Host: "localhost", Port: 9050}, "http://localhost:9050/bigquery/v2"},
		{config.Connection{Host: "localhost:9050"}, "http://localhost:9050/bigquery/v2"},
		{config.Connection{Host: "https://bq.internal"}, "https://bq.internal/bigquery/v2"},
		{config.Connection{Host: "bq.internal", SSLMode: "require"}, "https://bq.internal/bigquery/v2"},
		{config.Connection{Host: "::1", Port: 9050}, "http://[::1]:9050/bigquery/v2"},
	} {
		if got, err := endpoint(c.conn); err != nil || got != c.want {
			t.Errorf("%+v: %q %v, want %q", c.conn, got, err, c.want)
		}
	}
	if _, err := endpoint(config.Connection{Host: "http://a/b"}); err == nil {
		t.Error("a path in the host was accepted")
	}
}

const twoRows = `{"jobComplete":true,"jobReference":{"jobId":"j1","location":"EU"},"schema":{"fields":[
 {"name":"id","type":"INTEGER"},{"name":"name","type":"STRING"},{"name":"ts","type":"TIMESTAMP"},{"name":"b","type":"BYTES"},{"name":"ok","type":"BOOLEAN"},
 {"name":"f","type":"FLOAT"},{"name":"n","type":"NUMERIC"},{"name":"arr","type":"INTEGER","mode":"REPEATED"},
 {"name":"st","type":"RECORD","fields":[{"name":"z","type":"INTEGER"},{"name":"a","type":"STRING"},{"name":"t","type":"TIMESTAMP"}]}]},
 "rows":[{"f":[{"v":"1"},{"v":"x"},{"v":"1577934245.123456"},{"v":"AP8="},{"v":"true"},{"v":"1.5"},{"v":"12345678901234567890.5"},{"v":[{"v":"1"},{"v":"2"}]},{"v":{"f":[{"v":"9"},{"v":"q"},{"v":"0.0"}]}}]},
         {"f":[{"v":"2"},{"v":null},{"v":null},{"v":null},{"v":null},{"v":null},{"v":null},{"v":[]},{"v":null}]}]%s}`

func TestQueryValuesPagingAndLimit(t *testing.T) {
	f, srv := newFake(t)
	s := f.open(t, srv, nil)
	f.h["POST /queries"] = func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.Write([]byte(strings.Replace(twoRows, "%s", `,"pageToken":"next"`, 1)))
	}
	pages := 0
	f.h["GET /queries/j1"] = func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		pages++
		if r.URL.Query().Get("pageToken") != "next" || r.URL.Query().Get("location") != "EU" {
			t.Errorf("page request %s", r.URL.RawQuery)
		}
		w.Write([]byte(`{"jobComplete":true,"rows":[{"f":[{"v":"3"},{"v":"y"},{"v":"-1.5"},{"v":""},{"v":"false"},{"v":"NaN"},{"v":"0"},{"v":[]},{"v":null}]}]}`))
	}
	r, err := s.Exec(ctx, "SELECT * FROM t", 0)
	if err != nil || len(r.Rows) != 3 || pages != 1 || r.Truncated {
		t.Fatalf("%+v %v pages=%d", r, err, pages)
	}
	types := []string{}
	for _, c := range r.Columns {
		types = append(types, c.Type)
	}
	if !reflect.DeepEqual(types, []string{"INT64", "STRING", "TIMESTAMP", "BYTES", "BOOL", "FLOAT64", "NUMERIC", "ARRAY<INT64>", "STRUCT<z INT64, a STRING, t TIMESTAMP>"}) {
		t.Errorf("types %v", types)
	}
	row := r.Rows[0]
	ts, _ := row[2].(time.Time)
	if row[0] != int64(1) || row[1] != "x" || ts.UnixNano() != 1577934245123456000 || !reflect.DeepEqual(row[3], []byte{0, 255}) || row[4] != true ||
		row[5] != 1.5 || row[6] != "12345678901234567890.5" || row[7] != "[1,2]" || row[8] != `{"z":9,"a":"q","t":"1970-01-01T00:00:00Z"}` {
		t.Errorf("row %#v", row)
	}
	for i, v := range r.Rows[1][1:7] {
		if v != nil {
			t.Errorf("NULL column %d is %#v", i+1, v)
		}
	}
	if r.Rows[1][7] != "[]" || r.Rows[1][8] != nil {
		t.Errorf("empty array / NULL struct: %#v %#v", r.Rows[1][7], r.Rows[1][8])
	}
	if ts, _ := r.Rows[2][2].(time.Time); ts.UnixNano() != -1500000000 {
		t.Errorf("a timestamp before 1970: %v", r.Rows[2][2])
	}
	// a limit stops reading and asks the server for one row more than it shows
	r, err = s.Exec(ctx, "SELECT * FROM t", 2)
	if err != nil || len(r.Rows) != 2 || !r.Truncated || pages != 1 {
		t.Errorf("limit: %d rows truncated=%v pages=%d %v", len(r.Rows), r.Truncated, pages, err)
	}
	var body map[string]any
	for i, c := range f.calls {
		if strings.HasPrefix(c, "POST /queries") {
			body = f.bodys[i]
		}
	}
	if body["maxResults"] != float64(3) || body["useLegacySql"] != false || body["defaultDataset"].(map[string]any)["datasetId"] != "main" {
		t.Errorf("request %v", body)
	}
}

func TestQueryWaitsErrorsAndDML(t *testing.T) {
	f, srv := newFake(t)
	s := f.open(t, srv, func(c *config.Connection) { c.Options = map[string]string{"location": "US"} })
	polls := 0
	f.h["POST /queries"] = func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		if body["location"] != "US" {
			t.Errorf("location not sent: %v", body)
		}
		w.Write([]byte(`{"jobComplete":false,"jobReference":{"jobId":"slow"}}`))
	}
	f.h["GET /queries/slow"] = func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		if polls++; polls < 3 {
			w.Write([]byte(`{"jobComplete":false}`))
			return
		}
		w.Write([]byte(`{"jobComplete":true,"numDmlAffectedRows":"7"}`))
	}
	r, err := s.Exec(ctx, "UPDATE t SET a = 1 WHERE true", 0)
	if err != nil || r.HasRows || r.Affected != 7 || r.Message != "7 rows affected" || polls != 3 {
		t.Errorf("%+v %v polls=%d", r, err, polls)
	}
	f.h["POST /queries"] = func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.WriteHeader(400)
		w.Write([]byte(`{"error":{"code":400,"message":"Syntax error: Unexpected identifier \"SELEC\" at [1:1]","status":"INVALID_ARGUMENT"}}`))
	}
	if _, err := s.Exec(ctx, "SELEC 1", 0); err == nil || !strings.Contains(err.Error(), "Syntax error") {
		t.Errorf("api error: %v", err)
	}
	f.h["POST /queries"] = func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.Write([]byte(`{"jobComplete":true,"errors":[{"message":"Quota exceeded"}]}`))
	}
	if _, err := s.Exec(ctx, "SELECT 1", 0); err == nil || !strings.Contains(err.Error(), "Quota") {
		t.Errorf("job error: %v", err)
	}
	f.h["POST /queries"] = func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.WriteHeader(502)
		w.Write([]byte(`<html>bad gateway</html>`))
	}
	if _, err := s.Exec(ctx, "SELECT 1", 0); err == nil || strings.Contains(err.Error(), "<html>") {
		t.Errorf("a proxy's HTML is not shown: %v", err)
	}
	f.h["POST /queries"] = func(w http.ResponseWriter, _ *http.Request, _ map[string]any) { w.Write([]byte(`not json`)) }
	if _, err := s.Exec(ctx, "SELECT 1", 0); err == nil {
		t.Error("garbage accepted")
	}
	f.h["POST /queries"] = func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.Write([]byte(`{"jobComplete":true,"schema":{}}`))
	}
	if r, err := s.Exec(ctx, "CREATE TABLE x (a INT64)", 0); err != nil || r.HasRows || r.Message != "OK" {
		t.Errorf("ddl: %+v %v", r, err)
	}
}

func TestCancelStopsTheJob(t *testing.T) {
	f, srv := newFake(t)
	s := f.open(t, srv, nil)
	cancelled := make(chan string, 1)
	f.h["POST /queries"] = func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.Write([]byte(`{"jobComplete":false,"jobReference":{"jobId":"long","location":"EU"}}`))
	}
	f.h["GET /queries/long"] = func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
		w.Write([]byte(`{"jobComplete":false}`))
	}
	f.h["POST /jobs/long/cancel"] = func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		cancelled <- r.URL.Query().Get("location")
		w.Write([]byte(`{}`))
	}
	cctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	if _, err := s.Exec(cctx, "SELECT slow()", 0); err == nil {
		t.Fatal("no error after the deadline")
	}
	select {
	case loc := <-cancelled:
		if loc != "EU" {
			t.Errorf("cancel went to location %q", loc)
		}
	case <-time.After(3 * time.Second):
		t.Error("the job was left running on the server")
	}
}

func TestParametersAndRetry(t *testing.T) {
	f, srv := newFake(t)
	s := f.open(t, srv, nil)
	f.h["GET /datasets/main/tables/t"] = func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.Write([]byte(`{"type":"TABLE","numRows":"5","schema":{"fields":[{"name":"id","type":"INTEGER","mode":"REQUIRED"},{"name":"name","type":"STRING","defaultValueExpression":"'x'"},
		 {"name":"amount","type":"NUMERIC"},{"name":"d","type":"DATE"},{"name":"ok","type":"BOOLEAN"},{"name":"raw","type":"BYTES"},{"name":"tags","type":"STRING","mode":"REPEATED"},{"name":"f","type":"FLOAT"}]},
		 "tableConstraints":{"primaryKey":{"columns":["id"]},"foreignKeys":[{"name":"fk1","referencedTable":{"datasetId":"other","tableId":"u"},"columnReferences":[{"referencingColumn":"name","referencedColumn":"n"}]}]}}`))
	}
	attempts := 0
	f.h["POST /queries"] = func(w http.ResponseWriter, _ *http.Request, body map[string]any) {
		attempts++
		ps, _ := body["queryParameters"].([]any)
		if len(ps) == 1 && ps[0].(map[string]any)["parameterType"].(map[string]any)["type"] == "STRING" {
			w.WriteHeader(400)
			w.Write([]byte(`{"error":{"message":"No matching signature for operator = for argument types: INT64, STRING"}}`))
			return
		}
		w.Write([]byte(`{"jobComplete":true,"schema":{"fields":[{"name":"id","type":"INTEGER"}]},"rows":[{"f":[{"v":"1"}]}]}`))
	}
	r, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "t"}, Limit: 10, Filters: db.FilterSet{Filters: []db.Filter{{Column: "id", Op: "=", Value: "1", Enabled: true}}}})
	if err != nil || len(r.Rows) != 1 || attempts != 2 {
		t.Fatalf("a numeric filter value is retried as a number: %v %v attempts=%d", r, err, attempts)
	}
	last := f.bodys[len(f.bodys)-1]
	if q := last["query"].(string); q != "SELECT * FROM `t` WHERE `id` = ? ORDER BY `id` LIMIT 10" {
		t.Errorf("query %q", q)
	}
	if p := last["queryParameters"].([]any)[0].(map[string]any); p["parameterType"].(map[string]any)["type"] != "INT64" || last["parameterMode"] != "POSITIONAL" {
		t.Errorf("parameter %v", p)
	}
	// text that does not look like a number is not retried: the error stands
	attempts = 0
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "t"}, Filters: db.FilterSet{Filters: []db.Filter{{Column: "id", Op: "=", Value: "abc", Enabled: true}}}}); err == nil || attempts != 1 {
		t.Errorf("err %v attempts %d", err, attempts)
	}

	cols, err := s.Columns(ctx, db.ObjRef{Name: "t"})
	if err != nil || len(cols) != 8 || !cols[0].PK || cols[0].Nullable || cols[1].Default != "'x'" || cols[6].Type != "ARRAY<STRING>" || cols[1].FK == nil || cols[1].FK.RefSchema != "other" {
		t.Fatalf("columns %+v %v", cols, err)
	}
	if n, err := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "t"}}, true); err != nil || n.N != 5 || n.Exact {
		t.Errorf("estimate from numRows: %+v %v", n, err)
	}
	st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: db.ObjRef{Name: "t"}, Key: []db.KeyVal{{Col: "id", Val: "7"}},
		Set: []db.KeyVal{{Col: "name", Val: "it's"}, {Col: "amount", Val: "1.50"}, {Col: "d", Val: "2020-01-02"}, {Col: "ok", Val: "true"}, {Col: "raw", Val: []byte{1}}, {Col: "f", Val: "2.5"}, {Col: "tags", Val: db.Null}}}})
	if err != nil {
		t.Fatal(err)
	}
	want := []any{"it's", typed{"NUMERIC", "1.50"}, typed{"DATE", "2020-01-02"}, true, []byte{1}, 2.5, int64(7)}
	if !reflect.DeepEqual(st[0].Args, want) {
		t.Errorf("typed args\n got %#v\nwant %#v", st[0].Args, want)
	}
	if st[0].Text != "UPDATE `main`.`t` SET `name` = ?, `amount` = ?, `d` = ?, `ok` = ?, `raw` = ?, `f` = ?, `tags` = NULL WHERE `id` = ?" ||
		!strings.Contains(st[0].Display, `'it\'s'`) && !strings.Contains(st[0].Display, `'it''s'`) || !strings.Contains(st[0].Display, "NUMERIC '1.50'") {
		t.Errorf("text %q\ndisplay %q", st[0].Text, st[0].Display)
	}
	for _, bad := range []db.KeyVal{{Col: "id", Val: "seven"}, {Col: "ok", Val: "maybe"}, {Col: "f", Val: "x"}, {Col: "tags", Val: "[a]"}} {
		if _, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: db.ObjRef{Name: "t"}, Key: []db.KeyVal{{Col: "id", Val: int64(1)}}, Set: []db.KeyVal{bad}}}); err == nil {
			t.Errorf("planned %+v", bad)
		}
	}
	if _, err := s.Plan([]db.Change{{Kind: db.Insert, ObjRef: db.ObjRef{Name: "t"}}}); err == nil {
		t.Error("BigQuery has no DEFAULT VALUES: an empty insert must be refused")
	}
	// Apply runs statement by statement and says what stayed applied
	n := 0
	f.h["POST /queries"] = func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		if n++; n == 2 {
			w.WriteHeader(400)
			w.Write([]byte(`{"error":{"message":"Table p.main.gone was not found"}}`))
			return
		}
		w.Write([]byte(`{"jobComplete":true,"numDmlAffectedRows":"1"}`))
	}
	err = s.Apply(ctx, []db.Statement{{Text: "DELETE FROM a WHERE true"}, {Text: "DELETE FROM gone WHERE true"}, {Text: "DELETE FROM c WHERE true"}})
	if err == nil || !strings.Contains(err.Error(), "statement 2") || !strings.Contains(err.Error(), "1 of 3 statements were already applied") || n != 2 {
		t.Errorf("partial apply: %v (requests %d)", err, n)
	}
}

func TestParamTypes(t *testing.T) {
	for _, c := range []struct {
		in  any
		typ string
		val any
	}{
		{"x", "STRING", "x"}, {int64(-5), "INT64", "-5"}, {7, "INT64", "7"}, {1.25, "FLOAT64", "1.25"}, {true, "BOOL", "true"}, {[]byte{0, 255}, "BYTES", "AP8="},
		{typed{"DATE", "2020-01-02"}, "DATE", "2020-01-02"}, {time.Date(2020, 1, 2, 3, 4, 5, 0, time.FixedZone("x", 3600)), "TIMESTAMP", "2020-01-02 02:04:05+00:00"},
		{nil, "STRING", nil}, {uint64(18446744073709551615), "NUMERIC", "18446744073709551615"},
	} {
		p, _ := param(c.in)
		if p["parameterType"].(map[string]string)["type"] != c.typ || p["parameterValue"].(map[string]any)["value"] != c.val {
			t.Errorf("param(%#v) = %v", c.in, p)
		}
	}
	got, changed := retyped([]any{"12", "1.5", "true", "abc", "", "1e3", int64(1), "0x10", " 5"})
	want := []any{int64(12), 1.5, true, "abc", "", 1000.0, int64(1), "0x10", " 5"}
	if !changed || !reflect.DeepEqual(got, want) {
		t.Errorf("retyped %#v", got)
	}
	if _, changed := retyped([]any{"abc", "NaNny"}); changed {
		t.Error("nothing looked like a number")
	}
}

func TestCatalogDDLAndAdmin(t *testing.T) {
	f, srv := newFake(t)
	s := f.open(t, srv, nil)
	page := 0
	f.h["GET /datasets/main/tables"] = func(w http.ResponseWriter, r *http.Request, _ map[string]any) {
		if page++; r.URL.Query().Get("pageToken") == "" {
			w.Write([]byte(`{"tables":[{"tableReference":{"tableId":"t"},"type":"TABLE"},{"tableReference":{"tableId":"v"},"type":"VIEW"}],"nextPageToken":"p2"}`))
			return
		}
		w.Write([]byte(`{"tables":[{"tableReference":{"tableId":"mv"},"type":"MATERIALIZED_VIEW"},{"tableReference":{"tableId":"ext"},"type":"EXTERNAL"},{"tableReference":{"tableId":"odd"},"type":"SOMETHING_NEW"}]}`))
	}
	objs, err := s.Objects(ctx, "")
	if err != nil || len(objs) != 5 || page != 2 {
		t.Fatalf("%v %v pages=%d", objs, err, page)
	}
	if objs[1].Kind != db.KindView || objs[2].Kind != db.KindMatView || objs[3].Kind != db.KindTable || objs[3].Detail != "external" || objs[4].Kind != db.KindTable {
		t.Errorf("kinds %+v", objs)
	}
	f.h["GET /datasets/main/tables/v"] = func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.Write([]byte(`{"type":"VIEW","view":{"query":"SELECT 1 AS a"},"schema":{"fields":[{"name":"a","type":"INTEGER"}]}}`))
	}
	f.h["GET /datasets/main/tables/t"] = func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		w.Write([]byte(`{"type":"TABLE","schema":{"fields":[{"name":"id","type":"INTEGER","mode":"REQUIRED"},{"name":"n","type":"STRING"}]},"tableConstraints":{"primaryKey":{"columns":["id"]}}}`))
	}
	if d, err := s.DDL(ctx, db.ObjRef{Name: "v", Kind: db.KindView}); err != nil || d != "CREATE VIEW `main`.`v` AS\nSELECT 1 AS a;" {
		t.Errorf("view ddl %q %v", d, err)
	}
	d, err := s.DDL(ctx, db.ObjRef{Name: "t", Kind: db.KindTable})
	if err != nil || d != "CREATE TABLE `main`.`t` (\n  `id` INT64 NOT NULL,\n  `n` STRING,\n  PRIMARY KEY (`id`) NOT ENFORCED\n);" {
		t.Errorf("table ddl %q %v", d, err)
	}
	if _, err := s.DDL(ctx, db.ObjRef{Name: "ghost", Kind: db.KindTable}); err == nil || !strings.Contains(err.Error(), "Not found") {
		t.Errorf("missing table: %v", err)
	}
	old := &db.TableDef{Name: "t", Columns: []db.Column{{Name: "id", Type: "INT64", PK: true}, {Name: "n", Type: "STRING", Nullable: true}}}
	next := &db.TableDef{Name: "t2", Columns: []db.Column{{Name: "id", OrigName: "id", Type: "INT64", PK: true}, {Name: "label", OrigName: "n", Type: "STRING", Nullable: true, Default: "'x'"}, {Name: "x", Type: "FLOAT64", Nullable: true}}}
	st, err := s.PlanTable(old, next)
	if err != nil {
		t.Fatal(err)
	}
	var texts []string
	for _, x := range st {
		texts = append(texts, x.Text)
	}
	want := []string{"ALTER TABLE `main`.`t` RENAME COLUMN `n` TO `label`", "ALTER TABLE `main`.`t` ALTER COLUMN `label` SET DEFAULT 'x'",
		"ALTER TABLE `main`.`t` ADD COLUMN `x` FLOAT64", "ALTER TABLE `main`.`t` RENAME TO `t2`"}
	if !reflect.DeepEqual(texts, want) {
		t.Errorf("alter\n got %q\nwant %q", texts, want)
	}
	for name, n := range map[string]*db.TableDef{
		"required": {Name: "t", Columns: []db.Column{{Name: "id", OrigName: "id", Type: "INT64", PK: true}, {Name: "n", OrigName: "n", Type: "STRING"}}},
		"key":      {Name: "t", Columns: []db.Column{{Name: "id", OrigName: "id", Type: "INT64"}, {Name: "n", OrigName: "n", Type: "STRING", Nullable: true}}},
		"index":    {Name: "t", Columns: next.Columns[:2], Indexes: []db.Index{{Name: "i", Columns: []string{"id"}}}},
	} {
		if _, err := s.PlanTable(old, n); err == nil {
			t.Errorf("%s change was planned", name)
		}
	}
	for _, c := range []struct {
		op   db.AdminOp
		ref  db.ObjRef
		opts map[string]string
		want string
	}{
		{db.OpClone, db.ObjRef{Schema: "main", Name: "t", Kind: db.KindTable}, map[string]string{"new_name": "c", "with_data": "true"}, "CREATE TABLE `main`.`c` COPY `main`.`t`"},
		{db.OpClone, db.ObjRef{Schema: "main", Name: "t", Kind: db.KindTable}, map[string]string{"new_name": "c"}, "CREATE TABLE `main`.`c` LIKE `main`.`t`"},
		{db.OpDropObject, db.ObjRef{Schema: "main", Name: "mv", Kind: db.KindMatView}, nil, "DROP MATERIALIZED VIEW `main`.`mv`"},
		{db.OpCreateSchema, db.ObjRef{Name: "fresh"}, nil, "CREATE SCHEMA `fresh`"},
		{db.OpDropSchema, db.ObjRef{Schema: "old"}, map[string]string{"cascade": "true"}, "DROP SCHEMA `old` CASCADE"},
		{db.OpTruncate, db.ObjRef{Schema: "main", Name: "we`ird"}, nil, "TRUNCATE TABLE `main`.`we\\`ird`"},
	} {
		st, err := s.PlanAdmin(c.op, c.ref, c.opts)
		if err != nil || len(st) != 1 || st[0].Text != c.want {
			t.Errorf("%s: %v %v, want %s", c.op, st, err, c.want)
		}
	}
	for _, op := range []db.AdminOp{db.OpCreateDatabase, db.OpDropDatabase, db.OpRenameDatabase} {
		if _, err := s.PlanAdmin(op, db.ObjRef{Name: "x"}, nil); err == nil {
			t.Errorf("%s was planned", op)
		}
	}
	if _, err := s.PlanAdmin(db.OpRenameObject, db.ObjRef{Name: "v", Kind: db.KindView}, map[string]string{"new_name": "w"}); err == nil {
		t.Error("renamed a view")
	}
	if !s.Caps().NoDatabases {
		t.Error("the menus offer to create a database, which is refused")
	}
}

func TestReadOnly(t *testing.T) {
	f, srv := newFake(t)
	s := f.open(t, srv, func(c *config.Connection) { c.ReadOnly = true })
	posts := 0
	f.h["POST /queries"] = func(w http.ResponseWriter, _ *http.Request, _ map[string]any) {
		posts++
		w.Write([]byte(`{"jobComplete":true,"schema":{"fields":[{"name":"a","type":"INTEGER"}]},"rows":[]}`))
	}
	if _, err := s.Exec(ctx, "SELECT 1 # note", 0); err != nil {
		t.Fatal(err)
	}
	for _, w := range []string{"DELETE FROM t WHERE true", "CREATE TABLE x (a INT64)", "EXPORT DATA OPTIONS(uri='gs://b/x') AS SELECT 1", "SELECT 1; DROP TABLE t", "MERGE t USING s ON false WHEN NOT MATCHED THEN INSERT ROW"} {
		if _, err := s.Exec(ctx, w, 0); err == nil {
			t.Errorf("read_only ran %q", w)
		}
	}
	if err := s.Apply(ctx, []db.Statement{{Text: "DELETE FROM t WHERE true"}}); err == nil {
		t.Error("read_only applied a delete")
	}
	if posts != 1 {
		t.Errorf("%d statements reached the server, want 1", posts)
	}
}

func TestServiceAccountAndUserTokens(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	der, _ := x509.MarshalPKCS8PrivateKey(key)
	pemKey := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	grants := 0
	var form map[string][]string
	tok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		grants++
		r.ParseForm()
		form = r.PostForm
		if r.PostForm.Get("refresh_token") == "revoked" {
			w.WriteHeader(400)
			w.Write([]byte(`{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`))
			return
		}
		w.Write([]byte(`{"access_token":"at-` + strings.Repeat("x", grants) + `","expires_in":3600}`))
	}))
	defer tok.Close()
	dir := t.TempDir()
	write := func(name string, v any) string {
		b, _ := json.Marshal(v)
		p := filepath.Join(dir, name)
		os.WriteFile(p, b, 0o600)
		return p
	}
	sa := write("sa.json", map[string]string{"type": "service_account", "client_email": "svc@p.iam.gserviceaccount.com", "private_key": pemKey, "private_key_id": "kid1", "token_uri": tok.URL})
	src, err := source(config.Connection{Options: map[string]string{"credentials": sa}})
	if err != nil {
		t.Fatal(err)
	}
	ft := src.(*fileToken)
	now := time.Unix(1700000000, 0)
	ft.now = func() time.Time { return now }
	got, err := src.Token(ctx, http.DefaultClient)
	if err != nil || got != "at-x" {
		t.Fatalf("%q %v", got, err)
	}
	parts := strings.Split(form["assertion"][0], ".")
	if len(parts) != 3 || form["grant_type"][0] != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
		t.Fatalf("assertion %v", form)
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, 5 /* crypto.SHA256 */, sum[:], sig); err != nil {
		t.Errorf("signature does not verify: %v", err)
	}
	claimsRaw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var claims map[string]any
	json.Unmarshal(claimsRaw, &claims)
	if claims["iss"] != "svc@p.iam.gserviceaccount.com" || claims["aud"] != tok.URL || claims["scope"] != scope || claims["exp"].(float64)-claims["iat"].(float64) != 3600 {
		t.Errorf("claims %v", claims)
	}
	// cached until a minute before expiry, then fetched again
	now = now.Add(58 * time.Minute)
	if got, _ := src.Token(ctx, http.DefaultClient); got != "at-x" || grants != 1 {
		t.Errorf("token was not cached: %q after %d grants", got, grants)
	}
	now = now.Add(90 * time.Second)
	if got, _ := src.Token(ctx, http.DefaultClient); got != "at-xx" || grants != 2 {
		t.Errorf("token was not renewed: %q after %d grants", got, grants)
	}

	user := write("user.json", map[string]string{"type": "authorized_user", "client_id": "cid", "client_secret": "cs", "refresh_token": "rt", "token_uri": tok.URL})
	src, _ = source(config.Connection{Options: map[string]string{"credentials": user}})
	if got, err := src.Token(ctx, http.DefaultClient); err != nil || !strings.HasPrefix(got, "at-") || form["refresh_token"][0] != "rt" || form["client_id"][0] != "cid" {
		t.Errorf("refresh flow %q %v %v", got, err, form)
	}
	revoked := write("rev.json", map[string]string{"type": "authorized_user", "client_id": "cid", "refresh_token": "revoked", "token_uri": tok.URL})
	src, _ = source(config.Connection{Options: map[string]string{"credentials": revoked}})
	if _, err := src.Token(ctx, http.DefaultClient); err == nil || !strings.Contains(err.Error(), "revoked") {
		t.Errorf("revoked: %v", err)
	}
	for name, v := range map[string]any{
		"unknown type": map[string]string{"type": "external_account"}, "no key": map[string]string{"type": "service_account", "client_email": "a"},
		"no refresh": map[string]string{"type": "authorized_user", "client_id": "c"},
	} {
		if _, err := source(config.Connection{Options: map[string]string{"credentials": write("bad.json", v)}}); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	os.WriteFile(filepath.Join(dir, "junk.json"), []byte("{not json"), 0o600)
	if _, err := source(config.Connection{Options: map[string]string{"credentials": filepath.Join(dir, "junk.json")}}); err == nil {
		t.Error("junk accepted")
	}
	badKey := write("badkey.json", map[string]string{"type": "service_account", "client_email": "a", "private_key": "not pem", "token_uri": tok.URL})
	src, _ = source(config.Connection{Options: map[string]string{"credentials": badKey}})
	if _, err := src.Token(ctx, http.DefaultClient); err == nil {
		t.Error("a key that is not PEM signed something")
	}
}

func TestCredentialLookupOrder(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", "")
	if _, err := source(config.Connection{}); err == nil || !strings.Contains(err.Error(), "gcloud") {
		t.Errorf("no credentials anywhere, Google's endpoint: %v", err)
	}
	if src, err := source(config.Connection{Host: "localhost"}); err != nil || src.(staticToken) != "" {
		t.Errorf("an emulator host needs no credentials: %v %v", src, err)
	}
	if src, _ := source(config.Connection{Password: "tok"}); src.(staticToken) != "tok" {
		t.Error("the password is the access token")
	}
	os.MkdirAll(filepath.Join(home, ".config", "gcloud"), 0o700)
	os.WriteFile(filepath.Join(home, ".config", "gcloud", "application_default_credentials.json"), []byte(`{"type":"authorized_user","client_id":"c","refresh_token":"r"}`), 0o600)
	src, err := source(config.Connection{})
	if err != nil || src.(*fileToken).creds.TokenURI != "https://oauth2.googleapis.com/token" {
		t.Errorf("gcloud's default file: %v %v", src, err)
	}
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", filepath.Join(home, "missing.json"))
	if _, err := source(config.Connection{Host: "localhost"}); err == nil {
		t.Error("an explicit file that is missing must be an error, even for an emulator")
	}
}

func TestTimestampInExponentForm(t *testing.T) {
	got, _ := scalar("TIMESTAMP", "1.714979289123456E9").(time.Time)
	if want := time.Date(2024, 5, 6, 7, 8, 9, 123456000, time.UTC); !got.Equal(want) {
		t.Errorf("got %v", got.Format(time.RFC3339Nano))
	}
}

// #860: the conditions on the columns that = does not compare.
func TestKeyed(t *testing.T) {
	types := map[string]string{"id": "INT64", "l": "ARRAY<STRUCT<k STRING, d DATE>>", "s": "STRUCT<a INT64>", "j": "JSON", "g": "GEOGRAPHY", "f": "FLOAT64", "e": "ARRAY<STRING>", "n": "STRUCT<a INT64>"}
	got, err := keyed([]db.KeyVal{{Col: "id", Val: int64(1)}, {Col: "l", Val: `[{"k":"it's","d":"2024-01-02"}]`}, {Col: "s", Val: `{"a":1}`}, {Col: "j", Val: `{"x":1}`},
		{Col: "g", Val: "POINT(1 2)"}, {Col: "f", Val: math.NaN()}, {Col: "e", Val: "[]"}, {Col: "n", Val: db.Null}}, types)
	if err != nil {
		t.Fatal(err)
	}
	st, err := db.PlanSQL(dialect, []db.Change{{Kind: db.Delete, ObjRef: db.ObjRef{Schema: "main", Name: "t"}, Key: got}})
	if err != nil {
		t.Fatal(err)
	}
	want := "DELETE FROM `main`.`t` WHERE `id` = ? AND TO_JSON_STRING(`l`) = TO_JSON_STRING(ARRAY<STRUCT<`k` STRING, `d` DATE>>[STRUCT<`k` STRING, `d` DATE>('it\\'s', DATE '2024-01-02')])" +
		" AND TO_JSON_STRING(`s`) = TO_JSON_STRING(STRUCT<`a` INT64>(1)) AND TO_JSON_STRING(`j`) = TO_JSON_STRING(JSON '{\"x\":1}') AND ST_ASTEXT(`g`) = ? AND IS_NAN(`f`)" +
		" AND (`e` IS NULL OR ARRAY_LENGTH(`e`) = 0) AND `n` IS NULL"
	if st[0].Text != want || !reflect.DeepEqual(st[0].Args, []any{int64(1), "POINT(1 2)"}) {
		t.Errorf("got  %s %v\nwant %s", st[0].Text, st[0].Args, want)
	}
	if _, err := keyed([]db.KeyVal{{Col: "s", Val: "•••"}}, types); err == nil || !strings.Contains(err.Error(), "cannot be found by its column s") {
		t.Errorf("a value that is no record: %v", err)
	}
}
