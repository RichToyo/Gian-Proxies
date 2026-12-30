package dsh

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestStepUsageSeparatesCacheCreation(t *testing.T) {
	u := UsageFromNative(map[string]any{"inputTokens": 3, "outputTokens": 7,
		"cacheReadTokens": 100, "cacheWriteTokens": 4}, "step", nil)
	c := u["conversation"].(*proxysdk.ConversationUsage)
	if *c.InputTokens != 107 || *c.CachedInputTokens != 100 || *c.CacheWriteTokens != 4 || *c.TotalTokens != 114 {
		t.Fatal(c)
	}
}

type stubBridge struct {
	mu       sync.Mutex
	handlers map[string]func(params map[string]any) (map[string]any, error)
}

func (s *stubBridge) Ready(_ context.Context) (map[string]any, error) {
	return map[string]any{
		"protocol": map[string]any{"name": "gian.dsh.bridge", "version": "1.0"},
		"plugin":   map[string]any{"id": PluginID, "bundle": "@gian/dsh-bridge", "version": "0.1.7"},
		"runtime":  map[string]any{"id": RuntimeID, "package": "@deepseek-ai/dsh", "version": "0.2.2-rc.5", "sessionFormatVersion": 4},
		"capabilities": map[string]any{
			"session.events.read":            1,
			"session.fork":                   1,
			"account.quota.read":             1,
			"integration.mcp.streamableHttp": 1,
		},
	}, nil
}

func (s *stubBridge) Request(_ context.Context, method string, params map[string]any, _ time.Duration) (map[string]any, error) {
	s.mu.Lock()
	fn := s.handlers[method]
	s.mu.Unlock()
	if fn != nil {
		return fn(params)
	}
	switch method {
	case "catalog.list", "catalog.resolve":
		return map[string]any{
			"catalogRevision": "rev-stub",
			"providers":       []map[string]any{{"id": "deepseek-official", "label": "DeepSeek"}},
			"models": []map[string]any{{
				"provider": "deepseek-official", "model": "deepseek-flash", "label": "DeepSeek-V4.1-Flash",
			}},
			"defaultSelection": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
		}, nil
	case "session.create":
		sid, _ := params["sessionId"].(string)
		return map[string]any{"session": map[string]any{"sessionId": sid, "nativeId": "nat-" + sid, "cwd": "/tmp"}}, nil
	case "shutdown":
		return map[string]any{"ok": true}, nil
	}
	return map[string]any{}, nil
}

func (s *stubBridge) OnNotification(func(BridgeNotification)) func() { return func() {} }
func (s *stubBridge) OnExit(func(BridgeExitInfo)) func()             { return func() {} }
func (s *stubBridge) Stop() error                                    { return nil }

func dispatchStub(t *testing.T, p *DshProxy, method string, params map[string]any, extensions map[string]any) (map[string]any, error) {
	t.Helper()
	rawP, _ := proxysdk.MarshalCompactJSON(params)
	var rawExt json.RawMessage
	if extensions != nil {
		rawExt, _ = proxysdk.MarshalCompactJSON(extensions)
	}
	var gotRes any
	var gotErr error
	_ = p.Dispatch(context.Background(), proxysdk.WireRequest{
		ID:         "req-" + method,
		Method:     method,
		Params:     rawP,
		Extensions: rawExt,
	}, func(res any, err error) {
		gotRes = res
		gotErr = err
	})
	if gotErr != nil {
		return nil, gotErr
	}
	raw, _ := proxysdk.MarshalCompactJSON(gotRes)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out, nil
}

func dumpDSHConformanceFixture(name string, payload any) {
	dir := os.Getenv("GIAN_CONFORMANCE_DUMP")
	if dir == "" {
		return
	}
	raw, err := proxysdk.MarshalCompactJSON(payload)
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, name+".json"), raw, 0o600)
}

// P1-04: Replay must maintain strictly contiguous projected sequences across skipped
// and multi-event projections (including multi-page cursors), align tool eventIds with
// live events, and never attach live-only turnId to generic replay events.
func TestRegressionP104ReplayContiguousSequenceAndToolEventIDAlignment(t *testing.T) {
	page1Events := []any{
		map[string]any{"seq": 0, "type": "turn/start", "data": map[string]any{"turn": 0}},
		// Skipped event (gian-origin user/message)
		map[string]any{"seq": 1, "type": "user/message", "data": map[string]any{"turn": 0, "source": "gian"}},
		// Skipped event (assistant/chunk)
		map[string]any{"seq": 2, "type": "assistant/chunk", "data": map[string]any{"turn": 0}},
		// Multi-projection event: 2 content blocks + usage.updated = 3 projected events
		map[string]any{"seq": 3, "type": "assistant/message", "data": map[string]any{
			"turn": 0, "step": 0,
			"message": map[string]any{"content": []any{
				map[string]any{"type": "reasoning", "text": "thinking"},
				map[string]any{"type": "text", "text": "hello"},
			}},
			"usage": map[string]any{"promptTokens": 10, "completionTokens": 5, "totalTokens": 15},
		}},
		map[string]any{"seq": 4, "type": "tool/call", "data": map[string]any{
			"turn": 0, "step": 0, "callId": "call-1", "name": "bash", "arguments": `{"cmd":"ls"}`,
		}},
	}
	page2Events := []any{
		// Skipped inbox event
		map[string]any{"seq": 5, "type": "agent/inbox/ping", "data": map[string]any{"turn": 0}},
		// Multi-projection event: tool/result + diff.updated = 2 projected events
		map[string]any{"seq": 6, "type": "tool/result", "data": map[string]any{
			"turn":    0,
			"message": map[string]any{"callId": "call-1", "content": "ok"},
			"meta": map[string]any{
				"diffs": []any{map[string]any{"path": "a.txt", "oldText": "x\n", "newText": "y\n"}},
			},
		}},
		// Generic fallback event (must NOT have turnId)
		map[string]any{"seq": 7, "type": "custom/notice", "data": map[string]any{"turn": 0, "info": "hi"}},
		map[string]any{"seq": 8, "type": "turn/end", "data": map[string]any{"turn": 0, "reason": map[string]any{"kind": "completed"}}},
	}

	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"session.events.read": func(params map[string]any) (map[string]any, error) {
			if params["cursor"] == nil {
				return map[string]any{"formatVersion": 4, "events": page1Events, "cursor": "bridge-p2"}, nil
			}
			if params["cursor"] == "bridge-p2" {
				return map[string]any{"formatVersion": 4, "events": page2Events, "cursor": nil}, nil
			}
			return nil, fmt.Errorf("unexpected cursor %#v", params["cursor"])
		},
	}}
	proxy, err := NewProxy(ProxyOptions{
		Bridge: br,
		Getenv: func(k string) string {
			if k == proxysdk.RuntimeBinEnv {
				return "/fake/dsh"
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	sRes, err := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-rep",
		"workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}},
		"config":    map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	streamID := sRes["session"].(map[string]any)["streamId"].(string)

	// Fetch page 1 and page 2.
	p1, err := dispatchStub(t, proxy, proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": "s-rep", "streamId": streamID, "limit": 5,
	}, nil)
	if err != nil {
		t.Fatalf("replay p1: %v", err)
	}
	nextCur, _ := p1["nextCursor"].(string)
	if nextCur == "" {
		t.Fatalf("expected non-empty nextCursor after page 1")
	}
	p2, err := dispatchStub(t, proxy, proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": "s-rep", "streamId": streamID, "cursor": nextCur, "limit": 5,
	}, nil)
	if err != nil {
		t.Fatalf("replay p2: %v", err)
	}
	if p2["nextCursor"] != nil {
		t.Fatalf("expected nil nextCursor on final page, got %#v", p2["nextCursor"])
	}
	dumpDSHConformanceFixture("dsh_replay_pages", []any{p1, p2})

	allEvents := append(p1["events"].([]any), p2["events"].([]any)...)
	if len(allEvents) != 9 {
		t.Fatalf("expected 9 projected replay events across 2 pages, got %d", len(allEvents))
	}
	var toolCallReplayID, toolResultReplayID string
	for i, rawEv := range allEvents {
		ev := rawEv.(map[string]any)
		seq := int(ev["sequence"].(float64))
		if seq != i+1 {
			t.Fatalf("event[%d] (%v) expected contiguous sequence %d, got %d", i, ev["method"], i+1, seq)
		}
		if _, hasTurnID := ev["turnId"]; hasTurnID {
			t.Fatalf("replay event[%d] (%v) must NOT include turnId: %#v", i, ev["method"], ev)
		}
		if ev["method"] == proxysdk.NotifyActivityUpdated {
			d := ev["data"].(map[string]any)
			if d["activityId"] == "call-1" && d["status"] == "running" {
				toolCallReplayID = ev["eventId"].(string)
			}
			if d["activityId"] == "call-1" && d["status"] == "succeeded" {
				toolResultReplayID = ev["eventId"].(string)
			}
		}
	}

	// Compare replay tool eventIds against live projection eventIds for the exact same nativeSeqs (4 and 6).
	var liveEvents []EmittedEvent
	liveSvc := NewDshProxyService(ServiceOptions{
		Emit:          func(ev EmittedEvent) { liveEvents = append(liveEvents, ev) },
		PluginVersion: PluginVersion,
	})
	liveSess, _ := liveSvc.Attach(AttachParams{SessionID: "s-rep", NativeSessionID: proxy.service.GetSession("s-rep").NativeSessionID, CWD: "/tmp"})
	_ = liveSvc.PrepareTurn("s-rep", "t-0")
	liveSvc.mu.Lock()
	liveSvc.sessions["s-rep"].TurnConfigOptionsRevision = proxy.service.sessions["s-rep"].TurnConfigOptionsRevision
	liveSvc.mu.Unlock()
	liveSvc.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
		"sessionId": liveSess.BridgeSessionID, "nativeSeq": 0, "type": "turn/start", "data": map[string]any{"turn": 0},
	}})
	liveSvc.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
		"sessionId": liveSess.BridgeSessionID, "nativeSeq": 4, "type": "tool/call", "data": map[string]any{"turn": 0, "step": 0, "callId": "call-1", "name": "bash", "arguments": `{}`},
	}})
	liveSvc.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
		"sessionId": liveSess.BridgeSessionID, "nativeSeq": 6, "type": "tool/result", "data": map[string]any{"turn": 0, "message": map[string]any{"callId": "call-1", "content": "ok"}},
	}})
	var liveCallID, liveResID string
	for _, ev := range liveEvents {
		if ev.Method == proxysdk.NotifyActivityUpdated {
			d := ev.Params["data"].(map[string]any)
			if d["status"] == "running" {
				liveCallID = ev.Params["eventId"].(string)
			}
			if d["status"] == "succeeded" {
				liveResID = ev.Params["eventId"].(string)
			}
		}
	}
	if toolCallReplayID == "" || toolCallReplayID != liveCallID {
		t.Fatalf("tool/call eventId mismatch: replay=%q live=%q", toolCallReplayID, liveCallID)
	}
	if toolResultReplayID == "" || toolResultReplayID != liveResID {
		t.Fatalf("tool/result eventId mismatch: replay=%q live=%q", toolResultReplayID, liveResID)
	}
}

// P1-07: Unexpected DSH bridge exit must reap surviving process-group descendants (-pgid).
func TestRegressionP107UnexpectedBridgeExitReapsDescendants(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX PGID reaping test")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	var (
		pidMu         sync.Mutex
		grandchildPID int
		exitCh        = make(chan struct{}, 1)
	)
	bc := NewBridgeClient(BridgeClientOptions{
		Command: exe,
		Args:    []string{"-test.run=TestHelperProcess", "--"},
		Env: map[string]string{
			"GO_WANT_FAKE_DSH": "1",
			"DSH_FAKE_MODE":    "unexpected_exit_with_grandchild",
		},
		StartTimeout: 5 * time.Second,
		StderrSink: func(text string) {
			for _, line := range strings.Split(text, "\n") {
				if idx := strings.Index(line, "GRANDCHILD_PID:"); idx >= 0 {
					raw := strings.TrimSpace(line[idx+len("GRANDCHILD_PID:"):])
					if p, perr := strconv.Atoi(raw); perr == nil && p > 0 {
						pidMu.Lock()
						grandchildPID = p
						pidMu.Unlock()
					}
				}
			}
		},
	})
	defer func() { _ = bc.Stop() }()
	bc.OnExit(func(_ BridgeExitInfo) {
		select {
		case exitCh <- struct{}{}:
		default:
		}
	})
	bc.StartAsync()

	select {
	case <-exitCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for BridgeClient OnExit (grandchild likely held pipes open)")
	}

	pidMu.Lock()
	gcpid := grandchildPID
	pidMu.Unlock()
	if gcpid <= 0 {
		t.Fatalf("failed to capture grandchild PID from stderr")
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		err := syscall.Kill(gcpid, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(gcpid, syscall.SIGKILL)
			t.Fatalf("DSH grandchild pid %d survived unexpected bridge exit (kill err=%v)", gcpid, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// P1-10: Serialized presentation.data and details must each stay <= 1 MiB in live & replay.
func TestRegressionP110ActivityPresentationAndDetails1MiBCap(t *testing.T) {
	hugeArg := strings.Repeat("Q", 1_050_000)

	// 1. Live projection check
	var liveEvents []EmittedEvent
	svc := NewDshProxyService(ServiceOptions{
		Emit:          func(ev EmittedEvent) { liveEvents = append(liveEvents, ev) },
		PluginVersion: PluginVersion,
	})
	capSess, _ := svc.Attach(AttachParams{SessionID: "s-cap", NativeSessionID: "nat-cap", CWD: "/tmp"})
	_ = svc.PrepareTurn("s-cap", "t-cap")
	svc.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
		"sessionId": capSess.BridgeSessionID, "nativeSeq": 0, "type": "turn/start", "data": map[string]any{"turn": 0},
	}})
	svc.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
		"sessionId": capSess.BridgeSessionID, "nativeSeq": 1, "type": "tool/call", "data": map[string]any{
			"turn": 0, "step": 0, "callId": "c-huge", "name": "write_file", "arguments": hugeArg,
		},
	}})
	svc.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
		"sessionId": capSess.BridgeSessionID, "nativeSeq": 2, "type": "tool/result", "data": map[string]any{
			"turn": 0, "message": map[string]any{"callId": "c-huge", "content": hugeArg},
		},
	}})

	checkedLive := 0
	for _, ev := range liveEvents {
		if ev.Method != proxysdk.NotifyActivityUpdated {
			continue
		}
		checkedLive++
		d := ev.Params["data"].(map[string]any)
		pres := d["presentation"].(map[string]any)
		pBytes, _ := proxysdk.MarshalCompactJSON(pres["data"])
		if len(pBytes) > proxysdk.MaxActivityJSONBytes {
			t.Fatalf("live presentation.data exceeded 1 MiB: %d bytes", len(pBytes))
		}
		if det, ok := d["details"]; ok && det != nil {
			dBytes, _ := proxysdk.MarshalCompactJSON(det)
			if len(dBytes) > proxysdk.MaxActivityJSONBytes {
				t.Fatalf("live details exceeded 1 MiB: %d bytes", len(dBytes))
			}
		}
	}
	if checkedLive != 2 {
		t.Fatalf("expected 2 live activity events, got %d", checkedLive)
	}
	dumpDSHConformanceFixture("dsh_huge_activity_live", liveEvents)

	// 2. Replay projection check
	proxy, _ := NewProxy(ProxyOptions{Bridge: &stubBridge{}})
	seq := 0
	var cw *int64
	callEvs := proxy.replayEventsFor("s-cap", "nat-cap", "rev", "replay-s-cap-4", "tool/call", map[string]any{
		"turn": 0, "step": 0, "callId": "c-huge", "name": "write_file", "arguments": hugeArg,
	}, 1, &seq, &cw)
	resEvs := proxy.replayEventsFor("s-cap", "nat-cap", "rev", "replay-s-cap-4", "tool/result", map[string]any{
		"turn": 0, "message": map[string]any{"callId": "c-huge", "content": hugeArg},
	}, 2, &seq, &cw)
	for _, ev := range append(callEvs, resEvs...) {
		d := ev["data"].(map[string]any)
		pres := d["presentation"].(map[string]any)
		pBytes, _ := proxysdk.MarshalCompactJSON(pres["data"])
		if len(pBytes) > proxysdk.MaxActivityJSONBytes {
			t.Fatalf("replay presentation.data exceeded 1 MiB: %d bytes", len(pBytes))
		}
		if det, ok := d["details"]; ok && det != nil {
			dBytes, _ := proxysdk.MarshalCompactJSON(det)
			if len(dBytes) > proxysdk.MaxActivityJSONBytes {
				t.Fatalf("replay details exceeded 1 MiB: %d bytes", len(dBytes))
			}
		}
	}
	dumpDSHConformanceFixture("dsh_huge_activity_replay", map[string]any{
		"replayStreamId": "replay-s-cap-4",
		"events":         append(callEvs, resEvs...),
		"nextCursor":     nil,
	})
}

// P1-11: Bridge crash after turn.start acceptance but before native turn/start
// must terminalize the pending accepted turn with turn.started -> turn.failed -> session.updated(error).
func TestRegressionP111BridgeCrashTerminalizesPendingTurnBeforeNativeTurnStart(t *testing.T) {
	h := startProxyServer(t, "crash_after_turn_accept", "", "")
	_, _ = h.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	sRes, errObj := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-crash-pend",
		"workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}},
		"config":    map[string]any{},
	})
	if errObj != nil {
		t.Fatalf("session.create failed: %#v", errObj)
	}
	streamID := sRes["session"].(map[string]any)["streamId"].(string)

	if _, errObj := h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-crash-pend",
		"streamId":  streamID,
		"turnId":    "t-pend-1",
		"input":     []map[string]any{{"type": "text", "text": "crash right after accept"}},
		"config":    map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	}); errObj != nil {
		t.Fatalf("turn.start failed: %#v", errObj)
	}

	if got := h.readNotifUntil(func(n map[string]any) bool {
		if n["method"] != proxysdk.NotifySessionUpdated {
			return false
		}
		p, _ := n["params"].(map[string]any)
		d, _ := p["data"].(map[string]any)
		return d != nil && d["state"] == "error"
	}, 5*time.Second); got == nil {
		t.Fatalf("expected session.updated(state=error) after bridge crash")
	}

	var methods []string
	var failedTurnID string
	h.mu.Lock()
	notifs := append([]map[string]any(nil), h.notifs...)
	h.mu.Unlock()
	for _, n := range notifs {
		m, _ := n["method"].(string)
		p, _ := n["params"].(map[string]any)
		if p["sessionId"] != "s-crash-pend" {
			continue
		}
		methods = append(methods, m)
		if m == proxysdk.NotifyTurnFailed {
			failedTurnID, _ = p["turnId"].(string)
		}
	}
	if failedTurnID != "t-pend-1" {
		t.Fatalf("expected turn.failed for pending turn t-pend-1, got methods=%v failedTurnID=%q", methods, failedTurnID)
	}
	// Ensure turn.started preceded turn.failed.
	startedIdx, failedIdx := -1, -1
	for i, m := range methods {
		if m == proxysdk.NotifyTurnStarted && startedIdx == -1 {
			startedIdx = i
		}
		if m == proxysdk.NotifyTurnFailed && failedIdx == -1 {
			failedIdx = i
		}
	}
	if startedIdx < 0 || failedIdx < 0 || startedIdx >= failedIdx {
		t.Fatalf("expected turn.started before turn.failed, got %v", methods)
	}
}

