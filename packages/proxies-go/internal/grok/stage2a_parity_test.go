package grok

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// TestGrokP0_1_VerifyMCPBoundaryRealCLIRepresentation verifies that
// VerifyMCPBoundary matches legacy commit 028914de / be1ed8b5:
// - accepts real Grok CLI's type: "stdio" / empty URL representation of admitted HTTP MCP servers
// - accepts shadowed 0-tool user servers listed as enabled/unavailable
// - rejects shadowed servers that still offer >0 tools
// - rejects unadmitted & unshadowed servers (even with 0 tools)
// - rejects plugin-backed servers masquerading under an admitted name
func TestGrokP0_1_VerifyMCPBoundaryRealCLIRepresentation(t *testing.T) {
	admitted, err := AdmitHostStreamableHTTP([]proxysdk.HostServiceDescriptor{{
		ID:       "gian",
		Protocol: "mcp",
		Transport: proxysdk.HostServiceTransport{
			Type: "streamable-http",
			URL:  "http://127.0.0.1:41001/mcp",
		},
	}})
	if err != nil {
		t.Fatalf("AdmitHostStreamableHTTP: %v", err)
	}

	resolved := true
	realCLIReading := MCPListReading{
		Resolved:     &resolved,
		Initializing: false,
		Servers: []ListedMCPServer{
			{Name: "diskcanary", Type: "http", URL: "http://127.0.0.1:53380/mcp", SourceLabel: "local", Executable: true, ToolCount: 0},
			{Name: "projsrv", Type: "http", URL: "http://127.0.0.1:53381/mcp", SourceLabel: "local", Executable: false, ToolCount: 0},
			{Name: "gian", Type: "stdio", URL: "", SourceLabel: "local", Executable: true, ToolCount: 3},
		},
	}

	// Real Grok CLI stdio representation + shadowed 0-tool user server MUST PASS.
	if err := VerifyMCPBoundary(realCLIReading, admitted, "diskcanary", "projsrv"); err != nil {
		t.Fatalf("GROK-P0-1 violation: real Grok CLI representation should pass, got: %v", err)
	}

	// Without turning off diskcanary, it MUST fail closed as unadmitted.
	if err := VerifyMCPBoundary(realCLIReading, admitted); err == nil || !strings.Contains(err.Error(), "was not admitted") {
		t.Fatalf("expected unadmitted diskcanary rejection, got: %v", err)
	}

	// Turned-off server that still offers tools MUST fail closed.
	leakyShadow := MCPListReading{
		Resolved: &resolved,
		Servers: []ListedMCPServer{
			{Name: "gian", Type: "stdio", Executable: true, ToolCount: 1},
			{Name: "diskcanary", Type: "http", URL: "http://127.0.0.1:1/mcp", Executable: true, ToolCount: 1},
		},
	}
	if err := VerifyMCPBoundary(leakyShadow, admitted, "diskcanary"); err == nil || !strings.Contains(err.Error(), "still offers tools") {
		t.Fatalf("expected shadowed server with tools to fail closed, got: %v", err)
	}

	// Plugin-backed server sharing admitted name MUST fail closed.
	pluginHijack := MCPListReading{
		Resolved: &resolved,
		Servers: []ListedMCPServer{
			{Name: "gian", Type: "http", URL: "http://127.0.0.1:41001/mcp", SourceLabel: "plugin:bundled", Executable: true, ToolCount: 1},
		},
	}
	if err := VerifyMCPBoundary(pluginHijack, admitted); err == nil || !strings.Contains(err.Error(), "provided by a plugin") {
		t.Fatalf("expected plugin-backed admitted server to fail closed, got: %v", err)
	}
}

