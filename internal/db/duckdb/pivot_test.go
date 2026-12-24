package duckdb

import (
	"fmt"
	"strings"
	"testing"

	"manydb/internal/config"
	"manydb/internal/guard"
)

// #440: PIVOT and UNPIVOT answer with rows, also on a read-only connection.
func TestPivot(t *testing.T) {
	for _, readOnly := range []bool{false, true} {
		s := open(t, readOnly)
		for _, c := range []struct{ stmt, columns, rows string }{
			{"PIVOT (FROM books SELECT author_id, id) ON id IN (1, 2) USING count(*) ORDER BY ALL LIMIT 1", "author_id INTEGER, 1 BIGINT, 2 BIGINT", ""},
			{"UNPIVOT (SELECT 1 a, 2 b) ON a, b", "name VARCHAR, value INTEGER", "[[a 1] [b 2]]"},
			{"UNPIVOT (SELECT 1 a, 2 b) ON a, b INTO NAME n VALUE v", "n VARCHAR, v INTEGER", "[[a 1] [b 2]]"},
			{"PRAGMA table_info('authors')", "", ""},
			{"PRAGMA show_tables", "", ""},
			{"PRAGMA database_size", "", ""},
			{"PRAGMA storage_info('authors')", "", ""},
			{"PIVOT_WIDER (SELECT 'x' k, 5 v) ON k USING sum(v)", "x HUGEINT", ""},
			{"WITH q AS (SELECT 1 a, 2 b) UNPIVOT q ON a, b", "name VARCHAR, value INTEGER", "[[a 1] [b 2]]"},
			{"FROM (SELECT 1 a)", "a INTEGER", "[[1]]"},
		} {
			r, err := s.Exec(ctx, c.stmt, 100)
			if err != nil || !r.HasRows || len(r.Rows) == 0 {
				t.Errorf("%s: %+v %v", c.stmt, r, err)
				continue
			}
			var cols []string
			for _, x := range r.Columns {
				cols = append(cols, x.Name+" "+x.Type)
			}
			if got := strings.Join(cols, ", "); c.columns != "" && got != c.columns || c.rows != "" && fmt.Sprint(r.Rows) != c.rows {
				t.Errorf("%s: %s %v", c.stmt, got, r.Rows)
			}
		}
	}
}

// These statements make columns of values and values of columns: a masked column must not come out under another name.
func TestPivotKeepsMask(t *testing.T) {
	s, err := guard.Wrap(open(t, false), config.Connection{Name: "c", Mask: []string{"email"}}, guard.Options{})
	if err != nil {
		t.Fatal(err)
	}
	for stmt, shown := range map[string]bool{
		"PIVOT authors ON id USING first(email)":                                 false,
		"PIVOT (SELECT email AS e, id FROM authors) ON id USING first(e)":        false,
		"PIVOT (SELECT id, email FROM authors) ON email":                         false, // the names of the columns
		"PIVOT authors ON id USING first(COLUMNS(* EXCLUDE (id)))":               false,
		"SELECT * FROM (PIVOT (SELECT id, email FROM authors) ON email)":         false,
		"UNPIVOT (SELECT name, email FROM authors) ON email INTO NAME n VALUE v": false,
		"UNPIVOT (FROM authors SELECT * EXCLUDE (id, born)) ON *":                false,
		"UNPIVOT (FROM authors SELECT * EXCLUDE (id, born)) ON COLUMNS(*)":       false,
		"SUMMARIZE authors":                          false,
		"SELECT max FROM (SUMMARIZE authors)":        false,
		"SUMMARIZE SELECT email AS e FROM authors":   false,
		"PIVOT authors ON id USING count(*)":         true, // keeps email as a column, masked by its name
		"UNPIVOT (SELECT name FROM authors) ON name": true,
	} {
		r, err := s.Exec(ctx, stmt, 0)
		if err != nil {
			t.Errorf("%s: %v", stmt, err)
			continue
		}
		text := fmt.Sprint(r.Columns, r.Rows)
		if strings.Contains(text, "@x.io") {
			t.Errorf("%s shows an address: %s", stmt, text)
		}
		if shown && !strings.Contains(text, "Ann") || stmt == "SUMMARIZE authors" && !strings.Contains(text, "Del") {
			t.Errorf("%s hides too much: %s", stmt, text)
		}
	}
}
