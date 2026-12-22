// Package athena is the Amazon Athena driver. It calls the JSON API with net/http and signs the requests with the
// SigV4 signer of the AWS SDK, so it needs no service module of its own.
//
// User and password are an access key (a temporary one is "secret:session token"); both empty use the default AWS
// chain. The Glue database is the database; region, workgroup, output_location and catalog are options. A SELECT is
// billed by the bytes it reads, so nothing here counts or reads a table that was not asked for.
package athena

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/db/awsconf"
	"manydb/internal/db/httpapi"
	"manydb/internal/db/sqlbase"
)

func init() { db.Register(drv{}) }

type drv struct{}

func (drv) Name() string { return config.Athena }

var dialect, _ = db.DialectFor("athena")

var engine = &sqlbase.Engine{
	Label: "Athena",
	Caps: db.Capabilities{
		Views: true, NoEdit: true, NoDesign: true, NoDrop: true, NoDatabases: true,
		Editor: "sql", Dialect: "athena", DatabaseNoun: "database", Explain: "text",
		Types: strings.Fields("tinyint smallint int bigint float double boolean string varchar(255) decimal(10,2) date timestamp binary"),
	},
	Dialect:    dialect,
	Databases:  databases,
	Use:        use,
	Objects:    objects,
	Columns:    columns,
	DDL:        ddl,
	Estimate:   estimate,
	CountCosts: true,
	FilterLit:  literal,
	Searchable: func(typ string) bool {
		t := strings.ToLower(typ)
		return t != "binary" && !strings.HasPrefix(t, "array") && !strings.HasPrefix(t, "map") && !strings.HasPrefix(t, "struct")
	},
}

func (drv) Open(ctx context.Context, c config.Connection, dial db.DialFunc) (db.Session, error) {
	if c.Options["session_token"] != "" {
		return nil, fmt.Errorf("connection %q: options are saved in plain text: write the session token into the password, after the secret key and a colon", c.Name)
	}
	secret, token, _ := strings.Cut(c.Password, ":")
	base := ""
	if strings.TrimSpace(c.Host) != "" {
		var err error
		if base, err = httpapi.Endpoint(c, "https"); err != nil {
			return nil, err
		}
	}
	api, err := httpapi.New("Athena", base, c, dial)
	if err != nil {
		return nil, err
	}
	api.Secret = append(api.Secret, secret, token)
	cfg, err := awsconf.Load(ctx, c, api.HC, c.Options["region"], secret, token)
	if err != nil {
		return nil, err
	}
	if cfg.Region == "" {
		return nil, errors.New("no region: add region=us-east-1 to the options (or set AWS_REGION)")
	}
	if base == "" {
		api.Base = "https://athena." + cfg.Region + ".amazonaws.com"
		if strings.HasPrefix(cfg.Region, "cn-") {
			api.Base += ".cn"
		}
	}
	if _, err := cfg.Credentials.Retrieve(ctx); err != nil {
		return nil, fmt.Errorf("no AWS credentials: give an access key and secret, or configure the default chain (AWS_ACCESS_KEY_ID, ~/.aws, SSO): %w", api.Clean(err))
	}
	signer := v4.NewSigner()
	api.Auth = func(r *http.Request, body []byte) error {
		creds, err := cfg.Credentials.Retrieve(r.Context())
		if err != nil {
			return fmt.Errorf("AWS credentials: %w", err)
		}
		sum := sha256.Sum256(body)
		return signer.SignHTTP(r.Context(), creds, r, hex.EncodeToString(sum[:]), "athena", cfg.Region, time.Now())
	}
	cl := &client{api: api, workgroup: c.Options["workgroup"], output: c.Options["output_location"], catalog: c.Options["catalog"], poll: 100 * time.Millisecond}
	if cl.catalog == "" {
		cl.catalog = "AwsDataCatalog"
	}
	if cl.output != "" && !strings.HasPrefix(cl.output, "s3://") {
		return nil, fmt.Errorf("connection %q: output_location must be an S3 address (s3://bucket/folder/)", c.Name)
	}
	name := strings.TrimSpace(c.Database)
	if name == "" {
		name = "default"
	}
	cl.setDatabase(name)
	octx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := cl.Ping(octx); err != nil {
		api.Close()
		return nil, fmt.Errorf("connect to Athena in %s: %w", cfg.Region, err)
	}
	for _, st := range c.Bootstrap {
		if _, err := cl.Query(octx, st, nil, 1); err != nil {
			api.Close()
			return nil, fmt.Errorf("bootstrap (%s): %w", st, err)
		}
	}
	return sqlbase.Open(engine, c, cl, "Amazon Athena "+cfg.Region, name, ""), nil
}

