//go:build unix

package dsh

import (
	"testing"
	"time"
)

func TestBridgeRetiresOnLostStdout(t *testing.T) {
	for name, script := range map[string]string{
		"EOF":           "exec 1>&-; exec /bin/cat >/dev/null",
		"invalid UTF-8": "printf '\\377\\n'; exec /bin/cat >/dev/null",
	} {
		t.Run(name, func(t *testing.T) {
			c := NewBridgeClient(BridgeClientOptions{
				Command: "/bin/sh", Args: []string{"-c", script}, StartTimeout: time.Minute,
			})
			defer c.Stop()
			c.StartAsync()
			select {
			case <-c.startDone:
				if c.startErr == nil {
					t.Fatal("handshake unexpectedly succeeded")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("lost stdout did not fail the pending handshake")
			}
		})
	}
}
