package importer

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
	"manydb/internal/export"
)

func openCopy(t *testing.T, c config.Connection) db.Session {
	t.Helper()
	d, err := db.Lookup(c.Driver)
	if err != nil {
		t.Fatal(err)
	}
	s, err := d.Open(context.Background(), c, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// throughCSV exports table from and imports the file, which it returns, into table to.
func throughCSV(t *testing.T, a db.Session, from string, b db.Session, driver, to string) string {
	t.Helper()
	var file bytes.Buffer
	o := export.Options{Format: "csv", Dialect: a.Caps().Lexer(), NullAs: `\N`}
	if err := export.Table(context.Background(), a, db.ObjRef{Name: from, Kind: db.KindTable}, db.FilterSet{}, o, &file, nil); err != nil {
		t.Fatal(err)
	}
	text := file.String()
	if err := Run(context.Background(), b, &file, Options{Source: "csv", Header: true, NullAs: `\N`, Table: db.ObjRef{Name: to, Kind: db.KindTable}, Driver: driver}, nil); err != nil {
		t.Fatal(err)
	}
	return text
}

// engine#1130: binary data is \x and hex digits in a CSV file, and a SQLite BLOB column can hold a text that reads the same. The file
// has that text with one more backslash.
func TestCSVKeepsTextThatReadsBinary(t *testing.T) {
	s := openCopy(t, config.Connection{Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "t.db")})
	const form = ` (id INTEGER PRIMARY KEY, b BLOB, t TEXT)`
	for _, q := range []string{`CREATE TABLE m` + form, `CREATE TABLE copy` + form,
		`WITH v (i, x) AS (VALUES (1, 'text'), (2, ''), (3, NULL), (4, x'74657874'), (5, x'00ff'), (6, CAST(x'61ff62' AS TEXT)), (7, x''), (8, '\x00ff'), (9, '\x'), (10, '\x0'), (11, '\\x00ff'), (12, '\X00FF'), (13, '\x00FF'), (14, '\\\x00ff'), (15, '\\x0'), (16, x'5c7830306666'), (17, 'x00ff'), (18, '\'))
			INSERT INTO m SELECT i, x, CASE WHEN typeof(x) = 'text' THEN x END FROM v`} {
		query(t, s, q)
	}
	file := throughCSV(t, s, "m", s, config.SQLite, "copy")
	for _, line := range []string{`5,\x00ff,\N`, `8,\\x00ff,\x00ff`, `10,\x0,\x0`, `11,\\\x00ff,\\x00ff`, `12,\X00FF,\X00FF`, `15,\\x0,\\x0`, `16,\x5c7830306666,\N`} {
		if !strings.Contains(file, "\n"+line+"\n") {
			t.Errorf("no line %s in\n%s", line, file)
		}
	}
	const seen = `SELECT id, typeof(b), hex(b), typeof(t), hex(t) FROM `
	want, got := query(t, s, seen+"m ORDER BY id").Rows, query(t, s, seen+"copy ORDER BY id").Rows
	if len(want) != 18 || len(got) != len(want) {
		t.Fatalf("%d rows, want %d", len(got), len(want))
	}
	for i := range want {
		if fmt.Sprint(got[i]...) != fmt.Sprint(want[i]...) {
			t.Errorf("row %d\n got %v\nwant %v", i+1, got[i], want[i])
		}
	}
}

// Only a binary column takes the backslash away, and only from CSV.
func TestCSVMarkOfText(t *testing.T) {
	csv, json := Options{Source: "csv"}, Options{Source: "json"}
	for _, c := range []struct {
		cell, typ, dialect string
		o                  Options
		want               any
	}{
		{`\x00ff`, "BLOB", "sqlite", csv, []byte{0, 0xff}}, // a file of an earlier version has this for both kinds
		{`\\x00ff`, "BLOB", "sqlite", csv, `\x00ff`},
		{`\\x00ff`, "TEXT", "sqlite", csv, `\\x00ff`},
		{`\\x00ff`, "BLOB", "sqlite", json, `\\x00ff`},
		{`\\x00f`, "BLOB", "sqlite", csv, `\\x00f`},
		{`\\x00ff`, "blob", "mysql", csv, []byte(`\x00ff`)},
		{`\\\x00ff`, "bytea", "postgres", csv, []byte(`\\x00ff`)},
	} {
		if got := fit(c.cell, c.typ, c.dialect, c.o); fmt.Sprintf("%T %q", got, got) != fmt.Sprintf("%T %q", c.want, c.want) {
			t.Errorf("%s in a %s column of %s from %s: %T %q", c.cell, c.typ, c.dialect, c.o.Source, got, got)
		}
	}
}

// Servers whose binary columns hold nothing but bytes: their files have no such mark, and they take the text of one from SQLite.
func TestCSVKeepsBytesOnServers(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
	}
	for _, c := range []struct {
		conn                   config.Connection
		form, rows, seen, file string
	}{
		{config.Connection{Driver: config.Postgres, Host: "127.0.0.1", Port: 55432, User: "manydb", Password: "manydb", Database: "manydb"},
			"(id int primary key, s bytea, t text)", `(1, '\x00ff', '\x00ff'), (2, '\x', '\\x00ff'), (3, '\x5c7830306666', NULL)`,
			"SELECT id, encode(s, 'hex'), t FROM %s ORDER BY id", "id,s,t\n1,\\x00ff,\\x00ff\n2,\\x,\\\\x00ff\n3,\\x5c7830306666,\\N\n"},
		{config.Connection{Driver: config.MySQL, Host: "127.0.0.1", Port: 53306, User: "manydb", Password: "manydb", Database: "manydb"},
			"(id int primary key, s blob, t varchar(20))", `(1, X'00ff', '\\x00ff'), (2, X'', '\\\\x00ff'), (3, X'5c7830306666', NULL)`,
			"SELECT id, lower(hex(s)), t FROM %s ORDER BY id", "id,s,t\n1,\\x00ff,\\x00ff\n2,\\x,\\\\x00ff\n3,\\x5c7830306666,\\N\n"},
	} {
		t.Run(c.conn.Driver, func(t *testing.T) {
			s := openCopy(t, c.conn)
			const from, to = "qa9_csvhex_from", "qa9_csvhex_to"
			drop := func() {
				for _, n := range []string{from, to} {
					query(t, s, "DROP TABLE IF EXISTS "+n)
				}
			}
			drop()
			defer drop()
			query(t, s, "CREATE TABLE "+from+" "+c.form)
			query(t, s, "CREATE TABLE "+to+" "+c.form)
			query(t, s, "INSERT INTO "+from+" VALUES "+c.rows)
			if file := throughCSV(t, s, from, s, c.conn.Driver, to); file != c.file {
				t.Errorf("file %s", file)
			}
			want, got := query(t, s, fmt.Sprintf(c.seen, from)).Rows, query(t, s, fmt.Sprintf(c.seen, to)).Rows
			if len(want) != 3 || fmt.Sprintf("%q", want) != fmt.Sprintf("%q", got) {
				t.Errorf("got  %q\nwant %q", got, want)
			}

			lite := openCopy(t, config.Connection{Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "t.db")})
			query(t, lite, `CREATE TABLE m (id INTEGER PRIMARY KEY, s BLOB, t TEXT)`)
			query(t, lite, `INSERT INTO m VALUES (1, '\x00ff', '\x00ff'), (2, '\\x00ff', NULL), (3, x'00ff', '')`)
			query(t, s, "DELETE FROM "+to)
			throughCSV(t, lite, "m", s, c.conn.Driver, to)
			if got := fmt.Sprintf("%q", query(t, s, fmt.Sprintf(c.seen, to)).Rows); !strings.Contains(got, `"5c7830306666"`) || !strings.Contains(got, `"5c5c7830306666"`) || !strings.Contains(got, `"00ff"`) {
				t.Errorf("from SQLite: %s", got)
			}
		})
	}
}
