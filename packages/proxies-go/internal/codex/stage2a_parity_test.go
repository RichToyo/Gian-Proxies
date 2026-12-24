package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

type recordedNotif struct {
	Method string
	Params map[string]any
	Data   map[string]any
}

type stage2aCollector struct {
	mu    sync.Mutex
	items []recordedNotif
	ch    chan recordedNotif
}

func newStage2ACollector() *stage2aCollector {
	return &stage2aCollector{ch: make(chan recordedNotif, 256)}
}

func (c *stage2aCollector) emit(method string, rawParams any) {
	b, _ := json.Marshal(rawParams)
	var pm map[string]any
	_ = json.Unmarshal(b, &pm)
	dm, _ := pm["data"].(map[string]any)
	item := recordedNotif{Method: method, Params: pm, Data: dm}
	c.mu.Lock()
	c.items = append(c.items, item)
	c.mu.Unlock()
	select {
	case c.ch <- item:
	default:
	}
}

func (c *stage2aCollector) snapshot() []recordedNotif {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]recordedNotif, len(c.items))
	copy(out, c.items)
	return out
}

func (c *stage2aCollector) waitFor(t *testing.T, timeout time.Duration, pred func(recordedNotif) bool) recordedNotif {
	t.Helper()
	deadline := time.After(timeout)
	for {
		for _, item := range c.snapshot() {
			if pred(item) {
				return item
			}
		}
		select {
		case item := <-c.ch:
			if pred(item) {
				return item
			}
		case <-deadline:
			t.Fatalf("timed out waiting for matching notification; seen=%v", c.snapshot())
		}
	}
}

func writeCustomFakeCodexScript(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-codex")
	content := "#!/bin/sh\n" + body + "\n"
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatalf("write fake codex script: %v", err)
	}
	return script
}

func initStage2AProxy(t *testing.T, p *Proxy) proxysdk.InitializeResult {
	t.Helper()
	res, err := p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3","2.2"]},"host":{"name":"gian-test","version":"0.8.0"}}`),
	})
	if err != nil {
		t.Fatalf("initialize failed: %v", err)
	}
	return res.(proxysdk.InitializeResult)
}

func mustCallProxy(t *testing.T, p *Proxy, method string, params any) any {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal %s: %v", method, err)
	}
	res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: method, Params: raw})
	if err != nil {
		t.Fatalf("%s failed: %v", method, err)
	}
	return res
}

func callProxyExpectErr(t *testing.T, p *Proxy, method string, params any) error {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatalf("marshal %s: %v", method, err)
	}
	_, err = p.handle(context.Background(), proxysdk.WireRequest{Method: method, Params: raw})
	if err == nil {
		t.Fatalf("expected error from %s, got nil", method)
	}
	return err
}

