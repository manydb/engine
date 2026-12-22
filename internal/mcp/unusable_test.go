package mcp

import (
	"strings"
	"testing"

	"manydb/internal/config"
)

// The reason comes before the password: with password = "ask" the client would otherwise read about that instead.
func TestDialUnusableConnection(t *testing.T) {
	_, _, err := dial(t.Context(), config.Connection{Name: "future", Driver: "newdb", Password: config.PasswordAsk, Unusable: `driver "newdb" is not supported by this build`})
	if err == nil || !strings.Contains(err.Error(), `"future" is unusable: driver "newdb"`) {
		t.Fatalf("%v", err)
	}
}
