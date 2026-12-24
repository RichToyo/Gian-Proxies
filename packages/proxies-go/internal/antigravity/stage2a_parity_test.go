package antigravity

import (
	"bufio"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestStage2A_AGY_P0_1_Qualification1530AndVersion(t *testing.T) {
	if PluginVersion != "0.8.1" {
		t.Fatalf("expected PluginVersion 0.8.1, got %q", PluginVersion)
	}
	const wantDigest = "7cd27f5a70f4ac8987f71f63bd46cea9be4eb02eb7782495dce665c7b37adc11"
	if Agy1530Digest != wantDigest {
		t.Fatalf("expected Agy1530Digest %q, got %q", wantDigest, Agy1530Digest)
	}
	if !DefaultIsolatedWorkerDigests[Agy1530Digest] {
		t.Fatal("expected Agy1530Digest to be in DefaultIsolatedWorkerDigests")
	}

	var found1530 *QualifiedBuild
	for i := range DefaultRelayQualifiedBuilds {
		b := &DefaultRelayQualifiedBuilds[i]
		if b.QualifiedOn == "" {
			t.Fatalf("qualified build %s missing QualifiedOn date", b.ArchiveVersion)
		}
		if b.ArchiveVersion == "1.5.30" {
			found1530 = b
		}
	}
	if found1530 == nil {
		t.Fatal("expected 1.5.30 entry in DefaultRelayQualifiedBuilds")
	}
	if found1530.ACPVersion != "1.5.30" || found1530.Platform != "darwin-arm64" || found1530.SHA256 != wantDigest || found1530.QualifiedOn != "2026-12-13" {
		t.Fatalf("unexpected 1.5.30 qualification entry: %+v", found1530)
	}

	// Verify initialize reports plugin.version == 0.8.1.
	fakeBin := makeFakeAgyScript(t)
	tc, exitCh := newTestHarness(t, fakeBin, 8)
	initRes := tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	plugin, _ := initRes["plugin"].(map[string]any)
	if plugin["version"] != "0.8.1" {
		t.Fatalf("expected initialize plugin.version 0.8.1, got %v", plugin["version"])
	}
	tc.call("2", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	<-exitCh
}

func TestStage2A_AGY_P1_2_ColdStartHydrationPartialMergeAndModelSwitch(t *testing.T) {
	t.Run("periodic_probe_hydrates_cold_start_options", func(t *testing.T) {
		fakeBin := makeFakeAgyScript(t)
		workspace := t.TempDir()
		cfgLog := filepath.Join(t.TempDir(), "cfg_writes.txt")
		tc, exitCh := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
			maxNative:             8,
			coldStartModelWait:    2 * time.Second,
			coldStartPollInterval: 35 * time.Millisecond,
			configRefreshTimeout:  500 * time.Millisecond,
			extraEnv: map[string]string{
				"FAKE_AGY_PROBE_HYDRATE_ON":     "2",
				"FAKE_AGY_RECORD_CONFIG_WRITES": cfgLog,
			},
		})
		tc.call("1", proxysdk.MethodInitialize, map[string]any{
			"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
			"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
		})
		res := tc.call("2", proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "s-probe-hydrate",
			"workspace": map[string]any{"cwd": workspace},
			"config":    map[string]any{},
		})
		sess := res["session"].(map[string]any)
		if sess["streamId"] == "" {
			t.Fatalf("expected hydrated session after periodic probe, got %v", sess)
		}
		rawLog, err := os.ReadFile(cfgLog)
		if err != nil {
			t.Fatalf("expected probe set_config_option writes: %v", err)
		}
		if strings.Count(string(rawLog), "mode=default") < 2 {
			t.Fatalf("expected >= 2 periodic mode probes, got:\n%s", string(rawLog))
		}
		tc.call("3", proxysdk.MethodShutdown, map[string]any{})
		_ = tc.inW.Close()
		<-exitCh
	})

	t.Run("partial_config_option_update_preserves_hydrated_model", func(t *testing.T) {
		fakeBin := makeFakeAgyScript(t)
		workspace := t.TempDir()
		dataDir := t.TempDir()
		synthHome := t.TempDir()
		p, err := NewProxy(ProxyOptions{
			BinaryPath: fakeBin,
			DataDir:    dataDir,
			OSUserHome: synthHome,
			Env:        append(os.Environ(), "HOME="+synthHome),
			Emit:       func(string, any) {},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		defer func() { _ = p.Close() }()

		_, err = p.handle(context.Background(), proxysdk.WireRequest{
			Method: proxysdk.MethodInitialize,
			Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
		})
		if err != nil {
			t.Fatalf("initialize: %v", err)
		}
		createRaw, _ := json.Marshal(map[string]any{
			"sessionId": "s-partial",
			"workspace": map[string]any{"cwd": workspace},
			"config":    map[string]any{},
		})
		res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: createRaw})
		if err != nil {
			t.Fatalf("session.create: %v", err)
		}
		natID := res.(proxysdk.SessionResult).Session.NativeSession.ID

		// Deliver a partial config_option_update with ONLY mode (omitting model).
		partialUpdate, _ := json.Marshal(map[string]any{
			"sessionUpdate": "config_option_update",
			"configOptions": []map[string]any{
				{
					"id": "mode", "name": "Mode", "category": "mode", "type": "select", "currentValue": "plan",
					"options": []map[string]any{
						{"value": "default", "name": "Default"},
						{"value": "plan", "name": "Plan"},
					},
				},
			},
		})
		p.onSessionUpdate((AgyLaunchProfile{}).Key(), ACPSessionNotification{
			SessionID: natID,
			Update:    partialUpdate,
		})

		p.mu.Lock()
		opts := append([]ACPConfigOption(nil), p.sessions["s-partial"].nativeOptions...)
		liveModeVals := advertisedModeValues([]ACPConfigOption{*p.liveMode})
		p.mu.Unlock()

		if !hasHydratedModelOption(opts) {
			t.Fatalf("partial config_option_update dropped hydrated model selector: %+v", opts)
		}
		// liveMode must not have been downgraded from 4 modes to 2 modes.
		if len(liveModeVals) < 3 {
			t.Fatalf("partial update downgraded p.liveMode to %v", liveModeVals)
		}
	})

	t.Run("turn_start_self_heal_and_model_switch_thinking_retranslation", func(t *testing.T) {
		fakeBin := makeFakeAgyScript(t)
		workspace := t.TempDir()

		// 1. Self-heal: cold-start omitted mode="auto" until probed on turn.start.
		tcHeal, exitHeal := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
			maxNative:             8,
			coldStartModeWait:     1 * time.Millisecond,
			coldStartPollInterval: 20 * time.Millisecond,
			configRefreshTimeout:  500 * time.Millisecond,
			extraEnv: map[string]string{
				"FAKE_AGY_MISSING_AUTO_UNTIL_PROBE": "1",
			},
		})
		tcHeal.call("1", proxysdk.MethodInitialize, map[string]any{
			"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
			"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
		})
		sHeal := tcHeal.call("2", proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "s-heal",
			"workspace": map[string]any{"cwd": workspace},
			"config":    map[string]any{},
		})["session"].(map[string]any)["streamId"].(string)
		tcHeal.call("3", proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "s-heal", "streamId": sHeal, "turnId": "t-auto",
			"input":  []map[string]any{{"type": "text", "text": "simple-ok"}},
			"config": map[string]any{"mode": "auto"},
		})
		for n := range tcHeal.notifCh {
			if n["method"] == proxysdk.NotifyTurnCompleted {
				break
			}
		}
		tcHeal.call("4", proxysdk.MethodShutdown, map[string]any{})
		_ = tcHeal.inW.Close()
		<-exitHeal

		// 2. Model-switch thinking re-translation: Gemini xhigh -> Claude high,
		// Claude -> Gemini xhigh, and invalid Gemini xhigh -> Claude xhigh rejected.
		t.Setenv("FAKE_AGY_MODEL_SWITCH_THINKING", "1")
		cfgLog := filepath.Join(t.TempDir(), "switch_writes.txt")
		tcSw, exitSw := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
			maxNative: 8,
			extraEnv: map[string]string{
				"FAKE_AGY_MODEL_SWITCH_THINKING": "1",
				"FAKE_AGY_RECORD_CONFIG_WRITES":  cfgLog,
			},
		})
		tcSw.call("1", proxysdk.MethodInitialize, map[string]any{
			"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
			"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
		})
		sSw := tcSw.call("2", proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "s-switch",
			"workspace": map[string]any{"cwd": workspace},
			"config":    map[string]any{},
		})["session"].(map[string]any)["streamId"].(string)

		// Gemini (xhigh) -> Claude (high) succeeds and writes model then thought_level=high.
		tcSw.call("3", proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "s-switch", "streamId": sSw, "turnId": "t-claude-high",
			"input":  []map[string]any{{"type": "text", "text": "simple-ok"}},
			"config": map[string]any{"model": "claude-sonnet-4", "thinking": "high"},
		})
		for n := range tcSw.notifCh {
			if n["method"] == proxysdk.NotifyTurnCompleted {
				break
			}
		}

		// Claude ([low,medium,high]) -> Gemini (xhigh) re-translates after model switch and succeeds!
		tcSw.call("4", proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "s-switch", "streamId": sSw, "turnId": "t-gemini-xhigh",
			"input":  []map[string]any{{"type": "text", "text": "simple-ok"}},
			"config": map[string]any{"model": "gemini-3-pro", "thinking": "xhigh"},
		})
		for n := range tcSw.notifCh {
			if n["method"] == proxysdk.NotifyTurnCompleted {
				break
			}
		}

		// Gemini -> Claude with unsupported xhigh must fail with CONFIG_VALUE_INVALID.
		if code := tcSw.callErrCode("5", proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "s-switch", "streamId": sSw, "turnId": "t-claude-xhigh-bad",
			"input":  []map[string]any{{"type": "text", "text": "simple-ok"}},
			"config": map[string]any{"model": "claude-sonnet-4", "thinking": "xhigh"},
		}); code != proxysdk.DomainConfigValueInvalid {
			t.Fatalf("expected CONFIG_VALUE_INVALID for Claude with xhigh, got %q", code)
		}

		rawWrites, _ := os.ReadFile(cfgLog)
		writesStr := string(rawWrites)
		if !strings.Contains(writesStr, "model=claude-sonnet-4\nthought_level=high") ||
			!strings.Contains(writesStr, "model=gemini-3-pro\nthought_level=xhigh") {
			t.Fatalf("unexpected model-switch config writes:\n%s", writesStr)
		}

		tcSw.call("6", proxysdk.MethodShutdown, map[string]any{})
		_ = tcSw.inW.Close()
		<-exitSw
	})
}

