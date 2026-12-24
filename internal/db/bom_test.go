package db

import (
	"strings"
	"testing"
)

// #404: a byte order mark in front of a statement is not part of it.
func TestSplitLeavesTheByteOrderMarkOut(t *testing.T) {
	for _, d := range []string{"postgres", "mysql", "sqlite", "duckdb", "clickhouse", "mssql", "oracle", "cql", "bigquery", "mongo", "redis", "elasticsearch", "influxql"} {
		text := BOM + "GET a"
		st := Split(d, text)
		if len(st) != 1 || st[0].Text != "GET a" || text[st[0].Start:st[0].End] != "GET a" {
			t.Errorf("%s: %+v", d, st)
		}
	}
	text := BOM + "-- name: One\nselect 1;\r\n" + BOM + "select 2;" // two files put one after another
	st := Split("postgres", text)
	if len(st) != 2 || st[0].Label != "One" || st[1].Text != "select 2" || text[st[1].Start:st[1].End] != "select 2" {
		t.Errorf("%+v", st)
	}
	if st := Split("mysql", BOM+"DELIMITER ;;\nselect 1; select 2;;"); len(st) != 1 || st[0].Text != "select 1; select 2" {
		t.Errorf("DELIMITER after a mark: %+v", st)
	}
	if st := Split("sqlite", BOM+" \n"); len(st) != 0 {
		t.Errorf("a mark alone is no statement: %+v", st)
	}
}

func TestByteOrderMarkDoesNotHideAWrite(t *testing.T) {
	for _, d := range []string{"postgres", "mysql", "sqlite", "duckdb", "clickhouse", "mssql", "oracle"} {
		for _, s := range []string{"delete from t", "select 1; delete from t", "with x as (delete from t returning *) select * from x", "select * into b from t"} {
			for _, marked := range []string{BOM + s, BOM + BOM + s, "/* c */" + BOM + s, strings.ReplaceAll(s, "delete", BOM+"delete"), strings.ReplaceAll(s, "into", BOM+"into")} {
				if IsReadOnly(d, marked) {
					t.Errorf("%s: %q counts as read-only", d, marked)
				}
			}
		}
		if !IsReadOnly(d, BOM+"select 1") {
			t.Errorf("%s: a select after a mark is a read", d)
		}
	}
}
