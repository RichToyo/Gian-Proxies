package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestHelperProcess emulates a minimal ACP v1 stdio server for unit/e2e tests.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_FAKE_ACP") != "1" {
		return
	}
	defer os.Exit(0)

	var writeMu sync.Mutex
	writeJSON := func(v any) {
		b, _ := json.Marshal(v)
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}

	var (
		mu          sync.Mutex
		permWaiters = make(map[string]chan map[string]any)
		revWaiters  = make(map[string]chan map[string]any)
		cancelled   = make(map[string]bool)
		reqSeq      int
	)

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
			Result map[string]any  `json:"result"`
		}
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}
		// Reply to our reverse request
		if msg.Method == "" && len(msg.ID) > 0 {
			idKey := normalizeID(msg.ID)
			mu.Lock()
			ch := permWaiters[idKey]
			if ch == nil {
				ch = revWaiters[idKey]
			}
			mu.Unlock()
			if ch != nil {
				ch <- msg.Result
			}
			continue
		}

		var parsedID any
		if len(msg.ID) > 0 {
			_ = json.Unmarshal(msg.ID, &parsedID)
		}

		var inited bool
		switch msg.Method {
		case "initialize":
			if os.Getenv("FAKE_ACP_FAIL_INIT") == "1" {
				os.Exit(2)
			}
			if os.Getenv("FAKE_ACP_DELAY_INIT_MS") != "" {
				time.Sleep(150 * time.Millisecond)
			}
			inited = true
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      parsedID,
				"result": map[string]any{
					"protocolVersion": 1,
					"agentInfo":       map[string]any{"name": "fake-acp", "version": "1.0.0"},
					"agentCapabilities": map[string]any{
						"loadSession":     true,
						"mcpCapabilities": map[string]any{"http": true},
					},
					"_meta": map[string]any{"grokShell": true},
				},
			})

		case "ping_after_init":
			if !inited {
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"id":      parsedID,
					"error":   map[string]any{"code": -32000, "message": "before initialize"},
				})
				continue
			}
			writeJSON(map[string]any{"jsonrpc": "2.0", "id": parsedID, "result": map[string]any{"ok": true}})

		case "session/new":
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      parsedID,
				"result": map[string]any{
					"sessionId":  "sess-1",
					"mcpServers": msg.Params["mcpServers"],
				},
			})

		case "emit_oversized_and_hang":
			// Write >16 MiB without newline on stdout, then stay alive keeping stderr open.
			chunk := strings.Repeat("A", 1024*1024)
			for i := 0; i < 17; i++ {
				_, _ = os.Stdout.WriteString(chunk)
			}
			_, _ = os.Stdout.WriteString("\n")
			select {}

		case "wedge_stdin":
			// Acknowledge once, then stop reading stdin forever.
			writeJSON(map[string]any{"jsonrpc": "2.0", "id": parsedID, "result": map[string]any{"wedged": true}})
			select {}

		case "leader_exit_descendant_stderr":
			// Spawn a descendant in the same PGID that retains stderr (and closes stdout),
			// then exit leader immediately without replying to this RPC.
			sub := exec.Command("/bin/sleep", "5")
			sub.Stderr = os.Stderr
			_ = sub.Start()
			os.Exit(1)

		case "session/prompt":
			sid, _ := msg.Params["sessionId"].(string)
			prompt, _ := msg.Params["prompt"].([]any)
			text := ""
			if len(prompt) > 0 {
				if first, ok := prompt[0].(map[string]any); ok {
					text, _ = first["text"].(string)
				}
			}
			go func(id any, sid, text string) {
				if text == "need-permission" {
					mu.Lock()
					reqSeq++
					pid := reqSeq
					ch := make(chan map[string]any, 1)
					permWaiters[string(mustJSON(pid))] = ch
					mu.Unlock()

					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      pid,
						"method":  "session/request_permission",
						"params": map[string]any{
							"sessionId": sid,
							"toolCall":  map[string]any{"toolCallId": "tc-1", "title": "Bash"},
							"options":   []map[string]any{{"optionId": "allow_once", "name": "Allow", "kind": "allow_once"}},
						},
					})
					res := <-ch
					outcome, _ := res["outcome"].(map[string]any)
					optID, _ := outcome["optionId"].(string)
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sid,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "perm=" + optID},
							},
						},
					})
				}
				if text == "need-reverse" {
					mu.Lock()
					reqSeq++
					rid := reqSeq
					ch := make(chan map[string]any, 1)
					revWaiters[string(mustJSON(rid))] = ch
					mu.Unlock()

					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      rid,
						"method":  "_x.ai/ask_user_question",
						"params":  map[string]any{"question": "Proceed?"},
					})
					res := <-ch
					ans, _ := res["answer"].(string)
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"method":  "_x.ai/custom_note",
						"params":  map[string]any{"answer": ans},
					})
				}
				if text == "hang" {
					time.Sleep(5 * time.Second)
				}
				mu.Lock()
				wasCancelled := cancelled[sid]
				cancelled[sid] = false
				mu.Unlock()
				stopReason := "end_turn"
				if wasCancelled {
					stopReason = "cancelled"
				}
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"id":      id,
					"result":  map[string]any{"stopReason": stopReason},
				})
			}(parsedID, sid, text)

		case "session/cancel":
			sid, _ := msg.Params["sessionId"].(string)
			mu.Lock()
			cancelled[sid] = true
			mu.Unlock()

		case "slow":
			time.Sleep(2 * time.Second)
			writeJSON(map[string]any{"jsonrpc": "2.0", "id": parsedID, "result": map[string]any{"ok": true}})

		default:
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      parsedID,
				"error":   map[string]any{"code": -32601, "message": "Method not found"},
			})
		}
	}
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func TestStopFencesAdmittedStartup(t *testing.T) {
	c := NewClient(ClientOptions{BinaryPath: os.Args[0], Args: []string{"-test.run=^TestHelperProcess$"}, Env: []string{"GO_WANT_FAKE_ACP=1"}})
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

func TestStderrTailDuringStart(t *testing.T) {
	c := NewClient(ClientOptions{
		BinaryPath: os.Args[0], Args: []string{"-test.run=^TestHelperProcess$"},
		Env: append(os.Environ(), "GO_WANT_FAKE_ACP=1"),
	})
	defer c.Stop()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = c.StderrTail()
	}()
	_, err := c.EnsureStarted(t.Context())
	<-done
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	pp := c.pipe
	c.mu.Unlock()
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	for _, pipe := range []*os.File{pp.sp.Stdout.(*os.File), pp.sp.Stderr.(*os.File)} {
		if _, err := pipe.Stat(); !errors.Is(err, os.ErrClosed) {
			t.Errorf("parent read descriptor still open after Stop: %v", err)
		}
	}
}

