//go:build !unix

package customscan

import "os"

const (
	openNoFollowFlags    = os.O_RDONLY
	openNoFollowDirFlags = os.O_RDONLY
)