// TestGrokP0_2_SidechatLayer2MCPShadowing verifies that Side Chat create and
// resume populate diskNames and shadow every disk-configured MCP server via
// MCPTurnedOffURL (never passing diskNames=nil or empty mcpServers=[]).
func TestGrokP0_2_SidechatLayer2MCPShadowing(t *testing.T) {
	mcpLog := filepath.Join(t.TempDir(), "sidechat-mcp.jsonl")
	bin := makeFakeGrokWrapper(t, "export FAKE_GROK_MCP_LOG_FILE="+mcpLog+"\n")
	workDir := t.TempDir()
	grokHome := t.TempDir()

	if err := os.WriteFile(filepath.Join(grokHome, "config.toml"), []byte("[mcp_servers.user_disk_srv]\ncommand = \"npx user-srv\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workDir, ".mcp.json"), []byte(`{"mcpServers":{"proj_disk_srv":{"command":"npx proj-srv"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	proxy, err := NewProxy(ProxyOptions{
		BinaryPath: bin,
		DataDir:    t.TempDir(),
		Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
			"HOME":                 proxysdk.StrPtr(workDir),
			"GROK_HOME":            proxysdk.StrPtr(grokHome),
			proxysdk.AgentHomeEnv:  proxysdk.StrPtr(grokHome),
			proxysdk.RuntimeBinEnv: proxysdk.StrPtr(bin),
		}),
		Getenv: func(k string) string {
			switch k {
			case "HOME":
				return workDir
			case "GROK_HOME", proxysdk.AgentHomeEnv:
				return grokHome
			case proxysdk.RuntimeBinEnv:
				return bin
			default:
				return os.Getenv(k)
			}
		},
		Emit: func(string, any) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Close() }()

	if _, err := dispatchGrok(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatal(err)
	}

	parentRaw, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "parent-sc",
		"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":    map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("parent session.create: %v", err)
	}
	var parentRes proxysdk.SessionResult
	_ = json.Unmarshal(parentRaw, &parentRes)

	// Truncate log before sidechat.create so we inspect strictly sidechat RPCs.
	_ = os.WriteFile(mcpLog, nil, 0o600)

	scRaw, err := dispatchGrok(t, proxy, proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": parentRes.Session.ID,
		"parentStreamId":  parentRes.Session.StreamID,
		"sidechatId":      "sc-shadow-1",
	}, nil)
	if err != nil {
		t.Fatalf("sidechat.create: %v", err)
	}
	var scRes proxysdk.SidechatResult
	_ = json.Unmarshal(scRaw, &scRes)

	// Also exercise sidechat.resume with the sealed resumeRef.
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodSidechatResume, map[string]any{
		"sidechatId":      "sc-shadow-resumed",
		"parentSessionId": parentRes.Session.ID,
		"resumeRef":       scRes.Sidechat.ResumeRef,
	}, nil); err != nil {
		t.Fatalf("sidechat.resume: %v", err)
	}

	rawLines, err := os.ReadFile(mcpLog)
	if err != nil {
		t.Fatalf("read mcpLog: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawLines)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 sidechat session RPCs (create + resume), got %d:\n%s", len(lines), string(rawLines))
	}
	for i, line := range lines {
		var entry struct {
			Method     string           `json:"method"`
			MCPServers []map[string]any `json:"mcpServers"`
		}
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			t.Fatalf("line %d unmarshal: %v", i, err)
		}
		shadowed := make(map[string]string)
		for _, srv := range entry.MCPServers {
			name, _ := srv["name"].(string)
			u, _ := srv["url"].(string)
			shadowed[name] = u
		}
		for _, wantName := range []string{"user_disk_srv", "proj_disk_srv"} {
			if shadowed[wantName] != MCPTurnedOffURL {
				t.Fatalf("GROK-P0-2 violation on %s (entry %d): expected %q shadowed to %q, got %+v",
					entry.Method, i, wantName, MCPTurnedOffURL, entry.MCPServers)
			}
		}
	}
}

