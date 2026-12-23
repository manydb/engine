//go:build !windows

package ui

import (
	"syscall"
	"testing"
)

// pipe makes a file that gives nothing until something is written to it.
func pipe(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o600); err != nil {
		t.Skip(err)
	}
}