// P1-12: Notification holds must not release before Response (except sidechat.close barrier)
// and concurrent callbacks arriving during flush must never overtake buffered notifications.
func TestRegressionP112NotificationHoldFlushOrderAndSidechatBarrier(t *testing.T) {
	proxy, err := NewProxy(ProxyOptions{Bridge: &stubBridge{}})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	var (
		mu             sync.Mutex
		order          []string
		firstFlushedCh = make(chan struct{})
		unblockFirstCh = make(chan struct{})
		injectedOnce   sync.Once
	)
	proxy.SetEmitSink(func(_ string, params any) {
		pm, _ := params.(map[string]any)
		tag, _ := pm["tag"].(string)
		if tag == "e1" {
			injectedOnce.Do(func() {
				close(firstFlushedCh)
				<-unblockFirstCh
			})
		}
		mu.Lock()
		order = append(order, tag)
		mu.Unlock()
	})

	proxy.holdMu.Lock()
	proxy.holds["s1"] = &dshNotificationHold{depth: 1}
	proxy.holdMu.Unlock()

	proxy.emit(proxysdk.NotifyContentDelta, map[string]any{"sessionId": "s1", "tag": "e1"})
	proxy.emit(proxysdk.NotifyContentDelta, map[string]any{"sessionId": "s1", "tag": "e2"})

	done := make(chan struct{})
	go func() {
		proxy.releaseSessionHolds([]string{"s1"})
		close(done)
	}()

	<-firstFlushedCh
	proxy.emit(proxysdk.NotifyContentDelta, map[string]any{"sessionId": "s1", "tag": "e3"})
	close(unblockFirstCh)
	<-done

	mu.Lock()
	got := append([]string(nil), order...)
	mu.Unlock()
	if strings.Join(got, ",") != "e1,e2,e3" {
		t.Fatalf("expected strict FIFO e1,e2,e3 during drain, got %v", got)
	}
}

// P2-01: gian.translation=true is rejected unconditionally in session.create and session.fork.
func TestRegressionP201TranslationRejectedUnconditionally(t *testing.T) {
	proxy, err := NewProxy(ProxyOptions{
		Bridge: &stubBridge{},
		Getenv: func(k string) string {
			if k == proxysdk.RuntimeBinEnv {
				return "/fake/dsh"
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	_, errCreate := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-tr-only",
		"workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}},
		"config":    map[string]any{},
	}, map[string]any{"gian": map[string]any{"translation": true}})
	var svcErr *ServiceError
	if !errors.As(errCreate, &svcErr) || svcErr.DomainCode != string(proxysdk.DomainConfigValueInvalid) {
		t.Fatalf("expected CONFIG_VALUE_INVALID for standalone gian.translation=true, got %v", errCreate)
	}
}

// P2-02: Missing Node launch error must be preserved as a structured JSON-RPC
// RUNTIME_UNAVAILABLE error (with details.reason = RUNTIME_NOT_FOUND) on initialize.
func TestRegressionP202MissingNodeStructuredInitializeError(t *testing.T) {
	_, launchErr := ResolveNodeBinary(func(k string) string {
		if k == NodeBinEnv {
			return "/nonexistent/gian-missing-node-bin"
		}
		return ""
	})
	if launchErr == nil {
		t.Fatalf("expected ResolveNodeBinary error")
	}

	reqLines := strings.Join([]string{
		`{"jsonrpc":"2.0","id":"1","method":"initialize","params":{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"test","version":"0.8.0"}}}`,
		`{"jsonrpc":"2.0","id":"2","method":"shutdown","params":{}}`,
	}, "\n") + "\n"

	var out bytes.Buffer
	var stderr bytes.Buffer
	code := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
		Tag:              "dsh-proxy-test",
		ErrorMapper:      ErrorMapper,
		BarrierMethods:   BarrierMethods,
		PipelinedMethods: PipelinedMethods,
		OvertakeMethods:  OvertakeMethods,
		LaneKey:          LaneKey,
		Input:            strings.NewReader(reqLines),
		Output:           &out,
		Stderr:           &stderr,
		CreateHandler: func(_ proxysdk.NotificationSink, emitImmediate proxysdk.NotificationSink) (proxysdk.Handler, error) {
			return NewProxy(ProxyOptions{
				LaunchError:   launchErr,
				PluginVersion: PluginVersion,
				Emit:          emitImmediate,
			})
		},
	})
	if code != 0 {
		t.Fatalf("expected clean exit code 0 after shutdown, got %d (stderr=%s)", code, stderr.String())
	}

	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected 2 JSON-RPC responses, got %q", out.String())
	}
	var initResp map[string]any
	if err := json.Unmarshal([]byte(lines[0]), &initResp); err != nil {
		t.Fatalf("unmarshal init response: %v", err)
	}
	errObj, _ := initResp["error"].(map[string]any)
	if errObj == nil || int(errObj["code"].(float64)) != proxysdk.CodeDomainError {
		t.Fatalf("expected -32000 domain error, got %#v", initResp)
	}
	data, _ := errObj["data"].(map[string]any)
	if data["domainCode"] != string(proxysdk.DomainRuntimeUnavailable) {
		t.Fatalf("expected RUNTIME_UNAVAILABLE, got %#v", data)
	}
	details, _ := data["details"].(map[string]any)
	if details["reason"] != ReasonRuntimeNotFound {
		t.Fatalf("expected details.reason=RUNTIME_NOT_FOUND, got %#v", details)
	}
}

// P2-03: Quota and customization bridge responses are validated against shipping schemas
// and invalid payloads fail closed with schema-valid degraded envelopes.
func TestRegressionP203QuotaAndCustomizationSchemaValidation(t *testing.T) {
	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"account.quota.read": func(_ map[string]any) (map[string]any, error) {
			// Invalid source:"api" and status:"ok" must be caught and degraded cleanly.
			return map[string]any{
				"source":       "api",
				"status":       "ok",
				"authRevision": strings.Repeat("a", 64),
				"error":        nil,
				"windows":      []any{},
				"balances":     []any{},
			}, nil
		},
		"customization.list": func(params map[string]any) (map[string]any, error) {
			// Invalid item missing required kind-specific `skill` object must fail closed.
			return map[string]any{
				"kind":         params["kind"],
				"status":       "ok",
				"completeness": "effective",
				"observedAt":   NowISO(),
				"items": []any{map[string]any{
					"id":         "ci1_" + strings.Repeat("a", 32),
					"kind":       params["kind"],
					"name":       "broken-skill",
					"activation": "enabled",
					"scope":      map[string]any{"level": "user"},
					"origin":     map[string]any{"kind": "user_file"},
					"discovery":  map[string]any{"method": "provider_api"},
				}},
				"truncated":   false,
				"diagnostics": []any{},
			}, nil
		},
	}}
	proxy, err := NewProxy(ProxyOptions{
		Bridge: br,
		Getenv: func(k string) string {
			if k == proxysdk.RuntimeBinEnv {
				return "/fake/dsh"
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	qRes, err := dispatchStub(t, proxy, proxysdk.MethodAccountQuotaRead, map[string]any{
		"model":         "deepseek-flash",
		"provider":      "deepseek-official",
		"identityNonce": strings.Repeat("b", 64),
	}, nil)
	if err != nil {
		t.Fatalf("account.quota.read returned unexpected error: %v", err)
	}
	if qRes["status"] != "error" || qRes["error"] != "invalid_response" {
		t.Fatalf("expected invalid quota payload to fail closed with status=error error=invalid_response, got %#v", qRes)
	}
	dumpDSHConformanceFixture("dsh_quota_degraded", qRes)

	cRes, err := dispatchStub(t, proxy, proxysdk.MethodCustomizationList, map[string]any{"kind": "skill"}, nil)
	if err != nil {
		t.Fatalf("customization.list returned unexpected error: %v", err)
	}
	if cRes["status"] != "unavailable" || cRes["completeness"] != "none" || len(cRes["items"].([]any)) != 0 {
		t.Fatalf("expected invalid customization payload to fail closed with status=unavailable completeness=none items=[], got %#v", cRes)
	}
	dumpDSHConformanceFixture("dsh_customization_degraded", cRes)

	// Also verify schema-valid quota & customization responses pass through cleanly.
	br.mu.Lock()
	br.handlers["account.quota.read"] = func(_ map[string]any) (map[string]any, error) {
		return map[string]any{
			"status":       "ready",
			"authRevision": strings.Repeat("a", 64),
			"error":        nil,
			"windows":      []any{},
			"balances": []any{
				map[string]any{"currency": "CNY", "total": "42.50", "granted": "10.00", "toppedUp": "32.50"},
			},
		}, nil
	}
	br.handlers["customization.list"] = func(params map[string]any) (map[string]any, error) {
		return map[string]any{
			"kind":         params["kind"],
			"status":       "ok",
			"completeness": "effective",
			"observedAt":   NowISO(),
			"items": []any{map[string]any{
				"id":         "ci1_" + strings.Repeat("7", 32),
				"kind":       params["kind"],
				"name":       "dsh-helper",
				"activation": "enabled",
				"scope":      map[string]any{"level": "user"},
				"origin":     map[string]any{"kind": "user_file"},
				"discovery":  map[string]any{"method": "provider_api"},
				"skill": map[string]any{
					"format":         "agent-skill",
					"userInvocable":  true,
					"modelInvocable": true,
				},
			}},
			"truncated":   false,
			"diagnostics": []any{},
		}, nil
	}
	br.handlers["customization.detail"] = func(params map[string]any) (map[string]any, error) {
		return map[string]any{
			"kind":        params["kind"],
			"id":          params["id"],
			"status":      "ok",
			"observedAt":  NowISO(),
			"text":        "# dsh-helper",
			"truncated":   false,
			"diagnostics": []any{},
		}, nil
	}
	br.mu.Unlock()

	qValid, err := dispatchStub(t, proxy, proxysdk.MethodAccountQuotaRead, map[string]any{
		"model": "deepseek-flash", "provider": "deepseek-official", "identityNonce": strings.Repeat("b", 64),
	}, nil)
	if err != nil || qValid["status"] != "ready" {
		t.Fatalf("expected valid quota ready, got %#v err=%v", qValid, err)
	}
	dumpDSHConformanceFixture("dsh_quota_valid", qValid)

	cValid, err := dispatchStub(t, proxy, proxysdk.MethodCustomizationList, map[string]any{"kind": "skill"}, nil)
	if err != nil || cValid["status"] != "ok" {
		t.Fatalf("expected valid customization list ok, got %#v err=%v", cValid, err)
	}
	dumpDSHConformanceFixture("dsh_customization_valid", cValid)

	dValid, err := dispatchStub(t, proxy, proxysdk.MethodCustomizationDetail, map[string]any{
		"kind": "skill", "id": "ci1_" + strings.Repeat("7", 32),
	}, nil)
	if err != nil || dValid["status"] != "ok" {
		t.Fatalf("expected valid customization detail ok, got %#v err=%v", dValid, err)
	}
	dumpDSHConformanceFixture("dsh_customization_detail_valid", dValid)

	// Round 2 P2-03 edge cases:
	// 1) quota resetAt = 1e16 (> Number.MAX_SAFE_INTEGER) must fail closed.
	br.mu.Lock()
	br.handlers["account.quota.read"] = func(_ map[string]any) (map[string]any, error) {
		return map[string]any{
			"status":       "ready",
			"authRevision": strings.Repeat("a", 64),
			"error":        nil,
			"windows": []any{map[string]any{
				"id":                    "daily",
				"label":                 "Daily",
				"usedRatio":             0.25,
				"resetAt":               float64(1e16),
				"windowDurationMinutes": 1440,
			}},
			"balances": []any{},
		}, nil
	}
	// 2) MCP customization with negative toolCount (-1) must fail closed.
	br.handlers["customization.list"] = func(_ map[string]any) (map[string]any, error) {
		return map[string]any{
			"kind":         "mcp",
			"status":       "ok",
			"completeness": "effective",
			"observedAt":   NowISO(),
			"items": []any{map[string]any{
				"id":         "ci1_" + strings.Repeat("8", 32),
				"kind":       "mcp",
				"name":       "bad-mcp",
				"activation": "enabled",
				"scope":      map[string]any{"level": "user"},
				"origin":     map[string]any{"kind": "user_file"},
				"discovery":  map[string]any{"method": "provider_api"},
				"mcp": map[string]any{
					"transport": "http",
					"toolCount": float64(-1),
				},
			}},
			"truncated":   false,
			"diagnostics": []any{},
		}, nil
	}
	// 3) customization.detail bridge error with 5,000-byte error text must be bounded <= 4096 UTF-8 bytes.
	br.handlers["customization.detail"] = func(_ map[string]any) (map[string]any, error) {
		return nil, errors.New(strings.Repeat("E", 5000))
	}
	br.mu.Unlock()

	qBigReset, err := dispatchStub(t, proxy, proxysdk.MethodAccountQuotaRead, map[string]any{
		"model": "deepseek-flash", "provider": "deepseek-official", "identityNonce": strings.Repeat("b", 64),
	}, nil)
	if err != nil || qBigReset["status"] != "error" || qBigReset["error"] != "invalid_response" {
		t.Fatalf("expected resetAt=1e16 to degrade to error/invalid_response, got %#v err=%v", qBigReset, err)
	}
	dumpDSHConformanceFixture("dsh_quota_unsafe_int_degraded", qBigReset)

	mcpNegTool, err := dispatchStub(t, proxy, proxysdk.MethodCustomizationList, map[string]any{"kind": "mcp"}, nil)
	if err != nil || mcpNegTool["status"] != "unavailable" || len(mcpNegTool["items"].([]any)) != 0 {
		t.Fatalf("expected negative MCP toolCount to degrade to unavailable, got %#v err=%v", mcpNegTool, err)
	}
	dumpDSHConformanceFixture("dsh_mcp_neg_toolcount_degraded", mcpNegTool)

	detLongErr, err := dispatchStub(t, proxy, proxysdk.MethodCustomizationDetail, map[string]any{
		"kind": "skill", "id": "ci1_" + strings.Repeat("7", 32),
	}, nil)
	if err != nil || detLongErr["status"] != "unavailable" {
		t.Fatalf("expected degraded unavailable detail, got %#v err=%v", detLongErr, err)
	}
	diags, _ := detLongErr["diagnostics"].([]any)
	if len(diags) != 1 || len(diags[0].(map[string]any)["message"].(string)) > 4096 {
		t.Fatalf("expected detail error diagnostic bounded <= 4096 bytes, got %#v", diags)
	}
	dumpDSHConformanceFixture("dsh_detail_long_err_bounded", detLongErr)
}

// P1-12: Delayed overtake turn.interrupt overlapping sidechat.close (and session.close)
// must serialize cleanly so ALL content/terminal notifications flush BEFORE close responds,
// and ZERO notifications arrive after close responds.
func TestRegressionP112DelayedInterruptOverlappingSidechatAndSessionClose(t *testing.T) {
	type wireFrame struct {
		Kind   string         `json:"kind"` // "response" or "notification"
		ID     string         `json:"id,omitempty"`
		Method string         `json:"method,omitempty"`
		Params map[string]any `json:"params,omitempty"`
		Result any            `json:"result,omitempty"`
	}

	var (
		frameMu    sync.Mutex
		frames     []wireFrame
		interStart = make(chan struct{})
		releaseInt = make(chan struct{})
		proxy      *DshProxy
	)
	record := func(f wireFrame) {
		frameMu.Lock()
		frames = append(frames, f)
		frameMu.Unlock()
	}

	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"session.fork": func(params map[string]any) (map[string]any, error) {
			sid, _ := params["sessionId"].(string)
			return map[string]any{"session": map[string]any{"sessionId": sid, "nativeId": "nat-" + sid, "cwd": "/tmp"}}, nil
		},
		"turn.start": func(params map[string]any) (map[string]any, error) {
			sid, _ := params["sessionId"].(string)
			proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
				"sessionId": sid, "nativeSeq": 1, "type": "turn/start", "data": map[string]any{"turn": 0},
			}})
			proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
				"sessionId": sid, "nativeSeq": 2, "type": "step/start", "data": map[string]any{"turn": 0, "step": 0},
			}})
			proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
				"sessionId": sid, "nativeSeq": 3, "type": "assistant/chunk", "data": map[string]any{
					"turn": 0, "step": 0, "chunk": map[string]any{"type": "text-delta", "index": 0, "text": "partial"},
				},
			}})
			return map[string]any{"ok": true}, nil
		},
		"turn.interrupt": func(_ map[string]any) (map[string]any, error) {
			close(interStart)
			<-releaseInt
			return map[string]any{"ok": true}, nil
		},
		"session.close": func(_ map[string]any) (map[string]any, error) {
			return map[string]any{"ok": true}, nil
		},
	}}

	var err error
	proxy, err = NewProxy(ProxyOptions{
		Bridge:  br,
		DataDir: t.TempDir(),
		Getenv: func(k string) string {
			if k == proxysdk.RuntimeBinEnv {
				return "/fake/dsh"
			}
			return ""
		},
		Emit: func(method string, params any) {
			pm, _ := params.(map[string]any)
			record(wireFrame{Kind: "notification", Method: method, Params: pm})
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}

	callTracked := func(id, method string, params map[string]any) map[string]any {
		rawP, _ := proxysdk.MarshalCompactJSON(params)
		var gotRes any
		var gotErr error
		_ = proxy.Dispatch(context.Background(), proxysdk.WireRequest{
			ID:     id,
			Method: method,
			Params: rawP,
		}, func(res any, err error) {
			gotRes = res
			gotErr = err
			if err == nil {
				record(wireFrame{Kind: "response", ID: id, Method: method, Result: res})
			}
		})
		if gotErr != nil {
			t.Fatalf("%s failed: %v", method, gotErr)
		}
		raw, _ := proxysdk.MarshalCompactJSON(gotRes)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out
	}

	initRes := callTracked("req-init", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	_ = callTracked("req-cat", proxysdk.MethodCatalogList, map[string]any{})
	parentRes := callTracked("req-create", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "parent-1",
		"workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}},
		"config":    map[string]any{},
	})
	parentStream := parentRes["session"].(map[string]any)["streamId"].(string)
	scRes := callTracked("req-sc-create", proxysdk.MethodSidechatCreate, map[string]any{
		"sidechatId":      "sc-1",
		"parentSessionId": "parent-1",
		"parentStreamId":  parentStream,
		"anchor":          map[string]any{"type": "head"},
		"config":          map[string]any{},
	})
	sc := scRes["sidechat"].(map[string]any)
	scStream := sc["streamId"].(string)
	resumeRef := sc["resumeRef"].(map[string]any)

	_ = callTracked("req-sc-turn", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sc-1",
		"streamId":  scStream,
		"turnId":    "sc-t1",
		"input":     []map[string]any{{"type": "text", "text": "hello sidechat"}},
		"config":    map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	})

	// Launch delayed turn.interrupt concurrently with sidechat.close.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_ = callTracked("req-sc-int", proxysdk.MethodTurnInterrupt, map[string]any{
			"sessionId": "sc-1", "streamId": scStream, "turnId": "sc-t1",
		})
	}()
	<-interStart
	go func() {
		defer wg.Done()
		_ = callTracked("req-sc-close", proxysdk.MethodSidechatClose, map[string]any{
			"sidechatId": "sc-1",
			"streamId":   scStream,
			"resumeRef":  resumeRef,
		})
	}()
	// Give sidechat.close time to hit the close barrier while interrupt holds the session.
	time.Sleep(60 * time.Millisecond)
	close(releaseInt)
	wg.Wait()

	// Also verify late bridge notification for closed sidechat is dropped.
	proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
		"sessionId": "sc-1", "nativeSeq": 99, "type": "assistant/chunk", "data": map[string]any{"turn": 0, "step": 0, "kind": "text", "text": "late"},
	}})

	// Inspect ordering: content.completed & turn.completed for sc-1 MUST precede req-sc-close response,
	// and ZERO sc-1 notifications may appear after req-sc-close response.
	frameMu.Lock()
	snapshot := append([]wireFrame(nil), frames...)
	frameMu.Unlock()

	closeIdx := -1
	contentDoneIdx := -1
	turnDoneIdx := -1
	for i, f := range snapshot {
		if f.Kind == "response" && f.ID == "req-sc-close" {
			closeIdx = i
		}
		if f.Kind == "notification" && f.Params["sessionId"] == "sc-1" {
			if closeIdx >= 0 && i > closeIdx {
				t.Fatalf("notification %s for sc-1 emitted AFTER sidechat.close response (closeIdx=%d, notifIdx=%d)", f.Method, closeIdx, i)
			}
			if f.Method == proxysdk.NotifyContentCompleted {
				contentDoneIdx = i
			}
			if f.Method == proxysdk.NotifyTurnCompleted {
				turnDoneIdx = i
			}
		}
	}
	if closeIdx < 0 || contentDoneIdx < 0 || turnDoneIdx < 0 {
		t.Fatalf("missing expected frames: closeIdx=%d contentDoneIdx=%d turnDoneIdx=%d", closeIdx, contentDoneIdx, turnDoneIdx)
	}
	if !(contentDoneIdx < turnDoneIdx && turnDoneIdx < closeIdx) {
		t.Fatalf("expected content.completed (%d) < turn.completed (%d) < sidechat.close response (%d)", contentDoneIdx, turnDoneIdx, closeIdx)
	}

	// Also verify ordinary session.close barrier + post-close notification drop.
	_ = callTracked("req-p-turn", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "parent-1", "streamId": parentStream, "turnId": "p-t1",
		"input":  []map[string]any{{"type": "text", "text": "hello parent"}},
		"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	})
	_ = callTracked("req-p-close", proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "parent-1", "streamId": parentStream,
	})
	proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
		"sessionId": "parent-1", "nativeSeq": 99, "type": "assistant/chunk", "data": map[string]any{"turn": 0, "step": 0, "kind": "text", "text": "late-parent"},
	}})

	frameMu.Lock()
	finalFrames := append([]wireFrame(nil), frames...)
	frameMu.Unlock()
	pCloseIdx := -1
	pTurnDoneIdx := -1
	for i, f := range finalFrames {
		if f.Kind == "response" && f.ID == "req-p-close" {
			pCloseIdx = i
		}
		if f.Kind == "notification" && f.Params["sessionId"] == "parent-1" {
			if pCloseIdx >= 0 && i > pCloseIdx {
				t.Fatalf("notification %s for parent-1 emitted AFTER session.close response", f.Method)
			}
			if f.Method == proxysdk.NotifyTurnCompleted {
				pTurnDoneIdx = i
			}
		}
	}
	if pCloseIdx < 0 || pTurnDoneIdx < 0 || pTurnDoneIdx >= pCloseIdx {
		t.Fatalf("expected parent turn.completed (%d) before session.close response (%d)", pTurnDoneIdx, pCloseIdx)
	}

	dumpDSHConformanceFixture("dsh_close_barrier_transcript", map[string]any{
		"initResult": initRes,
		"scStream":   scStream,
		"resumeRef":  resumeRef,
		"pStream":    parentStream,
		"frames":     finalFrames,
	})
}

