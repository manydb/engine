// Package mongo is the MongoDB driver. A "table" is a collection; statements are Mongo-shell
// JavaScript (evaluated with goja) or raw extended-JSON commands.
package mongo

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	mdb "go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"

	"manydb/internal/config"
	"manydb/internal/db"
)

func init() { db.Register(driver{}) }

type driver struct{}

func (driver) Name() string { return config.Mongo }

type dialer db.DialFunc

func (d dialer) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	return d(ctx, network, addr)
}

type session struct {
	client *mdb.Client
	info   string
	noAck  bool // w=0: the driver allows no session of our own (see killable)

	mu    sync.Mutex
	cur   string
	cache map[string]*colInfo // "db.coll" -> sampled structure
}

func tlsConfig(c config.Connection) (*tls.Config, error) {
	switch c.SSLMode {
	case "", "disable", "prefer": // MongoDB has no opportunistic TLS: prefer means plain
		return nil, nil
	case "require", "verify-ca", "verify-full", "verify-identity":
	default:
		return nil, fmt.Errorf("unsupported ssl_mode %q for mongodb", c.SSLMode)
	}
	cfg := &tls.Config{ServerName: c.Host, MinVersion: tls.VersionTLS12}
	if c.SSLCA != "" {
		pem, err := os.ReadFile(c.SSLCA)
		if err != nil {
			return nil, fmt.Errorf("ssl_ca: %w", err)
		}
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("ssl_ca %s: no certificates found", c.SSLCA)
		}
	}
	if c.SSLCert != "" || c.SSLKey != "" {
		cert, err := tls.LoadX509KeyPair(c.SSLCert, c.SSLKey)
		if err != nil {
			return nil, fmt.Errorf("ssl_cert/ssl_key: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	switch c.SSLMode {
	case "require":
		cfg.InsecureSkipVerify = true
	case "verify-ca": // verify the chain but not the host name
		cfg.InsecureSkipVerify = true
		cfg.VerifyConnection = func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 {
				return errors.New("server sent no certificate")
			}
			opts := x509.VerifyOptions{Roots: cfg.RootCAs, Intermediates: x509.NewCertPool()}
			for _, ic := range cs.PeerCertificates[1:] {
				opts.Intermediates.AddCert(ic)
			}
			_, err := cs.PeerCertificates[0].Verify(opts)
			return err
		}
	}
	return cfg, nil
}

func (driver) Open(ctx context.Context, c config.Connection, dial db.DialFunc) (db.Session, error) {
	tc, err := tlsConfig(c)
	if err != nil {
		return nil, err
	}
	opts := options.Client().
		SetHosts([]string{net.JoinHostPort(c.Host, strconv.Itoa(c.EffectivePort()))}).
		SetDirect(true).SetMaxPoolSize(8).SetAppName("manydb").
		SetServerSelectionTimeout(10 * time.Second)
	if tc != nil {
		opts.SetTLSConfig(tc)
	}
	if dial != nil {
		opts.SetDialer(dialer(dial))
	}
	if c.User != "" {
		src := c.Options["authSource"]
		if src == "" {
			src = "admin"
		}
		opts.SetAuth(options.Credential{AuthSource: src, Username: c.User, Password: c.Password, PasswordSet: c.Password != ""})
	}
	cl, err := mdb.Connect(opts)
	if err != nil {
		return nil, fmt.Errorf("mongodb connect: %w", err)
	}
	s := &session{noAck: c.Options["w"] == "0", client: cl, cur: c.Database, cache: map[string]*colInfo{}}
	if s.cur == "" {
		s.cur = "test"
	}
	fail := func(err error) (db.Session, error) {
		_ = s.Close()
		return nil, err
	}
	if err := cl.Ping(ctx, nil); err != nil {
		return fail(fmt.Errorf("mongodb ping: %w", err))
	}
	bi, err := s.runCmd(ctx, "admin", bson.D{{Key: "buildInfo", Value: 1}})
	if err != nil {
		return fail(fmt.Errorf("mongodb buildInfo: %w", err))
	}
	if v, _ := lookup(bi, "version"); v != nil {
		s.info = fmt.Sprintf("MongoDB %v", v)
	}
	// Without credentials ping and buildInfo succeed even on a server that needs auth (wrong credentials
	// already fail the ping handshake), so try listCollections, the first command that needs it.
	if c.User == "" {
		if _, err := s.runCmd(ctx, s.cur, bson.D{{Key: "listCollections", Value: 1}, {Key: "nameOnly", Value: true}, {Key: "authorizedCollections", Value: true}}); err != nil {
			return fail(fmt.Errorf("mongodb: %w", err))
		}
	}
	for _, b := range c.Bootstrap {
		if _, err := s.Exec(ctx, b, 0); err != nil {
			return fail(fmt.Errorf("bootstrap (%s): %w", b, err))
		}
	}
	return s, nil
}

func (s *session) Caps() db.Capabilities {
	return db.Capabilities{Indexes: true, Views: true, Document: true, ProcessList: true, NoBulkUpdate: true, Editor: "mongo", Dialect: "mongo", DatabaseNoun: "database",
		CloneNote: "The indexes and the options (validation, collation, capped, time series) are copied too. A shard key and Atlas Search indexes are not."}
}

func (s *session) ServerInfo() string                        { return s.info }
func (s *session) Ping(ctx context.Context) error            { return s.client.Ping(ctx, nil) }
func (s *session) CurrentSchema() string                     { return "" }
func (s *session) Schemas(context.Context) ([]string, error) { return nil, nil }
func (s *session) Triggers(context.Context, db.ObjRef) ([]db.Trigger, error) {
	return nil, nil
}
func (s *session) ForeignKeys(context.Context, db.ObjRef) ([]db.ForeignKey, error) {
	return nil, nil
}
func (s *session) PlanTable(old, new *db.TableDef) ([]db.Statement, error) {
	return nil, errors.New("MongoDB collections have no fixed structure to edit")
}

func (s *session) Close() error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return s.client.Disconnect(ctx)
}

func (s *session) CurrentDatabase() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cur
}

func (s *session) UseDatabase(_ context.Context, name string) error {
	if name == "" {
		return errors.New("database name is empty")
	}
	s.mu.Lock()
	s.cur = name
	s.mu.Unlock()
	return nil
}

func (s *session) databases(ctx context.Context) ([]string, error) {
	names, err := s.client.ListDatabaseNames(ctx, bson.D{}, options.ListDatabases().SetAuthorizedDatabases(true))
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	return names, nil
}

func (s *session) Databases(ctx context.Context) ([]string, error) {
	n, err := s.databases(ctx)
	if err != nil {
		return nil, fmt.Errorf("list databases: %w", err)
	}
	return n, nil
}

