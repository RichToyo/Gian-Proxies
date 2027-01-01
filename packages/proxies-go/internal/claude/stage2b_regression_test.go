package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// TestCC_Stage2B_HelperProcess emulates Claude CLI behaviors needed for Stage 2B
// regression tests (background tasks + autonomous follow-up runs, delayed
// interrupt receipts, argv echoing, compact/1m/agent/unknown/auto events).
func TestCC_Stage2B_HelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_CC_STAGE2B_HELPER") != "1" {
		return
	}
	defer os.Exit(0)

	sep := -1
	for i, a := range os.Args {
		if a == "--" {
			sep = i
			break
		}
	}
	var cliArgs []string
	if sep >= 0 {
		cliArgs = os.Args[sep+1:]
	}

	if slices.Contains(cliArgs, "--help") {
		fmt.Println(`Usage: claude [options]
  --effort <level>  Reasoning effort (low, medium, high)
  --permission-mode <mode>  Permission mode (choices: "default", "acceptEdits", "bypassPermissions", "plan")`)
		return
	}

	var writeMu sync.Mutex
	writeJSON := func(v any) {
		b, _ := json.Marshal(v)
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}

	var (
		mu             sync.Mutex
		slowIntWaitCh  chan struct{}
		slowIntStarted bool
	)

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var frame map[string]any
		if json.Unmarshal([]byte(line), &frame) != nil {
			continue
		}
		ftype, _ := frame["type"].(string)
		switch ftype {
		case "control_request":
			reqID, _ := frame["request_id"].(string)
			req, _ := frame["request"].(map[string]any)
			sub, _ := req["subtype"].(string)
			switch sub {
			case "initialize":
				models := []map[string]any{
					{
						"value":                 "default",
						"displayName":           "Default",
						"description":           "Default model",
						"supportsEffort":        true,
						"supportedEffortLevels": []string{"low", "medium", "high"},
					},
					{
						"value":                 "claude-haiku-no-effort",
						"displayName":           "Haiku No Effort",
						"description":           "Fast model without effort",
						"supportsEffort":        false,
						"supportedEffortLevels": []string{"low", "high"},
					},
				}
				writeJSON(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "success",
						"request_id": reqID,
						"response":   map[string]any{"models": models},
					},
				})
			case "interrupt":
				delayMs := 0
				if os.Getenv("STAGE2B_SLOW_INTERRUPT") == "1" {
					delayMs = 150
				}
				go func(rid string, d int) {
					if d > 0 {
						time.Sleep(time.Duration(d) * time.Millisecond)
					}
					mu.Lock()
					ch := slowIntWaitCh
					slowIntWaitCh = nil
					mu.Unlock()
					if ch != nil {
						close(ch)
					}
					writeJSON(map[string]any{
						"type": "control_response",
						"response": map[string]any{
							"subtype":    "success",
							"request_id": rid,
							"response":   map[string]any{"cancelled": []any{}},
						},
					})
					writeJSON(map[string]any{
						"type":    "result",
						"subtype": "success",
						"result":  "",
					})
				}(reqID, delayMs)
			default:
				writeJSON(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "success",
						"request_id": reqID,
						"response":   map[string]any{},
					},
				})
			}

		case "user":
			uuid, _ := frame["uuid"].(string)
			msg, _ := frame["message"].(map[string]any)
			content, _ := msg["content"].(string)

			writeJSON(map[string]any{
				"type":     "user",
				"isReplay": true,
				"uuid":     uuid,
				"message":  msg,
			})

			switch {
			case content == "bg-task-run":
				writeJSON(map[string]any{"type": "system", "subtype": "init", "model": "claude-sonnet-4-6"})
				writeJSON(map[string]any{
					"type":    "system",
					"subtype": "background_tasks_changed",
					"tasks":   []map[string]any{{"task_id": "bg1", "task_type": "local_bash"}},
				})
				writeJSON(map[string]any{"type": "result", "subtype": "success", "result": "started"})
				go func() {
					time.Sleep(180 * time.Millisecond)
					writeJSON(map[string]any{
						"type":    "system",
						"subtype": "background_tasks_changed",
						"tasks":   []map[string]any{},
					})
					// Autonomous follow-up run started by Claude after background task ends.
					writeJSON(map[string]any{"type": "system", "subtype": "init", "model": "claude-sonnet-4-6"})
					time.Sleep(130 * time.Millisecond)
					writeJSON(map[string]any{
						"type": "assistant",
						"message": map[string]any{
							"id":      "msg-auto",
							"content": []map[string]any{{"type": "text", "text": "autonomous review"}},
						},
					})
					writeJSON(map[string]any{"type": "result", "subtype": "success", "result": "reviewed"})
				}()

			case content == "slow-interrupt":
				mu.Lock()
				slowIntWaitCh = make(chan struct{})
				slowIntStarted = true
				mu.Unlock()
				writeJSON(map[string]any{"type": "system", "subtype": "init", "model": "claude-sonnet-4-6"})

			case content == "after-interrupt":
				mu.Lock()
				stillWaiting := slowIntStarted && slowIntWaitCh != nil
				mu.Unlock()
				writeJSON(map[string]any{"type": "system", "subtype": "init", "model": "claude-sonnet-4-6"})
				if stillWaiting {
					writeJSON(map[string]any{"type": "result", "subtype": "error", "is_error": true, "result": "RACED_BEFORE_INTERRUPT_SETTLED"})
				} else {
					writeJSON(map[string]any{"type": "result", "subtype": "success", "result": "settled-ok"})
				}

			case strings.Contains(content, "echo-cli-args"):
				writeJSON(map[string]any{"type": "system", "subtype": "init", "model": "claude-sonnet-4-6"})
				rawArgs, _ := json.Marshal(cliArgs)
				writeJSON(map[string]any{"type": "result", "subtype": "success", "result": string(rawArgs)})

			case strings.HasPrefix(strings.TrimSpace(content), "/compact"):
				writeJSON(map[string]any{"type": "system", "subtype": "init", "model": "claude-sonnet-4-6"})
				writeJSON(map[string]any{
					"type": "assistant",
					"message": map[string]any{
						"id":    "msg-compact",
						"model": "claude-sonnet-4-6",
						"usage": map[string]any{"input_tokens": 180000, "output_tokens": 50},
						"content": []map[string]any{
							{"type": "text", "text": "Compacted conversation."},
						},
					},
				})
				writeJSON(map[string]any{
					"type":    "result",
					"subtype": "success",
					"result":  "Compacted conversation.",
					"modelUsage": map[string]any{
						"claude-sonnet-4-6": map[string]any{
							"inputTokens":   180000,
							"outputTokens":  50,
							"contextWindow": 200000,
						},
					},
				})

			case strings.HasPrefix(content, "frames:"): // these frames exactly, then an answer
				var frames []map[string]any
				_ = json.Unmarshal([]byte(strings.TrimPrefix(content, "frames:")), &frames)
				for _, f := range frames {
					writeJSON(f)
				}
				writeJSON(map[string]any{"type": "result", "subtype": "success", "result": "Done."})

			case content == "rich-events-1m":
				writeJSON(map[string]any{"type": "system", "subtype": "init", "model": "claude-opus-4-6[1m]"})
				writeJSON(map[string]any{
					"type":          "system",
					"subtype":       "task_started",
					"task_id":       "task-sub-1",
					"tool_use_id":   "toolu-agent-1",
					"description":   "Research codebase",
					"subagent_type": "Explore",
				})
				writeJSON(map[string]any{
					"type":    "system",
					"subtype": "thinking_tokens",
					"count":   42,
				})
				writeJSON(map[string]any{
					"type":    "tool_progress",
					"tool_id": "toolu-agent-1",
				})
				writeJSON(map[string]any{
					"type":    "future_event",
					"subtype": "v2",
					"detail":  "first",
				})
				writeJSON(map[string]any{
					"type":    "future_event",
					"subtype": "v2",
					"detail":  "duplicate-must-be-suppressed",
				})
				writeJSON(map[string]any{
					"type":        "system",
					"subtype":     "auto_classifier_denied",
					"action":      "Bash(rm -rf /)",
					"reason":      "Dangerous shell command blocked",
					"consecutive": 1,
					"total":       1,
				})
				writeJSON(map[string]any{
					"type":        "system",
					"subtype":     "auto_circuit_breaker",
					"trigger":     "consecutive",
					"consecutive": 3,
					"total":       3,
				})
				writeJSON(map[string]any{
					"type":        "system",
					"subtype":     "task_notification",
					"task_id":     "task-sub-1",
					"tool_use_id": "toolu-agent-1",
					"status":      "completed",
					"summary":     "Found 3 matching files",
				})
				writeJSON(map[string]any{
					"type": "assistant",
					"message": map[string]any{
						"id":    "msg-1m",
						"model": "claude-opus-4-6[1m]",
						"usage": map[string]any{"input_tokens": 5000, "output_tokens": 100},
						"content": []map[string]any{
							{"type": "text", "text": "Done."},
						},
					},
				})
				writeJSON(map[string]any{
					"type":    "result",
					"subtype": "success",
					"result":  "Done.",
					"usage":   map[string]any{"input_tokens": 5000, "output_tokens": 100},
				})

			case content == "hang-with-perm":
				writeJSON(map[string]any{"type": "system", "subtype": "init", "model": "claude-sonnet-4-6"})
				writeJSON(map[string]any{
					"type":       "control_request",
					"request_id": "perm-close-1",
					"request": map[string]any{
						"subtype":     "can_use_tool",
						"tool_name":   "Bash",
						"description": "Run build",
						"input":       map[string]any{"command": "go build ./..."},
					},
				})

			case content == "ask-dismiss":
				writeJSON(map[string]any{"type": "system", "subtype": "init", "model": "claude-sonnet-4-6"})
				writeJSON(map[string]any{
					"type":       "control_request",
					"request_id": "perm-ask-1",
					"request": map[string]any{
						"subtype":     "can_use_tool",
						"tool_name":   "AskUserQuestion",
						"description": "Choose deployment target",
						"input": map[string]any{
							"questions": []map[string]any{
								{
									"question": "Select environment",
									"options":  []map[string]any{{"label": "Staging"}, {"label": "Production"}},
								},
								{
									"question":    "Select tags",
									"multiSelect": true,
									"options":     []map[string]any{{"label": "canary"}, {"label": "blue"}},
								},
							},
						},
					},
				})
				go func() {
					// Wait briefly for control_response then finish.
					time.Sleep(50 * time.Millisecond)
				}()

			default:
				writeJSON(map[string]any{"type": "system", "subtype": "init", "model": "claude-sonnet-4-6"})
				writeJSON(map[string]any{"type": "result", "subtype": "success", "result": "ok:" + content})
			}

		case "control_response":
			resp, _ := frame["response"].(map[string]any)
			reqID, _ := resp["request_id"].(string)
			if reqID == "perm-ask-1" {
				writeJSON(map[string]any{"type": "result", "subtype": "success", "result": "answered"})
			}
		}
	}
}

