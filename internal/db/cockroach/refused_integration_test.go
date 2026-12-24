package cockroach

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"manydb/internal/db"
)

// #704, #796: a structure edit that the server refuses leaves the table and its rows as they were, and one it takes is done as asked.
func TestIntegrationRefusedStructureEdit(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	f := tempName()
	p, o, in := f+"_p", f+"_o", f+"_in"
	run := func(q string) *db.Result {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}
	drop := func() {
		s.Exec(ctx, "DROP TABLE IF EXISTS "+strings.Join([]string{in, f, f + "_2", o, p}, ", ")+" CASCADE", 0)
	}
	t.Cleanup(drop)
	created := func(name string) string { return run("SHOW CREATE TABLE " + name).Rows[0][1].(string) }
	ref := db.ObjRef{Schema: "public", Name: f, Kind: db.KindTable}
	def := func() *db.TableDef {
		cols := must(s.Columns(ctx, ref))
		for i := range cols {
			cols[i].OrigName = cols[i].Name
		}
		return &db.TableDef{Schema: "public", Name: f, Columns: cols, Indexes: must(s.Indexes(ctx, ref)), ForeignKeys: must(s.ForeignKeys(ctx, ref))}
	}
	setup := func() {
		drop()
		run("CREATE TABLE " + p + " (id int PRIMARY KEY)")
		run("INSERT INTO " + p + " VALUES (1), (2)")
		run("CREATE TABLE " + o + " (id int PRIMARY KEY, x int, INDEX i (x), INDEX n (x), INDEX i_manydb_new (x))") // an index is only named within its table
		run("INSERT INTO " + o + " (id) VALUES (1)")
		run("CREATE TABLE " + f + " (id int PRIMARY KEY, pid int, a int NOT NULL, b int NOT NULL, same int NOT NULL, up int, nul int, note text DEFAULT 'none', CONSTRAINT k FOREIGN KEY (pid) REFERENCES " + p + " (id)," +
			" CONSTRAINT up FOREIGN KEY (up) REFERENCES " + f + " (id), UNIQUE INDEX u (a), UNIQUE INDEX ref (b), INDEX i (same))")
		run("INSERT INTO " + f + " VALUES (1, 1, 1, 1, 7, NULL, 5, 'keep'), (2, 2, 2, 2, 7, 1, NULL, 'too')")
		run("CREATE TABLE " + in + " (id int PRIMARY KEY, b int REFERENCES " + f + " (b))")
	}
	fk := func(d *db.TableDef, name string) *db.ForeignKey {
		return &d.ForeignKeys[slices.IndexFunc(d.ForeignKeys, func(x db.ForeignKey) bool { return x.Name == name })]
	}
	ix := func(d *db.TableDef, name string) *db.Index {
		return &d.Indexes[slices.IndexFunc(d.Indexes, func(x db.Index) bool { return x.Name == name })]
	}
	lines := func(ddl string) string { // a key that was put back may stand elsewhere
		l := strings.Split(strings.ReplaceAll(ddl, ",\n", "\n"), "\n")
		slices.Sort(l)
		return strings.Join(l, "\n")
	}
	col := func(d *db.TableDef, name string) *db.Column {
		return &d.Columns[slices.IndexFunc(d.Columns, func(x db.Column) bool { return x.OrigName == name })]
	}
	without := func(d *db.TableDef, name string) {
		d.Columns = slices.DeleteFunc(d.Columns, func(x db.Column) bool { return x.OrigName == name })
	}
	rows := func(name string) string { return fmt.Sprint(run("SELECT * FROM " + name + " ORDER BY id").Rows) }
	notNull := func(d *db.TableDef) { col(d, "nul").Nullable = false }
	badKey := func(d *db.TableDef) { fk(d, "k").RefTable = o }
	badIndex := func(d *db.TableDef) { ix(d, "i").Unique = true }
	retype := func(d *db.TableDef) { col(d, "note").Type = "varchar(40)" }
	addKey := func(d *db.TableDef) {
		d.ForeignKeys = append(d.ForeignKeys, db.ForeignKey{Name: "n", Columns: []string{"b"}, RefSchema: "public", RefTable: o, RefColumns: []string{"id"}})
	}
	addIndex := func(d *db.TableDef) {
		d.Indexes = append(d.Indexes, db.Index{Name: "n", Columns: []string{"same"}, Unique: true})
	}
	badColumn := func(d *db.TableDef) {
		d.Columns = append(d.Columns, db.Column{Name: "z", Type: "bigint", Extra: "GENERATED ALWAYS AS (id // (a - 1)) STORED", Nullable: true})
	}
	type edits []func(d *db.TableDef)
	dropNote := func(d *db.TableDef) { without(d, "note") }
	for name, change := range map[string]edits{
		"another table":        {badKey},
		"another table, named": {badKey, func(d *db.TableDef) { fk(d, "k").Name = "k2" }},
		"a rule, and an index refused": {badIndex, func(d *db.TableDef) {
			fk(d, "k").OnDelete, fk(d, "up").OnDelete = "CASCADE", "CASCADE"
		}},
		"unique columns": {func(d *db.TableDef) { ix(d, "u").Columns = []string{"same"} }},
		"an index another table needs": {func(d *db.TableDef) {
			fk(d, "k").OnDelete = "CASCADE"
			ix(d, "ref").Columns, ix(d, "u").Columns = []string{"b", "id"}, []string{"a", "id"}
		}},
		"primary key":                      {func(d *db.TableDef) { d.PrimaryKey = []string{"same"} }},
		"primary key, dropped column":      {dropNote, func(d *db.TableDef) { d.PrimaryKey = []string{"same"} }},
		"another type":                     {badKey, func(d *db.TableDef) { col(d, "same").Type = "text" }},
		"another type, index":              {badIndex, retype, func(d *db.TableDef) { without(d, "up"); d.ForeignKeys = d.ForeignKeys[:1] }},
		"another type, new key and column": {addKey, retype, func(d *db.TableDef) { without(d, "nul") }},
		"another type, not null":           {notNull, retype, func(d *db.TableDef) { d.Columns[0].Name = "no"; d.PrimaryKey = []string{"no"} }},
		"renamed column":                   {badKey, func(d *db.TableDef) { col(d, "same").Name = "other" }},
		"only new ones": {addIndex, notNull, func(d *db.TableDef) {
			d.Columns = append(d.Columns, db.Column{Name: "z", Type: "bigint", Default: "1"})
		}},
		"not null, dropped column":     {notNull, dropNote},
		"new key, dropped column":      {addKey, dropNote},
		"new index, dropped column":    {addIndex, dropNote},
		"new column, dropped column":   {badColumn, dropNote},
		"key moved, dropped column":    {badKey, dropNote},
		"index of a dropped column":    {addIndex, func(d *db.TableDef) { without(d, "a"); ix(d, "u").Columns = []string{"b", "same"} }},
		"not null, default":            {notNull, func(d *db.TableDef) { col(d, "note").Default = "'other'" }},
		"not null, no longer not null": {notNull, func(d *db.TableDef) { col(d, "a").Nullable = true }},
		"new index, renamed table":     {addIndex, func(d *db.TableDef) { d.Name = f + "_2" }},
		"new index, a name used again": {addIndex, dropNote, func(d *db.TableDef) { col(d, "a").Name = "note" }},
		"swapped names":                {addKey, func(d *db.TableDef) { col(d, "a").Name, col(d, "nul").Name = "nul", "a" }},
		"a view, new index": {func(d *db.TableDef) {
			without(d, "b")
			d.Indexes = append(d.Indexes, db.Index{Name: "n", Columns: []string{"a", "same"}})
		}},
	} {
		t.Run("refused/"+name, func(t *testing.T) {
			setup()
			if strings.HasPrefix(name, "a view") {
				run("CREATE VIEW " + f + "_v AS SELECT b FROM " + f)
			}
			before, all, was, now := created(f), rows(f), def(), def()
			for _, c := range change {
				c(now)
			}
			st, err := s.PlanTable(was, now)
			if err != nil {
				t.Fatal(err)
			}
			if err = s.Apply(ctx, st); err == nil {
				t.Fatalf("not refused\n%s", created(f))
			}
			t.Log(err)
			if after := created(f); lines(after) != lines(before) {
				t.Errorf("before\n%s\nafter\n%s", before, after)
			}
			cols := []string{}
			for _, c := range was.Columns { // a column that was dropped and is back may stand elsewhere
				cols = append(cols, c.Name)
			}
			if got := fmt.Sprint(run("SELECT " + strings.Join(cols, ", ") + " FROM " + f + " ORDER BY id").Rows); got != all {
				t.Errorf("rows before %s\nafter %s", all, got)
			}
			if db.MayBePartial(s, st, err) {
				t.Error("said to be saved in part")
			}
		})
	}
	for name, c := range map[string]struct {
		change func(d *db.TableDef)
		table  string
		want   []string
	}{
		"unique columns": {func(d *db.TableDef) { ix(d, "u").Columns = []string{"b"} }, f, []string{"UNIQUE INDEX u (b ASC)"}},
		"many": {func(d *db.TableDef) {
			fk(d, "k").OnDelete, fk(d, "up").OnDelete = "CASCADE", "CASCADE"
			ix(d, "u").Columns, ix(d, "i").Unique, ix(d, "i").Columns = []string{"b", "a"}, true, []string{"same", "id"}
			d.Columns[1].Name, d.Name = "parent", f+"_2"
		}, f + "_2", []string{"k FOREIGN KEY (parent) REFERENCES public." + p + "(id) ON DELETE CASCADE", "up FOREIGN KEY (up) REFERENCES public." + f + "_2(id) ON DELETE CASCADE", "UNIQUE INDEX u (b ASC, a ASC)", "UNIQUE INDEX i (same ASC, id ASC)"}},
		"with a dropped column": {func(d *db.TableDef) {
			ix(d, "u").Columns = []string{"same", "b"}
			d.Columns = slices.Delete(d.Columns, 2, 3)
		}, f, []string{"UNIQUE INDEX u (same ASC, b ASC)"}},
		"another type": {func(d *db.TableDef) {
			d.Columns[4].Type, fk(d, "k").OnDelete, ix(d, "u").Columns = "text", "CASCADE", []string{"same", "b"}
		}, f, []string{"k FOREIGN KEY (pid) REFERENCES public." + p + "(id) ON DELETE CASCADE", "UNIQUE INDEX u (same ASC, b ASC)", "up FOREIGN KEY (up) REFERENCES public." + f + "(id)", "same STRING"}},
		"a dropped unique and a new column": {func(d *db.TableDef) {
			d.Indexes = slices.DeleteFunc(d.Indexes, func(x db.Index) bool { return x.Name == "u" })
			d.Columns = append(d.Columns, db.Column{Name: "z", Type: "int", Nullable: true})
		}, f, []string{"z INT8 NULL"}},
		"a dropped column and all else": {func(d *db.TableDef) {
			dropNote(d)
			col(d, "pid").Nullable, col(d, "a").Nullable, col(d, "same").Name = false, true, "a2"
			d.Columns = append(d.Columns, db.Column{Name: "note", Type: "bigint", Default: "7"}, db.Column{Name: "z", Type: "text", Nullable: true})
			d.PrimaryKey = []string{"id", "b"}
			d.Indexes = append(d.Indexes, db.Index{Columns: []string{"note", "z"}})
			d.ForeignKeys = append(d.ForeignKeys, db.ForeignKey{Columns: []string{"b"}, RefSchema: "public", RefTable: p, RefColumns: []string{"id"}, OnDelete: "CASCADE"})
			d.Name = f + "_2"
		}, f + "_2", []string{"pid INT8 NOT NULL", "a INT8 NULL", "a2 INT8 NOT NULL", "note INT8 NOT NULL DEFAULT 7", "z STRING NULL", "PRIMARY KEY (id ASC, b ASC)", "_note_z_idx (note ASC, z ASC)", "_b_fkey FOREIGN KEY (b)"}},
		"another type and a new key": {func(d *db.TableDef) {
			dropNote(d)
			col(d, "nul").Type, col(d, "pid").Name, d.Name = "text", "parent", f+"_2"
			d.ForeignKeys = append(d.ForeignKeys, db.ForeignKey{Name: "n", Columns: []string{"b"}, RefSchema: "public", RefTable: p, RefColumns: []string{"id"}})
			ix(d, "i").Unique, ix(d, "i").Columns = true, []string{"same", "id"}
		}, f + "_2", []string{"nul STRING NULL", "k FOREIGN KEY (parent)", "n FOREIGN KEY (b)", "UNIQUE INDEX i (same ASC, id ASC)"}},
		"type of a key another table has": {func(d *db.TableDef) { col(d, "b").Type = "smallint" }, f, []string{"b INT2 NOT NULL"}},
		"only a dropped index": {func(d *db.TableDef) {
			d.Indexes = slices.DeleteFunc(d.Indexes, func(x db.Index) bool { return x.Name == "i" })
		}, f, []string{"UNIQUE INDEX u (a ASC)"}},
		"a renamed index":           {func(d *db.TableDef) { ix(d, "i").Name = "i2" }, f, []string{"INDEX i2 (same ASC)"}},
		"an index no longer unique": {func(d *db.TableDef) { ix(d, "u").Unique = false }, f, []string{"\tINDEX u (a ASC)"}},
	} {
		t.Run("taken/"+name, func(t *testing.T) {
			setup()
			was, now := def(), def()
			c.change(now)
			st, err := s.PlanTable(was, now)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Apply(ctx, st); err != nil {
				for _, x := range st {
					t.Log(x.Shown())
				}
				t.Fatal(err)
			}
			got := created(c.table)
			for _, w := range append(c.want, "schema_locked = true") {
				if !strings.Contains(got, w) {
					t.Errorf("no %s in\n%s", w, got)
				}
			}
			if strings.Contains(got, "manydb_new") || strings.Contains(got, "manydb_old") || strings.Contains(got, "NOT VALID") {
				t.Errorf("a name is left over\n%s", got)
			}
			if n := len(run("SELECT * FROM " + c.table).Rows); n != 2 {
				t.Errorf("%d rows", n)
			}
		})
	}
}

