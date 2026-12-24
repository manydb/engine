package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The path of a database file opens it, whatever its name; anything else is an error that says what to do, and never a new file.
func TestParseTarget(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Chdir(dir)
	dir, _ = os.Getwd() // the temporary folder can be reached through a link
	write := func(name, content string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("shop.db", "SQLite format 3\x00rest of the header")
	write("my shop 100%.data", "SQLite format 3\x00rest of the header")
	write("duck.db", "checksumDUCK\x01\x00\x00\x00and more")
	write("empty.db", "")
	write("notes.txt", "SQLite format 2, or nearly")
	os.Mkdir("folder.db", 0o700)
	os.Mkdir("orders", 0o700)
	for text, want := range map[string]string{
		"shop.db": SQLite, "./shop.db": SQLite, filepath.Join(dir, "shop.db"): SQLite, "my shop 100%.data": SQLite, "duck.db": DuckDB, "empty.db": SQLite,
	} {
		c, err := ParseTarget(text)
		if err != nil || c.Driver != want || c.Database != filepath.Join(dir, filepath.Base(text)) || c.Name != filepath.Base(text) {
			t.Errorf("%s: %+v, %v", text, c, err)
		}
	}
	if c, err := ParseTarget("~/shop.db"); err != nil || filepath.Base(c.Database) != "shop.db" || !filepath.IsAbs(c.Database) {
		t.Errorf("~: %+v, %v", c, err)
	}
	for text, want := range map[string]string{
		"nope.db":                      "there is no file " + filepath.Join(dir, "nope.db") + "; to create it as a new database, use the URL sqlite://",
		"sub/new.duckdb":               "use the URL duckdb://",
		"folder.db":                    "is not a file",
		"notes.txt":                    "is not a SQLite or DuckDB file",
		"orders":                       "unsupported URL scheme",
		"shop":                         "unsupported URL scheme",
		"":                             "unsupported URL scheme",
		"bob:hunter2@db.example.com/x": "",
		"postgrsql://bob:hunter2@db/x": `unsupported URL scheme "postgrsql"`,
	} {
		_, err := ParseTarget(text)
		if err == nil || !strings.Contains(err.Error(), want) || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%q: %v, want %q", text, err, want)
		}
	}
	if _, err := os.Stat("nope.db"); err == nil {
		t.Error("a file was made")
	}
	// the URL in the message is one that works
	_, err := ParseTarget("a new.db")
	if err == nil {
		t.Fatal("no error")
	}
	_, u, _ := strings.Cut(err.Error(), "use the URL ")
	if c, err := ParseURL(u); err != nil || c.Database != filepath.Join(dir, "a new.db") {
		t.Errorf("%s: %+v, %v", u, c, err)
	}
	if c, err := ParseTarget("mysql://u@h/d"); err != nil || c.Driver != MySQL {
		t.Errorf("a URL: %+v, %v", c, err)
	}
}
