package ui

import (
	"context"
	"testing"
	"time"

	_ "manydb/internal/db/dynamodb"
	_ "manydb/internal/db/mongo"
	_ "manydb/internal/db/redis"
)

// A data diff that deletes asks for the number of statements on every engine, however its statement is spelled (#883).
func TestE2EDataDiffAsksBeforeItDeletes(t *testing.T) {
	for name, c := range map[string]struct {
		env, url    string
		setup, drop []string
		left        string // answers one row while the row that only FROM has is there
	}{
		"mongo": {"MANYDB_TEST_URL_MONGODB", "mongodb://manydb:manydb@127.0.0.1:57017/manydb?authSource=admin",
			[]string{`db.manydb_e2e_dda.insertMany([{_id: 1, v: "a"}, {_id: 9, v: "z"}])`, `db.manydb_e2e_ddb.insertMany([{_id: 1, v: "a"}])`},
			[]string{"db.manydb_e2e_dda.drop()", "db.manydb_e2e_ddb.drop()"}, "db.manydb_e2e_dda.find({_id: 9})"},
		"redis": {"MANYDB_TEST_URL_REDIS", "redis://:manydb@127.0.0.1:56379/0",
			[]string{"HSET manydb_e2e_dda a 1 c 3", "HSET manydb_e2e_ddb a 1"},
			[]string{"DEL manydb_e2e_dda manydb_e2e_ddb"}, "HKEYS manydb_e2e_dda"},
		"dynamodb": {"MANYDB_TEST_URL_DYNAMODB", "dynamodb://manydb:manydb@127.0.0.1:58000/?region=us-east-1",
			[]string{`CREATE TABLE "manydb_e2e_dda" {"keys":[{"name":"id","type":"S"}]}`, `CREATE TABLE "manydb_e2e_ddb" {"keys":[{"name":"id","type":"S"}]}`,
				`INSERT INTO "manydb_e2e_dda" VALUE {'id': 'a'}`, `INSERT INTO "manydb_e2e_dda" VALUE {'id': 'd'}`, `INSERT INTO "manydb_e2e_ddb" VALUE {'id': 'a'}`},
			[]string{`DROP TABLE "manydb_e2e_dda"`, `DROP TABLE "manydb_e2e_ddb"`}, `SELECT id FROM "manydb_e2e_dda" WHERE id = 'd'`},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRealHarness(t, c.env, c.url)
			h.press("enter")
			if h.a.ws() == nil {
				t.Fatalf("connect failed:\n%s", h.screen())
			}
			sess := h.a.ws().sess
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			defer cancel()
			clean := func() {
				for _, s := range c.drop {
					sess.Exec(context.Background(), s, 0)
				}
			}
			clean()
			t.Cleanup(clean)
			for _, s := range c.setup {
				if _, err := sess.Exec(ctx, s, 0); err != nil {
					t.Fatalf("%s: %v", s, err)
				}
			}
			before := len(h.query(c.left))
			h.prefix("r")
			h.run("data_diff")
			from, to := "", ""
			names, refs := h.a.ws().tableChoices()
			for _, n := range names {
				switch refs[n].Name {
				case "manydb_e2e_dda":
					from = n
				case "manydb_e2e_ddb":
					to = n
				}
			}
			setField(t, h, "from", from)
			setField(t, h, "to", to)
			h.press("enter")
			h.want("(1 statement)")
			h.press("enter")
			h.want("This deletes 1 row. This cannot be undone.")
			if got := len(h.query(c.left)); got != before {
				t.Fatalf("sent without the answer: %d rows, %d before", got, before)
			}
			h.typeText("1")
			h.press("enter")
			if got := len(h.query(c.left)); got != before-1 {
				t.Fatalf("%d rows after it, %d before\n%s", got, before, h.screen())
			}
		})
	}
}

// A data diff that MongoDB stops half way: the open collection shows what was saved, and a complete one says what it did (#917).
func TestE2EDataDiffReloadsTheCollection(t *testing.T) {
	h := newRealHarness(t, "MANYDB_TEST_URL_MONGODB", "mongodb://manydb:manydb@127.0.0.1:57017/manydb?authSource=admin")
	h.press("enter")
	if h.a.ws() == nil {
		t.Fatalf("connect failed:\n%s", h.screen())
	}
	sess := h.a.ws().sess
	run := func(cmd string) {
		t.Helper()
		if _, err := sess.Exec(context.Background(), cmd, 0); err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
	}
	clean := func() {
		sess.Exec(context.Background(), "db.manydb_e2e_rla.drop()", 0)
		sess.Exec(context.Background(), "db.manydb_e2e_rlb.drop()", 0)
	}
	clean()
	t.Cleanup(clean)
	run(`db.manydb_e2e_rla.insertMany([{_id: 1, u: 1, v: "old one"}, {_id: 2, u: 2, v: "old two"}, {_id: 3, u: 7, v: "in the way"}])`)
	run(`db.manydb_e2e_rla.createIndex({u: 1}, {unique: true})`)
	run(`db.manydb_e2e_rlb.insertMany([{_id: 1, u: 1, v: "new one"}, {_id: 2, u: 7, v: "new two"}, {_id: 3, u: 7, v: "in the way"}])`)
	h.prefix("r")
	h.prefix("alt+h")
	h.press("/")
	h.typeText("manydb_e2e_rla")
	h.press("enter", "enter")
	h.want("old one")
	diff := func() {
		t.Helper()
		names, refs := h.a.ws().tableChoices()
		h.run("data_diff")
		for _, n := range names {
			switch refs[n].Name {
			case "manydb_e2e_rla":
				setField(t, h, "from", n)
			case "manydb_e2e_rlb":
				setField(t, h, "to", n)
			}
		}
		h.press("enter", "enter")
	}
	diff()
	h.want("1 of 2 changes saved, 1 not saved")
	h.press("esc")
	h.want("new one")
	h.want("old two")
	run(`db.manydb_e2e_rlb.updateOne({_id: 2}, {$set: {u: 5}})`)
	diff()
	h.want("data diff: 1 updated")
	h.want("new two")
}
