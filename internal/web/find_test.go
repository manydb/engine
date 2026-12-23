package web

import (
	"context"
	"errors"
	"testing"

	"manydb/internal/db"
)

func (f *fakeSess) ObjectTotal(context.Context) (int64, error) { return 12, nil }
func (f *fakeSess) FindObjects(_ context.Context, text string, limit int) (db.FoundObjects, error) {
	if text == "fail" {
		return db.FoundObjects{}, errors.New("NOPERM")
	}
	return db.FoundObjects{Objects: []db.Object{{ObjRef: db.ObjRef{Name: text, Kind: db.KindTable}}}, More: limit == 1000}, nil
}

func TestFindObjects(t *testing.T) {
	e := newEnv(t, "silent")
	id := e.open()
	for _, p := range []string{"find?text=a", "total"} {
		if code, _ := e.call("GET", "/api/sessions/"+id+"/objects/"+p, nil, "tok"); code != 400 {
			t.Errorf("%s of an engine that lists everything: %d", p, code)
		}
	}
	e.fake.capsFn = func() db.Capabilities { return db.Capabilities{Dialect: "redis", Editor: "redis", ObjectLimit: 10} }
	if out := e.ok("GET", "/api/sessions/"+id+"/objects/total", nil); out["total"] != 12.0 {
		t.Errorf("total %v", out)
	}
	out := e.ok("GET", "/api/sessions/"+id+"/objects/find?text=a%20%2A&limit=99999", nil)
	if l := out["Objects"].([]any); len(l) != 1 || l[0].(map[string]any)["Name"] != "a *" || out["More"] != true { // at most 1000
		t.Errorf("found %v", out)
	}
	if code, out := e.call("GET", "/api/sessions/"+id+"/objects/find?text=fail", nil, "tok"); code < 400 {
		t.Errorf("a failed search: %d %v", code, out)
	}
}
