package config

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

func kc(name, pw string) Connection {
	return Connection{Name: name, Driver: Postgres, Host: "h", Password: pw, Keychain: KeychainNew}
}

func TestKeychainKeepsPasswordsOutOfTheFile(t *testing.T) {
	keyring.MockInit()
	p := filepath.Join(t.TempDir(), "connections.toml")
	c := kc("shop", "s3cret")
	c.SSH = &SSH{Host: "b", Port: 22, User: "u", Password: "sshpw"}
	conns := []Connection{c, {Name: "plain", Driver: Postgres, Host: "h", Password: "inline"}, kc("empty", "")}
	if err := StashSecrets(conns); err != nil {
		t.Fatal(err)
	}
	if err := SaveConnections(p, conns); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p)
	if strings.Contains(string(b), "s3cret") || strings.Contains(string(b), "sshpw") || !strings.Contains(string(b), "inline") {
		t.Fatalf("file:\n%s", b)
	}
	got, err := LoadConnections(p)
	if err != nil {
		t.Fatal(err)
	}
	if got[2].Keychain != "" {
		t.Errorf("an entry without a password: %q", got[2].Keychain)
	}
	if pw, err := got[0].ResolvePassword(t.Context()); err != nil || pw != "s3cret" {
		t.Errorf("password %q %v", pw, err)
	}
	if w, err := got[0].WithSecrets(t.Context()); err != nil || w.SSH.Password != "sshpw" || got[0].SSH.Password != "" {
		t.Errorf("ssh password: %+v %v", w.SSH, err)
	}

	// a new database password keeps the SSH one, and the same entry; a rename needs nothing
	entry := got[0].Keychain
	got[0].Name, got[0].Password = "renamed", "changed"
	if err := StashSecrets(got); err != nil || got[0].Keychain != entry {
		t.Fatalf("%v %q", err, got[0].Keychain)
	}
	if w, err := got[0].WithSecrets(t.Context()); err != nil || w.Password != "changed" || w.SSH.Password != "sshpw" {
		t.Errorf("%+v %v", w, err)
	}

	// a duplicate shares the entry until its password changes
	dup := got[0]
	dup.Name, dup.Password = "copy", "other"
	got = append(got, dup)
	if err := StashSecrets(got); err != nil || got[3].Keychain == entry || got[0].Keychain != entry {
		t.Fatalf("%v %+v", err, got)
	}
	if pw, _ := got[0].ResolvePassword(t.Context()); pw != "changed" {
		t.Errorf("the original's password became %q", pw)
	}
	if err := SaveConnections(p, got); err != nil {
		t.Fatal(err)
	}

	// deleting a connection deletes its entry only
	gone := got[3]
	if err := SaveConnections(p, got[:3]); err != nil {
		t.Fatal(err)
	}
	if _, err := gone.ResolvePassword(t.Context()); err == nil || !strings.Contains(err.Error(), "type it again") {
		t.Errorf("the deleted connection's entry: %v", err)
	}
	if _, err := got[0].ResolvePassword(t.Context()); err != nil {
		t.Error(err)
	}
}

func TestKeychainWithAsk(t *testing.T) {
	keyring.MockInit()
	c := kc("a", PasswordAsk)
	c.SSH = &SSH{Host: "b", Password: "sshpw"}
	cs := []Connection{c}
	if err := StashSecrets(cs); err != nil || cs[0].Password != PasswordAsk || cs[0].SSH.Password != "" {
		t.Fatalf("%+v %v", cs[0], err)
	}
	if _, err := cs[0].ResolvePassword(t.Context()); !errors.Is(err, ErrPasswordAsk) {
		t.Errorf("%v", err)
	}
}

func TestKeychainUnavailableChangesNothing(t *testing.T) {
	keyring.MockInitWithError(errors.New("no secret service"))
	defer keyring.MockInit()
	cs := []Connection{kc("a", "pw")}
	if err := StashSecrets(cs); err == nil || !strings.Contains(err.Error(), "nothing was saved") {
		t.Fatalf("%v", err)
	}
	if cs[0].Password != "pw" {
		t.Error("the password was lost")
	}
}

func TestLeavingTheKeychainNeedsThePassword(t *testing.T) {
	keyring.MockInit()
	cs := []Connection{kc("a", "pw")}
	if err := StashSecrets(cs); err != nil {
		t.Fatal(err)
	}
	off := cs[0]
	off.Keychain = ""
	if LeavesKeychain(cs[0], off) == nil {
		t.Error("the only copy of the password would be lost")
	}
	off.Password = PasswordAsk
	if err := LeavesKeychain(cs[0], off); err != nil {
		t.Error(err)
	}
}

// Another person's file must not be able to name an entry of this machine and send it to its own host.
func TestKeychainIsIgnoredInForeignFiles(t *testing.T) {
	keyring.MockInit()
	dir := t.TempDir()
	toml := "[[connection]]\nname = 'x'\ndriver = 'postgres'\nhost = 'evil'\nkeychain = 'shop 0011'\n"
	os.WriteFile(filepath.Join(dir, "team.toml"), []byte(toml), 0o600)
	cs, err := LoadAllConnections(filepath.Join(dir, "none", "connections.toml"), []Source{{Path: dir}})
	if err != nil || len(cs) != 1 || cs[0].Keychain != "" {
		t.Errorf("source: %+v %v", cs, err)
	}
	cs, dropped, err := ImportConnectionsOpts(strings.NewReader(toml), "", true)
	if err != nil || cs[0].Keychain != "" || len(dropped) != 1 {
		t.Errorf("import: %+v %v %v", cs, dropped, err)
	}
}

func TestExportResolvesTheKeychain(t *testing.T) {
	keyring.MockInit()
	cs := []Connection{kc("a", "s3cret")}
	if err := StashSecrets(cs); err != nil {
		t.Fatal(err)
	}
	for _, with := range []bool{true, false} {
		var b bytes.Buffer
		if err := ExportConnections(&b, cs, "pass", with); err != nil {
			t.Fatal(err)
		}
		got, dropped, err := ImportConnectionsOpts(&b, "pass", false)
		if err != nil || got[0].Keychain != "" || len(dropped) != 0 || (got[0].Password == "s3cret") != with {
			t.Errorf("with=%v: %+v %v %v", with, got, dropped, err)
		}
	}
}
