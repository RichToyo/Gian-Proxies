//go:build unix

package zcode

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestTransportRetiresOnStdoutEOF(t *testing.T) {
	exit := make(chan struct{})
	tr := NewZCodeTransport(TransportOptions{
		RuntimeBin: "/bin/sh", ExtraArgs: []string{"-c", "exec 1>&-; exec /bin/cat >/dev/null"},
		OnExit: func(*int, *string) { close(exit) },
	})
	defer tr.Stop()
	if err := tr.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-exit:
	case <-time.After(3 * time.Second):
		t.Fatal("transport kept the child alive without a response channel")
	}
}

func TestTransportStartOwnership(t *testing.T) {
	var first atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	home := t.TempDir()
	tr := NewZCodeTransport(TransportOptions{
		RuntimeBin: "/bin/sh", ExtraArgs: []string{"-c", "exec /bin/cat >/dev/null"},
		Getenv: func(string) string {
			if first.CompareAndSwap(false, true) {
				close(entered)
				<-release
			}
			return home
		},
	})
	defer tr.Stop()
	done := make(chan error, 1)
	go func() { done <- tr.Start() }()
	<-entered
	second := tr.Start()
	if second == nil {
		tr.mu.Lock()
		defer tr.proc.Stop(time.Second)
		tr.mu.Unlock()
	}
	close(release)
	if err := <-done; err != nil || second == nil {
		t.Fatalf("expected one startup owner, got first=%v second=%v", err, second)
	}
}

func TestStopDuringTransportStart(t *testing.T) {
	home := t.TempDir()
	var tr *ZCodeTransport
	tr = NewZCodeTransport(TransportOptions{
		RuntimeBin: "/bin/sh", ExtraArgs: []string{"-c", "exec /bin/cat >/dev/null"},
		Getenv: func(string) string {
			_ = tr.Stop()
			return home
		},
	})
	defer tr.Stop()
	if err := tr.Start(); err == nil {
		t.Fatal("published a child after Stop")
	}
}