// P2-02: Malformed GIAN_DSH_HOST_ARGS and profile ENOTDIR must normalize to
// RUNTIME_UNAVAILABLE with a structured non-empty details.reason on initialize.
func TestRegressionP202MalformedHostArgsAndProfileENOTDIR(t *testing.T) {
	runInitErr := func(t *testing.T, launchErr error) map[string]any {
		t.Helper()
		reqLines := strings.Join([]string{
			`{"jsonrpc":"2.0","id":"1","method":"initialize","params":{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"test","version":"0.8.0"}}}`,
			`{"jsonrpc":"2.0","id":"2","method":"shutdown","params":{}}`,
		}, "\n") + "\n"
		var out, stderr bytes.Buffer
		code := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
			Tag:              "dsh-proxy-p202",
			ErrorMapper:      ErrorMapper,
			BarrierMethods:   BarrierMethods,
			PipelinedMethods: PipelinedMethods,
			OvertakeMethods:  OvertakeMethods,
			LaneKey:          LaneKey,
			Input:            strings.NewReader(reqLines),
			Output:           &out,
			Stderr:           &stderr,
			CreateHandler: func(_ proxysdk.NotificationSink, emitImmediate proxysdk.NotificationSink) (proxysdk.Handler, error) {
				return NewProxy(ProxyOptions{
					LaunchError:   launchErr,
					PluginVersion: PluginVersion,
					Emit:          emitImmediate,
				})
			},
		})
		if code != 0 {
			t.Fatalf("expected exit 0 after shutdown, got %d (stderr=%s)", code, stderr.String())
		}
		lines := strings.Split(strings.TrimSpace(out.String()), "\n")
		var resp map[string]any
		if err := json.Unmarshal([]byte(lines[0]), &resp); err != nil {
			t.Fatalf("unmarshal response: %v", err)
		}
		return resp
	}

	// Case 1: Malformed GIAN_DSH_HOST_ARGS
	_, argsErr := ParseLaunchArgs(nil, func(k string) string {
		switch k {
		case "GIAN_DSH_HOST_ENTRY":
			return "/usr/bin/true"
		case "GIAN_DSH_HOST_ARGS":
			return "{not-a-json-array"
		}
		return ""
	}, "")
	if argsErr == nil {
		t.Fatalf("expected ParseLaunchArgs error for malformed GIAN_DSH_HOST_ARGS")
	}
	resp1 := runInitErr(t, argsErr)
	data1 := resp1["error"].(map[string]any)["data"].(map[string]any)
	if data1["domainCode"] != string(proxysdk.DomainRuntimeUnavailable) {
		t.Fatalf("malformed GIAN_DSH_HOST_ARGS expected RUNTIME_UNAVAILABLE, got %#v", resp1)
	}
	if reason, _ := data1["details"].(map[string]any)["reason"].(string); reason == "" {
		t.Fatalf("malformed GIAN_DSH_HOST_ARGS expected non-empty details.reason, got %#v", resp1)
	}

	// Case 2: Profile ENOTDIR (regular file blocking DSH_HOME)
	blocker := filepath.Join(t.TempDir(), "dsh-home-file")
	if err := os.WriteFile(blocker, []byte("file-not-dir"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	fakeBridgeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(fakeBridgeDir, "package.json"), []byte(`{"name":"@gian/dsh-bridge"}`), 0o644); err != nil {
		t.Fatalf("write fake bridge package.json: %v", err)
	}
	_, profErr := EnsureGianProfile(func(k string) string {
		switch k {
		case "DSH_HOME":
			return blocker
		case "GIAN_DSH_BRIDGE_DIR":
			return fakeBridgeDir
		}
		return ""
	}, "")
	if profErr == nil {
		t.Fatalf("expected EnsureGianProfile ENOTDIR error")
	}
	resp2 := runInitErr(t, profErr)
	data2 := resp2["error"].(map[string]any)["data"].(map[string]any)
	if data2["domainCode"] != string(proxysdk.DomainRuntimeUnavailable) {
		t.Fatalf("profile ENOTDIR expected RUNTIME_UNAVAILABLE, got %#v", resp2)
	}
	if reason, _ := data2["details"].(map[string]any)["reason"].(string); reason == "" {
		t.Fatalf("profile ENOTDIR expected non-empty details.reason, got %#v", resp2)
	}
}

func countOpenFDsDSH(t *testing.T) int {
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

// P2-05: Repeated DSH BridgeClient start/stop cycles with GC disabled must not leak pipe FDs.
func TestRegressionP205BridgeClientStopNoFDLeak(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX FD count test")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	runCycle := func() {
		bc := NewBridgeClient(BridgeClientOptions{
			Command: exe,
			Args:    []string{"-test.run=^TestHelperProcess$", "--"},
			Env: map[string]string{
				"GO_WANT_FAKE_DSH": "1",
				"DSH_FAKE_MODE":    "normal",
			},
			StartTimeout: 5 * time.Second,
			StderrSink:   func(string) {},
		})
		bc.StartAsync()
		if _, err := bc.Ready(context.Background()); err != nil {
			_ = bc.Stop()
			t.Fatalf("BridgeClient Ready: %v", err)
		}
		if err := bc.Stop(); err != nil {
			t.Fatalf("BridgeClient Stop: %v", err)
		}
	}

	// Warm up one cycle before disabling GC.
	runCycle()

	prevGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(prevGC)

	before := countOpenFDsDSH(t)
	for i := 0; i < 8; i++ {
		runCycle()
	}
	after := countOpenFDsDSH(t)
	if after-before > 2 {
		t.Fatalf("pipe FD leak detected across 8 DSH cycles with GC disabled: before=%d after=%d (delta=%d)", before, after, after-before)
	}
}

// P1-R3-02: Accepted pending turns (where native turn/start has not yet arrived)
// must be finalized with turn.started + turn.completed strictly before both
// sidechat.close and session.close respond, and late native events must be suppressed.
func TestRegressionP1R302PendingAcceptedTurnFinalizedOnClose(t *testing.T) {
	type wireFrame struct {
		Kind   string         `json:"kind"` // "response" or "notification"
		ID     string         `json:"id,omitempty"`
		Method string         `json:"method,omitempty"`
		Params map[string]any `json:"params,omitempty"`
		Result any            `json:"result,omitempty"`
	}

	var (
		frameMu sync.Mutex
		frames  []wireFrame
		proxy   *DshProxy
		lateWG  sync.WaitGroup
	)
	record := func(f wireFrame) {
		frameMu.Lock()
		frames = append(frames, f)
		frameMu.Unlock()
	}

	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"session.fork": func(params map[string]any) (map[string]any, error) {
			sid, _ := params["sessionId"].(string)
			return map[string]any{"session": map[string]any{"sessionId": sid, "nativeId": "nat-" + sid, "cwd": "/tmp"}}, nil
		},
		"turn.start": func(params map[string]any) (map[string]any, error) {
			sid, _ := params["sessionId"].(string)
			// Delay native turn/start by 250ms so interrupt + close happen while the turn
			// is still only in PendingGianTurns.
			lateWG.Add(1)
			go func() {
				defer lateWG.Done()
				time.Sleep(250 * time.Millisecond)
				proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
					"sessionId": sid, "nativeSeq": 1, "type": "turn/start", "data": map[string]any{"turn": 0},
				}})
				proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
					"sessionId": sid, "nativeSeq": 2, "type": "assistant/chunk", "data": map[string]any{
						"turn": 0, "step": 0, "chunk": map[string]any{"type": "text-delta", "index": 0, "text": "late-after-close"},
					},
				}})
			}()
			return map[string]any{"ok": true}, nil
		},
		"turn.interrupt": func(_ map[string]any) (map[string]any, error) {
			return map[string]any{"ok": true}, nil
		},
		"session.close": func(_ map[string]any) (map[string]any, error) {
			return map[string]any{"ok": true}, nil
		},
	}}

	var err error
	proxy, err = NewProxy(ProxyOptions{
		Bridge:  br,
		DataDir: t.TempDir(),
		Getenv: func(k string) string {
			if k == proxysdk.RuntimeBinEnv {
				return "/fake/dsh"
			}
			return ""
		},
		Emit: func(method string, params any) {
			pm, _ := params.(map[string]any)
			record(wireFrame{Kind: "notification", Method: method, Params: pm})
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}

	callTracked := func(id, method string, params map[string]any) map[string]any {
		rawP, _ := proxysdk.MarshalCompactJSON(params)
		var gotRes any
		var gotErr error
		_ = proxy.Dispatch(context.Background(), proxysdk.WireRequest{
			ID: id, Method: method, Params: rawP,
		}, func(r any, e error) {
			gotRes = r
			gotErr = e
			if e == nil {
				record(wireFrame{Kind: "response", ID: id, Result: r})
			}
		})
		if gotErr != nil {
			t.Fatalf("%s (%s) failed: %v", method, id, gotErr)
		}
		b, _ := proxysdk.MarshalCompactJSON(gotRes)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return m
	}

	callTracked("req-init", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	callTracked("req-cat", proxysdk.MethodCatalogList, map[string]any{})
	parentRes := callTracked("req-create", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "parent-r302", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	})
	parentStream := parentRes["session"].(map[string]any)["streamId"].(string)

	// 1. Sidechat pending turn -> interrupt -> close before native turn/start arrives.
	scRes := callTracked("req-sc-create", proxysdk.MethodSidechatCreate, map[string]any{
		"sidechatId": "sc-r302", "parentSessionId": "parent-r302", "parentStreamId": parentStream,
	})
	scObj := scRes["sidechat"].(map[string]any)
	scStream := scObj["streamId"].(string)
	scResumeRef := scObj["resumeRef"].(map[string]any)

	callTracked("req-sc-turn", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sc-r302", "streamId": scStream, "turnId": "sc-t-pending",
		"input":  []map[string]any{{"type": "text", "text": "hello pending sidechat"}},
		"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	})
	callTracked("req-sc-int", proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "sc-r302", "streamId": scStream, "turnId": "sc-t-pending",
	})
	callTracked("req-sc-close", proxysdk.MethodSidechatClose, map[string]any{
		"sidechatId": "sc-r302", "streamId": scStream, "resumeRef": scResumeRef,
	})

	// 2. Ordinary session pending turn -> interrupt -> close before native turn/start arrives.
	callTracked("req-p-turn", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "parent-r302", "streamId": parentStream, "turnId": "p-t-pending",
		"input":  []map[string]any{{"type": "text", "text": "hello pending parent"}},
		"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	})
	callTracked("req-p-int", proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "parent-r302", "streamId": parentStream, "turnId": "p-t-pending",
	})
	callTracked("req-p-close", proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "parent-r302", "streamId": parentStream,
	})

	// Wait for all delayed native turn/start + chunks to fire AFTER close and confirm suppression.
	lateWG.Wait()
	time.Sleep(25 * time.Millisecond)

	frameMu.Lock()
	finalFrames := append([]wireFrame(nil), frames...)
	frameMu.Unlock()

	checkPendingClose := func(sessionID, turnID, closeRespID string) {
		closeIdx := -1
		startedIdx := -1
		completedIdx := -1
		for i, f := range finalFrames {
			if f.Kind == "response" && f.ID == closeRespID {
				closeIdx = i
			}
			if f.Kind == "notification" && f.Params["sessionId"] == sessionID {
				if closeIdx >= 0 {
					t.Fatalf("%s received notification %q AFTER %s response (idx %d > %d)", sessionID, f.Method, closeRespID, i, closeIdx)
				}
				if f.Method == proxysdk.NotifyTurnStarted && f.Params["turnId"] == turnID {
					startedIdx = i
				}
				if f.Method == proxysdk.NotifyTurnCompleted && f.Params["turnId"] == turnID {
					completedIdx = i
					data, _ := f.Params["data"].(map[string]any)
					if data["stopReason"] != "interrupted" {
						t.Fatalf("%s expected stopReason=interrupted, got %#v", sessionID, data)
					}
				}
			}
		}
		if closeIdx < 0 || startedIdx < 0 || completedIdx < 0 || !(startedIdx < completedIdx && completedIdx < closeIdx) {
			t.Fatalf("%s expected turn.started < turn.completed < %s, got started=%d completed=%d close=%d", sessionID, closeRespID, startedIdx, completedIdx, closeIdx)
		}
	}

	checkPendingClose("sc-r302", "sc-t-pending", "req-sc-close")
	checkPendingClose("parent-r302", "p-t-pending", "req-p-close")

	dumpDSHConformanceFixture("dsh_p1r302_pending_close_transcript", map[string]any{
		"scStream":  scStream,
		"resumeRef": scResumeRef,
		"pStream":   parentStream,
		"frames":    finalFrames,
	})
}

