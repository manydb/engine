package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// ParseTarget is ParseURL for text that may also be the path of a SQLite or DuckDB file that is there.
func ParseTarget(text string) (Connection, error) {
	c, ok, err := fromPath(text)
	if err != nil {
		return Connection{}, FileError{err}
	}
	if ok {
		return c, nil
	}
	return ParseURL(text)
}

// FileError is ParseTarget's error for text that names a file, one that is not there included.
type FileError struct{ error }

func (e FileError) Unwrap() error { return e.error }

// fromPath: ok is false when text is no path of a file. The content says which engine it is, not the name. A path to
// nothing is an error, while a sqlite:// URL makes the file: a mistyped name must not leave an empty database behind.
func fromPath(text string) (c Connection, ok bool, err error) {
	if text == "" || strings.Contains(text, "://") {
		return c, false, nil
	}
	path := text
	if home, herr := os.UserHomeDir(); herr == nil && (text == "~" || strings.HasPrefix(text, "~/")) {
		path = filepath.Join(home, text[1:])
	}
	if path, err = filepath.Abs(path); err != nil {
		return c, false, err
	}
	st, err := os.Stat(path)
	if err != nil {
		// text with an @ may be a URL without its scheme, and hold a password: not shown
		if !errors.Is(err, fs.ErrNotExist) || !looksLikePath(text) || strings.Contains(text, "@") {
			return c, false, nil
		}
		driver := SQLite
		if e := strings.ToLower(filepath.Ext(path)); e == ".duckdb" || e == ".ddb" {
			driver = DuckDB
		}
		return c, false, fmt.Errorf("there is no file %s; to create it as a new database, use the URL %s", path, &url.URL{Scheme: driver, Path: path})
	}
	if !st.Mode().IsRegular() {
		if !looksLikePath(text) { // a word that is also the name of a folder here
			return c, false, nil
		}
		return c, false, fmt.Errorf("%s is not a file; give the path of a SQLite or DuckDB file, such as sqlite:///path/to/file.db", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return c, false, err
	}
	defer f.Close()
	head := make([]byte, 16)
	n, err := io.ReadFull(f, head)
	head = head[:n]
	c = Connection{Name: filepath.Base(path), Database: path}
	switch {
	case bytes.HasPrefix(head, []byte("SQLite format 3\x00")), n == 0 && err == io.EOF: // an empty file is an empty SQLite database
		c.Driver = SQLite
	case n >= 12 && string(head[8:12]) == "DUCK":
		c.Driver = DuckDB
	default:
		return Connection{}, false, fmt.Errorf("%s is not a SQLite or DuckDB file", path)
	}
	return c, true, nil
}

func looksLikePath(s string) bool {
	return strings.ContainsAny(s, `/\`) || slices.Contains([]string{".db", ".db3", ".sqlite", ".sqlite3", ".duckdb", ".ddb"}, strings.ToLower(filepath.Ext(s)))
}
