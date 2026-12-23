package mysql

import (
	"strings"
	"testing"

	"manydb/internal/db"
)

func TestRenameIn(t *testing.T) {
	for in, want := range map[string]string{
		"CHECK (`a` > 0)": "CHECK (`b` > 0)",
		"COMMENT 'it''s `a` \\' `a`' CHECK (`a` <> '`a`')": "COMMENT 'it''s `a` \\' `a`' CHECK (`b` <> '`a`')",
		"CHECK (`aa` > `a`)": "CHECK (`aa` > `b`)",
	} {
		if got := renameIn(in, "a", "b"); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}

// MariaDB does not take a dropped column out of a unique key with others, MySQL does.
func TestDropColumnOfUniqueKey(t *testing.T) {
	old := &db.TableDef{Name: "t", Columns: []db.Column{{Name: "a", OrigName: "a", Type: "int"}, {Name: "b", OrigName: "b", Type: "int"}}, Indexes: []db.Index{{Name: "u", Unique: true, Columns: []string{"a", "b"}}}}
	nw := *old
	nw.Columns = old.Columns[1:]
	if _, err := (&session{maria: true}).PlanTable(old, &nw); err == nil || !strings.Contains(err.Error(), "unique key `u` names a column you drop") {
		t.Errorf("mariadb: %v", err)
	}
	if st, err := (&session{}).PlanTable(old, &nw); err != nil || !strings.Contains(st[0].Text, "is left on (b) alone") {
		t.Errorf("mysql: %v %v", st, err)
	}
	nw.Indexes = nil
	if _, err := (&session{maria: true}).PlanTable(old, &nw); err != nil {
		t.Errorf("mariadb, key dropped too: %v", err)
	}
}
