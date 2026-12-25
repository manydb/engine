package mysql

import (
	"context"
	"errors"
	"maps"
	"regexp"
	"strings"
	"testing"

	"manydb/internal/db"
)

// #701: an edit of a key or an index that the server refuses leaves the table as it was, and one it takes is done as asked.
func TestIntegrationRefusedStructureEdit(t *testing.T) {
	s, ctx := open(t), context.Background()
	p, o, f := tempTable(t, s), tempTable(t, s), tempTable(t, s) // cleaned up from the last to the first
	created := func(name string) string {
		return db.FormatValue(exec(t, s, "SHOW CREATE TABLE "+q(name)).Rows[0][1])
	}
	setup := func(t *testing.T) *db.TableDef {
		for _, name := range []string{f, f + "_2", o, p} {
			exec(t, s, "DROP TABLE IF EXISTS "+q(name))
		}
		exec(t, s, "CREATE TABLE "+q(p)+" (id int PRIMARY KEY)")
		exec(t, s, "INSERT INTO "+q(p)+" VALUES (1), (2)")
		exec(t, s, "CREATE TABLE "+q(o)+" (id int PRIMARY KEY)")
		exec(t, s, "INSERT INTO "+q(o)+" VALUES (1)")
		exec(t, s, "CREATE TABLE "+q(f)+" (id int PRIMARY KEY, pid int, a int NOT NULL, same int NOT NULL, up int, UNIQUE INDEX ua (a), INDEX ib (same),"+
			" CONSTRAINT k_"+f+" FOREIGN KEY (pid) REFERENCES "+q(p)+" (id), CONSTRAINT up_"+f+" FOREIGN KEY (up) REFERENCES "+q(f)+" (a))")
		exec(t, s, "INSERT INTO "+q(f)+" VALUES (1, 1, 10, 7, NULL), (2, 2, 20, 7, 10)")
		return tableDef(t, s, f)
	}
	t.Cleanup(func() { s.db().Exec("DROP TABLE IF EXISTS " + q(f+"_2")) })
	fk := func(d *db.TableDef, name string) *db.ForeignKey {
		for i := range d.ForeignKeys {
			if d.ForeignKeys[i].Name == name+"_"+f {
				return &d.ForeignKeys[i]
			}
		}
		t.Fatalf("no %s in %+v", name, d.ForeignKeys)
		return nil
	}
	ix := func(d *db.TableDef, name string) *db.Index {
		for i := range d.Indexes {
			if d.Indexes[i].Name == name {
				return &d.Indexes[i]
			}
		}
		t.Fatalf("no %s in %+v", name, d.Indexes)
		return nil
	}
	send := func(t *testing.T, change func(d *db.TableDef)) error {
		was, now := setup(t), tableDef(t, s, f)
		change(now)
		st, err := s.PlanTable(was, now)
		if err != nil || len(st) == 0 {
			t.Fatalf("%v %v", st, err)
		}
		if err = s.Apply(ctx, st); err != nil {
			for _, x := range st {
				t.Log(x.Text)
			}
			if db.MayBePartial(s, st, err) {
				t.Errorf("said to be partly saved: %v", err)
			}
		}
		return err
	}
	for name, change := range map[string]func(d *db.TableDef){
		"another table":              func(d *db.TableDef) { fk(d, "k").RefTable = o },
		"another table and name":     func(d *db.TableDef) { fk(d, "k").RefTable, fk(d, "k").Name = o, "other_"+f },
		"with a renamed column":      func(d *db.TableDef) { fk(d, "k").RefTable = o; d.Columns[1].Name = "parent" },
		"with a renamed table":       func(d *db.TableDef) { fk(d, "k").OnDelete = "CASCADE"; d.Name = p },
		"rule, and an index refused": func(d *db.TableDef) { fk(d, "k").OnDelete = "CASCADE"; ix(d, "ib").Unique = true },
		"dropped, and an index refused": func(d *db.TableDef) {
			d.ForeignKeys = []db.ForeignKey{*fk(d, "up")}
			ix(d, "ib").Unique = true
		},
		"to itself":                       func(d *db.TableDef) { fk(d, "up").RefColumns = []string{"id"} },
		"to itself, and an index refused": func(d *db.TableDef) { fk(d, "up").OnDelete = "CASCADE"; ix(d, "ib").Unique = true },
		"to itself, renamed and an index refused": func(d *db.TableDef) {
			fk(d, "up").OnDelete = "CASCADE"
			ix(d, "ib").Unique = true
			d.Columns[2].Name, d.Columns[4].Name = "aa", "uup"
		},
		"index columns": func(d *db.TableDef) {
			d.ForeignKeys = []db.ForeignKey{*fk(d, "k")}
			ix(d, "ua").Columns = []string{"same"}
		},
		"primary key": func(d *db.TableDef) { d.PrimaryKey = []string{"same"}; d.Columns[0].PK, d.Columns[3].PK = false, true },
	} {
		t.Run("refused/"+name, func(t *testing.T) {
			before := ""
			err := send(t, func(d *db.TableDef) { before = created(f); change(d) })
			if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
				t.Fatalf("%v", err)
			}
			if after := created(f); sortKeys(after) != sortKeys(before) {
				t.Errorf("%v\nbefore\n%s\nafter\n%s", err, before, after)
			}
		})
	}
	for name, c := range map[string]struct {
		change func(d *db.TableDef)
		table  string
		want   []string
	}{
		"rule":          {func(d *db.TableDef) { fk(d, "k").OnDelete = "CASCADE" }, f, []string{"CONSTRAINT `k_" + f + "` FOREIGN KEY (`pid`) REFERENCES `" + p + "` (`id`) ON DELETE CASCADE"}},
		"other columns": {func(d *db.TableDef) { fk(d, "k").Columns = []string{"id"} }, f, []string{"CONSTRAINT `k_" + f + "` FOREIGN KEY (`id`)"}},
		"columns without an index": {func(d *db.TableDef) {
			d.Columns = append(d.Columns, db.Column{Name: "z", Type: "int", Nullable: true})
			fk(d, "k").Columns, fk(d, "up").Columns = []string{"z"}, []string{"z"}
		}, f, []string{"CONSTRAINT `k_" + f + "` FOREIGN KEY (`z`)", "CONSTRAINT `up_" + f + "` FOREIGN KEY (`z`)"}},
		"both keys, columns, an index and the table": {func(d *db.TableDef) {
			fk(d, "k").OnDelete, fk(d, "up").OnDelete = "CASCADE", "CASCADE"
			d.Columns[1].Name, d.Columns[4].Name, d.Name = "parent", "uup", f+"_2"
			ix(d, "ib").Columns = []string{"same", "id"}
		}, f + "_2", []string{"CONSTRAINT `k_" + f + "` FOREIGN KEY (`parent`) REFERENCES `" + p + "` (`id`) ON DELETE CASCADE",
			"CONSTRAINT `up_" + f + "` FOREIGN KEY (`uup`) REFERENCES `" + f + "_2` (`a`) ON DELETE CASCADE", "KEY `ib` (`same`,`id`)"}},
		"to itself and the table": {func(d *db.TableDef) { fk(d, "up").OnDelete = "CASCADE"; d.Name = f + "_2" }, f + "_2",
			[]string{"CONSTRAINT `up_" + f + "` FOREIGN KEY (`up`) REFERENCES `" + f + "_2` (`a`) ON DELETE CASCADE"}},
		"to itself and its index": {func(d *db.TableDef) {
			fk(d, "up").RefColumns = []string{"id"}
			fk(d, "up").Columns = []string{"pid"}
			ix(d, "ua").Columns = []string{"a", "id"}
		}, f,
			[]string{"CONSTRAINT `up_" + f + "` FOREIGN KEY (`pid`) REFERENCES `" + f + "` (`id`)", "UNIQUE KEY `ua` (`a`,`id`)"}},
		"swapped names": {func(d *db.TableDef) {
			fk(d, "k").Name = "x"
			fk(d, "up").Name = "k_" + f
			d.ForeignKeys[0].Name = "up_" + f
		}, f, nil},
		"dropped with its column": {func(d *db.TableDef) {
			d.ForeignKeys = []db.ForeignKey{*fk(d, "up")}
			d.Columns = append(d.Columns[:1:1], d.Columns[2:]...)
		}, f, []string{"CONSTRAINT `up_" + f}},
	} {
		t.Run("taken/"+name, func(t *testing.T) {
			if err := send(t, c.change); err != nil {
				t.Fatal(err)
			}
			got := created(c.table)
			for _, w := range c.want {
				if !strings.Contains(got, w) {
					t.Errorf("no %s in\n%s", w, got)
				}
			}
			if strings.Contains(got, "manydb_new") {
				t.Errorf("a name is left over\n%s", got)
			}
		})
	}

	// what cannot be taken back is named
	setup(t)
	err := s.Apply(ctx, []db.Statement{{Text: "ALTER TABLE " + q(f) + " DROP FOREIGN KEY k_" + f, Undo: "ALTER TABLE " + q(f) + " ADD CONSTRAINT k_" + f + " FOREIGN KEY (pid) REFERENCES " + q(o) + " (id)"}, {Text: "ALTER TABLE nope ADD x int"}})
	if errors.Is(err, nil) || !strings.Contains(err.Error(), "1 of 2 statements were already applied and stay applied; to undo them, run:\nALTER TABLE "+q(f)+" ADD CONSTRAINT") {
		t.Errorf("%v", err)
	}

	// so is what is done for good, at its place among the lines of db.KeepZero, and a change before it is not taken back
	setup(t)
	st := []db.Statement{{Text: "ALTER TABLE " + q(f) + " COMMENT 'a'", Undo: "ALTER TABLE " + q(f) + " COMMENT 'wrong'"}, {Text: db.KeepZero}, {Text: "ALTER TABLE " + q(f) + " COMMENT 'b'"}, {Text: db.KeepZeroEnd},
		{Text: "ALTER TABLE " + q(p) + " COMMENT 'c'", Undo: "ALTER TABLE " + q(p) + " COMMENT 'back'"}, {Text: "ALTER TABLE " + q(o) + " COMMENT 'd'", Undo: "ALTER TABLE nope COMMENT ''"}, {Text: "ALTER TABLE nope ADD x int"}}
	err = s.Apply(ctx, st)
	if err == nil || !strings.Contains(err.Error(), "statement 7 (") || !strings.Contains(err.Error(), "3 of 5 statements were already applied and stay applied; 1 more taken back; to undo them, run:\nALTER TABLE nope COMMENT ''") || !maps.Equal(db.Done(err), map[int]bool{0: true, 2: true, 5: true}) {
		t.Errorf("%v %v", db.Done(err), err)
	}
	for name, want := range map[string]string{f: "COMMENT='b'", p: "COMMENT='back'", o: "COMMENT='d'"} {
		if got := created(name); !strings.Contains(got, want) {
			t.Errorf("no %s in\n%s", want, got)
		}
	}
}

// sortKeys takes out what putting a key back may change: the order of the keys, and the index the server makes for one.
func sortKeys(ddl string) string {
	lines := strings.Split(regexp.MustCompile("(?m)^  KEY `up_.*\n").ReplaceAllString(ddl, ""), "\n")
	for i := range lines {
		for j := i + 1; j < len(lines); j++ {
			if a, b := strings.TrimSuffix(lines[i], ","), strings.TrimSuffix(lines[j], ","); b < a {
				lines[i], lines[j] = b, a
			} else {
				lines[i], lines[j] = a, b
			}
		}
	}
	return strings.Join(lines, "\n")
}
