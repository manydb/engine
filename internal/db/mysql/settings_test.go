package mysql

import (
	"errors"
	"testing"

	"manydb/internal/db"
)

func TestTableSettingsPlan(t *testing.T) {
	table := func(engine string, is map[string]string, keep ...string) *db.TableDef {
		k := map[string]bool{}
		for _, x := range keep {
			k[x] = true
		}
		return &db.TableDef{Name: "t", Exact: true, Keep: k, Columns: []db.Column{{Name: "id", OrigName: "id", Type: "int"}}, Settings: &db.TableSettings{Engine: engine, Is: is}}
	}
	type m = map[string]string
	for _, c := range []struct {
		name, server string
		from, to     m
		want         []string // statements
		left         []string // parts
	}{
		{"comment and options", "mysql", m{"COMMENT": "a", "ROW_FORMAT": "FIXED"}, m{"COMMENT": `it's \ x`, "MAX_ROWS": "9"}, []string{"ALTER TABLE `t`\n  COMMENT 'it''s \\\\ x',\n  MAX_ROWS 9,\n  ROW_FORMAT DEFAULT /* this writes the whole table anew */"}, nil},
		{"rows at risk", "mysql", m{"ENGINE": "MEMORY"}, m{"ENGINE": "InnoDB", "COMMENT": "c"}, nil, []string{"ENGINE"}},
		{"an engine that the server lacks", "mysql", m{"ENGINE": "InnoDB"}, m{"ENGINE": "Aria"}, nil, []string{"ENGINE"}},
		{"unknown", "mysql", m{}, m{"ENCRYPTION": "Y"}, nil, []string{"ENCRYPTION"}},
		{"another block size", "mysql", m{"ROW_FORMAT": "COMPRESSED", "KEY_BLOCK_SIZE": "4"}, m{"ROW_FORMAT": "COMPRESSED", "KEY_BLOCK_SIZE": "8"},
			[]string{"ALTER TABLE `t`\n  KEY_BLOCK_SIZE 0,\n  ROW_FORMAT DEFAULT", "ALTER TABLE `t`\n  KEY_BLOCK_SIZE 8 /* this writes the whole table anew */,\n  ROW_FORMAT COMPRESSED /* this writes the whole table anew */"}, nil},
		{"pages", "mysql", m{"COMPRESSION": "ZLIB"}, m{"PAGE_COMPRESSED": "1"}, nil, []string{"PAGE_COMPRESSED"}},
		{"pages", "mysql", m{"COMPRESSION": "ZLIB"}, m{"COMMENT": "c"}, []string{"ALTER TABLE `t`\n  COMMENT 'c',\n  COMPRESSION '' /* only pages written from now on: OPTIMIZE TABLE writes the others */"}, nil},
		{"pages", "mariadb", m{"PAGE_COMPRESSION_LEVEL": "3", "PAGE_COMPRESSED": "1"}, m{"PAGE_COMPRESSED": "1"}, []string{"ALTER TABLE `t`\n  PAGE_COMPRESSION_LEVEL=DEFAULT /* this writes the whole table anew */"}, nil},
		{"another block size", "mariadb", m{"ROW_FORMAT": "COMPRESSED", "KEY_BLOCK_SIZE": "4"}, m{}, nil, []string{"KEY_BLOCK_SIZE", "ROW_FORMAT"}},
	} {
		sts, err := planTable(table(c.server, c.from), table(c.server, c.to), true)
		var left db.LeftOut
		if errors.As(err, &left); len(left) != len(c.left) || err != nil && left == nil || len(sts) != len(c.want) {
			t.Errorf("%s on %s: %v %v", c.name, c.server, sts, err)
			continue
		}
		for i, p := range left {
			if p.Part != c.left[i] {
				t.Errorf("%s: %q, want %q", c.name, p, c.left[i])
			}
		}
		for i, s := range sts {
			if s.Text != c.want[i] {
				t.Errorf("%s:\n%s\nwant\n%s", c.name, s.Text, c.want[i])
			}
		}
		if len(left) > 0 { // the rest is planned once they are kept
			if _, err := planTable(table(c.server, c.from, c.left...), table(c.server, c.to, c.left...), true); err != nil {
				t.Errorf("%s: %v", c.name, err)
			}
		}
	}
	if _, err := planTable(nil, table("mysql", m{"ENGINE": "FEDERATED"}), true); err == nil {
		t.Error("a table whose rows are elsewhere was made here")
	}
}