// Item 6: Version pin sync (0.4.6).
func TestStage2A_VersionPin046(t *testing.T) {
	if PluginVersion != "0.8.1" {
		t.Fatalf("expected PluginVersion 0.8.1, got %q", PluginVersion)
	}
	col := newStage2ACollector()
	p, err := NewProxy(ProxyOptions{
		BinaryPath: makeFakeCodexScript(t),
		DataDir:    t.TempDir(),
		Emit:       col.emit,
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()
	initRes := initStage2AProxy(t, p)
	if initRes.Plugin.Version != "0.8.1" {
		t.Fatalf("expected initialize plugin.version 0.8.1, got %q", initRes.Plugin.Version)
	}
}

// Item 5 (CX-P0-5): runtime.discover emits schema-valid source "configured" (never "override").
func TestStage2A_CX_P0_5_RuntimeDiscoverConfiguredSource(t *testing.T) {
	dir := t.TempDir()
	binRuntime := filepath.Join(dir, "codex-runtime-bin")
	binCLI := filepath.Join(dir, "codex-cli-path")
	binEnv := filepath.Join(dir, "codex-bin")
	pathDir := filepath.Join(dir, "pathbin")
	if err := os.MkdirAll(pathDir, 0o755); err != nil {
		t.Fatal(err)
	}
	binPath := filepath.Join(pathDir, "codex")
	for _, f := range []string{binRuntime, binCLI, binEnv, binPath} {
		if err := os.WriteFile(f, []byte("#!/bin/sh\necho 0.177.4\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	env := map[string]string{
		proxysdk.RuntimeBinEnv: binRuntime,
		"CODEX_CLI_PATH":       binCLI,
		"CODEX_BIN":            binEnv,
		"PATH":                 pathDir,
		"HOME":                 dir,
	}
	res, err := Discover(context.Background(), func(k string) string { return env[k] })
	if err != nil {
		t.Fatalf("Discover failed: %v", err)
	}
	validSources := map[string]bool{
		"configured":      true,
		"official-user":   true,
		"official-system": true,
		"path":            true,
	}
	configuredCount := 0
	for _, c := range res.Candidates {
		if !validSources[c.Source] {
			t.Fatalf("invalid runtime.discover candidate source %q for %s", c.Source, c.Path)
		}
		if c.Path == binRuntime || c.Path == binCLI || c.Path == binEnv {
			if c.Source != "configured" {
				t.Fatalf("expected source=\"configured\" for %s, got %q", c.Path, c.Source)
			}
			configuredCount++
		}
	}
	if configuredCount != 3 {
		t.Fatalf("expected 3 configured candidates, got %d (%+v)", configuredCount, res.Candidates)
	}
}

// Item 1 (CX-P0-1): Restore all 4 turn.interrupt guarantees from legacy commit 9377fc19.
func TestStage2A_CX_P0_1_TurnInterruptAllFourGuarantees(t *testing.T) {
	if defaultInterruptAckTimeout != 5*time.Second {
		t.Fatalf("expected defaultInterruptAckTimeout=5s, got %s", defaultInterruptAckTimeout)
	}

	// Subtest 1: Host-initiated interrupt maps to "interrupted" even when Codex
	// sends turn/completed (with status "cancelled" or "interrupted") BEFORE replying
	// to turn/interrupt, whereas Codex-initiated stop without Host request maps to "cancelled".
	t.Run("host_stop_maps_to_interrupted_before_rpc_reply", func(t *testing.T) {
		if got := mapCodexStopReason("cancelled", "cancelled", true); got != "interrupted" {
			t.Fatalf("expected Host-requested cancelled -> interrupted, got %q", got)
		}
		if got := mapCodexStopReason("", "interrupted", true); got != "interrupted" {
			t.Fatalf("expected Host-requested interrupted -> interrupted, got %q", got)
		}
		if got := mapCodexStopReason("cancelled", "cancelled", false); got != "cancelled" {
			t.Fatalf("expected Codex-initiated cancelled -> cancelled, got %q", got)
		}
		if got := mapCodexStopReason("end_turn", "completed", true); got != "completed" {
			t.Fatalf("expected normal end_turn beating interrupt -> completed, got %q", got)
		}

		// End-to-end: Codex emits turn/completed(status=cancelled) BEFORE replying to turn/interrupt.
		script := writeCustomFakeCodexScript(t, `
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"id":%s,"result":{"ok":true}}\n' "$id"
      ;;
    *'"method":"thread/start"'*)
      printf '{"id":%s,"result":{"thread":{"id":"thr-early"},"sandbox":{"type":"workspaceWrite"},"approvalPolicy":"on-request","approvalsReviewer":"user"}}\n' "$id"
      ;;
    *'"method":"turn/start"'*)
      printf '{"id":%s,"result":{"turn":{"id":"codex-turn-early"}}}\n' "$id"
      printf '{"method":"turn/started","params":{"threadId":"thr-early","turn":{"id":"codex-turn-early"}}}\n'
      ;;
    *'"method":"turn/interrupt"'*)
      # Emit turn/completed BEFORE answering turn/interrupt, using status="cancelled".
      printf '{"method":"turn/completed","params":{"threadId":"thr-early","turn":{"id":"codex-turn-early","status":"cancelled"}}}\n'
      sleep 0.05
      printf '{"id":%s,"result":{"ok":true}}\n' "$id"
      ;;
  esac
done
`)
		col := newStage2ACollector()
		p, err := NewProxy(ProxyOptions{BinaryPath: script, DataDir: t.TempDir(), Emit: col.emit})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		defer func() { _ = p.Close() }()
		initStage2AProxy(t, p)

		sRes := mustCallProxy(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "s-early", "workspace": map[string]any{"cwd": t.TempDir()}, "config": map[string]any{},
		}).(proxysdk.SessionResult)
		mustCallProxy(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "s-early", "streamId": sRes.Session.StreamID, "turnId": "host-t-early",
			"input": []map[string]any{{"type": "text", "text": "work"}}, "config": map[string]any{},
		})
		mustCallProxy(t, p, proxysdk.MethodTurnInterrupt, map[string]any{
			"sessionId": "s-early", "streamId": sRes.Session.StreamID, "turnId": "host-t-early",
		})
		comp := col.waitFor(t, 2*time.Second, func(n recordedNotif) bool {
			return n.Method == proxysdk.NotifyTurnCompleted
		})
		if comp.Data["stopReason"] != "interrupted" {
			t.Fatalf("expected stopReason=interrupted when Host interrupted, got %v", comp.Data)
		}
	})

	// Subtest 2: turn.interrupt overtaking in-flight turn/start waits for real Codex turnId
	// (and aborts cleanly if turn/start fails).
	t.Run("interrupt_overtakes_inflight_turn_start", func(t *testing.T) {
		logFile := filepath.Join(t.TempDir(), "rpc.log")
		gateFile := filepath.Join(t.TempDir(), "gate")
		script := writeCustomFakeCodexScript(t, fmt.Sprintf(`
LOG=%q
GATE=%q
while IFS= read -r line; do
  id=$(printf '%%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"id":%%s,"result":{"ok":true}}\n' "$id"
      ;;
    *'"method":"thread/start"'*)
      printf '{"id":%%s,"result":{"thread":{"id":"thr-race"},"sandbox":{"type":"workspaceWrite"},"approvalPolicy":"on-request","approvalsReviewer":"user"}}\n' "$id"
      ;;
    *'"method":"turn/start"'*)
      printf '%%s\n' "$line" >> "$LOG"
      case "$line" in
        *'"text":"fail-start"'*)
          while [ ! -f "$GATE" ]; do sleep 0.01; done
          printf '{"id":%%s,"error":{"code":-32000,"message":"start failed"}}\n' "$id"
          ;;
        *)
          while [ ! -f "$GATE" ]; do sleep 0.01; done
          printf '{"id":%%s,"result":{"turn":{"id":"codex-real-99"}}}\n' "$id"
          printf '{"method":"turn/started","params":{"threadId":"thr-race","turn":{"id":"codex-real-99"}}}\n'
          ;;
      esac
      ;;
    *'"method":"turn/interrupt"'*)
      printf '%%s\n' "$line" >> "$LOG"
      printf '{"method":"turn/completed","params":{"threadId":"thr-race","turn":{"id":"codex-real-99","status":"interrupted"}}}\n'
      printf '{"id":%%s,"result":{"ok":true}}\n' "$id"
      ;;
  esac
done
`, logFile, gateFile))
		col := newStage2ACollector()
		p, err := NewProxy(ProxyOptions{BinaryPath: script, DataDir: t.TempDir(), Emit: col.emit})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		defer func() { _ = p.Close() }()
		initStage2AProxy(t, p)

		sRes := mustCallProxy(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "s-race", "workspace": map[string]any{"cwd": t.TempDir()}, "config": map[string]any{},
		}).(proxysdk.SessionResult)
		streamID := sRes.Session.StreamID

		startDone := make(chan error, 1)
		go func() {
			raw, _ := json.Marshal(map[string]any{
				"sessionId": "s-race", "streamId": streamID, "turnId": "host-uuid-turn-1",
				"input": []map[string]any{{"type": "text", "text": "slow-start"}}, "config": map[string]any{},
			})
			_, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnStart, Params: raw})
			startDone <- err
		}()

		// Wait until turn/start is in flight (sess.turnStarting == true).
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			p.mu.Lock()
			inFlight := p.sessions["s-race"].turnStarting
			p.mu.Unlock()
			if inFlight {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		intDone := make(chan error, 1)
		go func() {
			raw, _ := json.Marshal(map[string]any{
				"sessionId": "s-race", "streamId": streamID, "turnId": "host-uuid-turn-1",
			})
			_, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnInterrupt, Params: raw})
			intDone <- err
		}()

		// Brief pause proves turn/interrupt is NOT sent prematurely while turn/start is gated.
		time.Sleep(40 * time.Millisecond)
		if b, _ := os.ReadFile(logFile); strings.Contains(string(b), "turn/interrupt") {
			t.Fatalf("turn/interrupt was sent before turn/start settled: %s", string(b))
		}

		// Release turn/start gate.
		if err := os.WriteFile(gateFile, []byte("go"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := <-startDone; err != nil {
			t.Fatalf("turn.start failed: %v", err)
		}
		if err := <-intDone; err != nil {
			t.Fatalf("turn.interrupt failed: %v", err)
		}

		b, _ := os.ReadFile(logFile)
		if !strings.Contains(string(b), `"turnId":"codex-real-99"`) {
			t.Fatalf("expected turn/interrupt with real provider turnId codex-real-99, log=%s", string(b))
		}
		if strings.Contains(string(b), `"turnId":"host-uuid-turn-1"`) {
			t.Fatalf("turn/interrupt must NEVER send Host UUID, log=%s", string(b))
		}

		// Now verify clean abort when turn/start fails while turn.interrupt is waiting.
		_ = os.Remove(gateFile)
		_ = os.Remove(logFile)
		startFailDone := make(chan error, 1)
		go func() {
			raw, _ := json.Marshal(map[string]any{
				"sessionId": "s-race", "streamId": streamID, "turnId": "host-uuid-turn-2",
				"input": []map[string]any{{"type": "text", "text": "fail-start"}}, "config": map[string]any{},
			})
			_, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnStart, Params: raw})
			startFailDone <- err
		}()
		deadline = time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			p.mu.Lock()
			inFlight := p.sessions["s-race"].turnStarting
			p.mu.Unlock()
			if inFlight {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		intFailDone := make(chan error, 1)
		go func() {
			raw, _ := json.Marshal(map[string]any{
				"sessionId": "s-race", "streamId": streamID, "turnId": "host-uuid-turn-2",
			})
			_, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnInterrupt, Params: raw})
			intFailDone <- err
		}()
		time.Sleep(30 * time.Millisecond)
		_ = os.WriteFile(gateFile, []byte("go"), 0o600)
		if err := <-startFailDone; err == nil {
			t.Fatal("expected turn.start error")
		}
		if err := <-intFailDone; err == nil {
			t.Fatal("expected turn.interrupt error when turn/start failed")
		}
		if b2, _ := os.ReadFile(logFile); strings.Contains(string(b2), "turn/interrupt") {
			t.Fatalf("must NOT send turn/interrupt after turn/start fails: %s", string(b2))
		}
	})

	// Subtest 3: 5s ack window returns promptly, background RPC timeout triggers
	// forceStopTurn + detachedThreads + thread/unsubscribe, sibling session stays
	// healthy, and next turn auto-resumes the detached thread!
	t.Run("ack_window_and_force_stop_recovery_with_auto_resume", func(t *testing.T) {
		logFile := filepath.Join(t.TempDir(), "rpc.log")
		script := writeCustomFakeCodexScript(t, fmt.Sprintf(`
LOG=%q
count=0
while IFS= read -r line; do
  id=$(printf '%%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"id":%%s,"result":{"ok":true}}\n' "$id"
      ;;
    *'"method":"config/read"'*)
      printf '{"id":%%s,"result":{"config":{}}}\n' "$id"
      ;;
    *'"method":"thread/start"'*)
      count=$((count + 1))
      printf '{"id":%%s,"result":{"thread":{"id":"thr-%%d"},"sandbox":{"type":"workspaceWrite"},"approvalPolicy":"on-request","approvalsReviewer":"user"}}\n' "$id" "$count"
      ;;
    *'"method":"thread/resume"'*)
      printf '%%s\n' "$line" >> "$LOG"
      tid=$(printf '%%s\n' "$line" | sed -n 's/.*"threadId":"\([^"]*\)".*/\1/p')
      printf '{"id":%%s,"result":{"thread":{"id":"%%s"},"sandbox":{"type":"workspaceWrite"},"approvalPolicy":"on-request","approvalsReviewer":"user"}}\n' "$id" "$tid"
      ;;
    *'"method":"thread/unsubscribe"'*)
      printf '%%s\n' "$line" >> "$LOG"
      printf '{"id":%%s,"result":{"ok":true}}\n' "$id"
      ;;
    *'"method":"turn/start"'*)
      printf '%%s\n' "$line" >> "$LOG"
      tid=$(printf '%%s\n' "$line" | sed -n 's/.*"threadId":"\([^"]*\)".*/\1/p')
      case "$line" in
        *'"text":"after-recovery"'*)
          printf '{"id":%%s,"result":{"turn":{"id":"turn-recovered"}}}\n' "$id"
          printf '{"method":"turn/started","params":{"threadId":"%%s","turn":{"id":"turn-recovered"}}}\n' "$tid"
          printf '{"method":"item/agentMessage/delta","params":{"threadId":"%%s","turnId":"turn-recovered","itemId":"m-rec","delta":"recovered ok"}}\n' "$tid"
          printf '{"method":"turn/completed","params":{"threadId":"%%s","turn":{"id":"turn-recovered","status":"completed","stopReason":"end_turn"}}}\n' "$tid"
          ;;
        *'"text":"healthy-work"'*)
          printf '{"id":%%s,"result":{"turn":{"id":"turn-healthy"}}}\n' "$id"
          printf '{"method":"turn/started","params":{"threadId":"%%s","turn":{"id":"turn-healthy"}}}\n' "$tid"
          ;;
        *)
          printf '{"id":%%s,"result":{"turn":{"id":"turn-stuck"}}}\n' "$id"
          printf '{"method":"turn/started","params":{"threadId":"%%s","turn":{"id":"turn-stuck"}}}\n' "$tid"
          printf '{"method":"item/agentMessage/delta","params":{"threadId":"%%s","turnId":"turn-stuck","itemId":"m-stuck","delta":"partial text"}}\n' "$tid"
          ;;
      esac
      ;;
    *'"method":"turn/interrupt"'*)
      # Intentionally never answer turn/interrupt to trigger ack window then forceStopTurn.
      printf '%%s\n' "$line" >> "$LOG"
      ;;
  esac
done
`, logFile))

		col := newStage2ACollector()
		p, err := NewProxy(ProxyOptions{
			BinaryPath:          script,
			DataDir:             t.TempDir(),
			Emit:                col.emit,
			InterruptAckTimeout: 40 * time.Millisecond,
			InterruptTimeout:    160 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		defer func() { _ = p.Close() }()
		initStage2AProxy(t, p)

		sStuck := mustCallProxy(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "stuck", "workspace": map[string]any{"cwd": t.TempDir()}, "config": map[string]any{},
		}).(proxysdk.SessionResult)
		sHealthy := mustCallProxy(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "healthy", "workspace": map[string]any{"cwd": t.TempDir()}, "config": map[string]any{},
		}).(proxysdk.SessionResult)

		mustCallProxy(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "stuck", "streamId": sStuck.Session.StreamID, "turnId": "t-stuck",
			"input": []map[string]any{{"type": "text", "text": "stuck-work"}}, "config": map[string]any{},
		})
		mustCallProxy(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "healthy", "streamId": sHealthy.Session.StreamID, "turnId": "t-healthy",
			"input": []map[string]any{{"type": "text", "text": "healthy-work"}}, "config": map[string]any{},
		})
		col.waitFor(t, 2*time.Second, func(n recordedNotif) bool {
			return n.Method == proxysdk.NotifyContentDelta && n.Params["sessionId"] == "stuck"
		})

		started := time.Now()
		res := mustCallProxy(t, p, proxysdk.MethodTurnInterrupt, map[string]any{
			"sessionId": "stuck", "streamId": sStuck.Session.StreamID, "turnId": "t-stuck",
		}).(proxysdk.AcceptedTurnResult)
		elapsed := time.Since(started)
		if !res.Accepted {
			t.Fatal("expected accepted:true after ack window")
		}
		if elapsed > 120*time.Millisecond {
			t.Fatalf("expected turn.interrupt to answer at ~40ms ack window, took %s", elapsed)
		}

		// Wait for background forceStopTurn once 160ms RPC budget expires.
		comp := col.waitFor(t, 2*time.Second, func(n recordedNotif) bool {
			return n.Method == proxysdk.NotifyTurnCompleted && n.Params["sessionId"] == "stuck"
		})
		if comp.Data["stopReason"] != "interrupted" {
			t.Fatalf("expected forceStopTurn stopReason=interrupted, got %v", comp.Data)
		}
		// Verify warning notice and accumulated content.completed were emitted.
		var sawNotice, sawContent bool
		for _, n := range col.snapshot() {
			if n.Params["sessionId"] != "stuck" {
				continue
			}
			if n.Method == proxysdk.NotifyActivityUpdated && n.Data["kind"] == "notice" {
				raw, _ := json.Marshal(n.Data)
				if strings.Contains(string(raw), "interruptUnconfirmed") && strings.Contains(string(raw), "did not confirm the stop") {
					sawNotice = true
				}
			}
			if n.Method == proxysdk.NotifyContentCompleted && n.Data["content"] == "partial text" {
				sawContent = true
			}
		}
		if !sawNotice {
			t.Fatalf("expected interruptUnconfirmed warning notice before forceStopTurn completion")
		}
		if !sawContent {
			t.Fatalf("expected content.completed with accumulated text on forceStopTurn")
		}

		// Sibling session "healthy" must still have its active turn untouched!
		p.mu.Lock()
		healthyActive := p.sessions["healthy"].activeTurn != nil
		stuckDetached := p.detachedThreads[sStuck.Session.NativeSession.ID]
		p.mu.Unlock()
		if !healthyActive {
			t.Fatal("sibling healthy session turn must stay active after forceStopTurn on stuck thread")
		}
		if !stuckDetached {
			t.Fatal("stuck thread must be marked in detachedThreads after forceStopTurn")
		}

		// Next turn on "stuck" must automatically call thread/resume before turn/start!
		mustCallProxy(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "stuck", "streamId": sStuck.Session.StreamID, "turnId": "t-stuck-2",
			"input": []map[string]any{{"type": "text", "text": "after-recovery"}}, "config": map[string]any{},
		})
		col.waitFor(t, 2*time.Second, func(n recordedNotif) bool {
			return n.Method == proxysdk.NotifyTurnCompleted && n.Params["sessionId"] == "stuck" && n.Params["turnId"] == "t-stuck-2"
		})
		logBytes, _ := os.ReadFile(logFile)
		logStr := string(logBytes)
		if !strings.Contains(logStr, `"method":"thread/unsubscribe"`) {
			t.Fatalf("expected thread/unsubscribe during forceStopTurn, log=%s", logStr)
		}
		if !strings.Contains(logStr, `"method":"thread/resume"`) {
			t.Fatalf("expected auto thread/resume before next turn, log=%s", logStr)
		}
	})
}