func TestACPClientLifecycleAndCallbacks(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}

	var (
		mu          sync.Mutex
		updates     []string
		extNotif    string
		permSeen    bool
		reverseSeen bool
	)

	client := NewClient(ClientOptions{
		BinaryPath: exe,
		Args:       []string{"-test.run=^TestHelperProcess$"},
		Env:        append(os.Environ(), "GO_WANT_FAKE_ACP=1"),
		ClientInfo: ClientInfo{Name: "test-proxy", Version: "1.0.0"},
		InitMeta:   map[string]any{"clientIdentifier": "test-proxy"},
		OnSessionUpdate: func(n SessionNotification) {
			var u struct {
				Content struct {
					Text string `json:"text"`
				} `json:"content"`
			}
			_ = json.Unmarshal(n.Update, &u)
			mu.Lock()
			updates = append(updates, u.Content.Text)
			mu.Unlock()
		},
		OnNotification: func(method string, params json.RawMessage) {
			mu.Lock()
			extNotif = method + ":" + string(params)
			mu.Unlock()
		},
		PermissionHandler: func(req PermissionRequest) PermissionResponse {
			mu.Lock()
			permSeen = true
			mu.Unlock()
			return PermissionResponse{
				Outcome: map[string]any{"outcome": "selected", "optionId": req.Options[0].OptionID},
			}
		},
		RequestHandler: func(method string, params json.RawMessage) (any, error) {
			mu.Lock()
			reverseSeen = method == "_x.ai/ask_user_question"
			mu.Unlock()
			return map[string]any{"answer": "yes"}, nil
		},
	})
	defer func() { _ = client.Stop() }()

	ctx := context.Background()
	initResp, err := client.EnsureStarted(ctx)
	if err != nil {
		t.Fatalf("EnsureStarted failed: %v", err)
	}
	if initResp.ProtocolVersion != 1 || initResp.AgentInfo.Name != "fake-acp" {
		t.Fatalf("unexpected initResp: %+v", initResp)
	}
	if initResp.Meta["grokShell"] != true {
		t.Fatalf("expected _meta.grokShell=true, got %+v", initResp.Meta)
	}

	// session/new with MCP servers
	rawNew, err := client.Call(ctx, "session/new", map[string]any{
		"cwd":        "/tmp",
		"mcpServers": []map[string]any{{"type": "http", "name": "gian", "url": "http://127.0.0.1:1234/mcp", "headers": []any{}}},
	}, 5*time.Second)
	if err != nil {
		t.Fatalf("session/new failed: %v", err)
	}
	if !strings.Contains(string(rawNew), `"sess-1"`) || !strings.Contains(string(rawNew), `"gian"`) {
		t.Fatalf("unexpected session/new result: %s", string(rawNew))
	}

	// Permission roundtrip
	_, err = client.CallLong(ctx, "session/prompt", map[string]any{
		"sessionId": "sess-1",
		"prompt":    []map[string]any{{"type": "text", "text": "need-permission"}},
	})
	if err != nil {
		t.Fatalf("prompt need-permission failed: %v", err)
	}

	// Reverse extension request + extension notification
	_, err = client.CallLong(ctx, "session/prompt", map[string]any{
		"sessionId": "sess-1",
		"prompt":    []map[string]any{{"type": "text", "text": "need-reverse"}},
	})
	if err != nil {
		t.Fatalf("prompt need-reverse failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !permSeen {
		t.Fatalf("expected permission callback to fire")
	}
	if !reverseSeen {
		t.Fatalf("expected reverse request callback to fire")
	}
	if len(updates) != 1 || updates[0] != "perm=allow_once" {
		t.Fatalf("unexpected updates: %+v", updates)
	}
	if !strings.Contains(extNotif, "_x.ai/custom_note") || !strings.Contains(extNotif, `"yes"`) {
		t.Fatalf("unexpected extension notification: %s", extNotif)
	}
}

