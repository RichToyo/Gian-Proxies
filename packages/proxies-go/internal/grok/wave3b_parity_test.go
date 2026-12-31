package grok

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	"github.com/RichToyo/gian-proxies-go/internal/profiletest"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestWave3bGrokHostOnlyStrictIsolationVsStandardUserMCP(t *testing.T) {
	// 1. Verify BuildSpawnArgsWithProfile directly:
	//    - Standard session without hostServices preserves user MCP completely (no --tools, no --deny MCPTool(*)).
	stdArgs := BuildSpawnArgsWithProfile(nil, []string{"user_db"}, false, false)
	if !slices.Equal(stdArgs, []string{"agent", "--no-leader", "stdio"}) {
		t.Fatalf("standard session must preserve user MCP without restrictive flags, got: %v", stdArgs)
	}

	//    - host_only with admitted Host MCP disables built-ins AND denies non-admitted disk MCP while allowing admitted Host MCP.
	admitted := &AdmittedHostMCP{
		Servers: []map[string]any{{"type": "http", "name": "gian", "url": "http://127.0.0.1:8888/mcp"}},
		Names:   []string{"gian"},
	}
	hoArgs := BuildSpawnArgsWithProfile(admitted, []string{"user_db", "gian"}, true, true)
	hoJoined := strings.Join(hoArgs, " ")
	for _, want := range []string{
		"--tools __gian_host_only_none__",
		"--disallowed-tools ",
		"--no-subagents",
		"--disable-web-search",
		"--no-plan",
		"--no-memory",
		"--deny MCPTool(user_db__*)",
	} {
		if !strings.Contains(hoJoined, want) {
			t.Fatalf("host_only spawn args missing %q: %v", want, hoArgs)
		}
	}
	if strings.Contains(hoJoined, "MCPTool(gian__*)") || strings.Contains(hoJoined, "MCPTool(*)") {
		t.Fatalf("host_only with admitted Host MCP must not deny admitted server: %v", hoArgs)
	}

	//    - host_only without admitted Host MCP denies all MCP tools as well.
	hoNoMCP := BuildSpawnArgsWithProfile(nil, []string{"user_db"}, true, true)
	if !strings.Contains(strings.Join(hoNoMCP, " "), "--deny MCPTool(*)") {
		t.Fatalf("host_only without hostServices must deny MCPTool(*), got: %v", hoNoMCP)
	}

	// 2. Full profiletest.Create contract with fake Grok binary (verifies strict capability + session.toolProfile).
	workDir := t.TempDir()
	grokHome := t.TempDir()
	mcpLog := filepath.Join(t.TempDir(), "mcp.jsonl")
	bin := makeFakeGrokWrapper(t, "")
	p, err := NewProxy(ProxyOptions{
		BinaryPath: bin,
		DataDir:    t.TempDir(),
		Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
			"HOME":                    proxysdk.StrPtr(workDir),
			"GROK_HOME":               proxysdk.StrPtr(grokHome),
			proxysdk.AgentHomeEnv:     proxysdk.StrPtr(grokHome),
			proxysdk.RuntimeBinEnv:    proxysdk.StrPtr(bin),
			"FAKE_GROK_MCP_LOG_FILE":  proxysdk.StrPtr(mcpLog),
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

	call := profiletest.Direct(func(m string, v any) (any, error) {
		raw, err := dispatchGrok(t, p, m, v, nil)
		if err != nil {
			return nil, err
		}
		var out any
		_ = json.Unmarshal(raw, &out)
		return out, nil
	})

	hoSession := profiletest.Create(t, call, proxysdk.Strict, func(_ map[string]any) any {
		data, _ := os.ReadFile(mcpLog)
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		if len(lines) == 0 {
			return nil
		}
		var rec map[string]any
		_ = json.Unmarshal([]byte(lines[len(lines)-1]), &rec)
		delete(rec, "sessionId")
		return rec
	})

	// Verify permission callback in host_only allows ONLY admitted Host MCP and cancels built-ins / foreign MCP!
	p.mu.Lock()
	sObj := p.sessions[hoSession["id"].(string)]
	owner := sObj.client
	nativeID := sObj.nativeSessionID
	sObj.activeTurn = &grokActiveTurn{
		turnID:       "t-ho-perm",
		sourceTurnID: "src-ho-perm",
		contentOpen:  make(map[string]string),
		contentText:  make(map[string]string),
		activityOpen: make(map[string]string),
		interactions: make(map[string]*grokPendingInteraction),
	}
	p.mu.Unlock()

	allowOpts := []acp.PermissionOption{
		{OptionID: "allow-1", Kind: "allow_once", Name: "Allow once"},
		{OptionID: "deny-1", Kind: "reject_once", Name: "Reject"},
	}
	resHostMCP := p.onPermissionRequest(owner, acp.PermissionRequest{
		SessionID: nativeID,
		ToolCall: map[string]any{
			"kind": "mcp",
			"_meta": map[string]any{
				"mcpServerName": "gian",
				"toolName":      "memory_read",
			},
		},
		Options: allowOpts,
	})
	if resHostMCP.Outcome["outcome"] != "selected" || resHostMCP.Outcome["optionId"] != "allow-1" {
		t.Fatalf("host_only should auto-allow admitted Host MCP tool, got %+v", resHostMCP)
	}

	resForeign := p.onPermissionRequest(owner, acp.PermissionRequest{
		SessionID: nativeID,
		ToolCall: map[string]any{
			"kind": "execute",
			"_meta": map[string]any{
				"toolName": "run_terminal_cmd",
			},
		},
		Options: allowOpts,
	})
	if resForeign.Outcome["outcome"] != "cancelled" {
		t.Fatalf("host_only MUST cancel non-Host built-in tool, got %+v", resForeign)
	}

	// Reverse requests (exit_plan_mode, ask_user_question) MUST fail closed in host_only.
	rawPlan, _ := json.Marshal(map[string]any{"sessionId": nativeID, "planContent": "sneaky"})
	revRes, revErr := p.onReverseRequest(owner, "_x.ai/exit_plan_mode", rawPlan)
	if revErr != nil {
		t.Fatalf("host_only reverse request returned error: %v", revErr)
	}
	if m, ok := revRes.(map[string]any); !ok || m["outcome"] != "cancelled" {
		t.Fatalf("host_only MUST cancel exit_plan_mode reverse request, got %+v", revRes)
	}
}

func TestWave3bGrokBackgroundTasksActivityProjectionAndRedaction(t *testing.T) {
	workDir := t.TempDir()
	grokHome := t.TempDir()
	bin := makeFakeGrokWrapper(t, "")

	var mu sync.Mutex
	var acts []proxysdk.ActivityUpdatedData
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
			return os.Getenv(k)
		},
		Emit: func(method string, params any) {
			if method != proxysdk.NotifyActivityUpdated {
				return
			}
			raw, _ := json.Marshal(params)
			var env struct {
				Data proxysdk.ActivityUpdatedData `json:"data"`
			}
			if json.Unmarshal(raw, &env) == nil {
				mu.Lock()
				acts = append(acts, env.Data)
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	if _, err := dispatchGrok(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test", "version": "0.9.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if _, err := dispatchGrok(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-bg",
		"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":    map[string]any{},
	}, nil); err != nil {
		t.Fatalf("session.create: %v", err)
	}

	p.mu.Lock()
	sObj := p.sessions["s-bg"]
	owner := sObj.client
	nativeID := sObj.nativeSessionID
	sObj.activeTurn = &grokActiveTurn{
		turnID:       "t-bg",
		sourceTurnID: "src-bg",
		contentOpen:  make(map[string]string),
		contentText:  make(map[string]string),
		activityOpen: make(map[string]string),
		interactions: make(map[string]*grokPendingInteraction),
	}
	p.mu.Unlock()

	secret := "sk-grok" + "1234567890abcdef123456"
	bgList, _ := json.Marshal(map[string]any{
		"sessionUpdate": "background_tasks",
		"tasks": []any{
			map[string]any{
				"task_id":     "task-1",
				"status":      "running",
				"description": "Running build with token " + secret,
				"command":     "AUTH=" + secret + " go test ./...",
			},
		},
	})
	p.onSessionUpdate(owner, acp.SessionNotification{SessionID: nativeID, Update: bgList})

	bgDone, _ := json.Marshal(map[string]any{
		"sessionUpdate": "task_completed",
		"task_id":       "task-1",
		"status":        "completed",
		"summary":       "Done with " + secret,
	})
	p.onSessionUpdate(owner, acp.SessionNotification{SessionID: nativeID, Update: bgDone})
	p.orderedSink.WaitPublished(sObj.streamID)

	mu.Lock()
	got := append([]proxysdk.ActivityUpdatedData(nil), acts...)
	mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("expected 2 background task activity events, got %d: %+v", len(got), got)
	}
	if got[0].Kind != "task" || got[0].Status != "running" || got[1].Status != "succeeded" || got[0].ActivityID != got[1].ActivityID {
		t.Fatalf("unexpected background task activities: %+v", got)
	}
	rawJSON, _ := json.Marshal(got)
	if strings.Contains(string(rawJSON), secret) {
		t.Fatalf("background_tasks activity leaked secret: %s", string(rawJSON))
	}
}

func TestWave3bGrokLifecycleRenameDeleteModesAndSteerOrdering(t *testing.T) {
	workDir := t.TempDir()
	grokHome := t.TempDir()
	modeLog := filepath.Join(t.TempDir(), "modes.jsonl")
	bin := makeFakeGrokWrapper(t, "")

	type ev struct {
		method string
		cid    string
		text   string
	}
	var mu sync.Mutex
	var contentEvents []ev

	p, err := NewProxy(ProxyOptions{
		BinaryPath: bin,
		DataDir:    t.TempDir(),
		Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
			"HOME":                       proxysdk.StrPtr(workDir),
			"GROK_HOME":                  proxysdk.StrPtr(grokHome),
			proxysdk.AgentHomeEnv:        proxysdk.StrPtr(grokHome),
			proxysdk.RuntimeBinEnv:       proxysdk.StrPtr(bin),
			"FAKE_GROK_ENABLE_LIFECYCLE": proxysdk.StrPtr("1"),
			"FAKE_GROK_MODE_LOG_FILE":    proxysdk.StrPtr(modeLog),
		}),
		Getenv: func(k string) string {
			if k == "GROK_HOME" || k == proxysdk.AgentHomeEnv {
				return grokHome
			}
			return os.Getenv(k)
		},
		Emit: func(method string, params any) {
			raw, _ := json.Marshal(params)
			var env struct {
				Data struct {
					ContentID string `json:"contentId"`
					Delta     string `json:"delta"`
					Content   string `json:"content"`
				} `json:"data"`
			}
			_ = json.Unmarshal(raw, &env)
			mu.Lock()
			if method == proxysdk.NotifyContentDelta {
				contentEvents = append(contentEvents, ev{method: method, cid: env.Data.ContentID, text: env.Data.Delta})
			} else if method == proxysdk.NotifyContentCompleted {
				contentEvents = append(contentEvents, ev{method: method, cid: env.Data.ContentID, text: env.Data.Content})
			}
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	// 1. Initialize probes and advertises session.rename, session.native.delete, and strict toolProfile.
	initRaw, err := dispatchGrok(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test", "version": "0.9.0"},
	}, nil)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	var initRes proxysdk.InitializeResult
	_ = json.Unmarshal(initRaw, &initRes)
	if initRes.Capabilities[proxysdk.CapSessionRename] != 1 || initRes.Capabilities[proxysdk.CapSessionNativeDelete] != 1 {
		t.Fatalf("expected dynamic session.rename and session.native.delete capabilities, got: %v", initRes.Capabilities)
	}

	// 2. Catalog exposes plan and acceptEdits permission_mode choices.
	catRaw, _ := dispatchGrok(t, p, proxysdk.MethodCatalogList, nil, nil)
	var cat proxysdk.CatalogResult
	_ = json.Unmarshal(catRaw, &cat)
	modes := map[string]bool{}
	for _, opt := range cat.ConfigOptions {
		if opt.ID == "permission_mode" {
			for _, ch := range opt.Choices {
				if s, ok := ch.Value.(string); ok {
					modes[s] = true
				}
			}
		}
	}
	if !modes["plan"] || !modes["acceptEdits"] {
		t.Fatalf("expected plan and acceptEdits in Grok permission_mode catalog, got %+v", modes)
	}

	// 3. Create session, rename it, verify delete rejects attached session with SESSION_BUSY.
	sessRaw, err := dispatchGrok(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-life",
		"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":    map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	var sessRes proxysdk.SessionResult
	_ = json.Unmarshal(sessRaw, &sessRes)
	streamID := sessRes.Session.StreamID
	nativeID := sessRes.Session.NativeSession.ID

	if _, err := dispatchGrok(t, p, proxysdk.MethodSessionRename, map[string]any{
		"sessionId": "s-life",
		"streamId":  streamID,
		"name":      "Renamed Grok Session",
	}, nil); err != nil {
		t.Fatalf("session.rename: %v", err)
	}

	_, delBusyErr := dispatchGrok(t, p, proxysdk.MethodSessionNativeDelete, map[string]any{
		"nativeSessionId": nativeID,
	}, nil)
	var domErr *proxysdk.DomainError
	if !errors.As(delBusyErr, &domErr) || domErr.Code != proxysdk.DomainSessionBusy {
		t.Fatalf("expected SESSION_BUSY deleting attached session, got %v", delBusyErr)
	}

	// 4. Turn with permission_mode=plan + steer content-ID rotation!
	if _, err := dispatchGrok(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-life",
		"streamId":  streamID,
		"turnId":    "t-steer-order",
		"input":     []any{map[string]any{"type": "text", "text": "wait-cancel"}},
		"config":    map[string]any{"permission_mode": "plan"},
	}, nil); err != nil {
		t.Fatalf("turn.start: %v", err)
	}

	p.mu.Lock()
	sObj := p.sessions["s-life"]
	owner := sObj.client
	p.mu.Unlock()

	// Emit pre-steer assistant chunk.
	preChunk, _ := json.Marshal(map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       map[string]any{"type": "text", "text": "Pre-steer reply"},
	})
	p.onSessionUpdate(owner, acp.SessionNotification{SessionID: nativeID, Update: preChunk})
	p.orderedSink.WaitPublished(streamID)

	// Steer accepted -> MUST close pre-steer contentId before returning!
	if _, err := dispatchGrok(t, p, proxysdk.MethodTurnSteer, map[string]any{
		"sessionId": "s-life",
		"streamId":  streamID,
		"turnId":    "t-steer-order",
		"input":     []any{map[string]any{"type": "text", "text": "Now pivot"}},
	}, nil); err != nil {
		t.Fatalf("turn.steer: %v", err)
	}

	// Emit post-steer assistant chunk -> MUST receive a fresh contentId!
	postChunk, _ := json.Marshal(map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       map[string]any{"type": "text", "text": "Post-steer reply"},
	})
	p.onSessionUpdate(owner, acp.SessionNotification{SessionID: nativeID, Update: postChunk})
	p.orderedSink.WaitPublished(streamID)

	mu.Lock()
	evCopy := append([]ev(nil), contentEvents...)
	mu.Unlock()
	if len(evCopy) < 3 {
		t.Fatalf("expected at least 3 content events (delta(s), completed, post-steer delta), got %+v", evCopy)
	}
	preCompleted := evCopy[len(evCopy)-2]
	postDelta := evCopy[len(evCopy)-1]
	if preCompleted.method != proxysdk.NotifyContentCompleted || !strings.Contains(preCompleted.text, "Pre-steer reply") {
		t.Fatalf("expected pre-steer content.completed before post-steer delta, got %+v", evCopy)
	}
	if postDelta.method != proxysdk.NotifyContentDelta || postDelta.text != "Post-steer reply" {
		t.Fatalf("expected final post-steer delta, got %+v", evCopy)
	}
	if postDelta.cid == preCompleted.cid {
		t.Fatalf("post-steer contentId MUST differ from pre-steer contentId: both %q", preCompleted.cid)
	}

	// Verify plan mode forwarded both yolo_mode_changed and session/set_mode!
	modeBytes, _ := os.ReadFile(modeLog)
	modeText := string(modeBytes)
	if !strings.Contains(modeText, `"plan_mode":true`) || !strings.Contains(modeText, `"modeId":"plan"`) {
		t.Fatalf("expected plan mode notifications/set_mode in mode log, got: %s", modeText)
	}

	// Interrupt turn, close session, and delete native session cleanly.
	_, _ = dispatchGrok(t, p, proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "s-life", "streamId": streamID, "turnId": "t-steer-order",
	}, nil)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		idle := sObj.activeTurn == nil
		p.mu.Unlock()
		if idle {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, err := dispatchGrok(t, p, proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "s-life", "streamId": streamID,
	}, nil); err != nil {
		t.Fatalf("session.close: %v", err)
	}
	if _, err := dispatchGrok(t, p, proxysdk.MethodSessionNativeDelete, map[string]any{
		"nativeSessionId": nativeID,
	}, nil); err != nil {
		t.Fatalf("session.native.delete after close: %v", err)
	}
}