// runCmd runs a command and turns writeErrors into an error.
func (s *session) runCmd(ctx context.Context, dbn string, cmd bson.D) (bson.D, error) {
	var out bson.D
	if err := s.client.Database(dbn).RunCommand(ctx, cmd).Decode(&out); err != nil {
		return nil, err
	}
	if we, ok := lookup(out, "writeErrors"); ok {
		if arr, _ := we.(bson.A); len(arr) > 0 {
			if d, ok := arr[0].(bson.D); ok {
				if m, _ := lookup(d, "errmsg"); m != nil {
					return out, fmt.Errorf("%v", m)
				}
			}
		}
	}
	return out, nil
}

// collections lists the collections of a database. A user who has rights on single collections only may not list them all,
// but may ask for the names of those.
func (s *session) collections(ctx context.Context, dbn string) ([]mdb.CollectionSpecification, error) {
	d := s.client.Database(dbn)
	specs, err := d.ListCollectionSpecifications(ctx, bson.D{})
	var ce mdb.CommandError
	if errors.As(err, &ce) && ce.Code == 13 { // Unauthorized
		own, oerr := d.ListCollectionSpecifications(ctx, bson.D{}, options.ListCollections().SetNameOnly(true).SetAuthorizedCollections(true))
		if oerr == nil {
			return own, nil
		}
	}
	return specs, err
}