// client is a sqlbase.Backend over the Athena API.
type client struct {
	api                        *httpapi.Client
	workgroup, output, catalog string
	poll                       time.Duration // the first wait between two looks at a running query

	mu       sync.Mutex
	database string
}

func (c *client) setDatabase(name string) {
	c.mu.Lock()
	c.database = name
	c.mu.Unlock()
}

func (c *client) current() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.database
}

type apiError struct{ code, message string }

func (e *apiError) Error() string {
	switch e.code {
	case "ExpiredTokenException", "ExpiredToken":
		return "the AWS session has expired: sign in again or enter new credentials"
	case "UnrecognizedClientException", "InvalidSignatureException", "InvalidClientTokenId", "IncompleteSignatureException":
		return "AWS refused the login: check the access key and the secret key (" + e.code + ")"
	}
	if e.message == "" {
		return e.code
	}
	return e.message
}

func (e *apiError) retry() bool {
	return e.code == "ThrottlingException" || e.code == "TooManyRequestsException" || e.code == "InternalServerException"
}

// call sends one API action. Throttling is waited out; every action used here may be repeated (a query is started
// under a client token).
func (c *client) call(ctx context.Context, action string, in map[string]any, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	wait := 200 * time.Millisecond
	for try := 0; ; try++ {
		err := c.once(ctx, action, body, out)
		var ae *apiError
		if err == nil || try == 5 || !errors.As(err, &ae) || !ae.retry() {
			return err
		}
		if err := sleep(ctx, wait); err != nil {
			return err
		}
		wait *= 2
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *client) once(ctx context.Context, action string, body []byte, out any) error {
	status, _, raw, err := c.api.Do(ctx, http.MethodPost, "/", map[string]string{"Content-Type": "application/x-amz-json-1.1", "X-Amz-Target": "AmazonAthena." + action}, body)
	if err != nil {
		return err
	}
	if status >= 300 {
		var e struct {
			Type    string `json:"__type"`
			Message string `json:"message"`
			Upper   string `json:"Message"`
		}
		if json.Unmarshal(raw, &e) != nil || e.Type == "" {
			return fmt.Errorf("Athena: %d %s", status, http.StatusText(status))
		}
		if e.Message == "" {
			e.Message = e.Upper
		}
		if i := strings.LastIndexByte(e.Type, '#'); i >= 0 {
			e.Type = e.Type[i+1:]
		}
		return &apiError{e.Type, c.api.Text(e.Message)}
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("Athena: unexpected answer to %s: %w", action, err)
	}
	return nil
}

type execution struct {
	QueryExecution struct {
		StatementType string
		Status        struct {
			State             string
			StateChangeReason string
			AthenaError       struct{ ErrorMessage string }
		}
		Statistics struct {
			DataScannedInBytes          int64
			EngineExecutionTimeInMillis int64
		}
	}
}

type resultPage struct {
	UpdateCount *int64
	NextToken   string
	ResultSet   struct {
		Rows []struct {
			Data []struct{ VarCharValue *string }
		}
		ResultSetMetadata struct {
			ColumnInfo []struct{ Name, Type string }
		}
	}
}

func (c *client) Query(ctx context.Context, text string, args []any, limit int) (*db.Result, error) {
	text, err := sqlbase.Inline(text, args, dialect.Param, func(v any) string { return sqlbase.Lit(v, false, nil) })
	if err != nil {
		return nil, err
	}
	if limit > 0 {
		text, _ = db.LimitStatement("athena", text, limit+1)
	}
	if parts := db.Split("athena", text); len(parts) == 1 { // the API refuses a closing semicolon
		text = parts[0].Text
	}
	id, err := c.start(ctx, text)
	if err != nil {
		return nil, err
	}
	ex, err := c.wait(ctx, id)
	if err != nil {
		return nil, err
	}
	res := &db.Result{Message: scanned(ex.QueryExecution.Statistics.DataScannedInBytes)}
	header := ex.QueryExecution.StatementType == "DML" // its first row repeats the column names
	for token := ""; ; {
		in := map[string]any{"QueryExecutionId": id, "MaxResults": 1000}
		if token != "" {
			in["NextToken"] = token
		}
		var p resultPage
		if err := c.call(ctx, "GetQueryResults", in, &p); err != nil {
			return nil, fmt.Errorf("read rows: %w", err)
		}
		info := p.ResultSet.ResultSetMetadata.ColumnInfo
		if token == "" {
			if p.UpdateCount != nil {
				res.Affected = *p.UpdateCount
			}
			for _, ci := range info {
				res.Columns = append(res.Columns, db.ResultColumn{Name: ci.Name, Type: ci.Type})
			}
			res.HasRows = len(info) > 0 && (db.IsReadOnly("athena", text) || len(p.ResultSet.Rows) > 0)
		}
		for i, r := range p.ResultSet.Rows {
			row := make([]any, len(res.Columns))
			names := header && token == "" && i == 0 && len(r.Data) == len(res.Columns)
			for j := range row {
				if j >= len(r.Data) || r.Data[j].VarCharValue == nil {
					names = false
					continue
				}
				names = names && *r.Data[j].VarCharValue == res.Columns[j].Name
				row[j] = cell(res.Columns[j].Type, *r.Data[j].VarCharValue)
			}
			if names {
				continue
			}
			if limit > 0 && len(res.Rows) == limit {
				res.Truncated = true
				return res, nil
			}
			res.Rows = append(res.Rows, row)
		}
		if token = p.NextToken; token == "" {
			break
		}
	}
	if !res.HasRows {
		done := "Done"
		if res.Affected > 0 {
			done = sqlbase.AffectedMessage(res.Affected)
		}
		res.Columns, res.Message = nil, strings.TrimSuffix(done+", "+res.Message, ", ")
	}
	return res, nil
}

func (c *client) start(ctx context.Context, text string) (string, error) {
	tok := make([]byte, 24)
	if _, err := rand.Read(tok); err != nil {
		return "", err
	}
	in := map[string]any{"QueryString": text, "ClientRequestToken": hex.EncodeToString(tok),
		"QueryExecutionContext": map[string]string{"Database": c.current(), "Catalog": c.catalog}}
	if c.workgroup != "" {
		in["WorkGroup"] = c.workgroup
	}
	if c.output != "" {
		in["ResultConfiguration"] = map[string]string{"OutputLocation": c.output}
	}
	var out struct{ QueryExecutionId string }
	if err := c.call(ctx, "StartQueryExecution", in, &out); err != nil {
		if strings.Contains(err.Error(), "output location") || strings.Contains(err.Error(), "outputLocation") {
			return "", fmt.Errorf("%w (set output_location=s3://bucket/folder/ or a workgroup that has one in the connection's options)", err)
		}
		return "", err
	}
	return out.QueryExecutionId, nil
}

// wait looks at the query until it ends; when the caller gives up the query is stopped, because it is billed as it runs.
func (c *client) wait(ctx context.Context, id string) (*execution, error) {
	every := c.poll
	for {
		var ex execution
		err := c.call(ctx, "GetQueryExecution", map[string]any{"QueryExecutionId": id}, &ex)
		if err == nil {
			st := ex.QueryExecution.Status
			switch st.State {
			case "SUCCEEDED":
				return &ex, nil
			case "FAILED":
				msg := st.StateChangeReason
				if msg == "" {
					msg = st.AthenaError.ErrorMessage
				}
				if msg == "" {
					msg = "the query failed without a reason"
				}
				return nil, errors.New(c.api.Text(msg))
			case "CANCELLED":
				return nil, errors.New("the query was cancelled")
			}
			err = sleep(ctx, every)
			every = min(every*3/2, 2*time.Second)
		}
		if err != nil {
			c.stop(id)
			return nil, err
		}
	}
}

func (c *client) stop(id string) {
	ctx, done := context.WithTimeout(context.Background(), 5*time.Second)
	defer done()
	c.call(ctx, "StopQueryExecution", map[string]any{"QueryExecutionId": id}, nil)
}

func scanned(n int64) string {
	if n <= 0 {
		return ""
	}
	f, u := float64(n), 0
	for f >= 1000 && u < 5 {
		f, u = f/1000, u+1
	}
	return "scanned " + strconv.FormatFloat(f, 'f', []int{0, 1}[min(u, 1)], 64) + " " + []string{"bytes", "kB", "MB", "GB", "TB", "PB"}[u]
}

// cell converts one value by its Trino type. Decimals and times stay text: that is the only exact form.
func cell(typ, s string) any {
	switch strings.ToLower(typ) {
	case "tinyint", "smallint", "integer", "int", "bigint":
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n
		}
	case "float", "real", "double":
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return f
		}
	case "boolean":
		if s == "true" || s == "false" {
			return s == "true"
		}
	case "varbinary":
		if b, err := hex.DecodeString(strings.ReplaceAll(s, " ", "")); err == nil {
			return b
		}
	}
	return s
}

