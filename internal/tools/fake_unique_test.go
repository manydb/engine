package tools

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"manydb/internal/config"
	"manydb/internal/db"
)

func fakeRows(dialect string, cols []db.Column, n int, seed int64) []db.Change {
	out, err := newFaker(dialect, cols, nil, n, seed).rows("t", n)
	if err != nil {
		panic(err)
	}
	return out
}

// Every type that fits 5,000 different values gets them in a unique column; one that does not is refused (#905).
func TestFakeUniqueValuesDiffer(t *testing.T) {
	for dialect, types := range map[string]string{
		"postgres": "integer|bigint|smallint|text|character varying(4)|character varying(20)|numeric(8,2)|numeric|real|double precision|date|timestamp with time zone|time without time zone|uuid|bytea|inet|jsonb|interval",
		"mysql":    "int|mediumint|smallint|varchar(5)|varchar(64)|decimal(10,2)|float|date|datetime|time|binary(4)|bit(16)",
		"sqlite":   "INTEGER|TEXT|DATE|REAL|VARCHAR(12)|",
		"mssql":    "int|nvarchar(20)|date|smalldatetime|datetime2(7)|uniqueidentifier|money",
		"oracle":   "NUMBER|VARCHAR2(20)|DATE",
		"mongo":    "string|int32|int64|double|decimal|date|uuid|objectId",
	} {
		for _, typ := range strings.Split(types, "|") {
			cols := []db.Column{{Name: "id", Type: typ, PK: true, HasDef: true}, {Name: "u", Type: typ}}
			rows, err := newFaker(dialect, cols, []db.Index{{Name: "u", Columns: []string{"u"}, Unique: true}}, 5000, 3).rows("t", 5000)
			if err != nil {
				t.Errorf("%s %s: %v", dialect, typ, err)
				continue
			}
			seen := map[string]bool{}
			for _, c := range rows {
				v, _ := find(c, "u")
				seen[sameKey(v)] = true
			}
			if len(seen) != 5000 {
				t.Errorf("%s %s: %d different values", dialect, typ, len(seen))
			}
		}
	}
}