func TestACPClientTimeoutRetiresGeneration(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	stoppedCh := make(chan error, 1)
	client := NewClient(ClientOptions{
		BinaryPath: exe,
		Args:       []string{"-test.run=^TestHelperProcess$"},
		Env:        append(os.Environ(), "GO_WANT_FAKE_ACP=1"),
		OnRuntimeStopped: func(err error, _ string) {
			stoppedCh <- err
		},
	})
	defer func() { _ = client.Stop() }()

	_, err = client.Call(context.Background(), "slow", map[string]any{}, 100*time.Millisecond)
	var toErr *TimeoutError
	if !errors.As(err, &toErr) {
		t.Fatalf("expected TimeoutError, got %v", err)
	}
	select {
	case <-stoppedCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected OnRuntimeStopped after timeout retirement")
	}
	if client.Running() {
		t.Fatalf("expected client to be retired after timeout")
	}
}

func TestACPClientFramingErrorRetiresWithoutStderrDeadlock(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	stoppedCh := make(chan error, 1)
	client := NewClient(ClientOptions{
		BinaryPath:   exe,
		Args:         []string{"-test.run=^TestHelperProcess$"},
		Env:          append(os.Environ(), "GO_WANT_FAKE_ACP=1"),
		GracefulStop: 200 * time.Millisecond,
		OnRuntimeStopped: func(err error, _ string) {
			stoppedCh <- err
		},
	})
	defer func() { _ = client.Stop() }()

	if _, err := client.EnsureStarted(context.Background()); err != nil {
		t.Fatalf("EnsureStarted: %v", err)
	}
	_ = client.Notify("emit_oversized_and_hang", nil)
	select {
	case err := <-stoppedCh:
		if err == nil {
			t.Fatalf("expected non-nil error on framing overflow")
		}
	case <-time.After(4 * time.Second):
		t.Fatalf("deadlocked waiting for framing-error retirement")
	}
	if client.Running() {
		t.Fatalf("expected client to be retired after framing error")
	}
}

func TestACPClientWedgedChildBoundedNotify(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	client := NewClient(ClientOptions{
		BinaryPath:   exe,
		Args:         []string{"-test.run=^TestHelperProcess$"},
		Env:          append(os.Environ(), "GO_WANT_FAKE_ACP=1"),
		WriteTimeout: 150 * time.Millisecond,
		GracefulStop: 200 * time.Millisecond,
	})
	defer func() { _ = client.Stop() }()

	if _, err := client.EnsureStarted(context.Background()); err != nil {
		t.Fatalf("EnsureStarted: %v", err)
	}
	if _, err := client.Call(context.Background(), "wedge_stdin", nil, 2*time.Second); err != nil {
		t.Fatalf("wedge_stdin: %v", err)
	}
	// Fill OS pipe buffer + writeCh with large notifications; Notify (using context.Background)
	// must hit the bounded WriteTimeout rather than blocking forever.
	blob := strings.Repeat("x", 64*1024)
	start := time.Now()
	var gotErr error
	for i := 0; i < 400; i++ {
		if err := client.Notify("noop", map[string]any{"blob": blob}); err != nil {
			gotErr = err
			break
		}
		if time.Since(start) > 3*time.Second {
			t.Fatalf("Notify did not fail bounded on wedged child")
		}
	}
	if gotErr == nil {
		t.Fatalf("expected bounded write queue error on wedged child")
	}
}

