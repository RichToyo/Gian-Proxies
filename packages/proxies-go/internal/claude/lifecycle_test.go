//go:build unix

package claude

import (
	"context"
	"errors"
	"io"
	"os"
	"runtime/debug"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestStopFencesAdmittedStartup(t *testing.T) {
	var sp *StreamProcess
	sp = NewStreamProcess(makeFakeClaudeWrapper(t), t.TempDir(), []string{"GORACE=atexit_sleep_ms=0"}, func(key string) string {
		if sp != nil && key == "ANTHROPIC_BASE_URL" {
			_ = sp.Stop()
		}
		return ""
	}, StreamCallbacks{})
	defer sp.Stop()
	err := sp.EnsureRunning(t.Context(), "fixture", false, "", "", "", nil, nil, "")
	if err == nil || sp.HasRunningProcess() {
		t.Fatal("published a Claude child after Stop during launch")
	}
}

func TestStreamLeaderExitWithInheritedPipes(t *testing.T) {
	for _, script := range []string{"/bin/sleep 30 & exit 0", "/bin/sleep 30 >/dev/null & exit 0"} {
		t.Run(script, func(t *testing.T) {
			child, err := proxysdk.StartProcess(proxysdk.ProcessSpec{
				Binary: "/bin/sh", Args: []string{"-c", script}, Stdout: true, Stderr: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer child.Stop(time.Second)
			defer child.Stdout.Close()
			defer child.Stderr.Close()
			cp := &claudePipe{sp: child, stopCh: make(chan struct{})}
			cp.stderrWg.Go(func() { _, _ = io.Copy(io.Discard, child.Stderr) })
			sp := NewStreamProcess("", "", nil, os.Getenv, StreamCallbacks{})
			sp.pipe = cp
			done := make(chan struct{})
			go func() {
				defer close(done)
				sp.readLoop(cp)
			}()
			select {
			case <-done:
				for _, f := range []*os.File{child.Stdout.(*os.File), child.Stderr.(*os.File)} {
					if _, err := f.Stat(); !errors.Is(err, os.ErrClosed) {
						t.Error("stream left a parent descriptor open")
					}
				}
			case <-time.After(3 * time.Second):
				t.Fatal("waiting for inherited pipe instead of reaping descendants")
			}
		})
	}
}

func TestPrintInitDrainsBeyondDiagnosticLimit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	model, _ := readPrintInit(ctx, proxysdk.ProcessSpec{
		Binary: "/bin/sh", Args: []string{"-c", `/bin/dd if=/dev/zero bs=1024 count=512 >&2
echo '{"type":"system","subtype":"init","model":"fixture"}'`},
		Stdout: true, Stderr: true,
	})
	if model != "fixture" {
		t.Fatal("large stderr blocked model discovery")
	}
}

func TestControlProbesClosePipes(t *testing.T) {
	count := func(t *testing.T) int {
		t.Helper()
		var lastErr error
		for _, fdDir := range []string{"/dev/fd", "/proc/self/fd"} {
			dir, err := os.Open(fdDir)
			if err != nil {
				lastErr = err
				continue
			}
			names, readErr := dir.Readdirnames(-1)
			_ = dir.Close()
			if readErr == nil {
				// Exclude the directory FD opened by this helper.
				if len(names) > 0 {
					return len(names) - 1
				}
				return 0
			}
			lastErr = readErr
		}
		t.Skipf("unable to enumerate open FDs via /dev/fd or /proc/self/fd: %v", lastErr)
		return 0
	}
	for name, probe := range map[string]func(context.Context){
		"catalog": func(ctx context.Context) { probeNativeModels(ctx, "/usr/bin/true", nil) },
		"quota":   func(ctx context.Context) { queryQuotaWithControl(ctx, "/usr/bin/true", nil, "", proxysdk.QuotaReadParams{}) },
	} {
		t.Run(name, func(t *testing.T) {
			probe(t.Context())
			defer debug.SetGCPercent(debug.SetGCPercent(-1))
			before := count(t)
			for range 6 {
				probe(t.Context())
			}
			if delta := count(t) - before; delta > 2 {
				t.Fatalf("leaked %d descriptors across six probes", delta)
			}
		})
	}
}
