package clickhouse

import (
	"errors"
	"strings"
	"testing"

	"manydb/internal/db"
)

func specOf(database, name, line string) *db.TableDef {
	t := &db.TableDef{Name: name, Exact: true, Offline: true, Spec: &db.TableSpec{Database: database, Create: line, Line: line}}
	if strings.HasPrefix(line, "CREATE DICTIONARY") {
		t.Spec.Word = "DICTIONARY"
	}
	p, err := parseSpec(line)
	if err != nil {
		panic(err)
	}
	for _, item := range splitKey(line[outer(line, "(", 0)+1:]) {
		if item[0] == '`' {
			n := unquote(item[:past(item, 0)])
			t.Columns = append(t.Columns, db.Column{Name: n, OrigName: n, Type: p.cols[n].typ})
		}
	}
	return t
}

func TestParseSpec(t *testing.T) {
	// as system.tables of 24.8 says it
	p, err := parseSpec("CREATE TABLE d.prices (`sku` String, `price` Decimal(10, 2) CODEC(ZSTD(5)) TTL day + toIntervalMonth(1), `ver` UInt32 COMMENT 'it\\'s, (', `up` String MATERIALIZED upper(sku), `e` String EPHEMERAL, `lc` LowCardinality(String) DEFAULT 'a,b)' COMMENT 'x' CODEC(ZSTD(1)) SETTINGS (min_compress_block_size = 1000), " +
		"INDEX ix sku TYPE bloom_filter GRANULARITY 1, CONSTRAINT `c d` CHECK ver > 0, PROJECTION p (SELECT sku, sum(ver) GROUP BY sku)) ENGINE = ReplacingMergeTree(ver) PARTITION BY toYYYYMM(day) PRIMARY KEY sku ORDER BY (sku, TTL) SAMPLE BY sku TTL day + toIntervalYear(1), day + toIntervalYear(2) WHERE ver = 1 SETTINGS index_granularity = 4096, storage_policy = 'a, b' COMMENT 'tab\\'le'")
	if err != nil {
		t.Fatal(err)
	}
	if p.engine != "ReplacingMergeTree(ver)" || p.partition != "toYYYYMM(day)" || p.primary != "sku" || p.order != "(sku, TTL)" || p.sample != "sku" || p.ttl != "day + toIntervalYear(1), day + toIntervalYear(2) WHERE ver = 1" ||
		p.settings["storage_policy"] != "'a, b'" || len(p.settings) != 2 || p.comment != `'tab\'le'` || strings.Join(p.names, "|") != "INDEX ix|CONSTRAINT c d|PROJECTION p" {
		t.Errorf("%+v", p)
	}
	for name, want := range map[string]string{"price": "`price` Decimal(10, 2) CODEC(ZSTD(5)) TTL day + toIntervalMonth(1)", "ver": "`ver` UInt32 COMMENT 'it\\'s, ('", "e": "`e` String EPHEMERAL",
		"lc": "`lc` LowCardinality(String) DEFAULT 'a,b)' COMMENT 'x' CODEC(ZSTD(1)) SETTINGS (min_compress_block_size = 1000)", "up": "`up` String MATERIALIZED upper(sku)"} {
		if got := p.cols[name].sql(); got != want {
			t.Errorf("%s\nwant %s", got, want)
		}
	}
	for _, c := range []struct {
		expr string
		want bool
	}{{"a + 1", true}, {"`a`", true}, {"a.b", true}, {"'a'", false}, {"ab", false}, {"b.a", false}, {"a(1)", false}} {
		if mentions(c.expr, "a") != c.want {
			t.Errorf("mentions %s", c.expr)
		}
	}
}

