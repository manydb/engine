package web

import (
	"context"
	"os"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"

	_ "manydb/internal/db/clickhouse"
	_ "manydb/internal/db/mssql"
)

// Changing one column sends the types and defaults of all: what a server reports about its own table is accepted.
func TestIntegrationStructureOfUnusualTables(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1")
	}
	ctx := context.Background()
	for _, c := range []struct {
		env    string
		create []string
		drop   []string
	}{
		{"MANYDB_TEST_URL_CLICKHOUSE", []string{"CREATE TABLE odd_types (id UInt32, e Enum8('it\\'s' = 1, 'a\\nb' = 2, '\\\\' = 3, '' = 4, '--;)' = 5), t Tuple(a UInt8, `b c` String, `d'e` String), z DateTime64(3, 'Asia/Tokyo'), n String) ENGINE = MergeTree ORDER BY id"}, []string{"DROP TABLE IF EXISTS odd_types"}},
		{"MANYDB_TEST_URL_MSSQL", []string{"CREATE SEQUENCE odd_seq", "CREATE TABLE odd_types (id INT PRIMARY KEY DEFAULT NEXT VALUE FOR odd_seq, d DECIMAL(9, 2), n NVARCHAR(MAX) DEFAULT N'a;b')"}, []string{"DROP TABLE IF EXISTS odd_types", "DROP SEQUENCE IF EXISTS odd_seq"}},
	} {
		url := os.Getenv(c.env)
		if url == "" {
			t.Logf("%s is not set", c.env)
			continue
		}
		conn, err := config.ParseURL(url)
		if err != nil {
			t.Fatal(err)
		}
		drv, err := db.Lookup(conn.Driver)
		if err != nil {
			t.Fatal(err)
		}
		s, err := drv.Open(ctx, conn, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		clean := func() {
			for _, q := range c.drop {
				if _, err := s.Exec(ctx, q, 0); err != nil {
					t.Error(err)
				}
			}
		}
		clean()
		defer clean()
		for _, q := range c.create {
			if _, err := s.Exec(ctx, q, 0); err != nil {
				t.Fatal(err)
			}
		}
		dialect, ref := s.Caps().Dialect, db.ObjRef{Schema: s.CurrentSchema(), Name: "odd_types", Kind: db.KindTable}
		cols, err := s.Columns(ctx, ref)
		if err != nil {
			t.Fatal(err)
		}
		old := &db.TableDef{Schema: ref.Schema, Name: ref.Name, Columns: cols, PrimaryKey: []string{"id"}}
		for i := range cols {
			cols[i].OrigName = cols[i].Name
		}
		nw, fresh := *old, *old
		nw.Columns = append([]db.Column(nil), cols...)
		nw.Columns[len(cols)-1].Name = "renamed"
		fresh.Name = "odd_types_2" // every type goes into a CREATE TABLE as it is
		plan := func(a, b *db.TableDef) {
			t.Helper()
			if err := checkTableDef(dialect, b, nil); err != nil {
				t.Errorf("%s: %v", dialect, err)
				return
			}
			st, err := s.PlanTable(a, b)
			if err == nil {
				err = s.Apply(ctx, st)
			}
			if err != nil {
				t.Errorf("%s: %v", dialect, err)
			}
		}
		plan(old, &nw)
		if got, err := s.Columns(ctx, ref); err != nil || got[len(got)-1].Name != "renamed" {
			t.Errorf("%s: %+v %v", dialect, got, err)
		}
		plan(nil, &fresh)
		got, err := s.Columns(ctx, db.ObjRef{Schema: ref.Schema, Name: fresh.Name, Kind: db.KindTable})
		for i := range got {
			if got[i].Type != cols[i].Type {
				t.Errorf("%s: %s became %s", dialect, cols[i].Type, got[i].Type)
			}
		}
		if err != nil || len(got) != len(cols) {
			t.Errorf("%s: %+v %v", dialect, got, err)
		}
		s.Exec(ctx, "DROP TABLE odd_types_2", 0)
	}
}
