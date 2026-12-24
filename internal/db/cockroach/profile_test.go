package cockroach

import (
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

func TestAdjust(t *testing.T) {
	c := db.Capabilities{Triggers: true, MatViews: true, Indexes: true, ProcessList: true, Users: true, Dialect: "postgres"}
	adjust(&c)
	if !c.Triggers || !c.MatViews || !c.Indexes || !c.ProcessList || !c.Users || !c.ReorderColumns || !c.MoveRebuilds || c.Dialect != "postgres" || c.ExplainMode() != "cockroach" {
		t.Errorf("%+v", c)
	}
	if d, err := db.Lookup(config.Cockroach); err != nil || d.Name() != config.Cockroach {
		t.Errorf("%v", err)
	}
	if config.DefaultPort(config.Cockroach) != 26257 {
		t.Error("default port")
	}
	c2, err := config.ParseURL("cockroachdb://u:p@h/db?sslmode=verify-full")
	if err != nil || c2.Driver != config.Cockroach || c2.Port != 0 || c2.SSLMode != "verify-full" {
		t.Fatalf("%+v %v", c2, err)
	}
	if back, err := config.ParseURL(c2.FormatURL()); err != nil || back.Driver != config.Cockroach || back.Database != "db" || back.Password != "p" {
		t.Errorf("round trip %+v %v", back, err)
	}
}