// TestCopyToAnotherDatabase: engines that the test server cannot run, by the text system.tables has for them.
func TestCopyToAnotherDatabase(t *testing.T) {
	s := &session{cur: "dev"}
	for _, c := range []struct{ line, want, no string }{
		{"CREATE TABLE prod.t (`id` UInt64) ENGINE = ReplicatedReplacingMergeTree('/clickhouse/tables/{uuid}/{shard}', '{replica}', id) ORDER BY id", "CREATE TABLE `t` (`id` UInt64) ENGINE = ReplicatedReplacingMergeTree('/clickhouse/tables/{uuid}/{shard}', '{replica}', id) ORDER BY id", ""},
		{"CREATE TABLE prod.t (`id` UInt64) ENGINE = ReplicatedMergeTree('/ch/{shard}/prod/t', '{replica}') ORDER BY id", "CREATE TABLE `t` (`id` UInt64) ENGINE = ReplicatedMergeTree('/ch/{shard}/dev/t', '{replica}') ORDER BY id", ""},
		{"CREATE TABLE prod.t (`id` UInt64) ENGINE = ReplicatedMergeTree('/ch/{shard}/t', '{replica}') ORDER BY id", "", "replicated under '/ch/{shard}/t'"},
		{"CREATE TABLE dev.t (`id` UInt64) ENGINE = ReplicatedMergeTree('/ch/{shard}/t', '{replica}') ORDER BY id", "CREATE TABLE `t` (`id` UInt64) ENGINE = ReplicatedMergeTree('/ch/{shard}/t', '{replica}') ORDER BY id", ""},
		{"CREATE TABLE prod.`a.b` (`id` UInt64) ENGINE = Kafka SETTINGS kafka_broker_list = 'h:9092', kafka_topic_list = 'prod', kafka_group_name = 'g', kafka_format = 'JSONEachRow'", "CREATE TABLE `t` (`id` UInt64) ENGINE = Kafka SETTINGS kafka_broker_list = 'h:9092', kafka_topic_list = 'prod', kafka_group_name = 'g', kafka_format = 'JSONEachRow'", ""},
		{"CREATE TABLE prod.t (`id` UInt64) ENGINE = Distributed('prod', 'prod', 'x', rand())", "CREATE TABLE `t` (`id` UInt64) ENGINE = Distributed('prod', 'dev', 'x', rand())", ""},
		{"CREATE TABLE prod.t (`id` UInt64) ENGINE = Merge(REGEXP('prod'), '^x')", "CREATE TABLE `t` (`id` UInt64) ENGINE = Merge(REGEXP('prod'), '^x')", ""},
		{"CREATE DICTIONARY prod.t (`id` UInt64) PRIMARY KEY id SOURCE(CLICKHOUSE(HOST 'far' DB 'prod' TABLE 'x')) LAYOUT(FLAT())", "CREATE DICTIONARY `t` (`id` UInt64) PRIMARY KEY id SOURCE(CLICKHOUSE(HOST 'far' DB 'prod' TABLE 'x')) LAYOUT(FLAT())", ""},
		{"CREATE TABLE prod.t (`id` UInt64, `v` String DEFAULT dictGet('prod.d', 'prod.v', id)) ENGINE = MySQL('h:1', 'db', 't', 'u', '[HIDDEN]')", "", "password"},
		{"CREATE TABLE prod.t (`id` UInt64, `v` String DEFAULT dictGet('prod.d', 'prod.v', id)) ENGINE = Null", "CREATE TABLE `t` (`id` UInt64, `v` String DEFAULT dictGet('dev.d', 'prod.v', id)) ENGINE = Null", ""},
	} {
		st, err := s.PlanTable(nil, &db.TableDef{Name: "t", Spec: specOf("prod", "t", c.line).Spec})
		if strings.HasPrefix(c.line, "CREATE TABLE dev.") {
			st, err = s.PlanTable(nil, &db.TableDef{Name: "t", Spec: specOf("dev", "t", c.line).Spec})
		}
		if c.no != "" {
			if err == nil || !strings.Contains(err.Error(), c.no) {
				t.Errorf("%s: %v %v", c.line, st, err)
			}
		} else if err != nil || st[0].Text != c.want {
			t.Errorf("%v %v\nwant %s", st, err, c.want)
		}
	}
}

func TestPlanSpec(t *testing.T) {
	s := &session{cur: "dev"}
	plan := func(from, to string, keep ...string) (string, error) {
		a, b := specOf("dev", "t", "CREATE TABLE dev.t ("+from), specOf("prod", "t", "CREATE TABLE prod.t ("+to)
		b.Keep = map[string]bool{}
		for _, k := range keep {
			b.Keep[k] = true
		}
		st, err := s.PlanTable(a, b)
		var out []string
		for _, x := range st {
			out = append(out, x.Text)
		}
		return strings.Join(out, "\n"), err
	}
	const path = " ENGINE = ReplicatedMergeTree('/ch/{shard}/%/t', '{replica}') ORDER BY id SETTINGS index_granularity = 8192"
	if got, err := plan("`id` UInt64)"+strings.ReplaceAll(path, "%", "dev"), "`id` UInt64)"+strings.ReplaceAll(path, "%", "prod")); err != nil || got != "" {
		t.Errorf("each has a path of its own: %q %v", got, err)
	}
	if _, err := plan("`id` UInt64) ENGINE = Kafka SETTINGS kafka_topic_list = 'a'", "`id` UInt64) ENGINE = Kafka SETTINGS kafka_topic_list = 'b'"); err == nil || !strings.Contains(err.Error(), "the setting kafka_topic_list is 'a' and would be 'b'") {
		t.Error(err)
	}
	from, to := "`id` UInt64, `v` UInt8) ENGINE = MergeTree ORDER BY id", "`id` UInt64, `v` UInt8 DEFAULT 1) ENGINE = SharedReplacingMergeTree('/ch/{uuid}', '{replica}') ORDER BY id"
	var left db.LeftOut
	if _, err := plan(from, to); !errors.As(err, &left) || len(left) != 1 || left[0].Part != "engine" {
		t.Fatal(err)
	}
	if got, err := plan(from, to, "engine"); err != nil || got != "ALTER TABLE `t` MODIFY COLUMN `v` UInt8 DEFAULT 1" {
		t.Errorf("%q %v", got, err)
	}
	if got := unhome("CREATE MATERIALIZED VIEW my.v TO my.t (`a` String) AS SELECT 'my.x', xmy.a, `my.b` FROM my.src", "my"); got != "CREATE MATERIALIZED VIEW v TO t (`a` String) AS SELECT 'my.x', xmy.a, `my.b` FROM src" {
		t.Error(got)
	}
}