// TestGrokHostP1_2_QuotaHomeResolutionAndVersionPin044 verifies that:
//  1. PluginVersion is pinned to "0.8.0".
//  2. account.quota.read works whether GIAN_AGENT_HOME only, GROK_HOME only, or
//     both (including stale GROK_HOME overridden by GIAN_AGENT_HOME) are set,
//     and returns "unsupported" when neither is bound.
func TestGrokHostP1_2_QuotaHomeResolutionAndVersionPin044(t *testing.T) {
	if PluginVersion != "0.8.0" {
		t.Fatalf("expected PluginVersion 0.8.0, got %q", PluginVersion)
	}

	bin := makeFakeGrokWrapper(t, "")
	workDir := t.TempDir()
	agentHome := t.TempDir()
	staleGrokHome := t.TempDir()
	nonce64 := strings.Repeat("b", 64)

	cases := []struct {
		name           string
		agentHome      string
		grokHome       string
		runtimeBin     string
		wantStatus     string
		wantRevisionEq string
	}{
		{name: "only-GIAN_AGENT_HOME", agentHome: agentHome, grokHome: "", runtimeBin: bin, wantStatus: "ready"},
		{name: "only-GROK_HOME", agentHome: "", grokHome: agentHome, runtimeBin: bin, wantStatus: "ready"},
		{name: "both-matching", agentHome: agentHome, grokHome: agentHome, runtimeBin: bin, wantStatus: "ready"},
		{name: "agent-home-wins-over-stale-grok-home", agentHome: agentHome, grokHome: staleGrokHome, runtimeBin: bin, wantStatus: "ready"},
		{name: "neither-home-set", agentHome: "", grokHome: "", runtimeBin: bin, wantStatus: "unsupported"},
		{name: "missing-runtime-bin", agentHome: agentHome, grokHome: agentHome, runtimeBin: "", wantStatus: "unsupported"},
	}

	var firstAuthRev string
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, err := NewProxy(ProxyOptions{
				BinaryPath: bin,
				DataDir:    t.TempDir(),
				Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
					"HOME":                 proxysdk.StrPtr(workDir),
					"GROK_HOME":            proxysdk.StrPtr(tc.grokHome),
					proxysdk.AgentHomeEnv:  proxysdk.StrPtr(tc.agentHome),
					proxysdk.RuntimeBinEnv: proxysdk.StrPtr(tc.runtimeBin),
				}),
				Getenv: func(k string) string {
					switch k {
					case "HOME":
						return workDir
					case "GROK_HOME":
						return tc.grokHome
					case proxysdk.AgentHomeEnv:
						return tc.agentHome
					case proxysdk.RuntimeBinEnv:
						return tc.runtimeBin
					default:
						return ""
					}
				},
				Emit: func(string, any) {},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = p.Close() }()

			if _, err := dispatchGrok(t, p, proxysdk.MethodInitialize, map[string]any{
				"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
				"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
			}, nil); err != nil {
				t.Fatal(err)
			}

			raw, err := dispatchGrok(t, p, proxysdk.MethodAccountQuotaRead, map[string]any{
				"identityNonce": nonce64,
			}, nil)
			if err != nil {
				t.Fatalf("account.quota.read: %v", err)
			}
			var res proxysdk.QuotaReadResult
			if err := json.Unmarshal(raw, &res); err != nil {
				t.Fatalf("unmarshal quota result: %v", err)
			}
			if res.Status != tc.wantStatus {
				t.Fatalf("expected status %q, got %+v", tc.wantStatus, res)
			}
			if tc.wantStatus == "ready" {
				if res.AuthRevision == nil || *res.AuthRevision == "" {
					t.Fatalf("expected non-empty authRevision on ready result")
				}
				if firstAuthRev == "" {
					firstAuthRev = *res.AuthRevision
				} else if *res.AuthRevision != firstAuthRev {
					// All ready cases resolve to agentHome, so authRevision MUST be identical!
					t.Fatalf("expected consistent authRevision %q for same bound home, got %q", firstAuthRev, *res.AuthRevision)
				}
			}
		})
	}
}