func (s *session) Objects(ctx context.Context, _ string) ([]db.Object, error) {
	dbn := s.CurrentDatabase()
	d := s.client.Database(dbn)
	specs, err := s.collections(ctx, dbn)
	if err != nil {
		return nil, fmt.Errorf("list collections: %w", err)
	}
	sort.Slice(specs, func(i, j int) bool { return specs[i].Name < specs[j].Name })
	var out []db.Object
	for _, sp := range specs {
		if strings.HasPrefix(sp.Name, "system.") {
			continue
		}
		o := db.Object{ObjRef: db.ObjRef{Name: sp.Name, Kind: db.KindTable}}
		if sp.Type == "view" {
			o.Kind = db.KindView
		}
		out = append(out, o)
	}
	// Document counts are one round trip each: run them concurrently (bounded), not one after another.
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i := range out {
		if out[i].Kind == db.KindView {
			continue
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(o *db.Object) {
			defer func() { <-sem; wg.Done() }()
			if n, err := d.Collection(o.Name).EstimatedDocumentCount(ctx); err == nil {
				o.Detail = strconv.FormatInt(n, 10)
			}
		}(&out[i])
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return out, nil
}

// sample reads the first 100 documents and caches the inferred field types.
func (s *session) sample(ctx context.Context, coll string) (*colInfo, error) {
	dbn := s.CurrentDatabase()
	cur, err := s.client.Database(dbn).Collection(coll).Find(ctx, bson.D{}, options.Find().SetLimit(100))
	if err != nil {
		return nil, fmt.Errorf("sample %s: %w", coll, err)
	}
	var docs []bson.D
	if err := cur.All(ctx, &docs); err != nil {
		return nil, fmt.Errorf("sample %s: %w", coll, err)
	}
	ci := &colInfo{types: map[string]string{}, empty: len(docs) == 0}
	seen := map[string]map[string]bool{}
	add := func(n string) {
		if seen[n] == nil {
			seen[n] = map[string]bool{}
			ci.names = append(ci.names, n)
		}
	}
	add("_id")
	for _, d := range docs {
		for _, e := range d {
			add(e.Key)
			seen[e.Key][typeName(e.Value)] = true
		}
	}
	if ci.empty {
		seen["_id"]["objectId"] = true
	}
	for n, ts := range seen {
		if len(ts) > 1 {
			delete(ts, "null")
		}
		ci.types[n] = "null"
		switch len(ts) {
		case 0:
		case 1:
			for t := range ts {
				ci.types[n] = t
			}
		default:
			ci.types[n] = "mixed"
		}
	}
	s.mu.Lock()
	s.cache[dbn+"."+coll] = ci
	s.mu.Unlock()
	return ci, nil
}

func (s *session) cached(coll string) *colInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cache[s.cur+"."+coll]
}

func (s *session) info4(ctx context.Context, coll string) (*colInfo, error) {
	if ci := s.cached(coll); ci != nil {
		return ci, nil
	}
	return s.sample(ctx, coll)
}

func (s *session) Columns(ctx context.Context, ref db.ObjRef) ([]db.Column, error) {
	ci, err := s.sample(ctx, ref.Name)
	if err != nil {
		return nil, err
	}
	cols := make([]db.Column, len(ci.names))
	for i, n := range ci.names {
		cols[i] = db.Column{Name: n, OrigName: n, Type: ci.types[n], Nullable: n != "_id", PK: n == "_id"}
	}
	return cols, nil
}

func (s *session) listIndexes(ctx context.Context, dbn, coll string) ([]bson.D, error) {
	cur, err := s.client.Database(dbn).Collection(coll).Indexes().List(ctx)
	if err != nil {
		return nil, err
	}
	var docs []bson.D
	return docs, cur.All(ctx, &docs)
}

func keysOf(v any) []string {
	d, _ := v.(bson.D)
	out := make([]string, len(d))
	for i, e := range d {
		out[i] = e.Key
	}
	return out
}

func (s *session) Indexes(ctx context.Context, ref db.ObjRef) ([]db.Index, error) {
	if ref.Kind == db.KindView {
		return nil, nil
	}
	docs, err := s.listIndexes(ctx, s.CurrentDatabase(), ref.Name)
	if err != nil {
		var ce mdb.CommandError
		if errors.As(err, &ce) && ce.Code == 26 { // NamespaceNotFound: empty/nonexistent collection
			return nil, nil
		}
		return nil, fmt.Errorf("list indexes: %w", err)
	}
	var out []db.Index
	for _, d := range docs {
		if ix, ok := indexOf(d); ok {
			out = append(out, ix)
		}
	}
	return out, nil
}

// indexOf converts a listIndexes spec; ok is false for a spec without a key document.
func indexOf(d bson.D) (db.Index, bool) {
	name, _ := lookup(d, "name")
	v, _ := lookup(d, "key")
	key, ok := v.(bson.D)
	if !ok {
		return db.Index{}, false
	}
	ix := db.Index{Name: fmt.Sprint(name), Columns: keysOf(key), Algorithm: "btree"}
	ix.Primary = ix.Name == "_id_"
	if u, _ := lookup(d, "unique"); u == true {
		ix.Unique = true
	}
	for _, e := range key {
		switch e.Value {
		case "text", "2dsphere", "2d", "hashed":
			ix.Algorithm = e.Value.(string)
		}
	}
	if w, ok := lookup(d, "weights"); ok && ix.Algorithm == "text" {
		ix.Columns = keysOf(w)
	}
	if p, ok := lookup(d, "partialFilterExpression"); ok {
		ix.Condition = extJSON(p)
	}
	return ix, true
}

// nameRef renders db.<coll> or db.getCollection("<coll>") when the name is not a plain identifier.
var plainName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var dbMethods = map[string]bool{"getName": true, "getCollection": true, "getSiblingDB": true, "getCollectionNames": true,
	"createCollection": true, "createView": true, "dropDatabase": true, "runCommand": true, "adminCommand": true}

func collRef(name string) string {
	if plainName.MatchString(name) && !dbMethods[name] {
		return "db." + name
	}
	return "db.getCollection(" + jsonString(name) + ")"
}

func (s *session) DDL(ctx context.Context, ref db.ObjRef) (string, error) {
	opts, view, err := s.collectionOptions(ctx, ref.Name)
	if err != nil {
		return "", err
	}
	if view {
		on, _ := lookup(opts, "viewOn")
		pipe, ok := lookup(opts, "pipeline")
		if !ok {
			pipe = bson.A{}
		}
		return fmt.Sprintf("db.createView(%s, %s, %s)", jsonString(ref.Name), jsLit(on), jsLit(pipe)), nil
	}
	lines := []string{fmt.Sprintf("// collection %s, options: %s", ref.Name, jsLit(opts))}
	if len(opts) > 0 {
		lines = append(lines, createCollection(ref.Name, opts))
	}
	indexes, err := s.createIndexes(ctx, ref.Name, ref.Name, opts)
	if err != nil {
		return "", err
	}
	return strings.Join(append(lines, indexes...), "\n"), nil
}

func (s *session) collectionOptions(ctx context.Context, name string) (opts bson.D, view bool, err error) {
	dbn := s.CurrentDatabase()
	specs, err := s.client.Database(dbn).ListCollectionSpecifications(ctx, bson.D{{Key: "name", Value: name}})
	if err != nil {
		return nil, false, fmt.Errorf("collection options: %w", err)
	}
	if len(specs) == 0 {
		return nil, false, fmt.Errorf("collection %q not found in %s", name, dbn)
	}
	if len(specs[0].Options) > 0 {
		err = bson.Unmarshal(specs[0].Options, &opts)
	}
	return opts, specs[0].Type == "view", err
}

func createCollection(name string, opts bson.D) string {
	if len(opts) == 0 {
		return "db.createCollection(" + jsonString(name) + ")"
	}
	return fmt.Sprintf("db.createCollection(%s, %s)", jsonString(name), jsLit(opts))
}

// createIndexes writes the calls that make the indexes of coll on the collection on, which has the options opts.
func (s *session) createIndexes(ctx context.Context, coll, on string, opts bson.D) ([]string, error) {
	docs, err := s.listIndexes(ctx, s.CurrentDatabase(), coll)
	if err != nil {
		return nil, fmt.Errorf("list indexes: %w", err)
	}
	_, collates := lookup(opts, "collation")
	var out []string
	for _, d := range docs {
		name, _ := lookup(d, "name")
		if clustered, _ := lookup(d, "clustered"); name == "_id_" || clustered == true { // made with the collection
			continue
		}
		key, _ := lookup(d, "key")
		o := bson.D{{Key: "name", Value: name}}
		for _, e := range d {
			if e.Key != "v" && e.Key != "key" && e.Key != "name" && e.Key != "ns" {
				o = append(o, e)
			}
		}
		if _, own := lookup(d, "collation"); collates && !own { // it compares by bytes; without this it would take the collection's
			o = append(o, bson.E{Key: "collation", Value: bson.D{{Key: "locale", Value: "simple"}}})
		}
		out = append(out, fmt.Sprintf("%s.createIndex(%s, %s)", collRef(on), jsLit(key), jsLit(o)))
	}
	return out, nil
}

// planClone makes the collection with its options, copies the documents and then makes the indexes.
func (s *session) planClone(name, newName string, withData bool) ([]string, error) {
	var opts bson.D
	var indexes []string
	if s.client != nil { // planning without a server (unit tests): nothing to read
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		var view bool
		var err error
		if opts, view, err = s.collectionOptions(ctx, name); err != nil {
			return nil, err
		}
		if view { // its documents, as an ordinary collection
			opts = nil
		} else if indexes, err = s.createIndexes(ctx, name, newName, opts); err != nil {
			return nil, err
		}
	}
	var out []string
	if len(opts) > 0 || !withData {
		out = append(out, createCollection(newName, opts))
	}
	if withData {
		into, how := `{"$out": `+jsonString(newName)+`}`, ""
		if capped, _ := lookup(opts, "capped"); capped == true { // $out refuses one
			// the default of whenMatched writes every document as a $set of its fields: sorted, and a name with a dot as a document
			into = `{"$merge": {"into": ` + jsonString(newName) + `, "whenMatched": "fail"}}`
		}
		if _, checked := lookup(opts, "validator"); checked { // documents from before the validator may break it
			how = `, {"bypassDocumentValidation": true}`
		}
		out = append(out, collRef(name)+`.aggregate([{"$match": {}}, `+into+`]`+how+`)`)
	}
	return append(out, indexes...), nil
}

func (s *session) Script(ctx context.Context, kind db.ScriptKind, ref db.ObjRef) (string, error) {
	switch kind {
	case db.ScriptCreate:
		return s.DDL(ctx, ref)
	case db.ScriptDrop:
		return collRef(ref.Name) + ".drop()", nil
	case db.ScriptTruncate:
		return collRef(ref.Name) + ".deleteMany({})", nil
	case db.ScriptSelectTop:
		return collRef(ref.Name) + ".find({}).limit(100)", nil
	}
	return "", fmt.Errorf("unknown script kind %q", kind)
}

// rawFilter parses the filter bar's raw document; operators that run JavaScript on the server are refused.
func rawFilter(text string) (bson.D, error) {
	d, err := parseDoc(text)
	if err != nil {
		return nil, err
	}
	if serverJS(d) {
		return nil, errors.New("$where, $function and $accumulator are not allowed in a filter")
	}
	return d, nil
}

func serverJS(v any) bool {
	switch x := v.(type) {
	case bson.D:
		for _, e := range x {
			if e.Key == "$where" || e.Key == "$function" || e.Key == "$accumulator" || serverJS(e.Value) {
				return true
			}
		}
	case bson.A:
		for _, e := range x {
			if serverJS(e) {
				return true
			}
		}
	}
	return false
}

// learn adds the types of the filtered fields that the sample does not know, because they first have a value in a later
// document: without its type a filter value is only a guess.
func (s *session) learn(ctx context.Context, coll string, ci *colInfo, fs db.FilterSet) (*colInfo, error) {
	for _, f := range fs.Active() {
		if t := ci.types[f.Column]; f.Column == db.AnyColumn || f.Column == db.RawColumn || t != "" && t != "null" {
			continue
		}
		set, err := condition(f.Column, db.Filter{Op: "IS NOT NULL"}, "")
		if err != nil {
			return nil, err
		}
		cur, err := s.client.Database(s.CurrentDatabase()).Collection(coll).Find(ctx, set, options.Find().SetLimit(100))
		if err != nil {
			return nil, fmt.Errorf("sample %s: %w", coll, err)
		}
		var docs []bson.D
		if err := cur.All(ctx, &docs); err != nil {
			return nil, fmt.Errorf("sample %s: %w", coll, err)
		}
		typ := ""
		for _, d := range docs {
			if v, ok := field(d, f.Column); ok {
				if t := typeName(v); typ == "" {
					typ = t
				} else if t != typ {
					typ = "mixed"
				}
			}
		}
		if typ == "" {
			continue
		}
		s.mu.Lock()
		next := &colInfo{names: ci.names, types: maps.Clone(ci.types), empty: ci.empty, indexes: ci.indexes, indexed: ci.indexed} // a copy: others read the map
		next.types[f.Column] = typ
		if key := s.cur + "." + coll; s.cache[key] == ci {
			s.cache[key] = next
		}
		s.mu.Unlock()
		ci = next
	}
	return ci, nil
}

func (s *session) Rows(ctx context.Context, q db.RowQuery) (*db.Result, error) {
	q.Key = []string{"_id"} // every document has one, and none twice; without a sort there is no order to go by
	order := q.KeyOrder(db.Dialect{Name: "mongo"}, len(q.Sort) > 0)
	cur, ci, err := s.find(ctx, q)
	if err != nil {
		return nil, err
	}
	var docs []bson.D
	if err := cur.All(ctx, &docs); err != nil {
		return nil, fmt.Errorf("find %s: %w", q.Name, err)
	}
	res := project(render(docs, ci.names, ci.types), q.Columns)
	if res.Order = order; q.At != nil {
		res.Walked = &db.Walked{}
	}
	return res, nil
}

// beside is the condition for the documents on the asked side of k. An _id can be of any type, and only an expression
// compares values of two types, in the order they are sorted in; it uses the index of _id like a plain condition.
func beside(filter bson.D, k *db.PageKey) (bson.D, error) {
	text, _ := k.Key[0].(string)
	var id bson.D
	if err := bson.UnmarshalExtJSON([]byte(`{"_id": `+text+`}`), false, &id); err != nil || len(id) != 1 {
		return nil, fmt.Errorf("this is no _id: %s", text)
	}
	op := "$gt"
	if k.Order[0].Desc != k.Back {
		op = "$lt"
	}
	cond := bson.D{{Key: "$expr", Value: bson.D{{Key: op, Value: bson.A{"$_id", bson.D{{Key: "$literal", Value: id[0].Value}}}}}}}
	if len(filter) == 0 {
		return cond, nil
	}
	return bson.D{{Key: "$and", Value: bson.A{filter, cond}}}, nil
}

// find sends the query of a table's rows.
func (s *session) find(ctx context.Context, q db.RowQuery) (*mdb.Cursor, *colInfo, error) {
	ci, err := s.info4(ctx, q.Name)
	if err != nil {
		return nil, nil, err
	}
	if ci, err = s.learn(ctx, q.Name, ci, q.Filters); err != nil {
		return nil, nil, err
	}
	filter, err := buildFilter(q.Filters, ci, rawFilter)
	if err != nil {
		return nil, nil, err
	}
	if q.At != nil {
		if filter, err = beside(filter, q.At); err != nil {
			return nil, nil, err
		}
		q.Offset, q.Sort = 0, []db.Sort{{Column: "_id", Desc: q.At.Order[0].Desc != q.At.Back}}
	}
	opts := options.Find().SetSkip(int64(q.Offset))
	if q.Limit > 0 {
		opts.SetLimit(int64(q.Limit))
	}
	if slices.ContainsFunc(q.Sort, func(so db.Sort) bool { return oddName(so.Column) }) {
		cur, err := s.sortedByOddName(ctx, q, filter)
		if err != nil {
			return nil, nil, fmt.Errorf("find %s: %w", q.Name, err)
		}
		return cur, ci, nil
	}
	if len(q.Sort) > 0 {
		sort := make(bson.D, len(q.Sort))
		for i, so := range q.Sort {
			sort[i] = bson.E{Key: so.Column, Value: int32(1)}
			if so.Desc {
				sort[i].Value = int32(-1)
			}
		}
		// Rows with equal values have no fixed order, so pages could repeat some and never show others: _id decides.
		// Not when an index can give the order: it is stable, and with _id added the server would read and sort every
		// document that matches for each page.
		if _, has := lookup(sort, "_id"); !has && !sortedByIndex(s.indexSpecs(ctx, q.Name, ci), sort) {
			sort = append(sort, bson.E{Key: "_id", Value: int32(1)})
		}
		opts.SetSort(sort)
	}
	cur, err := s.client.Database(s.CurrentDatabase()).Collection(q.Name).Find(ctx, filter, opts)
	if err != nil {
		return nil, nil, fmt.Errorf("find %s: %w", q.Name, err)
	}
	return cur, ci, nil
}

// sortedByOddName reads a page sorted by a field whose name a plain sort would read as a path (see oddName), through a
// computed copy of it.
func (s *session) sortedByOddName(ctx context.Context, q db.RowQuery, filter bson.D) (*mdb.Cursor, error) {
	keys, order := bson.D{}, bson.D{}
	for i, so := range q.Sort {
		k, dir := fmt.Sprintf("k%d", i), int32(1)
		if so.Desc {
			dir = -1
		}
		keys, order = append(keys, bson.E{Key: k, Value: fieldExpr(so.Column)}), append(order, bson.E{Key: k, Value: dir})
	}
	pipe := bson.A{bson.D{{Key: "$match", Value: filter}}, bson.D{{Key: "$replaceWith", Value: append(keys, bson.E{Key: "doc", Value: "$$ROOT"})}},
		bson.D{{Key: "$sort", Value: append(order, bson.E{Key: "doc._id", Value: int32(1)})}}, bson.D{{Key: "$skip", Value: int64(q.Offset)}}}
	if q.Limit > 0 {
		pipe = append(pipe, bson.D{{Key: "$limit", Value: int64(q.Limit)}})
	}
	pipe = append(pipe, bson.D{{Key: "$replaceWith", Value: "$doc"}})
	return s.client.Database(s.CurrentDatabase()).Collection(q.Name).Aggregate(ctx, pipe, options.Aggregate().SetAllowDiskUse(true))
}

// indexSpecs is the collection's index list, read once and kept with the sample until the next one or a write in the editor.
func (s *session) indexSpecs(ctx context.Context, coll string, ci *colInfo) []bson.D {
	s.mu.Lock()
	specs, known := ci.indexes, ci.indexed
	s.mu.Unlock()
	if known {
		return specs
	}
	specs, err := s.listIndexes(ctx, s.CurrentDatabase(), coll)
	if err != nil { // a view, or not allowed: sort by _id too
		specs = nil
	}
	s.mu.Lock()
	ci.indexes, ci.indexed = specs, err == nil || ctx.Err() == nil
	s.mu.Unlock()
	return specs
}

// forgetIndexes: a statement of the editor may have created or dropped one.
func (s *session) forgetIndexes() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ci := range s.cache {
		ci.indexes, ci.indexed = nil, false
	}
}