// Item 2 (CX-P0-2): session.native.list numeric updatedAt, preview fallback, pagination, and disk rollout fallback.
func TestStage2A_CX_P0_2_SessionNativeListParity(t *testing.T) {
	t.Run("numeric_updatedAt_preview_fallback_and_pagination", func(t *testing.T) {
		longPreview := strings.Repeat("\u20ac", 130)
		targetCWD := filepath.Join(t.TempDir(), "repo")
		script := writeCustomFakeCodexScript(t, fmt.Sprintf(`
while IFS= read -r line; do
  id=$(printf '%%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"id":%%s,"result":{"ok":true}}\n' "$id"
      ;;
    *'"method":"thread/list"'*)
      case "$line" in
        *'"cursor":"p2"'*)
          printf '{"id":%%s,"result":{"data":[{"id":"thr-3","title":"Title Only","cwd":%q,"updatedAt":"2026-01-02T03:04:05Z"},{"id":"thr-4","preview":%q,"cwd":%q,"updatedAt":1741000120}],"nextCursor":null}}\n' "$id"
          ;;
        *)
          printf '{"id":%%s,"result":{"data":[{"id":"thr-1","name":"Named Thread","preview":"ignored","cwd":%q,"updatedAt":1741000000},{"id":"thr-2","name":"","title":"","preview":"  Hello   from   preview  ","cwd":%q,"updatedAt":1741000060.5},{"id":"thr-other","name":"Other Repo","cwd":"/other/repo","updatedAt":1741000090}],"nextCursor":"p2"}}\n' "$id"
          ;;
      esac
      ;;
  esac
done
`, targetCWD, longPreview, targetCWD, targetCWD, targetCWD))

		col := newStage2ACollector()
		p, err := NewProxy(ProxyOptions{BinaryPath: script, DataDir: t.TempDir(), Emit: col.emit})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		defer func() { _ = p.Close() }()
		initStage2AProxy(t, p)

		// Page 1 (limit=2)
		page1 := mustCallProxy(t, p, proxysdk.MethodSessionNativeList, map[string]any{
			"cwd": targetCWD, "limit": 2,
		}).(proxysdk.SessionNativeListResult)
		if len(page1.Sessions) != 2 {
			t.Fatalf("expected 2 sessions on page 1, got %+v", page1.Sessions)
		}
		if page1.NextCursor == nil || *page1.NextCursor != "2" {
			t.Fatalf("expected nextCursor=2, got %v", page1.NextCursor)
		}
		if page1.Sessions[0].ID != "thr-1" || page1.Sessions[0].DisplayName != "Named Thread" || page1.Sessions[0].UpdatedAt != "2025-03-03T11:06:40Z" {
			t.Fatalf("unexpected session 0: %+v", page1.Sessions[0])
		}
		if page1.Sessions[1].ID != "thr-2" || page1.Sessions[1].DisplayName != "Hello from preview" || page1.Sessions[1].UpdatedAt != "2025-03-03T11:07:40.5Z" {
			t.Fatalf("unexpected session 1: %+v", page1.Sessions[1])
		}

		// Page 2 (cursor="2", limit=2)
		page2 := mustCallProxy(t, p, proxysdk.MethodSessionNativeList, map[string]any{
			"cwd": targetCWD, "limit": 2, "cursor": *page1.NextCursor,
		}).(proxysdk.SessionNativeListResult)
		if len(page2.Sessions) != 2 {
			t.Fatalf("expected 2 sessions on page 2, got %+v", page2.Sessions)
		}
		if page2.NextCursor != nil {
			t.Fatalf("expected nil nextCursor on final page, got %q", *page2.NextCursor)
		}
		if page2.Sessions[0].ID != "thr-3" || page2.Sessions[0].DisplayName != "Title Only" || page2.Sessions[0].UpdatedAt != "2026-01-02T03:04:05Z" {
			t.Fatalf("unexpected session 2: %+v", page2.Sessions[0])
		}
		if page2.Sessions[1].ID != "thr-4" || !strings.HasSuffix(page2.Sessions[1].DisplayName, "...") || !utf8.ValidString(page2.Sessions[1].DisplayName) {
			t.Fatalf("unexpected long preview truncation: %+v", page2.Sessions[1])
		}
		if utf8.RuneCountInString(page2.Sessions[1].DisplayName) != 120 {
			t.Fatalf("expected 120-rune preview truncation, got %d runes", utf8.RuneCountInString(page2.Sessions[1].DisplayName))
		}
	})

	t.Run("disk_rollout_fallback_on_empty_or_rpc_error", func(t *testing.T) {
		codexHome := t.TempDir()
		repoCWD := filepath.Join(t.TempDir(), "my-repo")
		sessDir := filepath.Join(codexHome, "sessions", "2026", "03")
		if err := os.MkdirAll(sessDir, 0o755); err != nil {
			t.Fatal(err)
		}
		f1 := filepath.Join(sessDir, "rollout-2026-03-01-thr-disk-old.jsonl")
		f2 := filepath.Join(sessDir, "rollout-2026-03-02-thr-disk-new.jsonl")
		fOther := filepath.Join(sessDir, "rollout-2026-03-03-thr-disk-other.jsonl")
		writeRollout := func(path, id, cwd, msg string, mod time.Time) {
			meta, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": cwd}})
			ev, _ := json.Marshal(map[string]any{"type": "event_msg", "payload": map[string]any{"type": "user_message", "message": msg}})
			if err := os.WriteFile(path, []byte(string(meta)+"\n"+string(ev)+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			_ = os.Chtimes(path, mod, mod)
		}
		writeRollout(f1, "thr-disk-old", repoCWD, "older rollout question", time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC))
		writeRollout(f2, "thr-disk-new", repoCWD, "newer   rollout   question", time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC))
		writeRollout(fOther, "thr-disk-other", "/somewhere/else", "other repo", time.Date(2026, 3, 3, 12, 0, 0, 0, time.UTC))

		for _, mode := range []string{"empty", "error"} {
			t.Run(mode, func(t *testing.T) {
				respLine := `printf '{"id":%s,"result":{"data":[],"nextCursor":null}}\n' "$id"`
				if mode == "error" {
					respLine = `printf '{"id":%s,"error":{"code":-32601,"message":"method not found"}}\n' "$id"`
				}
				script := writeCustomFakeCodexScript(t, fmt.Sprintf(`
while IFS= read -r line; do
  id=$(printf '%%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*) printf '{"id":%%s,"result":{"ok":true}}\n' "$id" ;;
    *'"method":"thread/list"'*) %s ;;
  esac
done
`, respLine))
				col := newStage2ACollector()
				p, err := NewProxy(ProxyOptions{
					BinaryPath: script,
					DataDir:    t.TempDir(),
					Getenv: func(k string) string {
						if k == "CODEX_HOME" {
							return codexHome
						}
						return ""
					},
					Emit: col.emit,
				})
				if err != nil {
					t.Fatalf("NewProxy: %v", err)
				}
				defer func() { _ = p.Close() }()
				initStage2AProxy(t, p)

				res := mustCallProxy(t, p, proxysdk.MethodSessionNativeList, map[string]any{
					"cwd": repoCWD, "limit": 1,
				}).(proxysdk.SessionNativeListResult)
				if len(res.Sessions) != 1 || res.Sessions[0].ID != "thr-disk-new" || res.Sessions[0].DisplayName != "newer rollout question" {
					t.Fatalf("mode %s page 1 mismatch: %+v", mode, res)
				}
				if res.NextCursor == nil || *res.NextCursor != "1" {
					t.Fatalf("mode %s expected nextCursor=1, got %v", mode, res.NextCursor)
				}
				res2 := mustCallProxy(t, p, proxysdk.MethodSessionNativeList, map[string]any{
					"cwd": repoCWD, "limit": 1, "cursor": *res.NextCursor,
				}).(proxysdk.SessionNativeListResult)
				if len(res2.Sessions) != 1 || res2.Sessions[0].ID != "thr-disk-old" || res2.NextCursor != nil {
					t.Fatalf("mode %s page 2 mismatch: %+v", mode, res2)
				}
			})
		}
	})
}

