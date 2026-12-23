// Package influx is the InfluxDB driver, over the HTTP API with net/http.
//
// InfluxDB 1.x, and 2.x through its 1.x compatibility endpoints, take InfluxQL (/query); InfluxDB 3 takes SQL
// (/api/v3/query_sql, see v3.go). Measurements are the tables, tags and fields the columns. Points are read only, but
// INSERT <line protocol> in the editor writes one, as in the influx shell.
//
// Times are text with all nine digits of the nanoseconds: the grid's own time format would cut them.
package influx

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/httpapi"
	"manydb/internal/db/sqlbase"
)

func init() { db.Register(drv{}) }

type drv struct{}

func (drv) Name() string { return config.InfluxDB }

func caps(dialect string) db.Capabilities {
	return db.Capabilities{Editor: "sql", Dialect: dialect, DatabaseNoun: "database", Explain: "text",
		NoEdit: true, NoDesign: true, NoDrop: true, NoDatabases: true, NoBulkUpdate: true, Types: strings.Fields("float integer unsigned string boolean tag")}
}

var dialect, _ = db.DialectFor("influxql")

var engine = &sqlbase.Engine{
	Label:     "InfluxDB",
	Caps:      caps("influxql"),
	Dialect:   dialect,
	Databases: databases,
	Use:       use,
	Objects: func(ctx context.Context, s *sqlbase.Session, _ string) ([]db.Object, error) {
		names, err := list(ctx, s, "SHOW MEASUREMENTS")
		out := make([]db.Object, len(names))
		for i, n := range names {
			out[i] = db.Object{ObjRef: db.ObjRef{Name: n, Kind: db.KindTable}}
		}
		return out, err
	},
	Columns: columns,
	DDL: func(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (string, error) {
		cols, err := s.CachedColumns(ctx, ref)
		return template(ref.Name, cols), err
	},
}

func (drv) Open(ctx context.Context, c config.Connection, dial db.DialFunc) (db.Session, error) {
	base, err := httpapi.Endpoint(c, "http")
	if err != nil {
		return nil, err
	}
	api, err := httpapi.New("InfluxDB", base, c, dial)
	if err != nil {
		return nil, err
	}
	scheme := "Token"
	if c.Password != "" {
		api.Secret = append(api.Secret, base64.StdEncoding.EncodeToString([]byte(c.User+":"+c.Password)))
		api.Auth = func(r *http.Request, _ []byte) error {
			if c.User != "" {
				r.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(c.User+":"+c.Password)))
			} else {
				r.Header.Set("Authorization", scheme+" "+c.Password)
			}
			return nil
		}
	}
	octx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	b := &client{api: api, db: strings.TrimSpace(c.Database), masked: len(c.Mask) > 0}
	version, err := b.version(octx)
	var ae *apiError
	if errors.As(err, &ae) && ae.status == http.StatusUnauthorized && c.User == "" && c.Password != "" { // InfluxDB 3 names it Bearer
		scheme = "Bearer"
		version, err = b.version(octx)
	}
	if err != nil {
		api.Close()
		return nil, fmt.Errorf("connect to InfluxDB: %w", err)
	}
	three := strings.HasPrefix(strings.TrimPrefix(version, "v"), "3")
	switch v := c.Options["version"]; v {
	case "":
	case "1", "2", "3":
		three = v == "3"
	default:
		api.Close()
		return nil, fmt.Errorf("connection %q: version must be 1, 2 or 3, not %q", c.Name, v)
	}
	var s db.Session
	if three {
		scheme = "Bearer"
		s, err = openV3(octx, c, b, version)
	} else {
		s, err = openQL(octx, c, b, version)
	}
	if err != nil {
		api.Close()
		return nil, fmt.Errorf("connect to InfluxDB: %w", err)
	}
	for _, st := range c.Bootstrap {
		if _, err := s.Exec(octx, st, 1); err != nil {
			api.Close()
			return nil, fmt.Errorf("bootstrap (%s): %w", st, err)
		}
	}
	return s, nil
}