// P2-R3-02: GIAN_DSH_HOST_ARGS must reject JSON `null`, `[null]`, `[123]`, and `["ok", null]`
// with structured RUNTIME_UNAVAILABLE + details.reason (and zero child spawn).
func TestRegressionP2R302NullAndNonStringHostArgsRejected(t *testing.T) {
	badInputs := []string{
		"null",
		"[null]",
		"[123]",
		`["ok", null]`,
	}
	for _, rawArgs := range badInputs {
		rawArgs := rawArgs
		t.Run(rawArgs, func(t *testing.T) {
			_, argsErr := ParseLaunchArgs(nil, func(k string) string {
				switch k {
				case "GIAN_DSH_HOST_ENTRY":
					return "/usr/bin/true"
				case "GIAN_DSH_HOST_ARGS":
					return rawArgs
				}
				return ""
			}, "")
			if argsErr == nil {
				t.Fatalf("expected ParseLaunchArgs to reject GIAN_DSH_HOST_ARGS=%s", rawArgs)
			}
			var domErr *proxysdk.DomainError
			if !errors.As(argsErr, &domErr) || domErr.Code != proxysdk.DomainRuntimeUnavailable {
				t.Fatalf("expected RUNTIME_UNAVAILABLE DomainError for %s, got %#v", rawArgs, argsErr)
			}
			if reason, _ := domErr.Details["reason"].(string); reason != ReasonRuntimeUnhealthy {
				t.Fatalf("expected details.reason=%s for %s, got %#v", ReasonRuntimeUnhealthy, rawArgs, domErr.Details)
			}
			if _, hasBridgeCode := domErr.Details["bridgeCode"]; hasBridgeCode {
				t.Fatalf("must not reach child spawn or emit bridgeCode for %s, got %#v", rawArgs, domErr.Details)
			}

			// Verify structured JSON-RPC error preserved through initialize.
			reqLines := strings.Join([]string{
				`{"jsonrpc":"2.0","id":"1","method":"initialize","params":{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"test","version":"0.8.0"}}}`,
				`{"jsonrpc":"2.0","id":"2","method":"shutdown","params":{}}`,
			}, "\n") + "\n"
			var out, stderr bytes.Buffer
			code := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
				Tag:              "dsh-proxy-p2r302",
				ErrorMapper:      ErrorMapper,
				BarrierMethods:   BarrierMethods,
				PipelinedMethods: PipelinedMethods,
				OvertakeMethods:  OvertakeMethods,
				LaneKey:          LaneKey,
				Input:            strings.NewReader(reqLines),
				Output:           &out,
				Stderr:           &stderr,
				CreateHandler: func(_ proxysdk.NotificationSink, emitImmediate proxysdk.NotificationSink) (proxysdk.Handler, error) {
					return NewProxy(ProxyOptions{
						LaunchError:   argsErr,
						PluginVersion: PluginVersion,
						Emit:          emitImmediate,
					})
				},
			})
			if code != 0 {
				t.Fatalf("expected exit 0 after shutdown, got %d (stderr=%s)", code, stderr.String())
			}
			lines := strings.Split(strings.TrimSpace(out.String()), "\n")
			var resp map[string]any
			if err := json.Unmarshal([]byte(lines[0]), &resp); err != nil {
				t.Fatalf("unmarshal response: %v", err)
			}
			data := resp["error"].(map[string]any)["data"].(map[string]any)
			if data["domainCode"] != string(proxysdk.DomainRuntimeUnavailable) {
				t.Fatalf("expected RUNTIME_UNAVAILABLE in wire response for %s, got %#v", rawArgs, resp)
			}
			details, _ := data["details"].(map[string]any)
			if details["reason"] != ReasonRuntimeUnhealthy {
				t.Fatalf("expected details.reason=%s in wire response for %s, got %#v", ReasonRuntimeUnhealthy, rawArgs, resp)
			}
		})
	}
}

// P2-R3-03: Strict ISO-8601 observedAt validation must reject out-of-range timezone
// offsets like +24:00 and -24:00 while accepting valid offsets (+08:00, -05:30, Z).
func TestRegressionP2R303StrictISO8601RejectsInvalidOffsets(t *testing.T) {
	for _, bad := range []string{
		"2026-12-13T10:00:00+24:00",
		"2026-12-13T10:00:00-24:00",
		"2026-12-13T10:00:00+25:00",
		"2026-12-13T10:00:00+08:60",
	} {
		if isValidISO8601(bad) {
			t.Fatalf("expected isValidISO8601(%q) == false", bad)
		}
	}
	for _, good := range []string{
		"2026-12-13T10:00:00Z",
		"2026-12-13T10:00:00.123Z",
		"2026-12-13T10:00:00+08:00",
		"2026-12-13T10:00:00-05:30",
		"2026-12-13T10:00:00+23:59",
	} {
		if !isValidISO8601(good) {
			t.Fatalf("expected isValidISO8601(%q) == true", good)
		}
	}

	curObservedAt := "2026-12-13T10:00:00+24:00"
	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"customization.list": func(params map[string]any) (map[string]any, error) {
			return map[string]any{
				"kind":         params["kind"],
				"status":       "ok",
				"completeness": "effective",
				"observedAt":   curObservedAt,
				"items":        []any{},
				"truncated":    false,
				"diagnostics":  []any{},
			}, nil
		},
		"customization.detail": func(params map[string]any) (map[string]any, error) {
			return map[string]any{
				"kind":        params["kind"],
				"id":          params["id"],
				"status":      "ok",
				"observedAt":  curObservedAt,
				"text":        "# valid detail",
				"truncated":   false,
				"diagnostics": []any{},
			}, nil
		},
	}}
	proxy, err := NewProxy(ProxyOptions{
		Bridge: br,
		Getenv: func(k string) string {
			if k == proxysdk.RuntimeBinEnv {
				return "/fake/dsh"
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	itemID := "ci1_" + strings.Repeat("a", 32)
	for _, badOffset := range []string{"2026-12-13T10:00:00+24:00", "2026-12-13T10:00:00-24:00"} {
		curObservedAt = badOffset
		listRes, err := dispatchStub(t, proxy, proxysdk.MethodCustomizationList, map[string]any{"kind": "skill"}, nil)
		if err != nil || listRes["status"] != "unavailable" {
			t.Fatalf("expected customization.list with observedAt=%s to degrade to unavailable, got %#v err=%v", badOffset, listRes, err)
		}
		detRes, err := dispatchStub(t, proxy, proxysdk.MethodCustomizationDetail, map[string]any{"kind": "skill", "id": itemID}, nil)
		if err != nil || detRes["status"] != "unavailable" {
			t.Fatalf("expected customization.detail with observedAt=%s to degrade to unavailable, got %#v err=%v", badOffset, detRes, err)
		}
		if badOffset == "2026-12-13T10:00:00+24:00" {
			dumpDSHConformanceFixture("dsh_p2r303_list_bad_offset_degraded", listRes)
			dumpDSHConformanceFixture("dsh_p2r303_detail_bad_offset_degraded", detRes)
		}
	}

	curObservedAt = "2026-12-13T10:00:00+08:00"
	listOK, err := dispatchStub(t, proxy, proxysdk.MethodCustomizationList, map[string]any{"kind": "skill"}, nil)
	if err != nil || listOK["status"] != "ok" {
		t.Fatalf("expected valid +08:00 customization.list to pass as ok, got %#v err=%v", listOK, err)
	}
	detOK, err := dispatchStub(t, proxy, proxysdk.MethodCustomizationDetail, map[string]any{"kind": "skill", "id": itemID}, nil)
	if err != nil || detOK["status"] != "ok" {
		t.Fatalf("expected valid +08:00 customization.detail to pass as ok, got %#v err=%v", detOK, err)
	}
	dumpDSHConformanceFixture("dsh_p2r303_list_valid_offset", listOK)
	dumpDSHConformanceFixture("dsh_p2r303_detail_valid_offset", detOK)
}

// P2-R3-04: Quota text length bounds must match shipping @gian/proxy-protocol Zod v4
// (`z.string().max(256)`, which counts Unicode code points rather than UTF-8 bytes),
// so 200-char/256-char accented and 256-char supplementary labels pass while 257-char degrade.
func TestRegressionP2R304QuotaTextUnicodeCodePoints(t *testing.T) {
	const (
		eAcute = "\u00e9"     // 2 UTF-8 bytes, 1 Unicode code point
		grin   = "\U0001f600" // 4 UTF-8 bytes, 1 Unicode code point
	)

	curLabel := ""
	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"account.quota.read": func(_ map[string]any) (map[string]any, error) {
			return map[string]any{
				"status":       "ready",
				"authRevision": strings.Repeat("a", 64),
				"error":        nil,
				"windows": []any{map[string]any{
					"id":                    "daily",
					"label":                 curLabel,
					"usedRatio":             0.1,
					"resetAt":               float64(1765612800000),
					"windowDurationMinutes": 1440,
				}},
				"balances": []any{},
			}, nil
		},
	}}
	proxy, err := NewProxy(ProxyOptions{
		Bridge: br,
		Getenv: func(k string) string {
			if k == proxysdk.RuntimeBinEnv {
				return "/fake/dsh"
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	callQuota := func(label string) map[string]any {
		curLabel = label
		res, qerr := dispatchStub(t, proxy, proxysdk.MethodAccountQuotaRead, map[string]any{
			"model": "deepseek-flash", "provider": "deepseek-official", "identityNonce": strings.Repeat("b", 64),
		}, nil)
		if qerr != nil {
			t.Fatalf("account.quota.read error: %v", qerr)
		}
		return res
	}

	q200 := callQuota(strings.Repeat(eAcute, 200))
	if q200["status"] != "ready" {
		t.Fatalf("expected 200-char e-acute (400 UTF-8 bytes, 200 code points) to pass as ready, got %#v", q200)
	}
	dumpDSHConformanceFixture("dsh_p2r304_quota_200_e_acute", q200)

	q256 := callQuota(strings.Repeat(eAcute, 256))
	if q256["status"] != "ready" {
		t.Fatalf("expected 256-char e-acute (512 UTF-8 bytes, 256 code points) to pass as ready, got %#v", q256)
	}

	q257 := callQuota(strings.Repeat(eAcute, 257))
	if q257["status"] != "error" || q257["error"] != "invalid_response" {
		t.Fatalf("expected 257-char e-acute to degrade to error/invalid_response, got %#v", q257)
	}
	dumpDSHConformanceFixture("dsh_p2r304_quota_257_e_acute_degraded", q257)

	q256Emoji := callQuota(strings.Repeat(grin, 256))
	if q256Emoji["status"] != "ready" {
		t.Fatalf("expected 256 supplementary code points (1024 UTF-8 bytes) to pass as ready, got %#v", q256Emoji)
	}
	dumpDSHConformanceFixture("dsh_p2r304_quota_256_emoji", q256Emoji)

	q257Emoji := callQuota(strings.Repeat(grin, 257))
	if q257Emoji["status"] != "error" || q257Emoji["error"] != "invalid_response" {
		t.Fatalf("expected 257 supplementary code points to degrade to error/invalid_response, got %#v", q257Emoji)
	}
	dumpDSHConformanceFixture("dsh_p2r304_quota_257_emoji_degraded", q257Emoji)
}

// P1-R4-03: Late bridge events from a closed attachment must never leak into a
// reopened replacement stream for the same sessionId, and unsolicited native
// turn/start events without an accepted host turn.start must be dropped.
func TestRegressionP1R403LateBridgeEventsFencedFromReplacementStream(t *testing.T) {
	type wireFrame struct {
		Kind   string         `json:"kind"` // "response" or "notification"
		ID     string         `json:"id,omitempty"`
		Method string         `json:"method,omitempty"`
		Params map[string]any `json:"params,omitempty"`
		Result any            `json:"result,omitempty"`
	}

	var (
		frameMu   sync.Mutex
		frames    []wireFrame
		proxy     *DshProxy
		lateWG    sync.WaitGroup
		turnCount int
	)
	record := func(f wireFrame) {
		frameMu.Lock()
		frames = append(frames, f)
		frameMu.Unlock()
	}

	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"session.create": func(params map[string]any) (map[string]any, error) {
			bsid, _ := params["sessionId"].(string)
			return map[string]any{"session": map[string]any{"sessionId": bsid, "nativeId": "nat-" + bsid, "cwd": "/tmp"}}, nil
		},
		"turn.start": func(params map[string]any) (map[string]any, error) {
			bsid, _ := params["sessionId"].(string)
			turnCount++
			if turnCount == 1 {
				// First attachment: delay native events by 200ms so close + reopen happen first.
				lateWG.Add(1)
				go func(oldBridgeID string) {
					defer lateWG.Done()
					time.Sleep(200 * time.Millisecond)
					proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
						"sessionId": oldBridgeID, "nativeSeq": 1, "type": "turn/start", "data": map[string]any{"turn": 0},
					}})
					proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
						"sessionId": oldBridgeID, "nativeSeq": 2, "type": "step/start", "data": map[string]any{"turn": 0, "step": 0},
					}})
					proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
						"sessionId": oldBridgeID, "nativeSeq": 3, "type": "assistant/chunk", "data": map[string]any{
							"turn": 0, "step": 0, "chunk": map[string]any{"type": "text-delta", "index": 0, "text": "stale-old-stream"},
						},
					}})
					proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
						"sessionId": oldBridgeID, "nativeSeq": 4, "type": "turn/end", "data": map[string]any{
							"turn": 0, "reason": map[string]any{"kind": "completed"},
						},
					}})
				}(bsid)
				return map[string]any{"ok": true}, nil
			}
			// Replacement stream turn: emit clean native turn lifecycle immediately.
			proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
				"sessionId": bsid, "nativeSeq": 1, "type": "turn/start", "data": map[string]any{"turn": 0},
			}})
			proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
				"sessionId": bsid, "nativeSeq": 2, "type": "step/start", "data": map[string]any{"turn": 0, "step": 0},
			}})
			proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
				"sessionId": bsid, "nativeSeq": 3, "type": "assistant/chunk", "data": map[string]any{
					"turn": 0, "step": 0, "chunk": map[string]any{"type": "text-delta", "index": 0, "text": "fresh-replacement"},
				},
			}})
			proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
				"sessionId": bsid, "nativeSeq": 4, "type": "step/end", "data": map[string]any{"turn": 0, "step": 0},
			}})
			proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
				"sessionId": bsid, "nativeSeq": 5, "type": "turn/end", "data": map[string]any{
					"turn": 0, "reason": map[string]any{"kind": "completed"},
				},
			}})
			return map[string]any{"ok": true}, nil
		},
		"session.close": func(_ map[string]any) (map[string]any, error) {
			return map[string]any{"ok": true}, nil
		},
	}}

	var err error
	proxy, err = NewProxy(ProxyOptions{
		Bridge:  br,
		DataDir: t.TempDir(),
		Getenv: func(k string) string {
			if k == proxysdk.RuntimeBinEnv {
				return "/fake/dsh"
			}
			return ""
		},
		Emit: func(method string, params any) {
			pm, _ := params.(map[string]any)
			record(wireFrame{Kind: "notification", Method: method, Params: pm})
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}

	callTracked := func(id, method string, params map[string]any) map[string]any {
		rawP, _ := proxysdk.MarshalCompactJSON(params)
		var gotRes any
		var gotErr error
		_ = proxy.Dispatch(context.Background(), proxysdk.WireRequest{
			ID: id, Method: method, Params: rawP,
		}, func(r any, e error) {
			gotRes = r
			gotErr = e
			if e == nil {
				record(wireFrame{Kind: "response", ID: id, Result: r})
			}
		})
		if gotErr != nil {
			t.Fatalf("%s (%s) failed: %v", method, id, gotErr)
		}
		b, _ := proxysdk.MarshalCompactJSON(gotRes)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return m
	}

	callTracked("req-init", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	callTracked("req-cat", proxysdk.MethodCatalogList, map[string]any{})

	// 1. Open Gen 1, accept turn t-old (delayed native events), close Gen 1.
	c1 := callTracked("req-create-1", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-reopen", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	})
	stream1 := c1["session"].(map[string]any)["streamId"].(string)

	callTracked("req-turn-1", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-reopen", "streamId": stream1, "turnId": "t-old",
		"input":  []map[string]any{{"type": "text", "text": "old pending turn"}},
		"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	})
	callTracked("req-close-1", proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "s-reopen", "streamId": stream1,
	})

	// 2. Reopen the SAME sessionId (Gen 2) before Gen 1's delayed events arrive.
	c2 := callTracked("req-create-2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-reopen", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	})
	stream2 := c2["session"].(map[string]any)["streamId"].(string)
	if stream2 == stream1 {
		t.Fatalf("expected distinct replacement streamId, got %q", stream2)
	}

	// Wait for ALL delayed Gen 1 events to arrive while Gen 2 is open.
	lateWG.Wait()

	// Also inject an unsolicited native turn/start directly on Gen 2's BridgeSessionID
	// (without any host turn.start) and confirm it is dropped rather than fabricating t-0.
	sess2 := proxy.service.GetSession("s-reopen")
	proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
		"sessionId": sess2.BridgeSessionID, "nativeSeq": 99, "type": "turn/start", "data": map[string]any{"turn": 9},
	}})

	// Verify ZERO notifications leaked onto stream2 before host turn.start.
	frameMu.Lock()
	for _, f := range frames {
		if f.Kind == "notification" && f.Params["streamId"] == stream2 {
			t.Fatalf("leaked stale/unsolicited notification onto replacement stream2 before turn.start: %#v", f)
		}
	}
	frameMu.Unlock()

	// 3. Run a real turn on replacement stream2 and close cleanly.
	callTracked("req-turn-2", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-reopen", "streamId": stream2, "turnId": "t-new",
		"input":  []map[string]any{{"type": "text", "text": "replacement turn"}},
		"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	})
	callTracked("req-close-2", proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "s-reopen", "streamId": stream2,
	})

	frameMu.Lock()
	finalFrames := append([]wireFrame(nil), frames...)
	frameMu.Unlock()

	// Confirm stream2 sequences are contiguous 1..N and turnId is strictly t-new.
	lastSeq2 := 0
	sawNewCompleted := false
	for _, f := range finalFrames {
		if f.Kind != "notification" || f.Params["streamId"] != stream2 {
			continue
		}
		seq := int(f.Params["sequence"].(int))
		if seq != lastSeq2+1 {
			t.Fatalf("non-contiguous sequence on stream2: expected %d, got %d (%#v)", lastSeq2+1, seq, f)
		}
		lastSeq2 = seq
		if tid, _ := f.Params["turnId"].(string); tid != "" && tid != "t-new" {
			t.Fatalf("unexpected turnId %q on replacement stream2", tid)
		}
		if f.Method == proxysdk.NotifyTurnCompleted && f.Params["turnId"] == "t-new" {
			sawNewCompleted = true
		}
	}
	if !sawNewCompleted {
		t.Fatalf("expected t-new turn.completed on replacement stream2")
	}

	dumpDSHConformanceFixture("dsh_p1r403_replacement_stream_transcript", map[string]any{
		"stream1": stream1,
		"stream2": stream2,
		"frames":  finalFrames,
	})
}