func TestStage2A_AGY_P1_3_SteerSupersessionAndRefusal(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	tc, exitCh := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
		maxNative:       8,
		steerAcceptWait: 2 * time.Second,
	})
	tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	streamID := tc.call("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-steer",
		"workspace": map[string]any{"cwd": workspace},
		"config":    map[string]any{},
	})["session"].(map[string]any)["streamId"].(string)

	// 1. Steer refusal must NOT kill the still-running initial turn.
	tc.call("3", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-steer", "streamId": streamID, "turnId": "t-refuse",
		"input":  []map[string]any{{"type": "text", "text": "steer-wait-finish"}},
		"config": map[string]any{},
	})
	time.Sleep(25 * time.Millisecond)
	if code := tc.callErrCode("4", proxysdk.MethodTurnSteer, map[string]any{
		"sessionId": "s-steer", "streamId": streamID, "turnId": "t-refuse",
		"input": []map[string]any{{"type": "text", "text": "steer-refuse"}},
	}); code == "" {
		t.Fatal("expected refused steer to return domain error")
	}

	var gotText string
	var gotCompleted, gotFailed bool
	deadline := time.After(3 * time.Second)
	for !gotCompleted && !gotFailed {
		select {
		case n := <-tc.notifCh:
			m := n["method"].(string)
			if m == proxysdk.NotifyContentDelta {
				if d, ok := n["params"].(map[string]any)["data"].(map[string]any)["delta"].(string); ok {
					gotText += d
				}
			}
			if m == proxysdk.NotifyTurnCompleted {
				gotCompleted = true
			}
			if m == proxysdk.NotifyTurnFailed {
				gotFailed = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for initial turn to complete after refused steer")
		}
	}
	if gotFailed || !gotCompleted || !strings.Contains(gotText, "initial-completed") {
		t.Fatalf("refused steer killed or corrupted active turn: completed=%v failed=%v text=%q", gotCompleted, gotFailed, gotText)
	}

	// 2. Double-steer cleanly supersedes prior prompts without prematurely ending the turn.
	tc.call("5", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-steer", "streamId": streamID, "turnId": "t-double",
		"input":  []map[string]any{{"type": "text", "text": "steer-wait-finish"}},
		"config": map[string]any{},
	})
	time.Sleep(25 * time.Millisecond)
	tc.call("6", proxysdk.MethodTurnSteer, map[string]any{
		"sessionId": "s-steer", "streamId": streamID, "turnId": "t-double",
		"input": []map[string]any{{"type": "text", "text": "steer-chain-1"}},
	})
	tc.call("7", proxysdk.MethodTurnSteer, map[string]any{
		"sessionId": "s-steer", "streamId": streamID, "turnId": "t-double",
		"input": []map[string]any{{"type": "text", "text": "steer-chain-2"}},
	})

	doubleText := ""
	completedCount := 0
	deadline2 := time.After(3 * time.Second)
	for completedCount == 0 {
		select {
		case n := <-tc.notifCh:
			m := n["method"].(string)
			if m == proxysdk.NotifyContentDelta {
				if d, ok := n["params"].(map[string]any)["data"].(map[string]any)["delta"].(string); ok {
					doubleText += d
				}
			}
			if m == proxysdk.NotifyTurnCompleted {
				completedCount++
			}
			if m == proxysdk.NotifyTurnFailed {
				t.Fatalf("double steer unexpectedly failed turn: %v", n)
			}
		case <-deadline2:
			t.Fatal("timed out waiting for double-steered turn to complete")
		}
	}
	if !strings.Contains(doubleText, "double-steered-ok") {
		t.Fatalf("double-steer terminated prematurely before final steer output, got text=%q", doubleText)
	}

	tc.call("8", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	<-exitCh
}

