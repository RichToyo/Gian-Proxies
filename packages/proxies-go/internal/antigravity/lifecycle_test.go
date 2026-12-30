//go:build unix

package antigravity

import (
	"bufio"
	"strings"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestRelayCRLFAtLimit(t *testing.T) {
	for _, n := range []int{31, 32} {
		raw := strings.Repeat("x", n) + "\r\n"
		line, err := readBoundedLine(bufio.NewReaderSize(strings.NewReader(raw), 16), 31)
		if n == 31 && (err != nil || len(line) != n) || n == 32 && err == nil {
			t.Errorf("payload=%d line=%q err=%v", n, line, err)
		}
	}
}

func TestStopFencesAdmittedStartup(t *testing.T) {
	c := NewACPClient(ACPClientOptions{BinaryPath: makeFakeAgyScript(t), Env: []string{"HOME=" + t.TempDir()}})
	defer c.Stop()
	// Pause EnsureStarted immediately after it reserves startup and unlocks.
	c.starting = make(chan struct{})
	defer close(c.starting)
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.startOnce(t.Context()); err == nil || c.Generation() != 0 {
		t.Fatalf("startup published after Stop: generation=%d err=%v", c.Generation(), err)
	}
}

func TestRuntimeRetiresWhenExitAndEOFSeparate(t *testing.T) {
	for name, script := range map[string]string{
		"closed stdout":    "exec 1>&-; exec /bin/sleep 30",
		"inherited stdout": "/bin/sleep 30 & exit 0",
	} {
		t.Run(name, func(t *testing.T) {
			sp, err := proxysdk.StartProcess(proxysdk.ProcessSpec{
				Binary: "/bin/sh", Args: []string{"-c", script}, Stdout: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer sp.Stdout.Close()
			defer sp.Stop(time.Second)
			retired := make(chan int64, 1)
			c := NewACPClient(ACPClientOptions{
				GracefulStop:     100 * time.Millisecond,
				OnRuntimeStopped: func(gen int64, _ error) { retired <- gen },
			})
			c.proc, c.generation = sp, 1
			go c.readLoop(1, sp, nil)
			select {
			case gen := <-retired:
				if gen != 1 {
					t.Fatalf("retired generation %d", gen)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("reader stuck waiting for leader or inherited stdout")
			}
		})
	}
}
