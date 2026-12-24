package db

import (
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"manydb/internal/config"
)

func TestSSHConfigJump(t *testing.T) {
	f := filepath.Join(t.TempDir(), "config")
	os.WriteFile(f, []byte("Host other\n  ProxyJump nope\nHost *.internal !skip.internal\n  ProxyJump=me@bastion:2222\nHost *\n  ProxyJump late\n"), 0o600)
	for host, want := range map[string]string{"db.internal": "me@bastion:2222", "skip.internal": "late", "other": "nope", "x": "late"} {
		if got := sshConfigJump(f, host); got != want {
			t.Errorf("%s: %q want %q", host, got, want)
		}
	}
	if u, h, p := splitJump("me@bastion:2222"); u != "me" || h != "bastion" || p != 2222 {
		t.Errorf("%q %q %d", u, h, p)
	}
	if u, h, p := splitJump("bastion"); u != "" || h != "bastion" || p != 0 {
		t.Errorf("%q %q %d", u, h, p)
	}
}

func TestSSHConfigGetFirstMatchWins(t *testing.T) {
	f := filepath.Join(t.TempDir(), "config")
	os.WriteFile(f, []byte("Host bastion\n  User ubuntu\n  Port 2222\n  IdentityFile \"~/.ssh/b\"\nHost *\n  User other\n  HostName x\n"), 0o600)
	got := sshConfigGet(f, "bastion", "user", "port", "identityfile", "hostname", "proxyjump")
	want := map[string]string{"user": "ubuntu", "port": "2222", "identityfile": "~/.ssh/b", "hostname": "x"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%v want %v", got, want)
	}
}

func TestHandshakeDeadlineAndHopNeverGetsTargetPassword(t *testing.T) {
	home := t.TempDir()
	os.MkdirAll(filepath.Join(home, ".ssh"), 0o700)
	os.WriteFile(filepath.Join(home, ".ssh", "known_hosts"), nil, 0o600)
	t.Setenv("HOME", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() { // accepts and says nothing: no SSH banner
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer c.Close()
		}
	}()
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.Atoi(port)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := OpenTunnel(ctx, &config.SSH{Host: host, Port: p, User: "u", Password: "x"}); err == nil || time.Since(start) > 5*time.Second {
		t.Errorf("silent server: err=%v after %v", err, time.Since(start))
	}
	// the hop has no key or agent: the target's password must not be offered to it
	_, err = OpenTunnel(context.Background(), &config.SSH{Host: "target", User: "u", Password: "x", ProxyJump: ln.Addr().String()})
	if err == nil || !strings.Contains(err.Error(), "no key") {
		t.Errorf("hop err = %v", err)
	}
}

// A server with several host keys shows the one known_hosts has, whatever the library would ask for first.
func TestTunnelAsksForTheKnownHostKey(t *testing.T) {
	_, edKey, _ := ed25519.GenerateKey(rand.Reader)
	ecKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	rsaKey, _ := rsa.GenerateKey(rand.Reader, 2048)
	cfg := &ssh.ServerConfig{PasswordCallback: func(ssh.ConnMetadata, []byte) (*ssh.Permissions, error) { return nil, nil }}
	var keys []ssh.Signer
	for _, k := range []any{edKey, ecKey, rsaKey} {
		s, err := ssh.NewSignerFromKey(k)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, s)
		cfg.AddHostKey(s)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				if _, chans, reqs, err := ssh.NewServerConn(c, cfg); err == nil {
					go ssh.DiscardRequests(reqs)
					for ch := range chans {
						ch.Reject(ssh.Prohibited, "")
					}
				}
			}()
		}
	}()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SSH_AUTH_SOCK", "")
	os.MkdirAll(filepath.Join(home, ".ssh"), 0o700)
	known := filepath.Join(home, ".ssh", "known_hosts")
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	p, _ := strconv.Atoi(port)
	open := func(k ssh.PublicKey) error {
		os.WriteFile(known, []byte(knownhosts.Line([]string{knownhosts.Normalize(ln.Addr().String())}, k)+"\n"), 0o600)
		tun, err := OpenTunnel(context.Background(), &config.SSH{Host: host, Port: p, User: "u", Password: "x"})
		if err == nil {
			tun.Close()
		}
		return err
	}
	for _, k := range keys {
		if err := open(k.PublicKey()); err != nil {
			t.Errorf("only %s is known: %v", k.PublicKey().Type(), err)
		}
	}
	// an unknown host is named with the port that known_hosts is searched for, and so is the command that adds it
	os.WriteFile(known, nil, 0o600)
	_, err = OpenTunnel(context.Background(), &config.SSH{Host: host, Port: p, User: "u", Password: "x"})
	if want := "ssh: [127.0.0.1]:" + port + " is not in ~/.ssh/known_hosts; run `ssh -p " + port + " u@127.0.0.1` once to trust it"; err == nil || err.Error() != want {
		t.Errorf("an unknown host: %v, want %s", err, want)
	}
	// a key that really changed still fails
	_, other, _ := ed25519.GenerateKey(rand.Reader)
	s, _ := ssh.NewSignerFromKey(other)
	if err := open(s.PublicKey()); err == nil || !strings.Contains(err.Error(), "mismatch") {
		t.Errorf("a changed key: %v", err)
	}
	// a host known by the authority that signs its keys still asks for a certificate first
	os.WriteFile(known, []byte("@cert-authority "+knownhosts.Line([]string{"*"}, keys[0].PublicKey())+"\n"), 0o600)
	check, err := knownhosts.New(known)
	if err != nil {
		t.Fatal(err)
	}
	if a := knownHostAlgos(check, "h:22"); len(a) == 0 || !strings.Contains(a[0], "-cert-") {
		t.Errorf("%v", a)
	}
}

func TestTrustCommand(t *testing.T) {
	for want, c := range map[string]config.SSH{
		"ssh u@h":                        {Host: "h", User: "u"},
		"ssh -p 2222 u@h":                {Host: "h", User: "u", Port: 2222},
		"ssh -J me@b:2200,c u@h":         {Host: "h", User: "u", Port: 22, ProxyJump: "me@b:2200,c"},
		"ssh -p 2222 -J b h":             {Host: "h", Port: 2222, ProxyJump: "b"},
		"ssh -p 2222 u@bastion.internal": {Host: "bastion.internal", User: "u", Port: 2222, ProxyJump: "none"},
	} {
		port := c.Port
		if port == 0 {
			port = 22
		}
		if got := trustCommand(&c, port); got != want {
			t.Errorf("%s, want %s", got, want)
		}
	}
}
