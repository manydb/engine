package mariadb

import (
	"context"
	"strings"
	"testing"

	"manydb/internal/db"
)

// A changed column keeps its own CHECK and its reference system, also under a new name.
func TestIntegrationChangeKeepsCheckAndSRID(t *testing.T) {
	s := open(t)
	name := temp(t, s, "TABLE")
	exec(t, s, "CREATE TABLE "+q(name)+" (id int primary key, n int not null comment 'x' check (n > 0 and 'n' <> '`n`'), g point ref_system_id=4326 not null, j json)")
	r := ref(name)
	cols, err := s.Columns(context.Background(), r)
	if err != nil {
		t.Fatal(err)
	}
	old := &db.TableDef{Name: name, Columns: cols}
	nw := &db.TableDef{Name: name, Columns: append([]db.Column(nil), cols...)}
	nw.Columns[1].Name, nw.Columns[2].Name, nw.Columns[3].Name = "n2", "g2", "j2"
	plan, err := s.PlanTable(old, nw)
	if err != nil {
		t.Fatal(err)
	}
	for _, st := range plan {
		exec(t, s, st.Text)
	}
	ddl := exec(t, s, "SHOW CREATE TABLE "+q(name)).Rows[0][1].(string)
	for _, want := range []string{"CHECK (`n2` > 0 and 'n' <> '`n`')", "json_valid(`j2`)"} {
		if strings.Count(ddl, want) != 1 {
			t.Errorf("want %s once in %s", want, ddl)
		}
	}
	if got := exec(t, s, "SELECT SRID FROM information_schema.geometry_columns WHERE G_TABLE_NAME = '"+name+"'").Rows; len(got) != 1 || db.FormatValue(got[0][0]) != "4326" {
		t.Errorf("srid: %v", got)
	}
}