// Item 3 (CX-P0-3): thread/resume error mapping preserves timeout/auth/RPC/transport vs true not-found.
func TestStage2A_CX_P0_3_ThreadResumeErrorMapping(t *testing.T) {
	// Direct unit verification of mapAppServerErr with DomainNativeSessionNotFound fallback.
	cases := []struct {
		name      string
		err       error
		wantCode  proxysdk.DomainCode
		wantRetry bool
	}{
		{
			name:      "timeout_maps_to_retryable_unavailable",
			err:       &AppServerTimeoutError{Method: "thread/resume", Timeout: 5 * time.Second},
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "auth_rpc_maps_to_auth_required",
			err:       &AppServerError{Code: -32000, Message: "Please sign in again; refresh token expired"},
			wantCode:  proxysdk.DomainRuntimeAuthRequired,
			wantRetry: false,
		},
		{
			name:      "generic_rpc_error_maps_to_runtime_error",
			err:       &AppServerError{Code: -32603, Message: "internal error: sqlite database is locked"},
			wantCode:  proxysdk.DomainRuntimeError,
			wantRetry: false,
		},
		{
			name:      "transport_eof_maps_to_retryable_unavailable",
			err:       io.EOF,
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
		{
			name:      "true_not_found_maps_to_native_session_not_found",
			err:       &AppServerError{Code: -32600, Message: "no rollout found for thread id thr-missing"},
			wantCode:  proxysdk.DomainNativeSessionNotFound,
			wantRetry: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mapped := mapAppServerErr(tc.err, proxysdk.DomainNativeSessionNotFound)
			var de *proxysdk.DomainError
			if !errors.As(mapped, &de) {
				t.Fatalf("expected DomainError, got %T (%v)", mapped, mapped)
			}
			if de.Code != tc.wantCode || de.Retryable != tc.wantRetry {
				t.Fatalf("got (%s, retryable=%v), want (%s, retryable=%v) for err=%v", de.Code, de.Retryable, tc.wantCode, tc.wantRetry, tc.err)
			}
		})
	}

	// End-to-end session.create(nativeSession) verification against fake app-server.
	script := writeCustomFakeCodexScript(t, `
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*) printf '{"id":%s,"result":{"ok":true}}\n' "$id" ;;
    *'"method":"thread/resume"'*)
      case "$line" in
        *'"threadId":"thr-auth"'*)
          printf '{"id":%s,"error":{"code":-32000,"message":"401 unauthorized: run codex login"}}\n' "$id"
          ;;
        *'"threadId":"thr-rpc"'*)
          printf '{"id":%s,"error":{"code":-32603,"message":"sqlite busy"}}\n' "$id"
          ;;
        *'"threadId":"thr-missing"'*)
          printf '{"id":%s,"error":{"code":-32600,"message":"no rollout found for thread id thr-missing"}}\n' "$id"
          ;;
      esac
      ;;
  esac
done
`)
	col := newStage2ACollector()
	p, err := NewProxy(ProxyOptions{BinaryPath: script, DataDir: t.TempDir(), Emit: col.emit})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()
	initStage2AProxy(t, p)

	checkResume := func(sid, tid string, want proxysdk.DomainCode) {
		t.Helper()
		err := callProxyExpectErr(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId":     sid,
			"workspace":     map[string]any{"cwd": t.TempDir()},
			"nativeSession": map[string]any{"id": tid},
			"config":        map[string]any{},
		})
		var de *proxysdk.DomainError
		if !errors.As(err, &de) || de.Code != want {
			t.Fatalf("resume %s: expected %s, got %v", tid, want, err)
		}
	}
	checkResume("s-auth", "thr-auth", proxysdk.DomainRuntimeAuthRequired)
	checkResume("s-rpc", "thr-rpc", proxysdk.DomainRuntimeError)
	checkResume("s-miss", "thr-missing", proxysdk.DomainNativeSessionNotFound)
}

