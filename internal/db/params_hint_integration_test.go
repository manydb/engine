package db_test

import (
	"context"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/clickhouse"
	_ "manydb/internal/db/mariadb"
)

// What the servers really say about a parameter is recognised, and what they say about something else is left alone.
func TestIntegrationParamsHint(t *testing.T) {
	with := []string{"select :a", "select 1 where 1 = :a and 2 = 2", "select 'é', :größe", "select ?", "select 1 where 1 = ? and 2 = 2", "select 1 where 1 in (?, ?)", "select ${a}"}
	without := []string{"select $1", "select '12:30'::time", "select a[1:2] from qa_nosuch", "select * frm t where a = :a", "select nosuch from qa_nosuch"}
	for _, e := range [][2]string{
		{config.Postgres, "postgresql://manydb:manydb@127.0.0.1:55432/manydb"},
		{config.Cockroach, "cockroachdb://manydb@127.0.0.1:56257/manydb?sslmode=disable"},
		{config.MySQL, "mysql://manydb:manydb@127.0.0.1:53306/manydb"},
		{config.MariaDB, "mariadb://manydb:manydb@127.0.0.1:53307/manydb"},
		{config.ClickHouse, "clickhouse://manydb:manydb@127.0.0.1:59000/manydb"},
		{config.DuckDB, ""},
		{config.SQLite, ""},
	} {
		t.Run(e[0], func(t *testing.T) {
			s := openFor(t, e[0], e[1])
			for i, q := range append(with, without...) {
				_, err := s.Exec(context.Background(), q, 0)
				hint := ""
				if err != nil {
					hint = db.ParamsHint(s.Caps().Lexer(), q, err.Error(), "colon", false, func() string { return "C-d M-v" })
				}
				if (hint != "") != (i < len(with)) {
					t.Errorf("%s: %v: %q", q, err, hint)
				}
			}
		})
	}
}