var (
	intRe = regexp.MustCompile(`^[+-]?\d+$`)
	numRe = regexp.MustCompile(`^[+-]?(\d+(\.\d*)?|\.\d+)([eE][+-]?\d+)?$`)
)

// literal writes a filter value as a literal of the column's (Hive) type. A value that does not fit stays text, and
// Athena's own message says what is wrong.
func literal(typ, v string) string {
	t, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(typ)), "(")
	text := sqlbase.Lit(v, false, nil)
	switch t {
	case "tinyint", "smallint", "int", "integer", "bigint":
		if intRe.MatchString(v) {
			return v
		}
		if numRe.MatchString(v) {
			return "DECIMAL " + text
		}
	case "decimal":
		if numRe.MatchString(v) && !strings.ContainsAny(v, "eE") {
			return "DECIMAL " + text
		}
	case "float", "real", "double":
		if numRe.MatchString(v) {
			return "DOUBLE " + text
		}
	case "boolean":
		if b, err := strconv.ParseBool(strings.ToLower(v)); err == nil {
			return strconv.FormatBool(b)
		}
	case "date":
		return "DATE " + text
	case "timestamp":
		return "TIMESTAMP " + text
	}
	return text
}

// Run executes statements one by one (Athena has no transactions).
func (c *client) Run(ctx context.Context, stmts []db.Statement, _ bool) (int, error) {
	for i, st := range stmts {
		if _, err := c.Query(ctx, st.Text, st.Args, 0); err != nil {
			return i, err
		}
	}
	return len(stmts), nil
}