// Item 4 (CX-P0-4): interaction.requested includes both description and context.subject.
func TestStage2A_CX_P0_4_InteractionRequestedDescriptionAndContext(t *testing.T) {
	col := newStage2ACollector()
	p, err := NewProxy(ProxyOptions{BinaryPath: makeFakeCodexScript(t), DataDir: t.TempDir(), Emit: col.emit})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()
	initStage2AProxy(t, p)

	// Attach a synthetic live generation + session + active turn for deterministic request dispatch.
	p.client.mu.Lock()
	p.client.generation = 1
	p.client.writer = startProcWriter(&discardWriteCloser{})
	p.client.started = true
	p.client.mu.Unlock()
	defer func() {
		p.client.mu.Lock()
		w := p.client.writer
		p.client.writer = nil
		p.client.started = false
		p.client.mu.Unlock()
		if w != nil {
			w.CloseWithError(errors.New("done"))
		}
	}()

	sess := &codexSession{
		id:                "s-inter",
		streamID:          "stream-inter",
		threadID:          "thr-inter",
		state:             "running",
		turnFingerprints:  make(map[string]string),
		interactionLedger: make(map[string]string),
		replayPages:       make(map[string][]proxysdk.ReplayEvent),
		activeTurn: &activeTurn{
			turnID:         "t-inter",
			sourceTurnID:   "pt-inter",
			providerTurnID: "pt-inter",
			runtimeGen:     1,
			startedEmitted: true,
			contentOpen:    make(map[string]string),
			contentText:    make(map[string]string),
			activityOpen:   make(map[string]string),
			commandOutput:  make(map[string]string),
			interactions:   make(map[string]*pendingInteraction),
			done:           make(chan struct{}),
		},
	}
	p.mu.Lock()
	p.sessions[sess.id] = sess
	p.byThread[sess.threadID] = sess
	p.mu.Unlock()

	reqs := []struct {
		id       string
		method   string
		params   map[string]any
		wantDesc string
		checkKey string
	}{
		{
			id:     `"req-cmd"`,
			method: "item/commandExecution/requestApproval",
			params: map[string]any{
				"threadId": "thr-inter", "turnId": "pt-inter",
				"command": "rm -rf build", "cwd": "/repo", "reason": "Clean build artifacts",
				"apiKey": "sk-1234567890abcdefghijklmnop",
			},
			wantDesc: "Clean build artifacts",
			checkKey: "command",
		},
		{
			id:     `"req-file"`,
			method: "item/fileChange/requestApproval",
			params: map[string]any{
				"threadId": "thr-inter", "turnId": "pt-inter",
				"reason":  "Update go.mod",
				"changes": []map[string]any{{"path": "go.mod", "kind": "update"}},
			},
			wantDesc: "Update go.mod",
			checkKey: "changes",
		},
		{
			id:     `"req-mcp"`,
			method: "mcpServer/elicitation/request",
			params: map[string]any{
				"threadId": "thr-inter", "turnId": "pt-inter",
				"message": "Allow GitHub connector to create issue?",
				"_meta":   map[string]any{"connector_name": "GitHub", "persist": "session"},
			},
			wantDesc: "Allow GitHub connector to create issue?",
			checkKey: "message",
		},
	}

	for _, tc := range reqs {
		raw, _ := json.Marshal(tc.params)
		p.processServerRequest(ServerRequest{Gen: 1, ID: json.RawMessage(tc.id), Method: tc.method, Params: raw})
	}

	var got []recordedNotif
	for _, n := range col.snapshot() {
		if n.Method == proxysdk.NotifyInteractionRequested {
			got = append(got, n)
		}
	}
	if len(got) != len(reqs) {
		t.Fatalf("expected %d interaction.requested events, got %d", len(reqs), len(got))
	}
	for i, tc := range reqs {
		d := got[i].Data
		if d["description"] != tc.wantDesc {
			t.Fatalf("%s: expected description %q, got %v", tc.method, tc.wantDesc, d["description"])
		}
		ctxMap, _ := d["context"].(map[string]any)
		if ctxMap == nil {
			t.Fatalf("%s: missing context map on interaction.requested", tc.method)
		}
		subj, _ := ctxMap["subject"].(map[string]any)
		if subj == nil || subj[tc.checkKey] == nil {
			t.Fatalf("%s: expected context.subject.%s, got %#v", tc.method, tc.checkKey, ctxMap)
		}
		if tc.method == "item/commandExecution/requestApproval" {
			if subj["apiKey"] != proxysdk.RedactedPlaceholder {
				t.Fatalf("expected sensitive apiKey redacted in context.subject, got %v", subj["apiKey"])
			}
		}
	}
}

