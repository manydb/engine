package mysql

import (
	"errors"
	"strings"
	"testing"

	"manydb/internal/db"
)

func TestGeneratedColumnsAndKeyParts(t *testing.T) {
	const expr = "GENERATED ALWAYS AS ((concat(`a`,'\\') VIRTUAL (') + 1)) "
	for extra, want := range map[string]string{expr + "STORED COMMENT 'x VIRTUAL'": "STORED", expr + "VIRTUAL": "VIRTUAL", "auto_increment": "", "": ""} {
		if got := generated(db.Column{Extra: extra}); got != want {
			t.Errorf("%s: %q", extra, got)
		}
	}
	table := func(extra string, key ...string) *db.TableDef {
		return &db.TableDef{Name: "t", Exact: true, PrimaryKey: []string{"id"}, Columns: []db.Column{{Name: "id", OrigName: "id", Type: "varchar(9)"}, {Name: "b", OrigName: "b", Type: "int", Extra: extra}},
			Indexes: []db.Index{{Name: "PRIMARY", Primary: true, Unique: true, Columns: key}, {Name: "k", Columns: []string{"b DESC"}}}}
	}
	st, err := planTable(table(expr+"STORED", "id(3)"), table(expr+"VIRTUAL", "id(4)"), true)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"DROP INDEX `k`", "DROP COLUMN `b`,\n  ADD COLUMN `b` int " + expr + "VIRTUAL NOT NULL AFTER `id`", "ADD INDEX `k` (`b` DESC)", "DROP PRIMARY KEY,\n  ADD PRIMARY KEY (`id`(4))"} {
		if !strings.Contains(st[0].Text, want) {
			t.Errorf("no %s in\n%s", want, st[0].Text)
		}
	}
	var left db.LeftOut
	to := table(expr+"VIRTUAL", "id(3)")
	if _, err := planTable(table("", "id(3)"), to, true); !errors.As(err, &left) || left[0].Part != "column b" {
		t.Fatal(err)
	}
	to.Keep = map[string]bool{"column b": true}
	if st, err := planTable(table("", "id(3)"), to, true); err != nil || len(st) > 0 {
		t.Errorf("%v %v", st, err)
	}
	// a form sends the names of the key only
	form := table("", "id(3)")
	form.Exact, form.PrimaryKey = false, []string{"id", "b"}
	if st, err := planTable(table("", "id(3)"), form, true); err != nil || !strings.Contains(st[0].Text, "ADD PRIMARY KEY (`id`(3), `b`)") {
		t.Errorf("%v %v", st, err)
	}
}