// sortedByIndex reports whether an index over the whole collection starts with the sort's fields, in its order or the reverse.
func sortedByIndex(specs []bson.D, sort bson.D) bool {
	for _, d := range specs {
		k, _ := lookup(d, "key")
		key, _ := k.(bson.D)
		_, partial := lookup(d, "partialFilterExpression")
		sparse, _ := lookup(d, "sparse")
		hidden, _ := lookup(d, "hidden")
		_, collation := lookup(d, "collation")
		if len(key) < len(sort) || partial || sparse == true || hidden == true || collation {
			continue
		}
		dir := int64(0)
		ok := true
		for i, e := range sort {
			dv := toInt(e.Value) * toInt(key[i].Value) // 0 for "text", "hashed", ...
			if key[i].Key != e.Key || dv == 0 || i > 0 && dv != dir {
				ok = false
				break
			}
			dir = dv
		}
		if ok {
			return true
		}
	}
	return false
}

func (s *session) Count(ctx context.Context, q db.RowQuery, estimate bool) (db.Count, error) {
	c := s.client.Database(s.CurrentDatabase()).Collection(q.Name)
	if len(q.Filters.Active()) == 0 {
		if estimate {
			if n, err := c.EstimatedDocumentCount(ctx); err == nil {
				return db.Count{N: n}, nil
			}
		}
		n, err := c.CountDocuments(ctx, bson.D{})
		return db.Count{N: n, Exact: true}, err
	}
	ci, err := s.info4(ctx, q.Name)
	if err != nil {
		return db.Count{}, err
	}
	if ci, err = s.learn(ctx, q.Name, ci, q.Filters); err != nil {
		return db.Count{}, err
	}
	filter, err := buildFilter(q.Filters, ci, rawFilter)
	if err != nil {
		return db.Count{}, err
	}
	n, err := c.CountDocuments(ctx, filter)
	if err != nil {
		return db.Count{}, fmt.Errorf("count %s: %w", q.Name, err)
	}
	return db.Count{N: n, Exact: true}, nil
}