// Item 7 (CX-P1-1): detachedThreads auto-thread/resume recovery after shared app-server crash/restart.
func TestStage2A_CX_P1_1_DetachedThreadsAutoResumeAfterAppServerCrash(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "rpc.log")
	pidFile := filepath.Join(t.TempDir(), "pid")
	script := writeCustomFakeCodexScript(t, fmt.Sprintf(`
LOG=%q
PIDFILE=%q
printf '%%d\n' "$$" > "$PIDFILE"
count=0
while IFS= read -r line; do
  id=$(printf '%%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"id":%%s,"result":{"ok":true}}\n' "$id"
      ;;
    *'"method":"thread/start"'*)
      count=$((count + 1))
      printf '{"id":%%s,"result":{"thread":{"id":"thr-crash-%%d"},"sandbox":{"type":"workspaceWrite"},"approvalPolicy":"on-request","approvalsReviewer":"user"}}\n' "$id" "$count"
      ;;
    *'"method":"thread/resume"'*)
      printf 'RESUME:%%s\n' "$line" >> "$LOG"
      tid=$(printf '%%s\n' "$line" | sed -n 's/.*"threadId":"\([^"]*\)".*/\1/p')
      printf '{"id":%%s,"result":{"thread":{"id":"%%s"},"sandbox":{"type":"workspaceWrite"},"approvalPolicy":"on-request","approvalsReviewer":"user"}}\n' "$id" "$tid"
      ;;
    *'"method":"turn/start"'*)
      printf 'START:%%s\n' "$line" >> "$LOG"
      tid=$(printf '%%s\n' "$line" | sed -n 's/.*"threadId":"\([^"]*\)".*/\1/p')
      case "$line" in
        *'"text":"crash-now"'*)
          printf '{"id":%%s,"result":{"turn":{"id":"turn-die"}}}\n' "$id"
          printf '{"method":"turn/started","params":{"threadId":"%%s","turn":{"id":"turn-die"}}}\n' "$tid"
          sleep 0.05
          exit 1
          ;;
        *)
          printf '{"id":%%s,"result":{"turn":{"id":"turn-ok"}}}\n' "$id"
          printf '{"method":"turn/started","params":{"threadId":"%%s","turn":{"id":"turn-ok"}}}\n' "$tid"
          printf '{"method":"item/agentMessage/delta","params":{"threadId":"%%s","turnId":"turn-ok","itemId":"m1","delta":"back online"}}\n' "$tid"
          printf '{"method":"turn/completed","params":{"threadId":"%%s","turn":{"id":"turn-ok","status":"completed","stopReason":"end_turn"}}}\n' "$tid"
          ;;
      esac
      ;;
  esac
done
`, logFile, pidFile))

	col := newStage2ACollector()
	p, err := NewProxy(ProxyOptions{BinaryPath: script, DataDir: t.TempDir(), Emit: col.emit})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()
	initStage2AProxy(t, p)

	sIdle := mustCallProxy(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-idle", "workspace": map[string]any{"cwd": t.TempDir()}, "config": map[string]any{},
	}).(proxysdk.SessionResult)
	sActive := mustCallProxy(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-active", "workspace": map[string]any{"cwd": t.TempDir()}, "config": map[string]any{},
	}).(proxysdk.SessionResult)

	// Trigger app-server crash during s-active's turn.
	mustCallProxy(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-active", "streamId": sActive.Session.StreamID, "turnId": "t-die",
		"input": []map[string]any{{"type": "text", "text": "crash-now"}}, "config": map[string]any{},
	})
	col.waitFor(t, 3*time.Second, func(n recordedNotif) bool {
		return n.Method == proxysdk.NotifyTurnFailed && n.Params["sessionId"] == "s-active"
	})

	// onRuntimeFailure visits sessions in map order. The active turn can
	// report failure before the same callback reaches the idle thread.
	deadline := time.Now().Add(2 * time.Second)
	for {
		p.mu.Lock()
		idleDetached := p.detachedThreads[sIdle.Session.NativeSession.ID]
		activeDetached := p.detachedThreads[sActive.Session.NativeSession.ID]
		p.mu.Unlock()
		if idleDetached && activeDetached {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected both threads detached after crash: idle=%v active=%v", idleDetached, activeDetached)
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Next turns on BOTH sessions auto-resume via thread/resume on restarted app-server!
	mustCallProxy(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-idle", "streamId": sIdle.Session.StreamID, "turnId": "t-idle-after",
		"input": []map[string]any{{"type": "text", "text": "hello after crash"}}, "config": map[string]any{},
	})
	col.waitFor(t, 3*time.Second, func(n recordedNotif) bool {
		return n.Method == proxysdk.NotifyTurnCompleted && n.Params["sessionId"] == "s-idle" && n.Params["turnId"] == "t-idle-after"
	})
	mustCallProxy(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-active", "streamId": sActive.Session.StreamID, "turnId": "t-active-after",
		"input": []map[string]any{{"type": "text", "text": "hello again"}}, "config": map[string]any{},
	})
	col.waitFor(t, 3*time.Second, func(n recordedNotif) bool {
		return n.Method == proxysdk.NotifyTurnCompleted && n.Params["sessionId"] == "s-active" && n.Params["turnId"] == "t-active-after"
	})

	logBytes, _ := os.ReadFile(logFile)
	logStr := string(logBytes)
	if !strings.Contains(logStr, fmt.Sprintf(`"threadId":"%s"`, sIdle.Session.NativeSession.ID)) ||
		!strings.Contains(logStr, fmt.Sprintf(`"threadId":"%s"`, sActive.Session.NativeSession.ID)) ||
		strings.Count(logStr, "RESUME:") < 2 {
		t.Fatalf("expected thread/resume for both sessions after crash, log=%s", logStr)
	}
}