func TestStage2A_AGY_P1_4_ForceRecoverActiveTurn(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	tc, exitCh := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
		maxNative:     8,
		cancelTimeout: 300 * time.Millisecond,
	})
	tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	s1 := tc.call("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-recover",
		"workspace": map[string]any{"cwd": workspace},
		"config":    map[string]any{},
	})["session"].(map[string]any)
	stream1 := s1["streamId"].(string)
	native1 := s1["nativeSession"].(map[string]any)["id"].(string)

	// Start an active cancellable turn, then immediately Force recover (sameLiveNative).
	tc.call("3", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-recover", "streamId": stream1, "turnId": "t-active",
		"input":  []map[string]any{{"type": "text", "text": "cancel-me"}},
		"config": map[string]any{},
	})
	time.Sleep(25 * time.Millisecond)

	s2 := tc.call("4", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "s-recover",
		"workspace":     map[string]any{"cwd": workspace},
		"config":        map[string]any{},
		"nativeSession": map[string]any{"id": native1},
	})["session"].(map[string]any)
	stream2 := s2["streamId"].(string)
	if stream2 == "" || stream2 == stream1 {
		t.Fatalf("expected Force recover to produce a new streamId, old=%q new=%q", stream1, stream2)
	}

	// Verify an uncancellable active turn times out cleanly with retryable SESSION_BUSY.
	tc.call("5", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-recover", "streamId": stream2, "turnId": "t-stuck",
		"input":  []map[string]any{{"type": "text", "text": "uncancellable-turn"}},
		"config": map[string]any{},
	})
	time.Sleep(25 * time.Millisecond)
	if code := tc.callErrCode("6", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "s-recover",
		"workspace":     map[string]any{"cwd": workspace},
		"config":        map[string]any{},
		"nativeSession": map[string]any{"id": native1},
	}); code != proxysdk.DomainSessionBusy {
		t.Fatalf("expected SESSION_BUSY when Force recover cancel times out, got %q", code)
	}

	tc.call("7", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	<-exitCh
}

