package config

import "testing"

func TestPlace(t *testing.T) {
	ssh := func(host string, port int) *SSH { return &SSH{Host: host, Port: port, User: "u", Password: "p"} }
	pg := Connection{Name: "a", Driver: Postgres, Host: "localhost", SSH: ssh("one", 0)}
	lite := Connection{Driver: SQLite, Database: "/a/shop.db"}
	for _, tc := range []struct {
		name string
		a, b Connection
		same bool
	}{
		{"name, password, colour and default database", pg, Connection{Name: "b", Driver: Postgres, Host: "LOCALHOST", Port: 5432, Password: "x", Color: "red", Database: "other", SSH: &SSH{Host: "one", Port: 22, User: "v", Password: "q"}}, true},
		{"SSH host", pg, Connection{Driver: Postgres, Host: "localhost", SSH: ssh("two", 0)}, false},
		{"SSH port", pg, Connection{Driver: Postgres, Host: "localhost", SSH: ssh("one", 2222)}, false},
		{"no SSH any more", pg, Connection{Driver: Postgres, Host: "localhost"}, false},
		{"file of the same name", lite, Connection{Driver: SQLite, Database: "/b/shop.db"}, false},
		{"same file", lite, Connection{Driver: SQLite, Database: "/a/shop.db", ReadOnly: true}, true},
		{"region", Connection{Driver: DynamoDB, Options: map[string]string{"region": "a"}}, Connection{Driver: DynamoDB, Options: map[string]string{"region": "b"}}, false},
		{"endpoint", Connection{Driver: D1, Options: map[string]string{"endpoint": "http://a"}}, Connection{Driver: D1, Options: map[string]string{"endpoint": "http://b"}}, false},
		{"secrets", Connection{Driver: DynamoDB, Options: map[string]string{"endpoint": "http://u:p@a?t=1", "session_token": "x"}}, Connection{Driver: DynamoDB, Options: map[string]string{"endpoint": "http://a", "session_token": "y"}}, true},
	} {
		if got := tc.a.Place() == tc.b.Place(); got != tc.same {
			t.Errorf("%s: same place = %v, want %v", tc.name, got, tc.same)
		}
	}
}
