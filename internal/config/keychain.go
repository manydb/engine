package config

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/zalando/go-keyring"
)

// A connection with Keychain set keeps its database and SSH passwords in the operating system's secret store
// (macOS Keychain, Windows Credential Manager, the Secret Service on Linux) and only the entry's name in
// connections.toml. The name does not follow the connection's, so a rename needs no move.

const (
	keychainService = "manydb connections"
	// KeychainNew as a connection's Keychain asks StashSecrets for a new entry.
	KeychainNew = "new"
)

type keychainEntry struct {
	Password    string `json:"password,omitempty"`
	SSHPassword string `json:"ssh_password,omitempty"`
}

func readKeychain(ctx context.Context, c Connection) (keychainEntry, error) {
	var e keychainEntry
	s, err := keychainGet(ctx, keychainService, c.Keychain)
	if errors.Is(err, keyring.ErrNotFound) {
		return e, fmt.Errorf("the password of %q is not in this machine's keychain: edit the connection and type it again", c.Name)
	}
	if err != nil {
		return e, fmt.Errorf("keychain for %q: %w", c.Name, err)
	}
	if err := json.Unmarshal([]byte(s), &e); err != nil {
		return e, fmt.Errorf("the keychain entry of %q is not one manydb wrote", c.Name)
	}
	return e, nil
}

// keychainGet reads one entry. The store may show an unlock prompt: the caller's deadline still holds.
func keychainGet(ctx context.Context, service, entry string) (string, error) {
	type result struct {
		s   string
		err error
	}
	ch := make(chan result, 1)
	go func() {
		s, err := keyring.Get(service, entry)
		ch <- result{s, err}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case r := <-ch:
		return r.s, r.err
	}
}

func (c Connection) inKeychain() bool { return c.Keychain != "" && c.Keychain != KeychainNew }

// WithSecrets returns c with the passwords its keychain entry holds; one typed over them wins.
func (c Connection) WithSecrets(ctx context.Context) (Connection, error) {
	if !c.inKeychain() || c.Password != "" && (c.SSH == nil || c.SSH.Password != "") {
		return c, nil
	}
	e, err := readKeychain(ctx, c)
	if err != nil {
		return c, err
	}
	if c.Password == "" {
		c.Password = e.Password
	}
	if c.SSH != nil && c.SSH.Password == "" {
		s := *c.SSH
		s.Password = e.SSHPassword
		c.SSH = &s
	}
	return c, nil
}

// StashSecrets moves the passwords typed into connections that use the keychain out of conns and into it. Call it
// before SaveConnections. An empty password means "unchanged". An entry another connection shares (a duplicate) is
// left to that one. On an error conns is unchanged, so nothing is saved without its password.
func StashSecrets(conns []Connection) error {
	out := slices.Clone(conns)
	for i := range out {
		c := &out[i]
		if c.Keychain == "" || c.Source != "" {
			continue
		}
		ask := c.Password == PasswordAsk // a marker, not a secret: it stays in the file
		typed := keychainEntry{Password: c.Password}
		if ask {
			typed.Password = ""
		}
		if c.SSH != nil {
			typed.SSHPassword = c.SSH.Password
		}
		if typed == (keychainEntry{}) {
			if c.Keychain == KeychainNew {
				c.Keychain = ""
			}
			continue
		}
		if c.inKeychain() && (typed.Password == "" || typed.SSHPassword == "") { // keep the half that was not typed
			if old, err := readKeychain(context.Background(), *c); err == nil {
				if typed.Password == "" && !ask {
					typed.Password = old.Password
				}
				if typed.SSHPassword == "" {
					typed.SSHPassword = old.SSHPassword
				}
			}
		}
		shared := slices.ContainsFunc(out[:i], func(o Connection) bool { return o.Keychain == c.Keychain }) ||
			slices.ContainsFunc(out[i+1:], func(o Connection) bool { return o.Keychain == c.Keychain })
		if !c.inKeychain() || shared {
			id := make([]byte, 6)
			if _, err := rand.Read(id); err != nil {
				return err
			}
			c.Keychain = c.Name + " " + hex.EncodeToString(id)
		}
		b, err := json.Marshal(typed)
		if err != nil {
			return err
		}
		if err := keyring.Set(keychainService, c.Keychain, string(b)); err != nil {
			return fmt.Errorf("the password of %q could not be saved in the keychain (nothing was saved; turn the keychain off for it, or use password_cmd): %w", c.Name, err)
		}
		if !ask {
			c.Password = ""
		}
		if c.SSH != nil {
			s := *c.SSH
			s.Password = ""
			c.SSH = &s
		}
	}
	copy(conns, out)
	return nil
}

// LeavesKeychain refuses an edit that would drop the only copy of a stored password: the keychain is turned off
// and nothing says where the password comes from now.
func LeavesKeychain(old, c Connection) error {
	if !old.inKeychain() || c.Keychain != "" || c.Password != "" || c.PasswordCmd != "" {
		return nil
	}
	if e, err := readKeychain(context.Background(), old); err != nil || e.Password == "" {
		return nil
	}
	return fmt.Errorf("%q: type the password again to take it out of the keychain, or enter ask to be asked each time", c.Name)
}

// dropKeychain deletes the entries of before that nothing in after uses any more: a deleted connection, or one
// that left the keychain. It is best effort; what is left behind is an unused entry.
func dropKeychain(before, after []Connection) {
	for _, o := range before {
		if o.inKeychain() && !slices.ContainsFunc(after, func(c Connection) bool { return c.Keychain == o.Keychain }) {
			_ = keyring.Delete(keychainService, o.Keychain)
		}
	}
}
