package db

import (
	"context"
	"testing"
)

type systemFake struct {
	schemasFake
	off bool
}

func (f *systemFake) Caps() Capabilities {
	c := f.schemasFake.Caps()
	c.Schemas = !f.off
	return c
}
func (*systemFake) SystemSchemas(context.Context) ([]string, error) {
	return []string{"pg_catalog"}, nil
}

func TestSystemSchemas(t *testing.T) {
	if got, err := SystemSchemas(t.Context(), &systemFake{}); err != nil || len(got) != 1 {
		t.Errorf("%v %v", got, err)
	}
	for _, s := range []Session{&schemasFake{}, &systemFake{off: true}} { // no such list, no schemas at all (Vertica wraps the PostgreSQL session)
		if got, err := SystemSchemas(t.Context(), s); err != nil || got != nil {
			t.Errorf("%v %v", got, err)
		}
	}
	for schema, want := range map[string]bool{"pg_catalog": true, "information_schema": true, "crdb_internal": true, "pg_extension": true, "public": false, "": false, "pg_temp_3": false, "page": false} {
		if SystemTables("postgres", schema) != want {
			t.Errorf("%q: %v", schema, !want)
		}
	}
	if SystemTables("mysql", "information_schema") {
		t.Error("MySQL's own tables follow the server's rights")
	}
}