func TestACPClientLeaderExitWithDescendantHoldingStderr(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	client := NewClient(ClientOptions{
		BinaryPath:   exe,
		Args:         []string{"-test.run=^TestHelperProcess$"},
		Env:          append(os.Environ(), "GO_WANT_FAKE_ACP=1"),
		GracefulStop: 100 * time.Millisecond,
	})
	defer func() { _ = client.Stop() }()

	if _, err := client.EnsureStarted(context.Background()); err != nil {
		t.Fatalf("EnsureStarted: %v", err)
	}
	start := time.Now()
	_, err = client.CallLong(context.Background(), "leader_exit_descendant_stderr", nil)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("expected error when leader exits")
	}
	if elapsed > 600*time.Millisecond {
		t.Fatalf("P1-H violation: CallLong stalled for %v despite 100ms grace when descendant held stderr", elapsed)
	}
}

func TestACPClientWriteTimeoutEarlierThanContextDeadline(t *testing.T) {
	pp := &procPipe{
		writeCh:      make(chan []byte, 1),
		stopCh:       make(chan struct{}),
		writeTimeout: 20 * time.Millisecond,
	}
	pp.writeCh <- []byte("fill\n")

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := pp.enqueue(ctx, []byte("second\n"))
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "write queue full") {
		t.Fatalf("expected write queue full error, got: %v", err)
	}
	if elapsed >= 150*time.Millisecond {
		t.Fatalf("P2-C violation: enqueue waited %v instead of respecting 20ms WriteTimeout", elapsed)
	}
}

// TestACPClientRetireNotifiesBeforeReleasingPendingAndBlocksGenerationCalls verifies P0-1:
//  1. OnRuntimeStopped fires strictly BEFORE pending DispatchLongOnGeneration waiters receive errors.
//  2. Subsequent CallOnGeneration / DispatchLongOnGeneration on the dead generation fail immediately
//     with ErrGenerationRetired without ever respawning a child.
func TestACPClientRetireNotifiesBeforeReleasingPendingAndBlocksGenerationCalls(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var order []string
	client := NewClient(ClientOptions{
		BinaryPath:   exe,
		Args:         []string{"-test.run=^TestHelperProcess$"},
		Env:          append(os.Environ(), "GO_WANT_FAKE_ACP=1"),
		GracefulStop: 100 * time.Millisecond,
		OnRuntimeStopped: func(err error, _ string) {
			mu.Lock()
			order = append(order, "stopped")
			mu.Unlock()
		},
	})
	defer func() { _ = client.Stop() }()

	if _, err := client.EnsureStarted(context.Background()); err != nil {
		t.Fatalf("EnsureStarted: %v", err)
	}
	gen := client.ActiveGeneration()
	if gen <= 0 {
		t.Fatalf("expected positive ActiveGeneration, got %d", gen)
	}
	outCh, err := client.DispatchLongOnGeneration(context.Background(), gen, "leader_exit_descendant_stderr", nil)
	if err != nil {
		t.Fatalf("DispatchLongOnGeneration: %v", err)
	}
	out := <-outCh
	if out.Err == nil {
		t.Fatal("expected error from retired generation call")
	}
	mu.Lock()
	order = append(order, "pending_released")
	gotOrder := append([]string(nil), order...)
	mu.Unlock()

	if len(gotOrder) < 2 || gotOrder[0] != "stopped" || gotOrder[1] != "pending_released" {
		t.Fatalf("P0-1 violation: expected OnRuntimeStopped before pending waiter release, got order: %v", gotOrder)
	}
	if client.ActiveGeneration() != 0 {
		t.Fatalf("P0-1 violation: expected ActiveGeneration()==0 after retirement, got %d", client.ActiveGeneration())
	}
	if _, err := client.CallOnGeneration(context.Background(), gen, "initialize", nil, time.Second); !errors.Is(err, ErrGenerationRetired) {
		t.Fatalf("P0-1 violation: expected ErrGenerationRetired on CallOnGeneration, got: %v", err)
	}
	if _, err := client.DispatchLongOnGeneration(context.Background(), gen, "session/prompt", nil); !errors.Is(err, ErrGenerationRetired) {
		t.Fatalf("P0-1 violation: expected ErrGenerationRetired on DispatchLongOnGeneration, got: %v", err)
	}
	if client.Running() {
		t.Fatalf("P0-1 violation: generation-pinned calls must never respawn a stopped child")
	}
}

