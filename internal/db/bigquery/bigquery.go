package bigquery

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

func init() { db.Register(drv{}) }

type drv struct{}

func (drv) Name() string { return config.BigQuery }

var dialect, _ = db.DialectFor("bigquery")

var q = dialect.Quote

var engine = &sqlbase.Engine{
	Label: "BigQuery",
	Caps: db.Capabilities{
		Schemas: true, Views: true, MatViews: true, ForeignKeys: true,
		Editor: "sql", Dialect: "bigquery", DatabaseNoun: "project", NoDatabases: true, Explain: "none",
		Types: strings.Fields("INT64 FLOAT64 NUMERIC BIGNUMERIC BOOL STRING BYTES DATE DATETIME TIME TIMESTAMP JSON GEOGRAPHY ARRAY<STRING> STRUCT<a_INT64>"),
	},
	Dialect:     dialect,
	Schemas:     schemas,
	Objects:     objects,
	Columns:     columns,
	ForeignKeys: foreignKeys,
	DDL:         ddl,
	Estimate:    estimate,
	Plan:        plan,
	Admin:       admin,
	Searchable: func(typ string) bool {
		t := strings.ToUpper(typ)
		return !strings.HasPrefix(t, "BYTES") && !strings.HasPrefix(t, "ARRAY") && !strings.HasPrefix(t, "STRUCT") && t != "GEOGRAPHY" && t != "JSON"
	},
	DDLRules: sqlbase.DDLRules{
		NoIndexes:        true,
		FixedConstraints: true, // keys are informational and set at CREATE TABLE
		KeySuffix:        " NOT ENFORCED",
		NoFKUpdate:       true,
		ModifyColumn:     modifyColumn,
		Clone: func(src, dst string, withData bool) []string {
			if withData {
				return []string{"CREATE TABLE " + dst + " COPY " + src}
			}
			return []string{"CREATE TABLE " + dst + " LIKE " + src}
		},
	},
}

func init() {
	for i, t := range engine.Caps.Types {
		engine.Caps.Types[i] = strings.ReplaceAll(t, "_", " ")
	}
}

func modifyColumn(tbl string, old, new db.Column) ([]string, error) {
	var out []string
	col := "ALTER TABLE " + tbl + " ALTER COLUMN " + q(new.Name)
	if !strings.EqualFold(strings.TrimSpace(old.Type), strings.TrimSpace(new.Type)) {
		out = append(out, col+" SET DATA TYPE "+new.Type)
	}
	if old.Nullable != new.Nullable {
		if !new.Nullable {
			return nil, fmt.Errorf("BigQuery cannot make an existing column (%q) REQUIRED", new.Name)
		}
		out = append(out, col+" DROP NOT NULL")
	}
	if od, nd := strings.TrimSpace(old.Default), strings.TrimSpace(new.Default); od != nd {
		if nd == "" {
			out = append(out, col+" DROP DEFAULT")
		} else {
			out = append(out, col+" SET DEFAULT "+nd)
		}
	}
	return out, nil
}

// endpoint is the API root: Google's, or a custom host (the emulator, a private endpoint). A custom host speaks
// plain HTTP unless it carries https:// or ssl_mode asks for TLS.
func endpoint(c config.Connection) (string, error) {
	if strings.TrimSpace(c.Host) == "" {
		return "https://bigquery.googleapis.com/bigquery/v2", nil
	}
	scheme, host, port, err := config.SplitEndpointHost(c.Host)
	if err != nil {
		return "", fmt.Errorf("connection %q: host: %w", c.Name, err)
	}
	if scheme == "" {
		scheme = "http"
		switch c.SSLMode {
		case "require", "verify-ca", "verify-full", "verify-identity":
			scheme = "https"
		}
	}
	if port == "" && c.Port != 0 {
		port = strconv.Itoa(c.Port)
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	}
	return scheme + "://" + host + "/bigquery/v2", nil
}

