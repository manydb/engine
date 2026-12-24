package db

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"manydb/internal/config"
)

// The texts are what the drivers said to broken connections.
func TestAdviceOfAFailedConnection(t *testing.T) {
	pg := config.Connection{Driver: config.Postgres, Host: "127.0.0.1", Port: 7848, Password: "x"}
	my := config.Connection{Driver: config.MySQL, Host: "h", Password: "x"}
	red := config.Connection{Driver: config.Redis, Host: "h", Password: "x"}
	mongo := config.Connection{Driver: config.Mongo, Host: "h", Password: "x"}
	ch := config.Connection{Driver: config.ClickHouse, Host: "h", Port: 55432, Password: "x"}
	via := pg
	via.SSH = &config.SSH{Host: "jump"}
	socks := pg
	socks.SocksProxy = "p:1080"
	for _, c := range []struct {
		conn       config.Connection
		text, want string // want "" = no advice
	}{
		{pg, "dial error: dial tcp 127.0.0.1:7848: connect: connection refused", "Nothing answered at 127.0.0.1:7848. Check that the database server is running, and that the host and port are right (5432 is the usual port)."},
		{my, "dial tcp 10.0.0.1:3306: connect: connection refused", "the host and port are right."},
		{my, "dial tcp: lookup bootstrap: no such host", "host name could not be found"},
		{pg, `failed SASL auth: FATAL: password authentication failed for user "x" (SQLSTATE 28P01)`, "user name or password was not accepted"},
		{pg, `FATAL: no pg_hba.conf entry for host "1.2.3.4", user "u", database "d", no encryption (SQLSTATE 28000)`, "pg_hba.conf"},
		{pg, `server error: FATAL: database "nodb" does not exist (SQLSTATE 3D000)`, "That database does not exist"},
		{pg, "failed to receive message: unknown message type: J", "not the kind of server"},
		{pg, "tls error: server refused TLS connection", "does not offer TLS"},
		{pg, "FATAL: sorry, too many clients already (SQLSTATE 53300)", "no free connections"},
		{pg, "FATAL: remaining connection slots are reserved for non-replication superuser connections", "no free connections"},
		{my, "Error 1040: Too many connections", "no free connections"},
		{my, "Error 1045 (28000): Access denied for user 'x'@'h' (using password: YES)", "not accepted"},
		{my, "Error 1044 (42000): Access denied for user 'x'@'%' to database 'd'", "may not open that database"},
		{my, "Error 1049 (42000): Unknown database 'nodb'", "That database does not exist"},
		{config.Connection{Driver: config.MSSQL}, `Cannot open database "x" requested by the login. The login failed.`, "may not open that database"},
		{ch, "code: 516, message: x: Authentication failed: password is incorrect, or there is no user with such name.", "not accepted"},
		{ch, "code: 81, message: Database nodb does not exist", "That database does not exist"},
		{ch, "handshake: failed to read packet from h:55432: read: EOF", "Something answered at h:55432 and closed the connection at once. Check the driver, the port (9000 is the usual port)"},
		{ch, "tls: first record does not look like a TLS handshake", "does not speak TLS"},
		{ch, "tls: failed to verify certificate: x509: certificate signed by unknown authority", "certificate of the server could not be verified"},
		{red, "WRONGPASS invalid username-password pair or user is disabled.", "not accepted"},
		{config.Connection{Driver: config.Redis, Host: "h"}, "NOAUTH Authentication required.", "this connection has no password"},
		{red, "ERR DB index is out of range", "That database does not exist"},
		{red, "i/o timeout", "did not answer in time"},
		{mongo, `auth error: unable to authenticate using mechanism "SCRAM-SHA-256": (AuthenticationFailed) Authentication failed.`, "authSource"},
		{config.Connection{Driver: config.Mongo, Host: "h"}, "(Unauthorized) Command listCollections requires authentication", "this connection has no password"},
		{mongo, "server selection error: context deadline exceeded, current topology: { Last error: dial tcp h:27017: connect: connection refused }", "Nothing answered"},
		{mongo, "server selection error: context deadline exceeded, current topology: { Servers: [{ Type: Unknown }, ] }", "did not answer in time"},
		{via, "ssh: rejected: connect failed (Connection refused)", "The SSH server could not reach 127.0.0.1:7848"},
		{socks, "socks connect tcp p:1080->h:5432: dial tcp 10.0.0.1:1080: connect: connection refused", "The SOCKS proxy p:1080 could not be reached"},
		{socks, "socks connect tcp p:1080->h:5432: unknown error connection refused", "The SOCKS proxy could not reach"},
		// a bootstrap statement is named with its reason, whatever words it holds; Redis gives the command alone, DuckDB nothing
		{pg, `bootstrap (SET statement_timeout = 'soon'): ERROR: invalid value for parameter "statement_timeout": "soon" (SQLSTATE 22023)`, `failed: SET statement_timeout = 'soon'. The reason: ERROR: invalid value for parameter "statement_timeout": "soon"`},
		{red, "bootstrap SELECT: ERR DB index is out of range", "failed: SELECT. The reason: ERR DB index is out of range. Correct it"},
		{config.Connection{Driver: config.DuckDB}, `bootstrap: Parser Error: syntax error at or near "NOT"`, "failed. The reason: Parser Error"},
		// no advice rather than a wrong one
		{pg, `FATAL: invalid value for parameter "lock_timeout": "soon"`, ""},
		{pg, "something odd", ""},
		{config.Connection{Driver: config.SQLite}, "open /x/tls/a.db: unable to open database file (14)", ""},
	} {
		got := AdviceOf(fmt.Errorf("connect x: %w", OpenFailed(c.conn, errors.New(c.text))))
		if c.want == "" && got != "" || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q\n got %q\nwant %q", c.conn.Driver, c.text, got, c.want)
		}
	}
	own := OpenFailed(ch, Advise(errors.New("port 8123 is the HTTP port: 9440 with TLS"), "Use 9000."))
	if AdviceOf(own) != "Use 9000." {
		t.Errorf("the driver's own advice: %q", AdviceOf(own))
	}
}

func TestAdviceOfAFailedTunnel(t *testing.T) {
	c := config.Connection{Driver: config.Postgres, Host: "db", SSH: &config.SSH{Host: "jump"}}
	for text, want := range map[string]string{
		"dial tcp 10.0.0.1:22: connect: connection refused":                                      "Nothing answered at the SSH server jump",
		"dial tcp: lookup jump: no such host":                                                    "host name of the SSH server jump",
		"ssh: handshake failed: ssh: unable to authenticate, attempted methods [none]":           "login on the SSH server jump was not accepted",
		"ssh: handshake failed: knownhosts: key mismatch":                                        "is not the one in ~/.ssh/known_hosts",
		"proxy jump b: dial tcp 10.0.0.2:22: i/o timeout":                                        "No answer in time from the SSH jump host",
		"ssh: [jump]:2222 is not in ~/.ssh/known_hosts; run `ssh -p 2222 jump` once to trust it": "",
		"ssh key /k is encrypted (add it to ssh-agent)":                                          "",
	} {
		if got := AdviceOf(TunnelFailed(c, errors.New(text))); want == "" && got != "" || !strings.Contains(got, want) {
			t.Errorf("%q: %q, want %q", text, got, want)
		}
	}
}