func (c *client) Ping(ctx context.Context) error {
	return c.call(ctx, "ListDatabases", c.in(map[string]any{"CatalogName": c.catalog, "MaxResults": 1}), nil)
}

// in adds the workgroup, which the catalog actions take too.
func (c *client) in(m map[string]any) map[string]any {
	if c.workgroup != "" {
		m["WorkGroup"] = c.workgroup
	}
	return m
}

func (c *client) Close() error { return c.api.Close() }

func cl(s *sqlbase.Session) *client { return s.B.(*client) }

func databases(ctx context.Context, s *sqlbase.Session) ([]string, error) {
	c := cl(s)
	var out []string
	for token := ""; ; {
		in := c.in(map[string]any{"CatalogName": c.catalog, "MaxResults": 50})
		if token != "" {
			in["NextToken"] = token
		}
		var p struct {
			DatabaseList []struct{ Name string }
			NextToken    string
		}
		if err := c.call(ctx, "ListDatabases", in, &p); err != nil {
			return nil, fmt.Errorf("list databases: %w", err)
		}
		for _, d := range p.DatabaseList {
			out = append(out, d.Name)
		}
		if token = p.NextToken; token == "" {
			return out, nil
		}
	}
}

func use(ctx context.Context, s *sqlbase.Session, name string) error {
	all, err := databases(ctx, s)
	if err != nil {
		return err
	}
	for _, d := range all {
		if d == name {
			cl(s).setDatabase(name)
			s.SetCurrent(name, "")
			return nil
		}
	}
	return fmt.Errorf("Athena has no database %q in %s", name, cl(s).catalog)
}

