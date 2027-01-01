//go:build unix

package claude

import (
	"errors"
	"os"
	"syscall"
	"testing"
)

func prewarmProcessAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

func prewarmOpenFDCount(t *testing.T) (int, bool) {
	t.Helper()
	for _, fdDir := range []string{"/dev/fd", "/proc/self/fd"} {
		dir, err := os.Open(fdDir)
		if err != nil {
			continue
		}
		names, readErr := dir.Readdirnames(-1)
		_ = dir.Close()
		if readErr == nil {
			if len(names) > 0 {
				return len(names) - 1, true
			}
			return 0, true
		}
	}
	return 0, false
}
