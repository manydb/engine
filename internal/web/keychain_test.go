package web

import (
	"testing"

	"github.com/zalando/go-keyring"

	"manydb/internal/config"
)

func TestPutConnsStoresInTheKeychain(t *testing.T) {
	keyring.MockInit()
	e := newEnv(t, "")
	c := map[string]any{"Name": "c1", "Driver": "postgres", "Host": "h", "Password": "s3cret", "Keychain": config.KeychainNew}
	if code, out := e.call("PUT", "/api/connections", []any{c}, "tok"); code != 200 && code != 204 {
		t.Fatalf("%d %v", code, out)
	}
	saved, err := config.LoadConnections(e.s.o.ConnPath)
	if err != nil || len(saved) != 1 || saved[0].Password != "" || saved[0].Keychain == "" || e.s.o.Conns[0].Password != "" {
		t.Fatalf("%+v %v", saved, err)
	}
	if pw, err := saved[0].ResolvePassword(t.Context()); err != nil || pw != "s3cret" {
		t.Fatalf("%q %v", pw, err)
	}
	// turning it off without a password is refused; so is naming an entry no saved connection has
	c = map[string]any{"Name": "c1", "Driver": "postgres", "Host": "h"}
	if code, _ := e.call("PUT", "/api/connections", []any{c}, "tok"); code != 400 {
		t.Errorf("the password would be lost: %d", code)
	}
	c["Keychain"] = "somebody else"
	if code, _ := e.call("PUT", "/api/connections", []any{c}, "tok"); code != 400 {
		t.Errorf("put: %d", code)
	}
	if code, _ := e.call("POST", "/api/connections/test", c, "tok"); code != 400 {
		t.Errorf("test: %d", code)
	}
}
