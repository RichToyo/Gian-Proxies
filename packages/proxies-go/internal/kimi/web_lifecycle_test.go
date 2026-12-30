package kimi

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestWebStopDuringUpgrade(t *testing.T) {
	entered := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/api/v1/ws" {
			close(entered)
			<-req.Context().Done()
			return
		}
		_, _ = io.WriteString(w, `{"code":0,"data":{"ok":true}}`)
	}))
	defer srv.Close()
	defer srv.CloseClientConnections()
	home := t.TempDir()
	bin := filepath.Join(home, "kimi")
	script := fmt.Sprintf(`#!/bin/sh
if [ "$1" = "--version" ]; then echo "kimi 2.10.1"; exit 0; fi
echo '{"origin":"%s","token":"fixture"}'
exec /bin/sleep 30
`, srv.URL)
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	var lookups atomic.Int32
	r := NewWebRuntime(bin, nil, func(string) string {
		lookups.Add(1)
		return home
	}, nil, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- r.EnsureStarted(ctx) }()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("startup: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("upgrade not reached")
	}
	before := lookups.Load()
	waiter, abandon := context.WithCancel(ctx)
	abandon()
	if err := r.EnsureStarted(waiter); err == nil || lookups.Load() != before {
		t.Error("a canceled waiter started a second version probe")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- r.Stop() }()
	select {
	case err := <-stopped:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Stop blocked on WebSocket upgrade")
	}
	select {
	case err := <-done:
		if err == nil || r.ServerPID() != 0 {
			t.Fatal("published runtime after Stop")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Stop left the startup handshake running")
	}
}

func TestWebRuntimeReleasesOutputs(t *testing.T) {
	home := t.TempDir()
	r := NewWebRuntime(makeFakeKimiWrapper(t), []string{"GORACE=atexit_sleep_ms=0"}, func(string) string { return home }, nil, nil, nil)
	if err := r.EnsureStarted(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	sp := r.proc
	r.mu.Unlock()
	if err := r.Stop(); err != nil {
		t.Fatal(err)
	}
	for _, pipe := range []io.ReadCloser{sp.Stdout, sp.Stderr} {
		if pipe != nil {
			if _, err := pipe.(*os.File).Stat(); !errors.Is(err, os.ErrClosed) {
				t.Error("web child output descriptor still open")
			}
		}
	}
}

func TestWebDrainsAfterReady(t *testing.T) {
	home := t.TempDir()
	env := []string{"GORACE=atexit_sleep_ms=0", "FAKE_KIMI_POST_READY_OUTPUT=1"}
	r := NewWebRuntime(makeFakeKimiWrapper(t), env, func(string) string { return home }, nil, nil, nil)
	defer r.Stop()
	if err := r.EnsureStarted(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestFailedResubscribeHasOneRetryOwner(t *testing.T) {
	var attempts, disconnects atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if attempts.Add(1) > 3 {
			http.Error(w, "retry budget exceeded", http.StatusServiceUnavailable)
			return
		}
		conn, buf, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		accept := computeWSAccept(req.Header.Get("Sec-WebSocket-Key"))
		fmt.Fprintf(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n", accept)
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		_, _ = buf.ReadByte() // Drop the socket while subscribe is pending.
	}))
	defer srv.Close()
	sp, err := proxysdk.StartProcess(proxysdk.ProcessSpec{Binary: "/bin/cat", Stdin: true})
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Stop(time.Second)
	client, peer := net.Pipe()
	defer peer.Close()
	defer client.Close()
	r := NewWebRuntime("", nil, nil, nil, func() { disconnects.Add(1) }, nil)
	r.proc = sp
	r.endpoint = &WebEndpoint{BaseURL: srv.URL}
	r.subs["session"] = true
	r.ws = &wsClient{conn: client, br: bufio.NewReader(strings.NewReader(""))}
	r.wsReadLoop(r.ws, sp)
	if disconnects.Load() != 1 || attempts.Load() != 3 {
		t.Fatalf("disconnect callbacks=%d, attempts=%d", disconnects.Load(), attempts.Load())
	}
}

func TestStaleSocketCannotConsumeCurrentWaiters(t *testing.T) {
	r := NewWebRuntime("", nil, nil, nil, nil, nil)
	wait := make(chan int, 1)
	r.subWait["current"] = wait
	r.ws = &wsClient{}
	client, peer := net.Pipe()
	defer peer.Close()
	defer client.Close()
	old := &wsClient{conn: client, br: bufio.NewReader(strings.NewReader(""))}
	r.wsReadLoop(old, nil)
	if r.subWait["current"] != wait || len(wait) != 0 {
		t.Error("retired socket consumed a new subscription")
	}
	if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err == nil {
		if _, err := peer.Read(make([]byte, 1)); !errors.Is(err, io.EOF) {
			t.Errorf("retired socket not closed: %v", err)
		}
	}
}

func TestWebResponseRejectsTruncatedEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.WriteString(w, `{"code":0,"data":true}`)
		padding := strings.Repeat(" ", 64*1024)
		for range 512 {
			_, _ = io.WriteString(w, padding)
		}
		_, _ = io.WriteString(w, "invalid")
	}))
	defer srv.Close()
	r := NewWebRuntime("", nil, nil, nil, nil, nil)
	if _, err := r.requestWithEndpoint(t.Context(), WebEndpoint{BaseURL: srv.URL}, http.MethodGet, "/", nil, nil, 10*time.Second); err == nil {
		t.Fatal("accepted a valid JSON prefix of an oversized HTTP response")
	}
}

func TestWebSocketUpgradeHeaderBound(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Sec-WebSocket-Accept", computeWSAccept(req.Header.Get("Sec-WebSocket-Key")))
		w.Header().Set("X-Padding", strings.Repeat("x", 2<<20))
		w.WriteHeader(http.StatusSwitchingProtocols)
	}))
	defer srv.Close()
	if ws, err := dialWS(srv.URL, nil, 5*time.Second); err == nil {
		_ = ws.conn.Close()
		t.Fatal("unbounded upgrade headers accepted")
	}
}
