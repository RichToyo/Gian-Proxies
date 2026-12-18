//go:build unix

package customscan

import (
	"os"
	"syscall"
)

const (
	openNoFollowFlags    = os.O_RDONLY | syscall.O_NOFOLLOW
	openNoFollowDirFlags = os.O_RDONLY | syscall.O_DIRECTORY | syscall.O_NOFOLLOW
)