// Exec runs a raw `{...}` command or Mongo-shell JavaScript.
func (s *session) Exec(ctx context.Context, stmt string, limit int) (*db.Result, error) {
	if res := db.NothingToRun("mongo", stmt); res != nil {
		return res, nil
	}
	start := time.Now()
	t := strings.TrimSpace(stmt)
	if !db.IsReadOnly("mongo", stmt) {
		defer s.forgetIndexes()
	}
	var res *db.Result
	var err error
	err = s.killable(ctx, t, func(ctx context.Context) (err error) {
		if strings.HasPrefix(t, "{") {
			res, err = s.execCommand(ctx, t, limit)
		} else {
			res, err = s.execShell(ctx, t, limit)
		}
		return err
	})
	if res != nil {
		res.Duration = time.Since(start)
	}
	return res, err
}

func (s *session) execCommand(ctx context.Context, text string, limit int) (*db.Result, error) {
	cmd, err := parseDoc(strings.TrimSuffix(text, ";"))
	if err != nil {
		return nil, fmt.Errorf("command: %w", err)
	}
	var out bson.D
	if err := s.client.Database(s.CurrentDatabase()).RunCommand(ctx, cmd).Decode(&out); err != nil {
		return nil, err
	}
	docs := []bson.D{out}
	if fb, ok := lookup(out, "cursor.firstBatch"); ok {
		docs = batch(nil, fb)
		// a non-zero cursor id means the server has more batches: read them up to one past the limit,
		// then kill the cursor so it does not stay open on the server
		id, _ := lookup(out, "cursor.id")
		ns, _ := lookup(out, "cursor.ns")
		dbn, coll, _ := strings.Cut(fmt.Sprint(ns), ".")
		d := s.client.Database(dbn)
		cid := toInt(id)
		for cid != 0 && (limit <= 0 || len(docs) <= limit) {
			var more bson.D
			if err := d.RunCommand(ctx, bson.D{{Key: "getMore", Value: cid}, {Key: "collection", Value: coll}}).Decode(&more); err != nil {
				_ = d.RunCommand(context.WithoutCancel(ctx), bson.D{{Key: "killCursors", Value: coll}, {Key: "cursors", Value: bson.A{cid}}}).Err()
				return nil, err
			}
			nb, _ := lookup(more, "cursor.nextBatch")
			docs = batch(docs, nb)
			id, _ = lookup(more, "cursor.id")
			cid = toInt(id)
		}
		if cid != 0 {
			_ = d.RunCommand(context.WithoutCancel(ctx), bson.D{{Key: "killCursors", Value: coll}, {Key: "cursors", Value: bson.A{cid}}}).Err()
		}
	}
	trunc := limit > 0 && len(docs) > limit
	if trunc {
		docs = docs[:limit]
	}
	r := render(docs, nil, nil)
	r.Truncated = trunc
	return r, nil
}

func batch(docs []bson.D, v any) []bson.D {
	arr, _ := v.(bson.A)
	for _, e := range arr {
		if d, ok := e.(bson.D); ok {
			docs = append(docs, d)
		}
	}
	return docs
}

