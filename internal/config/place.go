package config

import (
	"crypto/sha256"
	"encoding/hex"
	"net/url"
	"strconv"
	"strings"
)

// placeOptions are the options that decide which server, account or project a connection reaches.
var placeOptions = []string{"account", "catalog", "credentials", "instance", "profile", "region"}

// Place is a short mark of where the connection leads: two connections with the same mark reach the same server, account
// or file. A tunnel counts, since the host is often localhost behind each one. The mark goes to the page, so no password or
// token goes into it.
// shortcut: aliases of ~/.ssh/config, DNS and a file replaced at the same path are not looked at.
func (c Connection) Place() string {
	p := []string{c.Driver, strings.ToLower(c.Host), strconv.Itoa(c.EffectivePort()), c.SocksProxy}
	if s := c.SSH; s != nil && s.Host != "" {
		port := s.Port
		if port == 0 {
			port = 22
		}
		p = append(p, "ssh", strings.ToLower(s.Host), strconv.Itoa(port), s.ProxyJump)
	}
	if FileBased(c.Driver) || c.Driver == BigQuery { // the file; the project
		p = append(p, "database", c.Database)
	}
	if c.Driver == DynamoDB || c.Driver == Athena { // the access key decides the account
		p = append(p, "user", c.User)
	}
	for _, k := range placeOptions {
		if v := c.Options[k]; v != "" {
			p = append(p, k, v)
		}
	}
	if u, err := url.Parse(c.Options["endpoint"]); err == nil && u.Host != "" {
		p = append(p, "endpoint", u.Scheme, u.Host, u.Path)
	}
	sum := sha256.Sum256([]byte(strings.Join(p, "\x00")))
	return hex.EncodeToString(sum[:8])
}
