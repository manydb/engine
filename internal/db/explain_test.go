package db

import (
	"reflect"
	"testing"
)

func TestExplainStatement(t *testing.T) {
	for d, want := range map[string]string{
		"postgres":   "EXPLAIN (FORMAT JSON, VERBOSE, ANALYZE false) select 1",
		"mysql":      "EXPLAIN FORMAT=JSON select 1",
		"clickhouse": "EXPLAIN select 1",
		"redis":      "",
		"text":       "EXPLAIN select 1",
		"none":       "",
	} {
		if got := ExplainStatement(d, "select 1"); got != want {
			t.Errorf("%s: %q", d, got)
		}
	}
}

func TestExplainMode(t *testing.T) {
	if m := (Capabilities{Dialect: "postgres"}).ExplainMode(); m != "postgres" {
		t.Error(m)
	}
	if m := (Capabilities{Dialect: "postgres", Explain: "text"}).ExplainMode(); m != "text" {
		t.Error(m)
	}
}

func rows1(s string) *Result { return &Result{Rows: [][]any{{s}}} }

func TestExplainTree(t *testing.T) {
	pg := `[{"Plan":{"Node Type":"Hash Join","Total Cost":12.5,"Plan Rows":10,"Plans":[
		{"Node Type":"Seq Scan","Relation Name":"a","Total Cost":1,"Plan Rows":5},
		{"Node Type":"Index Scan","Index Name":"b_pk","Relation Name":"b","Total Cost":2.25,"Plan Rows":7}]}}]`
	got, err := ExplainTree("postgres", rows1(pg))
	want := []ExplainNode{{0, "Hash Join", "12.50", "10"}, {1, "Seq Scan on a", "1.00", "5"}, {1, "Index Scan using b_pk on b", "2.25", "7"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("pg: %v %+v", err, got)
	}

	my := `{"query_block":{"cost_info":{"query_cost":"3.5"},"nested_loop":[{"table":{"table_name":"a","access_type":"ALL","rows_examined_per_scan":4,"cost_info":{"read_cost":"1.0"}}},{"table":{"table_name":"b","access_type":"ref","rows_examined_per_scan":1}}]}}`
	got, err = ExplainTree("mysql", rows1(my))
	want = []ExplainNode{{0, "query_block", "3.5", ""}, {1, "table a (ALL)", "1.0", "4"}, {1, "table b (ref)", "", "1"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("mysql: %v %+v", err, got)
	}

	got, err = ExplainTree("clickhouse", &Result{Rows: [][]any{{"Expression (Projection)"}, {"  ReadFromMergeTree (t)"}}})
	want = []ExplainNode{{0, "Expression (Projection)", "", ""}, {1, "ReadFromMergeTree (t)", "", ""}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("ch: %v %+v", err, got)
	}
	if _, err := ExplainTree("postgres", rows1("Seq Scan")); err == nil {
		t.Error("text plan on postgres should fail")
	}
}

func TestExplainTreeCockroach(t *testing.T) {
	lines := []string{"distribution: local", "vectorized: true", "", "• sort", "│ estimated row count: 3", "│ order: -count_rows", "│",
		"└── • lookup join", "    │ table: customers@customers_pkey", "    │", "    └── • scan", "          estimated row count: 12 (100% of the table)",
		"          table: orders@orders_status_idx", "", "index recommendations: 1", "1. type: index replacement"}
	res := &Result{}
	for _, l := range lines {
		res.Rows = append(res.Rows, []any{l})
	}
	got, err := ExplainTree("cockroach", res)
	want := []ExplainNode{{0, "sort", "", "3"}, {1, "lookup join on customers@customers_pkey", "", ""}, {2, "scan on orders@orders_status_idx", "", "12"}}
	if err != nil || len(got) != len(want) {
		t.Fatalf("%v %+v", err, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("node %d: %+v, want %+v", i, got[i], want[i])
		}
	}
	if ExplainStatement("cockroach", "SELECT 1") != "EXPLAIN SELECT 1" {
		t.Error("statement")
	}
}