// Item 8 (CX-P1-3): content.completed.content populated with accumulated text and reasoning.
func TestStage2A_CX_P1_3_ContentCompletedPopulated(t *testing.T) {
	col := newStage2ACollector()
	p, err := NewProxy(ProxyOptions{BinaryPath: makeFakeCodexScript(t), DataDir: t.TempDir(), Emit: col.emit})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()
	initStage2AProxy(t, p)

	p.client.mu.Lock()
	p.client.generation = 1
	p.client.writer = startProcWriter(&discardWriteCloser{})
	p.client.started = true
	p.client.mu.Unlock()
	defer func() {
		p.client.mu.Lock()
		w := p.client.writer
		p.client.writer = nil
		p.client.started = false
		p.client.mu.Unlock()
		if w != nil {
			w.CloseWithError(errors.New("done"))
		}
	}()

	sess := &codexSession{
		id: "s-content", streamID: "stream-content", threadID: "thr-content", state: "running",
		turnFingerprints: make(map[string]string), interactionLedger: make(map[string]string), replayPages: make(map[string][]proxysdk.ReplayEvent),
		activeTurn: &activeTurn{
			turnID: "t-content", sourceTurnID: "pt-content", providerTurnID: "pt-content", runtimeGen: 1, startedEmitted: true,
			contentOpen: make(map[string]string), contentText: make(map[string]string),
			activityOpen: make(map[string]string), commandOutput: make(map[string]string),
			interactions: make(map[string]*pendingInteraction), done: make(chan struct{}),
		},
	}
	p.mu.Lock()
	p.sessions[sess.id] = sess
	p.byThread[sess.threadID] = sess
	p.mu.Unlock()

	p.processNotification(AppServerNotification{Gen: 1, Method: "item/reasoning/summaryTextDelta", Params: json.RawMessage(`{"threadId":"thr-content","turnId":"pt-content","itemId":"r1","delta":"Step 1. "}`)})
	p.processNotification(AppServerNotification{Gen: 1, Method: "item/reasoning/textDelta", Params: json.RawMessage(`{"threadId":"thr-content","turnId":"pt-content","itemId":"r1","delta":"Step 2."}`)})
	p.processNotification(AppServerNotification{Gen: 1, Method: "item/agentMessage/delta", Params: json.RawMessage(`{"threadId":"thr-content","turnId":"pt-content","itemId":"m1","delta":"Hello, "}`)})
	p.processNotification(AppServerNotification{Gen: 1, Method: "item/agentMessage/delta", Params: json.RawMessage(`{"threadId":"thr-content","turnId":"pt-content","itemId":"m1","delta":"world!"}`)})
	p.processNotification(AppServerNotification{Gen: 1, Method: "turn/completed", Params: json.RawMessage(`{"threadId":"thr-content","turn":{"id":"pt-content","status":"completed","stopReason":"end_turn"}}`)})

	gotByID := map[string]string{}
	for _, n := range col.snapshot() {
		if n.Method == proxysdk.NotifyContentCompleted {
			cid, _ := n.Data["contentId"].(string)
			content, _ := n.Data["content"].(string)
			gotByID[cid] = content
		}
	}
	if gotByID["text:m1"] != "Hello, world!" {
		t.Fatalf("expected text:m1 content=\"Hello, world!\", got %#v", gotByID)
	}
	if gotByID["reasoning:r1"] != "Step 1. Step 2." {
		t.Fatalf("expected reasoning:r1 content=\"Step 1. Step 2.\", got %#v", gotByID)
	}
}

// Item 9 (CX-P1-4): UTF-8 safe truncation in turn/diff/updated, commandExecution/outputDelta,
// enrichError stderr tail, and readBoundedNoSymlink.
func TestStage2A_CX_P1_4_UTF8SafeTruncation(t *testing.T) {
	col := newStage2ACollector()
	p, err := NewProxy(ProxyOptions{BinaryPath: makeFakeCodexScript(t), DataDir: t.TempDir(), Emit: col.emit})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()
	initStage2AProxy(t, p)

	p.client.mu.Lock()
	p.client.generation = 1
	p.client.writer = startProcWriter(&discardWriteCloser{})
	p.client.started = true
	p.client.mu.Unlock()
	defer func() {
		p.client.mu.Lock()
		w := p.client.writer
		p.client.writer = nil
		p.client.started = false
		p.client.mu.Unlock()
		if w != nil {
			w.CloseWithError(errors.New("done"))
		}
	}()

	sess := &codexSession{
		id: "s-utf8", streamID: "stream-utf8", threadID: "thr-utf8", state: "running",
		turnFingerprints: make(map[string]string), interactionLedger: make(map[string]string), replayPages: make(map[string][]proxysdk.ReplayEvent),
		activeTurn: &activeTurn{
			turnID: "t-utf8", sourceTurnID: "pt-utf8", providerTurnID: "pt-utf8", runtimeGen: 1, startedEmitted: true,
			contentOpen: make(map[string]string), contentText: make(map[string]string),
			activityOpen: make(map[string]string), commandOutput: make(map[string]string),
			interactions: make(map[string]*pendingInteraction), done: make(chan struct{}),
		},
	}
	p.mu.Lock()
	p.sessions[sess.id] = sess
	p.byThread[sess.threadID] = sess
	p.mu.Unlock()

	// 1. turn/diff/updated with multi-byte rune straddling MaxDiffUTF8Bytes boundary.
	diffStr := strings.Repeat("a", proxysdk.MaxDiffUTF8Bytes-1) + "\u20ac\u2603\U0001f680"
	diffParams, _ := json.Marshal(map[string]any{
		"threadId": "thr-utf8", "turnId": "pt-utf8", "diff": diffStr,
	})
	p.processNotification(AppServerNotification{Gen: 1, Method: "turn/diff/updated", Params: diffParams})

	// 2. item/commandExecution/outputDelta with multi-byte rune straddling 32768-byte tail boundary.
	cmdDelta := "\U0001f680\u20ac\u2603" + strings.Repeat("\u20ac", 12000)
	cmdParams, _ := json.Marshal(map[string]any{
		"threadId": "thr-utf8", "turnId": "pt-utf8", "itemId": "cmd-utf8", "command": "cat file", "delta": cmdDelta,
	})
	p.processNotification(AppServerNotification{Gen: 1, Method: "item/commandExecution/outputDelta", Params: cmdParams})

	var checkedDiff, checkedCmd bool
	for _, n := range col.snapshot() {
		if n.Method == proxysdk.NotifyDiffUpdated {
			d, _ := n.Data["diff"].(string)
			trunc, _ := n.Data["truncated"].(bool)
			if !trunc || len(d) > proxysdk.MaxDiffUTF8Bytes || !utf8.ValidString(d) {
				t.Fatalf("invalid diff truncation: len=%d trunc=%v valid=%v", len(d), trunc, utf8.ValidString(d))
			}
			checkedDiff = true
		}
		if n.Method == proxysdk.NotifyActivityUpdated && n.Data["activityId"] == "cmd-utf8" {
			s, _ := n.Data["summary"].(string)
			if len(s) > 32768 || !utf8.ValidString(s) || len(s) == 0 {
				t.Fatalf("invalid commandOutput truncation: len=%d valid=%v", len(s), utf8.ValidString(s))
			}
			checkedCmd = true
		}
	}
	if !checkedDiff || !checkedCmd {
		t.Fatalf("missing notifications: diff=%v cmd=%v", checkedDiff, checkedCmd)
	}

	// 3. enrichError stderr tail UTF-8 safety.
	p.client.mu.Lock()
	p.client.stderrLines = []string{"x" + strings.Repeat("\u20ac", 1000)}
	p.client.mu.Unlock()
	enriched := p.client.enrichError(errors.New("boom"))
	if !utf8.ValidString(enriched.Error()) {
		t.Fatalf("enrichError produced invalid UTF-8: %q", enriched.Error())
	}

	// 4. readBoundedNoSymlink UTF-8 safety.
	fp := filepath.Join(t.TempDir(), "utf8.txt")
	if err := os.WriteFile(fp, []byte("ab\u20ac\u2603\U0001f680"), 0o600); err != nil {
		t.Fatal(err)
	}
	txt, trunc, ok := readBoundedNoSymlink(fp, 4)
	if !ok || !trunc || !utf8.ValidString(txt) || len(txt) > 4 {
		t.Fatalf("readBoundedNoSymlink invalid UTF-8: ok=%v trunc=%v len=%d valid=%v", ok, trunc, len(txt), utf8.ValidString(txt))
	}
}