func openQL(ctx context.Context, c config.Connection, b *client, version string) (db.Session, error) {
	s := &session{sqlbase.New(engine, c, b, strings.TrimSpace("InfluxDB "+strings.TrimPrefix(version, "v")), b.db, "")}
	dbs, err := s.Databases(ctx) // also the first request that needs the login: /ping answers anybody
	if err != nil {
		return nil, err
	}
	if b.db == "" {
		for _, d := range dbs {
			if d != "_internal" {
				b.db = d
				break
			}
		}
		s.SetCurrent(b.db, "")
	}
	return s, nil
}

type apiError struct {
	status int
	text   string
}

func (e *apiError) Error() string { return e.text }

// client is a sqlbase.Backend over /query and /write.
type client struct {
	api    *httpapi.Client
	db     string // changed by UseDatabase only
	masked bool   // the connection hides columns
}

func (c *client) refusal(status int, raw []byte) error {
	var e struct {
		Error   any
		Message string // 2.x: {"code":"unauthorized","message":"..."}
	}
	text := fmt.Sprintf("InfluxDB: %d %s", status, http.StatusText(status))
	if h := httpapi.Hint(status, "the user and password or the token"); h != "" {
		text = "InfluxDB: " + h
	} else if json.Unmarshal(raw, &e) == nil {
		if t, ok := e.Error.(string); ok && t != "" {
			text = t
		} else if e.Message != "" {
			text = e.Message
		}
	} else if t := strings.TrimSpace(string(raw)); status == http.StatusBadRequest && t != "" && len(t) < 500 { // 3.x answers in plain text
		text = t
	}
	return &apiError{status, c.api.Text(text)}
}

func (c *client) version(ctx context.Context) (string, error) {
	status, head, raw, err := c.api.Do(ctx, http.MethodGet, "/ping", nil, nil)
	if err != nil {
		return "", err
	}
	if status >= 300 {
		return "", c.refusal(status, raw)
	}
	var body struct{ Version string }
	if json.Unmarshal(raw, &body) == nil && body.Version != "" {
		return body.Version, nil
	}
	return head.Get("X-Influxdb-Version"), nil
}

type answer struct {
	Error   string
	Results []struct {
		Error  string
		Series []struct {
			Name    string
			Tags    json.RawMessage
			Columns []string
			Values  [][]any
			Partial bool
		}
		Partial bool
	}
}

var insertRe = regexp.MustCompile(`(?is)^INSERT\s+(?:INTO\s+("(?:[^"\\]|\\.)*"|[\w.]+)\s+)?(\S.*)$`)

// lead drops the comments before a statement. What is left is what runs, so it may not be a write when the whole text
// passed for a read: that is a comment the two read differently.
func lead(dialect, text string) (string, error) {
	out := sqlbase.StripLead(text)
	if !db.IsReadOnly(dialect, out) && db.IsReadOnly(dialect, text) {
		return "", errors.New("the comment before the statement cannot be read: take it out")
	}
	return out, nil
}