func makeStage2BWrapper(t *testing.T, extraEnv string) string {
	t.Helper()
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "fake-claude-s2b.sh")
	script := fmt.Sprintf("#!/bin/sh\n%s\nGO_WANT_CC_STAGE2B_HELPER=1 exec %q -test.run=^TestCC_Stage2B_HelperProcess$ -- \"$@\"\n", extraEnv, selfExe)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatalf("write wrapper: %v", err)
	}
	return wrapper
}

func initTestProxy(t *testing.T, p *Proxy) {
	t.Helper()
	if _, err := dispatchSync(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "1.0.0"},
	}); err != nil {
		t.Fatalf("initialize: %v", err)
	}
}

// CC-P1-2: Idle timer gate on backgroundTasks + autonomous runs, native history
// watcher (history.changed), and IncrementalReplayTracker.
func TestCC_P1_2_IdleTimerGateBackgroundTasksAndNativeHistoryWatcher(t *testing.T) {
	t.Run("idle_stop_waits_for_background_tasks_and_autonomous_run", func(t *testing.T) {
		wrapper := makeStage2BWrapper(t, "")
		wsDir := t.TempDir()

		var (
			mu        sync.Mutex
			debugMsgs []string
			texts     []string
			doneCh    = make(chan string, 4)
		)
		sp := NewStreamProcess(wrapper, wsDir, os.Environ(), os.Getenv, StreamCallbacks{
			OnTextDelta: func(_, delta string) {
				mu.Lock()
				texts = append(texts, delta)
				mu.Unlock()
			},
			OnTurnCompleted: func(finalText string) {
				doneCh <- finalText
			},
			OnDebug: func(msg string) {
				mu.Lock()
				debugMsgs = append(debugMsgs, msg)
				mu.Unlock()
			},
		})
		defer func() { _ = sp.Stop() }()
		sp.SetIdleTimeout(70 * time.Millisecond)

		nativeID := proxysdk.NewUUID()
		if err := sp.EnsureRunning(context.Background(), nativeID, false, "", "default", "", nil, nil, ""); err != nil {
			t.Fatalf("EnsureRunning: %v", err)
		}
		if err := sp.SendPrompt("bg-task-run"); err != nil {
			t.Fatalf("SendPrompt: %v", err)
		}
		select {
		case <-doneCh:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for bg-task-run turn completion")
		}

		// Well past the 70ms idle timeout: background task is still running, so
		// process MUST stay alive.
		time.Sleep(120 * time.Millisecond)
		if !sp.HasRunningProcess() {
			t.Fatal("CC-P1-2 violation: idle timer stopped process while background task was still active")
		}

		// Wait for background task to finish; autonomous run starts immediately
		// and runs for ~130ms (> 70ms idle timeout).
		waitUntil(t, 2*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return slices.ContainsFunc(debugMsgs, func(s string) bool { return strings.Contains(s, "Background tasks finished") })
		}, "background tasks finished debug message")

		time.Sleep(90 * time.Millisecond)
		if !sp.HasRunningProcess() {
			t.Fatal("CC-P1-2 violation: idle timer stopped process during autonomous follow-up run")
		}

		// After the autonomous run finishes, idle timer MUST stop the process.
		waitUntil(t, 2*time.Second, func() bool {
			return !sp.HasRunningProcess()
		}, "idle stop after autonomous run")

		mu.Lock()
		bgPos := slices.IndexFunc(debugMsgs, func(s string) bool { return strings.Contains(s, "Background tasks finished") })
		outsidePos := slices.IndexFunc(debugMsgs, func(s string) bool { return strings.Contains(s, "Result of a run outside the active turn") })
		stopPos := slices.IndexFunc(debugMsgs, func(s string) bool { return strings.Contains(s, "Stopping idle Claude process") })
		gotTexts := append([]string(nil), texts...)
		mu.Unlock()

		if bgPos < 0 || outsidePos < 0 || stopPos < 0 || !(bgPos < outsidePos && outsidePos < stopPos) {
			t.Fatalf("CC-P1-2 violation: expected bgFinish(%d) < outsideResult(%d) < idleStop(%d); logs=%v", bgPos, outsidePos, stopPos, debugMsgs)
		}
		if slices.Contains(gotTexts, "autonomous review") {
			t.Fatalf("autonomous run output leaked into finished Gian turn: %v", gotTexts)
		}
	})

	t.Run("native_history_watcher_and_incremental_replay_tracker", func(t *testing.T) {
		cfgDir := t.TempDir()
		wsDir := t.TempDir()
		getenv := func(k string) string {
			if k == "CLAUDE_CONFIG_DIR" {
				return cfgDir
			}
			return os.Getenv(k)
		}

		// 1. Unit check IncrementalReplayTracker semantics: pre-existing turns
		// excluded when includeHistory=false, rebased turns excluded, appended
		// external turns preserve streamId, modified turns rotate revision.
		nativeID := proxysdk.NewUUID()
		tp := sessionTranscriptPath(nativeID, wsDir, getenv)
		if err := os.MkdirAll(filepath.Dir(tp), 0o700); err != nil {
			t.Fatal(err)
		}
		turn1Line := `{"type":"user","timestamp":"2026-12-14T00:00:00Z","message":{"role":"user","content":"preexisting"}}` + "\n" +
			`{"type":"assistant","timestamp":"2026-12-14T00:00:01Z","message":{"id":"m1","content":[{"type":"text","text":"old reply"}]}}` + "\n"
		if err := os.WriteFile(tp, []byte(turn1Line), 0o600); err != nil {
			t.Fatal(err)
		}
		tracker := NewIncrementalReplayTracker()
		s0, e0 := ReplayNativeSession("s-inc", nativeID, wsDir, getenv)
		tracker.Attach(NativeReplay{StreamID: s0, Events: e0}, false)
		if len(tracker.Replay().Events) != 0 {
			t.Fatalf("expected 0 replay events when attached with includeHistory=false, got %d", len(tracker.Replay().Events))
		}

		// Gian writes turn 2 -> Rebase keeps it excluded from external replay.
		turn2Line := `{"type":"user","timestamp":"2026-12-14T00:00:02Z","message":{"role":"user","content":"gian turn"}}` + "\n" +
			`{"type":"assistant","timestamp":"2026-12-14T00:00:03Z","message":{"id":"m2","content":[{"type":"text","text":"gian reply"}]}}` + "\n"
		if err := os.WriteFile(tp, []byte(turn1Line+turn2Line), 0o600); err != nil {
			t.Fatal(err)
		}
		s1, e1 := ReplayNativeSession("s-inc", nativeID, wsDir, getenv)
		tracker.Rebase(NativeReplay{StreamID: s1, Events: e1})
		if len(tracker.Replay().Events) != 0 {
			t.Fatalf("expected rebased Gian turn to stay excluded, got %d", len(tracker.Replay().Events))
		}

		// External process appends turn 3 -> Observe returns true and preserves streamId.
		turn3Line := `{"type":"user","timestamp":"2026-12-14T00:00:04Z","message":{"role":"user","content":"external turn"}}` + "\n" +
			`{"type":"assistant","timestamp":"2026-12-14T00:00:05Z","message":{"id":"m3","content":[{"type":"text","text":"external reply"}]}}` + "\n"
		if err := os.WriteFile(tp, []byte(turn1Line+turn2Line+turn3Line), 0o600); err != nil {
			t.Fatal(err)
		}
		s2, e2 := ReplayNativeSession("s-inc", nativeID, wsDir, getenv)
		if !tracker.Observe(NativeReplay{StreamID: s2, Events: e2}) {
			t.Fatal("expected Observe to report change for appended external turn")
		}
		rep := tracker.Replay()
		if rep.StreamID != s0 {
			t.Fatalf("expected append-only Observe to preserve replayStreamId %q, got %q", s0, rep.StreamID)
		}
		if len(rep.Events) < 3 {
			t.Fatalf("expected external turn events, got %+v", rep.Events)
		}

		// Modifying turn 3 rotates replayStreamId with -revision-.
		turn3Modified := `{"type":"user","timestamp":"2026-12-14T00:00:04Z","message":{"role":"user","content":"external turn"}}` + "\n" +
			`{"type":"assistant","timestamp":"2026-12-14T00:00:06Z","message":{"id":"m3","content":[{"type":"text","text":"external reply updated"}]}}` + "\n"
		if err := os.WriteFile(tp, []byte(turn1Line+turn2Line+turn3Modified), 0o600); err != nil {
			t.Fatal(err)
		}
		s3, e3 := ReplayNativeSession("s-inc", nativeID, wsDir, getenv)
		if !tracker.Observe(NativeReplay{StreamID: s3, Events: e3}) {
			t.Fatal("expected Observe to report change for modified turn")
		}
		repMod := tracker.Replay()
		if !strings.Contains(repMod.StreamID, "-revision-") {
			t.Fatalf("expected modified turn to rotate streamId with -revision-, got %q", repMod.StreamID)
		}

		// 2. End-to-end Proxy watcher emits history.changed on external JSONL append.
		wrapper := makeStage2BWrapper(t, "")
		histCh := make(chan proxysdk.InvalidationData, 4)
		p, err := NewProxy(ProxyOptions{
			BinaryPath:          wrapper,
			DataDir:             t.TempDir(),
			Env:                 append(os.Environ(), "CLAUDE_CONFIG_DIR="+cfgDir),
			Getenv:              getenv,
			HistoryPollInterval: 25 * time.Millisecond,
			Emit: func(method string, params any) {
				if method != proxysdk.NotifyHistoryChanged {
					return
				}
				if sp, ok := params.(proxysdk.SessionNotificationParams); ok {
					if d, ok := sp.Data.(proxysdk.InvalidationData); ok {
						histCh <- d
					}
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.Close() }()
		initTestProxy(t, p)

		srAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "s-watch",
			"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
			"config":    map[string]any{},
		})
		if err != nil {
			t.Fatal(err)
		}
		sess := srAny.(proxysdk.SessionResult).Session

		extPath := sessionTranscriptPath(sess.NativeSession.ID, wsDir, getenv)
		if err := os.MkdirAll(filepath.Dir(extPath), 0o700); err != nil {
			t.Fatal(err)
		}
		extData := `{"type":"user","timestamp":"2026-12-14T00:01:00Z","message":{"role":"user","content":"bg followup"}}` + "\n" +
			`{"type":"assistant","timestamp":"2026-12-14T00:01:01Z","message":{"id":"m-bg","content":[{"type":"text","text":"bg result"}]}}` + "\n"
		if err := os.WriteFile(extPath, []byte(extData), 0o600); err != nil {
			t.Fatal(err)
		}

		select {
		case inv := <-histCh:
			if inv.Reason != "native-history-changed" {
				t.Fatalf("unexpected history.changed reason: %+v", inv)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("CC-P1-2 violation: timed out waiting for history.changed notification")
		}

		repAny, err := dispatchSync(t, p, proxysdk.MethodSessionReplay, map[string]any{
			"sessionId": sess.ID, "streamId": sess.StreamID, "cursor": nil, "limit": 50,
		})
		if err != nil {
			t.Fatalf("session.replay: %v", err)
		}
		repRes := repAny.(proxysdk.SessionReplayResult)
		if len(repRes.Events) < 3 {
			t.Fatalf("expected external turn in session.replay, got %+v", repRes)
		}
	})
}

// CC-P1-3: pendingInterrupt barrier before next turn.start.
func TestCC_P1_3_PendingInterruptBarrierBeforeNextTurnStart(t *testing.T) {
	wrapper := makeStage2BWrapper(t, "STAGE2B_SLOW_INTERRUPT=1")
	wsDir := t.TempDir()

	type termEv struct {
		turnID     string
		method     string
		stopReason string
	}
	termCh := make(chan termEv, 8)
	p, err := NewProxy(ProxyOptions{
		BinaryPath: wrapper,
		DataDir:    t.TempDir(),
		Env:        os.Environ(),
		Emit: func(method string, params any) {
			if method != proxysdk.NotifyTurnCompleted && method != proxysdk.NotifyTurnFailed {
				return
			}
			tp, ok := params.(proxysdk.TurnNotificationParams)
			if !ok {
				return
			}
			reason := ""
			if cd, ok := tp.Data.(proxysdk.TurnCompletedData); ok {
				reason = cd.StopReason
			}
			termCh <- termEv{turnID: tp.TurnID, method: method, stopReason: reason}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	initTestProxy(t, p)

	srAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-int-barrier",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	sess := srAny.(proxysdk.SessionResult).Session

	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t1",
		"input":  []map[string]any{{"type": "text", "text": "slow-interrupt"}},
		"config": map[string]any{},
	}); err != nil {
		t.Fatalf("turn.start t1: %v", err)
	}

	// Start interrupt (takes ~150ms to settle) concurrently with next turn.start.
	intErrCh := make(chan error, 1)
	go func() {
		_, err := dispatchSync(t, p, proxysdk.MethodTurnInterrupt, map[string]any{
			"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t1",
		})
		intErrCh <- err
	}()

	time.Sleep(30 * time.Millisecond)

	startErrCh := make(chan error, 1)
	go func() {
		_, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t2",
			"input":  []map[string]any{{"type": "text", "text": "after-interrupt"}},
			"config": map[string]any{},
		})
		startErrCh <- err
	}()

	if err := <-intErrCh; err != nil {
		t.Fatalf("turn.interrupt failed: %v", err)
	}
	if err := <-startErrCh; err != nil {
		t.Fatalf("CC-P1-3 violation: next turn.start failed instead of waiting on pendingInterrupt barrier: %v", err)
	}

	var got []termEv
	for len(got) < 2 {
		select {
		case ev := <-termCh:
			got = append(got, ev)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for turn completions, got %+v", got)
		}
	}
	if got[0].turnID != "t1" || got[0].stopReason != "interrupted" {
		t.Fatalf("expected t1 interrupted first, got %+v", got)
	}
	if got[1].turnID != "t2" || got[1].method != proxysdk.NotifyTurnCompleted || got[1].stopReason != "completed" {
		t.Fatalf("CC-P1-3 violation: expected t2 completed after interrupt settlement, got %+v", got)
	}
}

