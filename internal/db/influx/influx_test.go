package influx

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

var ctx = context.Background()

const token = "my-super-secret-token"

type fake struct {
	*httptest.Server
	mu      sync.Mutex
	version string
	auth    string            // the header that is accepted; "" = any
	answers map[string]string // part of a query -> the answer; the longest match wins
	queries []string
	writes  []string // "raw query\nbody"
}

func newFake(t *testing.T, version string) *fake {
	f := &fake{version: version, answers: map[string]string{
		"SHOW DATABASES":    series(`"columns":["name"],"values":[["_internal"],["weather"],["other"]]`),
		"SHOW MEASUREMENTS": series(`"name":"measurements","columns":["name"],"values":[["air"]]`),
		"SHOW TAG KEYS":     series(`"name":"air","columns":["tagKey"],"values":[["city"]]`),
		"SHOW FIELD KEYS":   series(`"name":"air","columns":["fieldKey","fieldType"],"values":[["n","integer"],["n","float"],["note","string"],["temp","float"]]`),
	}}
	f.Server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.Close)
	return f
}

func series(s string) string { return `{"results":[{"statement_id":0,"series":[{` + s + `}]}]}` }

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	three := strings.HasPrefix(f.version, "3")
	if f.auth != "" && r.Header.Get("Authorization") != f.auth && (three || r.URL.Path != "/ping") {
		w.WriteHeader(401)
		fmt.Fprintf(w, `{"error":"authorization failed for %s"}`, r.Header.Get("Authorization"))
		return
	}
	q := ""
	switch r.URL.Path {
	case "/ping":
		if three {
			fmt.Fprintf(w, `{"version":%q,"revision":"x"}`, f.version)
			return
		}
		w.Header().Set("X-Influxdb-Version", f.version)
		w.WriteHeader(204)
		return
	case "/write":
		f.mu.Lock()
		f.writes = append(f.writes, r.URL.RawQuery+"\n"+string(raw))
		f.mu.Unlock()
		if strings.Contains(string(raw), "bad") {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":"unable to parse 'bad': missing fields"}`)
			return
		}
		w.WriteHeader(204)
		return
	case "/api/v3/configure/database":
		io.WriteString(w, `[{"iox::database":"weather"},{"iox::database":"_internal"}]`)
		return
	case "/query":
		form, _ := url.ParseQuery(string(raw))
		q = form.Get("q")
		if form.Get("epoch") != "ns" {
			q = "epoch missing"
		}
	case "/api/v3/query_sql":
		var in struct{ DB, Q, Format string }
		json.Unmarshal(raw, &in)
		q = in.Q
	}
	f.mu.Lock()
	f.queries = append(f.queries, q)
	best, ans := "", `{"results":[{"statement_id":0}]}`
	if three {
		ans = "[]"
	}
	for k, a := range f.answers {
		if strings.Contains(q, k) && len(k) > len(best) {
			best, ans = k, a
		}
	}
	f.mu.Unlock()
	if ans == "wait" {
		<-r.Context().Done()
		return
	}
	if strings.HasPrefix(ans, "400 ") {
		w.WriteHeader(400)
		ans = ans[4:]
	}
	io.WriteString(w, ans)
}

func (f *fake) last() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.queries[len(f.queries)-1]
}