type table struct {
	Name, TableType string
	Columns         []struct{ Name, Type, Comment string }
	PartitionKeys   []struct{ Name, Type, Comment string }
	Parameters      map[string]string
}

func objects(ctx context.Context, s *sqlbase.Session, _ string) ([]db.Object, error) {
	c := cl(s)
	var out []db.Object
	for token := ""; ; {
		in := c.in(map[string]any{"CatalogName": c.catalog, "DatabaseName": s.CurrentDatabase(), "MaxResults": 50})
		if token != "" {
			in["NextToken"] = token
		}
		var p struct {
			TableMetadataList []table
			NextToken         string
		}
		if err := c.call(ctx, "ListTableMetadata", in, &p); err != nil {
			return nil, fmt.Errorf("list tables: %w", err)
		}
		for _, t := range p.TableMetadataList {
			k := db.KindTable
			if t.TableType == "VIRTUAL_VIEW" {
				k = db.KindView
			}
			out = append(out, db.Object{ObjRef: db.ObjRef{Name: t.Name, Kind: k}})
		}
		if token = p.NextToken; token == "" {
			return out, nil
		}
	}
}

func meta(ctx context.Context, s *sqlbase.Session, name string) (*table, error) {
	c := cl(s)
	var p struct{ TableMetadata table }
	if err := c.call(ctx, "GetTableMetadata", c.in(map[string]any{"CatalogName": c.catalog, "DatabaseName": s.CurrentDatabase(), "TableName": name}), &p); err != nil {
		return nil, fmt.Errorf("table %s: %w", name, err)
	}
	return &p.TableMetadata, nil
}

func columns(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) ([]db.Column, error) {
	t, err := meta(ctx, s, ref.Name)
	if err != nil {
		return nil, err
	}
	var out []db.Column
	for _, c := range t.Columns {
		out = append(out, db.Column{Name: c.Name, Type: c.Type, Nullable: true, Extra: c.Comment})
	}
	for _, c := range t.PartitionKeys { // SELECT * puts them last too
		out = append(out, db.Column{Name: c.Name, Type: c.Type, Nullable: true, Extra: strings.TrimSpace("partition key " + c.Comment)})
	}
	return out, nil
}

// estimate is the row count a Glue crawler or ANALYZE left on the table, if one did.
func estimate(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (int64, bool) {
	t, err := meta(ctx, s, ref.Name)
	if err != nil {
		return 0, false
	}
	for _, k := range []string{"recordCount", "numRows"} {
		if n, err := strconv.ParseInt(t.Parameters[k], 10, 64); err == nil && n > 0 {
			return n, true
		}
	}
	return 0, false
}

// ddl asks Athena for the statement: SHOW CREATE is Hive syntax for tables (backticks) and Trino's for views.
func ddl(ctx context.Context, s *sqlbase.Session, ref db.ObjRef) (string, error) {
	q := "SHOW CREATE TABLE `" + strings.ReplaceAll(ref.Name, "`", "``") + "`"
	if ref.Kind == db.KindView {
		q = "SHOW CREATE VIEW " + dialect.Quote(ref.Name)
	}
	res, err := s.Q(ctx, q)
	if err != nil {
		return "", fmt.Errorf("definition of %s: %w", ref.Name, err)
	}
	lines := make([]string, len(res.Rows))
	for i, r := range res.Rows {
		lines[i] = sqlbase.Str(r[0])
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "; \n") + ";", nil
}

var _ sqlbase.Backend = (*client)(nil)
var _ aws.HTTPClient = (*http.Client)(nil)
