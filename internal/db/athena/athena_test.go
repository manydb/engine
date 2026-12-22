package athena

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

var ctx = context.Background()

const secret = "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"

// fake answers the JSON 1.1 protocol. answer decides the result of a query by its text.
type fake struct {
	*httptest.Server
	mu       sync.Mutex
	calls    []string // "Action {body}"
	auth     []string
	throttle int
	running  bool // queries never end
	answer   func(sql string) (state, reason string, pages []string)
}

func newFake(t *testing.T) *fake {
	f := &fake{answer: func(string) (string, string, []string) {
		return "SUCCEEDED", "", []string{page("", "bigint:n", "n", "1")}
	}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

// page renders one GetQueryResults answer; "\x00" is NULL.
func page(next, cols string, rows ...string) string {
	info := []map[string]string{}
	for _, c := range strings.Split(cols, ",") {
		typ, name, _ := strings.Cut(c, ":")
		info = append(info, map[string]string{"Name": name, "Type": typ})
	}
	rs := []any{}
	for _, r := range rows {
		data := []any{}
		for _, v := range strings.Split(r, "|") {
			if v == "\x00" {
				data = append(data, map[string]any{})
			} else {
				data = append(data, map[string]any{"VarCharValue": v})
			}
		}
		rs = append(rs, map[string]any{"Data": data})
	}
	out := map[string]any{"UpdateCount": 0, "ResultSet": map[string]any{"Rows": rs, "ResultSetMetadata": map[string]any{"ColumnInfo": info}}}
	if next != "" {
		out["NextToken"] = next
	}
	b, _ := json.Marshal(out)
	return string(b)
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	action := strings.TrimPrefix(r.Header.Get("X-Amz-Target"), "AmazonAthena.")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls, f.auth = append(f.calls, action+" "+string(raw)), append(f.auth, r.Header.Get("Authorization"))
	fail := func(typ, msg string) {
		w.WriteHeader(400)
		fmt.Fprintf(w, `{"__type":%q,"message":%q}`, typ, msg)
	}
	if r.Header.Get("X-Amz-Security-Token") == "expired-session-token" {
		fail("com.amazon.coral.service#ExpiredTokenException", "The security token included in the request is expired")
		return
	}
	if f.throttle > 0 {
		f.throttle--
		fail("ThrottlingException", "Rate exceeded")
		return
	}
	var in map[string]any
	json.Unmarshal(raw, &in)
	switch action {
	case "ListDatabases":
		if in["NextToken"] == nil && in["MaxResults"] == 50.0 {
			w.Write([]byte(`{"DatabaseList":[{"Name":"default"}],"NextToken":"p2"}`))
			return
		}
		w.Write([]byte(`{"DatabaseList":[{"Name":"sales"}]}`))
	case "ListTableMetadata":
		w.Write([]byte(`{"TableMetadataList":[{"Name":"orders","TableType":"EXTERNAL_TABLE"},{"Name":"recent","TableType":"VIRTUAL_VIEW"}]}`))
	case "GetTableMetadata":
		if in["TableName"] == "small" {
			w.Write([]byte(`{"TableMetadata":{"Name":"small","Columns":[{"Name":"id","Type":"int"}],"Parameters":{"recordCount":"42"}}}`))
			return
		}
		w.Write([]byte(`{"TableMetadata":{"Name":"orders","TableType":"EXTERNAL_TABLE","Columns":[{"Name":"id","Type":"bigint"},{"Name":"total","Type":"decimal(20,4)"},{"Name":"at","Type":"timestamp"},{"Name":"note","Type":"string"}],"PartitionKeys":[{"Name":"day","Type":"date"}]}}`))
	case "StartQueryExecution":
		if strings.Contains(in["QueryString"].(string), "nowhere") {
			fail("InvalidRequestException", "No output location provided. An output location is required")
			return
		}
		b, _ := json.Marshal(in["QueryString"])
		fmt.Fprintf(w, `{"QueryExecutionId":%s}`, b) // the text is the id: the fake keeps no state
	case "GetQueryExecution":
		state, reason, _ := f.answer(in["QueryExecutionId"].(string))
		if f.running {
			state = "RUNNING"
		}
		typ := "DML"
		if q := in["QueryExecutionId"].(string); strings.HasPrefix(q, "SHOW") || strings.HasPrefix(q, "CREATE") {
			typ = "UTILITY"
		}
		fmt.Fprintf(w, `{"QueryExecution":{"StatementType":%q,"Status":{"State":%q,"StateChangeReason":%q},"Statistics":{"DataScannedInBytes":1234567}}}`, typ, state, reason)
	case "GetQueryResults":
		_, _, pages := f.answer(in["QueryExecutionId"].(string))
		i := 0
		if tok, _ := in["NextToken"].(string); tok != "" {
			fmt.Sscanf(tok, "t%d", &i)
		}
		w.Write([]byte(pages[i]))
	default:
		w.Write([]byte(`{}`))
	}
}

func (f *fake) last(action string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.calls) - 1; i >= 0; i-- {
		if strings.HasPrefix(f.calls[i], action+" ") {
			return f.calls[i]
		}
	}
	return ""
}

func conn(f *fake) config.Connection {
	return config.Connection{Name: "a", Driver: config.Athena, Host: f.URL, User: "AKIDEXAMPLE", Password: secret, Database: "default",
		Options: map[string]string{"region": "eu-west-1", "workgroup": "wg", "output_location": "s3://b/x/"}}
}

func open(t *testing.T, f *fake) db.Session {
	t.Helper()
	s, err := (drv{}).Open(ctx, conn(f), nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestQueryPagingValuesAndSignature(t *testing.T) {
	f := newFake(t)
	f.answer = func(string) (string, string, []string) {
		cols := "bigint:id,decimal:total,double:f,varchar:s,boolean:b,varbinary:bin,timestamp:at"
		return "SUCCEEDED", "", []string{
			page("t1", cols, "id|total|f|s|b|bin|at", "9223372036854775807|12345678901234567890.1234|0.1||true|00 ff|2024-01-02 03:04:05.123"),
			page("", cols, "\x00|\x00|NaN|\x00|false|\x00|\x00")}
	}
	s := open(t, f)
	res, err := s.Exec(ctx, "SELECT * FROM orders;", 10)
	if err != nil || len(res.Rows) != 2 || res.Truncated {
		t.Fatalf("%+v %v", res, err)
	}
	if want := []any{int64(math.MaxInt64), "12345678901234567890.1234", 0.1, "", true, []byte{0, 0xff}, "2024-01-02 03:04:05.123"}; !reflect.DeepEqual(res.Rows[0], want) {
		t.Errorf("%#v", res.Rows[0])
	}
	if res.Rows[1][0] != nil || res.Rows[1][3] != nil {
		t.Errorf("NULL is not an empty string: %#v", res.Rows[1])
	}
	if res.Message != "scanned 1.2 MB" {
		t.Errorf("%q", res.Message)
	}
	start := f.last("StartQueryExecution")
	for _, want := range []string{`"QueryString":"SELECT * FROM orders\nLIMIT 11"`, `"WorkGroup":"wg"`, `"OutputLocation":"s3://b/x/"`, `"Database":"default"`, `"Catalog":"AwsDataCatalog"`} {
		if !strings.Contains(start, want) {
			t.Errorf("%s not in %s", want, start)
		}
	}
	for _, a := range f.auth {
		if !strings.HasPrefix(a, "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/") || !strings.Contains(a, "/eu-west-1/athena/aws4_request") || !strings.Contains(a, "x-amz-target") {
			t.Fatalf("signature %q", a)
		}
	}
	if res, _ := s.Exec(ctx, "SELECT * FROM orders", 1); len(res.Rows) != 1 || !res.Truncated {
		t.Errorf("%+v", res)
	}
}

func TestCatalogFiltersAndCosts(t *testing.T) {
	f := newFake(t)
	s := open(t, f)
	c := s.Caps()
	if !c.NoEdit || !c.NoDesign || !c.NoDrop || !c.NoDatabases || c.Transactions || c.ProcessList || c.Indexes {
		t.Errorf("caps %+v", c)
	}
	if dbs, err := s.Databases(ctx); err != nil || !reflect.DeepEqual(dbs, []string{"default", "sales"}) {
		t.Errorf("%v %v", dbs, err)
	}
	if err := s.UseDatabase(ctx, "nope"); err == nil {
		t.Error("unknown database")
	}
	if err := s.UseDatabase(ctx, "sales"); err != nil {
		t.Fatal(err)
	}
	if objs, err := s.Objects(ctx, ""); err != nil || len(objs) != 2 || objs[1].Kind != db.KindView {
		t.Errorf("%v %v", objs, err)
	}
	ref := db.ObjRef{Name: "orders", Kind: db.KindTable}
	if cols, err := s.Columns(ctx, ref); err != nil || len(cols) != 5 || cols[4].Extra != "partition key" || cols[0].PK {
		t.Errorf("%+v %v", cols, err)
	}
	before := len(f.calls)
	if _, err := s.Count(ctx, db.RowQuery{ObjRef: ref}, true); err == nil {
		t.Error("an estimate must not scan the table")
	}
	for _, c := range f.calls[before:] {
		if strings.HasPrefix(c, "Start") {
			t.Errorf("a billed query ran: %s", c)
		}
	}
	if n, err := s.Count(ctx, db.RowQuery{ObjRef: db.ObjRef{Name: "small"}}, true); err != nil || n.N != 42 || n.Exact {
		t.Errorf("%v %v", n, err)
	}
	flt := func(col, op, v string) db.Filter { return db.Filter{Column: col, Op: op, Value: v, Enabled: true} }
	fs := db.FilterSet{Filters: []db.Filter{flt("id", "IN", "1, 2"), flt("total", ">", "1.50"), flt("at", "BETWEEN", "2024-01-01 00:00:00 AND 2024-02-01 00:00:00"),
		flt("day", "=", "2024-01-02"), flt("note", "=", "5"), flt("id", "Contains", "5'%"), flt(db.RawColumn, "", "id % 2 = 0")}}
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: ref, Filters: fs, Sort: []db.Sort{{Column: "id"}}, Limit: 20, Offset: 40}); err != nil {
		t.Fatal(err)
	}
	var in struct{ QueryString string }
	json.Unmarshal([]byte(strings.TrimPrefix(f.last("StartQueryExecution"), "StartQueryExecution ")), &in)
	want := `SELECT * FROM "orders" WHERE ("id" IN (1, 2)) AND ("total" > DECIMAL '1.50') AND ("at" BETWEEN TIMESTAMP '2024-01-01 00:00:00' AND TIMESTAMP '2024-02-01 00:00:00')` +
		` AND ("day" = DATE '2024-01-02') AND ("note" = '5') AND (CAST("id" AS VARCHAR) LIKE '%5''\%%' ESCAPE '\') AND (id % 2 = 0) ORDER BY "id" OFFSET 40 LIMIT 20`
	if in.QueryString != want {
		t.Errorf("\n got %s\nwant %s", in.QueryString, want)
	}
	if _, err := s.Plan([]db.Change{{Kind: db.Delete, ObjRef: ref}}); err == nil {
		t.Error("rows are read only")
	}
	if _, err := s.PlanAdmin(db.OpDropObject, ref, nil); err == nil {
		t.Error("drop is off")
	}
}

func TestDDLKeepsItsFirstLine(t *testing.T) {
	f := newFake(t)
	f.answer = func(string) (string, string, []string) {
		return "SUCCEEDED", "", []string{page("", "string:createtab_stmt", "CREATE EXTERNAL TABLE `orders`(", "  `id` bigint)")}
	}
	s := open(t, f)
	if got, err := s.DDL(ctx, db.ObjRef{Name: "orders", Kind: db.KindTable}); err != nil || got != "CREATE EXTERNAL TABLE `orders`(\n  `id` bigint);" {
		t.Errorf("%q %v", got, err)
	}
}

func TestErrorsThrottleAndCancel(t *testing.T) {
	f := newFake(t)
	s := open(t, f)
	f.throttle = 2
	if _, err := s.Exec(ctx, "SELECT 1", 0); err != nil {
		t.Errorf("throttling is waited out: %v", err)
	}
	f.answer = func(string) (string, string, []string) {
		return "FAILED", "TABLE_NOT_FOUND: line 1:15: Table 'x' does not exist", nil
	}
	if _, err := s.Exec(ctx, "SELECT * FROM x", 0); err == nil || !strings.HasPrefix(err.Error(), "TABLE_NOT_FOUND") {
		t.Errorf("%v", err)
	}
	if _, err := s.Exec(ctx, "SELECT nowhere", 0); err == nil || !strings.Contains(err.Error(), "output_location=s3://") {
		t.Errorf("%v", err)
	}
	f.mu.Lock()
	f.running = true
	f.mu.Unlock()
	cctx, cancel := context.WithTimeout(ctx, 150*time.Millisecond)
	defer cancel()
	if _, err := s.Exec(cctx, "SELECT slow", 0); err != context.DeadlineExceeded {
		t.Errorf("%v", err)
	}
	if got := f.last("StopQueryExecution"); !strings.Contains(got, "SELECT slow") {
		t.Errorf("a query nobody waits for must be stopped, it is billed: %q", got)
	}

	c := conn(f)
	c.Password = secret + ":expired-session-token"
	if _, err := (drv{}).Open(ctx, c, nil); err == nil || !strings.Contains(err.Error(), "expired") || strings.Contains(err.Error(), secret) {
		t.Errorf("%v", err)
	}
	for name, mutate := range map[string]func(*config.Connection){
		"plain text":      func(c *config.Connection) { c.Options["session_token"] = "x" },
		"region":          func(c *config.Connection) { c.Options["region"] = "Europe" },
		"output_location": func(c *config.Connection) { c.Options["output_location"] = "/tmp" },
		"access key":      func(c *config.Connection) { c.User = "" },
	} {
		c := conn(f)
		mutate(&c)
		if _, err := (drv{}).Open(ctx, c, nil); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%s: %v", name, err)
		}
	}
	c = conn(f)
	c.ReadOnly = true
	ro, err := (drv{}).Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"INSERT INTO t SELECT 1", "CREATE TABLE x AS SELECT 1", "UNLOAD (SELECT 1) TO 's3://x'", "MSCK REPAIR TABLE t", "DROP TABLE t"} {
		if _, err := ro.Exec(ctx, q, 0); err == nil {
			t.Errorf("read_only let %s through", q)
		}
	}
}