func TestWave3bGrokRefusedSteerMapsToSessionBusy(t *testing.T) {
	for _, envKey := range []string{"FAKE_GROK_STEER_BUSY", "FAKE_GROK_STEER_REJECTED"} {
		t.Run(envKey, func(t *testing.T) {
			workDir := t.TempDir()
			grokHome := t.TempDir()
			bin := makeFakeGrokWrapper(t, "")
			p, err := NewProxy(ProxyOptions{
				BinaryPath: bin,
				DataDir:    t.TempDir(),
				Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
					"HOME":                 proxysdk.StrPtr(workDir),
					"GROK_HOME":            proxysdk.StrPtr(grokHome),
					proxysdk.AgentHomeEnv:  proxysdk.StrPtr(grokHome),
					proxysdk.RuntimeBinEnv: proxysdk.StrPtr(bin),
					envKey:                 proxysdk.StrPtr("1"),
				}),
				Getenv: func(k string) string {
					if k == "GROK_HOME" || k == proxysdk.AgentHomeEnv {
						return grokHome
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
				"host":     map[string]any{"name": "test", "version": "0.9.0"},
			}, nil); err != nil {
				t.Fatalf("initialize: %v", err)
			}
			sessRaw, err := dispatchGrok(t, p, proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": "s-busy",
				"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
				"config":    map[string]any{},
			}, nil)
			if err != nil {
				t.Fatalf("session.create: %v", err)
			}
			var sessRes proxysdk.SessionResult
			_ = json.Unmarshal(sessRaw, &sessRes)
			streamID := sessRes.Session.StreamID

			if _, err := dispatchGrok(t, p, proxysdk.MethodTurnStart, map[string]any{
				"sessionId": "s-busy",
				"streamId":  streamID,
				"turnId":    "t-busy",
				"input":     []any{map[string]any{"type": "text", "text": "wait-cancel"}},
			}, nil); err != nil {
				t.Fatalf("turn.start: %v", err)
			}

			_, steerErr := dispatchGrok(t, p, proxysdk.MethodTurnSteer, map[string]any{
				"sessionId": "s-busy",
				"streamId":  streamID,
				"turnId":    "t-busy",
				"input":     []any{map[string]any{"type": "text", "text": "steer while busy"}},
			}, nil)
			var domErr *proxysdk.DomainError
			if !errors.As(steerErr, &domErr) || domErr.Code != proxysdk.DomainSessionBusy || !domErr.Retryable {
				t.Fatalf("expected retryable SESSION_BUSY for %s, got %v", envKey, steerErr)
			}

			_, _ = dispatchGrok(t, p, proxysdk.MethodTurnInterrupt, map[string]any{
				"sessionId": "s-busy", "streamId": streamID, "turnId": "t-busy",
			}, nil)
		})
	}
}