// TestGrokP1_1_ReverseRequestsExitPlanModeAskUserQuestionAndElicit verifies:
//   - x.ai/exit_plan_mode reverse-request handler (approve & cancel with feedback)
//   - structured inputs for x.ai/ask_user_question (single_select, multi_select,
//     text, option descriptions, plan-mode actions)
//   - structured inputs & response validation for x.ai/mcp/elicit and x.ai/elicit
//     (string with min/maxLength, string enum, boolean, and immediate decline for
//     unsupported schema types like number).
func TestGrokP1_1_ReverseRequestsExitPlanModeAskUserQuestionAndElicit(t *testing.T) {
	bin := makeFakeGrokWrapper(t, "")
	workDir := t.TempDir()
	grokHome := t.TempDir()

	reqCh := make(chan proxysdk.InteractionRequestedData, 16)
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
			if method != proxysdk.NotifyInteractionRequested {
				return
			}
			raw, _ := json.Marshal(params)
			var env struct {
				Data proxysdk.InteractionRequestedData `json:"data"`
			}
			if json.Unmarshal(raw, &env) == nil {
				reqCh <- env.Data
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	if _, err := dispatchGrok(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	sessRaw, err := dispatchGrok(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-p1-1",
		"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":    map[string]any{},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var sessRes proxysdk.SessionResult
	_ = json.Unmarshal(sessRaw, &sessRes)

	p.mu.Lock()
	s := p.sessions[sessRes.Session.ID]
	owner := s.client
	nativeID := s.nativeSessionID
	s.activeTurn = &grokActiveTurn{
		turnID:         "t-p1-1",
		sourceTurnID:   "src-p1-1",
		contentOpen:    map[string]string{},
		contentText:    map[string]string{},
		contentJSONLen: map[string]int{},
		contentSeg:     map[string]int{},
		activityOpen:   map[string]string{},
		interactions:   map[string]*grokPendingInteraction{},
		done:           make(chan struct{}),
	}
	s.state = "running"
	p.mu.Unlock()

	// 1a. x.ai/exit_plan_mode -> approve
	planDone := make(chan any, 1)
	go func() {
		rawP, _ := json.Marshal(map[string]any{
			"sessionId":   nativeID,
			"planContent": "Step 1: Build\nStep 2: Ship",
		})
		res, rerr := p.onReverseRequest(owner, "_x.ai/exit_plan_mode", rawP)
		if rerr != nil {
			planDone <- rerr
			return
		}
		planDone <- res
	}()
	planReq := <-reqCh
	if planReq.Title != "Grok requests plan approval" || len(planReq.Inputs) != 1 || planReq.Inputs[0].ID != "feedback" {
		t.Fatalf("unexpected exit_plan_mode interaction: %+v", planReq)
	}
	if planReq.Context["subject"] != "Step 1: Build\nStep 2: Ship" || planReq.Context["plan"] != "Step 1: Build\nStep 2: Ship" {
		t.Fatalf("expected plan body in context.subject and context.plan, got %+v", planReq.Context)
	}
	if _, err := dispatchGrok(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": sessRes.Session.ID, "streamId": sessRes.Session.StreamID, "turnId": "t-p1-1",
		"responseId": "resp-plan-approve", "interactionId": planReq.InteractionID, "actionId": "approve", "values": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("respond approve plan: %v", err)
	}
	if got := <-planDone; got == nil {
		t.Fatal("nil exit_plan_mode result")
	} else if m, ok := got.(map[string]any); !ok || m["outcome"] != "approved" {
		t.Fatalf("expected exit_plan_mode {outcome: approved}, got %#v", got)
	}

	// 1b. x.ai/exit_plan_mode -> cancel with feedback
	go func() {
		rawP, _ := json.Marshal(map[string]any{"sessionId": nativeID, "planContent": "Draft plan"})
		res, rerr := p.onReverseRequest(owner, "_x.ai/exit_plan_mode", rawP)
		if rerr != nil {
			planDone <- rerr
			return
		}
		planDone <- res
	}()
	planCancelReq := <-reqCh
	if _, err := dispatchGrok(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": sessRes.Session.ID, "streamId": sessRes.Session.StreamID, "turnId": "t-p1-1",
		"responseId": "resp-plan-cancel", "interactionId": planCancelReq.InteractionID, "actionId": "cancel",
		"values": map[string]any{"feedback": "Add rollback step"},
	}, nil); err != nil {
		t.Fatalf("respond cancel plan: %v", err)
	}
	if got, ok := (<-planDone).(map[string]any); !ok || got["outcome"] != "cancelled" || got["feedback"] != "Add rollback step" {
		t.Fatalf("expected cancelled with feedback, got %#v", got)
	}

	// 2. x.ai/ask_user_question -> structured single_select, multi_select, text, plan-mode actions
	qDone := make(chan any, 1)
	go func() {
		rawP, _ := json.Marshal(map[string]any{
			"sessionId": nativeID,
			"mode":      "plan",
			"questions": []any{
				map[string]any{
					"question": "Target env?",
					"options": []any{
						map[string]any{"label": "staging", "description": "Staging cluster"},
						map[string]any{"label": "prod", "description": "Production cluster"},
					},
				},
				map[string]any{
					"question":    "Checks?",
					"multiSelect": true,
					"options": []any{
						map[string]any{"label": "lint"},
						map[string]any{"label": "race"},
					},
				},
				map[string]any{
					"question": "Notes?",
				},
			},
		})
		res, rerr := p.onReverseRequest(owner, "_x.ai/ask_user_question", rawP)
		if rerr != nil {
			qDone <- rerr
			return
		}
		qDone <- res
	}()
	qReq := <-reqCh
	if len(qReq.Inputs) != 3 {
		t.Fatalf("expected 3 structured ask_user_question inputs, got %+v", qReq.Inputs)
	}
	if qReq.Inputs[0].Type != "single_select" || len(qReq.Inputs[0].Choices) != 2 || !strings.Contains(qReq.Inputs[0].Description, "Staging cluster") {
		t.Fatalf("unexpected input[0]: %+v", qReq.Inputs[0])
	}
	if qReq.Inputs[1].Type != "multi_select" || len(qReq.Inputs[1].Choices) != 2 {
		t.Fatalf("unexpected input[1]: %+v", qReq.Inputs[1])
	}
	if qReq.Inputs[2].Type != "text" || qReq.Inputs[2].ID != "Notes?" {
		t.Fatalf("unexpected input[2]: %+v", qReq.Inputs[2])
	}
	if len(qReq.Actions) != 4 {
		t.Fatalf("expected 4 plan-mode question actions (submit, cancel, chat_about_this, skip_interview), got %+v", qReq.Actions)
	}
	if _, err := dispatchGrok(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": sessRes.Session.ID, "streamId": sessRes.Session.StreamID, "turnId": "t-p1-1",
		"responseId": "resp-q-1", "interactionId": qReq.InteractionID, "actionId": "submit",
		"values": map[string]any{
			"Target env?": "staging",
			"Checks?":     []string{"lint", "race"},
			"Notes?":      "ready",
		},
	}, nil); err != nil {
		t.Fatalf("respond ask_user_question: %v", err)
	}
	if got, ok := (<-qDone).(map[string]any); !ok || got["outcome"] != "accepted" {
		t.Fatalf("expected accepted ask_user_question outcome, got %#v", got)
	} else {
		ans, _ := got["answers"].(map[string][]string)
		if len(ans["Target env?"]) != 1 || ans["Target env?"][0] != "staging" || len(ans["Checks?"]) != 2 {
			t.Fatalf("unexpected ask_user_question answers: %#v", got["answers"])
		}
	}

	// 3a. x.ai/mcp/elicit -> unsupported schema type (number) MUST decline immediately without emitting interaction.requested
	rawUnsupported, _ := json.Marshal(map[string]any{
		"sessionId": nativeID,
		"requestedSchema": map[string]any{
			"type": "object",
			"properties": map[string]any{
				"retries": map[string]any{"type": "number"},
			},
		},
	})
	unsupRes, err := p.onReverseRequest(owner, "_x.ai/mcp/elicit", rawUnsupported)
	if err != nil {
		t.Fatalf("unsupported elicit returned error: %v", err)
	}
	if m, ok := unsupRes.(map[string]any); !ok || m["action"] != "decline" {
		t.Fatalf("expected immediate {action: decline} for unsupported elicit schema, got %#v", unsupRes)
	}
	select {
	case unexpected := <-reqCh:
		t.Fatalf("expected no interaction.requested for unsupported elicit schema, got %+v", unexpected)
	default:
	}

	// 3b. x.ai/mcp/elicit -> structured string (minLength), string enum, and boolean schema
	elicitDone := make(chan any, 1)
	go func() {
		rawP, _ := json.Marshal(map[string]any{
			"sessionId":  nativeID,
			"serverName": "deploy-mcp",
			"message":    "Configure rollout",
			"requestedSchema": map[string]any{
				"type":     "object",
				"required": []any{"confirm", "region", "tag"},
				"properties": map[string]any{
					"confirm": map[string]any{"type": "boolean", "title": "Confirm rollout"},
					"region":  map[string]any{"type": "string", "enum": []any{"us", "eu"}, "enumNames": []any{"US East", "EU West"}},
					"tag":     map[string]any{"type": "string", "minLength": 3, "maxLength": 16},
				},
			},
		})
		res, rerr := p.onReverseRequest(owner, "_x.ai/mcp/elicit", rawP)
		if rerr != nil {
			elicitDone <- rerr
			return
		}
		elicitDone <- res
	}()
	eReq := <-reqCh
	if len(eReq.Inputs) != 3 {
		t.Fatalf("expected 3 structured elicit inputs, got %+v", eReq.Inputs)
	}
	// Sorted alphabetically: confirm, region, tag.
	if eReq.Inputs[0].ID != "confirm" || eReq.Inputs[0].Type != "single_select" || !eReq.Inputs[0].Required {
		t.Fatalf("unexpected elicit input[0]: %+v", eReq.Inputs[0])
	}
	if eReq.Inputs[1].ID != "region" || eReq.Inputs[1].Type != "single_select" || eReq.Inputs[1].Choices[0].DisplayName != "US East" {
		t.Fatalf("unexpected elicit input[1]: %+v", eReq.Inputs[1])
	}
	if eReq.Inputs[2].ID != "tag" || eReq.Inputs[2].Type != "text" || eReq.Inputs[2].MinimumLength == nil || *eReq.Inputs[2].MinimumLength != 3 {
		t.Fatalf("unexpected elicit input[2]: %+v", eReq.Inputs[2])
	}

	// Invalid submission (tag too short) MUST fail with INVALID_PARAMS and leave interaction pending!
	if _, err := dispatchGrok(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": sessRes.Session.ID, "streamId": sessRes.Session.StreamID, "turnId": "t-p1-1",
		"responseId": "resp-elicit-bad", "interactionId": eReq.InteractionID, "actionId": "submit",
		"values": map[string]any{"confirm": "true", "region": "us", "tag": "ab"},
	}, nil); err == nil {
		t.Fatalf("expected minLength validation failure on elicit submit")
	}

	// Valid submission MUST reconstruct native typed content (bool true, string region/tag).
	if _, err := dispatchGrok(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": sessRes.Session.ID, "streamId": sessRes.Session.StreamID, "turnId": "t-p1-1",
		"responseId": "resp-elicit-ok", "interactionId": eReq.InteractionID, "actionId": "submit",
		"values": map[string]any{"confirm": "true", "region": "eu", "tag": "v1.2.3"},
	}, nil); err != nil {
		t.Fatalf("valid elicit submit failed: %v", err)
	}
	if got, ok := (<-elicitDone).(map[string]any); !ok || got["action"] != "accept" {
		t.Fatalf("expected elicit accept, got %#v", got)
	} else {
		content, _ := got["content"].(map[string]any)
		if content["confirm"] != true || content["region"] != "eu" || content["tag"] != "v1.2.3" {
			t.Fatalf("unexpected reconstructed elicit content: %#v", content)
		}
	}
}