func TestBootstrap(t *testing.T) {
	f := newFake(t)
	c := conn(f)
	c.Bootstrap = []string{"SELECT 41"}
	s, err := (drv{}).Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	n := 0
	for _, call := range f.calls {
		if strings.HasPrefix(call, "StartQueryExecution") && strings.Contains(call, "SELECT 41") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("the bootstrap statement ran %d times", n)
	}
	c.Bootstrap = []string{"SELECT nowhere"}
	if _, err := (drv{}).Open(ctx, c, nil); err == nil || !strings.Contains(err.Error(), "bootstrap (SELECT nowhere)") {
		t.Errorf("%v", err)
	}
}

// A request that is given up while the query starts must not leave the query running: it is billed.
func TestCancelWhileStarting(t *testing.T) {
	f := newFake(t)
	s := open(t, f)
	defer s.Close()
	cctx, cancel := context.WithCancel(ctx)
	inner := f.Config.Handler
	f.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.Header.Get("X-Amz-Target"), "StartQueryExecution") {
			cancel()
			time.Sleep(50 * time.Millisecond)
		}
		inner.ServeHTTP(w, r)
	})
	if _, err := s.Exec(cctx, "SELECT 1", 5); err != context.Canceled {
		t.Errorf("%v", err)
	}
	if got := f.last("StopQueryExecution"); !strings.Contains(got, "SELECT 1") {
		t.Errorf("not stopped: %q", got)
	}
}