func (c *client) Query(ctx context.Context, text string, args []any, limit int) (*db.Result, error) {
	text, err := lead("influxql", text)
	if err != nil {
		return nil, err
	}
	if strings.EqualFold(sqlbase.FirstWord(text), "INSERT") {
		return c.write(ctx, text)
	}
	if up := strings.ToUpper(text); c.masked && strings.HasPrefix(up, "SHOW") && (strings.Contains(up, "VALUES") || strings.Contains(up, "SERIES")) {
		return nil, errors.New("tag values and series cannot be listed on a connection with masked columns: they show the values without the column's name")
	}
	if limit > 0 {
		text, _ = db.LimitStatement("influxql", text, limit+1) // the limit counts per series, so there can still be more
	}
	form := url.Values{"q": {text}, "epoch": {"ns"}}
	if c.db != "" {
		form.Set("db", c.db)
	}
	status, _, raw, err := c.api.Do(ctx, http.MethodPost, "/query", map[string]string{"Content-Type": "application/x-www-form-urlencoded"}, []byte(form.Encode()))
	if err != nil {
		return nil, err
	}
	if status >= 300 {
		return nil, c.refusal(status, raw)
	}
	var a answer
	if err := httpapi.Decode(raw, &a); err != nil {
		return nil, fmt.Errorf("InfluxDB: unexpected answer: %w", err)
	}
	if a.Error != "" {
		return nil, errors.New(c.api.Text(a.Error))
	}
	res := &db.Result{HasRows: db.IsReadOnly("influxql", text)}
	at := map[string]int{}
	col := func(name string) int {
		i, ok := at[name]
		if !ok {
			i = len(res.Columns)
			at[name] = i
			res.Columns = append(res.Columns, db.ResultColumn{Name: name})
		}
		return i
	}
	names := map[string]bool{}
	for _, r := range a.Results {
		if r.Error != "" {
			return nil, errors.New(c.api.Text(r.Error))
		}
		for _, sr := range r.Series {
			names[sr.Name] = true
		}
	}
	several := len(names) > 1 // SELECT FROM a, b and SHOW FIELD KEYS: which rows are whose
	for _, r := range a.Results {
		res.Truncated = res.Truncated || r.Partial
		for _, sr := range r.Series {
			res.HasRows = true
			type fixed struct {
				at  int
				val any
			}
			var fix []fixed
			if several {
				fix = append(fix, fixed{col("name"), sr.Name})
			}
			tags := map[string]string{}
			json.Unmarshal(sr.Tags, &tags)
			for _, k := range slices.Sorted(maps.Keys(tags)) { // GROUP BY
				fix = append(fix, fixed{col(k), tags[k]})
			}
			idx := make([]int, len(sr.Columns))
			seen := map[string]int{}
			for i, n := range sr.Columns {
				if seen[n]++; seen[n] > 1 || n == "name" && several {
					n = fmt.Sprintf("%s_%d", n, seen[n])
				}
				idx[i] = col(n)
			}
			for _, v := range sr.Values {
				if limit > 0 && len(res.Rows) == limit {
					res.Truncated = true
					break
				}
				row := make([]any, len(res.Columns))
				for _, f := range fix {
					row[f.at] = f.val
				}
				for i, x := range v {
					if i >= len(idx) {
						break
					}
					row[idx[i]] = httpapi.Value(x)
					if n, ok := row[idx[i]].(int64); ok && sr.Columns[i] == "time" {
						row[idx[i]] = stamp(n)
					}
				}
				res.Rows = append(res.Rows, row)
			}
			res.Truncated = res.Truncated || sr.Partial
		}
	}
	for i, r := range res.Rows {
		res.Rows[i] = append(r, make([]any, len(res.Columns)-len(r))...)
	}
	if !res.HasRows {
		res.Message = "Done"
	}
	return res, nil
}

func stamp(ns int64) string { return time.Unix(0, ns).UTC().Format(time.RFC3339Nano) }

// write sends INSERT [INTO <retention policy>] <line protocol>.
func (c *client) write(ctx context.Context, text string) (*db.Result, error) {
	m := insertRe.FindStringSubmatch(strings.TrimRight(strings.TrimSpace(text), "; \n"))
	if m == nil {
		return nil, errors.New("INSERT takes a point in line protocol: INSERT weather,city=Oslo temp=21.5")
	}
	if c.db == "" {
		return nil, errors.New("choose a database first")
	}
	q := url.Values{"db": {c.db}, "precision": {"ns"}}
	if m[1] != "" {
		q.Set("rp", strings.Trim(m[1], `"`))
	}
	status, _, raw, err := c.api.Do(ctx, http.MethodPost, "/write?"+q.Encode(), map[string]string{"Content-Type": "text/plain; charset=utf-8"}, []byte(m[2]))
	if err != nil {
		return nil, err
	}
	if status >= 300 {
		return nil, c.refusal(status, raw)
	}
	return &db.Result{Affected: int64(strings.Count(m[2], "\n") + 1), Message: "written"}, nil
}

