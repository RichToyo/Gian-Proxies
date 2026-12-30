//go:build unix

package proxysdk

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func TestStopSharesTeardownFailure(t *testing.T) {
	// Model a leader whose exit is reported only after the kill budget.
	sp := &SupervisedProcess{done: make(chan struct{})}
	first := sp.Stop(time.Millisecond)
	close(sp.done)
	if first == nil || sp.Stop(time.Millisecond) != first {
		t.Fatal("second Stop lost the original teardown failure")
	}
}

func TestBoundedCommandDetachedPipe(t *testing.T) {
	if marker := os.Getenv("DETACHED_PIPE_MARKER"); marker != "" {
		child := exec.Command("/bin/sleep", "10")
		child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(marker, []byte(strconv.Itoa(child.Process.Pid)), 0600); err != nil {
			_ = child.Process.Kill()
			t.Fatal(err)
		}
		return
	}
	marker := filepath.Join(t.TempDir(), "holder")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := RunBoundedCommand(ctx, os.Args[0], []string{"-test.run=^TestBoundedCommandDetachedPipe$"},
			"", []string{"DETACHED_PIPE_MARKER=" + marker, "GORACE=atexit_sleep_ms=0"}, time.Minute, 4096)
		done <- err
	}()
	var pid int
	for deadline := time.Now().Add(5 * time.Second); pid <= 0; {
		data, _ := os.ReadFile(marker)
		pid, _ = strconv.Atoi(string(data))
		if time.Now().After(deadline) {
			t.Fatal("detached pipe holder did not start")
		}
		time.Sleep(time.Millisecond)
	}
	defer syscall.Kill(pid, syscall.SIGKILL)
	cancel()
	select {
	case err := <-done:
		var commandErr *BoundedCommandError
		if !errors.As(err, &commandErr) || commandErr.TimedOut {
			t.Fatalf("expected cancellation, got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancellation did not unblock readers outside the leader process group")
	}
}
