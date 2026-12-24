//go:build !windows

package proc

import (
	"os/exec"
	"testing"
	"time"
)

func TestExited(t *testing.T) {
	for script, ok := range map[string]bool{"sleep 5 & exit 0": true, "sleep 5 & exit 1": false, "exit 0": true, "exit 1": false} {
		cmd := exec.Command("sh", "-c", script)
		cmd.WaitDelay = 100 * time.Millisecond
		if _, err := cmd.Output(); (Exited(err) == nil) != ok {
			t.Errorf("%s: %v", script, err)
		}
	}
}
