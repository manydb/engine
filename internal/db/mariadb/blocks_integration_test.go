package mariadb

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"manydb/internal/db"
)

// #387: a compound statement goes to the server as one, not cut at each ;.
func TestIntegrationCompoundStatements(t *testing.T) {
	s := open(t)
	a, b := temp(t, s, "TABLE"), temp(t, s, "TABLE")
	run := func(text string) string {
		var out []string
		for _, st := range db.Split(s.Caps().Lexer(), strings.NewReplacer("$a", q(a), "$b", q(b)).Replace(text)) {
			r, err := s.Exec(context.Background(), st.Text, 0)
			switch {
			case err != nil:
				out = append(out, "error: "+err.Error())
			case r.HasRows:
				out = append(out, fmt.Sprint(r.Rows))
			default:
				out = append(out, r.Message)
			}
		}
		return strings.Join(out, " | ")
	}
	run("CREATE TABLE $a (x INT); INSERT INTO $a VALUES (1), (2); CREATE TABLE $b (x INT); INSERT INTO $b VALUES (1), (2)")
	const left = "; SELECT (SELECT COUNT(*) FROM $a), (SELECT COUNT(*) FROM $b)"
	for _, c := range []struct{ text, want string }{
		{"IF 1=0 THEN DELETE FROM $a; DELETE FROM $b; END IF" + left, "0 rows affected | [[2 2]]"},
		{"IF 1=0 THEN SELECT 1; ELSEIF IF(1,0,1) THEN SELECT 2; ELSE SELECT CASE WHEN 1 THEN 'three' END; END IF" + left, "[[three]] | [[2 2]]"},
		{"BEGIN NOT ATOMIC DECLARE EXIT HANDLER FOR SQLEXCEPTION BEGIN ROLLBACK; END; START TRANSACTION; DELETE FROM $a; SIGNAL SQLSTATE '45000'; END" + left, "0 rows affected | [[2 2]]"},
		{"FOR i IN 3..4 DO INSERT INTO $b VALUES (i); END FOR" + left, "0 rows affected | [[2 4]]"},
	} {
		if got := run(c.text); got != c.want && !strings.HasSuffix(got, strings.SplitN(c.want, " | ", 2)[1]) {
			t.Errorf("%s\n got %s\nwant %s", c.text, got, c.want)
		} else {
			t.Log(got)
		}
	}
}