// CC-P1-4: --add-dir CLI flags for localFile attachment parent directories.
func TestCC_P1_4_AddDirFlagsForLocalFileAttachments(t *testing.T) {
	wrapper := makeStage2BWrapper(t, "")
	wsDir := t.TempDir()
	attDirA := t.TempDir()
	attDirB := t.TempDir()
	fileA1 := filepath.Join(attDirA, "a1.txt")
	fileA2 := filepath.Join(attDirA, "a2.txt")
	fileB := filepath.Join(attDirB, "b.md")
	_ = os.WriteFile(fileA1, []byte("a1"), 0o600)
	_ = os.WriteFile(fileA2, []byte("a2"), 0o600)
	_ = os.WriteFile(fileB, []byte("b"), 0o600)

	contentCh := make(chan string, 4)
	p, err := NewProxy(ProxyOptions{
		BinaryPath: wrapper,
		DataDir:    t.TempDir(),
		Env:        os.Environ(),
		Emit: func(method string, params any) {
			if method != proxysdk.NotifyContentCompleted {
				return
			}
			if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
				if cd, ok := tp.Data.(proxysdk.ContentCompletedData); ok {
					contentCh <- cd.Content
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	initTestProxy(t, p)

	srAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-add-dir",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	sess := srAny.(proxysdk.SessionResult).Session

	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-dirs",
		"input": []map[string]any{
			{"type": "text", "text": "echo-cli-args"},
			{"type": "localFile", "path": fileA1},
			{"type": "localFile", "path": fileA2},
			{"type": "localFile", "path": fileB},
		},
		"config": map[string]any{},
	}); err != nil {
		t.Fatalf("turn.start: %v", err)
	}

	var argsJSON string
	select {
	case argsJSON = <-contentCh:
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for echoed CLI args")
	}
	var cliArgs []string
	if err := json.Unmarshal([]byte(argsJSON), &cliArgs); err != nil {
		t.Fatalf("unmarshal echoed args %q: %v", argsJSON, err)
	}
	addIdx := slices.Index(cliArgs, "--add-dir")
	if addIdx < 0 {
		t.Fatalf("CC-P1-4 violation: missing --add-dir flag in argv: %v", cliArgs)
	}
	var dirs []string
	for i := addIdx + 1; i < len(cliArgs); i++ {
		if strings.HasPrefix(cliArgs[i], "--") {
			break
		}
		dirs = append(dirs, cliArgs[i])
	}
	cleanA := filepath.Clean(attDirA)
	cleanB := filepath.Clean(attDirB)
	if !slices.Contains(dirs, cleanA) || !slices.Contains(dirs, cleanB) || len(dirs) != 2 {
		t.Fatalf("CC-P1-4 violation: expected deduplicated localFile parent dirs [%s, %s], got %v (full argv=%v)", cleanA, cleanB, dirs, cliArgs)
	}
}

// CC-P1-5: Sidechat MCP inheritance, resume createdOnDisk detection, and
// non-destructive sidechat.close (ProviderDataDeleted: false, JSONL retained).
func TestCC_P1_5_SidechatMCPInheritResumeAndCloseRetention(t *testing.T) {
	wrapper := makeStage2BWrapper(t, "")
	cfgDir := t.TempDir()
	wsDir := t.TempDir()
	getenv := func(k string) string {
		if k == "CLAUDE_CONFIG_DIR" {
			return cfgDir
		}
		return os.Getenv(k)
	}

	p, err := NewProxy(ProxyOptions{
		BinaryPath: wrapper,
		DataDir:    t.TempDir(),
		Env:        append(os.Environ(), "CLAUDE_CONFIG_DIR="+cfgDir),
		Getenv:     getenv,
		Emit:       func(string, any) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	initTestProxy(t, p)

	srAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "parent-sc",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
		"hostServices": []map[string]any{{
			"id":       "gian",
			"protocol": "mcp",
			"transport": map[string]any{
				"type":    "streamable-http",
				"url":     "http://127.0.0.1:8765/mcp",
				"headers": map[string]string{"Authorization": "Bearer secret"},
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	parent := srAny.(proxysdk.SessionResult).Session

	scAny, err := dispatchSync(t, p, proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": parent.ID,
		"parentStreamId":  parent.StreamID,
		"sidechatId":      "sc-p1-5",
	})
	if err != nil {
		t.Fatalf("sidechat.create: %v", err)
	}
	sc := scAny.(proxysdk.SidechatResult).Sidechat

	p.mu.Lock()
	scObj := p.sessions[sc.ID]
	if scObj == nil {
		p.mu.Unlock()
		t.Fatal("missing sidechat session")
	}
	if len(scObj.mcpServers) != 1 || scObj.mcpServers[0].Name != "gian" || scObj.mcpServers[0].URL != "http://127.0.0.1:8765/mcp" {
		p.mu.Unlock()
		t.Fatalf("CC-P1-5 violation: sidechat.create did not inherit parent mcpServers: %+v", scObj.mcpServers)
	}
	if scObj.createdOnDisk {
		p.mu.Unlock()
		t.Fatal("expected empty sidechat createdOnDisk=false")
	}
	scNativeID := scObj.nativeSessionID
	// Simulate detach (without permanent close) to test sidechat.resume.
	delete(p.sessions, sc.ID)
	p.mu.Unlock()

	// Resume when NO native JSONL exists yet -> createdOnDisk MUST be false and mcpServers inherited.
	if _, err := dispatchSync(t, p, proxysdk.MethodSidechatResume, map[string]any{
		"sidechatId":      sc.ID,
		"parentSessionId": parent.ID,
		"resumeRef":       sc.ResumeRef,
	}); err != nil {
		t.Fatalf("sidechat.resume (empty): %v", err)
	}
	p.mu.Lock()
	resumedEmpty := p.sessions[sc.ID]
	if resumedEmpty.createdOnDisk {
		p.mu.Unlock()
		t.Fatal("CC-P1-5 violation: sidechat.resume unconditionally set createdOnDisk=true with no native turns on disk")
	}
	if len(resumedEmpty.mcpServers) != 1 || resumedEmpty.mcpServers[0].Name != "gian" {
		p.mu.Unlock()
		t.Fatalf("CC-P1-5 violation: sidechat.resume did not inherit parent mcpServers: %+v", resumedEmpty.mcpServers)
	}
	delete(p.sessions, sc.ID)
	p.mu.Unlock()

	// Now write a native JSONL file with 1 turn -> sidechat.resume detects createdOnDisk=true.
	tp := sessionTranscriptPath(scNativeID, wsDir, getenv)
	if err := os.MkdirAll(filepath.Dir(tp), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tp, []byte(`{"type":"user","message":{"role":"user","content":"saved turn"}}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	res2Any, err := dispatchSync(t, p, proxysdk.MethodSidechatResume, map[string]any{
		"sidechatId":      sc.ID,
		"parentSessionId": parent.ID,
		"resumeRef":       sc.ResumeRef,
	})
	if err != nil {
		t.Fatalf("sidechat.resume (on-disk): %v", err)
	}
	res2 := res2Any.(proxysdk.SidechatResult).Sidechat
	p.mu.Lock()
	if !p.sessions[sc.ID].createdOnDisk {
		p.mu.Unlock()
		t.Fatal("expected createdOnDisk=true when native JSONL has replayable turns")
	}
	p.mu.Unlock()

	// sidechat.close MUST NOT unlink native JSONL and MUST report ProviderDataDeleted=false.
	closeAny, err := dispatchSync(t, p, proxysdk.MethodSidechatClose, map[string]any{
		"sidechatId": sc.ID,
		"streamId":   res2.StreamID,
		"resumeRef":  sc.ResumeRef,
	})
	if err != nil {
		t.Fatalf("sidechat.close: %v", err)
	}
	closeRes := closeAny.(proxysdk.SidechatCloseResult)
	if closeRes.ProviderDataDeleted {
		t.Fatalf("CC-P1-5 violation: expected ProviderDataDeleted=false, got true")
	}
	if _, err := os.Stat(tp); err != nil {
		t.Fatalf("CC-P1-5 violation: sidechat.close unlinked native JSONL transcript: %v", err)
	}
}

// CC-P1-6: DiscoverCapabilities priority (settings.availableModels > gateway
// cache > native probe > settings.model > claude-alias-* fallback), wrapper
// resolution, and SupportsEffort == false precedence.
func TestCC_P1_6_DiscoverCapabilitiesPriorityGatewayWrapperAndEffort(t *testing.T) {
	t.Run("settings_availableModels_prioritized_before_native_probe", func(t *testing.T) {
		wrapper := makeStage2BWrapper(t, "")
		cfgDir := t.TempDir()
		_ = os.WriteFile(filepath.Join(cfgDir, "settings.json"), []byte(`{
			"availableModels": ["custom-alpha", "custom-beta"],
			"model": "custom-extra"
		}`), 0o600)
		getenv := func(k string) string {
			if k == "CLAUDE_CONFIG_DIR" {
				return cfgDir
			}
			return os.Getenv(k)
		}
		caps := DiscoverCapabilities(context.Background(), wrapper, os.Environ(), getenv)
		if caps.BuiltinFallbackActive {
			t.Fatal("expected BuiltinFallbackActive=false")
		}
		ids := make([]string, len(caps.Models))
		for i, m := range caps.Models {
			ids[i] = m.ID
		}
		want := []string{"claude-default", "claude-settings-custom-alpha", "claude-settings-custom-beta", "claude-settings-custom-extra"}
		if !slices.Equal(ids, want) {
			t.Fatalf("CC-P1-6 violation: expected settings.availableModels IDs %v, got %v", want, ids)
		}
	})

	t.Run("gateway_models_cache_and_wrapper_resolution", func(t *testing.T) {
		cfgDir := t.TempDir()
		_ = os.MkdirAll(filepath.Join(cfgDir, "cache"), 0o700)
		_ = os.WriteFile(filepath.Join(cfgDir, "settings.json"), []byte(`{
			"model": "gw-fallback",
			"env": {
				"ANTHROPIC_BASE_URL": "https://gateway.example.test",
				"CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY": "1"
			}
		}`), 0o600)
		_ = os.WriteFile(filepath.Join(cfgDir, "cache", "gateway-models.json"), []byte(`{
			"baseUrl": "https://gateway.example.test",
			"models": [
				{"id": "gw-sonnet", "display_name": "Gateway Sonnet"},
				{"id": "gw-opus", "display_name": "Gateway Opus"}
			]
		}`), 0o600)

		// Wrapper script sets CLAUDE_CONFIG_DIR and ANTHROPIC_BASE_URL without env override.
		wrapper := makeStage2BWrapper(t, fmt.Sprintf("export CLAUDE_CONFIG_DIR=%q\nexport ANTHROPIC_BASE_URL='https://gateway.example.test'", cfgDir))
		getenv := func(k string) string {
			if k == "CLAUDE_CONFIG_DIR" {
				return ""
			}
			return os.Getenv(k)
		}
		caps := DiscoverCapabilities(context.Background(), wrapper, os.Environ(), getenv)
		ids := make([]string, len(caps.Models))
		for i, m := range caps.Models {
			ids[i] = m.ID
		}
		want := []string{"claude-default", "claude-gateway-gw-sonnet", "claude-gateway-gw-opus", "claude-settings-gw-fallback"}
		if !slices.Equal(ids, want) {
			t.Fatalf("CC-P1-6 violation: expected gateway+wrapper IDs %v, got %v", want, ids)
		}

		// Explicitly disabling gateway discovery fails closed and falls through to native probe.
		_ = os.WriteFile(filepath.Join(cfgDir, "settings.local.json"), []byte(`{
			"env": {
				"CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY": "0"
			}
		}`), 0o600)
		capsDisabled := DiscoverCapabilities(context.Background(), wrapper, os.Environ(), getenv)
		for _, m := range capsDisabled.Models {
			if strings.HasPrefix(m.ID, "claude-gateway-") {
				t.Fatalf("CC-P1-6 violation: gateway cache used despite explicit disable: %+v", capsDisabled.Models)
			}
		}
	})

	t.Run("native_supportsEffort_false_and_builtin_claude_alias_fallback", func(t *testing.T) {
		wrapper := makeStage2BWrapper(t, "")
		emptyCfg := t.TempDir()
		getenv := func(k string) string {
			if k == "CLAUDE_CONFIG_DIR" {
				return emptyCfg
			}
			return os.Getenv(k)
		}
		caps := DiscoverCapabilities(context.Background(), wrapper, os.Environ(), getenv)
		foundNoEffort := false
		for _, m := range caps.Models {
			if m.Model == "claude-haiku-no-effort" {
				foundNoEffort = true
				if len(m.SupportedEfforts) != 0 {
					t.Fatalf("CC-P1-6 violation: SupportsEffort=false must yield empty SupportedEfforts even when SupportedEffortLevels is non-empty, got %v", m.SupportedEfforts)
				}
			}
		}
		if !foundNoEffort {
			t.Fatalf("expected claude-haiku-no-effort in native models, got %+v", caps.Models)
		}

		// Non-existent binary + empty config -> built-in claude-alias-* fallback.
		fallback := DiscoverCapabilities(context.Background(), filepath.Join(t.TempDir(), "missing-claude"), os.Environ(), getenv)
		if !fallback.BuiltinFallbackActive {
			t.Fatal("expected BuiltinFallbackActive=true")
		}
		ids := make([]string, len(fallback.Models))
		for i, m := range fallback.Models {
			ids[i] = m.ID
		}
		want := []string{"claude-default", "claude-alias-opus", "claude-alias-sonnet", "claude-alias-haiku"}
		if !slices.Equal(ids, want) {
			t.Fatalf("CC-P1-6 violation: expected fallback IDs %v, got %v", want, ids)
		}
	})
}

// CC-P1-7: availableActions populated on session.create, session.get, and session.updated.
func TestCC_P1_7_AvailableActionsOnCreateGetAndUpdated(t *testing.T) {
	wrapper := makeStage2BWrapper(t, "")
	wsDir := t.TempDir()

	var (
		mu      sync.Mutex
		updates []proxysdk.SessionUpdatedData
		doneCh  = make(chan struct{}, 4)
	)
	p, err := NewProxy(ProxyOptions{
		BinaryPath: wrapper,
		DataDir:    t.TempDir(),
		Env:        os.Environ(),
		Emit: func(method string, params any) {
			switch method {
			case proxysdk.NotifySessionUpdated:
				if sp, ok := params.(proxysdk.SessionNotificationParams); ok {
					if d, ok := sp.Data.(proxysdk.SessionUpdatedData); ok {
						mu.Lock()
						updates = append(updates, d)
						mu.Unlock()
					}
				}
			case proxysdk.NotifyTurnCompleted:
				doneCh <- struct{}{}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	initTestProxy(t, p)

	srAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-actions",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	sess := srAny.(proxysdk.SessionResult).Session
	if !sess.AvailableActions["sidechat.create"].Enabled || sess.AvailableActions["session.fork"].Enabled || sess.AvailableActions["session.fork.atTurn"].Enabled {
		t.Fatalf("CC-P1-7 violation on session.create availableActions: %+v", sess.AvailableActions)
	}

	getAny, err := dispatchSync(t, p, proxysdk.MethodSessionGet, map[string]any{"sessionId": sess.ID})
	if err != nil {
		t.Fatal(err)
	}
	gotSess := getAny.(proxysdk.SessionResult).Session
	if len(gotSess.AvailableActions) != 3 || !gotSess.AvailableActions["sidechat.create"].Enabled || gotSess.AvailableActions["session.fork"].Enabled {
		t.Fatalf("CC-P1-7 violation on session.get availableActions: %+v", gotSess.AvailableActions)
	}

	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-act",
		"input":  []map[string]any{{"type": "text", "text": "hello"}},
		"config": map[string]any{},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-doneCh:
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for turn completion")
	}

	waitUntil(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, u := range updates {
			if u.State == "idle" && u.AvailableActions != nil {
				return true
			}
		}
		return false
	}, "idle session.updated with availableActions")

	mu.Lock()
	defer mu.Unlock()
	sawRunningDisabled := false
	sawIdleEnabled := false
	for _, u := range updates {
		if u.State == "running" && u.AvailableActions != nil &&
			!u.AvailableActions["sidechat.create"].Enabled && !u.AvailableActions["session.fork"].Enabled {
			sawRunningDisabled = true
		}
		if u.State == "idle" && u.AvailableActions != nil &&
			u.AvailableActions["sidechat.create"].Enabled &&
			u.AvailableActions["session.fork"].Enabled &&
			u.AvailableActions["session.fork.atTurn"].Enabled {
			sawIdleEnabled = true
		}
	}
	if !sawRunningDisabled || !sawIdleEnabled {
		t.Fatalf("CC-P1-7 violation: expected running(disabled) and idle(enabled) availableActions in session.updated, got %+v", updates)
	}
}

// CC-P1-8: /clear usage reset and /compact context invalidation + pre-compact suppression.
func TestCC_P1_8_ClearUsageResetAndCompactContextSuppression(t *testing.T) {
	wrapper := makeStage2BWrapper(t, "")
	wsDir := t.TempDir()

	type usageEv struct {
		scope  string // "session" or "turn"
		turnID string
		raw    string
		data   proxysdk.UsageUpdatedData
	}
	var (
		mu       sync.Mutex
		usages   []usageEv
		compDone = make(chan string, 4)
	)
	p, err := NewProxy(ProxyOptions{
		BinaryPath: wrapper,
		DataDir:    t.TempDir(),
		Env:        os.Environ(),
		Emit: func(method string, params any) {
			if method == proxysdk.NotifyTurnCompleted {
				if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
					compDone <- tp.TurnID
				}
				return
			}
			if method != proxysdk.NotifyUsageUpdated {
				return
			}
			switch envl := params.(type) {
			case proxysdk.SessionNotificationParams:
				if u, ok := envl.Data.(proxysdk.UsageUpdatedData); ok {
					raw, _ := json.Marshal(u)
					mu.Lock()
					usages = append(usages, usageEv{scope: "session", raw: string(raw), data: u})
					mu.Unlock()
				}
			case proxysdk.TurnNotificationParams:
				if u, ok := envl.Data.(proxysdk.UsageUpdatedData); ok {
					raw, _ := json.Marshal(u)
					mu.Lock()
					usages = append(usages, usageEv{scope: "turn", turnID: envl.TurnID, raw: string(raw), data: u})
					mu.Unlock()
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	initTestProxy(t, p)

	srAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-clear-compact",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	sess := srAny.(proxysdk.SessionResult).Session

	// 1. /clear emits session-scoped usage.updated with context:null + conversation:{mode:reset}.
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-clear",
		"input":  []map[string]any{{"type": "text", "text": "/clear"}},
		"config": map[string]any{},
	}); err != nil {
		t.Fatalf("/clear turn.start: %v", err)
	}
	waitUntil(t, 2*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(usages) >= 1
	}, "/clear usage.updated")

	mu.Lock()
	clearUsage := usages[0]
	usages = nil
	mu.Unlock()
	if clearUsage.scope != "session" || !strings.Contains(clearUsage.raw, `"context":null`) || !strings.Contains(clearUsage.raw, `"mode":"reset"`) {
		t.Fatalf("CC-P1-8 violation on /clear usage reset: got %+v", clearUsage)
	}

	// 2. /compact emits immediate turn usage.updated{context:null}, suppresses
	// pre-compact assistant context sample (180000), and preserves conversation delta.
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-compact",
		"input":  []map[string]any{{"type": "text", "text": "/compact keep summary"}},
		"config": map[string]any{},
	}); err != nil {
		t.Fatalf("/compact turn.start: %v", err)
	}
	for {
		select {
		case tid := <-compDone:
			if tid == "t-compact" {
				goto checkCompact
			}
		case <-time.After(4 * time.Second):
			t.Fatal("timed out waiting for /compact turn completion")
		}
	}

checkCompact:
	p.orderedSink.WaitPublished(sess.StreamID)
	mu.Lock()
	compactUsages := append([]usageEv(nil), usages...)
	mu.Unlock()

	if len(compactUsages) < 2 {
		t.Fatalf("CC-P1-8 violation: expected initial context:null plus conversation delta on /compact, got %+v", compactUsages)
	}
	if !strings.Contains(compactUsages[0].raw, `"context":null`) {
		t.Fatalf("CC-P1-8 violation: first /compact usage must invalidate context:null, got %s", compactUsages[0].raw)
	}
	sawDelta := false
	for _, u := range compactUsages {
		if u.data.Context != nil {
			t.Fatalf("CC-P1-8 violation: pre-compact context numerator was not suppressed during /compact: %+v", u)
		}
		if u.data.Conversation != nil && u.data.Conversation.Mode == "delta" {
			sawDelta = true
		}
	}
	if !sawDelta {
		t.Fatalf("CC-P1-8 violation: expected /compact conversation delta to be preserved, got %+v", compactUsages)
	}
}

// CC-P1-9: claude.task subagent activity, unknownClaudeEvent, auto classifier/
// circuit breaker notices, OnDetectedModel -> catalog.changed, and [1m] inferContextWindow.
func TestCC_P1_9_AgentTaskUnknownAutoDetectedModelAnd1MWindow(t *testing.T) {
	wrapper := makeStage2BWrapper(t, "")
	wsDir := t.TempDir()

	var (
		mu         sync.Mutex
		activities []proxysdk.ActivityUpdatedData
		usages     []proxysdk.UsageUpdatedData
		catChanges []proxysdk.InvalidationData
		doneCh     = make(chan struct{}, 4)
	)
	p, err := NewProxy(ProxyOptions{
		BinaryPath: wrapper,
		DataDir:    t.TempDir(),
		Env:        os.Environ(),
		Emit: func(method string, params any) {
			mu.Lock()
			defer mu.Unlock()
			switch method {
			case proxysdk.NotifyCatalogChanged:
				if pp, ok := params.(proxysdk.ProcessNotificationParams); ok {
					if inv, ok := pp.Data.(proxysdk.InvalidationData); ok {
						catChanges = append(catChanges, inv)
					}
				}
			case proxysdk.NotifyActivityUpdated:
				if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
					if ad, ok := tp.Data.(proxysdk.ActivityUpdatedData); ok {
						activities = append(activities, ad)
					}
				}
			case proxysdk.NotifyUsageUpdated:
				if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
					if u, ok := tp.Data.(proxysdk.UsageUpdatedData); ok {
						usages = append(usages, u)
					}
				}
			case proxysdk.NotifyTurnCompleted:
				doneCh <- struct{}{}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	initTestProxy(t, p)

	srAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-p1-9",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	sess := srAny.(proxysdk.SessionResult).Session

	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-rich",
		"input":  []map[string]any{{"type": "text", "text": "rich-events-1m"}},
		"config": map[string]any{},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-doneCh:
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for rich-events-1m completion")
	}
	p.orderedSink.WaitPublished(sess.StreamID)

	mu.Lock()
	gotActs := append([]proxysdk.ActivityUpdatedData(nil), activities...)
	gotUsages := append([]proxysdk.UsageUpdatedData(nil), usages...)
	gotCats := append([]proxysdk.InvalidationData(nil), catChanges...)
	mu.Unlock()

	// 1. OnDetectedModel -> catalog.changed (reason: default-model)
	if len(gotCats) != 1 || gotCats[0].Reason != "default-model" {
		t.Fatalf("CC-P1-9 violation: expected 1 catalog.changed(default-model), got %+v", gotCats)
	}

	// 2. claude.task agent lifecycle, unknownClaudeEvent (deduped once), auto notices.
	var agentRunning, agentDone, unknownCount, deniedNotice, breakerNotice int
	for _, a := range gotActs {
		switch a.Kind {
		case "agent":
			if a.ActivityID == "task-sub-1" && a.Status == "running" {
				agentRunning++
			}
			if a.ActivityID == "task-sub-1" && a.Status == "succeeded" {
				agentDone++
			}
		case "claude.future_event":
			unknownCount++
		case "notice":
			if data, ok := a.Presentation.Data.(map[string]any); ok {
				if data["code"] == "CLAUDE_AUTO_CLASSIFIER_DENIED" && a.Presentation.Tone == "warning" {
					deniedNotice++
				}
				if data["code"] == "CLAUDE_AUTO_CIRCUIT_BREAKER" && a.Presentation.Tone == "danger" {
					breakerNotice++
				}
			}
		default:
			t.Fatalf("unexpected activity kind (possible ignored event leak): %+v", a)
		}
	}
	if agentRunning != 1 || agentDone != 1 {
		t.Fatalf("CC-P1-9 violation: expected agent running=1 done=1, got running=%d done=%d (all=%+v)", agentRunning, agentDone, gotActs)
	}
	if unknownCount != 1 {
		t.Fatalf("CC-P1-9 violation: expected deduplicated unknownClaudeEvent count=1, got %d", unknownCount)
	}
	if deniedNotice != 1 || breakerNotice != 1 {
		t.Fatalf("CC-P1-9 violation: expected auto notices denied=1 breaker=1, got denied=%d breaker=%d", deniedNotice, breakerNotice)
	}

	// 3. [1m] inferContextWindow = 1,000,000
	saw1M := false
	for _, u := range gotUsages {
		if u.Context != nil && u.Context.Window != nil && *u.Context.Window == 1_000_000 {
			saw1M = true
		}
	}
	if !saw1M {
		t.Fatalf("CC-P1-9 violation: expected inferred 1,000,000 context window for [1m] model, got %+v", gotUsages)
	}
}

// CC-P1-10: session.close interrupts active turns cleanly instead of returning
// SESSION_BUSY, and closedAttaches provides idempotency + SESSION_CLOSED errors.
func TestCC_P1_10_SessionCloseInterruptsActiveTurnAndIsIdempotent(t *testing.T) {
	wrapper := makeStage2BWrapper(t, "")
	wsDir := t.TempDir()

	var (
		mu            sync.Mutex
		resolvedOut   string
		completedStop string
		reqCh         = make(chan struct{}, 2)
	)
	p, err := NewProxy(ProxyOptions{
		BinaryPath: wrapper,
		DataDir:    t.TempDir(),
		Env:        os.Environ(),
		Emit: func(method string, params any) {
			tp, ok := params.(proxysdk.TurnNotificationParams)
			if !ok {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			switch method {
			case proxysdk.NotifyInteractionRequested:
				select {
				case reqCh <- struct{}{}:
				default:
				}
			case proxysdk.NotifyInteractionResolved:
				if d, ok := tp.Data.(proxysdk.InteractionResolvedData); ok {
					resolvedOut = d.Outcome
				}
			case proxysdk.NotifyTurnCompleted:
				if d, ok := tp.Data.(proxysdk.TurnCompletedData); ok {
					completedStop = d.StopReason
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	initTestProxy(t, p)

	srAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-close-busy",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	sess := srAny.(proxysdk.SessionResult).Session

	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-busy",
		"input":  []map[string]any{{"type": "text", "text": "hang-with-perm"}},
		"config": map[string]any{},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reqCh:
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for permission request")
	}

	// Close while active turn + pending permission exist -> MUST succeed cleanly.
	closeAny, err := dispatchSync(t, p, proxysdk.MethodSessionClose, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID,
	})
	if err != nil {
		t.Fatalf("CC-P1-10 violation: session.close during active turn failed: %v", err)
	}
	if !closeAny.(proxysdk.OKResult).OK {
		t.Fatal("expected OK=true from session.close")
	}

	mu.Lock()
	gotResOut := resolvedOut
	gotStop := completedStop
	mu.Unlock()
	if gotResOut != "turn_ended" || gotStop != "cancelled" {
		t.Fatalf("CC-P1-10 violation: expected interaction.resolved(turn_ended) and turn.completed(cancelled), got outcome=%q stop=%q", gotResOut, gotStop)
	}

	// Idempotent repeat session.close with same streamId -> OK.
	if _, err := dispatchSync(t, p, proxysdk.MethodSessionClose, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID,
	}); err != nil {
		t.Fatalf("CC-P1-10 violation: idempotent session.close retry failed: %v", err)
	}

	// Closed session rejects session.get and mismatched streamId close with SESSION_CLOSED.
	if _, err := dispatchSync(t, p, proxysdk.MethodSessionGet, map[string]any{
		"sessionId": sess.ID,
	}); err == nil || !strings.Contains(err.Error(), "SESSION_CLOSED") {
		t.Fatalf("expected SESSION_CLOSED on session.get after close, got %v", err)
	}
	if _, err := dispatchSync(t, p, proxysdk.MethodSessionClose, map[string]any{
		"sessionId": sess.ID, "streamId": "different-stream",
	}); err == nil || !strings.Contains(err.Error(), "SESSION_CLOSED") {
		t.Fatalf("expected SESSION_CLOSED on session.close with different streamId, got %v", err)
	}
}

// CC-P1-11: enabledWhen config validation, interaction.respond values validation,
// and AskUserQuestion dismiss resolving as submitted/reject_once.
func TestCC_P1_11_EnabledWhenInteractionValuesAndAskUserDismiss(t *testing.T) {
	wrapper := makeStage2BWrapper(t, "")
	emptyCfg := t.TempDir()
	wsDir := t.TempDir()
	getenv := func(k string) string {
		if k == "CLAUDE_CONFIG_DIR" {
			return emptyCfg
		}
		return os.Getenv(k)
	}

	var (
		mu       sync.Mutex
		reqCh    = make(chan proxysdk.InteractionRequestedData, 4)
		resolved []proxysdk.InteractionResolvedData
		doneCh   = make(chan struct{}, 4)
	)
	p, err := NewProxy(ProxyOptions{
		BinaryPath: wrapper,
		DataDir:    t.TempDir(),
		Env:        append(os.Environ(), "CLAUDE_CONFIG_DIR="+emptyCfg),
		Getenv:     getenv,
		Emit: func(method string, params any) {
			tp, ok := params.(proxysdk.TurnNotificationParams)
			if !ok {
				return
			}
			switch method {
			case proxysdk.NotifyInteractionRequested:
				if d, ok := tp.Data.(proxysdk.InteractionRequestedData); ok {
					reqCh <- d
				}
			case proxysdk.NotifyInteractionResolved:
				if d, ok := tp.Data.(proxysdk.InteractionResolvedData); ok {
					mu.Lock()
					resolved = append(resolved, d)
					mu.Unlock()
				}
			case proxysdk.NotifyTurnCompleted:
				doneCh <- struct{}{}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	initTestProxy(t, p)

	catAny, err := dispatchSync(t, p, proxysdk.MethodCatalogList, nil)
	if err != nil {
		t.Fatal(err)
	}
	cat := catAny.(proxysdk.CatalogResult)

	// 1. enabledWhen: explicit effort on claude-native-claude-haiku-no-effort MUST fail.
	if _, err := dispatchSync(t, p, proxysdk.MethodCatalogResolve, map[string]any{
		"catalogRevision": cat.CatalogRevision,
		"sessionConfig":   map[string]any{},
		"turnConfig": map[string]any{
			"model":  "claude-native-claude-haiku-no-effort",
			"effort": "high",
		},
	}); err == nil || !strings.Contains(err.Error(), "CONFIG_VALUE_INVALID") {
		t.Fatalf("CC-P1-11 violation: expected CONFIG_VALUE_INVALID for effort on non-effort model, got %v", err)
	}

	// Omitting effort on non-effort model succeeds and omits effort from resolvedDefaults.
	resAny, err := dispatchSync(t, p, proxysdk.MethodCatalogResolve, map[string]any{
		"catalogRevision": cat.CatalogRevision,
		"sessionConfig":   map[string]any{},
		"turnConfig": map[string]any{
			"model": "claude-native-claude-haiku-no-effort",
		},
	})
	if err != nil {
		t.Fatalf("catalog.resolve without effort failed: %v", err)
	}
	if _, hasEffort := resAny.(proxysdk.CatalogResolveResult).ResolvedDefaults.TurnConfig["effort"]; hasEffort {
		t.Fatalf("CC-P1-11 violation: resolvedDefaults must omit disabled effort, got %+v", resAny.(proxysdk.CatalogResolveResult).ResolvedDefaults.TurnConfig)
	}

	srAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-p1-11",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	sess := srAny.(proxysdk.SessionResult).Session

	// turn.start also enforces enabledWhen.
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-bad-cfg",
		"input": []map[string]any{{"type": "text", "text": "hi"}},
		"config": map[string]any{
			"model":  "claude-native-claude-haiku-no-effort",
			"effort": "high",
		},
	}); err == nil || !strings.Contains(err.Error(), "CONFIG_VALUE_INVALID") {
		t.Fatalf("CC-P1-11 violation: expected turn.start enabledWhen rejection, got %v", err)
	}

	// 2. interaction.respond values validation + AskUserQuestion dismiss parity.
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-ask",
		"input":  []map[string]any{{"type": "text", "text": "ask-dismiss"}},
		"config": map[string]any{},
	}); err != nil {
		t.Fatal(err)
	}
	var askReq proxysdk.InteractionRequestedData
	select {
	case askReq = <-reqCh:
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for AskUserQuestion")
	}
	if len(askReq.Inputs) != 2 {
		t.Fatalf("expected 2 question inputs, got %+v", askReq.Inputs)
	}

	// Unadvertised input key -> INVALID_PARAMS.
	if _, err := dispatchSync(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-ask",
		"responseId": "r-bad-1", "interactionId": askReq.InteractionID, "actionId": "allow_once",
		"values": map[string]any{"bogus-key": "x"},
	}); err == nil {
		t.Fatal("CC-P1-11 violation: expected error for unadvertised interaction input key")
	}
	// Invalid single_select choice -> INVALID_PARAMS.
	if _, err := dispatchSync(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-ask",
		"responseId": "r-bad-2", "interactionId": askReq.InteractionID, "actionId": "allow_once",
		"values": map[string]any{askReq.Inputs[0].ID: "NotAChoice"},
	}); err == nil {
		t.Fatal("CC-P1-11 violation: expected error for invalid single_select choice")
	}
	// Invalid multi_select value -> INVALID_PARAMS.
	if _, err := dispatchSync(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-ask",
		"responseId": "r-bad-3", "interactionId": askReq.InteractionID, "actionId": "allow_once",
		"values": map[string]any{askReq.Inputs[1].ID: []string{"canary", "invalid-tag"}},
	}); err == nil {
		t.Fatal("CC-P1-11 violation: expected error for invalid multi_select choice")
	}
	// Non-object values -> INVALID_PARAMS.
	if _, err := dispatchSync(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-ask",
		"responseId": "r-bad-4", "interactionId": askReq.InteractionID, "actionId": "allow_once",
		"values": []string{"not-an-object"},
	}); err == nil {
		t.Fatal("CC-P1-11 violation: expected error for non-object values")
	}

	// Dismiss AskUserQuestion with reject_once -> MUST resolve as submitted / reject_once.
	if _, err := dispatchSync(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-ask",
		"responseId": "r-dismiss", "interactionId": askReq.InteractionID, "actionId": "reject_once",
		"values": map[string]any{},
	}); err != nil {
		t.Fatalf("AskUserQuestion dismiss failed: %v", err)
	}
	select {
	case <-doneCh:
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for t-ask completion")
	}

	mu.Lock()
	gotRes := append([]proxysdk.InteractionResolvedData(nil), resolved...)
	mu.Unlock()
	if len(gotRes) != 1 || gotRes[0].Outcome != "submitted" || gotRes[0].ActionID != "reject_once" {
		t.Fatalf("CC-P1-11 violation: expected AskUserQuestion dismiss to resolve as submitted/reject_once, got %+v", gotRes)
	}
}

func waitUntil(t *testing.T, timeout time.Duration, pred func() bool, desc string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if pred() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}
