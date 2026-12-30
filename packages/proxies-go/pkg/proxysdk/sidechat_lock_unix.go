//go:build darwin || dragonfly || freebsd || illumos || linux || netbsd || openbsd

package proxysdk

import (
	"os"
	"syscall"
)

func trySidechatLock(path string) (func(), error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		if err == syscall.EWOULDBLOCK || err == syscall.EINTR {
			return nil, nil
		}
		return nil, err
	}
	// Closing releases flock. Keep the inode stable for other processes.
	return func() { _ = f.Close() }, nil
}
