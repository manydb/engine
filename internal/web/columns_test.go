package web

import (
	"context"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/ui"
)

type alteredFake struct {
	*fakeSess
	col string
}

func (f *alteredFake) Columns(context.Context, db.ObjRef) ([]db.Column, error) {
	return []db.Column{{Name: "id", Type: "int", PK: true}, {Name: f.col, Type: "text"}}, nil
}

// A column renamed by another client shows when the table is opened or reloaded, not only after a reconnect.
func TestColumnsAreReadAgain(t *testing.T) {
	e := newEnv(t, "")
	f := &alteredFake{fakeSess: e.fake, col: "before"}
	e.s.o.Connect = func(context.Context, config.Connection) (*ui.Opened, error) { return &ui.Opened{Sess: f}, nil }
	id := e.open()
	for _, want := range []string{"before", "after"} {
		f.col = want
		code, _ := e.call("GET", "/api/sessions/"+id+"/object/columns?name=t1&kind=table", nil, "tok")
		cols, _ := e.s.sessions[id].columns(context.Background(), db.ObjRef{Name: "t1", Kind: db.KindTable}) // what /rows and /plan use next
		if code != 200 || cols[1].Name != want {
			t.Errorf("%d: column %q, want %q", code, cols[1].Name, want)
		}
	}
}
