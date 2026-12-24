package tools

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
	_ "manydb/internal/db/clickhouse"
)

// chPair opens two databases of its own, a session on each.
func chPair(t *testing.T) (a, b db.Session) {
	t.Helper()
	const url = "clickhouse://manydb:manydb@127.0.0.1:59000/"
	admin := openURL(t, "MANYDB_TEST_URL_CLICKHOUSE", url+"manydb")
	name := fmt.Sprintf("qa_differ_%d", rand.IntN(1e9))
	var out [2]db.Session
	for i, n := range []string{name + "_a", name + "_b"} {
		exec(t, admin, "CREATE DATABASE "+n)
		t.Cleanup(func() { admin.Exec(context.Background(), "DROP DATABASE "+n+" SYNC", 0) })
		out[i] = openURL(t, "MANYDB_TEST_URL_CLICKHOUSE", url+"manydb")
		exec(t, out[i], "USE "+n)
	}
	return out[0], out[1]
}

// diffLeft is the diff and what it leaves out.
func diffLeft(t *testing.T, s db.Session, from, to []db.TableDef) ([]db.Statement, NotPlanned) {
	t.Helper()
	got, err := SchemaDiff(from, to, s.PlanTable, s.Caps().Dialect)
	var left NotPlanned
	if err != nil && !errors.As(err, &left) {
		t.Fatal(err)
	}
	return got, left
}

