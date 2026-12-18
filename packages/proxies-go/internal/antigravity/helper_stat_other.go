//go:build !unix

package antigravity

import "os"

func extractDevIno(_ os.FileInfo) (uint64, uint64) {
	return 0, 0
}
