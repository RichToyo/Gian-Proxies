//go:build unix

package proxysdk

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"
	"time"
)

func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
}

func terminateProcessGroup(pid int) {
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
	}
}

func killProcessGroup(pid int) {
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
}

func groupHasMembers(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(-pid, 0)
	if err == nil {
		return true
	}
	return !errors.Is(err, syscall.ESRCH)
}

func reapProcessGroup(pid int, budget time.Duration) error {
	if pid <= 0 {
		return nil
	}
	if !groupHasMembers(pid) {
		return nil
	}
	killProcessGroup(pid)
	deadline := time.Now().Add(budget)
	for groupHasMembers(pid) {
		if time.Now().After(deadline) {
			return fmt.Errorf("process group %d still has surviving descendants", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

// reapProcessGroupAfterCleanExit gives descendants a brief grace window after
// the leader exits before forcefully killing survivors (proxy-protocol 1.0.5).
// It reports leaked=true when descendants survived past grace and had to be killed.
func reapProcessGroupAfterCleanExit(pid int, grace, budget time.Duration) (bool, error) {
	if pid <= 0 || !groupHasMembers(pid) {
		return false, nil
	}
	if grace > 0 {
		graceDeadline := time.Now().Add(grace)
		for groupHasMembers(pid) && time.Now().Before(graceDeadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if !groupHasMembers(pid) {
			return false, nil
		}
	}
	return true, reapProcessGroup(pid, budget)
}
