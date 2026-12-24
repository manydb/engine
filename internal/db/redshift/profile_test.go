package redshift

import (
	"slices"
	"testing"

	"manydb/internal/db"
)

func TestAdjust(t *testing.T) {
	c := db.Capabilities{Triggers: true, MatViews: true, Indexes: true, ProcessList: true, Dialect: "postgres"}
	adjust(&c)
	if c.Triggers || c.MatViews || c.Indexes || c.ProcessList || c.Dialect != "postgres" || c.ExplainMode() != "text" {
		t.Errorf("%+v", c)
	}
	if d, err := db.Lookup("redshift"); err != nil || d.Name() != "redshift" {
		t.Errorf("%v", err)
	}
}

// The offered types are the ones in Redshift's documentation, not PostgreSQL's (no server was at hand: read, not run).
func TestTypes(t *testing.T) {
	c := db.Capabilities{Dialect: "postgres"}
	adjust(&c)
	for _, ty := range []string{"serial", "bigserial", "text", "money", "interval", "uuid", "json", "jsonb", "bytea", "inet", "cidr", "macaddr", "xml"} {
		if slices.Contains(c.Types, ty) {
			t.Errorf("%s is offered", ty)
		}
	}
	for _, ty := range []string{"super", "varbyte", "geometry", "timestamptz"} {
		if !slices.Contains(c.Types, ty) {
			t.Errorf("%s is missing", ty)
		}
	}
	if c.Types[0] != "bigint" { // the type of a new table's id
		t.Errorf("first is %s", c.Types[0])
	}
	for _, ty := range c.Types {
		if err := db.CheckType("postgres", ty); err != nil {
			t.Error(err)
		}
	}
}