// Item 10 (CX-P1-8): buildActivityFromItem, collabAgentToolCall fan-out, and item status mapping.
func TestStage2A_CX_P1_8_ActivityAndStatusMapping(t *testing.T) {
	// 1. Item status mapping: declined / interrupted / cancelled / canceled -> "cancelled".
	for _, st := range []string{"declined", "interrupted", "cancelled", "canceled"} {
		if got := mapCodexItemStatus("completed", map[string]any{"status": st}); got != "cancelled" {
			t.Fatalf("item status %q: expected cancelled, got %q", st, got)
		}
	}
	for _, st := range []string{"failed", "error", "errored"} {
		if got := mapCodexItemStatus("completed", map[string]any{"status": st}); got != "failed" {
			t.Fatalf("item status %q: expected failed, got %q", st, got)
		}
	}
	if got := mapCodexItemStatus("started", map[string]any{"status": "declined"}); got != "running" {
		t.Fatalf("started phase must map to running, got %q", got)
	}

	// 2. fileChange reads changes[] array (not missing top-level path).
	fc := buildActivityFromItem("fc-1", "fileChange", "succeeded", map[string]any{
		"type":   "fileChange",
		"status": "completed",
		"changes": []any{
			map[string]any{"path": "internal/codex/proxy.go", "kind": map[string]any{"type": "update"}},
			map[string]any{"path": "internal/codex/discover.go", "kind": map[string]any{"type": "update"}},
		},
	})
	if fc.Title != "File change" || fc.Presentation.Type != "tool" {
		t.Fatalf("unexpected fileChange activity: %+v", fc)
	}
	fcData := fc.Presentation.Data.(map[string]any)
	fcInput := fcData["input"].(map[string]any)
	files := fcInput["files"].([]string)
	if len(files) != 2 || files[0] != "internal/codex/proxy.go" || files[1] != "internal/codex/discover.go" {
		t.Fatalf("expected fileChange files list from changes[], got %#v", files)
	}

	// 3. mcpToolCall & dynamicToolCall.
	mcp := buildActivityFromItem("mcp-1", "mcpToolCall", "succeeded", map[string]any{
		"type":      "mcpToolCall",
		"server":    "github",
		"tool":      "list_issues",
		"arguments": map[string]any{"repo": "gian"},
		"result":    map[string]any{"count": 3},
	})
	if mcp.Kind != "mcp" || mcp.Title != "github.list_issues" || mcp.Presentation.Type != "tool" {
		t.Fatalf("unexpected mcpToolCall activity: %+v", mcp)
	}
	mcpData := mcp.Presentation.Data.(map[string]any)
	if mcpData["input"] == nil || mcpData["output"] == nil {
		t.Fatalf("expected mcpToolCall input and output, got %#v", mcpData)
	}

	dyn := buildActivityFromItem("dyn-1", "dynamicToolCall", "failed", map[string]any{
		"type":      "dynamicToolCall",
		"namespace": "local",
		"tool":      "lint",
		"arguments": map[string]any{"fix": false},
		"error":     "lint failed",
	})
	if dyn.Kind != "tool" || dyn.Title != "local.lint" || dyn.Status != "failed" {
		t.Fatalf("unexpected dynamicToolCall activity: %+v", dyn)
	}
	dynData := dyn.Presentation.Data.(map[string]any)
	if dynData["output"] != "lint failed" {
		t.Fatalf("expected dynamicToolCall error output, got %#v", dynData)
	}

	// 4. imageView.
	iv := buildActivityFromItem("iv-1", "imageView", "succeeded", map[string]any{
		"type": "imageView",
		"path": "/tmp/screen.png",
	})
	if iv.Kind != "file-read" || iv.Title != "View image" || iv.Presentation.Type != "file" {
		t.Fatalf("unexpected imageView activity: %+v", iv)
	}
	ivData := iv.Presentation.Data.(map[string]any)
	if ivData["path"] != "/tmp/screen.png" || ivData["operation"] != "read" {
		t.Fatalf("unexpected imageView data: %#v", ivData)
	}

	// 5. commandExecution preserves cwd, exitCode, and summary.
	cmd := buildActivityFromItem("cmd-1", "commandExecution", "succeeded", map[string]any{
		"type":             "commandExecution",
		"command":          "go test ./...",
		"cwd":              "/workspace/repo",
		"exitCode":         float64(0),
		"aggregatedOutput": "ok all tests passed",
	})
	if cmd.Kind != "command" || cmd.Summary != "ok all tests passed" {
		t.Fatalf("unexpected commandExecution summary/kind: %+v", cmd)
	}
	cmdData := cmd.Presentation.Data.(map[string]any)
	if cmdData["cwd"] != "/workspace/repo" || cmdData["exitCode"] != 0 || cmdData["command"] != "go test ./..." {
		t.Fatalf("unexpected commandExecution presentation data: %#v", cmdData)
	}

	// 6. collabAgentToolCall fan-out emits one agent activity per receiverThreadId/agentsStates entry.
	fanout := buildActivitiesFromItem("collab-1", "collabAgentToolCall", "running", map[string]any{
		"type":              "collabAgentToolCall",
		"tool":              "spawnAgent",
		"prompt":            "Audit auth module",
		"model":             "gpt-5.4-codex",
		"receiverThreadIds": []any{"agent-1", "agent-2"},
		"agentsStates": map[string]any{
			"agent-1": map[string]any{"status": "completed", "message": "all clear"},
			"agent-2": map[string]any{"status": "errored", "message": "timeout"},
		},
	})
	if len(fanout) != 2 {
		t.Fatalf("expected 2 fanned-out agent activities, got %d (%+v)", len(fanout), fanout)
	}
	if fanout[0].ActivityID != "agent-1" || fanout[0].Kind != "agent" || fanout[0].Title != "Audit auth module" || fanout[0].Status != "succeeded" {
		t.Fatalf("unexpected fanout[0]: %+v", fanout[0])
	}
	f0Data := fanout[0].Presentation.Data.(map[string]any)
	if f0Data["state"] != "completed" || f0Data["output"] != "all clear" || f0Data["model"] != "gpt-5.4-codex" {
		t.Fatalf("unexpected fanout[0] data: %#v", f0Data)
	}
	if fanout[1].ActivityID != "agent-2" || fanout[1].Status != "failed" {
		t.Fatalf("unexpected fanout[1]: %+v", fanout[1])
	}
	f1Data := fanout[1].Presentation.Data.(map[string]any)
	if f1Data["state"] != "failed" || f1Data["output"] != "timeout" {
		t.Fatalf("unexpected fanout[1] data: %#v", f1Data)
	}

	// 7. End-to-end item/completed with status="declined" emits activity.updated status="cancelled".
	col := newStage2ACollector()
	p, err := NewProxy(ProxyOptions{BinaryPath: makeFakeCodexScript(t), DataDir: t.TempDir(), Emit: col.emit})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()
	initStage2AProxy(t, p)

	p.client.mu.Lock()
	p.client.generation = 1
	p.client.writer = startProcWriter(&discardWriteCloser{})
	p.client.started = true
	p.client.mu.Unlock()
	defer func() {
		p.client.mu.Lock()
		w := p.client.writer
		p.client.writer = nil
		p.client.started = false
		p.client.mu.Unlock()
		if w != nil {
			w.CloseWithError(errors.New("done"))
		}
	}()

	sess := &codexSession{
		id: "s-act", streamID: "stream-act", threadID: "thr-act", state: "running",
		turnFingerprints: make(map[string]string), interactionLedger: make(map[string]string), replayPages: make(map[string][]proxysdk.ReplayEvent),
		activeTurn: &activeTurn{
			turnID: "t-act", sourceTurnID: "pt-act", providerTurnID: "pt-act", runtimeGen: 1, startedEmitted: true,
			contentOpen: make(map[string]string), contentText: make(map[string]string),
			activityOpen: make(map[string]string), commandOutput: make(map[string]string),
			interactions: make(map[string]*pendingInteraction), done: make(chan struct{}),
		},
	}
	p.mu.Lock()
	p.sessions[sess.id] = sess
	p.byThread[sess.threadID] = sess
	p.mu.Unlock()

	p.processNotification(AppServerNotification{
		Gen:    1,
		Method: "item/completed",
		Params: json.RawMessage(`{"threadId":"thr-act","turnId":"pt-act","item":{"id":"cmd-dec","type":"commandExecution","status":"declined","command":"rm -rf /"}}`),
	})
	var gotDeclined string
	for _, n := range col.snapshot() {
		if n.Method == proxysdk.NotifyActivityUpdated && n.Data["activityId"] == "cmd-dec" {
			gotDeclined, _ = n.Data["status"].(string)
		}
	}
	if gotDeclined != "cancelled" {
		t.Fatalf("expected declined item/completed -> status=cancelled, got %q", gotDeclined)
	}
}

type discardWriteCloser struct{}

func (d *discardWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (d *discardWriteCloser) Close() error                { return nil }
