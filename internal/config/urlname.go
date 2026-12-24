package config

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

// ParseArg is ParseTarget for the argument of the command line, whose connection is not saved. Its tabs, history and the
// rest of what is remembered are stored under its name, so without a name= it is called after all that tells two places
// apart (see PlaceName), not host/database. short is what ParseTarget calls it, "" when the URL has a name=.
func ParseArg(text string) (c Connection, short string, err error) {
	if c, err = ParseTarget(text); err != nil {
		return c, "", err
	}
	if u, err := url.Parse(text); err == nil && strings.Contains(text, "://") && u.Query().Get("name") != "" {
		return c, "", nil
	}
	short, c.Name = c.Name, c.PlaceName()
	return c, short, nil
}

// PlaceName says where the connection leads: engine, user, host, port and database, and the SSH host when it goes through
// one; the port only when it is not the engine's own. A database file has its folder. Never a password or a token.
func (c Connection) PlaceName() string {
	if FileBased(c.Driver) {
		return shortName(fileName(c.Database))
	}
	scheme := c.Driver
	if scheme == Postgres {
		scheme = "postgresql"
	}
	host, port := c.Host, c.Port
	if s, h, p, err := SplitEndpointHost(c.Host); HTTPEndpoint(c.Driver) && err == nil {
		if host = h; s != "" {
			scheme += "+" + s
		}
		if n, err := strconv.Atoi(p); err == nil && port == 0 {
			port = n
		}
	}
	at := host
	if port != 0 && port != c.ownPort() {
		at = net.JoinHostPort(host, strconv.Itoa(port))
	} else if strings.Contains(host, ":") {
		at = "[" + host + "]"
	}
	user := c.User
	switch c.Driver {
	case LibSQL, Turso, D1: // they have a token and no user: one in its place is a token that was put there
		user = ""
	case Redis: // redis://secret@host: a password without its colon
		if c.Password == "" {
			user = ""
		}
	}
	if user != "" {
		at = user + "@" + at
	}
	name := scheme + "://" + at
	if c.Database != "" {
		name += "/" + c.Database
	}
	if c.SSH != nil && c.SSH.Host != "" {
		name += " via " + c.SSH.Host
		if c.SSH.Port != 0 && c.SSH.Port != 22 {
			name += fmt.Sprintf(":%d", c.SSH.Port)
		}
	}
	return shortName(name)
}

// ownPort is the port of the engine when the connection names none.
func (c Connection) ownPort() int { c.Port = 0; return c.EffectivePort() }

// OnOwnPort reports whether the connection leads to the port the engine has by itself, on the host as this machine sees it.
func (c Connection) OnOwnPort() bool {
	_, _, port, _ := SplitEndpointHost(c.Host)
	return port == "" && c.EffectivePort() == c.ownPort() && (c.SSH == nil || c.SSH.Host == "")
}

// fileName is a database file as the lists show it: "shop.db (~/work)".
func fileName(path string) string {
	if path == "" || strings.HasPrefix(path, ":") { // :memory:
		return filepath.Base(path)
	}
	home, _ := os.UserHomeDir()
	if rest, ok := strings.CutPrefix(path, "~/"); ok && home != "" {
		path = filepath.Join(home, rest)
	}
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	dir := filepath.Dir(path)
	if rel, err := filepath.Rel(home, dir); err == nil && home != "" && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		dir = filepath.Join("~", rel)
	}
	return filepath.Base(path) + " (" + dir + ")"
}

// shortName cuts a name that would be too long for the file its history is kept in (every special character takes three
// bytes there); a sum of the whole name keeps two of them apart.
func shortName(name string) string {
	const most = 160
	size, cut := 0, 0
	for i := 0; i < len(name); {
		_, w := utf8.DecodeRuneInString(name[i:])
		if w > 1 || unsafeInFile(name[i]) {
			size += 3 * w
		} else {
			size++
		}
		if i += w; size <= most {
			cut = i
		}
	}
	if size <= most {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	return name[:cut] + "-" + hex.EncodeToString(sum[:4])
}

func unsafeInFile(b byte) bool {
	return !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || strings.IndexByte("._-", b) >= 0)
}