// TestClickHouseDiff: every pair is planned, sent, compared by the server's own text, diffed again, and taken back (#922).
func TestClickHouseDiff(t *testing.T) {
	const col = "(id UInt32, k String, ts DateTime, z UInt8) "
	cases := []struct {
		name, from, to string
		rows           string // what goes into the old table first
		left           string // what is named instead, "" for nothing
	}{
		{"new tables", "", `CREATE TABLE prices (sku String, price Decimal(10,2) CODEC(ZSTD(5)) TTL day + INTERVAL 1 MONTH, ver UInt32 COMMENT 'it''s', day Date, up String MATERIALIZED upper(sku), a UInt64 ALIAS ver*2 COMMENT 'x', e String EPHEMERAL,
			e2 UInt8 EPHEMERAL 3, n Nested(x UInt8, y String), lc LowCardinality(String) DEFAULT 'a,b)', INDEX ix sku TYPE bloom_filter GRANULARITY 1, CONSTRAINT c CHECK ver > 0, PROJECTION p (SELECT sku, sum(ver) GROUP BY sku))
			ENGINE = ReplacingMergeTree(ver) PARTITION BY toYYYYMM(day) PRIMARY KEY sku ORDER BY (sku, day) TTL day + INTERVAL 1 YEAR SETTINGS deduplicate_merge_projection_mode = 'drop', index_granularity = 4096 COMMENT 'tab''le';
			CREATE TABLE l (a Int8) ENGINE = Log; CREATE TABLE m (a Int8) ENGINE = Memory; CREATE TABLE nt AS numbers(10); CREATE TABLE sm (id UInt32, v UInt8, w UInt32) ENGINE = SummingMergeTree((v, w)) ORDER BY id;
			CREATE TABLE ag (id UInt32, s AggregateFunction(sum, UInt64)) ENGINE = AggregatingMergeTree ORDER BY id; CREATE TABLE vc (id UInt32, s Int8, v UInt8) ENGINE = VersionedCollapsingMergeTree(s, v) ORDER BY id;
			CREATE TABLE buf (sku String) ENGINE = Buffer(currentDatabase(), prices, 1, 1, 1, 1, 1, 1, 1); CREATE TABLE dist (sku String) ENGINE = Distributed(default, currentDatabase(), prices);
			CREATE TABLE zsrc (id UInt64, v String) ENGINE = MergeTree ORDER BY id SAMPLE BY id;
			CREATE DICTIONARY ydict (id UInt64, v String DEFAULT '') PRIMARY KEY id SOURCE(CLICKHOUSE(USER 'default' TABLE 'zsrc' DB 'DBNAME')) LAYOUT(FLAT()) LIFETIME(0);
			CREATE TABLE auses (id UInt64, v String DEFAULT dictGet('DBNAME.ydict', 'v', id)) ENGINE = MergeTree ORDER BY tuple()`, "", ""},
		{"columns", "CREATE TABLE t (id UInt32, k String, m UInt32, al UInt32 ALIAS id * 3, d UInt32 DEFAULT id, s String COMMENT 'old' CODEC(ZSTD(3)), x String, y String MATERIALIZED upper(x), e String EPHEMERAL, w UInt8 TTL ts + INTERVAL 40 YEAR, ts DateTime) ENGINE = MergeTree ORDER BY id",
			"CREATE TABLE t (id UInt32 COMMENT 'the key', k LowCardinality(String), m UInt32 MATERIALIZED id + 1, al UInt32 DEFAULT id * 3, d UInt64, s String CODEC(LZ4HC(3)), n2 String ALIAS n1, n1 String DEFAULT upper(k), e String EPHEMERAL 'q', w UInt8, ts DateTime CODEC(Delta, LZ4)) ENGINE = MergeTree ORDER BY id",
			"INSERT INTO t (id, k, m, s, x, ts) VALUES (1, 'v', 5, 's', 'x', '2020-01-01 00:00:00')", ""},
		{"stored to ALIAS and back", "CREATE TABLE t (id UInt32, a UInt32, b UInt32 ALIAS id + 1) ENGINE = MergeTree ORDER BY id", "CREATE TABLE t (id UInt32, a UInt32 ALIAS id + 1, b UInt32) ENGINE = MergeTree ORDER BY id", "INSERT INTO t VALUES (1, 2)", ""},
		{"to EPHEMERAL", "CREATE TABLE t (id UInt32, a String, b UInt32) ENGINE = MergeTree ORDER BY id", "CREATE TABLE t (id UInt32, a String EPHEMERAL, b UInt32) ENGINE = MergeTree ORDER BY id", "INSERT INTO t VALUES (1, 'x', 2)", ""},
		{"EPHEMERAL in use", "CREATE TABLE t (id UInt32, a String EPHEMERAL, b String DEFAULT upper(a)) ENGINE = MergeTree ORDER BY id", "CREATE TABLE t (id UInt64 DEFAULT 1, a String, b String DEFAULT upper(a), c UInt8) ENGINE = MergeTree ORDER BY id", "",
			`t: column "a" is String EPHEMERAL and would be String`},
		{"clauses", "CREATE TABLE t " + col + "ENGINE = MergeTree ORDER BY id", "CREATE TABLE t (id UInt32, k String, ts DateTime, z UInt8, INDEX ix k TYPE bloom_filter GRANULARITY 1, PROJECTION p (SELECT k, count() GROUP BY k), CONSTRAINT c CHECK z < 9) ENGINE = MergeTree ORDER BY id TTL ts + INTERVAL 40 YEAR SETTINGS index_granularity = 8192, merge_with_ttl_timeout = 100 COMMENT 'hi'",
			"INSERT INTO t VALUES (1, 'x', now(), 1)", ""},
		{"index over a changed column", "CREATE TABLE t (id UInt32, k String, ts DateTime, z UInt8, INDEX ix k TYPE bloom_filter GRANULARITY 1, PROJECTION p (SELECT k, count() GROUP BY k), INDEX gone z TYPE minmax GRANULARITY 1) ENGINE = MergeTree ORDER BY id TTL ts + INTERVAL 40 YEAR",
			"CREATE TABLE t (id UInt32, k LowCardinality(String), ts DateTime CODEC(ZSTD(1)), day Date DEFAULT toDate(ts), INDEX ix k TYPE bloom_filter GRANULARITY 1, PROJECTION p (SELECT k, count() GROUP BY k)) ENGINE = MergeTree ORDER BY id TTL day + INTERVAL 40 YEAR", "INSERT INTO t VALUES (1, 'x', now(), 1)", ""},
		{"TTL by a new column", "CREATE TABLE t " + col + "ENGINE = MergeTree ORDER BY id TTL ts + INTERVAL 1 YEAR", "CREATE TABLE t (id UInt32, k String, day Date, v UInt8) ENGINE = MergeTree ORDER BY id TTL day + INTERVAL 1 YEAR", "INSERT INTO t VALUES (1, 'x', now(), 1)",
			"t: its TTL is ts + toIntervalYear(1) and would be day + toIntervalYear(1), by the new column \"day\""},
		{"new order", "CREATE TABLE t (id UInt32, a String EPHEMERAL, b UInt8, c UInt8) ENGINE = MergeTree ORDER BY id", "CREATE TABLE t (c UInt8, a String EPHEMERAL, id UInt32, b UInt8) ENGINE = MergeTree ORDER BY id", "INSERT INTO t (id, b, c) VALUES (1, 2, 3)", ""},
		{"longer sorting key", "CREATE TABLE t " + col + "ENGINE = MergeTree ORDER BY id", "CREATE TABLE t (id UInt32, k String, ts DateTime, z UInt8, x UInt32) ENGINE = MergeTree PRIMARY KEY id ORDER BY (id, x)", "INSERT INTO t VALUES (1, 'x', now(), 1)", ""},
		{"longer primary key", "CREATE TABLE t " + col + "ENGINE = MergeTree ORDER BY id", "CREATE TABLE t " + col + "ENGINE = MergeTree ORDER BY (id, k)", "", "t: it is MergeTree ORDER BY id and would be MergeTree ORDER BY (id, k), which"},
		{"engine", "CREATE TABLE b (id UInt32, k String, gone UInt8) ENGINE = MergeTree ORDER BY (id, gone)", "CREATE TABLE b (id UInt32, k String CODEC(ZSTD(5)), INDEX ix k TYPE bloom_filter GRANULARITY 1) ENGINE = SummingMergeTree ORDER BY id TTL toDate('2099-01-01') + id", "INSERT INTO b VALUES (1, 'x', 1)",
			"b: it is MergeTree ORDER BY (id, gone) and would be SummingMergeTree ORDER BY id, which"},
		{"partition key", "CREATE TABLE t " + col + "ENGINE = MergeTree ORDER BY id", "CREATE TABLE t " + col + "ENGINE = MergeTree PARTITION BY toYYYYMM(ts) ORDER BY id", "", "would be MergeTree PARTITION BY toYYYYMM(ts) ORDER BY id, which"},
		{"another family", "CREATE TABLE t " + col + "ENGINE = MergeTree ORDER BY id", "CREATE TABLE t " + col + "ENGINE = Log", "", "t: it is MergeTree ORDER BY id and would be Log, which"},
		{"Log", "CREATE TABLE t (a UInt8, b UInt8 COMMENT 'x') ENGINE = Log", "CREATE TABLE t (a UInt8 COMMENT 'q', b UInt8) ENGINE = Log COMMENT 'tab'", "", ""},
		{"Log column", "CREATE TABLE t (a UInt8) ENGINE = Log", "CREATE TABLE t (a UInt8, b UInt8) ENGINE = Log", "", "engine Log, only in its comments"},
		{"Null", "CREATE TABLE t (a UInt8, b UInt8) ENGINE = Null", "CREATE TABLE t (a UInt16 DEFAULT 3, c UInt8) ENGINE = Null", "", ""},
		{"key column and fixed setting", "CREATE TABLE t (id UInt32, e Enum8('a' = 1), v UInt8) ENGINE = MergeTree ORDER BY (id, e) SETTINGS index_granularity = 4096", "CREATE TABLE t (id UInt64, e Enum8('a' = 1), v UInt16) ENGINE = MergeTree ORDER BY (id, e)", "INSERT INTO t VALUES (1, 'a', 1)",
			"t: column \"id\" stays UInt32 and does not become UInt64, because it is part of a key of the table\nt: the setting index_granularity is 4096 and would be 8192"},
		{"dictionary", "CREATE TABLE s (id UInt64, v String) ENGINE = MergeTree ORDER BY id; CREATE DICTIONARY d (id UInt64, v String) PRIMARY KEY id SOURCE(CLICKHOUSE(TABLE 's')) LAYOUT(FLAT()) LIFETIME(0)",
			"CREATE TABLE s (id UInt64, v String) ENGINE = MergeTree ORDER BY id; CREATE DICTIONARY d (id UInt64, v String) PRIMARY KEY id SOURCE(CLICKHOUSE(TABLE 's')) LAYOUT(HASHED()) LIFETIME(10)", "", ""},
		{"password", "", "CREATE DICTIONARY d (id UInt64, v String) PRIMARY KEY id SOURCE(CLICKHOUSE(TABLE 's' USER 'manydb' PASSWORD 'manydb')) LAYOUT(FLAT()) LIFETIME(0)", "", "d: its definition has a password that ClickHouse does not show"},
		{"materialized view", "CREATE TABLE s (id UInt64) ENGINE = MergeTree ORDER BY id; CREATE MATERIALIZED VIEW same ENGINE = MergeTree ORDER BY id AS SELECT id FROM s; CREATE MATERIALIZED VIEW other ENGINE = MergeTree ORDER BY id AS SELECT id FROM s; CREATE MATERIALIZED VIEW old ENGINE = Log AS SELECT id FROM s",
			"CREATE TABLE s (id UInt64) ENGINE = MergeTree ORDER BY id; CREATE MATERIALIZED VIEW same ENGINE = MergeTree ORDER BY id AS SELECT id FROM s; CREATE MATERIALIZED VIEW other ENGINE = MergeTree ORDER BY id AS SELECT id + 1 AS id FROM s; CREATE MATERIALIZED VIEW new ENGINE = Log AS SELECT id FROM s",
			"", "new: it is only in the other schema, and a schema diff does not plan materialized views: create it by hand\nother: it is not the same in both, and a schema diff does not plan materialized views: compare the two by hand\nold: it is only here"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			a, b := chPair(t)
			for _, side := range []struct {
				s   db.Session
				sql string
			}{{a, c.from}, {b, c.to}, {a, c.rows}} {
				runScript(t, side.s, strings.ReplaceAll(side.sql, "DBNAME", side.s.CurrentDatabase()))
			}
			text := func(s db.Session) string { // of every table, as the server writes it
				var out []string
				for _, d := range read(t, s, "") {
					if !d.Spec.View {
						out = append(out, strings.NewReplacer(s.CurrentDatabase(), "DB", " defaultValueOfTypeName('String')", "").Replace(d.Spec.Line))
					}
				}
				slices.Sort(out)
				return strings.Join(out, "\n")
			}
			before, goal := read(t, a, ""), read(t, b, "")
			was := text(a)
			up, left := diffLeft(t, a, before, goal)
			t.Logf("left: %s", left)
			for _, st := range up {
				t.Log(st.Text)
			}
			if c.left == "" && len(left) > 0 || !strings.Contains(left.Error(), c.left) || c.left == "" && len(up) == 0 {
				t.Fatalf("%d statements, left out: %q", len(up), left)
			}
			m, merr := PlanMigration(before, goal, a.PlanTable, MigrationOptions{Dialect: "clickhouse", Drops: true})
			if err := a.Apply(context.Background(), up); err != nil {
				t.Fatal(err)
			}
			if c.left == "" && text(a) != text(b) {
				t.Errorf("after the plan:\n%s\nwant:\n%s", text(a), text(b))
			}
			after := read(t, a, "")
			again, stays := diffLeft(t, a, after, goal)
			if len(again) > 0 || c.left == "" && len(stays) > 0 || c.left != "" && len(stays) == 0 {
				t.Errorf("the second diff: %v, left out: %s", again, stays)
			}
			if merr != nil {
				if c.left == "" || len(up) > 0 {
					t.Fatal(merr)
				}
				return
			}
			runScript(t, a, m.Text(true))
			if back, l := diffLeft(t, a, read(t, a, ""), before); len(back) > 0 || len(l) > 0 {
				t.Errorf("after the down script: %v %s\n%s", back, l, m.Text(true))
			}
			if got := text(a); got != was && c.name != "longer sorting key" { // which now names its primary key
				t.Errorf("after the down script:\n%s\nwant:\n%s", got, was)
			}
		})
	}
}