func (s *session) collectionExists(name string) (bool, error) {
	if s.client == nil { // planning without a server (unit tests): nothing to check
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	names, err := s.client.Database(s.CurrentDatabase()).ListCollectionNames(ctx, bson.D{{Key: "name", Value: name}})
	return len(names) > 0, err
}

// Plan writes shell statements; Apply runs them through the same evaluator.
func (s *session) Plan(changes []db.Change) ([]db.Statement, error) {
	origs, err := s.originals(changes)
	if err != nil {
		return nil, err
	}
	var out []db.Statement
	for i, c := range changes {
		var types map[string]string
		noDocs := true
		if ci := s.cached(c.Name); ci != nil {
			types, noDocs = ci.types, ci.empty
		}
		orig := origs[i]
		key := bson.D{}
		for _, kv := range c.Key {
			if v, ok := field(orig, kv.Col); ok && kv.Col == "_id" { // the stored _id, not a guess from its text
				key = append(key, bson.E{Key: kv.Col, Value: v})
				continue
			}
			v, err := coerceSet(kv.Val, types[kv.Col], kv.Col)
			if err != nil {
				return nil, err
			}
			key = append(key, bson.E{Key: kv.Col, Value: v})
		}
		seen, unseen, err := loadedValues(c, orig)
		if err != nil {
			err.Change = i + 1
			return nil, db.NothingSaved(err)
		}
		set, unset := bson.D{}, bson.D{}
		for _, kv := range c.Set {
			if kv.Col == "_id" && c.Kind == db.Update { // the server refuses it, but only when what stands before it is done
				return nil, errors.New("the _id of a document cannot change: add a new document and delete this one")
			}
			if kv.Val == db.Default {
				unset = append(unset, bson.E{Key: kv.Col, Value: ""})
				continue
			}
			if d, ok := kv.Val.(db.DocValue); ok { // the types of the old value do not matter
				v, err := coerceSet(d, "", kv.Col)
				if err != nil {
					return nil, err
				}
				set = append(set, bson.E{Key: kv.Col, Value: v})
				continue
			}
			typ, old := types[kv.Col], any(nil)
			if v, ok := field(orig, kv.Col); ok && sameText(v, kv.Val) {
				set = append(set, bson.E{Key: kv.Col, Value: v})
				continue
			} else if ok && v != nil { // the type this document has, which may differ from the sample's
				typ, old = typeName(v), v
				if err := checkDocText(v, kv.Val, kv.Col); err != nil {
					return nil, err
				}
			}
			if kv.Col == "_id" && noDocs { // nothing says what type this collection's have
				typ = firstID(kv.Val)
			}
			v, err := coerceSet(kv.Val, typ, kv.Col)
			if err != nil && types[kv.Col] == "mixed" { // such a field may change its type
				v, err = coerceSet(kv.Val, "mixed", kv.Col)
			}
			if err != nil {
				return nil, err
			}
			v = keepTypes(v, old)
			set = append(set, bson.E{Key: kv.Col, Value: v})
		}
		for _, e := range set {
			if s, bad := notText(bson.D{e}); bad {
				return nil, fmt.Errorf("field %s: %q is not valid UTF-8 text: pick the encoding of the file, or send it as binary data", strings.ToValidUTF8(e.Key, "\uFFFD"), s[:min(len(s), 40)])
			}
		}
		var call planned
		switch c.Kind {
		case db.Insert:
			if _, has := lookup(set, "_id"); !has {
				set = append(bson.D{{Key: "_id", Value: bson.NewObjectID()}}, set...)
			}
			call = planned{op: "insertOne", args: bson.A{set}}
		case db.Update:
			if len(key) == 0 {
				return nil, fmt.Errorf("cannot update %s: no key to identify the document", c.Name)
			}
			if len(set) == 0 && len(unset) == 0 {
				return nil, errors.New("update without changed fields")
			}
			if literalNames(set, unset) {
				call = planned{op: "updateOne", args: bson.A{append(key, seen...), setFields(set, unset)}}
				break
			}
			upd := bson.D{}
			if len(set) > 0 {
				upd = append(upd, bson.E{Key: "$set", Value: set})
			}
			if len(unset) > 0 {
				upd = append(upd, bson.E{Key: "$unset", Value: unset})
			}
			call = planned{op: "updateOne", args: bson.A{append(key, seen...), upd}}
		case db.Delete:
			if len(key) == 0 {
				return nil, fmt.Errorf("cannot delete from %s: no key to identify the document", c.Name)
			}
			call = planned{op: "deleteOne", args: bson.A{append(key, seen...)}}
		default:
			return nil, fmt.Errorf("unknown change kind %d", c.Kind)
		}
		args := jsLit(call.args)
		text := collRef(c.Name) + "." + call.op + "(" + args[1:len(args)-1] + ")"
		call.seen, call.stale = seen, db.StaleError{Ref: c.ObjRef, Key: c.Key, Change: i + 1}
		out = append(out, db.Statement{Text: text, Display: text + db.UnseenNote(unseen, "//"), Args: []any{c.Name, call}, Change: i + 1})
	}
	return out, nil
}

// firstID is the type to read the _id of a first document with: 24 hexadecimal digits are an ObjectId, which is how the
// grid and the CSV export show one, and anything else is what it looks like.
func firstID(v any) string {
	if s, ok := v.(string); ok && db.IsObjectID(strings.TrimSpace(s)) {
		return "objectId"
	}
	return ""
}

// sameText reports that a cell still reads as the stored value v does, so v is what it stands for.
func sameText(v, val any) bool {
	old := cell(v)
	return old != nil && !db.IsNull(val) && val != db.Default && db.FormatValue(old) == db.FormatValue(val)
}

// planned is a change as the values to send. Its text is for the preview: evaluated as JavaScript it would lose a field
// named __proto__ and move fields whose names are numbers to the front of their document, which also makes it another _id.
type planned struct {
	op    string
	args  bson.A
	seen  bson.D        // the part of the filter that compares what the edit was made on
	stale db.StaleError // what to answer when it does not match any more
}

// hasScript: an expression typed into a cell is evaluated, so its statement has to be.
func hasScript(v any) bool {
	switch x := v.(type) {
	case rawJS:
		return true
	case bson.D:
		return slices.ContainsFunc(x, func(e bson.E) bool { return hasScript(e.Value) })
	case bson.A:
		return slices.ContainsFunc(x, hasScript)
	}
	return false
}

// run sends one statement of a commit.
func (s *session) run(ctx context.Context, st db.Statement) error {
	var call planned
	if len(st.Args) == 2 {
		call, _ = st.Args[1].(planned)
	}
	var msg string
	if call.op != "" && !hasScript(call.args) {
		var err error
		sh := &shell{s: s, ctx: ctx}
		if _, msg, err = sh.dispatch(s.CurrentDatabase(), st.Args[0].(string), call.op, argv(call.args)); err != nil {
			return fmt.Errorf("%s: %w", call.op, err)
		}
	} else {
		res, err := s.Exec(ctx, st.Text, 0)
		if err != nil {
			return err
		}
		msg = res.Message
	}
	if call.op != "" && !s.noAck && (strings.HasPrefix(msg, "matched 0,") || msg == "deleted 0") {
		return s.missed(ctx, st.Args[0].(string), call)
	}
	return nil
}

// originals reads the documents that updates and deletes name, so a change is planned against the stored _id and the
// types the document really has. The grid only knows the text of a value: 1 and "1", or an ObjectId and its hex string,
// look the same there. A copy brings its document along. The result has one entry per change: nil for any other insert and
// when planning without a server.
func (s *session) originals(changes []db.Change) ([]bson.D, error) {
	out := make([]bson.D, len(changes))
	for i, c := range changes {
		if c.Kind == db.Insert && c.Like != "" {
			if err := bson.UnmarshalExtJSON([]byte(c.Like), false, &out[i]); err != nil {
				return nil, fmt.Errorf("the copied document cannot be read: %w", err)
			}
		}
	}
	if s.client == nil { // unit tests
		return out, nil
	}
	byColl := map[string][]int{}
	for i, c := range changes {
		if c.Kind != db.Insert && len(c.Key) == 1 && c.Key[0].Col == "_id" {
			byColl[c.Name] = append(byColl[c.Name], i)
		}
	}
	for coll, idx := range byColl {
		for ; len(idx) > 0; idx = idx[min(100, len(idx)):] {
			part := idx[:min(100, len(idx))]
			var ids bson.A
			proj, whole := bson.D{{Key: "_id", Value: 1}}, false
			seen := map[string]bool{"_id": true}
			for _, i := range part {
				ids = append(ids, idCandidates(changes[i].Key[0].Val)...)
				fields := slices.Clone(changes[i].Set)
				for _, s := range changes[i].Seen {
					fields = append(fields, s.KeyVal)
				}
				for _, kv := range fields {
					whole = whole || literalName(kv.Col)
					if !seen[kv.Col] {
						seen[kv.Col] = true
						proj = append(proj, bson.E{Key: kv.Col, Value: 1})
					}
				}
			}
			opts := options.Find()
			if !whole { // a projection reads "a.b" as a path
				opts.SetProjection(proj)
			}
			docs, err := s.readByID(coll, ids, opts)
			if err != nil {
				return nil, fmt.Errorf("read the documents to change in %s: %w", coll, err)
			}
			for _, i := range part {
				want := changes[i].Key[0].Val
				var same []bson.D
				for _, d := range docs {
					if id, _ := field(d, "_id"); sameCell(cell(id), want) {
						same = append(same, d)
					}
				}
				switch len(same) {
				case 0:
					return nil, fmt.Errorf("%s has no document with _id %s any more: reload the table", coll, db.FormatValue(want))
				case 1:
					out[i] = same[0]
				default:
					return nil, fmt.Errorf("%s has several documents whose _id reads %s (of different types): change them in the query editor", coll, db.FormatValue(want))
				}
			}
		}
	}
	return out, nil
}

// readByID has its own short limit per query: the terminal UI plans on its event loop, so it stands still meanwhile, and a
// find by _id that takes seconds means the server does not answer.
func (s *session) readByID(coll string, ids bson.A, opts *options.FindOptionsBuilder) (docs []bson.D, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), planTimeout)
	defer cancel()
	cur, err := s.client.Database(s.CurrentDatabase()).Collection(coll).Find(ctx, bson.D{{Key: "_id", Value: bson.D{{Key: "$in", Value: ids}}}}, opts)
	if err == nil {
		err = cur.All(ctx, &docs)
	}
	return docs, err
}

