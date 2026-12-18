package grok

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestStage2B_GROK_P1_3_NoFabricatedModelConfigOptionsAndIdleUpdates(t *testing.T) {
	workDir := t.TempDir()
	grokHome := t.TempDir()
	bin := makeFakeGrokWrapper(t, "")

	var (
		mu             sync.Mutex
		sessionUpdates []proxysdk.SessionUpdatedData
		catalogChanges []proxysdk.InvalidationData
	)
	p, err := NewProxy(ProxyOptions{
		BinaryPath: bin,
		DataDir:    t.TempDir(),
		Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
			"HOME":                 proxysdk.StrPtr(workDir),
			"GROK_HOME":            proxysdk.StrPtr(grokHome),
			proxysdk.AgentHomeEnv:  proxysdk.StrPtr(grokHome),
			proxysdk.RuntimeBinEnv: proxysdk.StrPtr(bin),
		}),
		Getenv: func(k string) string {
			if k == "GROK_HOME" || k == proxysdk.AgentHomeEnv {
				return grokHome
			}
			if k == "HOME" {
				return workDir
			}
			return os.Getenv(k)
		},
		Emit: func(method string, params any) {
			raw, _ := json.Marshal(params)
			switch method {
			case proxysdk.NotifySessionUpdated:
				var env struct {
					Data proxysdk.SessionUpdatedData `json:"data"`
				}
				if json.Unmarshal(raw, &env) == nil {
					mu.Lock()
					sessionUpdates = append(sessionUpdates, env.Data)
					mu.Unlock()
				}
			case proxysdk.NotifyCatalogChanged:
				var env struct {
					Data proxysdk.InvalidationData `json:"data"`
				}
				if json.Unmarshal(raw, &env) == nil {
					mu.Lock()
					catalogChanges = append(catalogChanges, env.Data)
					mu.Unlock()
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	if _, err := dispatchGrok(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	// 1. Before any session or model discovery, catalog.list MUST NOT fabricate "grok-4".
	catRaw, err := dispatchGrok(t, p, proxysdk.MethodCatalogList, nil, nil)
	if err != nil {
		t.Fatalf("catalog.list: %v", err)
	}
	var catRes proxysdk.CatalogResult
	_ = json.Unmarshal(catRaw, &catRes)
	if strings.Contains(string(catRaw), "grok-4") {
		t.Fatalf("GROK-P1-3 violation: pre-session catalog fabricated grok-4: %s", string(catRaw))
	}
	if catRes.SpecialCatalogs == nil || catRes.SpecialCatalogs.Model != "" || catRes.SpecialCatalogs.ApprovalMode != "permission_mode" {
		t.Fatalf("expected schema-valid catalog without model before discovery, got %+v", catRes.SpecialCatalogs)
	}

	// 2. Create session and verify ACP configOptions projection and idle update processing.
	sessRaw, err := dispatchGrok(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-cfg-opts",
		"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":    map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	var sessRes proxysdk.SessionResult
	_ = json.Unmarshal(sessRaw, &sessRes)
	if len(sessRes.Session.TurnConfigOptions) == 0 || sessRes.Session.TurnConfigRevision == "" {
		t.Fatalf("expected turnConfigOptions populated on session.create, got %+v", sessRes.Session)
	}

	// 3. Inject config_option_update OUTSIDE any active turn (session is idle).
	p.mu.Lock()
	sObj := p.sessions["s-cfg-opts"]
	owner := sObj.client
	nativeID := sObj.nativeSessionID
	p.mu.Unlock()

	cfgUpdateRaw, _ := json.Marshal(map[string]any{
		"sessionUpdate": "config_option_update",
		"configOptions": []map[string]any{
			{
				"id":           "model",
				"name":         "Model",
				"category":     "model",
				"type":         "select",
				"currentValue": "grok-4-fast",
				"options": []map[string]any{
					{"value": "grok-4-fast", "name": "Grok 4 Fast"},
					{"value": "grok-4", "name": "Grok 4"},
				},
			},
			{
				"id":           "reasoning_effort",
				"name":         "Thinking",
				"category":     "thought_level",
				"type":         "select",
				"currentValue": "high",
				"options": []map[string]any{
					{"value": "low", "name": "Low"},
					{"value": "high", "name": "High"},
				},
			},
		},
	})
	p.onSessionUpdate(owner, acp.SessionNotification{SessionID: nativeID, Update: cfgUpdateRaw})
	p.orderedSink.WaitPublished(sObj.streamID)

	mu.Lock()
	updCount1 := len(sessionUpdates)
	catCount1 := len(catalogChanges)
	var lastUpd1 proxysdk.SessionUpdatedData
	if updCount1 > 0 {
		lastUpd1 = sessionUpdates[updCount1-1]
	}
	mu.Unlock()
	if updCount1 == 0 || lastUpd1.TurnConfigRevision == "" {
		t.Fatalf("expected session.updated with turnConfigOptions for idle config_option_update, got count=%d last=%+v", updCount1, lastUpd1)
	}
	rawUpd1, _ := json.Marshal(lastUpd1.TurnConfigOptions)
	if !strings.Contains(string(rawUpd1), "grok-4-fast") || !strings.Contains(string(rawUpd1), "high") {
		t.Fatalf("expected grok-4-fast and high effort in session.updated turnConfigOptions, got %s", string(rawUpd1))
	}
	if catCount1 == 0 {
		t.Fatalf("expected catalog.changed emitted when config_option_update introduced grok-4-fast")
	}

	// 4. Inject current_model_update OUTSIDE any active turn (session is idle).
	modelUpdateRaw, _ := json.Marshal(map[string]any{
		"sessionUpdate":  "current_model_update",
		"currentModelId": "grok-4-mini",
		"name":           "Grok 4 Mini",
	})
	p.onSessionUpdate(owner, acp.SessionNotification{SessionID: nativeID, Update: modelUpdateRaw})
	p.orderedSink.WaitPublished(sObj.streamID)

	mu.Lock()
	updCount2 := len(sessionUpdates)
	catCount2 := len(catalogChanges)
	mu.Unlock()
	if updCount2 <= updCount1 {
		t.Fatalf("expected session.updated on idle current_model_update (before=%d after=%d)", updCount1, updCount2)
	}
	if catCount2 <= catCount1 {
		t.Fatalf("expected catalog.changed on idle current_model_update adding grok-4-mini (before=%d after=%d)", catCount1, catCount2)
	}

	// Verify session.get reflects updated model & catalog includes grok-4-mini.
	postCatRaw, err := dispatchGrok(t, p, proxysdk.MethodCatalogList, nil, nil)
	if err != nil || !strings.Contains(string(postCatRaw), "grok-4-mini") {
		t.Fatalf("expected grok-4-mini in catalog.list after current_model_update, err=%v raw=%s", err, string(postCatRaw))
	}
}

func TestStage2B_GROK_P1_4_AutoRecoveryTokenRotationAndIdleStop(t *testing.T) {
	t.Run("stopped_child_auto_recovers_on_next_turn", func(t *testing.T) {
		workDir := t.TempDir()
		grokHome := t.TempDir()
		rpcLog := filepath.Join(t.TempDir(), "rpc.log")
		bin := makeFakeGrokWrapper(t, fmt.Sprintf("export FAKE_GROK_RPC_LOG=%q\n", rpcLog))

		doneCh := make(chan string, 8)
		staleCh := make(chan struct{}, 8)
		p, err := NewProxy(ProxyOptions{
			BinaryPath:      bin,
			DataDir:         t.TempDir(),
			IdleStopTimeout: -1,
			Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
				"HOME":                 proxysdk.StrPtr(workDir),
				"GROK_HOME":            proxysdk.StrPtr(grokHome),
				proxysdk.AgentHomeEnv:  proxysdk.StrPtr(grokHome),
				proxysdk.RuntimeBinEnv: proxysdk.StrPtr(bin),
			}),
			Getenv: func(k string) string {
				if k == "GROK_HOME" || k == proxysdk.AgentHomeEnv {
					return grokHome
				}
				if k == "HOME" {
					return workDir
				}
				return os.Getenv(k)
			},
			Emit: func(method string, params any) {
				raw, _ := json.Marshal(params)
				if method == proxysdk.NotifyTurnCompleted {
					var env struct {
						TurnID string `json:"turnId"`
					}
					if json.Unmarshal(raw, &env) == nil {
						doneCh <- env.TurnID
					}
				}
				if method == proxysdk.NotifySessionUpdated && strings.Contains(string(raw), `"state":"stale"`) {
					select {
					case staleCh <- struct{}{}:
					default:
					}
				}
			},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		defer func() { _ = p.Close() }()

		if _, err := dispatchGrok(t, p, proxysdk.MethodInitialize, map[string]any{
			"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
			"host":     map[string]any{"name": "test", "version": "0.8.0"},
		}, nil); err != nil {
			t.Fatalf("initialize: %v", err)
		}

		sessRaw, err := dispatchGrok(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "s-recover",
			"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
			"config":    map[string]any{},
		}, nil)
		if err != nil {
			t.Fatalf("session.create: %v", err)
		}
		var sessRes proxysdk.SessionResult
		_ = json.Unmarshal(sessRaw, &sessRes)

		// Kill the attached child unexpectedly to simulate a crash -> session becomes stale.
		p.mu.Lock()
		oldCli := p.sessions["s-recover"].client
		p.mu.Unlock()
		p.onRuntimeStopped(oldCli, fmt.Errorf("simulated crash"), "")
		_ = oldCli.Stop()

		select {
		case <-staleCh:
		case <-time.After(3 * time.Second):
			t.Fatal("expected session.updated:stale on unexpected crash")
		}

		// Next turn.start on the SAME sessionId + streamId MUST auto-recover via session/resume!
		if _, err := dispatchGrok(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": sessRes.Session.ID,
			"streamId":  sessRes.Session.StreamID,
			"turnId":    "t-recovered",
			"input":     []map[string]any{{"type": "text", "text": "hello after crash"}},
			"config":    map[string]any{},
		}, nil); err != nil {
			t.Fatalf("GROK-P1-4 violation: expected auto-recovery on next turn, got: %v", err)
		}
		select {
		case tid := <-doneCh:
			if tid != "t-recovered" {
				t.Fatalf("expected t-recovered, got %q", tid)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for auto-recovered turn to complete")
		}
		rawLog, _ := os.ReadFile(rpcLog)
		if !strings.Contains(string(rawLog), ":session/resume") {
			t.Fatalf("expected auto-recovery to execute session/resume, rpc log:\n%s", string(rawLog))
		}
	})

	t.Run("rotated_hostServices_auth_header_reattach_does_not_conflict", func(t *testing.T) {
		workDir := t.TempDir()
		grokHome := t.TempDir()
		mcpLog := filepath.Join(t.TempDir(), "mcp.log")
		bin := makeFakeGrokWrapper(t, fmt.Sprintf("export FAKE_GROK_MCP_LOG_FILE=%q\n", mcpLog))

		p, err := NewProxy(ProxyOptions{
			BinaryPath:      bin,
			DataDir:         t.TempDir(),
			IdleStopTimeout: -1,
			Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
				"HOME":                 proxysdk.StrPtr(workDir),
				"GROK_HOME":            proxysdk.StrPtr(grokHome),
				proxysdk.AgentHomeEnv:  proxysdk.StrPtr(grokHome),
				proxysdk.RuntimeBinEnv: proxysdk.StrPtr(bin),
			}),
			Getenv: func(k string) string {
				if k == "GROK_HOME" || k == proxysdk.AgentHomeEnv {
					return grokHome
				}
				if k == "HOME" {
					return workDir
				}
				return os.Getenv(k)
			},
			Emit: func(string, any) {},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		defer func() { _ = p.Close() }()

		if _, err := dispatchGrok(t, p, proxysdk.MethodInitialize, map[string]any{
			"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
			"host":     map[string]any{"name": "test", "version": "0.8.0"},
		}, nil); err != nil {
			t.Fatalf("initialize: %v", err)
		}

		makeCreate := func(url, token string) map[string]any {
			return map[string]any{
				"sessionId": "s-rotate",
				"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
				"config":    map[string]any{},
				"hostServices": []any{
					map[string]any{
						"id":       "gian",
						"protocol": "mcp",
						"transport": map[string]any{
							"type":    "streamable-http",
							"url":     url,
							"headers": map[string]any{"Authorization": "Bearer " + token},
						},
					},
				},
			}
		}

		r1Raw, err := dispatchGrok(t, p, proxysdk.MethodSessionCreate, makeCreate("http://127.0.0.1:9999/mcp", "tok-v1"), nil)
		if err != nil {
			t.Fatalf("session.create v1: %v", err)
		}
		var r1 proxysdk.SessionResult
		_ = json.Unmarshal(r1Raw, &r1)

		// Re-attaching same sessionId with rotated auth header MUST succeed (NOT CONFLICT) and preserve native session!
		r2Raw, err := dispatchGrok(t, p, proxysdk.MethodSessionCreate, makeCreate("http://127.0.0.1:9999/mcp", "tok-v2"), nil)
		if err != nil {
			t.Fatalf("GROK-P1-4 violation: token rotation returned error: %v", err)
		}
		var r2 proxysdk.SessionResult
		_ = json.Unmarshal(r2Raw, &r2)
		if r2.Session.StreamID == r1.Session.StreamID {
			t.Fatalf("expected refreshed streamId on token rotation")
		}
		if r2.Session.NativeSession.ID != r1.Session.NativeSession.ID {
			t.Fatalf("expected same nativeSessionId preserved across token rotation: %q vs %q", r1.Session.NativeSession.ID, r2.Session.NativeSession.ID)
		}

		// Changing structural transport URL MUST still return CONFLICT.
		if _, err := dispatchGrok(t, p, proxysdk.MethodSessionCreate, makeCreate("http://127.0.0.1:8888/mcp", "tok-v2"), nil); err == nil || !strings.Contains(err.Error(), "CONFLICT") {
			t.Fatalf("expected CONFLICT when transport URL changes, got %v", err)
		}
	})

	t.Run("idle_stop_timer_respects_background_tasks_and_recovers_cleanly", func(t *testing.T) {
		workDir := t.TempDir()
		grokHome := t.TempDir()
		bin := makeFakeGrokWrapper(t, "")

		doneCh := make(chan string, 4)
		p, err := NewProxy(ProxyOptions{
			BinaryPath:      bin,
			DataDir:         t.TempDir(),
			IdleStopTimeout: 140 * time.Millisecond,
			Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
				"HOME":                 proxysdk.StrPtr(workDir),
				"GROK_HOME":            proxysdk.StrPtr(grokHome),
				proxysdk.AgentHomeEnv:  proxysdk.StrPtr(grokHome),
				proxysdk.RuntimeBinEnv: proxysdk.StrPtr(bin),
			}),
			Getenv: func(k string) string {
				if k == "GROK_HOME" || k == proxysdk.AgentHomeEnv {
					return grokHome
				}
				if k == "HOME" {
					return workDir
				}
				return os.Getenv(k)
			},
			Emit: func(method string, params any) {
				if method == proxysdk.NotifyTurnCompleted {
					raw, _ := json.Marshal(params)
					var env struct {
						TurnID string `json:"turnId"`
					}
					if json.Unmarshal(raw, &env) == nil {
						doneCh <- env.TurnID
					}
				}
			},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		defer func() { _ = p.Close() }()

		if _, err := dispatchGrok(t, p, proxysdk.MethodInitialize, map[string]any{
			"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
			"host":     map[string]any{"name": "test", "version": "0.8.0"},
		}, nil); err != nil {
			t.Fatalf("initialize: %v", err)
		}

		sessRaw, err := dispatchGrok(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "s-idle",
			"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
			"config":    map[string]any{},
		}, nil)
		if err != nil {
			t.Fatalf("session.create: %v", err)
		}
		var sessRes proxysdk.SessionResult
		_ = json.Unmarshal(sessRaw, &sessRes)

		p.mu.Lock()
		sObj := p.sessions["s-idle"]
		firstCli := sObj.client
		nativeID := sObj.nativeSessionID
		p.mu.Unlock()

		// Signal a running background task: child MUST stay alive past IdleStopTimeout.
		bgStart, _ := json.Marshal(map[string]any{
			"sessionUpdate": "task_backgrounded",
			"task_id":       "bg-task-1",
		})
		p.onSessionUpdate(firstCli, acp.SessionNotification{SessionID: nativeID, Update: bgStart})

		time.Sleep(240 * time.Millisecond)
		p.mu.Lock()
		stillAttached := sObj.client == firstCli && firstCli.Running()
		p.mu.Unlock()
		if !stillAttached {
			t.Fatal("GROK-P1-4 violation: idle stop killed child while background task was still running")
		}

		// Complete the background task: idle timer arms and stops the child cleanly while keeping state="idle".
		bgEnd, _ := json.Marshal(map[string]any{
			"sessionUpdate": "task_completed",
			"task_id":       "bg-task-1",
		})
		p.onSessionUpdate(firstCli, acp.SessionNotification{SessionID: nativeID, Update: bgEnd})

		deadline := time.Now().Add(2 * time.Second)
		stoppedIdle := false
		for time.Now().Before(deadline) {
			p.mu.Lock()
			if sObj.client == nil && sObj.idleStopped && sObj.state == "idle" {
				stoppedIdle = true
			}
			p.mu.Unlock()
			if stoppedIdle {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !stoppedIdle {
			p.mu.Lock()
			t.Fatalf("expected idle-stopped child with state=idle, got client=%v idleStopped=%v state=%q", sObj.client, sObj.idleStopped, sObj.state)
		}

		// Next turn on the idle-stopped session auto-recovers onto a new child cleanly.
		if _, err := dispatchGrok(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": sessRes.Session.ID,
			"streamId":  sessRes.Session.StreamID,
			"turnId":    "t-after-idle",
			"input":     []map[string]any{{"type": "text", "text": "wake up"}},
			"config":    map[string]any{},
		}, nil); err != nil {
			t.Fatalf("turn.start after idle stop failed: %v", err)
		}
		select {
		case tid := <-doneCh:
			if tid != "t-after-idle" {
				t.Fatalf("expected t-after-idle, got %q", tid)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for t-after-idle turn.completed")
		}
	})
}