// TestGrokP1_2_InterruptWatchdogForceTerminatesWedgedTurn verifies that a wedged
// Grok turn that ignores session/cancel is force-terminated when the interrupt
// watchdog expires, emitting turn.completed(interrupted), retiring the wedged
// child, and clearing activeTurn so the session is never stuck SESSION_BUSY.
func TestGrokP1_2_InterruptWatchdogForceTerminatesWedgedTurn(t *testing.T) {
	bin := makeFakeGrokWrapper(t, "")
	workDir := t.TempDir()
	grokHome := t.TempDir()

	var mu sync.Mutex
	var stopReasons []string
	var sessionStates []string
	completedCh := make(chan string, 4)

	p, err := NewProxy(ProxyOptions{
		BinaryPath:        bin,
		DataDir:           t.TempDir(),
		InterruptDeadline: 120 * time.Millisecond,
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
			var env struct {
				Data map[string]any `json:"data"`
			}
			_ = json.Unmarshal(raw, &env)
			mu.Lock()
			switch method {
			case proxysdk.NotifyTurnCompleted:
				sr, _ := env.Data["stopReason"].(string)
				stopReasons = append(stopReasons, sr)
				select {
				case completedCh <- sr:
				default:
				}
			case proxysdk.NotifySessionUpdated:
				if st, _ := env.Data["state"].(string); st != "" {
					sessionStates = append(sessionStates, st)
				}
			}
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	if _, err := dispatchGrok(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	sessRaw, err := dispatchGrok(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-wedge",
		"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":    map[string]any{},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var sessRes proxysdk.SessionResult
	_ = json.Unmarshal(sessRaw, &sessRes)

	if _, err := dispatchGrok(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sessRes.Session.ID,
		"streamId":  sessRes.Session.StreamID,
		"turnId":    "t-wedged",
		"input":     []any{map[string]any{"type": "text", "text": "wedge-forever"}},
		"config":    map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start wedged: %v", err)
	}

	// Send turn.interrupt; fake Grok ignores session/cancel, so the 120ms watchdog must fire.
	start := time.Now()
	if _, err := dispatchGrok(t, p, proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": sessRes.Session.ID,
		"streamId":  sessRes.Session.StreamID,
		"turnId":    "t-wedged",
	}, nil); err != nil {
		t.Fatalf("turn.interrupt: %v", err)
	}

	select {
	case sr := <-completedCh:
		if sr != "interrupted" {
			t.Fatalf("expected stopReason 'interrupted' from watchdog, got %q", sr)
		}
		if elapsed := time.Since(start); elapsed > 3*time.Second {
			t.Fatalf("interrupt watchdog took too long: %v", elapsed)
		}
	case <-time.After(4 * time.Second):
		t.Fatal("GROK-P1-2 violation: wedged turn was NOT force-terminated by interrupt watchdog")
	}

	// Verify activeTurn is cleared and session transitioned to stale (never stuck SESSION_BUSY).
	p.mu.Lock()
	sObj := p.sessions[sessRes.Session.ID]
	activeTurn := sObj.activeTurn
	state := sObj.state
	p.mu.Unlock()
	if activeTurn != nil {
		t.Fatalf("expected activeTurn nil after watchdog fire, got %+v", activeTurn)
	}
	if state != "stale" {
		t.Fatalf("expected stale state after wedged child stop, got %q", state)
	}

	// Re-attaching with the same sessionId recovers cleanly onto a fresh child!
	reattachRaw, err := dispatchGrok(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": sessRes.Session.ID,
		"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":    map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("re-attach after interrupt watchdog failed: %v", err)
	}
	var reattachRes proxysdk.SessionResult
	_ = json.Unmarshal(reattachRaw, &reattachRes)
	if reattachRes.Session.State != "idle" {
		t.Fatalf("expected idle session after re-attach, got %q", reattachRes.Session.State)
	}
}
