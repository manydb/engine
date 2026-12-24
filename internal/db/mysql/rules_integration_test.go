package mysql

import (
	"context"
	"os"
	"slices"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/db"
)

var ruleValues = []string{`plain`, `it's`, `a\b`, `end\`, `a\'b`, `''`, `a\\'b`, "new\nline", "über\\'b", "中\\'b", "中'b", "中\\"}

// A value bound to a parameter and one saved from the grid mean themselves in every sql_mode and character set.
func TestIntegrationValuesUnderEveryStringRule(t *testing.T) {
	const mode = "SET SESSION sql_mode = CONCAT(@@sql_mode, ',%')"
	for name, boot := range map[string][]string{
		"default": nil, "plain": {strings.Replace(mode, "%", "NO_BACKSLASH_ESCAPES", 1)}, "ansi": {strings.Replace(mode, "%", "ANSI_QUOTES", 1)},
		"gbk": {"SET NAMES gbk"}, "big5": {"SET NAMES big5"}, "sjis": {"SET NAMES sjis"}, "gbk plain": {"SET NAMES gbk", strings.Replace(mode, "%", "NO_BACKSLASH_ESCAPES", 1)},
	} {
		s := open(t, boot...)
		check(t, name, s, s)
	}
	// the same rules set on a pinned connection, which takes them over from there on
	s := open(t)
	for _, set := range []string{strings.Replace(mode, "%", "NO_BACKSLASH_ESCAPES", 1), "SET NAMES gbk"} {
		p, err := s.Pin(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.Exec(t.Context(), set, 0); err != nil {
			t.Fatal(err)
		}
		check(t, "pinned "+set, p, s)
		p.Close()
	}
}

func check(t *testing.T, name string, s db.Session, clean *session) {
	t.Helper()
	utf8 := open(t)
	for _, q := range []string{"DROP TABLE IF EXISTS rule_values", "CREATE TABLE rule_values (id INT PRIMARY KEY, v VARCHAR(80)) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin", "INSERT INTO rule_values VALUES (1, 'a'), (2, 'b'), (3, 'c')"} {
		if _, err := utf8.Exec(t.Context(), q, 0); err != nil {
			t.Fatal(err)
		}
	}
	defer utf8.Exec(context.Background(), "DROP TABLE rule_values", 0)
	stored := func() any {
		res, err := utf8.Exec(t.Context(), "SELECT v FROM rule_values ORDER BY id", 0)
		if err != nil || len(res.Rows) != 3 || res.Rows[1][0] != "b" || res.Rows[2][0] != "c" {
			t.Fatalf("%s: %+v %v", name, res, err)
		}
		return res.Rows[0][0]
	}
	for _, v := range ruleValues {
		q, err := db.Bind("UPDATE rule_values SET v = :v WHERE id = 1", "colon", map[string]string{"v": v}, s.Caps().Lexer())
		if err != nil {
			t.Fatal(err)
		}
		joined := strings.Contains(s.Caps().Strings, db.LexMultibyte) && !strings.Contains(q, "_utf8mb4") && strings.ContainsAny(v, "中ü") // the user's character set: the bytes are read in it
		if _, err := s.Exec(t.Context(), q, 0); err != nil && !joined {
			t.Errorf("%s: %s: %v", name, q, err)
		} else if got := stored(); got != v && !joined {
			t.Errorf("%s: bound %q, stored %q", name, v, got)
		}
		st, err := s.Plan([]db.Change{{Kind: db.Update, ObjRef: db.ObjRef{Schema: clean.CurrentDatabase(), Name: "rule_values", Kind: db.KindTable}, Key: []db.KeyVal{{Col: "id", Val: 1}}, Set: []db.KeyVal{{Col: "v", Val: v}}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Apply(t.Context(), st); err != nil {
			if !strings.Contains(err.Error(), "SET NAMES utf8mb4") && !(strings.Contains(s.Caps().Strings, db.LexMultibyte) && (strings.Contains(err.Error(), "Incorrect string value") || strings.Contains(err.Error(), "Conversion from collation"))) {
				t.Errorf("%s: save %q: %v", name, v, err)
			}
		} else if got := stored(); got != v && !strings.Contains(s.Caps().Strings, db.LexMultibyte) {
			t.Errorf("%s: saved %q, stored %q", name, v, got)
		}
	}
}

// What a read_only connection refuses follows the server's sql_mode, not MySQL's default.
func TestIntegrationReadOnlyFollowsSQLMode(t *testing.T) {
	s := open(t, "SET SESSION sql_mode = CONCAT(@@sql_mode, ',NO_BACKSLASH_ESCAPES')")
	if got := s.Caps().Lexer(); got != "mysql+plain" {
		t.Fatal(got)
	}
	s.conn.ReadOnly = true
	if _, err := s.Exec(t.Context(), `SELECT 'a\' INTO @x -- '`, 0); err == nil {
		t.Error("ran a statement that is no plain SELECT to this server")
	}
	if res, err := s.Exec(t.Context(), `SELECT 'C:\', 'b'`, 0); err != nil || !slices.Equal(res.Rows[0], []any{`C:\`, "b"}) {
		t.Errorf("%+v %v", res, err)
	}
}

// The connection's encoding setting: SET NAMES, not a variable called charset.
func TestIntegrationEncoding(t *testing.T) {
	if os.Getenv("MANYDB_INTEGRATION") != "1" {
		t.Skip("set MANYDB_INTEGRATION=1")
	}
	for enc, lexer := range map[string]string{"latin1": "mysql", "utf8mb4": "mysql", "gbk": "mysql+multibyte"} {
		c := open(t).conn
		c.Encoding = enc
		s, err := (drv{name: config.MySQL}).Open(t.Context(), c, nil)
		if err != nil {
			t.Errorf("%s: %v", enc, err)
			continue
		}
		res, err := s.Exec(t.Context(), "SELECT @@character_set_client, @@character_set_results", 0)
		if err != nil || res.Rows[0][0] != enc || res.Rows[0][1] != enc || s.Caps().Lexer() != lexer {
			t.Errorf("%s: %+v %v %s", enc, res, err, s.Caps().Lexer())
		}
		s.Close()
	}
}
