//go:build unix

package antigravity

import (
	"os"
	"syscall"
)

func extractDevIno(info os.FileInfo) (uint64, uint64) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return uint64(st.Dev), st.Ino
	}
	return 0, 0
}