func open(t *testing.T, f *fake, mutate func(*config.Connection)) db.Session {
	t.Helper()
	c := config.Connection{Name: "i", Driver: config.InfluxDB, Host: f.URL}
	if mutate != nil {
		mutate(&c)
	}
	s, err := (drv{}).Open(ctx, c, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

var air = db.ObjRef{Name: "air", Kind: db.KindTable}

func TestLoginAndCatalog(t *testing.T) {
	f := newFake(t, "1.8.10")
	f.auth = "Token " + token
	s := open(t, f, func(c *config.Connection) { c.Password = token })
	if s.ServerInfo() != "InfluxDB 1.8.10" || s.CurrentDatabase() != "weather" || s.Caps().Dialect != "influxql" {
		t.Errorf("%s %s", s.ServerInfo(), s.CurrentDatabase())
	}
	if objs, err := s.Objects(ctx, ""); err != nil || len(objs) != 1 || objs[0].Name != "air" {
		t.Errorf("%v %v", objs, err)
	}
	cols, err := s.Columns(ctx, air)
	got := ""
	for _, c := range cols {
		got += c.Name + ":" + c.Type + " "
		if c.RowKey() {
			t.Errorf("%s does not name one point", c.Name)
		}
	}
	if err != nil || got != "time:time city:tag n:integer note:string temp:float " {
		t.Errorf("%s %v", got, err)
	}
	if err := s.UseDatabase(ctx, "nope"); err == nil {
		t.Error("unknown database")
	}
	if err := s.UseDatabase(ctx, "other"); err != nil || s.CurrentDatabase() != "other" {
		t.Error(err)
	}
	if _, err := s.Exec(ctx, "INSERT x v=1", 0); err != nil || !strings.HasPrefix(f.writes[0], "db=other&") {
		t.Errorf("the new database is used: %v %v", f.writes, err)
	}
	_, err = (drv{}).Open(ctx, config.Connection{Name: "i", Driver: config.InfluxDB, Host: f.URL, Password: "expired-token-123"}, nil)
	if err == nil || !strings.Contains(err.Error(), "refused the login") || strings.Contains(err.Error(), "expired-token") {
		t.Errorf("%v", err)
	}
	f.auth = "Basic dTpwdw=="
	open(t, f, func(c *config.Connection) { c.User, c.Password = "u", "pw" })
}

func TestBrowseIsBoundedButComplete(t *testing.T) {
	f := newFake(t, "1.8.10")
	s := open(t, f, nil)
	old := series(`"name":"air","columns":["time","city","n","temp"],"values":[[1700000000123456789,"Oslo",9223372036854775807,0.1],[1700000000000000000,null,-1,null]]`)
	f.answers["SELECT * FROM"] = old
	f.answers["time > now() - 7d"] = series(`"name":"air","columns":["time","n"],"values":[[1700000000123456789,1]]`)
	f.answers["time > now() - 180d"] = `{"results":[{"statement_id":0}]}`
	r, err := s.Rows(ctx, db.RowQuery{ObjRef: air, Limit: 2, Key: []string{"time"}})
	if err != nil {
		t.Fatal(err)
	}
	if q := f.last(); q != `SELECT * FROM "air" ORDER BY time DESC LIMIT 2` {
		t.Errorf("a page that is not full is read over all the time: %s", q)
	}
	if want := []any{"2023-11-14T22:13:20.123456789Z", "Oslo", int64(math.MaxInt64), nil, 0.1}; !reflect.DeepEqual(r.Rows[0], want) {
		t.Errorf("%#v", r.Rows[0])
	}
	if r.Columns[3].Name != "note" || r.Rows[1][1] != nil {
		t.Errorf("%+v", r)
	}
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: air, Limit: 1}); err != nil || !strings.Contains(f.last(), "now() - 7d") {
		t.Errorf("a full page stays bounded: %s %v", f.last(), err)
	}
	flt := func(c, o, v string) db.Filter { return db.Filter{Column: c, Op: o, Value: v, Enabled: true} }
	for _, c := range []struct {
		fs   db.FilterSet
		want string
	}{
		{db.FilterSet{Filters: []db.Filter{flt("time", ">", "2024-01-01T00:00:00Z"), flt("city", "=", `O'x\`), flt("n", "IN", "1,2")}},
			`time > '2024-01-01T00:00:00Z' AND "city" = 'O\'x\\' AND ("n" = 1 OR "n" = 2)`},
		{db.FilterSet{Filters: []db.Filter{flt("time", ">", "now() - 1h"), flt(db.AnyColumn, "Contains", "a/b.")}}, `time > now() - 1h AND ("city" =~ /a\/b\./ OR "note" =~ /a\/b\./)`},
		{db.FilterSet{Or: true, Filters: []db.Filter{flt("n", ">", "5"), flt(db.RawColumn, "", "temp < 0")}}, `"n" > 5 OR (temp < 0)`},
	} {
		if _, err := s.Rows(ctx, db.RowQuery{ObjRef: air, Limit: 9, Filters: c.fs}); err != nil || !strings.HasPrefix(f.last(), `SELECT * FROM "air" WHERE `+c.want+" ORDER BY") {
			t.Errorf("%s %v\nwant %s", f.last(), err, c.want)
		}
	}
	for _, fs := range []db.FilterSet{{Filters: []db.Filter{flt("n", "=", "x")}}, {Filters: []db.Filter{flt("temp", "Contains", "1")}}, {Filters: []db.Filter{flt("time", "<>", "0")}},
		{Or: true, Filters: []db.Filter{flt("time", ">", "0"), flt("n", "=", "1")}},
		{Filters: []db.Filter{flt(db.RawColumn, "", "n > 0); DROP MEASUREMENT air; SELECT n FROM air WHERE (n > 0")}}, {Filters: []db.Filter{flt(db.RawColumn, "", "note = 'a")}}} {
		if _, err := s.Rows(ctx, db.RowQuery{ObjRef: air, Limit: 9, Filters: fs}); err == nil {
			t.Errorf("%+v accepted", fs)
		}
	}
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: air, Limit: 9, Sort: []db.Sort{{Column: "n"}}}); err == nil {
		t.Error("only time can be sorted")
	}
	f.answers["COUNT(*)"] = series(`"name":"air","columns":["time","count_n","count_temp"],"values":[[0,2,1]]`)
	if n, err := s.Count(ctx, db.RowQuery{ObjRef: air}, false); err != nil || n.N != 2 || !n.Exact {
		t.Errorf("%v %v", n, err)
	}
	f.answers["COUNT(*)"] = series(`"name":"air","columns":["time","count_n","count_temp"],"values":[[0,200000,1]]`)
	if _, err := s.Count(ctx, db.RowQuery{ObjRef: air}, false); err == nil {
		t.Error("a guess is not a count")
	}
}

func TestEditor(t *testing.T) {
	f := newFake(t, "v2.7.1")
	s := open(t, f, func(c *config.Connection) { c.Database = "weather" })
	f.answers["GROUP BY"] = `{"results":[{"series":[{"name":"air","tags":{"city":"Oslo"},"columns":["time","mean"],"values":[[0,1.5],[1,2]]},{"name":"air","tags":{"city":"Rome"},"columns":["time","mean"],"values":[[0,3]]}]}]}`
	r, err := s.Exec(ctx, "SELECT mean(temp) FROM air GROUP BY city;", 0)
	if err != nil || len(r.Rows) != 3 || !reflect.DeepEqual(r.Rows[2], []any{"Rome", "1970-01-01T00:00:00Z", int64(3)}) {
		t.Errorf("%+v %v", r, err)
	}
	if r, err = s.Exec(ctx, "SELECT mean(temp) FROM air GROUP BY city", 2); err != nil || len(r.Rows) != 2 || !r.Truncated || !strings.HasSuffix(f.last(), "\nLIMIT 3") {
		t.Errorf("%+v %v %s", r, err, f.last())
	}
	if s.Exec(ctx, "SELECT * FROM air SLIMIT 1", 5); strings.Contains(f.last(), "\nLIMIT") {
		t.Errorf("LIMIT cannot follow SLIMIT: %s", f.last())
	}
	if r, err = s.Exec(ctx, "SELECT * FROM nothing", 5); err != nil || !r.HasRows || len(r.Rows) != 0 {
		t.Errorf("%+v %v", r, err)
	}
	if r, err = s.Exec(ctx, "-- one point\nINSERT air,city=New\\ York temp=1.5,n=9223372036854775807i 1700000000123456789;", 0); err != nil || r.HasRows ||
		f.writes[0] != "db=weather&precision=ns\nair,city=New\\ York temp=1.5,n=9223372036854775807i 1700000000123456789" {
		t.Errorf("%+v %v %q", r, err, f.writes)
	}
	if _, err = s.Exec(ctx, `INSERT INTO "one week" air v=1`, 0); err != nil || !strings.Contains(f.writes[1], "rp=one+week") {
		t.Errorf("%v %q", err, f.writes)
	}
	if _, err = s.Exec(ctx, "INSERT bad", 0); err == nil || err.Error() != "unable to parse 'bad': missing fields" {
		t.Errorf("%v", err)
	}
	f.answers["oops"] = `400 {"error":"error parsing query: found oops, expected SELECT"}`
	f.answers["nodb"] = `{"results":[{"statement_id":0,"error":"database not found: nodb"}]}`
	for q, want := range map[string]string{"oops": "error parsing query: found oops, expected SELECT", "SELECT * FROM nodb..x": "database not found: nodb"} {
		if _, err := s.Exec(ctx, q, 0); err == nil || err.Error() != want {
			t.Errorf("%s: %v", q, err)
		}
	}
	f.answers["slow"] = "wait"
	cctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if _, err := s.Exec(cctx, "SELECT slow FROM air", 0); err != context.DeadlineExceeded {
		t.Errorf("%v", err)
	}
	ro := open(t, f, func(c *config.Connection) { c.ReadOnly = true })
	for _, q := range []string{"INSERT air v=1", "SELECT * INTO b FROM air", "DROP MEASUREMENT air", "DELETE FROM air", "SELECT 1; DROP MEASUREMENT air", "KILL QUERY 1", "GRANT ALL TO u",
		`SELECT /v|'/ FROM air; DROP MEASUREMENT air; SELECT n FROM air WHERE note = 'a'`} {
		if _, err := ro.Exec(ctx, q, 0); err == nil {
			t.Errorf("read_only let %s through", q)
		}
	}
}

func TestLeadingCommentHidesNoWrite(t *testing.T) {
	f := newFake(t, "1.8.10")
	s := open(t, f, nil)
	for _, q := range []string{"/*/ DROP MEASUREMENT air -- */ SELECT * FROM air", "/*/ INSERT air v=1 -- */ SELECT * FROM air"} {
		if s.Exec(ctx, q, 0); strings.HasPrefix(f.last(), "DROP") || len(f.writes) > 0 {
			t.Errorf("%s ran %q %q", q, f.last(), f.writes)
		}
	}
	f = newFake(t, "3.2.0")
	s = open(t, f, func(c *config.Connection) { c.Database = "weather" })
	if _, err := s.Exec(ctx, "/* /* */ INSERT air v=1 -- */ SELECT 1", 0); err == nil || len(f.writes) > 0 { // comments nest there
		t.Errorf("%v %q", err, f.writes)
	}
}

func TestVersion3(t *testing.T) {
	f := newFake(t, "3.2.0")
	f.auth = "Bearer " + token
	f.answers = map[string]string{
		"information_schema.tables":  `[{"table_name":"air"}]`,
		"information_schema.columns": `[{"column_name":"city","data_type":"Dictionary(Int32, Utf8)"},{"column_name":"n","data_type":"Int64"},{"column_name":"ok","data_type":"Boolean"},{"column_name":"time","data_type":"Timestamp(Nanosecond, None)"}]`,
		`SELECT * FROM "air"`:        `[{"time":"2024-01-01T00:00:00.123456789"},{"n":9223372036854775807,"time":"2024-01-01T00:00:00"}]`,
	}
	s := open(t, f, func(c *config.Connection) { c.Password = token })
	if s.ServerInfo() != "InfluxDB 3.2.0" || s.CurrentDatabase() != "weather" || s.Caps().Dialect != "influxsql" {
		t.Errorf("%s %s", s.ServerInfo(), s.CurrentDatabase())
	}
	r, err := s.Rows(ctx, db.RowQuery{ObjRef: air, Limit: 5, Key: []string{"time"}})
	if err != nil || !reflect.DeepEqual(r.Rows, [][]any{{nil, nil, nil, "2024-01-01T00:00:00.123456789"}, {nil, int64(math.MaxInt64), nil, "2024-01-01T00:00:00"}}) {
		t.Errorf("%+v %v", r, err)
	}
	if q := f.last(); q != `SELECT * FROM "air" ORDER BY "time" DESC, "city" DESC LIMIT 5` { // the tags too, or pages could skip a point
		t.Errorf("%s", q)
	}
	fs := db.FilterSet{Filters: []db.Filter{{Column: "n", Op: ">", Value: "10", Enabled: true}, {Column: "time", Op: ">=", Value: "2024-01-01", Enabled: true}, {Column: "ok", Op: "=", Value: "true", Enabled: true}}}
	if _, err := s.Rows(ctx, db.RowQuery{ObjRef: air, Limit: 5, Filters: fs}); err != nil || !strings.Contains(f.last(), `("n" > 10) AND ("time" >= TIMESTAMP '2024-01-01') AND ("ok" = true)`) {
		t.Errorf("%s %v", f.last(), err)
	}
	f.answers["broken"] = "400 Schema error: No field named broken."
	if _, err := s.Exec(ctx, "SELECT broken FROM air", 0); err == nil || err.Error() != "Schema error: No field named broken." {
		t.Errorf("%v", err)
	}
	if _, err := s.Exec(ctx, "INSERT air,city=Oslo n=1i", 0); err != nil || len(f.writes) != 1 {
		t.Errorf("%v %v", err, f.writes)
	}
}

func TestBootstrap(t *testing.T) {
	f := newFake(t, "1.8.10")
	boot := func(st string) (db.Session, error) {
		return (drv{}).Open(ctx, config.Connection{Name: "i", Driver: config.InfluxDB, Host: f.URL, Bootstrap: []string{st}}, nil)
	}
	s, err := boot("SHOW DIAGNOSTICS")
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	n := 0
	for _, q := range f.queries {
		if strings.Contains(q, "DIAGNOSTICS") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("the bootstrap statement ran %d times", n)
	}
	f.answers["oops"] = `400 {"error":"error parsing query"}`
	if _, err := boot("oops"); err == nil || !strings.Contains(err.Error(), "bootstrap (oops)") {
		t.Errorf("%v", err)
	}
}

// A tag's values come back in a column called value, and a series as one text.
func TestMaskedTagValues(t *testing.T) {
	s := open(t, newFake(t, "1.8.10"), func(c *config.Connection) { c.Mask = []string{"email"} })
	refused := func() {
		t.Helper()
		for _, q := range []string{`SHOW TAG VALUES WITH KEY = "email"`, "show /* x */ series from air", "SELECT n FROM air; SHOW SERIES", "; SHOW SERIES", "/*/ */ SHOW SERIES"} {
			if _, err := s.Exec(ctx, q, 5); err == nil || !strings.Contains(err.Error(), "masked columns") {
				t.Errorf("%s: %v", q, err)
			}
		}
	}
	refused()
	for _, name := range []string{"other", "weather"} {
		if err := s.UseDatabase(ctx, name); err != nil {
			t.Fatal(err)
		}
		refused()
	}
	if _, err := s.Exec(ctx, `SELECT "values" FROM series_of_air`, 5); err != nil {
		t.Error(err)
	}
	if _, err := s.Exec(ctx, "SHOW TAG KEYS", 5); err != nil {
		t.Error(err)
	}
}

func TestBasicLoginIsASecret(t *testing.T) {
	f := newFake(t, "1.8.10")
	s := open(t, f, func(c *config.Connection) { c.User, c.Password = "me", "pw123456" })
	f.answers["oops"] = `400 {"error":"bad header Basic bWU6cHcxMjM0NTY="}`
	if _, err := s.Exec(ctx, "oops", 0); err == nil || strings.Contains(err.Error(), "bWU6") {
		t.Errorf("%v", err)
	}
}
