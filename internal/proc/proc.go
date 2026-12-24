// Package proc holds what the packages that run outside programs share.
package proc

import (
	"errors"
	"os/exec"
)

// Exited is err, the result of running a command with a WaitDelay, without exec.ErrWaitDelay: os/exec returns that only when
// the program ended with code 0 and something it left behind (a daemon, a credential cache) still holds its output open. The
// program has done its work then; its exit code alone says whether that went well.
func Exited(err error) error {
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil
	}
	return err
}
