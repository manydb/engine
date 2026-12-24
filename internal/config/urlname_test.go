package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPlaceNameTellsPlacesApart(t *testing.T) {
	home, _ := os.UserHomeDir()
	seen := map[string]string{}
	for url, want := range map[string]string{
		"postgresql://127.0.0.1/shop":                                                    "postgresql://127.0.0.1/shop",
		"postgres://bob:s3cret@127.0.0.1:5432/shop?sslmode=prefer":                       "postgresql://bob@127.0.0.1/shop",
		"cockroachdb://bob@127.0.0.1:26257/shop":                                         "cockroachdb://bob@127.0.0.1/shop",
		"cockroachdb://bob@127.0.0.1:5432/shop":                                          "cockroachdb://bob@127.0.0.1:5432/shop",
		"mysql://root:s3cret@127.0.0.1:3307/":                                            "mysql://root@127.0.0.1:3307",
		"mysql://root@[::1]:3307/shop":                                                   "mysql://root@[::1]:3307/shop",
		"mysql://root@[::1]/shop":                                                        "mysql://root@[::1]/shop",
		"redis://s3cret@127.0.0.1/3":                                                     "redis://127.0.0.1/3",
		"redis://ann:s3cret@127.0.0.1/3":                                                 "redis://ann@127.0.0.1/3",
		"turso://s3cret@shop.turso.io":                                                   "turso://shop.turso.io",
		"libsql://127.0.0.1:8080?authToken=s3cret":                                       "libsql://127.0.0.1",
		"elasticsearch://h:9200?endpoint_scheme=https":                                   "elasticsearch+https://h",
		"postgresql+ssh://a@10.0.0.5/shop?ssh_host=b1&ssh_port=2222&ssh_password=s3cret": "postgresql://a@10.0.0.5/shop via b1:2222",
		"postgresql+ssh://a@10.0.0.5/shop?ssh_host=b2":                                   "postgresql://a@10.0.0.5/shop via b2",
		"sqlite:///data/a/shop.db":                                                       "shop.db (/data/a)",
		"sqlite:///data/b/shop.db":                                                       "shop.db (/data/b)",
		"sqlite://" + filepath.ToSlash(home) + "/w/shop.db":                              "shop.db (~/w)",
	} {
		c, short, err := ParseArg(url)
		if err != nil || c.Name != want || short == "" || strings.Contains(c.Name, "s3cret") {
			t.Errorf("%s: %q (%q, %v), want %q", url, c.Name, short, err, want)
		}
		if other := seen[c.Name]; other != "" {
			t.Errorf("%s and %s are both %s", url, other, c.Name)
		}
		seen[c.Name] = url
	}
	if c, short, err := ParseArg("mysql://h/shop?name=Mine"); c.Name != "Mine" || short != "" || err != nil {
		t.Errorf("%q %q %v", c.Name, short, err)
	}
	long := "mysql://h/" + strings.Repeat("Ü", 100)
	a, _, _ := ParseArg(long + "a")
	b, _, _ := ParseArg(long + "b")
	if a.Name == b.Name || len(a.Name) > 170 || a.Validate() != nil {
		t.Errorf("long names: %q, %q", a.Name, b.Name)
	}
}