// P2-R4-01: Interrupting an unknown turnId before turn.start must fail with
// TURN_NOT_FOUND without tainting PendingInterrupted; subsequently starting
// and closing that turnId must report stopReason="cancelled" (not "interrupted").
func TestRegressionP2R401InterruptUnknownTurnRejectedWithoutTaint(t *testing.T) {
	var (
		mu              sync.Mutex
		notifs          []map[string]any
		bridgeIntCalled bool
	)
	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"turn.start": func(_ map[string]any) (map[string]any, error) {
			// Do not emit native turn/start so close finalizes the pending turn.
			return map[string]any{"ok": true}, nil
		},
		"turn.interrupt": func(_ map[string]any) (map[string]any, error) {
			mu.Lock()
			bridgeIntCalled = true
			mu.Unlock()
			return map[string]any{"ok": true}, nil
		},
		"session.close": func(_ map[string]any) (map[string]any, error) {
			return map[string]any{"ok": true}, nil
		},
	}}
	proxy, err := NewProxy(ProxyOptions{
		Bridge:  br,
		DataDir: t.TempDir(),
		Getenv: func(k string) string {
			if k == proxysdk.RuntimeBinEnv {
				return "/fake/dsh"
			}
			return ""
		},
		Emit: func(method string, params any) {
			pm, _ := params.(map[string]any)
			mu.Lock()
			notifs = append(notifs, map[string]any{"method": method, "params": pm})
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	cRes, err := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-int-guard", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	streamID := cRes["session"].(map[string]any)["streamId"].(string)

	// Interrupt unknown t1 BEFORE turn.start(t1): must fail with TURN_NOT_FOUND.
	_, intErr := dispatchStub(t, proxy, proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "s-int-guard", "streamId": streamID, "turnId": "t1",
	}, nil)
	var svcErr *ServiceError
	if !errors.As(intErr, &svcErr) || svcErr.DomainCode != string(proxysdk.DomainTurnNotFound) {
		t.Fatalf("expected TURN_NOT_FOUND for unknown turnId before turn.start, got %v", intErr)
	}
	mu.Lock()
	called := bridgeIntCalled
	mu.Unlock()
	if called {
		t.Fatalf("bridge turn.interrupt must not be called for unknown turnId")
	}

	// Now start t1 and close without interrupting: stopReason MUST be "cancelled", not "interrupted".
	if _, err := dispatchStub(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-int-guard", "streamId": streamID, "turnId": "t1",
		"input":  []map[string]any{{"type": "text", "text": "hello"}},
		"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	}, nil); err != nil {
		t.Fatalf("turn.start: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "s-int-guard", "streamId": streamID,
	}, nil); err != nil {
		t.Fatalf("session.close: %v", err)
	}

	mu.Lock()
	snap := append([]map[string]any(nil), notifs...)
	mu.Unlock()
	sawCompleted := false
	for _, n := range snap {
		if n["method"] == proxysdk.NotifyTurnCompleted {
			sawCompleted = true
			data, _ := n["params"].(map[string]any)["data"].(map[string]any)
			if data["stopReason"] != "cancelled" {
				t.Fatalf("expected stopReason=cancelled (no PendingInterrupted taint), got %#v", data)
			}
		}
	}
	if !sawCompleted {
		t.Fatalf("expected turn.completed notification on close")
	}
}

// P2-R4-02: Strict ISO-8601 observedAt must accept >9 fractional digits (matching
// shipping Zod) while continuing to reject out-of-range offsets (+/-24:00, +00:60).
func TestRegressionP2R402ArbitraryFractionalDigitsISO8601(t *testing.T) {
	for _, good := range []string{
		"2026-12-13T10:00:00.1234567891Z",
		"2026-12-13T10:00:00.123456789012+08:00",
		"2026-12-13T10:00:00.1Z",
	} {
		if !isValidISO8601(good) {
			t.Fatalf("expected isValidISO8601(%q) == true", good)
		}
	}
	for _, bad := range []string{
		"2026-12-13T10:00:00+24:00",
		"2026-12-13T10:00:00-24:00",
		"2026-12-13T10:00:00+00:60",
		"2026-02-30T10:00:00.1234567891Z",
	} {
		if isValidISO8601(bad) {
			t.Fatalf("expected isValidISO8601(%q) == false", bad)
		}
	}

	curObservedAt := "2026-12-13T10:00:00.1234567891Z"
	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"customization.list": func(params map[string]any) (map[string]any, error) {
			return map[string]any{
				"kind":         params["kind"],
				"status":       "ok",
				"completeness": "effective",
				"observedAt":   curObservedAt,
				"items":        []any{},
				"truncated":    false,
				"diagnostics":  []any{},
			}, nil
		},
		"customization.detail": func(params map[string]any) (map[string]any, error) {
			return map[string]any{
				"kind":        params["kind"],
				"id":          params["id"],
				"status":      "ok",
				"observedAt":  curObservedAt,
				"text":        "# high-precision timestamp",
				"truncated":   false,
				"diagnostics": []any{},
			}, nil
		},
	}}
	proxy, err := NewProxy(ProxyOptions{
		Bridge: br,
		Getenv: func(k string) string {
			if k == proxysdk.RuntimeBinEnv {
				return "/fake/dsh"
			}
			return ""
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	itemID := "ci1_" + strings.Repeat("b", 32)
	listRes, err := dispatchStub(t, proxy, proxysdk.MethodCustomizationList, map[string]any{"kind": "skill"}, nil)
	if err != nil || listRes["status"] != "ok" {
		t.Fatalf("expected 10-digit fractional observedAt to pass customization.list, got %#v err=%v", listRes, err)
	}
	detRes, err := dispatchStub(t, proxy, proxysdk.MethodCustomizationDetail, map[string]any{"kind": "skill", "id": itemID}, nil)
	if err != nil || detRes["status"] != "ok" {
		t.Fatalf("expected 10-digit fractional observedAt to pass customization.detail, got %#v err=%v", detRes, err)
	}
	dumpDSHConformanceFixture("dsh_p2r402_list_10frac", listRes)
	dumpDSHConformanceFixture("dsh_p2r402_detail_10frac", detRes)

	for _, badOffset := range []string{"2026-12-13T10:00:00+24:00", "2026-12-13T10:00:00-24:00", "2026-12-13T10:00:00+00:60"} {
		curObservedAt = badOffset
		lBad, _ := dispatchStub(t, proxy, proxysdk.MethodCustomizationList, map[string]any{"kind": "skill"}, nil)
		dBad, _ := dispatchStub(t, proxy, proxysdk.MethodCustomizationDetail, map[string]any{"kind": "skill", "id": itemID}, nil)
		if lBad["status"] != "unavailable" || dBad["status"] != "unavailable" {
			t.Fatalf("expected invalid offset %s to degrade to unavailable, got list=%#v detail=%#v", badOffset, lBad, dBad)
		}
	}
}

// P1-R5-01: Multi-generation native session reattach (gen 1, 2, 3) must preserve
// BOTH Host-side ownership verification AND Cordis bridge-side ownership verification
// (cordis-host.ts verifyHostBinding against params.sessionId), while still fencing
// delayed gen-1 bridge events from leaking into gen 2/3.
func TestRegressionP1R501MultiGenNativeReattachCordisOwnershipVerification(t *testing.T) {
	const (
		hostKey  = "r5-test-host-binding-secret-key-0123456789abcdef"
		hostSID  = "s1"
		nativeID = "nat-reattach-1"
		cwd      = "/tmp/ws-r5"
	)

	type cordisCheckRecord struct {
		Gen             int    `json:"gen"`
		HostSessionID   string `json:"hostSessionId"`
		BridgeSessionID string `json:"bridgeSessionId"`
		NativeSessionID string `json:"nativeSessionId"`
		CWD             string `json:"cwd"`
		HostProof       string `json:"hostProof"`
		BridgeProof     string `json:"bridgeProof"`
	}

	var (
		mu             sync.Mutex
		notifs         []map[string]any
		records        []cordisCheckRecord
		gen1BridgeID   string
		proxy          *DshProxy
		activeBridgeID = make(map[string]bool)
	)

	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"session.create": func(params map[string]any) (map[string]any, error) {
			bsid, _ := params["sessionId"].(string)
			ws, _ := params["workspace"].(map[string]any)
			pCwd, _ := ws["cwd"].(string)
			nat, _ := params["nativeSession"].(map[string]any)
			if nat != nil {
				nid, _ := nat["id"].(string)
				bProof, _ := nat["hostBindingProof"].(string)
				// Mirror cordis-host.ts:1499-1506 exact verifier check against params.sessionId!
				if !proxysdk.VerifyHostBinding(hostKey, proxysdk.NativeSessionHostBinding{
					PluginID:        PluginID,
					SessionID:       bsid,
					NativeSessionID: nid,
					CWD:             pCwd,
				}, bProof) {
					return nil, &ServiceError{
						DomainCode: string(proxysdk.DomainRuntimeUnavailable),
						Message:    "RUNTIME_UNAVAILABLE: native attach requires a valid Host ownership proof",
					}
				}
				mu.Lock()
				records = append(records, cordisCheckRecord{
					Gen:             len(records) + 1,
					HostSessionID:   hostSID,
					BridgeSessionID: bsid,
					NativeSessionID: nid,
					CWD:             pCwd,
					BridgeProof:     bProof,
				})
				if gen1BridgeID == "" {
					gen1BridgeID = bsid
				}
				mu.Unlock()
			}
			mu.Lock()
			if activeBridgeID[bsid] {
				mu.Unlock()
				return nil, &ServiceError{
					DomainCode: string(proxysdk.DomainSessionBusy),
					Message:    fmt.Sprintf("SESSION_BUSY: DSH bridge session %s already exists", bsid),
				}
			}
			activeBridgeID[bsid] = true
			mu.Unlock()
			return map[string]any{"session": map[string]any{"sessionId": bsid, "nativeId": nativeID, "cwd": pCwd}}, nil
		},
		"session.close": func(params map[string]any) (map[string]any, error) {
			bsid, _ := params["sessionId"].(string)
			mu.Lock()
			delete(activeBridgeID, bsid)
			mu.Unlock()
			return map[string]any{"ok": true}, nil
		},
	}}

	var err error
	proxy, err = NewProxy(ProxyOptions{
		Bridge:         br,
		HostBindingKey: hostKey,
		DataDir:        t.TempDir(),
		Getenv: func(k string) string {
			if k == proxysdk.RuntimeBinEnv {
				return "/fake/dsh"
			}
			return ""
		},
		Emit: func(method string, params any) {
			pm, _ := params.(map[string]any)
			mu.Lock()
			notifs = append(notifs, map[string]any{"method": method, "params": pm})
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	// Host-side verification must remain strict: tampered proof MUST fail with RUNTIME_UNAVAILABLE.
	_, badErr := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": hostSID,
		"workspace": map[string]any{"cwd": cwd, "roots": []string{cwd}},
		"config":    map[string]any{},
		"nativeSession": map[string]any{
			"id":               nativeID,
			"history":          "none",
			"hostBindingProof": "forged-invalid-proof",
		},
	}, nil)
	var svcErr *ServiceError
	if !errors.As(badErr, &svcErr) || svcErr.DomainCode != string(proxysdk.DomainRuntimeUnavailable) {
		t.Fatalf("expected forged host proof to fail with RUNTIME_UNAVAILABLE, got %v", badErr)
	}

	hostProof := proxysdk.SignHostBinding(hostKey, proxysdk.NativeSessionHostBinding{
		PluginID:        PluginID,
		SessionID:       hostSID,
		NativeSessionID: nativeID,
		CWD:             cwd,
	})

	// Generations 1, 2, and 3 must ALL pass BOTH Host and Cordis ownership verification!
	var gen2Stream, gen3Stream string
	for gen := 1; gen <= 3; gen++ {
		cRes, cerr := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": hostSID,
			"workspace": map[string]any{"cwd": cwd, "roots": []string{cwd}},
			"config":    map[string]any{},
			"nativeSession": map[string]any{
				"id":               nativeID,
				"history":          "none",
				"hostBindingProof": hostProof,
			},
		}, nil)
		if cerr != nil {
			t.Fatalf("gen %d native session.create failed: %v", gen, cerr)
		}
		streamID := cRes["session"].(map[string]any)["streamId"].(string)
		mu.Lock()
		records[gen-1].HostProof = hostProof
		mu.Unlock()

		if gen == 2 {
			gen2Stream = streamID
			// Inject delayed gen-1 bridge event while gen 2 is open: must be 100% dropped!
			proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
				"sessionId": gen1BridgeID, "nativeSeq": 1, "type": "turn/start", "data": map[string]any{"turn": 0},
			}})
		}
		if gen == 3 {
			gen3Stream = streamID
			// Inject delayed gen-1 bridge event while gen 3 is open: must be 100% dropped!
			proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
				"sessionId": gen1BridgeID, "nativeSeq": 2, "type": "turn/start", "data": map[string]any{"turn": 0},
			}})
		}

		if _, cerr := dispatchStub(t, proxy, proxysdk.MethodSessionClose, map[string]any{
			"sessionId": hostSID, "streamId": streamID,
		}, nil); cerr != nil {
			t.Fatalf("gen %d session.close failed: %v", gen, cerr)
		}
	}

	mu.Lock()
	gotNotifs := append([]map[string]any(nil), notifs...)
	gotRecs := append([]cordisCheckRecord(nil), records...)
	mu.Unlock()

	if len(gotRecs) != 3 {
		t.Fatalf("expected 3 Cordis-verified attach records, got %d", len(gotRecs))
	}
	if gotRecs[0].BridgeSessionID == gotRecs[1].BridgeSessionID || gotRecs[1].BridgeSessionID == gotRecs[2].BridgeSessionID {
		t.Fatalf("expected distinct bridge handles per generation, got %#v", gotRecs)
	}
	for _, n := range gotNotifs {
		p, _ := n["params"].(map[string]any)
		if p["streamId"] == gen2Stream || p["streamId"] == gen3Stream {
			t.Fatalf("stale gen-1 event leaked onto gen 2/3 stream: %#v", n)
		}
	}

	dumpDSHConformanceFixture("dsh_p1r501_cordis_ownership_gens", map[string]any{
		"key":     hostKey,
		"records": gotRecs,
	})
}

// P1-R5-02: Reopening Host session `s1` and creating a distinct valid Host session
// literally named `s1#att2` (or hitting a failed/SESSION_BUSY bridge create) must NEVER
// collide on bridge handles or corrupt `s1`'s live notification routing.
func TestRegressionP1R502BridgeHandleCollisionNoRoutingCorruption(t *testing.T) {
	var (
		mu             sync.Mutex
		notifs         []map[string]any
		activeBridgeID = make(map[string]bool)
		failNextCreate bool
		proxy          *DshProxy
	)

	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"session.create": func(params map[string]any) (map[string]any, error) {
			bsid, _ := params["sessionId"].(string)
			mu.Lock()
			if failNextCreate {
				failNextCreate = false
				mu.Unlock()
				return nil, &ServiceError{
					DomainCode: string(proxysdk.DomainSessionBusy),
					Message:    "simulated bridge SESSION_BUSY",
				}
			}
			if activeBridgeID[bsid] {
				mu.Unlock()
				return nil, &ServiceError{
					DomainCode: string(proxysdk.DomainSessionBusy),
					Message:    fmt.Sprintf("SESSION_BUSY: bridge handle collision on %s", bsid),
				}
			}
			activeBridgeID[bsid] = true
			mu.Unlock()
			return map[string]any{"session": map[string]any{"sessionId": bsid, "nativeId": "nat-" + bsid, "cwd": "/tmp"}}, nil
		},
		"session.close": func(params map[string]any) (map[string]any, error) {
			bsid, _ := params["sessionId"].(string)
			mu.Lock()
			delete(activeBridgeID, bsid)
			mu.Unlock()
			return map[string]any{"ok": true}, nil
		},
		"turn.start": func(params map[string]any) (map[string]any, error) {
			bsid, _ := params["sessionId"].(string)
			proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
				"sessionId": bsid, "nativeSeq": 1, "type": "turn/start", "data": map[string]any{"turn": 0},
			}})
			proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
				"sessionId": bsid, "nativeSeq": 2, "type": "assistant/chunk", "data": map[string]any{
					"turn": 0, "step": 0, "chunk": map[string]any{"type": "text-delta", "index": 0, "text": "live-ok"},
				},
			}})
			proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
				"sessionId": bsid, "nativeSeq": 3, "type": "turn/end", "data": map[string]any{
					"turn": 0, "reason": map[string]any{"kind": "completed"},
				},
			}})
			return map[string]any{"ok": true}, nil
		},
	}}

	var err error
	proxy, err = NewProxy(ProxyOptions{
		Bridge:  br,
		DataDir: t.TempDir(),
		Getenv: func(k string) string {
			if k == proxysdk.RuntimeBinEnv {
				return "/fake/dsh"
			}
			return ""
		},
		Emit: func(method string, params any) {
			pm, _ := params.(map[string]any)
			mu.Lock()
			notifs = append(notifs, map[string]any{"method": method, "params": pm})
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	// 1. Open s1 (gen 1), close s1, reopen s1 (gen 2).
	s1g1, err := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s1", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("s1 gen1 create: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "s1", "streamId": s1g1["session"].(map[string]any)["streamId"].(string),
	}, nil); err != nil {
		t.Fatalf("s1 gen1 close: %v", err)
	}
	s1g2, err := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s1", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("s1 gen2 create: %v", err)
	}
	s1Stream := s1g2["session"].(map[string]any)["streamId"].(string)

	// 2. Create a distinct legal Host session literally named "s1#att2": must succeed with ZERO collision!
	sLit, err := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s1#att2", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("session.create('s1#att2') collided: %v", err)
	}
	sLitStream := sLit["session"].(map[string]any)["streamId"].(string)

	// 3. Also fail another create with SESSION_BUSY and confirm rollback never disturbs s1.
	mu.Lock()
	failNextCreate = true
	mu.Unlock()
	if _, busyErr := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-busy-fail", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	}, nil); busyErr == nil {
		t.Fatalf("expected simulated SESSION_BUSY error")
	}

	// 4. Start turns on BOTH s1 and s1#att2 and confirm full live notifications arrive on each!
	if _, err := dispatchStub(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s1", "streamId": s1Stream, "turnId": "t-s1",
		"input":  []map[string]any{{"type": "text", "text": "hi s1"}},
		"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	}, nil); err != nil {
		t.Fatalf("turn.start s1: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s1#att2", "streamId": sLitStream, "turnId": "t-lit",
		"input":  []map[string]any{{"type": "text", "text": "hi literal"}},
		"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	}, nil); err != nil {
		t.Fatalf("turn.start s1#att2: %v", err)
	}

	mu.Lock()
	snap := append([]map[string]any(nil), notifs...)
	mu.Unlock()

	checkLive := func(sid, streamID string) {
		var sawStarted, sawDelta, sawCompleted bool
		for _, n := range snap {
			p, _ := n["params"].(map[string]any)
			if p["sessionId"] != sid || p["streamId"] != streamID {
				continue
			}
			switch n["method"] {
			case proxysdk.NotifyTurnStarted:
				sawStarted = true
			case proxysdk.NotifyContentDelta:
				sawDelta = true
			case proxysdk.NotifyTurnCompleted:
				sawCompleted = true
			}
		}
		if !sawStarted || !sawDelta || !sawCompleted {
			t.Fatalf("session %s missing live notifications (started=%v delta=%v completed=%v)", sid, sawStarted, sawDelta, sawCompleted)
		}
	}
	checkLive("s1", s1Stream)
	checkLive("s1#att2", sLitStream)
}

