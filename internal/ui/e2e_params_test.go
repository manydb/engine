package ui

import (
	"context"
	"fmt"
	"testing"
	"time"

	_ "manydb/internal/db/dynamodb"
)

// A string key made of digits is found by a parameter, and so is another attribute once the dialog is told that it is a text (#904).
func TestE2EDynamoDBParameterTypes(t *testing.T) {
	h := newRealHarness(t, "MANYDB_TEST_URL_DYNAMODB", "dynamodb://manydb:manydb@127.0.0.1:58000/?region=us-east-1")
	tbl := fmt.Sprintf("manydb_e2e_p%d", time.Now().UnixNano()%1_000_000)
	h.press("enter")
	if h.a.ws() == nil {
		t.Fatalf("connect failed:\n%s", h.screen())
	}
	sess := h.a.ws().sess
	t.Cleanup(func() { sess.Exec(context.Background(), fmt.Sprintf(`DROP TABLE "%s"`, tbl), 0) })
	for _, q := range []string{`CREATE TABLE "%s" {"keys":[{"name":"id","type":"S"},{"name":"n","type":"N"}]}`, `INSERT INTO "%s" VALUE {'id': '00123', 'n': -5, 'code': '42', 'got': 'found it'}`} {
		if _, err := sess.Exec(context.Background(), fmt.Sprintf(q, tbl), 0); err != nil {
			t.Fatal(err)
		}
	}
	h.prefix("e")
	h.typeText(fmt.Sprintf(`select got from "%s" where id = :id and n = :n and code = :code`, tbl))
	h.prefix("alt+v")
	setField(t, h, "id", "00123")
	setField(t, h, "n", "-5")
	setField(t, h, "code", "42")
	h.press("enter")
	h.wantNot("found it")
	h.prefix("alt+v") // the values are remembered
	f := h.a.overlays[len(h.a.overlays)-1].(*formDlg)
	for _, fl := range f.fields {
		if fl.Key == typeKey+"code" {
			fl.Value = "text"
		}
	}
	h.press("enter")
	h.want("found it")
}