// A table without a key gets one together with a change that loses values: the new key comes last of what the rows can refuse,
// because the hidden key does not come back.
func TestIntegrationNewKeyAndDroppedColumn(t *testing.T) {
	s, ctx := openTest(t), context.Background()
	n := tempName()
	run := func(q string) *db.Result {
		t.Helper()
		r, err := s.Exec(ctx, q, 0)
		if err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		return r
	}
	t.Cleanup(func() { s.Exec(ctx, "DROP TABLE IF EXISTS "+n+" CASCADE", 0) })
	run("CREATE TABLE " + n + " (a int NOT NULL, b int, note text)")
	run("INSERT INTO " + n + " VALUES (1, 1, 'keep'), (1, 2, 'too')")
	ref := db.ObjRef{Schema: "public", Name: n, Kind: db.KindTable}
	change := func() error {
		t.Helper()
		def := func() *db.TableDef {
			cols := must(s.Columns(ctx, ref))
			for i := range cols {
				cols[i].OrigName = cols[i].Name
			}
			return &db.TableDef{Schema: "public", Name: n, Columns: cols, Indexes: must(s.Indexes(ctx, ref))}
		}
		was, now := def(), def()
		now.Columns, now.PrimaryKey = now.Columns[:2], []string{"a"}
		now.Indexes = append(now.Indexes, db.Index{Name: "ib", Columns: []string{"b"}})
		st, err := s.PlanTable(was, now)
		if err != nil {
			t.Fatal(err)
		}
		err = s.Apply(ctx, st)
		if err != nil && db.MayBePartial(s, st, err) {
			t.Error("said to be saved in part")
		}
		return err
	}
	show := func() string { return run("SHOW CREATE TABLE " + n).Rows[0][1].(string) }
	before := show()
	if err := change(); err == nil {
		t.Fatalf("not refused\n%s", show())
	}
	if got := fmt.Sprint(run("SELECT a, b, note FROM " + n + " ORDER BY b").Rows); got != "[[1 1 keep] [1 2 too]]" || show() != before {
		t.Errorf("rows %s\n%s\nbefore\n%s", got, show(), before)
	}
	run("UPDATE " + n + " SET a = b")
	if err := change(); err != nil {
		t.Fatal(err)
	}
	if got := show(); !strings.Contains(got, "PRIMARY KEY (a ASC)") || !strings.Contains(got, "INDEX ib (b ASC)") || strings.Contains(got, "note") {
		t.Errorf("after\n%s", got)
	}
}
