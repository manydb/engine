package mssql

import (
	"strings"
	"testing"

	"manydb/internal/db"
)

// catalog is everything around the table's columns that a type change could lose, as the server describes it.
func catalog(t *testing.T, s db.Session) string {
	t.Helper()
	var out []string
	for _, sql := range []string{
		"SELECT name, definition, OBJECT_NAME(parent_object_id) FROM sys.default_constraints ORDER BY name",
		"SELECT name, definition, is_disabled, is_not_trusted, is_not_for_replication FROM sys.check_constraints ORDER BY name",
		"SELECT name, OBJECT_NAME(parent_object_id), OBJECT_NAME(referenced_object_id), delete_referential_action_desc, update_referential_action_desc, is_disabled, is_not_trusted FROM sys.foreign_keys ORDER BY name",
		`SELECT i.name, i.type_desc, i.is_unique, i.is_primary_key, i.is_unique_constraint, i.filter_definition, i.fill_factor, i.is_padded, i.ignore_dup_key, i.allow_row_locks, i.allow_page_locks, i.optimize_for_sequential_key,
			(SELECT MIN(p.data_compression_desc) FROM sys.partitions p WHERE p.object_id = i.object_id AND p.index_id = i.index_id),
			(SELECT STRING_AGG(CONCAT(c.name, ' ', ic.is_descending_key, ' ', ic.is_included_column), ',') WITHIN GROUP (ORDER BY ic.is_included_column, ic.key_ordinal, ic.index_column_id)
				FROM sys.index_columns ic JOIN sys.columns c ON c.object_id = ic.object_id AND c.column_id = ic.column_id WHERE ic.object_id = i.object_id AND ic.index_id = i.index_id)
			FROM sys.indexes i JOIN sys.tables tt ON tt.object_id = i.object_id WHERE i.name IS NOT NULL ORDER BY tt.name, i.name`,
		"SELECT name, filter_definition, no_recompute FROM sys.stats WHERE user_created = 1 ORDER BY name",
	} {
		res, err := s.Exec(ctx, sql, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range res.Rows {
			var cells []string
			for _, c := range r {
				cells = append(cells, db.FormatValue(c))
			}
			out = append(out, strings.Join(cells, " | "))
		}
	}
	return strings.Join(out, "\n")
}

// A type change takes what stands in its way down and puts it back as it was.
func TestIntegrationTypeChangeKeepsDependents(t *testing.T) {
	s := open(t, nil)
	for _, sql := range []string{
		`CREATE TABLE ord (region char(2) NOT NULL, no int NOT NULL, qty int NOT NULL CONSTRAINT df_q DEFAULT (1+1), code varchar(10) NULL, note int NULL DEFAULT 7, parent int NULL, qty2 int NULL,
			CONSTRAINT pk_ord PRIMARY KEY CLUSTERED (region, no DESC) WITH (FILLFACTOR = 80), CONSTRAINT uq_no UNIQUE (no), CONSTRAINT ck_qty CHECK (qty > 0), CONSTRAINT ck_two CHECK (qty < qty2 OR qty2 IS NULL),
			CONSTRAINT fk_self FOREIGN KEY (parent) REFERENCES ord (no))`,
		"CREATE TABLE line (id int PRIMARY KEY, region char(2) NOT NULL, no int NOT NULL, CONSTRAINT fk_line FOREIGN KEY (region, no) REFERENCES ord (region, no) ON DELETE CASCADE)",
		"CREATE INDEX ix_qty ON ord (qty DESC, code) INCLUDE (note) WITH (DATA_COMPRESSION = PAGE, ALLOW_PAGE_LOCKS = OFF, OPTIMIZE_FOR_SEQUENTIAL_KEY = ON)",
		"CREATE UNIQUE INDEX ix_part ON ord (code, no) WHERE qty > 5",
		"CREATE STATISTICS st_qty ON ord (qty, code) WITH NORECOMPUTE",
		"INSERT INTO ord (region, no, qty, code) VALUES ('eu', 1, 3, 'a'), ('eu', 2, 9, 'b')", "INSERT INTO line VALUES (1, 'eu', 1)",
		"ALTER TABLE ord WITH NOCHECK ADD CONSTRAINT ck_old CHECK (qty <> 9)", "ALTER TABLE ord NOCHECK CONSTRAINT ck_old",
	} {
		if _, err := s.Exec(ctx, sql, 0); err != nil {
			t.Fatalf("%v\n%s", err, sql)
		}
	}
	ref := db.ObjRef{Name: "ord", Kind: db.KindTable}
	change := func(edit func(col map[string]*db.Column)) ([]db.Statement, error) {
		t.Helper()
		old := &db.TableDef{Name: "ord"}
		var err error
		if old.Columns, err = s.Columns(ctx, ref); err != nil {
			t.Fatal(err)
		}
		old.Indexes, _ = s.Indexes(ctx, ref)
		old.ForeignKeys, _ = s.ForeignKeys(ctx, ref)
		for _, ix := range old.Indexes {
			if ix.Primary {
				old.PrimaryKey = ix.Columns
			}
		}
		next := *old
		next.Columns = append([]db.Column(nil), old.Columns...)
		by := map[string]*db.Column{}
		for i := range next.Columns {
			next.Columns[i].OrigName = next.Columns[i].Name
			by[next.Columns[i].Name] = &next.Columns[i]
		}
		edit(by)
		return s.PlanTable(old, &next)
	}
	before := catalog(t, s)
	apply := func(what string, edit func(col map[string]*db.Column)) {
		t.Helper()
		st, err := change(edit)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		var texts []string
		for _, x := range st {
			texts = append(texts, x.Text)
		}
		if err := s.Apply(ctx, st); err != nil {
			t.Fatalf("%s: %v\n%s", what, err, strings.Join(texts, "\n"))
		}
		if after := catalog(t, s); after != before {
			t.Errorf("%s\nbefore\n%s\nafter\n%s\nplan\n%s", what, before, after, strings.Join(texts, "\n"))
		}
	}
	typeOf := func(name string) string {
		cols, _ := s.Columns(ctx, ref)
		for _, c := range cols {
			if c.Name == name {
				return c.Type
			}
		}
		return ""
	}
	apply("a column with everything on it", func(c map[string]*db.Column) { c["qty"].Type = "bigint" })
	apply("an included column with a default, and a longer text", func(c map[string]*db.Column) { c["note"].Type, c["code"].Type = "smallint", "varchar(30)" })
	apply("another kind of text", func(c map[string]*db.Column) { c["code"].Type = "nvarchar(30)" })
	apply("NOT NULL", func(c map[string]*db.Column) { c["code"].Nullable = false })
	if typeOf("qty") != "bigint" || typeOf("note") != "smallint" || typeOf("code") != "nvarchar(30)" {
		t.Errorf("types %s %s %s", typeOf("qty"), typeOf("note"), typeOf("code"))
	}

	// the key: another table refers to it with an int, so the server refuses to put that key back, and nothing is changed
	st, err := change(func(c map[string]*db.Column) { c["no"].Type, c["parent"].Type = "bigint", "bigint" })
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err == nil || typeOf("no") != "int" || catalog(t, s) != before {
		t.Errorf("half a change: %v, no is %s\n%s", err, typeOf("no"), catalog(t, s))
	}
	if _, err := s.Exec(ctx, "ALTER TABLE line DROP CONSTRAINT fk_line", 0); err != nil {
		t.Fatal(err)
	}
	before = catalog(t, s)
	apply("the key and a foreign key of the table to itself", func(c map[string]*db.Column) { c["no"].Type, c["parent"].Type = "bigint", "bigint" })

	// data that does not fit rolls everything back
	st, err = change(func(c map[string]*db.Column) { c["code"].Type = "int" })
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err == nil || typeOf("code") != "nvarchar(30)" || catalog(t, s) != before {
		t.Errorf("half a change: %v, code is %s", err, typeOf("code"))
	}

	// a renamed column, a default that changes with the type, and an index that goes in the same draft
	st, err = change(func(c map[string]*db.Column) {
		c["note"].Name, c["note"].Type, c["note"].Default = "remark", "bigint", "8"
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(ctx, st); err != nil {
		t.Fatal(err)
	}
	if now := catalog(t, s); typeOf("remark") != "bigint" || !strings.Contains(now, "((8))") && !strings.Contains(now, "(8)") || !strings.Contains(now, "remark 0 1") {
		t.Errorf("after the rename: %s\n%s", typeOf("remark"), now)
	}
	if _, err := s.Exec(ctx, "ALTER TABLE ord ADD twice AS qty * 2", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := change(func(c map[string]*db.Column) { c["qty"].Type = "int" }); err == nil || !strings.Contains(err.Error(), `computed column "twice"`) {
		t.Errorf("a computed column: %v", err)
	}
}