func TestStage2A_AGY_P1_5_SessionCloseCleanupAndIdleLaneStop(t *testing.T) {
	t.Run("interrupt_active_turn_and_cancel_pending_interaction_before_close", func(t *testing.T) {
		fakeBin := makeFakeAgyScript(t)
		workspace := t.TempDir()
		tc, exitCh := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
			maxNative:     8,
			cancelTimeout: 2 * time.Second,
		})
		tc.call("1", proxysdk.MethodInitialize, map[string]any{
			"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
			"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
		})
		streamID := tc.call("2", proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "s-close-active",
			"workspace": map[string]any{"cwd": workspace},
			"config":    map[string]any{},
		})["session"].(map[string]any)["streamId"].(string)

		tc.call("3", proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "s-close-active", "streamId": streamID, "turnId": "t-perm-close",
			"input":  []map[string]any{{"type": "text", "text": "perm-then-cancel"}},
			"config": map[string]any{},
		})

		// Wait for interaction.requested to arrive.
		deadline := time.After(3 * time.Second)
		for {
			select {
			case n := <-tc.notifCh:
				if n["method"] == proxysdk.NotifyInteractionRequested {
					goto gotPerm
				}
			case <-deadline:
				t.Fatal("timed out waiting for interaction.requested")
			}
		}
	gotPerm:
		// Call session.close while the turn & permission card are still open!
		tc.call("4", proxysdk.MethodSessionClose, map[string]any{
			"sessionId": "s-close-active",
			"streamId":  streamID,
		})

		// Both interaction.resolved (cancelled) and turn.completed (cancelled) MUST have been flushed!
		sawPermCancelled := false
		sawTurnCancelled := false
		drainDeadline := time.After(500 * time.Millisecond)
		for !(sawPermCancelled && sawTurnCancelled) {
			select {
			case n := <-tc.notifCh:
				m := n["method"].(string)
				data, _ := n["params"].(map[string]any)["data"].(map[string]any)
				if m == proxysdk.NotifyInteractionResolved && data["outcome"] == "cancelled" {
					sawPermCancelled = true
				}
				if m == proxysdk.NotifyTurnCompleted && data["stopReason"] == "cancelled" {
					sawTurnCancelled = true
				}
			case <-drainDeadline:
				t.Fatalf("expected interaction.resolved(cancelled) and turn.completed(cancelled) on session.close; perm=%v turn=%v", sawPermCancelled, sawTurnCancelled)
			}
		}

		tc.call("5", proxysdk.MethodShutdown, map[string]any{})
		_ = tc.inW.Close()
		<-exitCh
	})

	t.Run("stops_idle_lane_process_when_last_session_closes", func(t *testing.T) {
		fakeBin := makeFakeAgyScript(t)
		workspace := t.TempDir()
		dataDir := t.TempDir()
		synthHome := t.TempDir()
		p, err := NewProxy(ProxyOptions{
			BinaryPath:    fakeBin,
			DataDir:       dataDir,
			OSUserHome:    synthHome,
			Qualification: makeQualificationForBinary(t, fakeBin, false, false),
			Env:           append(os.Environ(), "HOME="+synthHome),
			Emit:          func(string, any) {},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		defer func() { _ = p.Close() }()

		_, err = p.handle(context.Background(), proxysdk.WireRequest{
			Method: proxysdk.MethodInitialize,
			Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
		})
		if err != nil {
			t.Fatalf("initialize: %v", err)
		}

		// Create one session on plain lane and one on a dedicated sandbox lane.
		plainReq, _ := json.Marshal(map[string]any{
			"sessionId": "s-plain",
			"workspace": map[string]any{"cwd": workspace},
			"config":    map[string]any{},
		})
		plainRes, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: plainReq})
		if err != nil {
			t.Fatalf("create plain: %v", err)
		}
		plainStream := plainRes.(proxysdk.SessionResult).Session.StreamID

		laneCfg := map[string]any{"agy_terminal_sandbox": "on"}
		laneReq, _ := json.Marshal(map[string]any{
			"sessionId": "s-sandbox",
			"workspace": map[string]any{"cwd": workspace},
			"config":    laneCfg,
		})
		laneRes, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: laneReq})
		if err != nil {
			t.Fatalf("create sandbox lane: %v", err)
		}
		laneStream := laneRes.(proxysdk.SessionResult).Session.StreamID
		sandboxKey := BuildLaunchProfile(laneCfg, false).Key()

		p.mu.Lock()
		sandboxClient := p.lanes[sandboxKey]
		p.mu.Unlock()
		if sandboxClient == nil || sandboxClient.RunningGeneration() == 0 {
			t.Fatal("expected dedicated sandbox lane agy process to be running")
		}

		// Close sandbox session -> sandbox lane process must stop, while plain lane stays running!
		closeSandbox, _ := json.Marshal(map[string]any{"sessionId": "s-sandbox", "streamId": laneStream})
		if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionClose, Params: closeSandbox}); err != nil {
			t.Fatalf("close sandbox: %v", err)
		}
		if sandboxClient.RunningGeneration() != 0 {
			t.Fatalf("expected idle sandbox lane process to stop after last session closed, gen=%d", sandboxClient.RunningGeneration())
		}
		if p.plainClient.RunningGeneration() == 0 {
			t.Fatal("plain lane still has live session s-plain and must stay running")
		}

		// Close plain session -> plain lane also stops cleanly when idle.
		closePlain, _ := json.Marshal(map[string]any{"sessionId": "s-plain", "streamId": plainStream})
		if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionClose, Params: closePlain}); err != nil {
			t.Fatalf("close plain: %v", err)
		}
		if p.plainClient.RunningGeneration() != 0 {
			t.Fatalf("expected idle plain lane process to stop after last session closed, gen=%d", p.plainClient.RunningGeneration())
		}
	})
}