// P1-R5-03: Fork metadata must be bound to attachment generation & native identity
// and evicted on close/replace, so retrying an old fork after closing `child` and
// creating an unrelated ordinary session `child` returns CONFLICT.
func TestRegressionP1R503StaleForkMetadataEvictedAfterCloseAndReopen(t *testing.T) {
	var (
		mu       sync.Mutex
		nativeNo int
		proxy    *DshProxy
	)
	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"session.create": func(params map[string]any) (map[string]any, error) {
			bsid, _ := params["sessionId"].(string)
			mu.Lock()
			nativeNo++
			nid := fmt.Sprintf("dsh-native-%d", nativeNo)
			mu.Unlock()
			return map[string]any{"session": map[string]any{"sessionId": bsid, "nativeId": nid, "cwd": "/tmp"}}, nil
		},
		"session.fork": func(params map[string]any) (map[string]any, error) {
			newBsid, _ := params["newSessionId"].(string)
			mu.Lock()
			nativeNo++
			nid := fmt.Sprintf("dsh-fork-%d", nativeNo)
			mu.Unlock()
			return map[string]any{"session": map[string]any{"sessionId": newBsid, "nativeId": nid, "cwd": "/tmp"}}, nil
		},
		"turn.start": func(params map[string]any) (map[string]any, error) {
			bsid, _ := params["sessionId"].(string)
			proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
				"sessionId": bsid, "nativeSeq": 1, "type": "turn/start", "data": map[string]any{"turn": 0},
			}})
			proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
				"sessionId": bsid, "nativeSeq": 2, "type": "turn/end", "data": map[string]any{
					"turn": 0, "reason": map[string]any{"kind": "completed"},
				},
			}})
			return map[string]any{"ok": true}, nil
		},
		"session.close": func(_ map[string]any) (map[string]any, error) {
			return map[string]any{"ok": true}, nil
		},
	}}

	var err error
	proxy, err = NewProxy(ProxyOptions{
		Bridge:  br,
		DataDir: t.TempDir(),
		Getenv: func(k string) string {
			if k == proxysdk.RuntimeBinEnv {
				return "/fake/dsh"
			}
			return ""
		},
		Emit: func(string, any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	parentRes, err := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "parent", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	parentStream := parentRes["session"].(map[string]any)["streamId"].(string)

	// Complete one turn so head fork is available.
	if _, err := dispatchStub(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "parent", "streamId": parentStream, "turnId": "t0",
		"input":  []map[string]any{{"type": "text", "text": "seed"}},
		"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	}, nil); err != nil {
		t.Fatalf("parent turn.start: %v", err)
	}

	forkParams := map[string]any{
		"sourceSessionId": "parent",
		"sourceStreamId":  parentStream,
		"sessionId":       "child",
		"anchor":          map[string]any{"type": "head"},
	}
	forkRes, err := dispatchStub(t, proxy, proxysdk.MethodSessionFork, forkParams, nil)
	if err != nil {
		t.Fatalf("session.fork child: %v", err)
	}
	childForkStream := forkRes["session"].(map[string]any)["streamId"].(string)

	// Idempotent retry while the forked child is still open must succeed and match streamId.
	forkRetry, err := dispatchStub(t, proxy, proxysdk.MethodSessionFork, forkParams, nil)
	if err != nil || forkRetry["session"].(map[string]any)["streamId"] != childForkStream {
		t.Fatalf("expected live idempotent fork retry to match stream %s, got %#v err=%v", childForkStream, forkRetry, err)
	}

	// Close `child`, then create an unrelated ordinary session literally named `child`.
	if _, err := dispatchStub(t, proxy, proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "child", "streamId": childForkStream,
	}, nil); err != nil {
		t.Fatalf("close forked child: %v", err)
	}
	ordRes, err := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "child", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("create ordinary child: %v", err)
	}
	if ordRes["session"].(map[string]any)["streamId"] == childForkStream {
		t.Fatalf("expected distinct streamId for ordinary reopened child")
	}

	// Retrying the old fork MUST return CONFLICT, never the unrelated ordinary session.
	staleRes, staleErr := dispatchStub(t, proxy, proxysdk.MethodSessionFork, forkParams, nil)
	var svcErr *ServiceError
	if staleRes != nil || !errors.As(staleErr, &svcErr) || svcErr.DomainCode != string(proxysdk.DomainConflict) {
		t.Fatalf("expected CONFLICT when retrying old fork against unrelated ordinary session, got res=%#v err=%v", staleRes, staleErr)
	}
}

// P2-R5-01: A delayed rejected turn.start(t1) overtaken by turn.interrupt(t1) must
// clear PendingInterrupted during rollback so retrying t1 and closing without
// another interrupt emits turn.completed(cancelled), not interrupted.
func TestRegressionP2R501FailedTurnAdmissionClearsInterruptTaint(t *testing.T) {
	var (
		mu             sync.Mutex
		notifs         []map[string]any
		turnStartCalls int
		inFirstStart   = make(chan struct{})
		releaseFirst   = make(chan struct{})
	)
	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"turn.start": func(_ map[string]any) (map[string]any, error) {
			mu.Lock()
			turnStartCalls++
			callNum := turnStartCalls
			mu.Unlock()
			if callNum == 1 {
				close(inFirstStart)
				<-releaseFirst
				return nil, &ServiceError{
					DomainCode: string(proxysdk.DomainRuntimeError),
					Message:    "simulated first turn.start admission rejection",
				}
			}
			// Second attempt succeeds with delayed native turn/start so close finalizes it.
			return map[string]any{"ok": true}, nil
		},
		"turn.interrupt": func(_ map[string]any) (map[string]any, error) {
			return map[string]any{"ok": true}, nil
		},
		"session.close": func(_ map[string]any) (map[string]any, error) {
			return map[string]any{"ok": true}, nil
		},
	}}

	proxy, err := NewProxy(ProxyOptions{
		Bridge:  br,
		DataDir: t.TempDir(),
		Getenv: func(k string) string {
			if k == proxysdk.RuntimeBinEnv {
				return "/fake/dsh"
			}
			return ""
		},
		Emit: func(method string, params any) {
			pm, _ := params.(map[string]any)
			mu.Lock()
			notifs = append(notifs, map[string]any{"method": method, "params": pm})
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	cRes, err := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-p2r501", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	streamID := cRes["session"].(map[string]any)["streamId"].(string)

	// 1. Start t1 in background (will pause in bridge and then fail admission).
	firstDone := make(chan error, 1)
	go func() {
		_, terr := dispatchStub(t, proxy, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "s-p2r501", "streamId": streamID, "turnId": "t1",
			"input":  []map[string]any{{"type": "text", "text": "first attempt"}},
			"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
		}, nil)
		firstDone <- terr
	}()

	// 2. While first turn.start(t1) is in flight, overtake with turn.interrupt(t1) which succeeds!
	<-inFirstStart
	if _, err := dispatchStub(t, proxy, proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "s-p2r501", "streamId": streamID, "turnId": "t1",
	}, nil); err != nil {
		t.Fatalf("overtaking turn.interrupt(t1) failed: %v", err)
	}

	// 3. Reject the first turn.start(t1) -> rollback MUST clear PendingInterrupted["t1"]!
	close(releaseFirst)
	if firstErr := <-firstDone; firstErr == nil {
		t.Fatalf("expected first turn.start(t1) to fail")
	}

	// 4. Retry turn.start(t1) cleanly, then close WITHOUT interrupting!
	if _, err := dispatchStub(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-p2r501", "streamId": streamID, "turnId": "t1",
		"input":  []map[string]any{{"type": "text", "text": "retry attempt"}},
		"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	}, nil); err != nil {
		t.Fatalf("retry turn.start(t1) failed: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "s-p2r501", "streamId": streamID,
	}, nil); err != nil {
		t.Fatalf("session.close failed: %v", err)
	}

	mu.Lock()
	snap := append([]map[string]any(nil), notifs...)
	mu.Unlock()
	sawCompleted := false
	for _, n := range snap {
		if n["method"] == proxysdk.NotifyTurnCompleted {
			sawCompleted = true
			data, _ := n["params"].(map[string]any)["data"].(map[string]any)
			if data["stopReason"] != "cancelled" {
				t.Fatalf("expected stopReason=cancelled after failed-admission rollback cleared interrupt taint, got %#v", data)
			}
		}
	}
	if !sawCompleted {
		t.Fatalf("expected turn.completed on close")
	}
}

// P1-R6-02: Concurrent fork vs ordinary create targeting the same Host sessionId
// in different lanes must reserve the Host target atomically before remote fork
// creation AND compensate by closing any uncommitted remote handle so zero
// orphaned remote sessions survive.
func TestR6_P1R602_DSHConcurrentForkVsCreateNoOrphanedRemoteHandle(t *testing.T) {
	var (
		mu            sync.Mutex
		liveHandles   = make(map[string]bool)
		inForkBridge  = make(chan struct{})
		releaseForkBr = make(chan struct{})
		proxy         *DshProxy
	)

	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"session.create": func(params map[string]any) (map[string]any, error) {
			bsid, _ := params["sessionId"].(string)
			mu.Lock()
			liveHandles[bsid] = true
			mu.Unlock()
			return map[string]any{"session": map[string]any{"sessionId": bsid, "nativeId": "nat-" + bsid, "cwd": "/tmp"}}, nil
		},
		"session.fork": func(params map[string]any) (map[string]any, error) {
			newBsid, _ := params["newSessionId"].(string)
			select {
			case <-inForkBridge:
			default:
				close(inForkBridge)
			}
			<-releaseForkBr
			mu.Lock()
			liveHandles[newBsid] = true
			mu.Unlock()
			return map[string]any{"session": map[string]any{"sessionId": newBsid, "nativeId": "fork-" + newBsid, "cwd": "/tmp"}}, nil
		},
		"session.close": func(params map[string]any) (map[string]any, error) {
			bsid, _ := params["sessionId"].(string)
			mu.Lock()
			delete(liveHandles, bsid)
			mu.Unlock()
			return map[string]any{"ok": true}, nil
		},
		"turn.start": func(params map[string]any) (map[string]any, error) {
			bsid, _ := params["sessionId"].(string)
			proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
				"sessionId": bsid, "nativeSeq": 1, "type": "turn/start", "data": map[string]any{"turn": 0},
			}})
			proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
				"sessionId": bsid, "nativeSeq": 2, "type": "turn/end", "data": map[string]any{
					"turn": 0, "reason": map[string]any{"kind": "completed"},
				},
			}})
			return map[string]any{"ok": true}, nil
		},
	}}

	var err error
	proxy, err = NewProxy(ProxyOptions{
		Bridge:  br,
		DataDir: t.TempDir(),
		Getenv: func(k string) string {
			if k == proxysdk.RuntimeBinEnv {
				return "/fake/dsh"
			}
			return ""
		},
		Emit: func(string, any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	parentRes, err := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "parent-r602", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	parentStream := parentRes["session"].(map[string]any)["streamId"].(string)

	if _, err := dispatchStub(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "parent-r602", "streamId": parentStream, "turnId": "t0",
		"input":  []map[string]any{{"type": "text", "text": "seed"}},
		"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	}, nil); err != nil {
		t.Fatalf("turn.start parent: %v", err)
	}

	// 1. Start fork into target "raced-target" (pauses inside bridge session.fork).
	type callOut struct {
		res map[string]any
		err error
	}
	forkCh := make(chan callOut, 1)
	go func() {
		r, e := dispatchStub(t, proxy, proxysdk.MethodSessionFork, map[string]any{
			"sourceSessionId": "parent-r602",
			"sourceStreamId":  parentStream,
			"sessionId":       "raced-target",
			"anchor":          map[string]any{"type": "head"},
		}, nil)
		forkCh <- callOut{r, e}
	}()

	<-inForkBridge

	// 2. Concurrently try ordinary session.create for the SAME Host target "raced-target":
	// atomic Host reservation MUST reject it with CONFLICT before touching the bridge!
	createRes, createErr := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "raced-target", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	}, nil)
	var svcErr *ServiceError
	if createRes != nil || !errors.As(createErr, &svcErr) || svcErr.DomainCode != string(proxysdk.DomainConflict) {
		t.Fatalf("expected concurrent session.create against reserved fork target to return CONFLICT, got res=%#v err=%v", createRes, createErr)
	}

	close(releaseForkBr)
	forkOut := <-forkCh
	if forkOut.err != nil {
		t.Fatalf("reserved session.fork should succeed cleanly, got %v", forkOut.err)
	}
	forkStream := forkOut.res["session"].(map[string]any)["streamId"].(string)

	// 3. Also test compensating closeOrphanBridgeSession directly when an uncommitted remote handle exists.
	mu.Lock()
	liveHandles["orphan-bridge-handle"] = true
	mu.Unlock()
	proxy.closeOrphanBridgeSession(context.Background(), "orphan-bridge-handle")

	// 4. Close both legitimate sessions and assert ZERO orphaned remote handles remain!
	if _, err := dispatchStub(t, proxy, proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "raced-target", "streamId": forkStream,
	}, nil); err != nil {
		t.Fatalf("close forked target: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "parent-r602", "streamId": parentStream,
	}, nil); err != nil {
		t.Fatalf("close parent: %v", err)
	}

	mu.Lock()
	remaining := len(liveHandles)
	mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected 0 orphaned remote bridge handles after closing all sessions, found %d: %#v", remaining, liveHandles)
	}
}

// P1-R6-03: Pipelining `session.close` followed by `turn.start` on the closed stream
// through the full NDJSON JSON-RPC server must reject `turn.start` immediately with
// SESSION_NOT_FOUND and emit ZERO post-close notifications (no session.updated running/idle).
func TestR6_P1R603_DSHPipelinedCloseThenTurnStartZeroPostCloseNotifications(t *testing.T) {
	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"session.close": func(_ map[string]any) (map[string]any, error) {
			return map[string]any{"ok": true}, nil
		},
		"turn.start": func(_ map[string]any) (map[string]any, error) {
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainSessionNotFound),
				Message:    "bridge session already closed",
			}
		},
	}}

	// Run two-step pipe so we can capture the real streamId from session.create and
	// then pipeline session.close + turn.start back-to-back in one NDJSON burst!
	pr, pw := io.Pipe()
	var (
		outMu    sync.Mutex
		rawLines []string
		lineCh   = make(chan map[string]any, 64)
	)
	lineWriter := &callbackLineWriter{onLine: func(line string) {
		outMu.Lock()
		rawLines = append(rawLines, line)
		outMu.Unlock()
		var m map[string]any
		if json.Unmarshal([]byte(line), &m) == nil {
			lineCh <- m
		}
	}}

	var stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		code := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
			Tag:              "dsh-proxy-r603",
			ErrorMapper:      ErrorMapper,
			BarrierMethods:   BarrierMethods,
			PipelinedMethods: PipelinedMethods,
			OvertakeMethods:  OvertakeMethods,
			LaneKey:          LaneKey,
			Input:            pr,
			Output:           lineWriter,
			Stderr:           &stderr,
			CreateHandler: func(_ proxysdk.NotificationSink, emitImmediate proxysdk.NotificationSink) (proxysdk.Handler, error) {
				return NewProxy(ProxyOptions{
					Bridge:        br,
					PluginVersion: PluginVersion,
					DataDir:       t.TempDir(),
					Getenv: func(k string) string {
						if k == proxysdk.RuntimeBinEnv {
							return "/fake/dsh"
						}
						return ""
					},
					Emit: emitImmediate,
				})
			},
		})
		done <- code
	}()

	writeReq := func(req map[string]any) {
		b, _ := proxysdk.MarshalCompactJSON(req)
		_, _ = pw.Write(append(b, '\n'))
	}
	waitResp := func(id string) map[string]any {
		deadline := time.After(5 * time.Second)
		for {
			select {
			case m := <-lineCh:
				if m["id"] == id {
					return m
				}
			case <-deadline:
				t.Fatalf("timed out waiting for response id=%s", id)
			}
		}
	}

	writeReq(map[string]any{
		"jsonrpc": "2.0", "id": "1", "method": "initialize",
		"params": map[string]any{"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}}, "host": map[string]any{"name": "test-host", "version": "0.8.0"}},
	})
	_ = waitResp("1")

	writeReq(map[string]any{
		"jsonrpc": "2.0", "id": "2", "method": "session.create",
		"params": map[string]any{"sessionId": "s-r603", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{}},
	})
	createResp := waitResp("2")
	streamID := createResp["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)

	// Pipeline session.close + turn.start (same closed stream) + shutdown in one burst!
	burst := strings.Join([]string{
		fmt.Sprintf(`{"jsonrpc":"2.0","id":"3","method":"session.close","params":{"sessionId":"s-r603","streamId":%q}}`, streamID),
		fmt.Sprintf(`{"jsonrpc":"2.0","id":"4","method":"turn.start","params":{"sessionId":"s-r603","streamId":%q,"turnId":"t-after-close","input":[{"type":"text","text":"should fail"}],"config":{"provider":"deepseek-official","model":"deepseek-flash"}}}`, streamID),
		`{"jsonrpc":"2.0","id":"5","method":"shutdown","params":{}}`,
	}, "\n") + "\n"
	_, _ = pw.Write([]byte(burst))
	_ = pw.Close()

	if code := <-done; code != 0 {
		t.Fatalf("expected server exit 0, got %d (stderr=%s)", code, stderr.String())
	}

	outMu.Lock()
	lines := append([]string(nil), rawLines...)
	outMu.Unlock()

	closeIdx := -1
	turnErrOK := false
	for i, l := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("invalid JSON line %d: %v", i, err)
		}
		if m["id"] == "3" {
			if m["error"] != nil {
				t.Fatalf("session.close failed: %#v", m)
			}
			closeIdx = i
		}
		if m["id"] == "4" {
			errObj, _ := m["error"].(map[string]any)
			data, _ := errObj["data"].(map[string]any)
			if errObj == nil || data["domainCode"] != string(proxysdk.DomainSessionNotFound) {
				t.Fatalf("expected turn.start on closed stream to fail SESSION_NOT_FOUND, got %#v", m)
			}
			turnErrOK = true
		}
		if closeIdx >= 0 && i > closeIdx {
			if _, hasMethod := m["method"]; hasMethod {
				t.Fatalf("post-close notification emitted at line %d after session.close (line %d): %s", i, closeIdx, l)
			}
		}
	}
	if closeIdx < 0 || !turnErrOK {
		t.Fatalf("missing close (%d) or turn error (%v) in NDJSON output: %v", closeIdx, turnErrOK, lines)
	}
}