// TestACPClientRound5GenerationCallsRejectBeforeInitialize reproduces P2-3:
// While a new child generation is still completing its `initialize` handshake
// (Running()==false), ActiveGeneration() MUST return 0 and generation-bound RPCs
// MUST fail immediately with ErrGenerationRetired instead of sending before initialize.
func TestACPClientRound5GenerationCallsRejectBeforeInitialize(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	client := NewClient(ClientOptions{
		BinaryPath:   exe,
		Args:         []string{"-test.run=^TestHelperProcess$"},
		Env:          append(os.Environ(), "GO_WANT_FAKE_ACP=1", "FAKE_ACP_DELAY_INIT_MS=150"),
		GracefulStop: 100 * time.Millisecond,
	})
	defer func() { _ = client.Stop() }()

	done := make(chan error, 1)
	go func() {
		_, err := client.EnsureStarted(context.Background())
		done <- err
	}()

	// Wait until child generation is incremented while initialize is still in flight.
	deadline := time.Now().Add(2 * time.Second)
	for client.Generation() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	gen := client.Generation()
	if gen == 0 {
		t.Fatal("timed out waiting for generation to increment during startup")
	}
	if !client.Running() {
		if ag := client.ActiveGeneration(); ag != 0 {
			t.Fatalf("P2-3 violation: ActiveGeneration() returned %d while Running()==false", ag)
		}
		if _, err := client.CallOnGeneration(context.Background(), gen, "ping_after_init", nil, time.Second); !errors.Is(err, ErrGenerationRetired) {
			t.Fatalf("P2-3 violation: CallOnGeneration dispatched before initialize: %v", err)
		}
		if _, err := client.DispatchLongOnGeneration(context.Background(), gen, "ping_after_init", nil); !errors.Is(err, ErrGenerationRetired) {
			t.Fatalf("P2-3 violation: DispatchLongOnGeneration dispatched before initialize: %v", err)
		}
		if err := client.NotifyOnGeneration(gen, "ping_after_init", nil); !errors.Is(err, ErrGenerationRetired) {
			t.Fatalf("P2-3 violation: NotifyOnGeneration dispatched before initialize: %v", err)
		}
	}
	if err := <-done; err != nil {
		t.Fatalf("EnsureStarted failed: %v", err)
	}
	if client.ActiveGeneration() != gen {
		t.Fatalf("expected ActiveGeneration()==%d after initialize, got %d", gen, client.ActiveGeneration())
	}
}

// TestACPClientRound5InitFailureOnRuntimeStoppedReentryDoesNotStall reproduces P2-4:
// When a child exits during `initialize` and OnRuntimeStopped synchronously calls
// EnsureStarted, neither outer EnsureStarted nor the callback may deadlock/stall on c.starting.
func TestACPClientRound5InitFailureOnRuntimeStoppedReentryDoesNotStall(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	reentryDone := make(chan time.Duration, 1)
	var client *Client
	var once sync.Once
	client = NewClient(ClientOptions{
		BinaryPath:   exe,
		Args:         []string{"-test.run=^TestHelperProcess$"},
		Env:          append(os.Environ(), "GO_WANT_FAKE_ACP=1", "FAKE_ACP_FAIL_INIT=1"),
		GracefulStop: 100 * time.Millisecond,
		OnRuntimeStopped: func(error, string) {
			once.Do(func() {
				s := time.Now()
				ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
				defer cancel()
				_, _ = client.EnsureStarted(ctx)
				reentryDone <- time.Since(s)
			})
		},
	})
	defer func() { _ = client.Stop() }()

	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = client.EnsureStarted(ctx)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected EnsureStarted to fail when child exits during initialize")
	}
	if elapsed >= 300*time.Millisecond {
		t.Fatalf("P2-4 violation: outer EnsureStarted stalled %v waiting on re-entrant OnRuntimeStopped", elapsed)
	}
	select {
	case reElapsed := <-reentryDone:
		if reElapsed >= 300*time.Millisecond {
			t.Fatalf("P2-4 violation: re-entrant EnsureStarted stalled %v on c.starting", reElapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnRuntimeStopped re-entry to complete")
	}
}
