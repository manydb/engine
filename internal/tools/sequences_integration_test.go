package tools

import (
	"fmt"
	"strings"
	"testing"

	"manydb/internal/db"
)

// #908: the sequence of a serial column keeps its name when the table is renamed, and every later diff wanted a default from a
// sequence of that name in the other schema.
func TestSequenceNamesDoNotMatter(t *testing.T) {
	long := strings.Repeat("l", 60)
	s := pgPair(t, `CREATE TABLE b (id serial PRIMARY KEY, x int); INSERT INTO b (x) VALUES (1), (2);
			CREATE TABLE ident (id int GENERATED ALWAYS AS IDENTITY); CREATE TABLE becomes (id int); INSERT INTO becomes VALUES (7); CREATE SEQUENCE becomes_id_seq; CREATE TABLE stops (id serial); ALTER SEQUENCE stops_id_seq RENAME TO odd;
			CREATE SEQUENCE common; CREATE TABLE c (id int DEFAULT nextval('common')); CREATE TABLE p (id serial, k int) PARTITION BY LIST (k); CREATE TABLE p1 PARTITION OF p FOR VALUES IN (1); CREATE TABLE other (id serial, own int DEFAULT nextval('common'));`,
		`CREATE TABLE a (id serial PRIMARY KEY, x int); ALTER TABLE a RENAME TO b; CREATE TABLE a (id serial PRIMARY KEY, x int DEFAULT 3);
			CREATE TABLE old (id int GENERATED ALWAYS AS IDENTITY); ALTER TABLE old RENAME TO ident; CREATE TABLE x (id serial); ALTER TABLE x RENAME TO becomes; CREATE TABLE stops (id int);
			CREATE SEQUENCE common; CREATE TABLE c (id int DEFAULT nextval('common')); CREATE TABLE q (id serial, k int) PARTITION BY LIST (k); CREATE TABLE q1 PARTITION OF q FOR VALUES IN (1); ALTER TABLE q RENAME TO p; ALTER TABLE q1 RENAME TO p1;
			CREATE TABLE other (id serial, own int DEFAULT nextval('common')); CREATE TABLE `+long+` (id bigserial, second smallserial); CREATE TABLE added (id int);`)
	m := thereAndBack(t, s, s, "diff_from", "diff_to", "sequences: only here: becomes_id_seq")
	for _, st := range append(append([]Step{}, m.Up...), m.Down...) {
		for _, table := range []string{"b", "ident", "p", "p1", "c", "other"} {
			if strings.Contains(st.Text, `"diff_from"."`+table+`"`) {
				t.Errorf("nothing differs there: %s", st.Text)
			}
		}
		if strings.Contains(st.Text, `"becomes_id_seq"`) && !strings.Contains(st.Text, "OWNED BY NONE") {
			t.Errorf("another sequence has that name: %s", st.Text)
		}
	}
	if got := fmt.Sprint(exec(t, s, "SELECT count(*) FROM diff_from.b").Rows); got != "[[2]]" {
		t.Error(got)
	}
}

func TestSeqName(t *testing.T) {
	for _, c := range [][3]string{{"b", "id", "b_id_seq"}, {strings.Repeat("l", 60), "id", strings.Repeat("l", 56) + "_id_seq"}} {
		if got := seqName(c[0], c[1], 0); got != c[2] {
			t.Error(got)
		}
	}
	to := []db.TableDef{{Schema: "s", Name: "n", Columns: []db.Column{{Name: "id", Type: "integer", Default: "nextval('s.old_id_seq'::regclass)", HasDef: true, Extra: "serial"}}}}
	from := []db.TableDef{{Schema: "s", Name: "n", Columns: []db.Column{{Name: "id", Type: "integer", Default: "nextval('s.\"N s\"'::regclass)", HasDef: true, Extra: "serial"}}}}
	if got := ownSequences(from, to, nil, "postgres")[0].Columns[0].Default; !strings.Contains(got, `"N s"`) {
		t.Error(got)
	}
}