type callbackLineWriter struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	onLine func(string)
}

func (w *callbackLineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	for {
		data := w.buf.Bytes()
		idx := bytes.IndexByte(data, '\n')
		if idx < 0 {
			break
		}
		line := string(data[:idx])
		w.buf.Next(idx + 1)
		if w.onLine != nil && strings.TrimSpace(line) != "" {
			w.onLine(line)
		}
	}
	return len(p), nil
}

// P2-R6-01: A late failure from interrupt attempt A (on failed turn admission 1)
// must NEVER clear or corrupt interrupt attempt B's state on retried turn admission 2.
func TestR6_P2R601_DSHLateInterruptFailureDoesNotCorruptRetry(t *testing.T) {
	var (
		mu            sync.Mutex
		notifs        []map[string]any
		turnStartNum  int
		interruptNum  int
		inStart1      = make(chan struct{})
		releaseStart1 = make(chan struct{})
		inIntA        = make(chan struct{})
		releaseIntA   = make(chan struct{})
	)
	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"turn.start": func(_ map[string]any) (map[string]any, error) {
			mu.Lock()
			turnStartNum++
			n := turnStartNum
			mu.Unlock()
			if n == 1 {
				close(inStart1)
				<-releaseStart1
				return nil, &ServiceError{
					DomainCode: string(proxysdk.DomainRuntimeError),
					Message:    "first admission rejected",
				}
			}
			// Attempt 2 succeeds with delayed native turn/start so close finalizes it.
			return map[string]any{"ok": true}, nil
		},
		"turn.interrupt": func(_ map[string]any) (map[string]any, error) {
			mu.Lock()
			interruptNum++
			n := interruptNum
			mu.Unlock()
			if n == 1 {
				// Interrupt A: pause until AFTER attempt 2 + Interrupt B succeed, then fail!
				close(inIntA)
				<-releaseIntA
				return nil, &ServiceError{
					DomainCode: string(proxysdk.DomainRuntimeError),
					Message:    "late failure from interrupt A",
				}
			}
			// Interrupt B: succeeds immediately!
			return map[string]any{"ok": true}, nil
		},
		"session.close": func(_ map[string]any) (map[string]any, error) {
			return map[string]any{"ok": true}, nil
		},
	}}

	proxy, err := NewProxy(ProxyOptions{
		Bridge:  br,
		DataDir: t.TempDir(),
		Getenv: func(k string) string {
			if k == proxysdk.RuntimeBinEnv {
				return "/fake/dsh"
			}
			return ""
		},
		Emit: func(method string, params any) {
			pm, _ := params.(map[string]any)
			mu.Lock()
			notifs = append(notifs, map[string]any{"method": method, "params": pm})
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	cRes, err := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-r601", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	streamID := cRes["session"].(map[string]any)["streamId"].(string)

	// 1. Start admission 1 for t1 (pauses in bridge).
	start1ErrCh := make(chan error, 1)
	go func() {
		_, e := dispatchStub(t, proxy, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "s-r601", "streamId": streamID, "turnId": "t1",
			"input":  []map[string]any{{"type": "text", "text": "attempt 1"}},
			"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
		}, nil)
		start1ErrCh <- e
	}()
	<-inStart1

	// 2. Fire Interrupt A for t1 (records token 1, pauses in bridge).
	intAErrCh := make(chan error, 1)
	go func() {
		_, e := dispatchStub(t, proxy, proxysdk.MethodTurnInterrupt, map[string]any{
			"sessionId": "s-r601", "streamId": streamID, "turnId": "t1",
		}, nil)
		intAErrCh <- e
	}()
	<-inIntA

	// 3. Reject admission 1 for t1.
	close(releaseStart1)
	if err := <-start1ErrCh; err == nil {
		t.Fatalf("expected admission 1 to fail")
	}

	// 4. Retry turn.start(t1) (admission 2 succeeds) and interrupt B succeeds!
	if _, err := dispatchStub(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-r601", "streamId": streamID, "turnId": "t1",
		"input":  []map[string]any{{"type": "text", "text": "attempt 2"}},
		"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	}, nil); err != nil {
		t.Fatalf("retry turn.start(t1) failed: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "s-r601", "streamId": streamID, "turnId": "t1",
	}, nil); err != nil {
		t.Fatalf("interrupt B failed: %v", err)
	}

	// 5. Now release Interrupt A so it fails late (must NOT clear Interrupt B's token 2!).
	close(releaseIntA)
	if err := <-intAErrCh; err == nil {
		t.Fatalf("expected interrupt A to fail late")
	}

	// 6. Close session and assert stopReason is "interrupted" (NOT "cancelled")!
	if _, err := dispatchStub(t, proxy, proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "s-r601", "streamId": streamID,
	}, nil); err != nil {
		t.Fatalf("session.close failed: %v", err)
	}

	mu.Lock()
	snap := append([]map[string]any(nil), notifs...)
	mu.Unlock()
	sawCompleted := false
	for _, n := range snap {
		if n["method"] == proxysdk.NotifyTurnCompleted {
			sawCompleted = true
			data, _ := n["params"].(map[string]any)["data"].(map[string]any)
			if data["stopReason"] != "interrupted" {
				t.Fatalf("late interrupt A failure corrupted interrupt B: expected stopReason=interrupted, got %#v", data)
			}
		}
	}
	if !sawCompleted {
		t.Fatalf("expected turn.completed on close")
	}
}

// P2-R6-02: A transient bridge failure during sidechat.close must keep closing
// routing metadata intact so retrying sidechat.close invokes bridge session.close
// again and cleanly detaches, while rejecting new turns on the closing Side Chat.
func TestR6_P2R602_DSHSidechatCloseRecoversFromTransientBridgeFailure(t *testing.T) {
	var (
		mu              sync.Mutex
		closeAttempts   int
		turnStartCalled bool
	)
	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"session.fork": func(params map[string]any) (map[string]any, error) {
			newBsid, _ := params["newSessionId"].(string)
			return map[string]any{"session": map[string]any{"sessionId": newBsid, "nativeId": "nat-" + newBsid, "cwd": "/tmp"}}, nil
		},
		"session.close": func(_ map[string]any) (map[string]any, error) {
			mu.Lock()
			closeAttempts++
			n := closeAttempts
			mu.Unlock()
			if n == 1 {
				return nil, &ServiceError{
					DomainCode: string(proxysdk.DomainRuntimeError),
					Message:    "transient bridge close timeout",
					Retryable:  true,
				}
			}
			return map[string]any{"ok": true}, nil
		},
		"turn.start": func(_ map[string]any) (map[string]any, error) {
			mu.Lock()
			turnStartCalled = true
			mu.Unlock()
			return map[string]any{"ok": true}, nil
		},
	}}

	proxy, err := NewProxy(ProxyOptions{
		Bridge:  br,
		DataDir: t.TempDir(),
		Getenv: func(k string) string {
			if k == proxysdk.RuntimeBinEnv {
				return "/fake/dsh"
			}
			return ""
		},
		Emit: func(string, any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	pRes, err := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "parent-r602-sc", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	pStream := pRes["session"].(map[string]any)["streamId"].(string)

	scRes, err := dispatchStub(t, proxy, proxysdk.MethodSidechatCreate, map[string]any{
		"sidechatId": "sc-r602", "parentSessionId": "parent-r602-sc", "parentStreamId": pStream,
	}, nil)
	if err != nil {
		t.Fatalf("sidechat.create: %v", err)
	}
	scObj := scRes["sidechat"].(map[string]any)
	scStream := scObj["streamId"].(string)
	scResumeRef := scObj["resumeRef"].(map[string]any)

	closeParams := map[string]any{
		"sidechatId": "sc-r602",
		"streamId":   scStream,
		"resumeRef":  scResumeRef,
	}

	// 1. First sidechat.close fails transiently on bridge.
	if _, err := dispatchStub(t, proxy, proxysdk.MethodSidechatClose, closeParams, nil); err == nil {
		t.Fatalf("expected transient bridge failure on first sidechat.close")
	}

	// 2. While closing, new turns on sc-r602 MUST be rejected without reaching the bridge.
	_, turnErr := dispatchStub(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sc-r602", "streamId": scStream, "turnId": "t-blocked",
		"input":  []map[string]any{{"type": "text", "text": "blocked"}},
		"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	}, nil)
	var svcErr *ServiceError
	if !errors.As(turnErr, &svcErr) || svcErr.DomainCode != string(proxysdk.DomainSessionNotFound) {
		t.Fatalf("expected closing Side Chat to reject new turn with SESSION_NOT_FOUND, got %v", turnErr)
	}
	mu.Lock()
	if turnStartCalled {
		mu.Unlock()
		t.Fatalf("turn.start must not reach bridge on closing Side Chat")
	}
	mu.Unlock()

	// 3. Retry sidechat.close with identical valid parameters -> MUST invoke bridge close again and succeed!
	retryRes, retryErr := dispatchStub(t, proxy, proxysdk.MethodSidechatClose, closeParams, nil)
	if retryErr != nil || retryRes["ok"] != true {
		t.Fatalf("expected sidechat.close retry to recover and succeed, got res=%#v err=%v", retryRes, retryErr)
	}
	mu.Lock()
	attempts := closeAttempts
	mu.Unlock()
	if attempts != 2 {
		t.Fatalf("expected exactly 2 bridge session.close attempts (initial failure + retry), got %d", attempts)
	}

	// 4. Verify live sidechat metadata and route are completely cleaned up, and 3rd call is idempotent.
	proxy.mu.Lock()
	_, stillLive := proxy.sidechats["sc-r602"]
	proxy.mu.Unlock()
	if stillLive || proxy.service.GetSession("sc-r602") != nil {
		t.Fatalf("expected sidechat metadata and route to be cleaned up after successful close")
	}
	idemRes, idemErr := dispatchStub(t, proxy, proxysdk.MethodSidechatClose, closeParams, nil)
	if idemErr != nil || idemRes["ok"] != true {
		t.Fatalf("expected idempotent 3rd sidechat.close to return ok:true, got res=%#v err=%v", idemRes, idemErr)
	}
}

// P1-R7-02: Pausing sidechat.close before MarkClosed while a parent-lane
// sidechat.resume races (or closing while an in-flight sidechat.resume is inside
// the bridge) must NEVER allow a resumed Side Chat to survive closure or accept turns.
func TestR7_P1R702_DSHSidechatCloseVsParentLaneResumeNoZombieSurvivor(t *testing.T) {
	t.Run("paused_close_before_mark_closed_blocks_parent_lane_resume", func(t *testing.T) {
		br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
			"session.fork": func(params map[string]any) (map[string]any, error) {
				newBsid, _ := params["newSessionId"].(string)
				return map[string]any{"session": map[string]any{"sessionId": newBsid, "nativeId": "nat-" + newBsid, "cwd": "/tmp"}}, nil
			},
			"session.resume": func(params map[string]any) (map[string]any, error) {
				bsid, _ := params["sessionId"].(string)
				nid, _ := params["nativeSessionId"].(string)
				return map[string]any{"session": map[string]any{"sessionId": bsid, "nativeId": nid, "cwd": "/tmp"}}, nil
			},
			"session.close": func(_ map[string]any) (map[string]any, error) {
				return map[string]any{"ok": true}, nil
			},
			"turn.start": func(_ map[string]any) (map[string]any, error) {
				return map[string]any{"ok": true}, nil
			},
		}}

		proxy, err := NewProxy(ProxyOptions{
			Bridge:  br,
			DataDir: t.TempDir(),
			Getenv: func(k string) string {
				if k == proxysdk.RuntimeBinEnv {
					return "/fake/dsh"
				}
				return ""
			},
			Emit: func(string, any) {},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		if _, err := dispatchStub(t, proxy, proxysdk.MethodInitialize, map[string]any{
			"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
			"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
		}, nil); err != nil {
			t.Fatalf("initialize: %v", err)
		}
		pRes, err := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "parent-r702", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
		}, nil)
		if err != nil {
			t.Fatalf("create parent: %v", err)
		}
		pStream := pRes["session"].(map[string]any)["streamId"].(string)

		scRes, err := dispatchStub(t, proxy, proxysdk.MethodSidechatCreate, map[string]any{
			"sidechatId": "sc-r702", "parentSessionId": "parent-r702", "parentStreamId": pStream,
		}, nil)
		if err != nil {
			t.Fatalf("sidechat.create: %v", err)
		}
		scObj := scRes["sidechat"].(map[string]any)
		scStream := scObj["streamId"].(string)
		scResumeRef := scObj["resumeRef"].(map[string]any)

		// Pause sidechat.close immediately before MarkClosed!
		pausedCh := make(chan struct{})
		releaseCh := make(chan struct{})
		proxy.beforeMarkSidechatClosed = func(sid, _ string) {
			if sid == "sc-r702" {
				close(pausedCh)
				<-releaseCh
			}
		}

		closeDone := make(chan error, 1)
		go func() {
			_, cerr := dispatchStub(t, proxy, proxysdk.MethodSidechatClose, map[string]any{
				"sidechatId": "sc-r702", "streamId": scStream, "resumeRef": scResumeRef,
			}, nil)
			closeDone <- cerr
		}()
		<-pausedCh

		// Concurrently attempt sidechat.resume on parent lane while close is paused!
		resumeRes, resumeErr := dispatchStub(t, proxy, proxysdk.MethodSidechatResume, map[string]any{
			"sidechatId": "sc-r702", "parentSessionId": "parent-r702", "resumeRef": scResumeRef,
		}, nil)
		var svcErr *ServiceError
		if resumeRes != nil || !errors.As(resumeErr, &svcErr) || svcErr.DomainCode != string(proxysdk.DomainSidechatUnavailable) {
			t.Fatalf("expected parent-lane sidechat.resume during close to fail SIDECHAT_UNAVAILABLE, got res=%#v err=%v", resumeRes, resumeErr)
		}

		// Finish close and confirm durable tombstone + zero surviving route/turn admission!
		close(releaseCh)
		if cerr := <-closeDone; cerr != nil {
			t.Fatalf("sidechat.close failed: %v", cerr)
		}
		if closed, _, _ := proxy.resumeStore.IsClosed(scResumeRef["id"].(string)); !closed {
			t.Fatalf("expected resumeRef to be durably tombstoned after close")
		}
		if proxy.service.GetSession("sc-r702") != nil {
			t.Fatalf("expected no surviving live session for closed sc-r702")
		}
		if _, terr := dispatchStub(t, proxy, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "sc-r702", "streamId": scStream, "turnId": "t-zombie",
			"input":  []map[string]any{{"type": "text", "text": "must fail"}},
			"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
		}, nil); terr == nil {
			t.Fatalf("expected turn.start on closed sc-r702 to be rejected")
		}
	})

	t.Run("inflight_bridge_resume_aborted_and_cleaned_up_when_close_races", func(t *testing.T) {
		var (
			mu          sync.Mutex
			liveHandles = make(map[string]bool)
			inResumeCh  = make(chan struct{})
			relResumeCh = make(chan struct{})
		)
		br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
			"session.create": func(params map[string]any) (map[string]any, error) {
				bsid, _ := params["sessionId"].(string)
				mu.Lock()
				liveHandles[bsid] = true
				mu.Unlock()
				return map[string]any{"session": map[string]any{"sessionId": bsid, "nativeId": "nat-" + bsid, "cwd": "/tmp"}}, nil
			},
			"session.resume": func(params map[string]any) (map[string]any, error) {
				bsid, _ := params["sessionId"].(string)
				nid, _ := params["nativeSessionId"].(string)
				close(inResumeCh)
				<-relResumeCh
				mu.Lock()
				liveHandles[bsid] = true
				mu.Unlock()
				return map[string]any{"session": map[string]any{"sessionId": bsid, "nativeId": nid, "cwd": "/tmp"}}, nil
			},
			"session.close": func(params map[string]any) (map[string]any, error) {
				bsid, _ := params["sessionId"].(string)
				mu.Lock()
				delete(liveHandles, bsid)
				mu.Unlock()
				return map[string]any{"ok": true}, nil
			},
		}}

		proxy, err := NewProxy(ProxyOptions{
			Bridge:  br,
			DataDir: t.TempDir(),
			Getenv: func(k string) string {
				if k == proxysdk.RuntimeBinEnv {
					return "/fake/dsh"
				}
				return ""
			},
			Emit: func(string, any) {},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		if _, err := dispatchStub(t, proxy, proxysdk.MethodInitialize, map[string]any{
			"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
			"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
		}, nil); err != nil {
			t.Fatalf("initialize: %v", err)
		}
		pRes, err := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "parent-r702b", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
		}, nil)
		if err != nil {
			t.Fatalf("create parent: %v", err)
		}
		pStream := pRes["session"].(map[string]any)["streamId"].(string)

		// Seal a valid detached Side Chat resumeRef (simulating post-restart resume).
		token, err := proxy.resumeStore.Seal(proxysdk.SidechatResumeRecord{
			SidechatID:      "sc-r702b",
			ParentSessionID: "parent-r702b",
			NativeSessionID: "nat-sc-r702b",
			Anchor:          proxysdk.SidechatAnchor{Type: "empty"},
			SessionConfig:   proxysdk.ConfigMap{},
			CreatedAt:       NowISO(),
		})
		if err != nil {
			t.Fatalf("Seal: %v", err)
		}
		ref := map[string]any{"id": token}

		// Start sidechat.resume (pauses inside bridge session.resume).
		resumeErrCh := make(chan error, 1)
		go func() {
			_, rerr := dispatchStub(t, proxy, proxysdk.MethodSidechatResume, map[string]any{
				"sidechatId": "sc-r702b", "parentSessionId": "parent-r702b", "resumeRef": ref,
			}, nil)
			resumeErrCh <- rerr
		}()
		<-inResumeCh

		// Concurrently dispatch sidechat.close while resume is in flight in the bridge!
		closeErrCh := make(chan error, 1)
		go func() {
			_, cerr := dispatchStub(t, proxy, proxysdk.MethodSidechatClose, map[string]any{
				"sidechatId": "sc-r702b", "resumeRef": ref,
			}, nil)
			closeErrCh <- cerr
		}()
		time.Sleep(20 * time.Millisecond)

		// Release bridge session.resume -> close barrier serializes teardown so
		// sidechat.close succeeds and leaves ZERO surviving attachment or orphan handles!
		close(relResumeCh)
		_ = <-resumeErrCh
		if cerr := <-closeErrCh; cerr != nil {
			t.Fatalf("sidechat.close failed: %v", cerr)
		}
		if closed, _, _ := proxy.resumeStore.IsClosed(token); !closed {
			t.Fatalf("expected resumeRef to be durably tombstoned after close")
		}
		if proxy.service.GetSession("sc-r702b") != nil {
			t.Fatalf("expected zero surviving attachment for closed sc-r702b")
		}
		if _, err := dispatchStub(t, proxy, proxysdk.MethodSessionClose, map[string]any{
			"sessionId": "parent-r702b", "streamId": pStream,
		}, nil); err != nil {
			t.Fatalf("close parent: %v", err)
		}
		mu.Lock()
		orphans := len(liveHandles)
		mu.Unlock()
		if orphans != 0 {
			t.Fatalf("expected 0 orphaned remote handles after racing resume+close, got %d: %#v", orphans, liveHandles)
		}
	})
}

