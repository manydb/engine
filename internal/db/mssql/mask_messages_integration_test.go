package mssql

import (
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/guard"
)

// #961: PRINT, RAISERROR and the errors that quote a value do not show one of a masked column.
func TestIntegrationMessagesKeepMask(t *testing.T) {
	raw := open(t, nil)
	s, err := guard.Wrap(raw, config.Connection{Name: "c", Mask: []string{"email"}}, guard.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"CREATE TABLE u (id int, name varchar(20), email varchar(20), CONSTRAINT k UNIQUE (id, email))", "INSERT INTO u VALUES (1, 'Ann', 'ann@x.io'), (2, 'Bob', 'ann@x.io')"} {
		if _, err := raw.Exec(ctx, q, 0); err != nil {
			t.Fatal(err)
		}
	}
	const read = "DECLARE @e varchar(99); SELECT @e = email FROM u; "
	for _, c := range []struct{ stmt, want string }{
		{read + "PRINT @e", "messages are hidden: the statement reads masked column email"},
		{read + "PRINT @e; RAISERROR('boom', 16, 1)", "error 50000"},
		{read + "RAISERROR(@e, 16, 1)", "error 50000"},
		{read + "PRINT @e; SELECT nope FROM u", "Invalid column name 'nope'"},
		{read + "EXEC('SELECT [' + @e + ']')", "error 207"},
		{"SELECT CAST(email AS int) FROM u", "error 245"},
		{"SELECT * FROM u WHERE email > 1", "error 245"},
		{"UPDATE u SET id = 1", "The duplicate key value is (••••••)"},
		{"SELECT emial, email FROM u", "Invalid column name 'emial'"},
		{"DECLARE @n varchar(99); SELECT @n = name FROM u WHERE id = 1; PRINT @n", "Ann"},
		{"DECLARE @n varchar(99); SELECT @n = name FROM u WHERE id = 1; RAISERROR(@n, 16, 1)", "Ann"},
	} {
		text := ""
		if r, err := s.Exec(ctx, c.stmt, 0); err != nil {
			text = err.Error()
		} else {
			text = r.Message
		}
		if strings.Contains(text, "ann@") || !strings.Contains(text, c.want) {
			t.Errorf("%s: %q, want %q", c.stmt, text, c.want)
		}
	}
}