func (c *client) Run(ctx context.Context, stmts []db.Statement, _ bool) (int, error) {
	for i, st := range stmts {
		if _, err := c.Query(ctx, st.Text, nil, 0); err != nil {
			return i, err
		}
	}
	return len(stmts), nil
}

func (c *client) Ping(ctx context.Context) error { _, err := c.version(ctx); return err }
func (c *client) Close() error                   { return c.api.Close() }

// list reads the first column of a SHOW statement.
func list(ctx context.Context, s *sqlbase.Session, q string) ([]string, error) {
	res, err := s.Q(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", strings.ToLower(q), err)
	}
	var out []string
	for _, r := range res.Rows {
		out = append(out, sqlbase.Str(r[0]))
	}
	return out, nil
}

func databases(ctx context.Context, s *sqlbase.Session) ([]string, error) {
	return list(ctx, s, "SHOW DATABASES")
}

func use(ctx context.Context, s *sqlbase.Session, name string) error {
	all, err := s.E.Databases(ctx, s)
	if err != nil {
		return err
	}
	for _, d := range all {
		if d == name {
			// a new backend: a statement that still runs keeps its database
			s.SwapBackend(swapped(s.B, name))
			s.SetCurrent(name, "")
			return nil
		}
	}
	return fmt.Errorf("InfluxDB has no database %q", name)
}

func swapped(b sqlbase.Backend, name string) sqlbase.Backend {
	if c, ok := b.(*v3client); ok {
		return &v3client{client{api: c.api, db: name}}
	}
	return &client{api: b.(*client).api, db: name}
}

func columns(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.Column, error) {
	tags, err := s.Q(ctx, "SHOW TAG KEYS FROM "+db.InfluxQuote(ref.Name))
	if err != nil {
		return nil, fmt.Errorf("tags of %s: %w", ref.Name, err)
	}
	fields, err := s.Q(ctx, "SHOW FIELD KEYS FROM "+db.InfluxQuote(ref.Name))
	if err != nil {
		return nil, fmt.Errorf("fields of %s: %w", ref.Name, err)
	}
	// points of several series share a time, so it is no key of a row
	out := []db.Column{{Name: "time", Type: "time", PK: true, KeyNotUnique: true}}
	seen := map[string]bool{}
	for _, r := range tags.Rows {
		n := sqlbase.Str(r[0])
		seen[n] = true
		out = append(out, db.Column{Name: n, Type: "tag", Nullable: true})
	}
	for _, r := range fields.Rows {
		n := sqlbase.Str(r[0])
		if len(r) < 2 || seen[n] { // a field with another type in another shard is listed once per type
			continue
		}
		seen[n] = true
		out = append(out, db.Column{Name: n, Type: sqlbase.Str(r[1]), Nullable: true})
	}
	if len(seen) == 0 {
		return nil, fmt.Errorf("measurement %s not found", ref.Name)
	}
	return out, nil
}

// template stands in for a definition: a measurement has none, its first point makes it.
func template(name string, cols []db.Column) string {
	esc := strings.NewReplacer(",", `\,`, " ", `\ `, "=", `\=`)
	tags, fields := "", []string{}
	for _, c := range cols {
		switch c.Type {
		case "time":
		case "tag":
			tags += "," + esc.Replace(c.Name) + "=value"
		default:
			v := map[string]string{"float": "1.5", "integer": "1i", "unsigned": "1u", "boolean": "true"}[c.Type]
			if v == "" {
				v = `"text"`
			}
			fields = append(fields, esc.Replace(c.Name)+"="+v)
		}
	}
	return "-- A measurement has no definition: its first point makes it.\nINSERT " + strings.NewReplacer(",", `\,`, " ", `\ `).Replace(name) + tags + " " + strings.Join(fields, ",") + ";"
}

