package mssql

import (
	"fmt"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

// #473: a MERGE needs its ;, which db.Split takes off.
func TestIntegrationMerge(t *testing.T) {
	s := open(t, nil)
	if _, err := s.Exec(ctx, "CREATE TABLE mg (i int, v int)", 0); err != nil {
		t.Fatal(err)
	}
	pinned, err := s.(db.Pinner).Pin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pinned.Close()
	merge := func(i int) string {
		return fmt.Sprintf("MERGE mg USING (SELECT %d AS i UNION SELECT %d) s ON mg.i = s.i WHEN MATCHED THEN UPDATE SET v = 1 WHEN NOT MATCHED THEN INSERT VALUES (s.i, 0)", i, i+1)
	}
	for i, script := range []string{
		merge(1) + ";",
		merge(3) + " -- note",
		"IF 1 = 1 BEGIN " + merge(5) + "; END",
		"DECLARE @n int = 1; " + merge(7) + " OPTION (MAXDOP 1); SELECT @n;",
		merge(9) + " OUTPUT inserted.i;",
		"CREATE PROCEDURE mgp AS " + merge(11) + ";\nGO\nEXEC mgp",
	} {
		for _, on := range []db.Session{s, pinned} {
			if i == 5 && on == pinned {
				continue
			}
			for _, st := range db.Split("mssql", script) {
				r, err := on.Exec(ctx, st.Text, 0)
				if err != nil {
					t.Errorf("%s: %v", st.Text, err)
				} else if i < 2 && r.Affected != 2 || i == 4 && len(r.Rows) != 2 {
					t.Errorf("%s: %d changed, rows %v", st.Text, r.Affected, r.Rows)
				}
			}
		}
	}
	if err := s.Apply(ctx, []db.Statement{{Text: merge(13)}, {Text: merge(15)}}); err != nil {
		t.Error(err)
	}
	r, err := s.Exec(ctx, "SELECT COUNT(*), SUM(v) FROM mg", 0)
	if err != nil || fmt.Sprint(r.Rows) != "[[16 10]]" {
		t.Errorf("after all: %v %v", r, err)
	}
	ro := open(t, func(c *config.Connection) { c.ReadOnly = true })
	if _, err := ro.Exec(ctx, merge(1), 0); err == nil {
		t.Error("a read-only connection ran a MERGE")
	}
}
