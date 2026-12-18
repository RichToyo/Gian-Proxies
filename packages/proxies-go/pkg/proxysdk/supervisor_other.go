//go:build !unix

package proxysdk

import (
	"os"
	"os/exec"
	"time"
)

func configureProcessGroup(_ *exec.Cmd) {}

func terminateProcessGroup(pid int) {
	killProcessGroup(pid)
}

func killProcessGroup(pid int) {
	if pid <= 0 {
		return
	}
	if proc, err := os.FindProcess(pid); err == nil {
		_ = proc.Kill()
	}
}

func groupHasMembers(_ int) bool {
	return false
}

func reapProcessGroup(_ int, _ time.Duration) error {
	return nil
}

func reapProcessGroupAfterCleanExit(_ int, _, _ time.Duration) (bool, error) {
	return false, nil
}
