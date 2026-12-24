package importer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"manydb/internal/config"
	"manydb/internal/db"
	_ "manydb/internal/db/clickhouse"
	_ "manydb/internal/db/mysql"
	_ "manydb/internal/db/postgres"
	"manydb/internal/export"
)

// engine#1089: the JSON encoder put U+FFFD in the place of a byte that is not UTF-8. The file has all bytes now, says which
// values are bytes, and the import gives a SQLite table its rows back.
func TestJSONKeepsBytes(t *testing.T) {
	d, err := db.Lookup(config.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s, err := d.Open(ctx, config.Connection{Driver: config.SQLite, Database: filepath.Join(t.TempDir(), "t.db")}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	const form = ` (id INTEGER PRIMARY KEY, b BLOB, t TEXT, n, j JSON)`
	for _, q := range []string{`CREATE TABLE m` + form, `CREATE TABLE copy` + form,
		`WITH v (i, x) AS (VALUES (1, 'text'), (2, ''), (3, NULL), (4, x'74657874'), (5, x'00ff'), (6, CAST(x'61ff62' AS TEXT)), (7, x''), (8, '\x00ff'), (9, '\x'), (10, '\x0'), (11, '\\x00ff'), (12, '\X00FF'), (13, '\x00FF'), (14, '"\u005cx00'), (15, '\u005cx00ff'), (16, x'5c78'))
			INSERT INTO m SELECT i, x, x, x, CASE WHEN i IN (5, 6, 8) THEN x END FROM v`,
		`INSERT INTO m (id, j) VALUES (17, CAST(x'2261ff22' AS TEXT)), (18, '{"a":1}')`} {
		query(t, s, q)
	}
	var file bytes.Buffer
	var notes []string
	o := export.Options{Format: "json", Dialect: s.Caps().Lexer(), Note: func(n string) { notes = append(notes, n) }}
	if err := export.Table(ctx, s, db.ObjRef{Name: "m", Kind: db.KindTable}, db.FilterSet{}, o, &file, nil); err != nil {
		t.Fatal(err)
	}
	if want := `Written as \x and hex digits, because the text is not UTF-8: b (1 value), t (1 value), n (1 value), j (2 values)`; len(notes) != 1 || notes[0] != want {
		t.Errorf("notes %q", notes)
	}
	if !utf8.Valid(file.Bytes()) || strings.Contains(file.String(), "\uFFFD") {
		t.Errorf("the file does not hold the bytes: %s", file.String())
	}
	var other []map[string]any // a reader that is not ours
	if err := json.Unmarshal(file.Bytes(), &other); err != nil {
		t.Fatal(err)
	}
	for i, want := range map[int]string{3: `\x74657874`, 4: `\x00ff`, 5: `\x61ff62`, 7: `\x00ff`, 12: `\x00FF`} {
		if other[i]["b"] != want || other[i]["t"] != want {
			t.Errorf("row %d reads %v and %v, want %s", i+1, other[i]["b"], other[i]["t"], want)
		}
	}
	if !strings.Contains(file.String(), `{"id": 5, "b": "\\x00ff", "t": "\u005cx00ff"`) { // a binary column looks as it always did
		t.Errorf("row 5 of %s", file.String())
	}
	if _, rows, err := Preview(bytes.NewReader(file.Bytes()), Options{Source: "json"}, 20); err != nil || rows[5][2] != `\x61ff62` || rows[4][2] != `\x00ff` || rows[7][2] != `\x00ff` {
		t.Errorf("preview %q %v", rows, err)
	}
	if err := Run(ctx, s, &file, Options{Source: "json", Table: db.ObjRef{Name: "copy", Kind: db.KindTable}, Driver: config.SQLite}, nil); err != nil {
		t.Fatal(err)
	}
	const seen = `SELECT id, typeof(b), hex(b), typeof(t), hex(t), typeof(n), hex(n), typeof(j), hex(j) FROM `
	want, got := query(t, s, seen+"m ORDER BY id").Rows, query(t, s, seen+"copy ORDER BY id").Rows
	if len(got) != len(want) {
		t.Fatalf("%d rows, want %d", len(got), len(want))
	}
	for i := range want {
		if fmt.Sprint(got[i]...) != fmt.Sprint(want[i]...) {
			t.Errorf("row %d\n got %v\nwant %v", i+1, got[i], want[i])
		}
	}
}

// A file of another program, or of an older manydb, has no marks: the column decides, as before.
func TestJSONWithoutMarks(t *testing.T) {
	_, next, err := openJSON(strings.NewReader(`[{"a": "\\x00ff", "b": "\u005cxyz", "c": "\u005cx0"}]`))
	if err != nil {
		t.Fatal(err)
	}
	row, err := next()
	if err != nil || row[0] != `\x00ff` || row[1] != `\xyz` || row[2] != `\x0` {
		t.Errorf("%#v %v", row, err)
	}
	if v := fit(row[0], "BLOB", "sqlite", Options{Source: "json"}); fmt.Sprint(v) != "[0 255]" {
		t.Errorf("binary column: %v", v)
	}
	if v := fit(row[0], "TEXT", "sqlite", Options{Source: "json"}); v != `\x00ff` {
		t.Errorf("text column: %v", v)
	}
}

// The same on the servers: bytes that are no text in ClickHouse, binary columns, and a latin1 column, whose text is text.
func TestJSONKeepsBytesOnServers(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1 to run against the test databases")
	}
	for _, c := range []struct {
		conn             config.Connection
		form, rows, seen string
		file, note       string
	}{
		{config.Connection{Driver: config.ClickHouse, Host: "127.0.0.1", Port: 59000, User: "manydb", Password: "manydb", Database: "manydb"},
			"(id Int64, s String, t Nullable(String)) ENGINE = MergeTree ORDER BY id", `(1, unhex('61ff62'), unhex('fe')), (2, '\\x00ff', NULL), (3, 'é', '')`,
			"SELECT id, hex(s), hex(t) FROM %s ORDER BY id", `"s": "\u005c\u007861ff62"`, "s (1 value), t (1 value)"},
		{config.Connection{Driver: config.Postgres, Host: "127.0.0.1", Port: 55432, User: "manydb", Password: "manydb", Database: "manydb"},
			"(id int primary key, s bytea, t text)", `(1, '\x61ff62', 'é'), (2, '\x', '\x00ff'), (3, NULL, '')`,
			"SELECT id, encode(s, 'hex'), t FROM %s ORDER BY id", `"s": "\\x61ff62"`, ""},
		{config.Connection{Driver: config.MySQL, Host: "127.0.0.1", Port: 53306, User: "manydb", Password: "manydb", Database: "manydb"},
			"(id int primary key, s blob, t varchar(20) character set latin1)", `(1, X'61ff62', 'éÿ'), (2, X'', '\\x00ff'), (3, NULL, '')`,
			"SELECT id, hex(s), hex(t) FROM %s ORDER BY id", `"t": "éÿ"`, ""},
	} {
		t.Run(c.conn.Driver, func(t *testing.T) {
			ctx := context.Background()
			d, err := db.Lookup(c.conn.Driver)
			if err != nil {
				t.Fatal(err)
			}
			s, err := d.Open(ctx, c.conn, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			const from, to = "qa8_json_bytes_from", "qa8_json_bytes_to"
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
			var file bytes.Buffer
			note := ""
			o := export.Options{Format: "json", Dialect: s.Caps().Lexer(), Note: func(n string) { note = n }}
			if err := export.Table(ctx, s, db.ObjRef{Name: from, Kind: db.KindTable}, db.FilterSet{}, o, &file, nil); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(file.String(), c.file) || !strings.HasSuffix(note, c.note) || (note == "") != (c.note == "") {
				t.Errorf("note %q, file %s", note, file.String())
			}
			if err := Run(ctx, s, &file, Options{Source: "json", Table: db.ObjRef{Name: to, Kind: db.KindTable}, Driver: c.conn.Driver}, nil); err != nil {
				t.Fatal(err)
			}
			want, got := query(t, s, fmt.Sprintf(c.seen, from)).Rows, query(t, s, fmt.Sprintf(c.seen, to)).Rows
			if len(want) != 3 || fmt.Sprintf("%q", want) != fmt.Sprintf("%q", got) {
				t.Errorf("got  %q\nwant %q", got, want)
			}
		})
	}
}
