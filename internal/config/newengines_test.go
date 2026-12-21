package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestURLsOfTheNewEngines(t *testing.T) {
	for _, c := range []struct {
		url, driver, host, db, user, pass string
		port                              int
	}{
		{"sqlite:///var/data/app.db", SQLite, "", "/var/data/app.db", "", "", 0},
		{"sqlite://rel/app.db", SQLite, "", "rel/app.db", "", "", 0},
		{"sqlite3:///x.db", SQLite, "", "/x.db", "", "", 0},
		{"duckdb:///tmp/a%20b.duckdb", DuckDB, "", "/tmp/a b.duckdb", "", "", 0},
		{"sqlserver://sa:p%40ss@db.example.com:1444/shop", MSSQL, "db.example.com", "shop", "sa", "p@ss", 1444},
		{"mssql://sa@host/shop", MSSQL, "host", "shop", "sa", "", 1433},
		{"oracle://scott:tiger@ora:1522/FREEPDB1", Oracle, "ora", "FREEPDB1", "scott", "tiger", 1522},
		{"oracle://scott@ora/SVC", Oracle, "ora", "SVC", "scott", "", 1521},
		{"snowflake://me:tok@myorg-acct/DB1?warehouse=WH&role=R", Snowflake, "myorg-acct", "DB1", "me", "tok", 0},
		{"bigquery:///my-project?dataset=main&location=EU", BigQuery, "", "my-project", "", "", 0},
		{"bigquery://127.0.0.1:9050/proj", BigQuery, "127.0.0.1", "proj", "", "", 9050},
	} {
		got, err := ParseURL(c.url)
		if err != nil {
			t.Errorf("%s: %v", c.url, err)
			continue
		}
		if got.Driver != c.driver || got.Host != c.host || got.Database != c.db || got.User != c.user || got.Password != c.pass || got.EffectivePort() != c.port {
			t.Errorf("%s: %+v (port %d)", c.url, got, got.EffectivePort())
		}
		if err := got.Validate(); err != nil {
			t.Errorf("%s: a parsed URL does not validate: %v", c.url, err)
		}
		back, err := ParseURL(got.FormatURL())
		if err != nil || !reflect.DeepEqual(back, got) {
			t.Errorf("%s: round trip through %s: %+v vs %+v (%v)", c.url, got.FormatURL(), back, got, err)
		}
	}
	sf, _ := ParseURL("snowflake://me:tok@myorg-acct/DB1?warehouse=WH&role=R")
	if sf.Options["warehouse"] != "WH" || sf.Options["role"] != "R" {
		t.Errorf("driver options are kept: %v", sf.Options)
	}
	if c, _ := ParseURL("sqlite:///var/data/app.db"); c.Name != "app.db" {
		t.Errorf("a file connection is named after its file: %q", c.Name)
	}
	for _, bad := range []string{"sqlite+ssh:///x.db?ssh_host=h", "db2://h/x", "duckdb+ssh:///x.db?ssh_host=h"} {
		if _, err := ParseURL(bad); err == nil {
			t.Errorf("%s accepted", bad)
		}
	}
	for d, want := range map[string]bool{SQLite: true, DuckDB: true, MSSQL: false, Oracle: false, Postgres: false, "": false} {
		if FileBased(d) != want {
			t.Errorf("FileBased(%q)", d)
		}
	}
	for _, d := range []string{SQLite, DuckDB, MSSQL, Oracle, Snowflake, BigQuery} {
		found := false
		for _, x := range Drivers {
			found = found || x == d
		}
		if !found {
			t.Errorf("%s is not in Drivers", d)
		}
	}
	if Drivers[0] != Postgres || Drivers[len(Drivers)-1] != BigQuery {
		t.Errorf("the older engines keep their place, the new ones follow: %v", Drivers)
	}
}

func TestMaskAndSchedulesRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "connections.toml")
	in := []Connection{{Name: "prod", Driver: Postgres, Host: "h", Mask: []string{"email", "users.token", "hr.*.salary"}, ReadOnly: true}, {Name: "plain", Driver: SQLite, Database: "/x.db"}}
	if err := SaveConnections(path, in); err != nil {
		t.Fatal(err)
	}
	out, err := LoadConnections(path)
	if err != nil || len(out) != 2 || !reflect.DeepEqual(out[0].Mask, in[0].Mask) || !out[0].ReadOnly || out[1].Mask != nil {
		t.Fatalf("%+v %v", out, err)
	}
	raw, _ := os.ReadFile(path)
	if strings.Count(string(raw), "mask") != 1 {
		t.Errorf("a connection without masks writes no mask key:\n%s", raw)
	}
	os.WriteFile(path, []byte("[[connection]]\nname='x'\ndriver='postgres'\nhost='h'\nmask=['a.b.c.d']\n"), 0o600)
	if _, err := LoadConnections(path); err == nil || !strings.Contains(err.Error(), "mask") {
		t.Errorf("a mask that can never match must not load silently: %v", err)
	}
	os.WriteFile(path, []byte("[[connection]]\nname='x'\ndriver='postgres'\nhost='h'\nmask=['[bad']\n"), 0o600)
	if _, err := LoadConnections(path); err == nil {
		t.Error("a broken pattern loaded")
	}

	cfg := filepath.Join(dir, "config.toml")
	os.WriteFile(cfg, []byte(`
[security]
audit = true
audit_file = "/var/log/webtuidb-audit.log"

[[schedule]]
name = "failed jobs"
connection = "prod"
query = "SELECT count(*) FROM jobs WHERE state = 'failed'"
every = "5m"
alert = "> 0"
notify = "notify-send \"$WEBTUIDB_MESSAGE\""

[[schedule]]
name = "second"
connection = "prod"
query = "SELECT 1"
every = "1h"
`), 0o600)
	c, err := Load(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Security.Audit || c.Security.AuditFile != "/var/log/webtuidb-audit.log" || len(c.Schedules) != 2 {
		t.Fatalf("%+v %+v", c.Security, c.Schedules)
	}
	s := c.Schedules[0]
	if s.Name != "failed jobs" || s.Connection != "prod" || s.Every != "5m" || s.Alert != "> 0" || !strings.Contains(s.Notify, "$WEBTUIDB_MESSAGE") || c.Schedules[1].Alert != "" {
		t.Errorf("%+v", c.Schedules)
	}
	if d := Defaults(); d.Security.Audit || len(d.Schedules) != 0 {
		t.Error("auditing and schedules are off unless configured")
	}
	os.WriteFile(cfg, []byte("[[schedule]]\nname = 'x'\nevry = '5m'\n"), 0o600)
	if _, err := Load(cfg); err == nil {
		t.Error("a misspelled schedule key was accepted")
	}
}