func (drv) Open(ctx context.Context, c config.Connection, dial db.DialFunc) (db.Session, error) {
	project := strings.TrimSpace(c.Database)
	if project == "" {
		return nil, fmt.Errorf("connection %q: database must be the Google Cloud project id", c.Name)
	}
	base, err := endpoint(c)
	if err != nil {
		return nil, err
	}
	auth, err := source(c)
	if err != nil {
		return nil, fmt.Errorf("connection %q: %w", c.Name, err)
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	dial.Use(tr)
	cl := &client{base: base, project: project, location: c.Options["location"], hc: &http.Client{Transport: tr, Timeout: 5 * time.Minute}, auth: auth}
	dataset := c.Options["dataset"]
	cl.dataset = func() string { return dataset }
	octx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	sets, err := listDatasets(octx, cl)
	if err != nil {
		return nil, fmt.Errorf("connect to BigQuery project %s: %w", project, err)
	}
	if dataset == "" && len(sets) > 0 {
		dataset = sets[0]
	}
	s := sqlbase.Open(engine, c, cl, "BigQuery", project, dataset)
	base2 := sqlbase.Base(s)
	cl.dataset = base2.CurrentSchema // unqualified names follow the schema the sidebar shows
	for _, st := range c.Bootstrap {
		if _, err := cl.Query(octx, st, nil, 1); err != nil {
			return nil, fmt.Errorf("bootstrap (%s): %w", st, err)
		}
	}
	return s, nil
}

func bq(s *sqlbase.Session) *client { return s.B.(*client) }

func listDatasets(ctx context.Context, c *client) ([]string, error) {
	var out []string
	token := ""
	for {
		var page struct {
			Datasets []struct {
				Ref struct {
					ID string `json:"datasetId"`
				} `json:"datasetReference"`
			} `json:"datasets"`
			Next string `json:"nextPageToken"`
		}
		qv := url.Values{"maxResults": {"1000"}}
		if token != "" {
			qv.Set("pageToken", token)
		}
		if err := c.do(ctx, http.MethodGet, "/projects/"+url.PathEscape(c.project)+"/datasets", qv, nil, &page); err != nil {
			return nil, err
		}
		for _, d := range page.Datasets {
			out = append(out, d.Ref.ID)
		}
		if token = page.Next; token == "" {
			return out, nil
		}
	}
}

func schemas(ctx context.Context, s *sqlbase.Session) ([]string, error) {
	out, err := listDatasets(ctx, bq(s))
	if err != nil {
		return nil, fmt.Errorf("list datasets: %w", err)
	}
	return out, nil
}

var kinds = map[string]db.Kind{"TABLE": db.KindTable, "EXTERNAL": db.KindTable, "SNAPSHOT": db.KindTable, "VIEW": db.KindView, "MATERIALIZED_VIEW": db.KindMatView}

func objects(ctx context.Context, s *sqlbase.Session, schema string) ([]db.Object, error) {
	if schema == "" {
		return nil, nil
	}
	c := bq(s)
	var out []db.Object
	token := ""
	for {
		var page struct {
			Tables []struct {
				Ref struct {
					ID string `json:"tableId"`
				} `json:"tableReference"`
				Type string `json:"type"`
			} `json:"tables"`
			Next string `json:"nextPageToken"`
		}
		qv := url.Values{"maxResults": {"1000"}}
		if token != "" {
			qv.Set("pageToken", token)
		}
		if err := c.do(ctx, http.MethodGet, "/projects/"+url.PathEscape(c.project)+"/datasets/"+url.PathEscape(schema)+"/tables", qv, nil, &page); err != nil {
			return nil, fmt.Errorf("list tables of %s: %w", schema, err)
		}
		for _, t := range page.Tables {
			k, ok := kinds[t.Type]
			if !ok {
				k = db.KindTable
			}
			o := db.Object{ObjRef: db.ObjRef{Schema: schema, Name: t.Ref.ID, Kind: k}}
			if t.Type == "EXTERNAL" || t.Type == "SNAPSHOT" {
				o.Detail = strings.ToLower(t.Type)
			}
			out = append(out, o)
		}
		if token = page.Next; token == "" {
			return out, nil
		}
	}
}

type table struct {
	Type    string `json:"type"`
	NumRows string `json:"numRows"`
	Schema  struct {
		Fields []field `json:"fields"`
	} `json:"schema"`
	View struct {
		Query string `json:"query"`
	} `json:"view"`
	MatView struct {
		Query string `json:"query"`
	} `json:"materializedView"`
	Constraints struct {
		PrimaryKey struct {
			Columns []string `json:"columns"`
		} `json:"primaryKey"`
		ForeignKeys []struct {
			Name string `json:"name"`
			Ref  struct {
				Dataset string `json:"datasetId"`
				Table   string `json:"tableId"`
			} `json:"referencedTable"`
			Columns []struct {
				From string `json:"referencingColumn"`
				To   string `json:"referencedColumn"`
			} `json:"columnReferences"`
		} `json:"foreignKeys"`
	} `json:"tableConstraints"`
}

func getTable(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (*table, error) {
	if ref.Schema == "" {
		return nil, errors.New("no dataset: pick one in the sidebar or set options.dataset")
	}
	c := bq(s)
	var t table
	err := c.do(ctx, http.MethodGet, "/projects/"+url.PathEscape(c.project)+"/datasets/"+url.PathEscape(ref.Schema)+"/tables/"+url.PathEscape(ref.Name), nil, nil, &t)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func fksOf(t *table) []db.ForeignKey {
	var out []db.ForeignKey
	for _, fk := range t.Constraints.ForeignKeys {
		f := db.ForeignKey{Name: fk.Name, RefSchema: fk.Ref.Dataset, RefTable: fk.Ref.Table}
		for _, c := range fk.Columns {
			f.Columns, f.RefColumns = append(f.Columns, c.From), append(f.RefColumns, c.To)
		}
		out = append(out, f)
	}
	return out
}

func columns(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.Column, error) {
	t, err := getTable(ctx, s, ref)
	if err != nil {
		return nil, fmt.Errorf("columns of %s: %w", ref.Name, err)
	}
	fks := fksOf(t)
	out := make([]db.Column, len(t.Schema.Fields))
	for i, f := range t.Schema.Fields {
		c := db.Column{Name: f.Name, Type: typeName(f), Nullable: !strings.EqualFold(f.Mode, "REQUIRED")}
		if f.Default != "" {
			c.Default, c.HasDef = f.Default, true
		}
		for _, k := range t.Constraints.PrimaryKey.Columns {
			c.PK = c.PK || k == f.Name
		}
		for j := range fks {
			if len(fks[j].Columns) == 1 && fks[j].Columns[0] == f.Name {
				c.FK = &fks[j]
			}
		}
		out[i] = c
	}
	return out, nil
}

func foreignKeys(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.ForeignKey, error) {
	t, err := getTable(ctx, s, ref)
	if err != nil {
		return nil, fmt.Errorf("foreign keys of %s: %w", ref.Name, err)
	}
	return fksOf(t), nil
}

func ddl(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (string, error) {
	t, err := getTable(ctx, s, ref)
	if err != nil {
		return "", fmt.Errorf("definition of %s: %w", ref.Name, err)
	}
	name := dialect.QualifiedName(ref)
	switch {
	case t.View.Query != "":
		return "CREATE VIEW " + name + " AS\n" + t.View.Query + ";", nil
	case t.MatView.Query != "":
		return "CREATE MATERIALIZED VIEW " + name + " AS\n" + t.MatView.Query + ";", nil
	}
	def, err := s.TableDef(ctx, ref)
	if err != nil {
		return "", err
	}
	st, err := s.PlanTable(nil, def)
	if err != nil {
		return "", err
	}
	parts := make([]string, len(st))
	for i, x := range st {
		parts[i] = x.Text + ";"
	}
	return strings.Join(parts, "\n"), nil
}

func estimate(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (int64, bool) {
	t, err := getTable(ctx, s, ref)
	if err != nil || t.NumRows == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(t.NumRows, 10, 64)
	return n, err == nil
}

// plan types every value by its column before the shared planner runs: BigQuery compares an INT64 column with
// an INT64 parameter only, never with text.
func plan(s *sqlbase.Session, changes []db.Change) ([]db.Statement, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	typedChanges := make([]db.Change, len(changes))
	for i, c := range changes {
		cols, err := s.CachedColumns(ctx, c.ObjRef)
		if err != nil {
			return nil, err
		}
		types := map[string]string{}
		for _, col := range cols {
			types[col.Name] = col.Type
		}
		conv := func(in []db.KeyVal) ([]db.KeyVal, error) {
			out := make([]db.KeyVal, len(in))
			for j, kv := range in {
				v, err := typedValue(kv.Col, types[kv.Col], kv.Val)
				if err != nil {
					return nil, err
				}
				out[j] = db.KeyVal{Col: kv.Col, Val: v}
			}
			return out, nil
		}
		nc := c
		nc.ObjRef = s.Full(c.ObjRef)
		key, err := keyed(c.Key, types)
		if err != nil {
			return nil, err
		}
		if nc.Key, err = conv(key); err != nil {
			return nil, err
		}
		set, err := nestedValues(c.Set, types) // a list or a record comes as its JSON text
		if err != nil {
			return nil, err
		}
		if nc.Set, err = conv(set); err != nil {
			return nil, err
		}
		typedChanges[i] = nc
	}
	return db.PlanSQL(dialect, typedChanges)
}

// keyed writes the conditions on the columns that = does not compare: a row without a key is found by all of its values.
// ARRAY, STRUCT and JSON are compared through their JSON text, which the server writes for both sides.
func keyed(in []db.KeyVal, types map[string]string) ([]db.KeyVal, error) {
	out := make([]db.KeyVal, len(in))
	for i, kv := range in {
		out[i] = kv
		if db.IsNull(kv.Val) {
			continue
		}
		col, t := q(kv.Col), strings.ToUpper(types[kv.Col])
		s, _ := kv.Val.(string)
		switch {
		case strings.HasPrefix(t, "ARRAY") && strings.TrimSpace(s) == "[]": // how a list that is NULL is read too
			out[i].Val = db.Match{Pre: "(" + col + " IS NULL OR ARRAY_LENGTH(" + col + ") = 0)"}
		case strings.HasPrefix(t, "ARRAY"), strings.HasPrefix(t, "STRUCT"), t == "JSON":
			lit, ok, err := db.BigQueryLiteral(types[kv.Col], kv.Val)
			if err != nil || !ok {
				return nil, fmt.Errorf("the row cannot be found by its column %s (%s), change it with a statement in the SQL editor: %w", kv.Col, t, cmp.Or(err, errors.New("its value has no literal")))
			}
			out[i].Val = db.Match{Pre: "TO_JSON_STRING(" + col + ") = TO_JSON_STRING(" + lit + ")"}
		case t == "GEOGRAPHY":
			out[i].Val = db.Match{Pre: "ST_ASTEXT(" + col + ") = ", Val: s}
		case t == "FLOAT64":
			f, isFloat := kv.Val.(float64)
			if isFloat && math.IsNaN(f) || strings.EqualFold(strings.TrimSpace(s), "nan") {
				out[i].Val = db.Match{Pre: "IS_NAN(" + col + ")"}
			}
		}
	}
	return out, nil
}

// nestedValues spells ARRAY, STRUCT and JSON values out in the statement: the parameter of a list or a
// record would need its type described field by field, and the emulator stores a JSON parameter as a string.
func nestedValues(in []db.KeyVal, types map[string]string) ([]db.KeyVal, error) {
	out := make([]db.KeyVal, len(in))
	for i, kv := range in {
		out[i] = kv
		if t := strings.ToUpper(types[kv.Col]); !strings.HasPrefix(t, "ARRAY") && !strings.HasPrefix(t, "STRUCT") && t != "JSON" {
			continue
		}
		lit, ok, err := db.BigQueryLiteral(types[kv.Col], kv.Val)
		if err != nil {
			return nil, fmt.Errorf("column %s: %w", kv.Col, err)
		}
		if ok {
			out[i].Val = db.Expr(lit)
		}
	}
	return out, nil
}

// typedValue converts text typed into a cell to the column's type.
func typedValue(col, typ string, v any) (any, error) {
	s, ok := v.(string)
	if !ok {
		return v, nil
	}
	bad := func() (any, error) { return nil, fmt.Errorf("column %s is %s: %q is not one", col, typ, s) }
	switch t := strings.ToUpper(typ); {
	case t == "INT64":
		n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
		if err != nil {
			return bad()
		}
		return n, nil
	case t == "FLOAT64":
		f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
		if err != nil {
			return bad()
		}
		return f, nil
	case t == "BOOL":
		switch strings.ToLower(strings.TrimSpace(s)) {
		case "true", "t", "1":
			return true, nil
		case "false", "f", "0":
			return false, nil
		}
		return bad()
	case t == "TIMESTAMP":
		for _, l := range []string{time.DateTime, "2006-01-02T15:04:05", time.DateOnly} { // without a zone it is UTC, as it is shown; the server's default can be another
			if at, err := time.Parse(l, strings.TrimSpace(s)); err == nil {
				return at, nil
			}
		}
		return typed{Type: t, Value: s}, nil
	case t == "NUMERIC" || t == "BIGNUMERIC" || t == "DATE" || t == "DATETIME" || t == "TIME" || t == "JSON" || t == "GEOGRAPHY":
		return typed{Type: t, Value: s}, nil
	case strings.HasPrefix(t, "ARRAY") || strings.HasPrefix(t, "STRUCT"):
		return nil, fmt.Errorf("column %s is %s: edit it with a statement in the SQL editor", col, typ)
	}
	return s, nil
}

func admin(s *sqlbase.Session, op db.AdminOp, ref db.ObjRef, opts map[string]string) ([]db.Statement, bool, error) {
	switch op {
	case db.OpRenameObject:
		if ref.Kind != db.KindTable {
			return nil, true, fmt.Errorf("BigQuery renames tables only, not a %s", ref.Kind)
		}
	case db.OpCreateDatabase, db.OpDropDatabase, db.OpRenameDatabase:
		return nil, true, errors.New("a BigQuery project is managed in the Google Cloud console; create a dataset (schema) instead")
	}
	return nil, false, nil
}