const planTimeout = 5 * time.Second

func (s *session) PlanAdmin(op db.AdminOp, ref db.ObjRef, opts map[string]string) ([]db.Statement, error) {
	var t string
	newName := opts["new_name"]
	switch op {
	case db.OpDropObject:
		t = collRef(ref.Name) + ".drop()"
	case db.OpTruncate:
		t = collRef(ref.Name) + ".deleteMany({})"
	case db.OpClone, db.OpRenameObject:
		if newName == "" {
			return nil, errors.New("new_name is required")
		}
		// $out would silently replace an existing collection: refuse instead of losing its data
		if exists, err := s.collectionExists(newName); err != nil {
			return nil, err
		} else if exists {
			return nil, fmt.Errorf("collection %q already exists", newName)
		}
		switch {
		case op == db.OpRenameObject:
			t = collRef(ref.Name) + ".renameCollection(" + jsonString(newName) + ")"
		default:
			calls, err := s.planClone(ref.Name, newName, opts["with_data"] == "true")
			if err != nil {
				return nil, err
			}
			out := make([]db.Statement, len(calls))
			for i, c := range calls {
				out[i] = db.Statement{Text: c, Display: c}
			}
			out[0].Check = &db.RowCheck{Ref: db.ObjRef{Name: newName}} // asked again by Apply
			return out, nil
		}
	case db.OpCreateDatabase:
		if opts["collection"] == "" {
			return nil, errors.New("MongoDB makes a database with its first collection: name one (opts collection)")
		}
		t = "db.getSiblingDB(" + jsonString(ref.Name) + ").createCollection(" + jsonString(opts["collection"]) + ")"
	case db.OpDropDatabase:
		t = "db.getSiblingDB(" + jsonString(ref.Name) + ").dropDatabase()"
	default:
		return nil, fmt.Errorf("%s is not supported by MongoDB", op)
	}
	return []db.Statement{{Text: t, Display: t}}, nil
}

// rowsPerInsert and bytesPerInsert (of shell text) bound an insertMany far below the 48 MB a message may have: the driver
// would send more in several commands, and the index of a refused document counts from the start of its command.
const (
	rowsPerInsert  = 1000
	bytesPerInsert = 8 << 20
)

// sameInsert is the documents of the planned inserts into one collection that stmts begins with, to go together.
func sameInsert(stmts []db.Statement) (coll string, docs bson.A) {
	size := 0
	for _, st := range stmts {
		if len(st.Args) != 2 || len(docs) == rowsPerInsert {
			break
		}
		call, _ := st.Args[1].(planned)
		name, _ := st.Args[0].(string)
		if size += len(st.Text); call.op != "insertOne" || len(docs) > 0 && (name != coll || size > bytesPerInsert) || hasScript(call.args) {
			break
		}
		coll, docs = name, append(docs, call.args[0])
	}
	return coll, docs
}

