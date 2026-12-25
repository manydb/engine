package mssql

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
	"manydb/internal/db/sqlbase"
)

// #971: the settings of a table are planned behind its other changes, and a clustered index that has no room is named.
func TestTableSettingsPlan(t *testing.T) {
	s := &sqlbase.Session{E: engine}
	table := func(kind string, is map[string]string) *db.TableDef {
		return &db.TableDef{Schema: "dbo", Name: "t", Exact: true, PrimaryKey: []string{"id"}, Columns: []db.Column{{Name: "id", OrigName: "id", Type: "int", PK: true}, {Name: "n", OrigName: "n", Type: "int", Nullable: true}},
			Indexes: []db.Index{{Name: "pk", Primary: true, Unique: true, Columns: []string{"id"}, Algorithm: "nonclustered"}, {Name: "ix", Columns: []string{"n"}, Algorithm: kind}}, Settings: &db.TableSettings{Engine: "sqlserver", Is: is}}
	}
	const non, key = "nonclustered", "REBUILD [id]"
	type m = map[string]string
	for _, c := range []struct {
		from, to *db.TableDef
		want     []string // how each statement begins
	}{
		{table(non, m{}), table(non, m{"COMPRESSION": "PAGE", "COMMENT": "it's", "COMMENT n": "n"}), []string{"ALTER TABLE [dbo].[t] REBUILD PARTITION = ALL WITH (DATA_COMPRESSION = PAGE)", "EXEC sys.sp_addextendedproperty @name = N'MS_Description', @value = N'it''s', @level0type = N'SCHEMA', @level0name = N'dbo', @level1type = N'TABLE', @level1name = N't'",
			"EXEC sys.sp_addextendedproperty @name = N'MS_Description', @value = N'n', @level0type = N'SCHEMA', @level0name = N'dbo', @level1type = N'TABLE', @level1name = N't', @level2type = N'COLUMN', @level2name = N'n'"}},
		{table(non, m{"COMPRESSION": "PAGE", "COMMENT": "a"}), table(non, m{}), []string{"ALTER TABLE [dbo].[t] REBUILD PARTITION = ALL WITH (DATA_COMPRESSION = NONE)", "EXEC sys.sp_dropextendedproperty @name = N'MS_Description', @level0type"}},
		{table(non, m{key: "FILLFACTOR = 70, PAD_INDEX = ON"}), table(non, m{key: "DATA_COMPRESSION = ROW"}), []string{"ALTER INDEX [pk] ON [dbo].[t] REBUILD WITH (DATA_COMPRESSION = ROW, FILLFACTOR = 100, PAD_INDEX = OFF)"}},
		{table(non, m{"DISABLED ix": "on"}), table(non, m{}), []string{"ALTER INDEX [ix] ON [dbo].[t] REBUILD /*"}},
		{table(non, m{"DISABLED ix": "on"}), table(non, m{"DISABLED ix": "on"}), nil},
		{table(non, m{"DISABLED ix": "on"}), table(non, m{"DISABLED ix": "on", "COMPRESSION": "ROW"}), []string{"ALTER TABLE", "ALTER INDEX [ix] ON [dbo].[t] DISABLE"}},
		{table(non, m{}), table("clustered", m{}), []string{"DROP INDEX [ix]", "CREATE CLUSTERED INDEX [ix] ON [dbo].[t] ([n]) /* this writes"}},
		{nil, table(non, m{"PRIMARY KEY": "NONCLUSTERED ([id] DESC) WITH (IGNORE_DUP_KEY = ON)", key: "FILLFACTOR = 70"}), []string{"CREATE TABLE [dbo].[t] (\n  [id] int NOT NULL,\n  [n] int,\n  CONSTRAINT [pk] PRIMARY KEY NONCLUSTERED ([id] DESC) WITH (IGNORE_DUP_KEY = ON, FILLFACTOR = 70)\n)", "CREATE INDEX"}},
	} {
		sts, err := s.PlanTable(c.from, c.to)
		if err != nil || !slices.EqualFunc(sts, c.want, func(st db.Statement, w string) bool { return strings.HasPrefix(st.Text, w) }) {
			t.Errorf("%v %v, want %q", sts, err, c.want)
		}
	}
	from, to := table(non, m{}), table("clustered", m{})
	from.Indexes[0].Algorithm = "clustered"
	_, err := s.PlanTable(from, to)
	var left db.LeftOut
	if !errors.As(err, &left) || len(left) != 1 {
		t.Fatal(err)
	}
	from.Keep = map[string]bool{left[0].Part: true}
	to.Keep = from.Keep
	if sts, err := s.PlanTable(from, to); err != nil || len(sts) > 0 {
		t.Error(sts, err)
	}
}

// #1150: a primary key has the name of the other schema, so that a down script can drop it. One that the server made up is not carried
// into a new table.
func TestKeyKeepsItsName(t *testing.T) {
	s := &sqlbase.Session{E: engine}
	table := func(name string, auto bool, cols ...string) *db.TableDef {
		return &db.TableDef{Schema: "a", Name: "k", Exact: true, PrimaryKey: cols, Columns: []db.Column{{Name: "a", OrigName: "a", Type: "int"}, {Name: "b", OrigName: "b", Type: "int"}},
			Indexes:  []db.Index{{Name: name, Primary: true, Unique: true, AutoName: auto, Columns: cols, Algorithm: "clustered"}},
			Settings: &db.TableSettings{Engine: "sqlserver", Is: map[string]string{keyMade: "CLUSTERED ([" + strings.Join(cols, "], [") + "])"}}}
	}
	for _, c := range []struct {
		old, new *db.TableDef
		want     string
	}{
		{table("kk", false, "a"), table("k]k", false, "a", "b"), "ALTER TABLE [a].[k] ADD CONSTRAINT [k]]k] PRIMARY KEY CLUSTERED ([a], [b])"},
		{table("kk", false, "a"), table("PK__k__1", true, "a", "b"), "ALTER TABLE [a].[k] ADD CONSTRAINT [PK__k__1] PRIMARY KEY CLUSTERED ([a], [b])"},
		{nil, table("k]k", false, "a", "b"), "\n  CONSTRAINT [k]]k] PRIMARY KEY CLUSTERED ([a], [b])\n)"},
		{nil, table("PK__k__1", true, "a", "b"), ",\n  PRIMARY KEY CLUSTERED ([a], [b])\n)"},
	} {
		sts, err := s.PlanTable(c.old, c.new)
		if err != nil || !strings.HasSuffix(sts[len(sts)-1].Text, c.want) {
			t.Errorf("%v %v, want %q", sts, err, c.want)
		}
	}
}
