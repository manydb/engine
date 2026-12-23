package influx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/httpapi"
	"manydb/internal/db/sqlbase"
)

// InfluxDB 3 speaks the SQL of DataFusion. Its JSON leaves NULLs out of a row, so a column without a value in the whole
// result is missing (Sparse puts back those of a browsed table).

var dialect3, _ = db.DialectFor("influxsql")

var engine3 = &sqlbase.Engine{
	Label:   "InfluxDB",
	Caps:    caps("influxsql"),
	Dialect: dialect3,
	Databases: func(ctx context.Context, s *sqlbase.Session) ([]string, error) {
		return s.B.(*v3client).databases(ctx)
	},
	Use: use,
	Objects: func(ctx context.Context, s *sqlbase.Session, _ string) ([]db.Object, error) {
		names, err := list(ctx, s, "SELECT table_name FROM information_schema.tables WHERE table_schema = 'iox' ORDER BY table_name")
		out := make([]db.Object, len(names))
		for i, n := range names {
			out[i] = db.Object{ObjRef: db.ObjRef{Name: n, Kind: db.KindTable}}
		}
		return out, err
	},
	Columns: func(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.Column, error) {
		res, err := s.Q(ctx, "SELECT column_name, data_type FROM information_schema.columns WHERE table_schema = 'iox' AND table_name = "+
			sqlbase.Lit(ref.Name, false, nil)+" ORDER BY ordinal_position")
		if err != nil {
			return nil, fmt.Errorf("columns of %s: %w", ref.Name, err)
		}
		var out []db.Column
		for _, r := range res.Rows {
			c := db.Column{Name: sqlbase.Str(r[0]), Type: sqlbase.Str(r[1]), Nullable: true}
			switch {
			case c.Name == "time": // points of several series share a time, so it is no key of a row
				c.PK, c.KeyNotUnique, c.Nullable = true, true, false
			case strings.HasPrefix(c.Type, "Dictionary("):
				c.Extra = "tag"
			}
			out = append(out, c)
		}
		if len(out) == 0 {
			return nil, fmt.Errorf("table %s not found", ref.Name)
		}
		return out, nil
	},
	DDL: func(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (string, error) {
		cols, err := s.CachedColumns(ctx, ref)
		if err != nil {
			return "", err
		}
		same := make([]db.Column, len(cols))
		for i, c := range cols {
			same[i] = db.Column{Name: c.Name, Type: map[string]string{"Float64": "float", "Int64": "integer", "UInt64": "unsigned", "Boolean": "boolean"}[c.Type]}
			if c.Name == "time" {
				same[i].Type = "time"
			} else if c.Extra == "tag" {
				same[i].Type = "tag"
			}
		}
		return template(ref.Name, same), nil
	},
	FilterLit: literal3,
	Sparse:    true,
}

var number3 = regexp.MustCompile(`^[+-]?(\d+(\.\d*)?|\.\d+)([eE][+-]?\d+)?$`)

// literal3: DataFusion compares a number with text as text, so '9' > '10' would be true.
func literal3(typ, v string) string {
	switch {
	case typ == "Int64" || typ == "UInt64" || typ == "Float64":
		if number3.MatchString(v) {
			return v
		}
	case typ == "Boolean":
		if b, err := strconv.ParseBool(strings.ToLower(v)); err == nil {
			return strconv.FormatBool(b)
		}
	case strings.HasPrefix(typ, "Timestamp"):
		if strings.HasPrefix(strings.ToLower(v), "now()") {
			return v
		}
		return "TIMESTAMP " + sqlbase.Lit(v, false, nil)
	}
	return sqlbase.Lit(v, false, nil)
}

func openV3(ctx context.Context, c config.Connection, b *client, version string) (db.Session, error) {
	three := &v3client{*b}
	dbs, err := three.databases(ctx)
	if err != nil && three.db == "" { // a token for one database may not list them
		return nil, err
	}
	if three.db == "" {
		for _, d := range dbs {
			if d != "_internal" {
				three.db = d
				break
			}
		}
	}
	if err != nil {
		if _, err := three.Query(ctx, "SELECT 1", nil, 1); err != nil {
			return nil, err
		}
	}
	return &session3{sqlbase.New(engine3, c, three, strings.TrimSpace("InfluxDB "+strings.TrimPrefix(version, "v")), three.db, "")}, nil
}

type session3 struct{ *sqlbase.Session }

func (s *session3) Script(ctx context.Context, kind db.ScriptKind, ref db.ObjRef) (string, error) {
	switch kind {
	case db.ScriptDrop, db.ScriptTruncate:
		return "", errors.New("InfluxDB 3 has no SQL for this: use its influxdb3 command")
	}
	return s.Session.Script(ctx, kind, ref)
}

// Rows shows the newest points first unless a sort says otherwise, over the same growing time as InfluxQL: the free
// edition refuses a query that would read too many files.
func (s *session3) Rows(ctx context.Context, q db.RowQuery) (*db.Result, error) {
	cols, err := s.CachedColumns(ctx, q.ObjRef)
	if err != nil {
		return nil, err
	}
	key := append([]string{}, q.Key...)
	for _, c := range cols { // a point is told apart by its time and its tags: pages need all of them in the order
		if (c.Name == "time" || c.Extra == "tag") && !slices.Contains(key, c.Name) {
			key = append(key, c.Name)
		}
	}
	q.Key = key
	if len(q.Sort) > 0 || q.Limit <= 0 {
		return s.Session.Rows(ctx, q)
	}
	q.Sort = []db.Sort{{Column: "time", Desc: true}}
	for _, f := range q.Filters.Active() {
		if f.Column == "time" || f.Column == db.RawColumn && timeRe.MatchString(f.Value) {
			return s.Session.Rows(ctx, q)
		}
	}
	if q.Filters.Or && len(q.Filters.Active()) > 1 { // the bound could not be joined with AND
		return s.Session.Rows(ctx, q)
	}
	all := q.Filters
	for _, days := range []string{"7", "180"} {
		q.Filters = db.FilterSet{Filters: append(append([]db.Filter{}, all.Filters...), db.Filter{Column: db.RawColumn, Value: "time > now() - INTERVAL '" + days + " days'", Enabled: true})}
		res, err := s.Session.Rows(ctx, q)
		if err != nil || len(res.Rows) >= q.Limit {
			return res, err
		}
	}
	q.Filters = all
	return s.Session.Rows(ctx, q)
}

type v3client struct{ client }

func (c *v3client) databases(ctx context.Context) ([]string, error) {
	status, _, raw, err := c.api.Do(ctx, http.MethodGet, "/api/v3/configure/database?format=json", nil, nil)
	if err != nil {
		return nil, err
	}
	if status >= 300 {
		return nil, fmt.Errorf("list databases: %w", c.refusal(status, raw))
	}
	var l []map[string]any
	if err := json.Unmarshal(raw, &l); err != nil {
		return nil, fmt.Errorf("list databases: unexpected answer: %w", err)
	}
	var out []string
	for _, d := range l {
		if n, ok := d["iox::database"].(string); ok {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (c *v3client) Query(ctx context.Context, text string, args []any, limit int) (*db.Result, error) {
	text, err := lead("influxsql", text)
	if err != nil {
		return nil, err
	}
	if insertRe.MatchString(text) && !db.InfluxSQLInsert.MatchString(text) { // the server has no SQL INSERT of its own
		return c.write(ctx, text)
	}
	if c.db == "" {
		return nil, errors.New("choose a database first")
	}
	text, err = sqlbase.Inline(text, args, dialect3.Param, func(v any) string { return sqlbase.Lit(v, false, nil) })
	if err != nil {
		return nil, err
	}
	if limit > 0 {
		text, _ = db.LimitStatement("influxsql", text, limit+1)
	}
	status, _, raw, err := c.api.Do(ctx, http.MethodPost, "/api/v3/query_sql", nil, []byte(httpapi.JSON(map[string]string{"db": c.db, "q": text, "format": "json"})))
	if err != nil {
		return nil, err
	}
	if status >= 300 {
		return nil, c.refusal(status, raw)
	}
	res := &db.Result{HasRows: true}
	at := map[string]int{}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	bad := func(err error) (*db.Result, error) { return nil, fmt.Errorf("InfluxDB: unexpected answer: %w", err) }
	if t, err := d.Token(); err != nil || t != json.Delim('[') {
		return bad(errors.New("not a list of rows"))
	}
	for d.More() {
		if limit > 0 && len(res.Rows) == limit {
			res.Truncated = true
			break
		}
		if t, err := d.Token(); err != nil || t != json.Delim('{') {
			return bad(errors.New("a row is not an object"))
		}
		row := make([]any, len(res.Columns))
		for d.More() {
			k, err := d.Token()
			if err != nil {
				return bad(err)
			}
			var v any
			if err := d.Decode(&v); err != nil {
				return bad(err)
			}
			i, ok := at[k.(string)]
			if !ok {
				i = len(res.Columns)
				at[k.(string)] = i
				res.Columns, row = append(res.Columns, db.ResultColumn{Name: k.(string)}), append(row, nil)
			}
			row[i] = httpapi.Value(v)
		}
		if _, err := d.Token(); err != nil {
			return bad(err)
		}
		res.Rows = append(res.Rows, row)
	}
	for i, r := range res.Rows {
		res.Rows[i] = append(r, make([]any, len(res.Columns)-len(r))...)
	}
	return res, nil
}

func (c *v3client) Run(ctx context.Context, stmts []db.Statement, _ bool) (int, error) {
	for i, st := range stmts {
		if _, err := c.Query(ctx, st.Text, st.Args, 0); err != nil {
			return i, err
		}
	}
	return len(stmts), nil
}

var _ db.Session = (*session3)(nil)