func TestStage2A_AGY_P1_6_RelayHardeningPathsAliasesNonIsolatedAndCaps(t *testing.T) {
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req["method"] {
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req["id"],
				"result": map[string]any{"tools": []map[string]any{
					{"name": "gian_send"},
					{"name": "very_long_gian_tool_name_exceeding_sixty_four_characters_total_xyz"},
				}},
			})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req["id"],
				"result": map[string]any{"content": []map[string]any{{"type": "text", "text": "ok"}}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req["id"],
				"result": map[string]any{"ok": true},
			})
		}
	}))
	defer upstreamSrv.Close()

	// 1. Long $TMPDIR must NOT cause sun_path overflow: relay falls back to /tmp.
	longTmp := filepath.Join(t.TempDir(), strings.Repeat("long-tmpdir-segment-", 6))
	if err := os.MkdirAll(longTmp, 0o700); err != nil {
		t.Fatalf("mkdir longTmp: %v", err)
	}
	t.Setenv("TMPDIR", longTmp)
	relayLong, err := NewStdioMCPRelay("gian", makeRelaySvc(upstreamSrv.URL+"/internal/mcp", testValidMCPBearer), nil)
	if err != nil {
		t.Fatalf("NewStdioMCPRelay failed under long TMPDIR: %v", err)
	}
	defer func() { _ = relayLong.Close() }()
	if len(relayLong.sockPath) >= 100 {
		t.Fatalf("relay sockPath too long for macOS sun_path: len=%d path=%q", len(relayLong.sockPath), relayLong.sockPath)
	}

	// 2. Scoped relay records BOTH alias and mcp_<cacheName>_<alias> in ListsTool.
	scopedRelay, err := NewStdioMCPRelay("gian", makeRelaySvc(upstreamSrv.URL+"/internal/mcp", testValidMCPBearer), func(context.Context, string, string, any) bool {
		return true
	})
	if err != nil {
		t.Fatalf("NewStdioMCPRelay scoped: %v", err)
	}
	defer func() { _ = scopedRelay.Close() }()
	connScoped, err := net.Dial("unix", scopedRelay.sockPath)
	if err != nil {
		t.Fatalf("dial scoped: %v", err)
	}
	defer connScoped.Close()
	_, _ = connScoped.Write([]byte(scopedRelay.proof + "\n"))
	_, _ = connScoped.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}` + "\n"))
	brScoped := bufio.NewReader(connScoped)
	listLine, err := brScoped.ReadString('\n')
	if err != nil {
		t.Fatalf("read scoped tools/list: %v", err)
	}
	if !scopedRelay.ListsTool("mcp_gian_gian_send") {
		t.Fatalf("expected alias mcp_gian_gian_send in ListsTool, list=%s", listLine)
	}
	cacheFull := "mcp_" + scopedRelay.cacheName + "_mcp_gian_gian_send"
	if !scopedRelay.ListsTool(cacheFull) {
		t.Fatalf("expected cacheName-prefixed %q in ListsTool for bot auto-allow", cacheFull)
	}

	// 3. Branch() on non-isolated relay allocates distinct serverName and enforces 4-socket cap!
	br1, err := relayLong.Branch(nil)
	if err != nil {
		t.Fatalf("Branch 1: %v", err)
	}
	defer func() { _ = br1.Close() }()
	br2, err := relayLong.Branch(nil)
	if err != nil {
		t.Fatalf("Branch 2: %v", err)
	}
	defer func() { _ = br2.Close() }()
	if br1.serverName == relayLong.serverName || br2.serverName == relayLong.serverName || br1.serverName == br2.serverName {
		t.Fatalf("expected distinct branch serverNames: parent=%q br1=%q br2=%q", relayLong.serverName, br1.serverName, br2.serverName)
	}
	// Scoped parent must reject Branch(nil).
	if _, err := scopedRelay.Branch(nil); err == nil {
		t.Fatal("expected scoped relay to reject Branch(nil)")
	}

	// 4-socket cap: open 4 authenticated connections, verify 5th is rejected/closed immediately!
	conns := make([]net.Conn, 0, 4)
	for i := 0; i < 4; i++ {
		c, err := net.Dial("unix", br1.sockPath)
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		_, _ = c.Write([]byte(br1.proof + "\n"))
		conns = append(conns, c)
	}
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	// Wait briefly until all 4 are registered in br1.conns.
	deadlineCap := time.Now().Add(time.Second)
	for time.Now().Before(deadlineCap) {
		br1.mu.Lock()
		n := len(br1.conns)
		br1.mu.Unlock()
		if n == 4 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	c5, err := net.Dial("unix", br1.sockPath)
	if err == nil {
		defer c5.Close()
		_, _ = c5.Write([]byte(br1.proof + "\n"))
		_, _ = c5.Write([]byte(`{"jsonrpc":"2.0","id":9,"method":"ping","params":{}}` + "\n"))
		_ = c5.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		buf := make([]byte, 16)
		if n, rerr := c5.Read(buf); rerr == nil && n > 0 {
			t.Fatalf("expected 5th connection over 4-socket cap to be closed, read %q", string(buf[:n]))
		}
	}

	// 4. Non-isolated 1.5.24 build (mcpCapabilities.http: false) does NOT enforce _meta conversation_id!
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()
	sum, err := BinarySHA256(fakeBin)
	if err != nil {
		t.Fatalf("BinarySHA256: %v", err)
	}
	qual1524 := &QualificationConfig{
		RelayBuilds: []QualifiedBuild{{
			ArchiveVersion: "1.5.24",
			ACPVersion:     "1.5.24",
			Platform:       "darwin-arm64",
			SHA256:         sum,
		}},
		AllowAnyPlatformTest: true,
	}
	p1524, err := NewProxy(ProxyOptions{
		BinaryPath:    fakeBin,
		DataDir:       dataDir,
		OSUserHome:    synthHome,
		Qualification: qual1524,
		Env:           append(os.Environ(), "HOME="+synthHome, "FAKE_AGY_ACP_VERSION=1.5.24", "FAKE_AGY_MCP_HTTP=0"),
		Emit:          func(string, any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy 1.5.24: %v", err)
	}
	defer func() { _ = p1524.Close() }()

	_, err = p1524.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})
	if err != nil {
		t.Fatalf("init 1.5.24: %v", err)
	}
	create1524, _ := json.Marshal(map[string]any{
		"sessionId":    "s-1524",
		"workspace":    map[string]any{"cwd": workspace},
		"config":       map[string]any{},
		"hostServices": makeRelaySvc(upstreamSrv.URL+"/internal/mcp", testValidMCPBearer),
	})
	if _, err := p1524.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: create1524}); err != nil {
		t.Fatalf("create 1.5.24: %v", err)
	}
	p1524.mu.Lock()
	r1524 := p1524.sessions["s-1524"].relay
	p1524.mu.Unlock()
	if r1524 == nil {
		t.Fatal("expected stdio relay on qualified 1.5.24 build")
	}
	c1524, err := net.Dial("unix", r1524.sockPath)
	if err != nil {
		t.Fatalf("dial 1.5.24 relay: %v", err)
	}
	defer c1524.Close()
	_, _ = c1524.Write([]byte(r1524.proof + "\n"))
	br1524 := bufio.NewReader(c1524)
	_, _ = c1524.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}` + "\n"))
	_, _ = br1524.ReadString('\n')
	// tools/call WITHOUT _meta conversation_id MUST succeed on non-isolated 1.5.24!
	_, _ = c1524.Write([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"gian_send","arguments":{}}}` + "\n"))
	callReply, err := br1524.ReadString('\n')
	if err != nil || strings.Contains(callReply, `"error"`) {
		t.Fatalf("expected non-isolated 1.5.24 tools/call without _meta conversation_id to succeed, err=%v reply=%s", err, callReply)
	}
}

func TestStage2A_AGY_P1_8_UTF8DiffWorkspaceTitleActivityPlanAndTurnFailed(t *testing.T) {
	t.Run("utf8_safe_diff_truncation", func(t *testing.T) {
		// Multi-byte UTF-8 (3-byte BMP + 4-byte astral) using non-Han escape sequences.
		line := strings.Repeat("\u20ac\u2603\U0001f680", 400) + "\n"
		huge := strings.Repeat(line, (proxysdk.MaxDiffUTF8Bytes/len(line))+4)
		diffStr, trunc := RenderUnifiedDiff("notes.txt", "", huge)
		if !trunc {
			t.Fatal("expected oversized UTF-8 diff to be truncated")
		}
		if len(diffStr) > proxysdk.MaxDiffUTF8Bytes {
			t.Fatalf("diff exceeded MaxDiffUTF8Bytes: %d > %d", len(diffStr), proxysdk.MaxDiffUTF8Bytes)
		}
		if !utf8.ValidString(diffStr) {
			t.Fatal("RenderUnifiedDiff produced invalid UTF-8 by splitting a multi-byte rune")
		}
	})

	t.Run("workspace_title_rewriting_eliminates_traversal_leaks", func(t *testing.T) {
		base := t.TempDir()
		procDir := filepath.Join(base, "data", "plugin", "agy-cwd")
		wsDir := filepath.Join(base, "users", "me", "project")
		insideFile := filepath.Join(wsDir, "src", "main.go")
		outsideFile := filepath.Join(base, "other", "secret.txt")
		relInside, err := filepath.Rel(procDir, insideFile)
		if err != nil {
			t.Fatalf("rel inside: %v", err)
		}
		relOutside, err := filepath.Rel(procDir, outsideFile)
		if err != nil {
			t.Fatalf("rel outside: %v", err)
		}
		gotInside := workspaceTitle("File "+relInside, []string{insideFile}, wsDir, procDir)
		if strings.Contains(gotInside, "..") || gotInside != "File "+filepath.Join("src", "main.go") {
			t.Fatalf("expected workspace-relative title without traversal, got %q", gotInside)
		}
		gotOutside := workspaceTitle("File "+relOutside, []string{outsideFile}, wsDir, procDir)
		if strings.Contains(gotOutside, "..") || gotOutside != "File "+outsideFile {
			t.Fatalf("expected clean absolute path for outside file, got %q", gotOutside)
		}
	})

	t.Run("activity_plan_history_and_turn_failed_error_state", func(t *testing.T) {
		fakeBin := makeFakeAgyScript(t)
		workspace := t.TempDir()
		dataDir := t.TempDir()
		synthHome := t.TempDir()

		var (
			evMu   sync.Mutex
			events []map[string]any
		)
		p, err := NewProxy(ProxyOptions{
			BinaryPath: fakeBin,
			DataDir:    dataDir,
			OSUserHome: synthHome,
			Env:        append(os.Environ(), "HOME="+synthHome),
			Emit: func(method string, params any) {
				b, _ := json.Marshal(params)
				var m map[string]any
				_ = json.Unmarshal(b, &m)
				evMu.Lock()
				events = append(events, map[string]any{"method": method, "params": m})
				evMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		defer func() { _ = p.Close() }()

		_, err = p.handle(context.Background(), proxysdk.WireRequest{
			Method: proxysdk.MethodInitialize,
			Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
		})
		if err != nil {
			t.Fatalf("init: %v", err)
		}
		createRaw, _ := json.Marshal(map[string]any{
			"sessionId": "s-events",
			"workspace": map[string]any{"cwd": workspace},
			"config":    map[string]any{},
		})
		res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: createRaw})
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		sRes := res.(proxysdk.SessionResult).Session
		natID := sRes.NativeSession.ID
		laneKey := (AgyLaunchProfile{}).Key()

		// Attach a live turn to test onSessionUpdate projections directly.
		p.mu.Lock()
		sess := p.sessions["s-events"]
		at := &agyActiveTurn{
			turnID:           "t-ev",
			sourceTurnID:     "t-ev",
			contentOpen:      map[string]string{},
			contentText:      map[string]string{},
			activityOpen:     map[string]string{},
			activities:       map[string]*agyToolActivity{},
			toolDiffs:        map[string][]toolDiffItem{},
			toolTitles:       map[string]string{},
			toolKinds:        map[string]string{},
			perms:            map[string]*agyPendingPerm{},
			supersedeWaiters: map[int64]chan struct{}{},
			terminatingCh:    make(chan struct{}),
			done:             make(chan struct{}),
		}
		sess.activeTurn = at
		sess.state = "running"
		p.mu.Unlock()

		targetFile := filepath.Join(workspace, "app.go")
		relFromAgy, _ := filepath.Rel(p.agyCWD, targetFile)

		sendUpd := func(u map[string]any) {
			raw, _ := json.Marshal(u)
			p.onSessionUpdate(laneKey, ACPSessionNotification{SessionID: natID, Update: raw})
		}

		// 1. Initial tool_call with traversal title, locations, and summary content.
		sendUpd(map[string]any{
			"sessionUpdate": "tool_call",
			"toolCallId":    "tc-sticky",
			"title":         "Edit " + relFromAgy,
			"kind":          "edit",
			"status":        "in_progress",
			"locations":     []map[string]any{{"path": targetFile}},
			"content":       []map[string]any{{"type": "content", "content": map[string]any{"type": "text", "text": "initial summary"}}},
		})
		// 2. Follow-up failed update without locations or content -> preserves title, locations, summary.
		sendUpd(map[string]any{
			"sessionUpdate": "tool_call_update",
			"toolCallId":    "tc-sticky",
			"status":        "failed",
		})
		// 3. Bare completed update at end_turn -> MUST remain "failed" (sticky-fail)!
		sendUpd(map[string]any{
			"sessionUpdate": "tool_call_update",
			"toolCallId":    "tc-sticky",
			"status":        "completed",
		})
		// 4. plan_update (items + markdown) and plan_removed.
		sendUpd(map[string]any{
			"sessionUpdate": "plan_update",
			"plan": map[string]any{
				"id":      "p1",
				"type":    "items",
				"entries": []map[string]any{{"content": "Step A", "status": "in_progress"}},
			},
		})
		sendUpd(map[string]any{
			"sessionUpdate": "plan_update",
			"plan": map[string]any{
				"id":      "p2",
				"type":    "markdown",
				"content": "Review all diffs",
			},
		})
		sendUpd(map[string]any{
			"sessionUpdate": "plan_removed",
			"id":            "p1",
		})

		// 5. Fail the turn and verify session.get reports state == "error" (NOT "idle")!
		p.finishTurnFailed(sess, at, proxysdk.RuntimeErrorData{
			DomainCode: proxysdk.DomainRuntimeError,
			Message:    "boom",
		})

		getRaw, _ := json.Marshal(map[string]any{"sessionId": "s-events"})
		gotSessRes, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionGet, Params: getRaw})
		if err != nil {
			t.Fatalf("session.get: %v", err)
		}
		gotSess := gotSessRes.(proxysdk.SessionResult).Session
		if gotSess.State != "error" {
			t.Fatalf("expected session state 'error' after turn.failed, got %q", gotSess.State)
		}
		if gotSess.LastError == nil || *gotSess.LastError != "boom" {
			t.Fatalf("expected lastError 'boom' after turn.failed, got %v", gotSess.LastError)
		}

		evMu.Lock()
		evsCopy := append([]map[string]any(nil), events...)
		evMu.Unlock()

		var actUpdates []map[string]any
		var planUpdates []map[string]any
		for _, ev := range evsCopy {
			data, _ := ev["params"].(map[string]any)["data"].(map[string]any)
			switch ev["method"] {
			case proxysdk.NotifyActivityUpdated:
				actUpdates = append(actUpdates, data)
			case proxysdk.NotifyPlanUpdated:
				planUpdates = append(planUpdates, data)
			}
		}
		if len(actUpdates) != 3 {
			t.Fatalf("expected 3 activity.updated events, got %d: %v", len(actUpdates), actUpdates)
		}
		for i, a := range actUpdates {
			if a["kind"] != "tool" {
				t.Fatalf("activity[%d] expected kind='tool', got %v", i, a["kind"])
			}
			if a["title"] != "Edit app.go" {
				t.Fatalf("activity[%d] expected rewritten workspace title 'Edit app.go', got %v", i, a["title"])
			}
			if a["summary"] != "initial summary" {
				t.Fatalf("activity[%d] expected preserved summary 'initial summary', got %v", i, a["summary"])
			}
			det, _ := a["details"].(map[string]any)
			if det == nil || det["locations"] == nil {
				t.Fatalf("activity[%d] lost locations in details: %v", i, det)
			}
		}
		if actUpdates[2]["status"] != "failed" {
			t.Fatalf("expected sticky-fail status 'failed' on bare completed update, got %v", actUpdates[2]["status"])
		}
		if len(planUpdates) != 3 {
			t.Fatalf("expected 3 plan.updated events (items, markdown, removed), got %d: %v", len(planUpdates), planUpdates)
		}
		if planUpdates[2]["title"] != "" {
			t.Fatalf("expected plan_removed to emit empty title, got %v", planUpdates[2])
		}
		if steps, ok := planUpdates[2]["steps"].([]any); !ok || len(steps) != 0 {
			t.Fatalf("expected plan_removed to emit empty steps slice, got %v", planUpdates[2]["steps"])
		}

		// 6. Verify historyCollector coalesces consecutive user_message_chunk updates into ONE turn.
		hc := &historyCollector{
			sessionID:      "s-hc",
			replayStreamID: "rs-1",
			cwd:            workspace,
			processCWD:     p.agyCWD,
		}
		hc.recordUpdate(map[string]any{"sessionUpdate": "user_message_chunk", "content": map[string]any{"type": "text", "text": "hello "}})
		hc.recordUpdate(map[string]any{"sessionUpdate": "user_message_chunk", "content": map[string]any{"type": "text", "text": "world"}})
		hc.recordUpdate(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "hi!"}})
		hcEvs := hc.finish()
		turnStarts := 0
		inputText := ""
		for _, e := range hcEvs {
			if e.Method == proxysdk.NotifyTurnStarted {
				turnStarts++
			}
			if e.Method == proxysdk.NotifyInputRecorded {
				if d, ok := e.Data.(proxysdk.InputRecordedData); ok && len(d.Input) > 0 {
					inputText = d.Input[0].Text
				}
			}
		}
		if turnStarts != 1 || inputText != "hello world" {
			t.Fatalf("expected consecutive user_message_chunk updates to coalesce into 1 turn ('hello world'), got turns=%d text=%q", turnStarts, inputText)
		}
	})
}