func TestFakeUniqueKeys(t *testing.T) {
	cols := []db.Column{{Name: "id", Type: "bigint", PK: true, Extra: "identity"}, {Name: "email", Type: "text"}, {Name: "ok", Type: "boolean"},
		{Name: "kind", Type: "enum('a','b','c')"}, {Name: "tiny", Type: "tinyint"}, {Name: "n", Type: "int"}}
	uniq := func(cols ...string) db.Index { return db.Index{Name: "u", Unique: true, Columns: cols} }
	for _, c := range []struct {
		n    int
		ixs  []db.Index
		want string // of the error
	}{
		{300, []db.Index{uniq("ok")}, "300 rows do not fit into t: column ok has to be unique, and there are values for only 2 more"},
		{6, []db.Index{uniq("ok", "kind")}, ""},
		{7, []db.Index{uniq("ok", "kind")}, "columns ok, kind have to be unique, and there are values for only 6 more"},
		{300, []db.Index{uniq("ok", "kind", "tiny")}, ""},
		{5000, []db.Index{uniq("ok", "email"), uniq("kind", "email")}, ""},
		{6, []db.Index{uniq("ok", "kind"), uniq("kind", "tiny")}, ""},
		{5000, []db.Index{uniq("lower(email)")}, ""},
		{5000, []db.Index{uniq("email(6)")}, ""},
		{300, []db.Index{uniq("id", "ok")}, ""}, // the server numbers id
		{300, []db.Index{{Name: "plain", Columns: []string{"ok"}}}, ""},
	} {
		rows, err := newFaker("mysql", cols, c.ixs, c.n, 1).rows("t", c.n)
		if c.want != "" {
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("%v: %v", c.ixs, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%v: %v", c.ixs, err)
			continue
		}
		for _, ix := range c.ixs {
			seen := map[string]bool{}
			for _, r := range rows {
				var key []string
				for _, name := range ix.Columns {
					base, _, cut := strings.Cut(strings.TrimSuffix(strings.TrimPrefix(name, "lower("), ")"), "(")
					v, ok := find(r, base)
					if !ok {
						v = fmt.Sprint(len(seen)) // filled by the server
					}
					s := sameKey(v)
					if cut {
						s = s[:min(6, len(s))]
					}
					key = append(key, s)
				}
				seen[strings.Join(key, "|")] = true
			}
			if ix.Unique && len(seen) != c.n {
				t.Errorf("%v: %d different of %d", ix.Columns, len(seen), c.n)
			}
		}
	}
}

// Ten runs into one table, the default seed among them more than once: nothing repeats what is there.
func TestFakeRowsAgainOnServers(t *testing.T) {
	onEngines(t, func(t *testing.T, s db.Session, table, _ string) {
		if s.Caps().Dialect == "clickhouse" {
			t.Skip("no unique keys")
		}
		exec(t, s, "CREATE TABLE "+table+" (id INTEGER NOT NULL, part INTEGER NOT NULL, email VARCHAR(40) NOT NULL UNIQUE, n INTEGER UNIQUE, d DATE UNIQUE, a INTEGER, b VARCHAR(20), PRIMARY KEY (id, part), UNIQUE (a, b))")
		ctx := context.Background()
		ref := db.ObjRef{Schema: s.CurrentSchema(), Name: table, Kind: db.KindTable}
		cols, err := s.Columns(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		for i, seed := range []int64{1, 1, 2, 3, 4, 5, 6, 7, 8, 1} {
			changes, err := FakeFor(ctx, s, ref, cols, 300, seed)
			if err != nil {
				t.Fatal(err)
			}
			apply(t, s, changes, ref)
			if n := db.FormatValue(exec(t, s, "SELECT COUNT(*) FROM "+table).Rows[0][0]); n != fmt.Sprint(300*(i+1)) {
				t.Fatalf("run %d: %s rows", i, n)
			}
		}
	})
}

// MongoDB keeps what came before a refused document, so a unique index has to be met there above all.
func TestFakeDocumentsWithUniqueIndexes(t *testing.T) {
	s := mongoServer(t)
	ctx := context.Background()
	ref := db.ObjRef{Name: fmt.Sprintf("qa_fix_ddiff_%d", time.Now().UnixNano()%1e9), Kind: db.KindTable}
	run := func(cmd string) {
		t.Helper()
		if _, err := s.Exec(ctx, strings.ReplaceAll(cmd, "X", ref.Name), 0); err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
	}
	defer s.Exec(ctx, "db."+ref.Name+".drop()", 0)
	run(`db.X.insertOne({k: "a", u: 1, mail: "a@x", at: new Date(), a: 1, b: "x", ok: true, addr: {city: "x"}})`)
	run(`db.X.createIndex({u: 1}, {unique: true})`)
	run(`db.X.createIndex({mail: 1}, {unique: true})`)
	run(`db.X.createIndex({at: 1}, {unique: true})`)
	run(`db.X.createIndex({a: 1, b: -1}, {unique: true})`)
	cols, err := s.Columns(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	for i, seed := range []int64{1, 1, 2, 3} {
		changes, err := FakeFor(ctx, s, ref, cols, 300, seed)
		if err != nil {
			t.Fatal(err)
		}
		apply(t, s, changes, ref)
		if n, err := s.Count(ctx, db.RowQuery{ObjRef: ref}, false); err != nil || n.N != int64(300*(i+1)+1) {
			t.Fatalf("run %d: %d documents, %v", i, n.N, err)
		}
	}
	run(`db.X.createIndex({"addr.city": 1}, {unique: true, sparse: true})`)
	if _, err := FakeFor(ctx, s, ref, cols, 3, 1); err != nil {
		t.Errorf("a sparse index takes documents without the field: %v", err)
	}
	run(`db.X.dropIndex("addr.city_1")`)
	run(`db.X.deleteMany({addr: {$exists: false}})`)
	run(`db.X.createIndex({"addr.city": 1}, {unique: true})`)
	if _, err := FakeFor(ctx, s, ref, cols, 3, 1); err == nil || !strings.Contains(err.Error(), "addr.city") {
		t.Errorf("only one document can be without addr.city: %v", err)
	}
}

func mongoServer(t *testing.T) db.Session {
	t.Helper()
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
	}
	conn, err := config.ParseURL("mongodb://manydb:manydb@127.0.0.1:57017/manydb_it_fake?authSource=admin")
	if err != nil {
		t.Fatal(err)
	}
	d, err := db.Lookup(conn.Driver)
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Open(context.Background(), conn, nil)
	if err != nil {
		t.Skip(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}