// session is a sqlbase session that browses InfluxQL's way: ORDER BY knows only time, and conditions are not SQL's.
type session struct{ *sqlbase.Session }

func (s *session) Script(ctx context.Context, kind db.ScriptKind, ref db.ObjRef) (string, error) {
	switch kind {
	case db.ScriptDrop:
		return "DROP MEASUREMENT " + db.InfluxQuote(ref.Name) + ";", nil
	case db.ScriptTruncate:
		return "DELETE FROM " + db.InfluxQuote(ref.Name) + ";", nil
	case db.ScriptSelectTop:
		return "SELECT * FROM " + db.InfluxQuote(ref.Name) + " ORDER BY time DESC LIMIT 100;", nil
	}
	return s.Session.Script(ctx, kind, ref)
}

// where renders the filters with literals of the columns' types; timed says that they bound the time.
func (s *session) where(ctx context.Context, q db.RowQuery) (text string, timed bool, err error) {
	active := q.Filters.Active()
	if len(active) == 0 {
		return "", false, nil
	}
	cols, err := s.CachedColumns(ctx, q.ObjRef)
	if err != nil {
		return "", false, err
	}
	var parts []string
	for _, f := range active {
		switch f.Column {
		case db.RawColumn:
			if strings.TrimSpace(f.Value) != "" {
				if !db.IsReadOnly("influxql", "SELECT * FROM a WHERE ("+f.Value+")") { // the server runs what follows a ;
					return "", false, errors.New("the condition cannot be read, or holds another statement: write only what belongs after WHERE")
				}
				parts = append(parts, "("+f.Value+")")
				timed = timed || timeRe.MatchString(f.Value)
			}
			continue
		case db.AnyColumn:
			if db.ComparesValues(f.Op) {
				return "", false, fmt.Errorf("%s needs a column", f.Op)
			}
			var any []string
			for _, c := range cols {
				if c.Type == "tag" || c.Type == "string" {
					one, err := db.InfluxCond(c.Name, c.Type, f)
					if err != nil {
						return "", false, err
					}
					any = append(any, one)
				}
			}
			if len(any) == 0 {
				return "", false, fmt.Errorf("%s has no tags or text fields to search", q.Name)
			}
			join := " OR "
			if f.Op == "Not contains" {
				join = " AND "
			}
			parts = append(parts, "("+strings.Join(any, join)+")")
			continue
		}
		typ := ""
		for _, c := range cols {
			if c.Name == f.Column {
				typ = c.Type
			}
		}
		one, err := db.InfluxCond(f.Column, typ, f)
		if err != nil {
			return "", false, err
		}
		timed = timed || f.Column == "time"
		parts = append(parts, one)
	}
	if q.Filters.Or && timed && len(parts) > 1 {
		return "", false, errors.New("InfluxQL cannot join a time range with OR: it would silently leave rows out")
	}
	join := " AND "
	if q.Filters.Or {
		join = " OR "
	}
	return strings.Join(parts, join), timed, nil
}

var timeRe = regexp.MustCompile(`(?i)\btime\b`)

// windows bound a newest-first page: most pages are full within the last days, and an unbounded query would open every
// shard. A page that is not full is read again over a longer time, in the end over all of it, so nothing is left out.
var windows = []string{"7d", "180d", ""}

