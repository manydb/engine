package mssql

import (
	"context"
	"strings"
	"testing"

	"github.com/microsoft/go-mssqldb/msdsn"
)

func TestMessages(t *testing.T) {
	run, said := collectMessages(ctx)
	log := messageLog{}
	log.Log(context.Background(), msdsn.LogMessages, "of nobody")
	for _, m := range []string{"Changed database context to 'x'.", "one", "", "two\r\nlines", "The statement has been terminated."} {
		log.Log(run, msdsn.LogMessages, m)
	}
	log.Log(run, msdsn.LogErrors, "an error")
	if got := said(); got != "one\n\ntwo\nlines" {
		t.Errorf("%q", got)
	}
	run, said = collectMessages(ctx)
	for range 10 {
		log.Log(run, msdsn.LogMessages, strings.Repeat("x", maxMessages/4))
	}
	if got := said(); len(got) > maxMessages+100 || !strings.HasSuffix(got, "(7 more messages are not shown)") {
		t.Errorf("%d %q", len(got), got[len(got)-50:])
	}
	if err := refuse("SELECT 1\nGO 3"); err == nil || !strings.HasPrefix(err.Error(), "GO 3 is not supported") {
		t.Error(err)
	}
}