// insertDocs sends the documents of planned inserts, stmts[from:from+len(docs)], as one insertMany. It stops at the first one
// that the server refuses and keeps those before it, like one insertOne after the other.
func (s *session) insertDocs(ctx context.Context, stmts []db.Statement, from int, coll string, docs bson.A) error {
	sh := &shell{s: s, ctx: ctx}
	_, _, err := sh.dispatch(s.CurrentDatabase(), coll, "insertMany", argv{docs})
	if err == nil {
		return nil
	}
	var bulk mdb.BulkWriteException
	if errors.As(err, &bulk) && len(bulk.WriteErrors) > 0 {
		if we := bulk.WriteErrors[0].WriteError; we.Index >= 0 && we.Index < len(docs) {
			at := we.Index
			we.Index = 0 // of a statement of its own
			return stoppedAt(ctx, stmts, from+at, fmt.Errorf("insertOne: %w", mdb.WriteException{WriteErrors: mdb.WriteErrors{we}}))
		}
	}
	refused, _ := answer(ctx, err)
	return db.FailedAt(from, fmt.Errorf("statements %d-%d of %d, sent as one insertMany into %s: %w (%d applied before them and stay applied)", from+1, from+len(docs), len(stmts), coll, err, from), refused)
}

// answer says what err leaves of a command that changes one document or one collection. refused: the server did nothing of it.
// unknown: it may have done it, after a cancel, a lost connection or a write concern that was not met. Neither: err is not the server's.
func answer(ctx context.Context, err error) (refused, unknown bool) {
	if errors.Is(err, db.ErrRowGone) {
		return true, false
	}
	if ctx.Err() != nil || mdb.IsNetworkError(err) || mdb.IsTimeout(err) {
		return false, true
	}
	var write mdb.WriteException
	if errors.As(err, &write) {
		return len(write.WriteErrors) > 0, len(write.WriteErrors) == 0
	}
	var command mdb.CommandError
	if errors.As(err, &command) {
		unknown = slices.Contains([]int32{91, 189, 11600, 11601, 11602}, command.Code) // killed, or the server stopped or stepped down in the middle of it
		return !unknown, unknown
	}
	return false, false
}

// oneStep finds the planned statements that are done whole or not at all.
var oneStep = regexp.MustCompile(`^db\.(?:getCollection\("(?:[^"\\]|\\.)*"\)\.|[\w$]+\.)?(?:insertOne|updateOne|deleteOne|createIndex|dropIndex|drop|renameCollection|createCollection)\(`)

func (s *session) Apply(ctx context.Context, stmts []db.Statement) error {
	for _, st := range stmts {
		if st.Check == nil { // only a clone has one: $out would replace a collection of the new name that was made since the preview
			continue
		}
		if exists, err := s.collectionExists(st.Check.Ref.Name); err != nil {
			return db.NothingSaved(err)
		} else if exists {
			return db.NothingSaved(fmt.Errorf("collection %q already exists (nothing was changed)", st.Check.Ref.Name))
		}
	}
	for i := 0; i < len(stmts); i++ {
		if err := ctx.Err(); err != nil { // cancelled before this one was sent
			return db.FailedAt(i, appliedBefore(stmts, i, err), true)
		}
		if coll, docs := sameInsert(stmts[i:]); len(docs) > 1 {
			if err := s.insertDocs(ctx, stmts, i, coll, docs); err != nil {
				return err
			}
			i += len(docs) - 1
			continue
		}
		st := stmts[i]
		if err := s.run(ctx, st); err != nil {
			return stoppedAt(ctx, stmts, i, err)
		}
	}
	return nil
}

func stoppedAt(ctx context.Context, stmts []db.Statement, i int, err error) error {
	refused, unknown := answer(ctx, err)
	refused = refused && oneStep.MatchString(stmts[i].Text) // a refused updateMany may have changed some of its documents
	switch {
	case len(stmts) == 1:
		err = fmt.Errorf("%s: %w", stmts[i].Shown(), err)
	case i == 0 && refused:
		err = fmt.Errorf("statement 1 of %d (%s): %w (nothing was saved)", len(stmts), stmts[0].Shown(), err)
	default:
		err = appliedBefore(stmts, i, err)
	}
	if refused || unknown {
		return db.FailedAt(i, err, refused)
	}
	return db.StoppedAt(i, err)
}

func appliedBefore(stmts []db.Statement, i int, err error) error {
	return fmt.Errorf("statement %d of %d (%s): %w (%d applied before it and stay applied, the ones after it were not saved: MongoDB commits are not atomic)", i+1, len(stmts), stmts[i].Shown(), err, i)
}

// Processes implements db.ProcessLister via currentOp.
func (s *session) Processes(ctx context.Context) ([]db.ProcessInfo, error) {
	var out struct {
		Inprog []bson.M `bson:"inprog"`
	}
	if err := s.client.Database("admin").RunCommand(ctx, bson.D{{Key: "currentOp", Value: 1}}).Decode(&out); err != nil {
		return nil, fmt.Errorf("currentOp: %w", err)
	}
	ps := make([]db.ProcessInfo, 0, len(out.Inprog))
	for _, op := range out.Inprog {
		ps = append(ps, processFromOp(op))
	}
	return ps, nil
}

func processFromOp(op bson.M) db.ProcessInfo {
	p := db.ProcessInfo{ID: fmt.Sprint(op["opid"]), Elapsed: time.Duration(toInt(op["secs_running"])) * time.Second}
	if a, _ := op["effectiveUsers"].(bson.A); len(a) > 0 {
		switch u := a[0].(type) {
		case bson.M:
			p.User, _ = u["user"].(string)
		case bson.D:
			v, _ := lookup(u, "user")
			p.User, _ = v.(string)
		}
	}
	p.DB, _ = op["ns"].(string)
	p.DB, _, _ = strings.Cut(p.DB, ".")
	if p.State, _ = op["op"].(string); p.State == "" {
		p.State, _ = op["desc"].(string)
	}
	if c, ok := op["command"]; ok {
		if b, err := bson.MarshalExtJSON(bson.M{"v": c}, false, false); err == nil {
			p.Query = strings.TrimSuffix(strings.TrimPrefix(string(b), `{"v":`), "}")
		}
	}
	return p
}

func (s *session) Kill(ctx context.Context, id string) error {
	var n any = id // mongos ids are strings like "shard:123"
	if i, err := strconv.ParseInt(id, 10, 64); err == nil {
		n = i
	}
	if _, err := s.runCmd(ctx, "admin", bson.D{{Key: "killOp", Value: 1}, {Key: "op", Value: n}}); err != nil {
		return fmt.Errorf("killOp: %w", err)
	}
	return nil
}

var _ db.ProcessLister = (*session)(nil)