func (s *session) Rows(ctx context.Context, q db.RowQuery) (*db.Result, error) {
	start := time.Now()
	where, timed, err := s.where(ctx, q)
	if err != nil {
		return nil, err
	}
	dir := "DESC"
	for i, x := range q.Sort {
		if x.Column != "time" {
			return nil, errors.New("InfluxQL can only sort by time")
		}
		if i == 0 && !x.Desc {
			dir = "ASC"
		}
	}
	all, err := s.CachedColumns(ctx, q.ObjRef)
	if err != nil {
		return nil, err
	}
	var res *db.Result
	for _, w := range windows {
		if w != "" && (timed || dir == "ASC" || q.Limit <= 0) {
			continue
		}
		cond := where
		if w != "" {
			cond = "time > now() - " + w
			if where != "" {
				cond = "(" + where + ") AND " + cond
			}
		}
		text := "SELECT * FROM " + db.InfluxQuote(q.Name)
		if cond != "" {
			text += " WHERE " + cond
		}
		text += " ORDER BY time " + dir + dialect.PageTail(q.Limit, q.Offset, true)
		if res, err = s.Q(ctx, text); err != nil {
			return nil, err
		}
		if len(res.Rows) >= q.Limit {
			break
		}
	}
	res = pick(res, all, q.Columns)
	res.Duration = time.Since(start)
	return res, nil
}

// pick gives res the columns that were asked for (or all of the catalog's), in that order.
func pick(res *db.Result, all []db.Column, only []string) *db.Result {
	res = sqlbase.Fill(res, all)
	if len(only) == 0 {
		return res
	}
	out := *res
	out.Columns, out.Rows = nil, make([][]any, len(res.Rows))
	for _, n := range only {
		for i, c := range res.Columns {
			if c.Name != n {
				continue
			}
			out.Columns = append(out.Columns, c)
			for r := range res.Rows {
				out.Rows[r] = append(out.Rows[r], res.Rows[r][i])
			}
		}
	}
	return &out
}

const maxCounted = 100000

// Count: COUNT counts the values of a field, not points. With one field that is the number of points; with more the
// points are read to be counted, up to a limit.
// shortcut: past maxCounted points the count is an error, not a guess; upgrade: read the times in chunks and count them.
func (s *session) Count(ctx context.Context, q db.RowQuery, estimate bool) (db.Count, error) {
	if estimate && len(q.Filters.Active()) == 0 {
		return db.Count{}, errors.New("InfluxDB has no estimate of the number of points")
	}
	where, _, err := s.where(ctx, q)
	if err != nil {
		return db.Count{}, err
	}
	if where != "" {
		where = " WHERE " + where
	}
	from := " FROM " + db.InfluxQuote(q.Name) + where
	res, err := s.Q(ctx, "SELECT COUNT(*)"+from)
	if err != nil {
		return db.Count{}, fmt.Errorf("count: %w", err)
	}
	if len(res.Rows) == 0 {
		return db.Count{Exact: true}, nil
	}
	fields, most := 0, int64(0)
	for i, v := range res.Rows[0] {
		if res.Columns[i].Name != "time" {
			fields++
			most = max(most, sqlbase.Int(v))
		}
	}
	cols, err := s.CachedColumns(ctx, q.ObjRef)
	if err != nil {
		return db.Count{}, err
	}
	all := 0
	for _, c := range cols {
		if c.Type != "tag" && c.Type != "time" {
			all++
		}
	}
	if fields == 1 && all == 1 {
		return db.Count{N: most, Exact: true}, nil
	}
	if most <= maxCounted {
		if res, err = s.Q(ctx, fmt.Sprintf("SELECT *%s LIMIT %d", from, maxCounted+1)); err != nil {
			return db.Count{}, fmt.Errorf("count: %w", err)
		}
		if len(res.Rows) <= maxCounted {
			return db.Count{N: int64(len(res.Rows)), Exact: true}, nil
		}
	}
	return db.Count{}, fmt.Errorf("more than %d points: InfluxQL counts the values of one field, not points", maxCounted)
}

var _ db.Session = (*session)(nil)
var _ sqlbase.Backend = (*client)(nil)
