//go:build !unix

package claude

import "testing"

func prewarmProcessAlive(pid int) bool {
	_ = pid
	return false
}

func prewarmOpenFDCount(t *testing.T) (int, bool) {
	t.Helper()
	return 0, false
}
