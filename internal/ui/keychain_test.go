package ui

import (
	"os"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

func TestConnectionFormSavesInTheKeychain(t *testing.T) {
	keyring.MockInit()
	h := newHarness(t, nil)
	h.a.welcome.form(h.a.d.Conns[0], 0)
	setField(t, h, "password", "s3cret")
	setField(t, h, "keychain", "true")
	h.press("enter")
	c := h.a.d.Conns[0]
	if c.Keychain == "" || c.Password != "" {
		t.Fatalf("%+v\n%s", c, h.screen())
	}
	if b, _ := os.ReadFile(h.a.d.ConnPath); strings.Contains(string(b), "s3cret") {
		t.Fatalf("the password is in the file:\n%s", b)
	}
	if pw, err := c.ResolvePassword(t.Context()); err != nil || pw != "s3cret" {
		t.Fatalf("%q %v", pw, err)
	}
	// an edit that leaves the password alone keeps it
	h.a.welcome.form(c, 0)
	setField(t, h, "encoding", "latin1")
	h.press("enter")
	if got := h.a.d.Conns[0]; got.Encoding != "latin1" || got.Keychain != c.Keychain {
		t.Fatalf("%+v", got)
	}
	if _, err := c.ResolvePassword(t.Context()); err != nil {
		t.Fatal(err)
	}
	// turning it off would lose the password
	h.a.welcome.form(h.a.d.Conns[0], 0)
	setField(t, h, "keychain", "false")
	h.press("enter")
	h.want("type the password again")
	if h.a.d.Conns[0].Keychain == "" {
		t.Error("the entry was dropped")
	}
}