// P2-R7-01: When Interrupt A succeeds and a subsequent Interrupt B on the same
// pending (or active) turn fails, previously confirmed interrupt acceptance must
// be preserved so closing/terminating reports stopReason="interrupted".
func TestR7_P2R701_DSHAcceptedInterruptSurvivesSubsequentFailedInterrupt(t *testing.T) {
	var (
		mu           sync.Mutex
		notifs       []map[string]any
		interruptNum int
		proxy        *DshProxy
	)
	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"turn.start": func(_ map[string]any) (map[string]any, error) {
			// Delay native turn/start so t1 stays pending until close.
			return map[string]any{"ok": true}, nil
		},
		"turn.interrupt": func(_ map[string]any) (map[string]any, error) {
			mu.Lock()
			interruptNum++
			n := interruptNum
			mu.Unlock()
			if n%2 == 1 {
				// Interrupt A (1st, 3rd): succeeds!
				return map[string]any{"ok": true}, nil
			}
			// Interrupt B (2nd, 4th): fails!
			return nil, &ServiceError{
				DomainCode: string(proxysdk.DomainRuntimeError),
				Message:    "subsequent interrupt failed",
			}
		},
		"session.close": func(_ map[string]any) (map[string]any, error) {
			return map[string]any{"ok": true}, nil
		},
	}}

	var err error
	proxy, err = NewProxy(ProxyOptions{
		Bridge:  br,
		DataDir: t.TempDir(),
		Getenv: func(k string) string {
			if k == proxysdk.RuntimeBinEnv {
				return "/fake/dsh"
			}
			return ""
		},
		Emit: func(method string, params any) {
			pm, _ := params.(map[string]any)
			mu.Lock()
			notifs = append(notifs, map[string]any{"method": method, "params": pm})
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	// Case 1: Pending turn — Interrupt A succeeds, Interrupt B fails, then close -> "interrupted".
	c1, err := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-r701-pending", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("create s1: %v", err)
	}
	s1Stream := c1["session"].(map[string]any)["streamId"].(string)
	if _, err := dispatchStub(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-r701-pending", "streamId": s1Stream, "turnId": "t1",
		"input":  []map[string]any{{"type": "text", "text": "pending turn"}},
		"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	}, nil); err != nil {
		t.Fatalf("turn.start s1: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "s-r701-pending", "streamId": s1Stream, "turnId": "t1",
	}, nil); err != nil {
		t.Fatalf("interrupt A failed: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "s-r701-pending", "streamId": s1Stream, "turnId": "t1",
	}, nil); err == nil {
		t.Fatalf("expected interrupt B to fail")
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "s-r701-pending", "streamId": s1Stream,
	}, nil); err != nil {
		t.Fatalf("close s1: %v", err)
	}

	// Case 2: Active started turn — Interrupt A succeeds, Interrupt B fails, native abort -> "interrupted".
	c2, err := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-r701-active", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("create s2: %v", err)
	}
	s2Stream := c2["session"].(map[string]any)["streamId"].(string)
	if _, err := dispatchStub(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-r701-active", "streamId": s2Stream, "turnId": "t2",
		"input":  []map[string]any{{"type": "text", "text": "active turn"}},
		"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	}, nil); err != nil {
		t.Fatalf("turn.start s2: %v", err)
	}
	s2BridgeID := proxy.service.GetSession("s-r701-active").BridgeSessionID
	proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
		"sessionId": s2BridgeID, "nativeSeq": 1, "type": "turn/start", "data": map[string]any{"turn": 0},
	}})
	if _, err := dispatchStub(t, proxy, proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "s-r701-active", "streamId": s2Stream, "turnId": "t2",
	}, nil); err != nil {
		t.Fatalf("active interrupt A failed: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "s-r701-active", "streamId": s2Stream, "turnId": "t2",
	}, nil); err == nil {
		t.Fatalf("expected active interrupt B to fail")
	}
	proxy.service.HandleBridgeNotification(BridgeNotification{Method: "session.event", Params: map[string]any{
		"sessionId": s2BridgeID, "nativeSeq": 2, "type": "turn/end", "data": map[string]any{
			"turn": 0, "reason": map[string]any{"kind": "aborted", "reason": map[string]any{"kind": "user"}},
		},
	}})

	mu.Lock()
	snap := append([]map[string]any(nil), notifs...)
	mu.Unlock()

	checkInterrupted := func(sid, tid string) {
		for _, n := range snap {
			p, _ := n["params"].(map[string]any)
			if n["method"] == proxysdk.NotifyTurnCompleted && p["sessionId"] == sid && p["turnId"] == tid {
				data, _ := p["data"].(map[string]any)
				if data["stopReason"] != "interrupted" {
					t.Fatalf("%s/%s expected stopReason=interrupted, got %#v", sid, tid, data)
				}
				return
			}
		}
		t.Fatalf("missing turn.completed for %s/%s", sid, tid)
	}
	checkInterrupted("s-r701-pending", "t1")
	checkInterrupted("s-r701-active", "t2")
}

// P2-R7-02: Repeating sidechat.create with identical parameters after a transient
// sidechat.close failure must NEVER emit invalid wire state "closing"; it must
// return a schema-valid SESSION_STATES value ("closed") validated against real TS Zod.
func TestR7_P2R702_DSHSidechatCreateRetryAfterTransientCloseValidWireState(t *testing.T) {
	validSessionStates := map[string]bool{
		"idle": true, "running": true, "waiting_interaction": true,
		"stale": true, "closed": true, "error": true,
	}
	var (
		mu            sync.Mutex
		closeAttempts int
	)
	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"session.fork": func(params map[string]any) (map[string]any, error) {
			newBsid, _ := params["newSessionId"].(string)
			return map[string]any{"session": map[string]any{"sessionId": newBsid, "nativeId": "nat-" + newBsid, "cwd": "/tmp"}}, nil
		},
		"session.close": func(_ map[string]any) (map[string]any, error) {
			mu.Lock()
			closeAttempts++
			n := closeAttempts
			mu.Unlock()
			if n == 1 {
				return nil, &ServiceError{
					DomainCode: string(proxysdk.DomainRuntimeError),
					Message:    "transient close failure",
					Retryable:  true,
				}
			}
			return map[string]any{"ok": true}, nil
		},
	}}

	proxy, err := NewProxy(ProxyOptions{
		Bridge:  br,
		DataDir: t.TempDir(),
		Getenv: func(k string) string {
			if k == proxysdk.RuntimeBinEnv {
				return "/fake/dsh"
			}
			return ""
		},
		Emit: func(string, any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	pRes, err := dispatchStub(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "parent-r702-state", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	pStream := pRes["session"].(map[string]any)["streamId"].(string)

	createParams := map[string]any{
		"sidechatId": "sc-r702-state", "parentSessionId": "parent-r702-state", "parentStreamId": pStream,
	}
	scRes, err := dispatchStub(t, proxy, proxysdk.MethodSidechatCreate, createParams, nil)
	if err != nil {
		t.Fatalf("sidechat.create: %v", err)
	}
	scObj := scRes["sidechat"].(map[string]any)
	scStream := scObj["streamId"].(string)
	scResumeRef := scObj["resumeRef"].(map[string]any)

	// 1. Trigger transient close failure.
	closeParams := map[string]any{"sidechatId": "sc-r702-state", "streamId": scStream, "resumeRef": scResumeRef}
	if _, err := dispatchStub(t, proxy, proxysdk.MethodSidechatClose, closeParams, nil); err == nil {
		t.Fatalf("expected transient bridge failure on first sidechat.close")
	}

	// 2. Repeat sidechat.create with identical parameters -> MUST NOT emit state:"closing"!
	retryCreate, err := dispatchStub(t, proxy, proxysdk.MethodSidechatCreate, createParams, nil)
	if err != nil {
		t.Fatalf("sidechat.create retry after transient close failed: %v", err)
	}
	retryState, _ := retryCreate["sidechat"].(map[string]any)["state"].(string)
	if !validSessionStates[retryState] || retryState == "closing" {
		t.Fatalf("sidechat.create retry emitted invalid wire state %q (must be in SESSION_STATES)", retryState)
	}
	if retryState != "closed" {
		t.Fatalf("expected sidechat.create retry state=\"closed\", got %q", retryState)
	}
	dumpDSHConformanceFixture("dsh_p2r702_sidechat_create_retry_after_close_fail", retryCreate)

	// 3. sidechat.resume while closing must fail SIDECHAT_UNAVAILABLE (never emit state:"closing").
	_, resErr := dispatchStub(t, proxy, proxysdk.MethodSidechatResume, map[string]any{
		"sidechatId": "sc-r702-state", "parentSessionId": "parent-r702-state", "resumeRef": scResumeRef,
	}, nil)
	var svcErr *ServiceError
	if !errors.As(resErr, &svcErr) || svcErr.DomainCode != string(proxysdk.DomainSidechatUnavailable) {
		t.Fatalf("expected sidechat.resume while closing to fail SIDECHAT_UNAVAILABLE, got %v", resErr)
	}

	// 4. Retry sidechat.close -> recovers and succeeds cleanly.
	closeOK, err := dispatchStub(t, proxy, proxysdk.MethodSidechatClose, closeParams, nil)
	if err != nil || closeOK["ok"] != true {
		t.Fatalf("expected sidechat.close retry to succeed, got %#v err=%v", closeOK, err)
	}
}

// P2-R8-01: Closing a detached Side Chat with an invalid resumeRef (so MarkClosed
// fails) must NOT leave closingSidechatIDs or closingSidechatRefs poisoned; a
// subsequent valid sidechat.resume for the same Side Chat must succeed cleanly.
func TestR8_P2R801_DSHDetachedSidechatCloseInvalidRefDoesNotPoisonValidResume(t *testing.T) {
	dataDir := t.TempDir()
	br := &stubBridge{handlers: map[string]func(map[string]any) (map[string]any, error){
		"session.fork": func(params map[string]any) (map[string]any, error) {
			newBsid, _ := params["newSessionId"].(string)
			return map[string]any{"session": map[string]any{"sessionId": newBsid, "nativeId": "nat-" + newBsid, "cwd": "/tmp"}}, nil
		},
		"session.resume": func(params map[string]any) (map[string]any, error) {
			bsid, _ := params["sessionId"].(string)
			nid, _ := params["nativeSessionId"].(string)
			return map[string]any{"session": map[string]any{"sessionId": bsid, "nativeId": nid, "cwd": "/tmp"}}, nil
		},
		"session.close": func(_ map[string]any) (map[string]any, error) {
			return map[string]any{"ok": true}, nil
		},
	}}

	newTestProxy := func() *DshProxy {
		p, err := NewProxy(ProxyOptions{
			Bridge:  br,
			DataDir: dataDir,
			Getenv: func(k string) string {
				if k == proxysdk.RuntimeBinEnv {
					return "/fake/dsh"
				}
				return ""
			},
			Emit: func(string, any) {},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		if _, err := dispatchStub(t, p, proxysdk.MethodInitialize, map[string]any{
			"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
			"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
		}, nil); err != nil {
			t.Fatalf("initialize: %v", err)
		}
		return p
	}

	// 1. Create parent and Side Chat on proxy1 to obtain a valid sealed resumeRef.
	p1 := newTestProxy()
	parRes1, err := dispatchStub(t, p1, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "parent-r801", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("create parent on p1: %v", err)
	}
	parStream1 := parRes1["session"].(map[string]any)["streamId"].(string)
	scRes1, err := dispatchStub(t, p1, proxysdk.MethodSidechatCreate, map[string]any{
		"sidechatId": "sc-r801", "parentSessionId": "parent-r801", "parentStreamId": parStream1,
	}, nil)
	if err != nil {
		t.Fatalf("sidechat.create on p1: %v", err)
	}
	validResumeRef := scRes1["sidechat"].(map[string]any)["resumeRef"].(map[string]any)

	// 2. Start proxy2 sharing dataDir so sc-r801 is detached (not in p2.sidechats).
	p2 := newTestProxy()
	if _, err := dispatchStub(t, p2, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "parent-r801", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("create parent on p2: %v", err)
	}

	// 3. Call detached sidechat.close with an invalid resumeRef -> MarkClosed fails!
	_, closeErr := dispatchStub(t, p2, proxysdk.MethodSidechatClose, map[string]any{
		"sidechatId": "sc-r801",
		"resumeRef":  map[string]any{"id": "not-a-valid-sealed-resume-ref"},
	}, nil)
	if closeErr == nil {
		t.Fatalf("expected detached sidechat.close with invalid resumeRef to fail")
	}
	var svcErr *ServiceError
	if !errors.As(closeErr, &svcErr) || svcErr.DomainCode != string(proxysdk.DomainRuntimeError) {
		t.Fatalf("expected RUNTIME_ERROR for invalid detached resumeRef close, got %v", closeErr)
	}

	// Verify closingSidechatIDs and closingSidechatRefs were cleaned up cleanly.
	p2.mu.Lock()
	idCount := p2.closingSidechatIDs["sc-r801"]
	refCount := p2.closingSidechatRefs["not-a-valid-sealed-resume-ref"]
	p2.mu.Unlock()
	if idCount != 0 || refCount != 0 {
		t.Fatalf("expected closing guards to be cleared after failed detached close, got idCount=%d refCount=%d", idCount, refCount)
	}

	// 4. Subsequent sidechat.resume with the REAL valid resumeRef MUST SUCCEED!
	resumed, err := dispatchStub(t, p2, proxysdk.MethodSidechatResume, map[string]any{
		"sidechatId":      "sc-r801",
		"parentSessionId": "parent-r801",
		"resumeRef":       validResumeRef,
	}, nil)
	if err != nil {
		t.Fatalf("expected valid sidechat.resume after failed invalid-ref detached close to succeed, got %v", err)
	}
	resumedSC := resumed["sidechat"].(map[string]any)
	if resumedSC["id"] != "sc-r801" || resumedSC["streamId"] == "" {
		t.Fatalf("unexpected resumed sidechat snapshot: %#v", resumedSC)
	}

	// 5. Closing with the real valid resumeRef succeeds and permanently blocks future resumes.
	if _, err := dispatchStub(t, p2, proxysdk.MethodSidechatClose, map[string]any{
		"sidechatId": "sc-r801",
		"streamId":   resumedSC["streamId"],
		"resumeRef":  validResumeRef,
	}, nil); err != nil {
		t.Fatalf("valid sidechat.close failed: %v", err)
	}
	_, afterCloseErr := dispatchStub(t, p2, proxysdk.MethodSidechatResume, map[string]any{
		"sidechatId":      "sc-r801",
		"parentSessionId": "parent-r801",
		"resumeRef":       validResumeRef,
	}, nil)
	if !errors.As(afterCloseErr, &svcErr) || svcErr.DomainCode != string(proxysdk.DomainSidechatUnavailable) {
		t.Fatalf("expected SIDECHAT_UNAVAILABLE after real close, got %v", afterCloseErr)
	}
}
