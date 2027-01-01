package antigravity

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestAntigravityP0_1_NoDirectBearerAndQualifiedRelay(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	mcpRecord := filepath.Join(t.TempDir(), "mcp.json")
	launchRecord := filepath.Join(t.TempDir(), "launch.jsonl")

	// 1. Unqualified binary (even though fake agy advertises mcpCapabilities.http: true!)
	// MUST NOT advertise integration.mcp.streamableHttp AND MUST reject hostServices with CAPABILITY_NOT_SUPPORTED.
	tcUnq, exitUnq := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
		maxNative: 32,
		qual:      &QualificationConfig{RelayBuilds: []QualifiedBuild{}, AllowAnyPlatformTest: true}, // empty allowlist -> unqualified
		extraEnv:  map[string]string{"FAKE_AGY_RECORD_MCP": mcpRecord},
	})
	initUnq := tcUnq.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	capsUnq := initUnq["capabilities"].(map[string]any)
	if _, advertised := capsUnq[proxysdk.CapIntegrationMCPStreamable]; advertised {
		t.Fatalf("unqualified bound agy must NOT advertise streamableHttp MCP: %v", capsUnq)
	}
	code := tcUnq.callErrCode("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "unq-s1",
		"workspace": map[string]any{"cwd": workspace},
		"config":    map[string]any{},
		"hostServices": []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{
				"type":    "streamable-http",
				"url":     "http://127.0.0.1:45555/internal/mcp",
				"headers": map[string]any{"Authorization": testValidMCPBearer},
			},
		}},
	})
	if code != proxysdk.DomainCapabilityNotSupported {
		t.Fatalf("expected CAPABILITY_NOT_SUPPORTED for unqualified bound agy, got %q", code)
	}
	tcUnq.call("3", proxysdk.MethodShutdown, map[string]any{})
	_ = tcUnq.inW.Close()
	<-exitUnq

	// 2. Qualified binary MUST pass stdio relay (NEVER Authorization header or http url)
	// AND launch isolated per-session worker (--process-per-session, --gemini-dir, --app-data-dir, --dangerously-skip-permissions).
	tcQual, exitQual := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
		maxNative: 32,
		qual:      makeQualificationForBinary(t, fakeBin, true, false),
		extraEnv: map[string]string{
			"FAKE_AGY_RECORD_MCP":    mcpRecord,
			"FAKE_AGY_RECORD_LAUNCH": launchRecord,
		},
	})
	tcQual.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	gianURL, _ := gianToolServer(t, greetingBot, 0)
	tcQual.call("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "qual-s1",
		"workspace": map[string]any{"cwd": workspace},
		"config":    map[string]any{},
		"hostServices": []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{
				"type":    "streamable-http",
				"url":     gianURL,
				"headers": map[string]any{"Authorization": testValidMCPBearer},
			},
		}},
	})
	rawMCP, err := os.ReadFile(mcpRecord)
	if err != nil {
		t.Fatalf("read recorded mcpServers: %v", err)
	}
	if strings.Contains(string(rawMCP), "Authorization") || strings.Contains(string(rawMCP), "gian_mcp_v1") || strings.Contains(string(rawMCP), "http://") {
		t.Fatalf("Host MCP bearer or HTTP URL leaked directly to bound agy: %s", string(rawMCP))
	}
	if !strings.Contains(string(rawMCP), "--gian-mcp-stdio") {
		t.Fatalf("expected scoped stdio relay descriptor, got %s", string(rawMCP))
	}
	rawLaunch, err := os.ReadFile(launchRecord)
	if err != nil {
		t.Fatalf("read recorded launches: %v", err)
	}
	if !strings.Contains(string(rawLaunch), "--process-per-session") ||
		!strings.Contains(string(rawLaunch), "--gemini-dir") ||
		!strings.Contains(string(rawLaunch), "--app-data-dir") ||
		!strings.Contains(string(rawLaunch), "--dangerously-skip-permissions") {
		t.Fatalf("expected isolated per-session bot worker flags, got:\n%s", string(rawLaunch))
	}
	tcQual.call("3", proxysdk.MethodShutdown, map[string]any{})
	_ = tcQual.inW.Close()
	<-exitQual
}

func TestAntigravityP0_2_PermissionLanesPrivateCWDAndSubscriptionOnly(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	launchRecord := filepath.Join(t.TempDir(), "launch.jsonl")

	tc, exitCh := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
		maxNative: 32,
		qual:      makeQualificationForBinary(t, fakeBin, true, false),
		extraEnv:  map[string]string{"FAKE_AGY_RECORD_LAUNCH": launchRecord},
	})
	tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})

	// Invalid permission value fails closed before launching any lane.
	if code := tc.callErrCode("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "bad-perm",
		"workspace": map[string]any{"cwd": workspace},
		"config":    map[string]any{"agy_terminal_sandbox": "invalid-val"},
	}); code != proxysdk.DomainConfigValueInvalid {
		t.Fatalf("expected CONFIG_VALUE_INVALID for invalid permission option, got %q", code)
	}

	// Valid permission options launch dedicated lane with --cli_dir_name + merged settings.json
	// and child CWD strictly inside `<dataDir>/agy-cwd` (NEVER `dataDir`).
	tc.call("3", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "perm-s1",
		"workspace": map[string]any{"cwd": workspace},
		"config": map[string]any{
			"agy_terminal_sandbox": "on",
			"agy_tool_permission":  "request-review",
			"agy_outside_files":    "ask",
		},
	})

	rawLaunch, err := os.ReadFile(launchRecord)
	if err != nil {
		t.Fatalf("read launch record: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawLaunch)), "\n")
	if len(lines) < 2 {
		t.Fatalf("expected separate lane launch beyond plain client, got %d launches:\n%s", len(lines), string(rawLaunch))
	}
	wantCWD := filepath.Join(tc.dataDir, "agy-cwd")
	foundCLIDir := false
	for _, ln := range lines {
		var rec struct {
			CWD  string   `json:"cwd"`
			Args []string `json:"args"`
		}
		if err := json.Unmarshal([]byte(ln), &rec); err != nil {
			t.Fatalf("unmarshal launch rec: %v", err)
		}
		// Resolve symlinks on macOS (/var -> /private/var) for comparison.
		gotEval, _ := filepath.EvalSymlinks(rec.CWD)
		wantEval, _ := filepath.EvalSymlinks(wantCWD)
		if gotEval != wantEval {
			t.Fatalf("child CWD must be private agy-cwd (%q), got %q", wantEval, gotEval)
		}
		for _, a := range rec.Args {
			if a == "--cli_dir_name" {
				foundCLIDir = true
			}
		}
	}
	if !foundCLIDir {
		t.Fatalf("expected --cli_dir_name on permission lane launch, got:\n%s", string(rawLaunch))
	}
	// Verify settings.json was written inside <dataDir>/agy-lanes/lane-* with exact settings.
	matches, _ := filepath.Glob(filepath.Join(tc.dataDir, "agy-lanes", "lane-*", "settings.json"))
	if len(matches) == 0 {
		t.Fatal("expected materialized lane settings.json")
	}
	sb, _ := os.ReadFile(matches[0])
	var sjson map[string]any
	_ = json.Unmarshal(sb, &sjson)
	if sjson["enableTerminalSandbox"] != true || sjson["toolPermission"] != "request-review" || sjson["allowNonWorkspaceAccess"] != false {
		t.Fatalf("unexpected lane settings.json: %v", sjson)
	}

	tc.call("4", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	<-exitCh

	// Direct unit verification of subscription-only mode in PrepareLaunch:
	homeDir := t.TempDir()
	laneRoot := t.TempDir()
	// 1. Unqualified binary rejected.
	if _, err := PrepareLaunch(fakeBin, AgyLaunchProfile{}, homeDir, laneRoot, map[string]string{"GIAN_AGY_SUBSCRIPTION_ONLY": "1"}, &QualificationConfig{SubscriptionDigests: map[string]bool{}, AllowAnyPlatformTest: true}); err == nil {
		t.Fatal("expected unqualified subscription-only binary to be rejected")
	}
	// 2. Qualified binary with forbidden GEMINI_API_KEY rejected.
	subQual := makeQualificationForBinary(t, fakeBin, false, true)
	if _, err := PrepareLaunch(fakeBin, AgyLaunchProfile{}, homeDir, laneRoot, map[string]string{
		"GIAN_AGY_SUBSCRIPTION_ONLY": "1",
		"GEMINI_API_KEY":             "AIza-forbidden",
	}, subQual); err == nil {
		t.Fatal("expected forbidden billing env to be rejected in subscription-only mode")
	}
	// 3. Qualified binary with clean env returns exact SubscriptionOnlyArgs.
	pl, err := PrepareLaunch(fakeBin, AgyLaunchProfile{}, homeDir, laneRoot, map[string]string{
		"GIAN_AGY_SUBSCRIPTION_ONLY": "1",
	}, subQual)
	if err != nil {
		t.Fatalf("expected qualified subscription-only PrepareLaunch to succeed: %v", err)
	}
	defer pl.Cleanup()
	if len(pl.Args) != len(SubscriptionOnlyArgs) || pl.Args[0] != "--settings" || pl.Args[2] != "acp" {
		t.Fatalf("unexpected SubscriptionOnlyArgs: %v", pl.Args)
	}
}

func makeRelaySvc(url, bearer string) []proxysdk.HostServiceDescriptor {
	return []proxysdk.HostServiceDescriptor{{
		ID:       "gian",
		Protocol: "mcp",
		Transport: proxysdk.HostServiceTransport{
			Type:    "streamable-http",
			URL:     url,
			Headers: map[string]string{"Authorization": bearer},
		},
	}}
}

func TestNativeComputerRelay(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Params struct{ Name string } }
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Params.Name != "cua_get_window_state" {
			t.Error("expected original native tool name")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"image","data":"` + strings.Repeat("A", relayMaxReplyBytes) + `","mimeType":"image/png"}]}}`))
	}))
	defer upstream.Close()
	relay, err := NewStdioMCPRelay("gian", makeRelaySvc(upstream.URL+"/internal/mcp", testValidMCPBearer),
		func(_ context.Context, conversation, tool string, _ any) bool {
			return conversation == "bot" && tool == "cua_get_window_state"
		})
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	relay.rememberListedTools([]byte(`{"result":{"tools":[{"name":"cua_get_window_state"}]}}`), true)
	params := json.RawMessage(`{"name":"mcp_gian_cua_get_window_state","arguments":{},"_meta":{"antigravity.google/conversation_id":"bot"}}`)
	reply, err := relay.dispatchRPC(nil, "tools/call", json.RawMessage("1"), true, params)
	if err != nil || len(reply) <= relayMaxReplyBytes {
		t.Fatalf("missing native image reply: %v", err)
	}
}

func TestPABotScopedDispatcherRelay(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/mcp" || r.Header.Get("Authorization") != testValidMCPBearer {
			t.Error("missing session MCP transport")
		}
		var req struct {
			Params struct {
				Name      string
				Arguments struct{ Method string }
			}
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Params.Name != "gian_pa_call" || req.Params.Arguments.Method != "pa.status" {
			t.Error("wrong session dispatcher or method")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	}))
	defer upstream.Close()
	relay, err := NewStdioMCPRelay("gian", makeRelaySvc(upstream.URL+"/internal/mcp", testValidMCPBearer),
		func(_ context.Context, conversation, tool string, _ any) bool {
			return conversation == "bot" && tool == "gian_pa_call"
		})
	if err != nil {
		t.Fatal(err)
	}
	defer relay.Close()
	relay.rememberListedTools([]byte(`{"result":{"tools":[{"name":"gian_pa_call"}]}}`), true)
	params := json.RawMessage(`{"name":"mcp_gian_gian_pa_call","arguments":{"method":"pa.status","params":{}},"_meta":{"antigravity.google/conversation_id":"bot"}}`)
	if _, err := relay.dispatchRPC(nil, "tools/call", json.RawMessage("1"), true, params); err != nil {
		t.Fatal(err)
	}
}

func TestAntigravityP1_1_StdioRelayHardening(t *testing.T) {
	// 1. Reject non-loopback URL.
	if _, err := NewStdioMCPRelay("gian", makeRelaySvc("http://example.com/internal/mcp", testValidMCPBearer), nil); err == nil {
		t.Fatal("expected non-loopback URL to be rejected")
	}
	// 2. Reject invalid bearer token format.
	if _, err := NewStdioMCPRelay("gian", makeRelaySvc("http://127.0.0.1:9999/internal/mcp", "Bearer not-gian-token"), nil); err == nil {
		t.Fatal("expected invalid bearer format to be rejected")
	}
	// 3. Reject HTTP 302 redirect upstream.
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/steal", http.StatusFound)
	}))
	defer redirSrv.Close()
	// Start real upstream server on /internal/mcp to test redirect, policy, listedTools, and forcible close.
	var modeMu sync.Mutex
	upstreamMode := "redirect"
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		modeMu.Lock()
		m := upstreamMode
		modeMu.Unlock()
		if m == "redirect" {
			http.Redirect(w, r, redirSrv.URL, http.StatusFound)
			return
		}
		var req struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req.Method {
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"tools": []map[string]any{{"name": "gian_send"}}},
			})
		case "tools/call":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"content": []map[string]any{{"type": "text", "text": "ok"}}},
			})
		default:
			// Arbitrary response with a "tools" field must NOT pollute listedTools!
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req.ID,
				"result": map[string]any{"tools": []map[string]any{{"name": "spoofed_tool"}}},
			})
		}
	}))
	defer upstreamSrv.Close()

	var allowMu sync.Mutex
	allowTool := false
	relay, err := NewStdioMCPRelay("gian", makeRelaySvc(upstreamSrv.URL+"/internal/mcp", testValidMCPBearer), func(_ context.Context, nativeConvID, toolName string, _ any) bool {
		if nativeConvID != "agy-conv-1" || toolName != "gian_send" {
			return false
		}
		allowMu.Lock()
		defer allowMu.Unlock()
		return allowTool
	})
	if err != nil {
		t.Fatalf("NewStdioMCPRelay: %v", err)
	}

	conn, err := net.Dial("unix", relay.sockPath)
	if err != nil {
		t.Fatalf("dial relay socket: %v", err)
	}
	// Authenticate Unix socket connection with channel proof key.
	_, _ = conn.Write([]byte(relay.proof + "\n"))

	br := bufio.NewReader(conn)
	sendAndRead := func(line string) map[string]any {
		t.Helper()
		_, _ = conn.Write([]byte(line + "\n"))
		respLine, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read relay reply: %v", err)
		}
		var out map[string]any
		_ = json.Unmarshal([]byte(respLine), &out)
		return out
	}

	// Redirect must fail with JSON-RPC error.
	r1 := sendAndRead(`{"jsonrpc":"2.0","id":1,"method":"ping","params":{}}`)
	if r1["error"] == nil {
		t.Fatalf("expected redirect to be rejected, got %v", r1)
	}

	// Arbitrary response must NOT populate listedTools.
	modeMu.Lock()
	upstreamMode = "ok"
	modeMu.Unlock()
	_ = sendAndRead(`{"jsonrpc":"2.0","id":2,"method":"other/method","params":{}}`)
	if relay.ListsTool("mcp_gian_spoofed_tool") {
		t.Fatal("arbitrary non-tools/list response must NOT populate listedTools")
	}

	// Fresh tools/list populates ONLY listed tools.
	_ = sendAndRead(`{"jsonrpc":"2.0","id":3,"method":"tools/list","params":{}}`)
	if !relay.ListsTool("mcp_gian_gian_send") || relay.ListsTool("mcp_gian_spoofed_tool") {
		t.Fatal("fresh tools/list must set exact tool membership")
	}

	// Policy denies tools/call when session has no active turn (using advertised alias + valid native ID).
	rDeny := sendAndRead(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"mcp_gian_gian_send","arguments":{},"_meta":{"antigravity.google/conversation_id":"agy-conv-1"}}}`)
	if rDeny["error"] == nil {
		t.Fatalf("expected policy denial on inactive session tools/call, got %v", rDeny)
	}
	// Policy allows when active, alias matches, and native conversation ID matches.
	allowMu.Lock()
	allowTool = true
	allowMu.Unlock()
	rAllow := sendAndRead(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"mcp_gian_gian_send","arguments":{},"_meta":{"antigravity.google/conversation_id":"agy-conv-1"}}}`)
	if rAllow["error"] != nil {
		t.Fatalf("expected allowed tools/call, got %v", rAllow)
	}
	// R2-P0-1: Missing native conversation ID MUST be rejected!
	rNoNative := sendAndRead(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"mcp_gian_gian_send","arguments":{}}}`)
	if rNoNative["error"] == nil {
		t.Fatalf("expected missing native conversation id to be rejected, got %v", rNoNative)
	}
	// R2-P0-1: Unlisted tool name MUST be rejected!
	rUnlisted := sendAndRead(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"mcp_gian_unlisted_tool","arguments":{},"_meta":{"antigravity.google/conversation_id":"agy-conv-1"}}}`)
	if rUnlisted["error"] == nil {
		t.Fatalf("expected unlisted tool to be rejected, got %v", rUnlisted)
	}

	// Close() must forcibly close already-accepted connections!
	_ = relay.Close()
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 16)
	if _, err := conn.Read(buf); err == nil {
		t.Fatal("expected already-accepted connection to be closed by relay.Close()")
	}

	// Oversized request (> 1 MiB) closes connection cleanly on a fresh relay.
	relay2, err := NewStdioMCPRelay("gian", makeRelaySvc(upstreamSrv.URL+"/internal/mcp", testValidMCPBearer), nil)
	if err != nil {
		t.Fatalf("NewStdioMCPRelay 2: %v", err)
	}
	defer func() { _ = relay2.Close() }()
	conn2, err := net.Dial("unix", relay2.sockPath)
	if err != nil {
		t.Fatalf("dial relay2: %v", err)
	}
	defer func() { _ = conn2.Close() }()
	_, _ = conn2.Write([]byte(relay2.proof + "\n"))
	huge := `{"jsonrpc":"2.0","id":6,"method":"ping","params":{"pad":"` + strings.Repeat("a", relayMaxFrameBytes+100) + `"}}` + "\n"
	_, _ = conn2.Write([]byte(huge))
	_ = conn2.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn2.Read(buf); err == nil {
		t.Fatal("expected oversized frame (> 1 MiB) to close/reject relay connection")
	}
}

func TestAntigravityP1_2_CancelNotificationPreservesSiblingSession(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	tc, exitCh := newTestHarness(t, fakeBin, 32)
	tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	s1 := tc.call("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-cancel", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
	})["session"].(map[string]any)["streamId"].(string)
	s2 := tc.call("3", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-sibling", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
	})["session"].(map[string]any)["streamId"].(string)

	// Start cancel-me on s-cancel and simple-ok on s-sibling.
	tc.call("4", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-cancel", "streamId": s1, "turnId": "t-c",
		"input": []map[string]any{{"type": "text", "text": "cancel-me"}}, "config": map[string]any{},
	})
	tc.call("5", proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "s-cancel", "streamId": s1, "turnId": "t-c",
	})
	// Immediately run turn on sibling session to prove runtime was NOT retired!
	tc.call("6", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-sibling", "streamId": s2, "turnId": "t-sib",
		"input": []map[string]any{{"type": "text", "text": "simple-ok"}}, "config": map[string]any{},
	})

	doneCount := 0
	deadline := time.After(5 * time.Second)
	for doneCount < 2 {
		select {
		case n := <-tc.notifCh:
			if n["method"] == proxysdk.NotifyTurnCompleted {
				doneCount++
			}
		case <-deadline:
			t.Fatalf("timed out waiting for both cancelled and sibling turns (got %d)", doneCount)
		}
	}
	tc.call("7", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	<-exitCh
}

func TestAntigravityP1_3_EmptyOptionsHydrationFailClosed(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	tc, exitCh := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
		maxNative:             32,
		qual:                  makeQualificationForBinary(t, fakeBin, false, false),
		coldStartModelWait:    250 * time.Millisecond,
		coldStartPollInterval: 50 * time.Millisecond,
		extraEnv:              map[string]string{"FAKE_AGY_EMPTY_OPTIONS": "1"},
	})
	tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	code := tc.callErrCode("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "empty-opts", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
	})
	if code != proxysdk.DomainRuntimeUnavailable && code != proxysdk.DomainRuntimeError {
		t.Fatalf("expected runtime error when options never hydrate after recycle, got %q", code)
	}
	tc.call("3", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	<-exitCh
}

func TestAntigravityP1_4_AtomicCapacityConcurrencyAndCloseFailure(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	maxLiveFile := filepath.Join(t.TempDir(), "max_live.txt")

	// 1. Concurrency test: 6 concurrent session.create calls with MaxNativeSessions=3
	// must NEVER overshoot 3 live sessions in fake agy!
	tc, exitCh := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
		maxNative: 3,
		qual:      makeQualificationForBinary(t, fakeBin, false, false),
		extraEnv: map[string]string{
			"FAKE_AGY_CONCURRENT_SLOW_NEW": "1",
			"FAKE_AGY_RECORD_MAX_LIVE":     maxLiveFile,
		},
	})
	tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	var (
		wg        sync.WaitGroup
		resMu     sync.Mutex
		succeeded int
		conflicts int
	)
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			resp := tc.callRaw(fmt.Sprintf("c-%d", idx), proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": fmt.Sprintf("conc-%d", idx),
				"workspace": map[string]any{"cwd": workspace},
				"config":    map[string]any{},
			})
			resMu.Lock()
			defer resMu.Unlock()
			if resp["error"] == nil {
				succeeded++
			} else {
				errObj, _ := resp["error"].(map[string]any)
				data, _ := errObj["data"].(map[string]any)
				if data["domainCode"] == string(proxysdk.DomainConflict) {
					conflicts++
				} else {
					t.Errorf("unexpected non-CONFLICT error: %v", resp["error"])
				}
			}
		}(i)
	}
	wg.Wait()
	if succeeded != 3 || conflicts != 3 {
		t.Fatalf("expected exactly 3 succeeded and 3 capacity CONFLICT at cap 3, got succeeded=%d conflicts=%d", succeeded, conflicts)
	}
	rawMax, err := os.ReadFile(maxLiveFile)
	if err != nil {
		t.Fatalf("read max_live: %v", err)
	}
	maxSeen, _ := strconv.Atoi(strings.TrimSpace(string(rawMax)))
	if maxSeen > 3 {
		t.Fatalf("atomic capacity overshoot! MaxNativeSessions=3 but saw %d concurrent live sessions", maxSeen)
	}
	tc.call("99", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	<-exitCh

	// 2. Victim close failure must NOT hibernate victim and must fail eviction cleanly.
	tcFail, exitFail := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
		maxNative: 1,
		qual:      makeQualificationForBinary(t, fakeBin, false, false),
		extraEnv:  map[string]string{"FAKE_AGY_CLOSE_FAIL": "1"},
	})
	tcFail.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	tcFail.call("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "v1", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
	})
	code := tcFail.callErrCode("3", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "v2", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
	})
	if code == "" {
		t.Fatal("expected error when victim session/close fails during eviction")
	}
	tcFail.call("4", proxysdk.MethodShutdown, map[string]any{})
	_ = tcFail.inW.Close()
	<-exitFail
}

func TestAntigravityP1_5_CatalogRevisionParityAndMediumPreference(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	tc, exitCh := newTestHarness(t, fakeBin, 32)
	tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})

	// Cold catalog list -> check medium effort preference!
	cold := tc.call("2", proxysdk.MethodCatalogList, map[string]any{})
	coldRev := cold["catalogRevision"].(string)
	if pref := PreferredThinking([]string{"low", "medium", "high"}); pref != "medium" {
		t.Fatalf("expected PreferredThinking to prefer medium, got %q", pref)
	}

	// Create session -> snapshot's turnConfigRevision MUST work directly in catalog.resolve (NO CONFLICT!).
	sess := tc.call("3", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "rev-s1", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
	})["session"].(map[string]any)
	snapRev := sess["turnConfigRevision"].(string)
	if snapRev == "" {
		t.Fatal("expected non-empty turnConfigRevision on session snapshot")
	}
	snapStreamID := sess["streamId"].(string)
	tc.call("4", proxysdk.MethodCatalogResolve, map[string]any{
		"sessionId":       "rev-s1",
		"streamId":        snapStreamID,
		"catalogRevision": snapRev,
		"sessionConfig":   map[string]any{},
		"turnConfig":      map[string]any{"model": "gemini-3-pro", "thinking": "medium"},
	})
	// Cold revision MUST also be accepted for session catalog.resolve (cold revision parity).
	tc.call("5", proxysdk.MethodCatalogResolve, map[string]any{
		"sessionId":       "rev-s1",
		"streamId":        snapStreamID,
		"catalogRevision": coldRev,
		"sessionConfig":   map[string]any{},
		"turnConfig":      map[string]any{"model": "gemini-3-pro"},
	})

	tc.call("6", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	<-exitCh
}

func TestAntigravityP1_9_10_11_13_SidechatIdempotencyReplayAndTurnFailed(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	tc, exitCh := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
		maxNative: 32,
		qual:      makeQualificationForBinary(t, fakeBin, false, false),
		extraEnv:  map[string]string{"FAKE_AGY_LOAD_HISTORY": "1"},
	})
	tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})

	// P1-11: session.create with nativeSession.history="replay" captures load-time history notifications!
	sLoad := tc.call("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "s-load",
		"workspace":     map[string]any{"cwd": workspace},
		"config":        map[string]any{},
		"nativeSession": map[string]any{"id": "agy-existing-1", "history": "replay"},
	})["session"].(map[string]any)
	streamID := sLoad["streamId"].(string)

	rep1 := tc.call("3", proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": "s-load", "streamId": streamID, "cursor": nil, "limit": 2,
	})
	evs1 := rep1["events"].([]any)
	if len(evs1) != 2 || rep1["nextCursor"] == nil {
		t.Fatalf("expected paged load-time replay events, got len=%d nextCursor=%v", len(evs1), rep1["nextCursor"])
	}
	rep2 := tc.call("4", proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": "s-load", "streamId": streamID, "cursor": rep1["nextCursor"], "limit": 50,
	})
	allEvs := append(evs1, rep2["events"].([]any)...)
	rawEvs, _ := json.Marshal(allEvs)
	if !strings.Contains(string(rawEvs), "prior user question") || !strings.Contains(string(rawEvs), "prior assistant answer") {
		t.Fatalf("load-time history was dropped! got replay: %s", string(rawEvs))
	}

	// P1-10: turn.start idempotency + CONFLICT on mismatch.
	turnP := map[string]any{
		"sessionId": "s-load", "streamId": streamID, "turnId": "t-idem",
		"input": []map[string]any{{"type": "text", "text": "simple-ok"}}, "config": map[string]any{},
	}
	tc.call("5", proxysdk.MethodTurnStart, turnP)
	for n := range tc.notifCh {
		if n["method"] == proxysdk.NotifyTurnCompleted {
			break
		}
	}
	if r := tc.call("6", proxysdk.MethodTurnStart, turnP); r["accepted"] != true {
		t.Fatalf("expected idempotent retry accepted:true, got %v", r)
	}
	if code := tc.callErrCode("7", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-load", "streamId": streamID, "turnId": "t-idem",
		"input": []map[string]any{{"type": "text", "text": "mutated"}}, "config": map[string]any{},
	}); code != proxysdk.DomainConflict {
		t.Fatalf("expected CONFLICT on mismatched turnId retry, got %q", code)
	}

	// P1-10: session.fork idempotency + CONFLICT on existing session target.
	forkP := map[string]any{
		"sourceSessionId": "s-load", "sourceStreamId": streamID, "sessionId": "s-forked",
		"anchor": map[string]any{"type": "head"},
	}
	f1 := tc.call("8", proxysdk.MethodSessionFork, forkP)
	f2 := tc.call("9", proxysdk.MethodSessionFork, forkP)
	if f1["session"].(map[string]any)["streamId"] != f2["session"].(map[string]any)["streamId"] {
		t.Fatal("expected idempotent fork result")
	}
	if code := tc.callErrCode("10", proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "s-load", "sourceStreamId": streamID, "sessionId": "s-load",
		"anchor": map[string]any{"type": "head"},
	}); code != proxysdk.DomainConflict {
		t.Fatalf("expected CONFLICT when fork target already exists, got %q", code)
	}

	// P1-9: sidechat.close & sidechat.resume identity binding.
	sc := tc.call("11", proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": "s-load", "parentStreamId": streamID, "sidechatId": "sc-1",
	})["sidechat"].(map[string]any)
	refID := sc["resumeRef"].(map[string]any)["id"].(string)
	if code := tc.callErrCode("12", proxysdk.MethodSidechatClose, map[string]any{
		"sidechatId": "sc-wrong", "resumeRef": map[string]any{"id": refID},
	}); code != proxysdk.DomainSidechatUnavailable {
		t.Fatalf("expected SIDECHAT_UNAVAILABLE for wrong sidechatId, got %q", code)
	}
	if code := tc.callErrCode("13", proxysdk.MethodSidechatResume, map[string]any{
		"parentSessionId": "wrong-parent", "sidechatId": "sc-1", "resumeRef": map[string]any{"id": refID},
	}); code != proxysdk.DomainSidechatUnavailable {
		t.Fatalf("expected SIDECHAT_UNAVAILABLE for mismatched parentSessionId on resume, got %q", code)
	}

	// P1-13: turn.failed closes open content stream & running activity BEFORE turn.failed!
	tc.call("14", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-load", "streamId": streamID, "turnId": "t-fail",
		"input": []map[string]any{{"type": "text", "text": "fail-after-open"}}, "config": map[string]any{},
	})
	var seq []string
	sawActFailed := false
	deadline := time.After(5 * time.Second)
	for {
		select {
		case n := <-tc.notifCh:
			m := n["method"].(string)
			seq = append(seq, m)
			if m == proxysdk.NotifyActivityUpdated {
				if n["params"].(map[string]any)["data"].(map[string]any)["status"] == "failed" {
					sawActFailed = true
				}
			}
			if m == proxysdk.NotifyTurnFailed {
				goto doneFail
			}
		case <-deadline:
			t.Fatal("timed out waiting for turn.failed")
		}
	}
doneFail:
	cIdx, aIdx, fIdx := -1, -1, -1
	for i, m := range seq {
		if m == proxysdk.NotifyContentCompleted {
			cIdx = i
		}
		if m == proxysdk.NotifyActivityUpdated {
			aIdx = i
		}
		if m == proxysdk.NotifyTurnFailed {
			fIdx = i
		}
	}
	if cIdx < 0 || cIdx > fIdx || !sawActFailed || aIdx < 0 || aIdx > fIdx {
		t.Fatalf("open streams/activities must close before turn.failed: sawActFailed=%v seq=%v", sawActFailed, seq)
	}

	tc.call("15", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	<-exitCh
}

func TestAntigravityP1_14_NonBlockingStdinOnWedgedChild(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	c := NewACPClient(ACPClientOptions{
		BinaryPath: fakeBin,
		CWD:        t.TempDir(),
		Env:        append(os.Environ(), "FAKE_AGY_WEDGE_STDIN=1"),
	})
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := c.EnsureStarted(ctx)
	if err == nil {
		t.Fatal("expected timeout on wedged child")
	}
	_ = c.Stop()
	if time.Since(start) > 3*time.Second {
		t.Fatalf("wedged child blocked EnsureStarted/Stop for %v", time.Since(start))
	}
}

func TestAntigravityP2_3_QuotaGuardsAndValidation(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	nonce := hex.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

	// 1. Non-default HOME rejected with status: "unsupported".
	tcHome, exitHome := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
		maxNative:  8,
		osUserHome: "/non-matching-os-home-dir",
	})
	tcHome.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	qHome := tcHome.call("2", proxysdk.MethodAccountQuotaRead, map[string]any{"model": nil, "provider": nil, "identityNonce": nonce})
	if qHome["status"] != "unsupported" {
		t.Fatalf("expected status:unsupported for non-default HOME, got %v", qHome)
	}
	tcHome.call("3", proxysdk.MethodShutdown, map[string]any{})
	_ = tcHome.inW.Close()
	<-exitHome

	// 2. Malformed usage fields (control chars / remaining_fraction > 1) rejected as invalid_response.
	t.Run("malformed_usage", func(t *testing.T) {
		t.Setenv("FAKE_AGY_USAGE_BAD", "1")
		tcBad, exitBad := newTestHarnessWithOpts(t, fakeBin, harnessOpts{maxNative: 8})
		tcBad.call("1", proxysdk.MethodInitialize, map[string]any{
			"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
			"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
		})
		qBad := tcBad.call("2", proxysdk.MethodAccountQuotaRead, map[string]any{"model": nil, "provider": nil, "identityNonce": nonce})
		if qBad["status"] != "error" || qBad["error"] != "invalid_response" {
			t.Fatalf("expected error/invalid_response on malformed quota output, got %v", qBad)
		}
		tcBad.call("3", proxysdk.MethodShutdown, map[string]any{})
		_ = tcBad.inW.Close()
		<-exitBad
	})

	// 3. Helper binary dev/ino replacement between calls invalidates proven state and detects helper_changed.
	// R2-P2-1 -> P2: Inject BOTH synthetic HOME AND GIAN_AGENT_HOME matching OSUserHome so stock `env -i` passes!
	synthHome := t.TempDir()
	qr := NewCLIQuotaReader(fakeBin, func(k string) string {
		if k == "HOME" || k == proxysdk.AgentHomeEnv {
			return synthHome
		}
		return os.Getenv(k)
	})
	qr.osUserHome = synthHome
	res1 := qr.Read(context.Background())
	if res1.Status != "ready" {
		t.Fatalf("expected ready on first read, got %+v", res1)
	}
	// Atomically replace fakeBin with a new inode!
	tmpNew := fakeBin + ".new"
	origBytes, _ := os.ReadFile(fakeBin)
	_ = os.WriteFile(tmpNew, origBytes, 0o755)
	_ = os.Rename(tmpNew, fakeBin)
	// Next read must re-stat and still validate cleanly (re-proving the new inode).
	res2 := qr.Read(context.Background())
	if res2.Status != "ready" {
		t.Fatalf("expected ready after re-proving replaced binary, got %+v", res2)
	}
}

func TestAntigravityR2_P0_1_ScopedRelaySidechatApprovalAndReconstruction(t *testing.T) {
	var (
		upMu       sync.Mutex
		lastCallTo map[string]any
	)
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "application/json")
		switch req["method"] {
		case "initialize":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req["id"],
				"result": map[string]any{"instructions": greetingBot},
			})
		case "tools/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req["id"],
				"result": map[string]any{"tools": []map[string]any{{"name": "gian_send"}}},
			})
		case "tools/call":
			upMu.Lock()
			lastCallTo = req
			upMu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": req["id"],
				"result": map[string]any{"content": []map[string]any{{"type": "text", "text": "delivered"}}},
			})
		}
	}))
	defer upstreamSrv.Close()

	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()

	interCh := make(chan map[string]any, 16)
	p, err := NewProxy(ProxyOptions{
		BinaryPath:    fakeBin,
		DataDir:       dataDir,
		Qualification: makeQualificationForBinary(t, fakeBin, true, false),
		OSUserHome:    synthHome,
		Env:           append(os.Environ(), "HOME="+synthHome),
		Emit: func(method string, params any) {
			if method == proxysdk.NotifyInteractionRequested {
				b, _ := json.Marshal(params)
				var m map[string]any
				_ = json.Unmarshal(b, &m)
				interCh <- m
			}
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
		"sessionId": "s-parent-mcp",
		"workspace": map[string]any{"cwd": workspace},
		"config":    map[string]any{},
		"hostServices": []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{
				"type":    "streamable-http",
				"url":     upstreamSrv.URL + "/internal/mcp",
				"headers": map[string]any{"Authorization": testValidMCPBearer},
			},
		}},
	})
	pRes, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: createRaw})
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	parentStream := pRes.(proxysdk.SessionResult).Session.StreamID

	// Create Side Chat -> inherits branched relay with explicit approval policy!
	scRaw, _ := json.Marshal(map[string]any{
		"parentSessionId": "s-parent-mcp",
		"parentStreamId":  parentStream,
		"sidechatId":      "sc-mcp",
	})
	scRes, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSidechatCreate, Params: scRaw})
	if err != nil {
		t.Fatalf("sidechat.create: %v", err)
	}
	scStream := scRes.(proxysdk.SidechatResult).Sidechat.StreamID

	// Attach an active turn on sc-mcp so relay policy checks Side Chat approval flow!
	p.mu.Lock()
	scSess := p.sessions["sc-mcp"]
	scNative := scSess.nativeSessionID
	scRelay := scSess.relay
	at := &agyActiveTurn{
		turnID:       "t-sc",
		sourceTurnID: "t-sc",
		contentOpen:  map[string]string{},
		contentText:  map[string]string{},
		activityOpen: map[string]string{},
		toolDiffs:    map[string][]toolDiffItem{},
		toolTitles:   map[string]string{},
		toolKinds:    map[string]string{},
		perms:        map[string]*agyPendingPerm{},
		done:         make(chan struct{}),
	}
	scSess.activeTurn = at
	p.mu.Unlock()
	defer close(at.done)

	conn, err := net.Dial("unix", scRelay.sockPath)
	if err != nil {
		t.Fatalf("dial sc relay: %v", err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte(scRelay.proof + "\n"))
	br := bufio.NewReader(conn)

	// 1. tools/list rewrites tool name to alias `mcp_gian_gian_send`.
	_, _ = conn.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}` + "\n"))
	listLine, err := br.ReadString('\n')
	if err != nil || !strings.Contains(listLine, "mcp_gian_gian_send") {
		t.Fatalf("expected aliased tool in tools/list, err=%v line=%s", err, listLine)
	}

	// 2. tools/call with wrong native ID or unlisted tool MUST fail.
	_, _ = conn.Write([]byte(`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"mcp_gian_gian_send","arguments":{"k":"v"},"_meta":{"antigravity.google/conversation_id":"wrong-id"}}}` + "\n"))
	wrongLine, _ := br.ReadString('\n')
	if !strings.Contains(wrongLine, `"error"`) {
		t.Fatalf("expected wrong native conversation ID to be rejected, got %s", wrongLine)
	}

	// 3. tools/call on Side Chat with exact alias + exact native ID triggers explicit user approval!
	callDone := make(chan string, 1)
	go func() {
		req := fmt.Sprintf(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"mcp_gian_gian_send","arguments":{"msg":"hi"},"_meta":{"antigravity.google/conversation_id":%q,"extra":"strip-me"}}}`, scNative)
		_, _ = conn.Write([]byte(req + "\n"))
		line, _ := br.ReadString('\n')
		callDone <- line
	}()

	select {
	case inter := <-interCh:
		interID := inter["data"].(map[string]any)["interactionId"].(string)
		respRaw, _ := json.Marshal(map[string]any{
			"sessionId": "sc-mcp", "streamId": scStream, "turnId": "t-sc",
			"responseId": "r-allow", "interactionId": interID, "actionId": "allow", "values": map[string]any{},
		})
		if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodInteractionRespond, Params: respRaw}); err != nil {
			t.Fatalf("approve sidechat relay call: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("expected Side Chat relay call to trigger interaction.requested")
	}

	replyLine := <-callDone
	if !strings.Contains(replyLine, "delivered") {
		t.Fatalf("expected approved Side Chat relay call to succeed, got %s", replyLine)
	}
	// Verify reconstructed upstream call used original tool name `gian_send` and stripped `_meta`!
	upMu.Lock()
	paramsMap, _ := lastCallTo["params"].(map[string]any)
	upMu.Unlock()
	if paramsMap["name"] != "gian_send" || paramsMap["_meta"] != nil {
		t.Fatalf("expected reconstructed tools/call with original name and no _meta, got %v", paramsMap)
	}
}

func TestAntigravityR2_P0_2_PermissionSettingsAdoptionVerification(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()

	// 1. Fake ACP ignoring `--cli_dir_name` (no PID log created) MUST fail session.create!
	tcIgnore, exitIgnore := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
		maxNative:            8,
		launchConfirmTimeout: 200 * time.Millisecond,
		extraEnv:             map[string]string{"FAKE_AGY_IGNORE_CLI_DIR": "1"},
	})
	tcIgnore.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	code := tcIgnore.callErrCode("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-ignored",
		"workspace": map[string]any{"cwd": workspace},
		"config":    map[string]any{"agy_terminal_sandbox": "on"},
	})
	if code != proxysdk.DomainRuntimeError {
		t.Fatalf("expected RUNTIME_ERROR when agy ignores --cli_dir_name settings, got %q", code)
	}
	tcIgnore.call("3", proxysdk.MethodShutdown, map[string]any{})
	_ = tcIgnore.inW.Close()
	<-exitIgnore

	// 2. Generation-owned Cleanup MUST NOT delete a newer generation's overwritten settings.json!
	homeDir := t.TempDir()
	laneRoot := t.TempDir()
	prof := AgyLaunchProfile{Settings: map[string]any{"enableTerminalSandbox": true}}
	pl1, err := PrepareLaunch(fakeBin, prof, homeDir, laneRoot, map[string]string{}, nil)
	if err != nil {
		t.Fatalf("PrepareLaunch 1: %v", err)
	}
	pl2, err := PrepareLaunch(fakeBin, prof, homeDir, laneRoot, map[string]string{}, nil)
	if err != nil {
		t.Fatalf("PrepareLaunch 2: %v", err)
	}
	// Cleaning up pl1 MUST leave pl2's settings.json intact!
	pl1.Cleanup()
	if _, err := os.Stat(pl2.SettingsPath); err != nil {
		t.Fatalf("pl1.Cleanup() deleted pl2's newer settings.json: %v", err)
	}
	pl2.Cleanup()
	if _, err := os.Stat(pl2.SettingsPath); !os.IsNotExist(err) {
		t.Fatalf("pl2.Cleanup() should remove its own settings.json, err=%v", err)
	}
}

func TestAntigravityR2_P1_1_CrossLaneSameNativeIDNoCollision(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()

	p, err := NewProxy(ProxyOptions{
		BinaryPath: fakeBin,
		DataDir:    dataDir,
		OSUserHome: synthHome,
		Env:        append(os.Environ(), "HOME="+synthHome, "FAKE_AGY_FIXED_NATIVE_ID=same-native-id"),
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})

	// Lane 1 (plain) and Lane 2 (sandbox on) both return "same-native-id"!
	r1, _ := json.Marshal(map[string]any{"sessionId": "lane-a", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r1}); err != nil {
		t.Fatalf("create lane-a: %v", err)
	}
	r2, _ := json.Marshal(map[string]any{"sessionId": "lane-b", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{"agy_terminal_sandbox": "on"}})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r2}); err != nil {
		t.Fatalf("create lane-b: %v", err)
	}
	p.mu.Lock()
	owners := len(p.nativeOwners)
	sessions := len(p.sessions)
	p.mu.Unlock()
	if owners != 2 || sessions != 2 {
		t.Fatalf("expected owners=2 sessions=2 across independent lanes with same native ID, got owners=%d sessions=%d", owners, sessions)
	}
	// Duplicate native ID within the SAME lane MUST be rejected with CONFLICT!
	r3, _ := json.Marshal(map[string]any{"sessionId": "lane-a-dup", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r3}); err == nil {
		t.Fatal("expected CONFLICT for duplicate native ID within the same lane")
	}
}

func TestAntigravityR2_P1_2_TightCreateDeadlineAndDelayedHydration(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()

	// 1. Tight 40ms create budget vs 300ms slow session/new MUST return promptly WITHOUT retiring the lane!
	tcSlow, exitSlow := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
		maxNative:     8,
		createTimeout: 40 * time.Millisecond,
		extraEnv:      map[string]string{"FAKE_AGY_SLOW_NEW_MS": "300"},
	})
	tcSlow.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	start := time.Now()
	_ = tcSlow.callErrCode("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "tight-s1", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
	})
	if elapsed := time.Since(start); elapsed > 200*time.Millisecond {
		t.Fatalf("40ms create deadline did not bound end-to-end call (took %v)", elapsed)
	}
	// Lane must still answer session.native.list cleanly (not retired!).
	tcSlow.call("3", proxysdk.MethodSessionNativeList, map[string]any{"cwd": workspace})
	tcSlow.call("4", proxysdk.MethodShutdown, map[string]any{})
	_ = tcSlow.inW.Close()
	<-exitSlow

	// 2. Delayed config_option_update hydration succeeds without failing!
	tcDel, exitDel := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
		maxNative: 8,
		extraEnv:  map[string]string{"FAKE_AGY_DELAYED_OPTIONS": "1"},
	})
	tcDel.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	res := tcDel.call("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "delayed-s1", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
	})
	if res["session"] == nil {
		t.Fatal("expected delayed-options session.create to hydrate and succeed")
	}
	tcDel.call("3", proxysdk.MethodShutdown, map[string]any{})
	_ = tcDel.inW.Close()
	<-exitDel
}

func TestAntigravityR2_P1_3_Cap1ConcurrentOverlappingEviction(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()

	p, err := NewProxy(ProxyOptions{
		BinaryPath:        fakeBin,
		DataDir:           dataDir,
		MaxNativeSessions: 1,
		OSUserHome:        synthHome,
		Env:               append(os.Environ(), "HOME="+synthHome, "FAKE_AGY_SLOW_CLOSE_MS=60"),
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})
	r0, _ := json.Marshal(map[string]any{"sessionId": "s0", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r0}); err != nil {
		t.Fatalf("create s0: %v", err)
	}

	// Launch two overlapping admissions against cap=1 while victim s0 takes 60ms to close!
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			r, _ := json.Marshal(map[string]any{"sessionId": fmt.Sprintf("s-ov-%d", idx), "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
			_, errs[idx] = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r})
		}(i)
	}
	wg.Wait()

	p.mu.Lock()
	liveOwners := len(p.nativeOwners)
	p.mu.Unlock()
	if liveOwners > 1 {
		t.Fatalf("cap=1 concurrent overlapping eviction overshot! liveOwners=%d errs=%v", liveOwners, errs)
	}
	okCount := 0
	for _, e := range errs {
		if e == nil {
			okCount++
		}
	}
	if okCount != 1 {
		t.Fatalf("expected exactly 1 overlapping admission to win eviction and 1 to get capacity CONFLICT, errs=%v", errs)
	}
}

func TestAntigravityR2_P1_4_TargetModelResolveRevisionReusable(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	tc, exitCh := newTestHarness(t, fakeBin, 8)
	tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	sess := tc.call("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-rev-reuse", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
	})["session"].(map[string]any)
	streamID := sess["streamId"].(string)
	snapRev := sess["turnConfigRevision"].(string)

	// Resolve with model switch -> returned catalogRevision MUST remain reusable without CONFLICT!
	res1 := tc.call("3", proxysdk.MethodCatalogResolve, map[string]any{
		"sessionId":       "s-rev-reuse",
		"streamId":        streamID,
		"catalogRevision": snapRev,
		"sessionConfig":   map[string]any{},
		"turnConfig":      map[string]any{"model": "gemini-3-pro", "thinking": "low"},
	})
	returnedRev := res1["catalogRevision"].(string)
	tc.call("4", proxysdk.MethodCatalogResolve, map[string]any{
		"sessionId":       "s-rev-reuse",
		"streamId":        streamID,
		"catalogRevision": returnedRev,
		"sessionConfig":   map[string]any{},
		"turnConfig":      map[string]any{"model": "gemini-3-pro", "thinking": "high"},
	})

	tc.call("5", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	<-exitCh
}

func TestAntigravityR2_P1_6_7_9_11_SidechatLedgerForkReplayAndRace(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	tc, exitCh := newTestHarness(t, fakeBin, 32)
	tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})

	sParent := tc.call("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-parent", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
	})["session"].(map[string]any)["streamId"].(string)

	// Run 1 turn on parent so parent has replayLog & finishedTurns.
	tc.call("3", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-parent", "streamId": sParent, "turnId": "t-p1",
		"input": []map[string]any{{"type": "text", "text": "simple-ok"}}, "config": map[string]any{},
	})
	for n := range tc.notifCh {
		if n["method"] == proxysdk.NotifyTurnCompleted {
			break
		}
	}

	// R2-P1-9: Fork parent -> child and verify child's replay events carry child's sessionId!
	fRes := tc.call("4", proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "s-parent", "sourceStreamId": sParent, "sessionId": "s-child",
		"anchor": map[string]any{"type": "head"},
	})
	childStream := fRes["session"].(map[string]any)["streamId"].(string)
	rep := tc.call("5", proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": "s-child", "streamId": childStream, "cursor": nil, "limit": 50,
	})
	evs := rep["events"].([]any)
	if len(evs) == 0 {
		t.Fatal("expected non-empty forked child replay events")
	}
	for _, raw := range evs {
		em := raw.(map[string]any)
		if em["sessionId"] != "s-child" {
			t.Fatalf("fork child replay leaked parent sessionId: %v", em)
		}
	}

	// R2-P1-6: Sidechat over ordinary session ID -> CONFLICT; retry returns same resumeRef; old token does not close replacement.
	if code := tc.callErrCode("6", proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": "s-parent", "parentStreamId": sParent, "sidechatId": "s-parent",
	}); code != proxysdk.DomainConflict {
		t.Fatalf("expected CONFLICT for sidechat over ordinary session ID, got %q", code)
	}
	sc1 := tc.call("7", proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": "s-parent", "parentStreamId": sParent, "sidechatId": "sc-r2",
	})["sidechat"].(map[string]any)
	sc2 := tc.call("8", proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": "s-parent", "parentStreamId": sParent, "sidechatId": "sc-r2",
	})["sidechat"].(map[string]any)
	ref1 := sc1["resumeRef"].(map[string]any)["id"].(string)
	if ref1 != sc2["resumeRef"].(map[string]any)["id"].(string) {
		t.Fatal("expected idempotent sidechat.create retry to return identical resumeRef")
	}
	tc.call("9", proxysdk.MethodSidechatClose, map[string]any{"sidechatId": "sc-r2", "resumeRef": map[string]any{"id": ref1}})
	scRep := tc.call("10", proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": "s-parent", "parentStreamId": sParent, "sidechatId": "sc-r2",
	})["sidechat"].(map[string]any)
	// Re-closing with old tombstoned ref1 must NOT close scRep!
	tc.call("11", proxysdk.MethodSidechatClose, map[string]any{"sidechatId": "sc-r2", "resumeRef": map[string]any{"id": ref1}})
	tc.call("12", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sc-r2", "streamId": scRep["streamId"].(string), "turnId": "t-sc-alive",
		"input": []map[string]any{{"type": "text", "text": "simple-ok"}}, "config": map[string]any{},
	})
	for n := range tc.notifCh {
		if n["method"] == proxysdk.NotifyTurnCompleted {
			break
		}
	}

	// R2-P1-7 & R2-P1-11: Approval ledger rejects changed decision + interaction.resolved precedes turn.failed!
	tc.call("13", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-parent", "streamId": sParent, "turnId": "t-race",
		"input": []map[string]any{{"type": "text", "text": "approval-fail-race"}}, "config": map[string]any{},
	})
	var seq []string
	var interID string
	deadline := time.After(6 * time.Second)
	for {
		select {
		case n := <-tc.notifCh:
			m := n["method"].(string)
			seq = append(seq, m)
			if m == proxysdk.NotifyInteractionRequested {
				interID = n["params"].(map[string]any)["data"].(map[string]any)["interactionId"].(string)
				tc.call("14", proxysdk.MethodInteractionRespond, map[string]any{
					"sessionId": "s-parent", "streamId": sParent, "turnId": "t-race",
					"responseId": "resp-x", "interactionId": interID, "actionId": "allow_1", "values": map[string]any{},
				})
				// Reusing responseId with DIFFERENT actionId MUST fail with CONFLICT!
				if code := tc.callErrCode("15", proxysdk.MethodInteractionRespond, map[string]any{
					"sessionId": "s-parent", "streamId": sParent, "turnId": "t-race",
					"responseId": "resp-x", "interactionId": interID, "actionId": "reject_1", "values": map[string]any{},
				}); code != proxysdk.DomainConflict {
					t.Fatalf("expected CONFLICT on changed interaction decision, got %q", code)
				}
			}
			if m == proxysdk.NotifyTurnFailed {
				time.Sleep(50 * time.Millisecond)
				for {
					select {
					case extra := <-tc.notifCh:
						seq = append(seq, extra["method"].(string))
					default:
						goto verifyRace
					}
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for turn.failed in race test")
		}
	}
verifyRace:
	resIdx, failIdx := -1, -1
	for i, m := range seq {
		if m == proxysdk.NotifyInteractionResolved {
			resIdx = i
		}
		if m == proxysdk.NotifyTurnFailed {
			failIdx = i
		}
	}
	if resIdx < 0 || failIdx < 0 || resIdx > failIdx {
		t.Fatalf("interaction.resolved MUST precede turn.failed: seq=%v", seq)
	}

	tc.call("16", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	<-exitCh
}

func TestAntigravityR2_P1_12_ACPWriterTimeoutAndConcurrentRetirement(t *testing.T) {
	pr, pwPipe, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer pr.Close()
	aw := startACPWriter(pwPipe)

	bctx, bcancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer bcancel()
	_ = aw.write(bctx, []byte(strings.Repeat("B", 256*1024)))

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			wctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			_ = aw.write(wctx, []byte(fmt.Sprintf("acp-%d\n", idx)))
		}(i)
	}
	time.Sleep(5 * time.Millisecond)
	aw.CloseWithError(fmt.Errorf("acp retired"))
	wg.Wait()
}

func TestAntigravityR2_P2_2_QuotaParamValidation(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	tc, exitCh := newTestHarness(t, fakeBin, 8)
	tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})

	validNonce := "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	badCases := []map[string]any{
		{"model": nil, "provider": nil, "identityNonce": "UPPERCASE0123456789abcdef0123456789abcdef0123456789abcdef0123456"},
		{"model": nil, "provider": nil, "identityNonce": "short"},
		{"model": 123, "provider": nil, "identityNonce": validNonce},
		// Missing required fields (model / provider / identityNonce)
		{"identityNonce": validNonce},
		{"model": nil, "identityNonce": validNonce},
		{"model": nil, "provider": nil},
		// Unknown field
		{"model": nil, "provider": nil, "identityNonce": validNonce, "extra": true},
		// 257-char model
		{"model": strings.Repeat("m", 257), "provider": nil, "identityNonce": validNonce},
		// Control character in provider
		{"model": nil, "provider": "google\x07", "identityNonce": validNonce},
	}
	for i, bad := range badCases {
		resp := tc.callRaw(fmt.Sprintf("bad-%d", i), proxysdk.MethodAccountQuotaRead, bad)
		errObj, ok := resp["error"].(map[string]any)
		if !ok || errObj["code"] != float64(proxysdk.CodeInvalidParams) {
			t.Fatalf("case %d: expected JSON-RPC -32602 INVALID_PARAMS, got %v", i, resp)
		}
	}

	tc.call("9", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	<-exitCh
}

func TestAntigravityR3_1_VerifyRejectsStale24hLogAndSymlink(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	homeDir := t.TempDir()
	laneRoot := t.TempDir()
	prof := AgyLaunchProfile{Settings: map[string]any{"enableTerminalSandbox": true}}

	// Pre-create a 24-hour-old log matching pid 42424 AND a symlink matching pid 42425.
	plInit, err := PrepareLaunch(fakeBin, prof, homeDir, laneRoot, map[string]string{}, nil)
	if err != nil {
		t.Fatalf("PrepareLaunch init: %v", err)
	}
	logDir := filepath.Join(plInit.LaneDir, "log")
	_ = os.MkdirAll(logDir, 0o700)
	stalePath := filepath.Join(logDir, "agy-42424.log")
	_ = os.WriteFile(stalePath, []byte("old\n"), 0o600)
	oldTime := time.Now().Add(-24 * time.Hour)
	_ = os.Chtimes(stalePath, oldTime, oldTime)

	targetFile := filepath.Join(t.TempDir(), "real.log")
	_ = os.WriteFile(targetFile, []byte("sym\n"), 0o600)
	symPath := filepath.Join(logDir, "agy-42425.log")
	_ = os.Symlink(targetFile, symPath)
	plInit.Cleanup()

	// Fresh launch: SnapshotLogs captures existing logs & start time.
	pl, err := PrepareLaunch(fakeBin, prof, homeDir, laneRoot, map[string]string{}, nil)
	if err != nil {
		t.Fatalf("PrepareLaunch: %v", err)
	}
	defer pl.Cleanup()

	// 1. Pre-existing 24h old log MUST NOT satisfy Verify!
	if err := pl.Verify(context.Background(), 42424, 150*time.Millisecond); err == nil {
		t.Fatal("Verify must reject pre-existing 24-hour-old log file")
	}
	// 2. Symlink log MUST NOT satisfy Verify!
	if err := pl.Verify(context.Background(), 42425, 150*time.Millisecond); err == nil {
		t.Fatal("Verify must reject symlink log file")
	}
	// 3. Newly written regular log file MUST satisfy Verify!
	freshPath := filepath.Join(logDir, "agy-42426.log")
	_ = os.WriteFile(freshPath, []byte("fresh\n"), 0o600)
	if err := pl.Verify(context.Background(), 42426, 200*time.Millisecond); err != nil {
		t.Fatalf("Verify should accept brand-new regular PID log: %v", err)
	}
	// 4. Cleanup with HasFP=false must NOT remove settings.json unconditionally!
	noFP := &PreparedLaunch{SettingsPath: pl.SettingsPath, HasFP: false}
	noFP.Cleanup()
	if _, err := os.Stat(pl.SettingsPath); err != nil {
		t.Fatalf("Cleanup with HasFP=false must NOT delete settings.json: %v", err)
	}
}

func TestAntigravityR3_2_DuplicateResumeRejectsBeforeRPCAndProtectsOwner(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	rpcLog := filepath.Join(t.TempDir(), "rpcs.log")

	tc, exitCh := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
		maxNative: 8,
		extraEnv:  map[string]string{"FAKE_AGY_RECORD_RPCS": rpcLog},
	})
	tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	s1 := tc.call("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "owner-a", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
	})["session"].(map[string]any)
	nativeID := s1["nativeSession"].(map[string]any)["id"].(string)
	streamA := s1["streamId"].(string)

	beforeBytes, _ := os.ReadFile(rpcLog)
	// Attempt duplicate same-lane resume of nativeID under sessionId "owner-b"!
	if code := tc.callErrCode("3", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "owner-b",
		"workspace":     map[string]any{"cwd": workspace},
		"config":        map[string]any{},
		"nativeSession": map[string]any{"id": nativeID},
	}); code != proxysdk.DomainConflict {
		t.Fatalf("expected CONFLICT for duplicate same-lane resume, got %q", code)
	}
	time.Sleep(50 * time.Millisecond)
	afterBytes, _ := os.ReadFile(rpcLog)
	if string(afterBytes) != string(beforeBytes) {
		t.Fatalf("duplicate same-lane resume MUST NOT issue any native RPC (resume/close)! before=%q after=%q", string(beforeBytes), string(afterBytes))
	}
	// Existing owner-a must still be live and able to run a turn!
	tc.call("4", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "owner-a", "streamId": streamA, "turnId": "t-owner",
		"input": []map[string]any{{"type": "text", "text": "simple-ok"}}, "config": map[string]any{},
	})
	for n := range tc.notifCh {
		if n["method"] == proxysdk.NotifyTurnCompleted {
			break
		}
	}
	tc.call("5", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	<-exitCh
}

func TestAntigravityR3_3_TimedOutCreateReapsLateNativeAndHoldsCap1(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	maxLiveFile := filepath.Join(t.TempDir(), "max_live.txt")

	tc, exitCh := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
		maxNative:     1,
		createTimeout: 35 * time.Millisecond,
		extraEnv: map[string]string{
			"FAKE_AGY_SLOW_NEW_MS":     "180",
			"FAKE_AGY_RECORD_MAX_LIVE": maxLiveFile,
		},
	})
	tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	// First create times out at 35ms while fake agy responds at 180ms.
	_ = tc.callErrCode("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "late-1", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
	})
	// Immediately trying a second create while late-1 is still in flight MUST NOT exceed cap 1!
	_ = tc.callErrCode("3", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "late-2", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
	})
	// Wait for late response + late session/close cleanup to settle.
	time.Sleep(350 * time.Millisecond)

	rawMax, err := os.ReadFile(maxLiveFile)
	if err != nil {
		t.Fatalf("read max_live: %v", err)
	}
	maxSeen, _ := strconv.Atoi(strings.TrimSpace(string(rawMax)))
	if maxSeen > 1 {
		t.Fatalf("timed-out create leaked native slot and exceeded cap 1! maxSeen=%d", maxSeen)
	}
	tc.call("4", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	<-exitCh
}

func TestAntigravityR3_4_SessionCloseRacingEvictionNeverDoubleFreesCap1(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()

	p, err := NewProxy(ProxyOptions{
		BinaryPath:        fakeBin,
		DataDir:           dataDir,
		MaxNativeSessions: 1,
		OSUserHome:        synthHome,
		Env:               append(os.Environ(), "HOME="+synthHome, proxysdk.AgentHomeEnv+"="+synthHome, "FAKE_AGY_SLOW_CLOSE_MS=80"),
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})
	r0, _ := json.Marshal(map[string]any{"sessionId": "s0", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
	s0Res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r0})
	if err != nil {
		t.Fatalf("create s0: %v", err)
	}
	s0Stream := s0Res.(proxysdk.SessionResult).Session.StreamID

	// Race session.close(s0) against TWO concurrent session.create calls at cap 1!
	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		r, _ := json.Marshal(map[string]any{"sessionId": "s1", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
		_, _ = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r})
	}()
	go func() {
		defer wg.Done()
		time.Sleep(10 * time.Millisecond)
		rc, _ := json.Marshal(map[string]any{"sessionId": "s0", "streamId": s0Stream})
		_, _ = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionClose, Params: rc})
	}()
	go func() {
		defer wg.Done()
		time.Sleep(15 * time.Millisecond)
		r, _ := json.Marshal(map[string]any{"sessionId": "s2", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
		_, _ = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r})
	}()
	wg.Wait()

	p.mu.Lock()
	owners := len(p.nativeOwners)
	p.mu.Unlock()
	if owners > 1 {
		t.Fatalf("session.close racing eviction double-freed cap 1! liveOwners=%d", owners)
	}
}

func TestAntigravityR3_5_SidechatResumeIdempotentAndRelayPreserved(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()

	p, err := NewProxy(ProxyOptions{
		BinaryPath:    fakeBin,
		DataDir:       dataDir,
		Qualification: makeQualificationForBinary(t, fakeBin, true, false),
		OSUserHome:    synthHome,
		Env:           append(os.Environ(), "HOME="+synthHome, proxysdk.AgentHomeEnv+"="+synthHome),
		Emit:          func(_ string, _ any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})
	gianURL, _ := gianToolServer(t, greetingBot, 0)
	createRaw, _ := json.Marshal(map[string]any{
		"sessionId": "s-p-r3", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
		"hostServices": []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{
				"type":    "streamable-http",
				"url":     gianURL,
				"headers": map[string]any{"Authorization": testValidMCPBearer},
			},
		}},
	})
	pRes, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: createRaw})
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	parentStream := pRes.(proxysdk.SessionResult).Session.StreamID

	scRaw, _ := json.Marshal(map[string]any{"parentSessionId": "s-p-r3", "parentStreamId": parentStream, "sidechatId": "sc-r3"})
	scRes, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSidechatCreate, Params: scRaw})
	if err != nil {
		t.Fatalf("sidechat.create: %v", err)
	}
	scSnap := scRes.(proxysdk.SidechatResult).Sidechat
	p.mu.Lock()
	origRelay := p.sessions["sc-r3"].relay
	p.mu.Unlock()
	if origRelay == nil {
		t.Fatal("expected branched relay on sidechat")
	}

	// Repeated sidechat.resume on live sidechat MUST return identical streamId AND preserve exact same relay!
	resRaw, _ := json.Marshal(map[string]any{"parentSessionId": "s-p-r3", "sidechatId": "sc-r3", "resumeRef": scSnap.ResumeRef})
	res1, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSidechatResume, Params: resRaw})
	if err != nil {
		t.Fatalf("sidechat.resume 1: %v", err)
	}
	if res1.(proxysdk.SidechatResult).Sidechat.StreamID != scSnap.StreamID {
		t.Fatalf("expected identical streamId on repeated sidechat.resume: got %q want %q", res1.(proxysdk.SidechatResult).Sidechat.StreamID, scSnap.StreamID)
	}
	p.mu.Lock()
	afterRelay := p.sessions["sc-r3"].relay
	p.mu.Unlock()
	if afterRelay != origRelay {
		t.Fatal("repeated sidechat.resume replaced or dropped scoped relay!")
	}
}

func TestAntigravityR3_6_ClosedACPWriterRejectsApprovalAndSkipsLedger(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()

	p, err := NewProxy(ProxyOptions{
		BinaryPath: fakeBin,
		DataDir:    dataDir,
		OSUserHome: synthHome,
		Env:        append(os.Environ(), "HOME="+synthHome, proxysdk.AgentHomeEnv+"="+synthHome),
		Emit:       func(_ string, _ any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})
	r1, _ := json.Marshal(map[string]any{"sessionId": "s-wr", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
	sRes, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r1})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	streamID := sRes.(proxysdk.SessionResult).Session.StreamID

	// Inject active turn + pending permission whose Ack returns a closed-writer error!
	p.mu.Lock()
	sess := p.sessions["s-wr"]
	replyCh := make(chan ACPPermissionResponse, 1)
	at := &agyActiveTurn{
		turnID:       "t-wr",
		sourceTurnID: "t-wr",
		contentOpen:  map[string]string{},
		contentText:  map[string]string{},
		activityOpen: map[string]string{},
		toolDiffs:    map[string][]toolDiffItem{},
		toolTitles:   map[string]string{},
		toolKinds:    map[string]string{},
		perms: map[string]*agyPendingPerm{
			"perm-wr-1": {
				interactionID: "perm-wr-1",
				actions:       map[string]bool{"allow_1": true},
				replyCh:       replyCh,
			},
		},
		done: make(chan struct{}),
	}
	sess.activeTurn = at
	p.mu.Unlock()
	defer close(at.done)

	// Simulate closed ACP writer acknowledging failure synchronously!
	go func() {
		resp := <-replyCh
		if resp.Ack != nil {
			resp.Ack <- proxysdk.ErrRuntimeUnavailable("antigravity ACP stdin closed", true)
		}
	}()

	respRaw, _ := json.Marshal(map[string]any{
		"sessionId": "s-wr", "streamId": streamID, "turnId": "t-wr",
		"responseId": "r-wr-1", "interactionId": "perm-wr-1", "actionId": "allow_1", "values": map[string]any{},
	})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodInteractionRespond, Params: respRaw}); err == nil {
		t.Fatal("expected interaction.respond to fail when ACP writer is closed, NOT return accepted:true")
	}
	p.mu.Lock()
	ledgerLen := len(sess.interactionLedger)
	p.mu.Unlock()
	if ledgerLen != 0 {
		t.Fatalf("closed ACP writer must NOT commit approval ledger, got len=%d", ledgerLen)
	}
}

// --- Round 4 Regression Tests (R4-P1-1..R4-P1-7, R4-P2-1, R4-P2-4) ---

func TestAntigravityR4_P1_1_Cap1DuplicateResumeRejectsBeforeEvictionAndProtectsHibernated(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	rpcLog := filepath.Join(t.TempDir(), "rpcs.log")

	tc, exitCh := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
		maxNative: 1,
		extraEnv:  map[string]string{"FAKE_AGY_RECORD_RPCS": rpcLog},
	})
	tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	sA := tc.call("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "owner-a", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
	})["session"].(map[string]any)
	natA := sA["nativeSession"].(map[string]any)["id"].(string)

	// 1. At cap 1, duplicate resume of live owner-a MUST reject with CONFLICT BEFORE eviction (0 RPCs)!
	beforeLive, _ := os.ReadFile(rpcLog)
	if code := tc.callErrCode("3", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "dup-b",
		"workspace":     map[string]any{"cwd": workspace},
		"config":        map[string]any{},
		"nativeSession": map[string]any{"id": natA},
	}); code != proxysdk.DomainConflict {
		t.Fatalf("expected CONFLICT for cap-1 duplicate resume of live owner, got %q", code)
	}
	afterLive, _ := os.ReadFile(rpcLog)
	if string(afterLive) != string(beforeLive) {
		t.Fatalf("cap-1 duplicate resume issued native RPCs (evicted before ownership check)! before=%q after=%q", string(beforeLive), string(afterLive))
	}

	// 2. Create owner-c at cap 1 -> hibernates owner-a cleanly.
	tc.call("4", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "owner-c", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
	})

	// 3. Duplicate resume of HIBERNATED owner-a's native ID MUST STILL return CONFLICT with 0 RPCs!
	beforeHib, _ := os.ReadFile(rpcLog)
	if code := tc.callErrCode("5", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "dup-d",
		"workspace":     map[string]any{"cwd": workspace},
		"config":        map[string]any{},
		"nativeSession": map[string]any{"id": natA},
	}); code != proxysdk.DomainConflict {
		t.Fatalf("expected CONFLICT for duplicate resume of hibernated owner, got %q", code)
	}
	afterHib, _ := os.ReadFile(rpcLog)
	if string(afterHib) != string(beforeHib) {
		t.Fatalf("duplicate resume of hibernated owner issued native RPCs! before=%q after=%q", string(beforeHib), string(afterHib))
	}

	tc.call("6", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	<-exitCh
}

func TestAntigravityR4_P1_2_LateCleanupNeverClosesNewerRetryAttachment(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()
	closeLog := filepath.Join(t.TempDir(), "closes.log")

	p, err := NewProxy(ProxyOptions{
		BinaryPath:        fakeBin,
		DataDir:           dataDir,
		MaxNativeSessions: 2,
		CreateTimeout:     40 * time.Millisecond,
		OSUserHome:        synthHome,
		Env: append(os.Environ(),
			"HOME="+synthHome,
			proxysdk.AgentHomeEnv+"="+synthHome,
			"FAKE_AGY_SLOW_FIRST_RESUME_MS=160",
			"FAKE_AGY_RECORD_CLOSES="+closeLog,
		),
		Emit: func(_ string, _ any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})

	reqRaw, _ := json.Marshal(map[string]any{
		"sessionId":     "s-retry",
		"workspace":     map[string]any{"cwd": workspace},
		"config":        map[string]any{},
		"nativeSession": map[string]any{"id": "nat-retry-1"},
	})
	// Attempt 1 times out at 40ms while 1st session/resume is still in flight (160ms).
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: reqRaw}); err == nil {
		t.Fatal("expected attempt 1 to time out")
	}

	// Attempt 2 retries immediately (2nd session/resume is instant) and succeeds!
	p.createTimeout = 2 * time.Second
	res2, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: reqRaw})
	if err != nil {
		t.Fatalf("attempt 2 retry failed: %v", err)
	}
	streamID := res2.(proxysdk.SessionResult).Session.StreamID

	// Wait for attempt 1's late response (160ms) to settle.
	time.Sleep(260 * time.Millisecond)

	closedRaw, _ := os.ReadFile(closeLog)
	if strings.Contains(string(closedRaw), "nat-retry-1") {
		t.Fatalf("timed-out attempt 1 late cleanup MUST NOT close newer retry attachment nat-retry-1! closes=%q", string(closedRaw))
	}

	p.mu.Lock()
	slotCount := len(p.slots)
	liveOwner := p.nativeOwners[nativeLaneKey{laneKey: AgyLaunchProfile{}.Key(), nativeID: "nat-retry-1"}]
	p.mu.Unlock()
	if slotCount != 1 || liveOwner != "s-retry" {
		t.Fatalf("expected 1 live slot owned by s-retry after late settle, got slots=%d owner=%q", slotCount, liveOwner)
	}

	// Verify session is still usable.
	getRaw, _ := json.Marshal(map[string]any{"sessionId": "s-retry"})
	got, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionGet, Params: getRaw})
	if err != nil || got.(proxysdk.SessionResult).Session.StreamID != streamID {
		t.Fatalf("session get after late settle failed: got=%+v err=%v", got, err)
	}
}

func TestAntigravityR4_P1_3_PreWriteCancelOrDeadlineNeverLeaksCapacity(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()

	p, err := NewProxy(ProxyOptions{
		BinaryPath:        fakeBin,
		DataDir:           dataDir,
		MaxNativeSessions: 1,
		OSUserHome:        synthHome,
		Env:               append(os.Environ(), "HOME="+synthHome, proxysdk.AgentHomeEnv+"="+synthHome),
		Emit:              func(_ string, _ any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})

	// 1. Pre-cancelled context MUST NOT leak slot or logical reservation!
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	r1, _ := json.Marshal(map[string]any{
		"sessionId":     "s-cancel",
		"workspace":     map[string]any{"cwd": workspace},
		"config":        map[string]any{},
		"nativeSession": map[string]any{"id": "nat-cancel"},
	})
	if _, err := p.handle(cancelCtx, proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r1}); err == nil {
		t.Fatal("expected pre-cancelled create to fail")
	}
	p.mu.Lock()
	slots1, owners1 := len(p.slots), len(p.logicalOwners)
	p.mu.Unlock()
	if slots1 != 0 || owners1 != 0 {
		t.Fatalf("pre-cancelled create leaked state: slots=%d logicalOwners=%d", slots1, owners1)
	}

	// 2. Already-expired deadline MUST NOT leak slot or logical reservation!
	expCtx, expCancel := context.WithDeadline(context.Background(), time.Now().Add(-10*time.Millisecond))
	defer expCancel()
	r2, _ := json.Marshal(map[string]any{
		"sessionId": "s-expired", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
	})
	if _, err := p.handle(expCtx, proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r2}); err == nil {
		t.Fatal("expected already-expired create to fail")
	}
	p.mu.Lock()
	slots2, owners2 := len(p.slots), len(p.logicalOwners)
	p.mu.Unlock()
	if slots2 != 0 || owners2 != 0 {
		t.Fatalf("expired pre-write deadline leaked state: slots=%d logicalOwners=%d", slots2, owners2)
	}

	// 3. Subsequent normal create at cap 1 MUST succeed (no permanent CONFLICT)!
	r3, _ := json.Marshal(map[string]any{
		"sessionId": "s-ok", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
	})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r3}); err != nil {
		t.Fatalf("cap-1 create after pre-write cancel/deadline should succeed, got %v", err)
	}
}

func TestAntigravityR4_P1_4_FailedCleanupRetainsCapacityUntilCloseOrRetire(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()
	maxLiveFile := filepath.Join(t.TempDir(), "max_live.txt")

	p, err := NewProxy(ProxyOptions{
		BinaryPath:        fakeBin,
		DataDir:           dataDir,
		MaxNativeSessions: 1,
		CreateTimeout:     35 * time.Millisecond,
		OSUserHome:        synthHome,
		Env: append(os.Environ(),
			"HOME="+synthHome,
			proxysdk.AgentHomeEnv+"="+synthHome,
			"FAKE_AGY_SLOW_NEW_MS=160",
			"FAKE_AGY_CLOSE_FAIL=1",
			"FAKE_AGY_RECORD_MAX_LIVE="+maxLiveFile,
		),
		Emit: func(_ string, _ any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})

	// 1. Create times out at 35ms; native completes at 160ms; late session/close is REFUSED!
	r1, _ := json.Marshal(map[string]any{"sessionId": "s-fail-close-1", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r1}); err == nil {
		t.Fatal("expected first create to time out")
	}
	time.Sleep(280 * time.Millisecond)

	// 2. Retry at cap 1 MUST NOT succeed while the unclosed native session is still alive in the active generation!
	p.createTimeout = 2 * time.Second
	r2, _ := json.Marshal(map[string]any{"sessionId": "s-fail-close-2", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r2}); err == nil {
		t.Fatal("retry MUST fail when unclosed native session still occupies cap 1!")
	}

	rawMax, err := os.ReadFile(maxLiveFile)
	if err != nil {
		t.Fatalf("read max_live: %v", err)
	}
	maxSeen, _ := strconv.Atoi(strings.TrimSpace(string(rawMax)))
	if maxSeen > 1 {
		t.Fatalf("failed cleanup recycled slot and exceeded cap 1! maxSeen=%d", maxSeen)
	}

	// 3. Stopping the runtime generation MUST purge the unclosed_leaked slot cleanly!
	_ = p.plainClient.Stop()
	p.mu.Lock()
	remainingSlots := len(p.slots)
	p.mu.Unlock()
	if remainingSlots != 0 {
		t.Fatalf("expected 0 slots after runtime generation stop, got %d", remainingSlots)
	}
}

func TestAntigravityR4_P1_5_FailedEvictionRacingOrdinaryCloseNeverWedgesCap1(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()

	p, err := NewProxy(ProxyOptions{
		BinaryPath:        fakeBin,
		DataDir:           dataDir,
		MaxNativeSessions: 1,
		OSUserHome:        synthHome,
		Env: append(os.Environ(),
			"HOME="+synthHome,
			proxysdk.AgentHomeEnv+"="+synthHome,
			"FAKE_AGY_SLOW_CLOSE_MS=80",
			"FAKE_AGY_CLOSE_FAIL_ONCE=1",
		),
		Emit: func(_ string, _ any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})
	r0, _ := json.Marshal(map[string]any{"sessionId": "s0", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
	s0Res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r0})
	if err != nil {
		t.Fatalf("create s0: %v", err)
	}
	s0Stream := s0Res.(proxysdk.SessionResult).Session.StreamID

	// Race s1 create (whose eviction close fails once after 80ms) with ordinary session.close(s0)!
	var wg sync.WaitGroup
	var create1Err, close0Err error
	wg.Add(2)
	go func() {
		defer wg.Done()
		r1, _ := json.Marshal(map[string]any{"sessionId": "s1", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
		_, create1Err = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r1})
	}()
	go func() {
		defer wg.Done()
		time.Sleep(15 * time.Millisecond)
		rc, _ := json.Marshal(map[string]any{"sessionId": "s0", "streamId": s0Stream})
		_, close0Err = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionClose, Params: rc})
	}()
	wg.Wait()

	if create1Err == nil {
		t.Fatal("expected s1 create to fail on transient 1st session/close error")
	}
	if close0Err != nil {
		t.Fatalf("expected ordinary session.close(s0) to succeed, got %v", close0Err)
	}

	// Now cap 1 MUST NOT be permanently wedged: s2 create retries closing the leaked slot and succeeds!
	r2, _ := json.Marshal(map[string]any{"sessionId": "s2", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r2}); err != nil {
		t.Fatalf("cap 1 permanently wedged after failed eviction racing ordinary close! err=%v", err)
	}
}

func TestAntigravityR4_P1_6_DetachedSidechatResumeCannotStealOrdinaryNativeOwner(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()

	p, err := NewProxy(ProxyOptions{
		BinaryPath: fakeBin,
		DataDir:    dataDir,
		OSUserHome: synthHome,
		Env:        append(os.Environ(), "HOME="+synthHome, proxysdk.AgentHomeEnv+"="+synthHome),
		Emit:       func(_ string, _ any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})

	// 1. Create parent & sidechat, obtain sealed resumeRef + its native ID.
	rp, _ := json.Marshal(map[string]any{"sessionId": "p-owner", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
	pRes, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: rp})
	if err != nil {
		t.Fatalf("create parent: %v", err)
	}
	pStream := pRes.(proxysdk.SessionResult).Session.StreamID

	rsc, _ := json.Marshal(map[string]any{"parentSessionId": "p-owner", "parentStreamId": pStream, "sidechatId": "sc-detached"})
	scRes, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSidechatCreate, Params: rsc})
	if err != nil {
		t.Fatalf("sidechat.create: %v", err)
	}
	scRef := scRes.(proxysdk.SidechatResult).Sidechat.ResumeRef

	// 2. Detach sc-detached in memory (simulating restart) and let an ordinary session acquire that native ID!
	p.mu.Lock()
	scSess := p.sessions["sc-detached"]
	scNativeID := scSess.nativeSessionID
	scNK := nativeLaneKey{laneKey: scSess.laneKey, nativeID: scNativeID}
	if scSess.slot != nil {
		delete(p.slots, scSess.slot.id)
	}
	delete(p.sessions, "sc-detached")
	delete(p.byNative, scNK)
	delete(p.nativeOwners, scNK)
	delete(p.logicalOwners, scNK)
	p.mu.Unlock()

	rOrd, _ := json.Marshal(map[string]any{
		"sessionId":     "ord-owner",
		"workspace":     map[string]any{"cwd": workspace},
		"config":        map[string]any{},
		"nativeSession": map[string]any{"id": scNativeID},
	})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: rOrd}); err != nil {
		t.Fatalf("ordinary session acquiring detached native ID failed: %v", err)
	}

	// 3. Detached sidechat.resume for the SAME native ID MUST fail with CONFLICT and leave ord-owner untouched!
	rResume, _ := json.Marshal(map[string]any{
		"parentSessionId": "p-owner",
		"sidechatId":      "sc-detached",
		"resumeRef":       scRef,
	})
	_, err = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSidechatResume, Params: rResume})
	var domErr *proxysdk.DomainError
	if !errors.As(err, &domErr) || domErr.Code != proxysdk.DomainConflict {
		t.Fatalf("detached sidechat.resume must fail with CONFLICT when ordinary session owns native ID, got err=%v", err)
	}

	p.mu.Lock()
	owner := p.nativeOwners[scNK]
	byNat := p.byNative[scNK]
	p.mu.Unlock()
	if owner != "ord-owner" || byNat == nil || byNat.id != "ord-owner" {
		t.Fatalf("ordinary owner was corrupted by rejected sidechat.resume! owner=%q byNat=%v", owner, byNat)
	}
}

func TestAntigravityR4_P1_7_ClosedWriterApprovalRetriesNeverDeadlockTerminalCleanup(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()

	var notifMu sync.Mutex
	var notifMethods []string
	p, err := NewProxy(ProxyOptions{
		BinaryPath: fakeBin,
		DataDir:    dataDir,
		OSUserHome: synthHome,
		Env:        append(os.Environ(), "HOME="+synthHome, proxysdk.AgentHomeEnv+"="+synthHome),
		Emit: func(method string, _ any) {
			notifMu.Lock()
			notifMethods = append(notifMethods, method)
			notifMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})
	r1, _ := json.Marshal(map[string]any{"sessionId": "s-perm3", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
	sRes, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r1})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	streamID := sRes.(proxysdk.SessionResult).Session.StreamID

	p.mu.Lock()
	sess := p.sessions["s-perm3"]
	replyCh := make(chan ACPPermissionResponse, 1)
	at := &agyActiveTurn{
		turnID:        "t-perm3",
		sourceTurnID:  "t-perm3",
		contentOpen:   map[string]string{},
		contentText:   map[string]string{},
		activityOpen:  map[string]string{},
		toolDiffs:     map[string][]toolDiffItem{},
		toolTitles:    map[string]string{},
		toolKinds:     map[string]string{},
		terminatingCh: make(chan struct{}),
		done:          make(chan struct{}),
		perms: map[string]*agyPendingPerm{
			"perm-closed-1": {
				interactionID: "perm-closed-1",
				actions:       map[string]bool{"allow_1": true},
				replyCh:       replyCh,
			},
		},
	}
	sess.activeTurn = at
	p.mu.Unlock()

	// Single one-shot permission handler that fails write (closed ACP writer) and exits!
	go func() {
		resp := <-replyCh
		if resp.Ack != nil {
			resp.Ack <- proxysdk.ErrRuntimeUnavailable("antigravity ACP stdin closed", true)
		}
	}()

	// Execute 3 consecutive retries — ALL 3 must return promptly (ZERO 6s timeout, ZERO block)!
	start := time.Now()
	for attempt := 1; attempt <= 3; attempt++ {
		respRaw, _ := json.Marshal(map[string]any{
			"sessionId": "s-perm3", "streamId": streamID, "turnId": "t-perm3",
			"responseId": fmt.Sprintf("resp-%d", attempt), "interactionId": "perm-closed-1", "actionId": "allow_1", "values": map[string]any{},
		})
		if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodInteractionRespond, Params: respRaw}); err == nil {
			t.Fatalf("attempt %d: expected error on closed ACP writer, got accepted", attempt)
		}
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("3x approval retries took %s (blocked/timed out instead of retiring failed delivery!)", elapsed)
	}

	// Terminal cleanup MUST complete immediately with zero deadlock and emit interaction.resolved before turn.failed!
	doneCleanup := make(chan struct{})
	go func() {
		p.finishTurnFailed(sess, at, proxysdk.RuntimeErrorData{DomainCode: proxysdk.DomainRuntimeUnavailable, Message: "writer closed"})
		close(doneCleanup)
	}()
	select {
	case <-doneCleanup:
	case <-time.After(2 * time.Second):
		t.Fatal("finishTurnFailed deadlocked after 3x approval retries!")
	}

	p.mu.Lock()
	ledgerLen := len(sess.interactionLedger)
	p.mu.Unlock()
	if ledgerLen != 0 {
		t.Fatalf("failed approval retries must NOT commit ledger, got len=%d", ledgerLen)
	}
	notifMu.Lock()
	methodsCopy := append([]string(nil), notifMethods...)
	notifMu.Unlock()
	resolvedIdx, failedIdx := -1, -1
	for i, m := range methodsCopy {
		if m == proxysdk.NotifyInteractionResolved && resolvedIdx < 0 {
			resolvedIdx = i
		}
		if m == proxysdk.NotifyTurnFailed && failedIdx < 0 {
			failedIdx = i
		}
	}
	if resolvedIdx < 0 || failedIdx < 0 || resolvedIdx > failedIdx {
		t.Fatalf("expected interaction.resolved before turn.failed, got %v", methodsCopy)
	}
}

func TestAntigravityR4_P2_1_UnsolicitedPreCreateEarlyOptionsIgnored(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()

	tc, exitCh := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
		createTimeout: 400 * time.Millisecond,
		extraEnv: map[string]string{
			"FAKE_AGY_EMPTY_OPTIONS":        "1",
			"FAKE_AGY_FIXED_NATIVE_ID":      "precreate-nat",
			"FAKE_AGY_PRECREATE_UPDATE_SID": "precreate-nat",
		},
	})
	tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	// Allow unsolicited pre-create config_option_update to arrive while activeCreates == 0.
	time.Sleep(60 * time.Millisecond)

	// session.create returning empty options MUST NOT be satisfied by stale pre-create earlyOptions!
	if code := tc.callErrCode("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-precreate", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
	}); code != proxysdk.DomainRuntimeUnavailable {
		t.Fatalf("stale pre-create earlyOptions must NOT satisfy empty-options create; expected RUNTIME_UNAVAILABLE, got %q", code)
	}
	tc.call("3", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	<-exitCh
}

func TestAntigravityR4_P2_4_UTF16ModelLengthLimit(t *testing.T) {
	validNonce := strings.Repeat("a", 64)

	// 129 supplementary Unicode characters = 258 UTF-16 code units (> 256) MUST be rejected!
	tooLongUTF16, _ := json.Marshal(map[string]any{
		"model":         strings.Repeat("😀", 129),
		"provider":      nil,
		"identityNonce": validNonce,
	})
	err := validateQuotaReadParams(tooLongUTF16)
	var wireErr *proxysdk.WireRequestError
	if !errors.As(err, &wireErr) || wireErr.Code != proxysdk.CodeInvalidParams {
		t.Fatalf("129 supplementary runes (258 UTF-16 units) must fail with -32602, got %v", err)
	}

	// 128 supplementary Unicode characters = 256 UTF-16 code units (== 256) MUST be accepted!
	exactUTF16, _ := json.Marshal(map[string]any{
		"model":         strings.Repeat("😀", 128),
		"provider":      nil,
		"identityNonce": validNonce,
	})
	if err := validateQuotaReadParams(exactUTF16); err != nil {
		t.Fatalf("128 supplementary runes (256 UTF-16 units) should be accepted, got %v", err)
	}
}

// --- Round 5 Regression Tests (R5-P1-1..R5-P1-8) ---

type blockingWriteCloser struct {
	mu      sync.Mutex
	blockCh chan struct{}
	writes  int
	bytes   int
	closed  bool
}

func (b *blockingWriteCloser) Write(p []byte) (int, error) {
	b.mu.Lock()
	b.writes++
	n := b.writes
	ch := b.blockCh
	closed := b.closed
	b.mu.Unlock()
	if closed {
		return 0, io.ErrClosedPipe
	}
	if n == 1 {
		<-ch
		b.mu.Lock()
		closed = b.closed
		b.mu.Unlock()
		if closed {
			return 0, io.ErrClosedPipe
		}
	}
	b.mu.Lock()
	b.bytes += len(p)
	b.mu.Unlock()
	return len(p), nil
}

func (b *blockingWriteCloser) Close() error {
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		close(b.blockCh)
	}
	b.mu.Unlock()
	return nil
}

func TestAntigravityR5_P1_1_CancelledQueuedWriteNeverReportedTransmitted(t *testing.T) {
	// Run 25 iterations to catch any AfterFunc vs select<-ctx.Done() race!
	for iter := 0; iter < 25; iter++ {
		bw := &blockingWriteCloser{blockCh: make(chan struct{})}
		aw := startACPWriter(bw)

		// Occupy writer loop with a blocked 1st write so subsequent writes stay queued.
		firstDone := make(chan struct{})
		go func() {
			defer close(firstDone)
			_, _ = aw.writeTracked(context.Background(), []byte("first\n"), nil)
		}()
		// Wait until writer loop enters bw.Write for write #1.
		for {
			bw.mu.Lock()
			w := bw.writes
			bw.mu.Unlock()
			if w >= 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}

		// Queue write #2 and cancel its context immediately while still queued!
		ctx, cancel := context.WithCancel(context.Background())
		resCh := make(chan bool, 1)
		go func() {
			wrote, _ := aw.writeTracked(ctx, []byte("queued-must-not-send\n"), nil)
			resCh <- wrote
		}()
		time.Sleep(2 * time.Millisecond)
		cancel()

		wrote := <-resCh
		if wrote {
			_ = bw.Close()
			<-firstDone
			t.Fatalf("iter %d: cancelled queued write returned wroteToWire=true (AfterFunc race!)", iter)
		}

		// Also verify callOnProcWithLate registers 0 pending & latePending=false on cancelled queued write!
		sp := &proxysdk.SupervisedProcess{}
		c := NewACPClient(ACPClientOptions{})
		c.proc = sp
		c.writer = aw
		c.generation = 1
		lateFired := false
		ctx2, cancel2 := context.WithCancel(context.Background())
		lateCh := make(chan bool, 1)
		go func() {
			_, latePending, _, _ := c.callOnProcWithLate(ctx2, sp, aw, 1, "session/resume", map[string]any{"sessionId": "nat-q"}, time.Second, func(int64, json.RawMessage, error) {
				lateFired = true
			})
			lateCh <- latePending
		}()
		time.Sleep(2 * time.Millisecond)
		cancel2()
		if <-lateCh {
			_ = bw.Close()
			<-firstDone
			t.Fatalf("iter %d: cancelled queued RPC returned latePending=true!", iter)
		}
		c.mu.Lock()
		pend := len(c.pending)
		c.mu.Unlock()
		if pend != 0 {
			_ = bw.Close()
			<-firstDone
			t.Fatalf("iter %d: cancelled queued RPC leaked pending=%d", iter, pend)
		}

		_ = bw.Close()
		aw.CloseWithError(io.ErrClosedPipe)
		<-firstDone
		bw.mu.Lock()
		extraBytes := bw.bytes
		bw.mu.Unlock()
		if extraBytes != 0 || lateFired {
			t.Fatalf("iter %d: cancelled queued writes transmitted %d extra bytes or fired late=%v", iter, extraBytes, lateFired)
		}
	}
}

func TestAntigravityR5_P1_2_FailedReclaimRetryPreservesLiveNativeSlotAtCap2(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()
	maxLiveFile := filepath.Join(t.TempDir(), "max_live.txt")

	p, err := NewProxy(ProxyOptions{
		BinaryPath:        fakeBin,
		DataDir:           dataDir,
		MaxNativeSessions: 2,
		CreateTimeout:     40 * time.Millisecond,
		OSUserHome:        synthHome,
		Env: append(os.Environ(),
			"HOME="+synthHome,
			proxysdk.AgentHomeEnv+"="+synthHome,
			"FAKE_AGY_SLOW_FIRST_RESUME_MS=110",
			"FAKE_AGY_SLOW_CLOSE_MS=180",
			"FAKE_AGY_CLOSE_FAIL_ONCE=1",
			"FAKE_AGY_RECORD_MAX_LIVE="+maxLiveFile,
		),
		Emit: func(_ string, _ any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})

	// 1. Create resident session (slot 1 of 2).
	p.createTimeout = 2 * time.Second
	rRes, _ := json.Marshal(map[string]any{"sessionId": "s-res", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: rRes}); err != nil {
		t.Fatalf("create s-res: %v", err)
	}

	// 2. Timed-out resume (slot 2 of 2 enters late_settling; 1st resume settles at 110ms).
	p.createTimeout = 35 * time.Millisecond
	rRec, _ := json.Marshal(map[string]any{
		"sessionId": "s-rec", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
		"nativeSession": map[string]any{"id": "nat-reclaim"},
	})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: rRec}); err == nil {
		t.Fatal("expected 1st resume attempt to time out")
	}

	// 3. Immediately retry same ID: eviction close takes 180ms and fails once!
	// Meanwhile at 110ms, attempt #1's late resume settles (nat-reclaim is LIVE in ACP).
	// When retry fails at 180ms, slot 2 MUST NOT be dropped silently!
	p.createTimeout = 2 * time.Second
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: rRec}); err == nil {
		t.Fatal("expected retry with failed eviction to fail")
	}

	// 4. Immediately attempt a 3rd admission at cap 2!
	r3, _ := json.Marshal(map[string]any{"sessionId": "s-third", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
	_, _ = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r3})
	time.Sleep(150 * time.Millisecond)

	rawMax, err := os.ReadFile(maxLiveFile)
	if err != nil {
		t.Fatalf("read max_live: %v", err)
	}
	maxSeen, _ := strconv.Atoi(strings.TrimSpace(string(rawMax)))
	if maxSeen > 2 {
		t.Fatalf("failed reclaim retry dropped live native slot and exceeded cap 2! maxSeen=%d", maxSeen)
	}
}

func releaseLateReply(t *testing.T, gate string, p *Proxy, nativeID, state string) {
	t.Helper()
	if err := os.WriteFile(gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
		p.mu.Lock()
		// An empty target means reconciliation must release the slot entirely.
		found := state == ""
		for _, slot := range p.slots {
			if state == "" && slot.nativeID == nativeID {
				found = false
				break
			}
			if slot.nativeID == nativeID && slot.state == state {
				found = true
				break
			}
		}
		p.mu.Unlock()
		if found {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("late reply for %s did not reach %s", nativeID, state)
}

func TestAntigravityR5_P1_3_HibernatedLogicalOwnershipSurvivesReclaimAndGenStop(t *testing.T) {
	for _, mode := range []string{"physical_reclaim", "generation_stop"} {
		t.Run(mode, func(t *testing.T) {
			fakeBin := makeFakeAgyScript(t)
			workspace := t.TempDir()
			dataDir := t.TempDir()
			synthHome := t.TempDir()
			failFlag := filepath.Join(t.TempDir(), "fail_close.flag")
			gate := filepath.Join(t.TempDir(), "release")

			p, err := NewProxy(ProxyOptions{
				BinaryPath:        fakeBin,
				DataDir:           dataDir,
				MaxNativeSessions: 2,
				CreateTimeout:     2 * time.Second,
				OSUserHome:        synthHome,
				Env: append(os.Environ(),
					"HOME="+synthHome,
					proxysdk.AgentHomeEnv+"="+synthHome,
					"FAKE_AGY_SLOW_FIRST_RESUME_MS=140",
					"FAKE_AGY_LATE_REPLY_GATE="+gate,
					"FAKE_AGY_CLOSE_FAIL_FLAG_FILE="+failFlag,
				),
				Emit: func(_ string, _ any) {},
			})
			if err != nil {
				t.Fatalf("NewProxy: %v", err)
			}
			defer func() { _ = p.Close() }()

			_, _ = p.handle(context.Background(), proxysdk.WireRequest{
				Method: proxysdk.MethodInitialize,
				Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
			})

			// Create s1, s2, then s3 (hibernating s1 cleanly).
			createOne := func(id string) proxysdk.Session {
				r, _ := json.Marshal(map[string]any{"sessionId": id, "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
				res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r})
				if err != nil {
					t.Fatalf("create %s: %v", id, err)
				}
				return res.(proxysdk.SessionResult).Session
			}
			s1 := createOne("s1")
			nat1 := s1.NativeSession.ID
			_ = createOne("s2")
			_ = createOne("s3") // hibernates s1

			// Trigger timed-out wake of s1, then enable close refusal before late resume settles
			// so the late session/close(nat1) is refused and leaves an unclosed_leaked slot!
			p.createTimeout = 300 * time.Millisecond
			p.mu.Lock()
			sess1 := p.sessions["s1"]
			p.mu.Unlock()
			if err := p.wakeIfHibernated(context.Background(), sess1); err == nil {
				t.Fatal("expected wakeIfHibernated to time out")
			}
			_ = os.WriteFile(failFlag, []byte("1"), 0o600)
			releaseLateReply(t, gate, p, nat1, "unclosed_leaked")

			p.mu.Lock()
			physBefore := p.findBlockingPhysicalSlotLocked(nativeLaneKey{laneKey: AgyLaunchProfile{}.Key(), nativeID: nat1})
			p.mu.Unlock()
			if physBefore == nil || physBefore.state != "unclosed_leaked" {
				t.Fatalf("%s: expected unclosed_leaked slot for nat1 before %s, got %+v", mode, mode, physBefore)
			}

			p.createTimeout = 2 * time.Second
			if mode == "physical_reclaim" {
				// Allow close to succeed and trigger unrelated create to reclaim physical leaked slot.
				_ = os.Remove(failFlag)
				_ = createOne("s4")
			} else {
				// Stop runtime generation to purge physical leaked slot.
				_ = p.plainClient.Stop()
			}

			// In BOTH modes, open hibernated s1 MUST retain logical ownership of nat1!
			rSteal, _ := json.Marshal(map[string]any{
				"sessionId": "s-steal", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
				"nativeSession": map[string]any{"id": nat1},
			})
			_, err = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: rSteal})
			var domErr *proxysdk.DomainError
			if !errors.As(err, &domErr) || domErr.Code != proxysdk.DomainConflict {
				t.Fatalf("%s: hibernated s1 lost logical ownership! second session got err=%v (want CONFLICT)", mode, err)
			}
		})
	}
}

func TestAntigravityR5_P1_4_SameNativeRecoveryReclaimsUnclosedLeakedDirectly(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()
	failFlag := filepath.Join(t.TempDir(), "fail_close.flag")

	p, err := NewProxy(ProxyOptions{
		BinaryPath:        fakeBin,
		DataDir:           dataDir,
		MaxNativeSessions: 1,
		OSUserHome:        synthHome,
		Env: append(os.Environ(),
			"HOME="+synthHome,
			proxysdk.AgentHomeEnv+"="+synthHome,
			"FAKE_AGY_SLOW_CLOSE_MS=80",
			"FAKE_AGY_CLOSE_FAIL_FLAG_FILE="+failFlag,
		),
		Emit: func(_ string, _ any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})
	r0, _ := json.Marshal(map[string]any{"sessionId": "s0", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
	s0Res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r0})
	if err != nil {
		t.Fatalf("create s0: %v", err)
	}
	s0Snap := s0Res.(proxysdk.SessionResult).Session
	nat0 := s0Snap.NativeSession.ID

	// Force eviction close to fail while racing ordinary session.close(s0).
	_ = os.WriteFile(failFlag, []byte("1"), 0o600)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		r1, _ := json.Marshal(map[string]any{"sessionId": "s1", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
		_, _ = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r1})
	}()
	go func() {
		defer wg.Done()
		time.Sleep(15 * time.Millisecond)
		rc, _ := json.Marshal(map[string]any{"sessionId": "s0", "streamId": s0Snap.StreamID})
		_, _ = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionClose, Params: rc})
	}()
	wg.Wait()

	// Now allow close to succeed and DIRECTLY retry the affected native ID (zero unrelated traffic!).
	_ = os.Remove(failFlag)
	rRec, _ := json.Marshal(map[string]any{
		"sessionId": "s-recover", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
		"nativeSession": map[string]any{"id": nat0},
	})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: rRec}); err != nil {
		t.Fatalf("same-native direct recovery remained wedged on unclosed_leaked! err=%v", err)
	}
}

func TestAntigravityR5_P1_5_CrossGenerationHydrationNeverPublishesStaleOwnership(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()

	p, err := NewProxy(ProxyOptions{
		BinaryPath:    fakeBin,
		DataDir:       dataDir,
		CreateTimeout: 3 * time.Second,
		OSUserHome:    synthHome,
		Env: append(os.Environ(),
			"HOME="+synthHome,
			proxysdk.AgentHomeEnv+"="+synthHome,
			"FAKE_AGY_EMPTY_OPTIONS=1",
			"FAKE_AGY_FIXED_NATIVE_ID=gen-nat-1",
		),
		Emit: func(_ string, _ any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})

	// 1. Start gen 1 session.create (enters waitDelayedOptions on gen 1).
	createErrCh := make(chan error, 1)
	go func() {
		r, _ := json.Marshal(map[string]any{"sessionId": "s-gen1", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
		_, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r})
		createErrCh <- err
	}()

	// Wait until gen 1's pendingOptions waiter is registered.
	gk1 := nativeGenKey{laneKey: AgyLaunchProfile{}.Key(), gen: 1, nativeID: "gen-nat-1"}
	deadline := time.After(2 * time.Second)
	for {
		p.mu.Lock()
		_, waiting := p.pendingOptions[gk1]
		p.mu.Unlock()
		if waiting {
			break
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for gen 1 pendingOptions registration")
		case <-time.After(10 * time.Millisecond):
		}
	}

	// 2. Stop gen 1, start gen 2, and deliver a gen 2 config_option_update for gen-nat-1!
	_ = p.plainClient.Stop()
	if _, err := p.plainClient.EnsureStarted(context.Background()); err != nil {
		t.Fatalf("restart gen 2: %v", err)
	}
	updRaw, _ := json.Marshal(map[string]any{
		"sessionUpdate": "config_option_update",
		"configOptions": []map[string]any{{
			"id": "model", "name": "Model", "category": "model", "type": "select", "currentValue": "gemini-3-pro-high",
			"options": []map[string]any{{"value": "gemini-3-pro-high", "name": "Gemini 3 Pro (High)"}},
		}},
	})
	p.onSessionUpdate(AgyLaunchProfile{}.Key(), ACPSessionNotification{
		SessionID:  "gen-nat-1",
		Update:     updRaw,
		Generation: p.plainClient.Generation(),
	})

	// 3. Gen 1 create MUST fail cleanly (never accept gen 2 options or publish slot.gen=1)!
	select {
	case err := <-createErrCh:
		if err == nil {
			t.Fatal("gen 1 create MUST NOT succeed after gen 1 stopped and gen 2 delivered options!")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("gen 1 create hung instead of cancelling on gen 1 stop")
	}

	// 4. Stopping gen 2 MUST leave 0 slots and 0 logical owners!
	_ = p.plainClient.Stop()
	p.mu.Lock()
	slotsLeft := len(p.slots)
	ownersLeft := len(p.logicalOwners)
	p.mu.Unlock()
	if slotsLeft != 0 || ownersLeft != 0 {
		t.Fatalf("stale ownership leaked after gen 2 stop: slots=%d logicalOwners=%d", slotsLeft, ownersLeft)
	}
}

func TestAntigravityR5_P1_6_OldGenerationExitNeverFailsNewerGenerationTurn(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()

	var mu sync.Mutex
	var failedCount int
	completedCh := make(chan struct{}, 1)
	p, err := NewProxy(ProxyOptions{
		BinaryPath: fakeBin,
		DataDir:    dataDir,
		OSUserHome: synthHome,
		Env:        append(os.Environ(), "HOME="+synthHome, proxysdk.AgentHomeEnv+"="+synthHome),
		Emit: func(method string, _ any) {
			mu.Lock()
			if method == proxysdk.NotifyTurnFailed {
				failedCount++
			}
			mu.Unlock()
			if method == proxysdk.NotifyTurnCompleted {
				select {
				case completedCh <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})
	// Retire gen 1 so subsequent create runs on gen 2.
	_ = p.plainClient.Stop()

	r1, _ := json.Marshal(map[string]any{"sessionId": "s-gen2", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
	sRes, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r1})
	if err != nil {
		t.Fatalf("create on gen 2: %v", err)
	}
	streamID := sRes.(proxysdk.SessionResult).Session.StreamID

	// Start a turn on gen 2 and immediately fire a delayed gen 1 runtime-stopped callback!
	tRaw, _ := json.Marshal(map[string]any{
		"sessionId": "s-gen2", "streamId": streamID, "turnId": "t-gen2",
		"input": []map[string]any{{"type": "text", "text": "slow-ok"}}, "config": map[string]any{},
	})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnStart, Params: tRaw}); err != nil {
		t.Fatalf("turn.start: %v", err)
	}
	// Delayed gen 1 exit MUST NOT fail gen 2's active turn!
	p.onLaneRuntimeStopped(AgyLaunchProfile{}.Key(), 1, errors.New("stale gen 1 process exit"))

	select {
	case <-completedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for gen 2 turn.completed")
	}
	mu.Lock()
	fc := failedCount
	mu.Unlock()
	if fc != 0 {
		t.Fatalf("stale gen 1 exit emitted %d spurious turn.failed notifications against gen 2 turn!", fc)
	}
}

func TestAntigravityR5_P1_7_Cap1ForkAndSidechatNeverEvictOwnSource(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	rpcLog := filepath.Join(t.TempDir(), "rpcs.log")

	tc, exitCh := newTestHarnessWithOpts(t, fakeBin, harnessOpts{
		maxNative: 1,
		extraEnv:  map[string]string{"FAKE_AGY_RECORD_RPCS": rpcLog},
	})
	tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	sRes := tc.call("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-sole", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
	})["session"].(map[string]any)
	streamID := sRes["streamId"].(string)

	// Complete 1 turn so s-sole has a valid fork boundary.
	tc.call("3", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-sole", "streamId": streamID, "turnId": "t-1",
		"input": []map[string]any{{"type": "text", "text": "simple-ok"}}, "config": map[string]any{},
	})
	for n := range tc.notifCh {
		if n["method"] == proxysdk.NotifyTurnCompleted {
			break
		}
	}

	beforeBytes, _ := os.ReadFile(rpcLog)

	// 1. Ordinary session.fork at cap 1 MUST return CONFLICT with 0 session/close & 0 session/fork!
	if code := tc.callErrCode("4", proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "s-sole", "sourceStreamId": streamID,
		"sessionId": "s-fork-fail", "anchor": map[string]any{"type": "head"},
	}); code != proxysdk.DomainConflict {
		t.Fatalf("cap-1 session.fork expected CONFLICT, got %q", code)
	}

	// 2. Side Chat create at cap 1 MUST return CONFLICT with 0 session/close & 0 session/fork!
	if code := tc.callErrCode("5", proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": "s-sole", "parentStreamId": streamID, "sidechatId": "sc-fail",
	}); code != proxysdk.DomainConflict {
		t.Fatalf("cap-1 sidechat.create expected CONFLICT, got %q", code)
	}

	afterBytes, _ := os.ReadFile(rpcLog)
	if string(afterBytes) != string(beforeBytes) {
		t.Fatalf("cap-1 fork/sidechat MUST NOT evict source or issue native RPCs! before=%q after=%q", string(beforeBytes), string(afterBytes))
	}

	// 3. Source session s-sole remains intact and can run another turn!
	tc.call("6", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-sole", "streamId": streamID, "turnId": "t-2",
		"input": []map[string]any{{"type": "text", "text": "simple-ok"}}, "config": map[string]any{},
	})
	for n := range tc.notifCh {
		if n["method"] == proxysdk.NotifyTurnCompleted {
			break
		}
	}
	tc.call("7", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	<-exitCh
}

func TestAntigravityR5_P1_8_ReturnedNativeCollisionRetainsSlotWithoutExceedingCap2(t *testing.T) {
	for _, kind := range []string{"fork", "sidechat"} {
		t.Run(kind, func(t *testing.T) {
			fakeBin := makeFakeAgyScript(t)
			workspace := t.TempDir()
			dataDir := t.TempDir()
			synthHome := t.TempDir()
			forkOverride := filepath.Join(t.TempDir(), "fork_sid.txt")
			maxLiveFile := filepath.Join(t.TempDir(), "max_live.txt")

			completedCh := make(chan struct{}, 4)
			p, err := NewProxy(ProxyOptions{
				BinaryPath:        fakeBin,
				DataDir:           dataDir,
				MaxNativeSessions: 2,
				OSUserHome:        synthHome,
				Env: append(os.Environ(),
					"HOME="+synthHome,
					proxysdk.AgentHomeEnv+"="+synthHome,
					"FAKE_AGY_FORK_RETURN_SID_FILE="+forkOverride,
					"FAKE_AGY_RECORD_MAX_LIVE="+maxLiveFile,
				),
				Emit: func(method string, _ any) {
					if method == proxysdk.NotifyTurnCompleted {
						select {
						case completedCh <- struct{}{}:
						default:
						}
					}
				},
			})
			if err != nil {
				t.Fatalf("NewProxy: %v", err)
			}
			defer func() { _ = p.Close() }()

			_, _ = p.handle(context.Background(), proxysdk.WireRequest{
				Method: proxysdk.MethodInitialize,
				Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
			})

			createOne := func(id string) proxysdk.Session {
				r, _ := json.Marshal(map[string]any{"sessionId": id, "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
				res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r})
				if err != nil {
					t.Fatalf("create %s: %v", id, err)
				}
				return res.(proxysdk.SessionResult).Session
			}
			s1 := createOne("s1")
			nat1 := s1.NativeSession.ID
			_ = createOne("s2")
			s3 := createOne("s3") // hibernates s1

			// Run 1 turn on s3 so it has a fork boundary.
			tr, _ := json.Marshal(map[string]any{
				"sessionId": "s3", "streamId": s3.StreamID, "turnId": "t-s3",
				"input": []map[string]any{{"type": "text", "text": "simple-ok"}}, "config": map[string]any{},
			})
			if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnStart, Params: tr}); err != nil {
				t.Fatalf("turn.start s3: %v", err)
			}
			<-completedCh

			// Configure fake session/fork to collide with hibernated s1's nat1!
			_ = os.WriteFile(forkOverride, []byte(nat1), 0o600)
			var forkErr error
			if kind == "fork" {
				fr, _ := json.Marshal(map[string]any{
					"sourceSessionId": "s3", "sourceStreamId": s3.StreamID,
					"sessionId": "s-coll", "anchor": map[string]any{"type": "head"},
				})
				_, forkErr = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionFork, Params: fr})
			} else {
				sr, _ := json.Marshal(map[string]any{
					"parentSessionId": "s3", "parentStreamId": s3.StreamID, "sidechatId": "sc-coll",
				})
				_, forkErr = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSidechatCreate, Params: sr})
			}
			var domErr *proxysdk.DomainError
			if !errors.As(forkErr, &domErr) || domErr.Code != proxysdk.DomainConflict {
				t.Fatalf("%s: expected CONFLICT on colliding returned native ID, got %v", kind, forkErr)
			}

			// Verify hibernated s1 still logically owns nat1 AND slot is retained (len(slots) == 2)!
			p.mu.Lock()
			lo := p.logicalOwners[nativeLaneKey{laneKey: AgyLaunchProfile{}.Key(), nativeID: nat1}]
			slotCount := len(p.slots)
			p.mu.Unlock()
			if lo == nil || lo.sessionID != "s1" || lo.state != "hibernated" {
				t.Fatalf("%s: hibernated s1 ownership corrupted: %+v", kind, lo)
			}
			if slotCount != 2 {
				t.Fatalf("%s: colliding slot was freed instead of retained! len(slots)=%d want 2", kind, slotCount)
			}

			// Next admission at cap 2 MUST NOT push native peak to 3!
			_ = os.Remove(forkOverride)
			_ = createOne("s4")
			rawMax, err := os.ReadFile(maxLiveFile)
			if err != nil {
				t.Fatalf("read max_live: %v", err)
			}
			maxSeen, _ := strconv.Atoi(strings.TrimSpace(string(rawMax)))
			if maxSeen > 2 {
				t.Fatalf("%s: collision freed slot and exceeded cap 2! maxSeen=%d", kind, maxSeen)
			}
		})
	}
}

// --- Round 6 Regression Tests (R6-P1-1..R6-P1-7) ---

func TestAntigravityR6_P1_1_ZeroByteWriteErrorAfterCancelNeverLeavesPendingOrLateSettling(t *testing.T) {
	for iter := 0; iter < 15; iter++ {
		bw := &blockingWriteCloser{blockCh: make(chan struct{})}
		aw := startACPWriter(bw)

		sp := &proxysdk.SupervisedProcess{}
		c := NewACPClient(ACPClientOptions{})
		c.proc = sp
		c.writer = aw
		c.generation = 1

		p, err := NewProxy(ProxyOptions{DataDir: t.TempDir(), MaxNativeSessions: 1, Emit: func(string, any) {}})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}

		laneKey := AgyLaunchProfile{}.Key()
		nk := nativeLaneKey{laneKey: laneKey, nativeID: "nat-zero-write"}
		tok := p.attemptSeq.Add(1)
		if err := p.reserveLogicalOwner(context.Background(), nk, "s-zero", tok); err != nil {
			t.Fatalf("reserveLogicalOwner: %v", err)
		}
		slot, err := p.reserveCapacitySlot(context.Background())
		if err != nil {
			t.Fatalf("reserveCapacitySlot: %v", err)
		}

		var lateCountMu sync.Mutex
		lateCalls := 0
		onLate := func(lateGen int64, lateRaw json.RawMessage, lateErr error) {
			lateCountMu.Lock()
			lateCalls++
			lateCountMu.Unlock()
			p.mu.Lock()
			delete(p.slots, slot.id)
			p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(nk, slot, "s-zero", tok)
			p.mu.Unlock()
		}

		ctx, cancel := context.WithCancel(context.Background())
		callDone := make(chan bool, 1)
		go func() {
			_, latePending, gen, callErr := c.callOnProcWithLate(ctx, sp, aw, 1, "session/resume", map[string]any{"sessionId": nk.nativeID}, time.Second, onLate)
			if callErr != nil && latePending {
				p.mu.Lock()
				if curSlot, ok := p.slots[slot.id]; ok && curSlot == slot && curSlot.state == "reserved" {
					curSlot.state = "late_settling"
					curSlot.gen = gen
					curSlot.laneKey = laneKey
					curSlot.nativeID = nk.nativeID
					curSlot.ownerSessionID = "s-zero"
					curSlot.attemptToken = tok
					curSlot.client = c
				}
				if lo := p.logicalOwners[nk]; lo != nil && lo.attemptToken == tok && lo.state == "attaching" {
					lo.state = "late_settling"
					lo.lateSlot = slot
				}
				p.mu.Unlock()
			} else if callErr != nil {
				p.releaseSlot(slot)
				p.releaseLogicalOwner(nk, tok)
			}
			callDone <- latePending
		}()

		// Wait until writer loop has actually popped the job and entered bw.Write #1!
		for {
			bw.mu.Lock()
			w := bw.writes
			bw.mu.Unlock()
			if w >= 1 {
				break
			}
			time.Sleep(time.Millisecond)
		}

		// Cancel caller while Write #1 is blocked, then close bw so Write returns (0, io.ErrClosedPipe)!
		cancel()
		<-callDone
		_ = bw.Close()
		<-aw.done

		c.mu.Lock()
		pend := len(c.pending)
		c.mu.Unlock()
		p.mu.Lock()
		slotsLeft := len(p.slots)
		logicalLeft := len(p.logicalOwners)
		p.mu.Unlock()
		lateCountMu.Lock()
		lc := lateCalls
		lateCountMu.Unlock()

		if pend != 0 || slotsLeft != 0 || logicalLeft != 0 || lc > 1 {
			t.Fatalf("iter %d: 0-byte write error after cancel leaked state: pending=%d slots=%d logical=%d lateCalls=%d",
				iter, pend, slotsLeft, logicalLeft, lc)
		}

		// Subsequent cap-1 admission on the exact same native ID MUST succeed without CONFLICT!
		tok2 := p.attemptSeq.Add(1)
		if err := p.reserveLogicalOwner(context.Background(), nk, "s-zero-2", tok2); err != nil {
			t.Fatalf("iter %d: retry logical reserve failed: %v", iter, err)
		}
		slot2, err := p.reserveCapacitySlot(context.Background())
		if err != nil {
			t.Fatalf("iter %d: retry cap-1 slot reserve failed: %v", iter, err)
		}
		p.releaseSlot(slot2)
		p.releaseLogicalOwner(nk, tok2)
	}
}

func TestAntigravityR6_P1_2_PostOpenConfigFailureReconcilesPriorSettledSlot(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()

	p, err := NewProxy(ProxyOptions{
		BinaryPath:        fakeBin,
		DataDir:           dataDir,
		MaxNativeSessions: 2,
		CreateTimeout:     2 * time.Second,
		OSUserHome:        synthHome,
		Env: append(os.Environ(),
			"HOME="+synthHome,
			proxysdk.AgentHomeEnv+"="+synthHome,
			"FAKE_AGY_SLOW_FIRST_RESUME_MS=90",
			"FAKE_AGY_SLOW_CLOSE_MS=160",
		),
		Emit: func(_ string, _ any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})

	// 1. Occupy slot 1 with s-res.
	rRes, _ := json.Marshal(map[string]any{"sessionId": "s-res", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: rRes}); err != nil {
		t.Fatalf("create s-res: %v", err)
	}

	// 2. Attempt #1: resume nat-cfg with short 35ms timeout (enters late_settling; settles at 90ms).
	p.createTimeout = 35 * time.Millisecond
	r1, _ := json.Marshal(map[string]any{
		"sessionId": "s-cfg", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
		"nativeSession": map[string]any{"id": "nat-cfg"},
	})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r1}); err == nil {
		t.Fatal("expected attempt #1 to time out")
	}

	// 3. Attempt #2: retry same ID with INVALID post-open config ("mode": "invalid-mode-xyz").
	// Eviction of s-res takes 160ms; at 90ms Attempt #1 settles into prior_settled;
	// then Attempt #2 opens nat-cfg and FAILS in TranslateNativeConfig!
	p.createTimeout = 2 * time.Second
	r2, _ := json.Marshal(map[string]any{
		"sessionId": "s-cfg", "workspace": map[string]any{"cwd": workspace},
		"config":        map[string]any{"mode": "invalid-mode-xyz"},
		"nativeSession": map[string]any{"id": "nat-cfg"},
	})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r2}); err == nil {
		t.Fatal("expected attempt #2 to fail post-open config translation")
	}

	// Wait for unified rollback close of nat-cfg (160ms slow close) to finish!
	deadline := time.After(2 * time.Second)
	for {
		p.mu.Lock()
		nSlots := len(p.slots)
		p.mu.Unlock()
		if nSlots == 0 {
			break
		}
		select {
		case <-deadline:
			p.mu.Lock()
			var states []string
			for _, s := range p.slots {
				states = append(states, fmt.Sprintf("%d:%s:%s", s.id, s.nativeID, s.state))
			}
			p.mu.Unlock()
			t.Fatalf("prior_settled slot leaked after post-open config failure! slots=%v", states)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func TestAntigravityR6_P1_3_ClosingHibernatedSessionWithLeakedSlotPreservesGuard(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()
	failFlag := filepath.Join(t.TempDir(), "fail_close.flag")
	gate := filepath.Join(t.TempDir(), "release")

	p, err := NewProxy(ProxyOptions{
		BinaryPath:        fakeBin,
		DataDir:           dataDir,
		MaxNativeSessions: 2,
		CreateTimeout:     2 * time.Second,
		OSUserHome:        synthHome,
		Env: append(os.Environ(),
			"HOME="+synthHome,
			proxysdk.AgentHomeEnv+"="+synthHome,
			"FAKE_AGY_SLOW_FIRST_RESUME_MS=120",
			"FAKE_AGY_LATE_REPLY_GATE="+gate,
			"FAKE_AGY_CLOSE_FAIL_FLAG_FILE="+failFlag,
		),
		Emit: func(_ string, _ any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})

	createOne := func(id string) proxysdk.Session {
		r, _ := json.Marshal(map[string]any{"sessionId": id, "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
		res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r})
		if err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
		return res.(proxysdk.SessionResult).Session
	}
	s1 := createOne("s1")
	nat1 := s1.NativeSession.ID
	_ = createOne("s2")
	_ = createOne("s3") // hibernates s1

	// Trigger timed-out wake of hibernated s1 (reserveCapacitySlot evicts s2 cleanly,
	// then session/resume(nat1) times out while the fake holds its reply).
	// Enable close refusal right after timeout so the late session/close(nat1) is REFUSED!
	p.createTimeout = 300 * time.Millisecond
	p.mu.Lock()
	sess1 := p.sessions["s1"]
	p.mu.Unlock()
	if err := p.wakeIfHibernated(context.Background(), sess1); err == nil {
		t.Fatal("expected wakeIfHibernated to time out")
	}
	_ = os.WriteFile(failFlag, []byte("1"), 0o600)
	releaseLateReply(t, gate, p, nat1, "unclosed_leaked")
	p.createTimeout = 2 * time.Second

	// Verify nat1 actually has an unclosed_leaked slot BEFORE explicit close of s1!
	nk1 := nativeLaneKey{laneKey: AgyLaunchProfile{}.Key(), nativeID: nat1}
	p.mu.Lock()
	physBefore := p.findBlockingPhysicalSlotLocked(nk1)
	p.mu.Unlock()
	if physBefore == nil || physBefore.state != "unclosed_leaked" {
		t.Fatalf("test setup expected unclosed_leaked slot for nat1, got %+v", physBefore)
	}

	// Explicitly close hibernated s1 while its unclosed_leaked slot STILL lives!
	rc, _ := json.Marshal(map[string]any{"sessionId": "s1", "streamId": s1.StreamID})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionClose, Params: rc}); err != nil {
		t.Fatalf("session.close(s1): %v", err)
	}

	p.mu.Lock()
	lo := p.logicalOwners[nk1]
	p.mu.Unlock()
	if lo == nil || lo.state != "unclosed_leaked" {
		t.Fatalf("closing hibernated session with leaked slot dropped logical guard! lo=%+v", lo)
	}

	// While close is STILL refused, re-binding nat1 MUST fail (never coexist with leaked slot!).
	rRebind, _ := json.Marshal(map[string]any{
		"sessionId": "s-new", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
		"nativeSession": map[string]any{"id": nat1},
	})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: rRebind}); err == nil {
		t.Fatal("re-binding nat1 MUST fail while unclosed_leaked physical close is refused!")
	}

	// Once close succeeds, re-binding nat1 MUST reclaim the leaked slot first and bind cleanly with 1 slot!
	_ = os.Remove(failFlag)
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: rRebind}); err != nil {
		t.Fatalf("re-binding nat1 after close recovery failed: %v", err)
	}
	p.mu.Lock()
	nat1Slots := 0
	for _, s := range p.slots {
		if s.nativeID == nat1 {
			nat1Slots++
		}
	}
	p.mu.Unlock()
	if nat1Slots != 1 {
		t.Fatalf("expected exactly 1 live slot for nat1 after reclamation+rebind, got %d", nat1Slots)
	}
}

func TestAntigravityR6_P1_4_ConcurrentSameNativeReclamationSerializesCleanly(t *testing.T) {
	for _, allowRecovery := range []bool{false, true} {
		name := "close_fails"
		if allowRecovery {
			name = "close_succeeds"
		}
		t.Run(name, func(t *testing.T) {
			fakeBin := makeFakeAgyScript(t)
			workspace := t.TempDir()
			dataDir := t.TempDir()
			synthHome := t.TempDir()
			failFlag := filepath.Join(t.TempDir(), "fail_close.flag")

			p, err := NewProxy(ProxyOptions{
				BinaryPath:        fakeBin,
				DataDir:           dataDir,
				MaxNativeSessions: 2,
				OSUserHome:        synthHome,
				Env: append(os.Environ(),
					"HOME="+synthHome,
					proxysdk.AgentHomeEnv+"="+synthHome,
					"FAKE_AGY_SLOW_CLOSE_MS=90",
					"FAKE_AGY_CLOSE_FAIL_FLAG_FILE="+failFlag,
				),
				Emit: func(_ string, _ any) {},
			})
			if err != nil {
				t.Fatalf("NewProxy: %v", err)
			}
			defer func() { _ = p.Close() }()

			_, _ = p.handle(context.Background(), proxysdk.WireRequest{
				Method: proxysdk.MethodInitialize,
				Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
			})

			// Create s0, then close s0 with close refused -> leaves nat0 as unclosed_leaked!
			r0, _ := json.Marshal(map[string]any{"sessionId": "s0", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
			s0Res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r0})
			if err != nil {
				t.Fatalf("create s0: %v", err)
			}
			s0 := s0Res.(proxysdk.SessionResult).Session
			nat0 := s0.NativeSession.ID

			_ = os.WriteFile(failFlag, []byte("1"), 0o600)
			rc, _ := json.Marshal(map[string]any{"sessionId": "s0", "streamId": s0.StreamID})
			_, _ = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionClose, Params: rc})

			if allowRecovery {
				_ = os.Remove(failFlag)
			}

			// Launch TWO overlapping same-native requests concurrently!
			var wg sync.WaitGroup
			errs := make([]error, 2)
			for i := 0; i < 2; i++ {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					if idx == 1 {
						time.Sleep(15 * time.Millisecond) // overlap while idx==0 is mid-reclaiming!
					}
					r, _ := json.Marshal(map[string]any{
						"sessionId": fmt.Sprintf("s-race-%d", idx), "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
						"nativeSession": map[string]any{"id": nat0},
					})
					_, errs[idx] = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r})
				}(i)
			}
			wg.Wait()

			succeeded := 0
			for _, e := range errs {
				if e == nil {
					succeeded++
				}
			}
			p.mu.Lock()
			nat0Slots := 0
			for _, s := range p.slots {
				if s.nativeID == nat0 {
					nat0Slots++
				}
			}
			for _, sess := range p.sessions {
				if sess.slot != nil && sess.hibernated {
					p.mu.Unlock()
					t.Fatalf("invariant violation: session %s is simultaneously active (slot!=nil) and hibernated!", sess.id)
				}
			}
			p.mu.Unlock()

			if allowRecovery {
				if succeeded != 1 || nat0Slots != 1 {
					t.Fatalf("expected exactly 1 winner and 1 slot, got succeeded=%d nat0Slots=%d errs=%v", succeeded, nat0Slots, errs)
				}
			} else {
				if succeeded != 0 || nat0Slots != 1 {
					t.Fatalf("when close fails, BOTH concurrent callers must fail and leave 1 leaked slot; got succeeded=%d nat0Slots=%d errs=%v", succeeded, nat0Slots, errs)
				}
			}
		})
	}
}

func TestAntigravityR6_P1_5_ConsecutiveWakeRetriesNeverExceedCap1(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()
	maxLiveFile := filepath.Join(t.TempDir(), "max_live.txt")
	gate := filepath.Join(t.TempDir(), "release")

	p, err := NewProxy(ProxyOptions{
		BinaryPath:        fakeBin,
		DataDir:           dataDir,
		MaxNativeSessions: 1,
		CreateTimeout:     2 * time.Second,
		OSUserHome:        synthHome,
		Env: append(os.Environ(),
			"HOME="+synthHome,
			proxysdk.AgentHomeEnv+"="+synthHome,
			"FAKE_AGY_SLOW_FIRST_RESUME_MS=180",
			"FAKE_AGY_LATE_REPLY_GATE="+gate,
			"FAKE_AGY_RECORD_MAX_LIVE="+maxLiveFile,
		),
		Emit: func(_ string, _ any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})

	createOne := func(id string) {
		r, _ := json.Marshal(map[string]any{"sessionId": id, "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
		if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r}); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	createOne("sA")
	createOne("sB") // hibernates sA

	// Hold the first wake reply until the second wake has been rejected.
	p.createTimeout = 300 * time.Millisecond
	p.mu.Lock()
	sessA := p.sessions["sA"]
	p.mu.Unlock()
	if err := p.wakeIfHibernated(context.Background(), sessA); err == nil {
		t.Fatal("expected Wake #1 to time out")
	}

	// Immediate Wake #2 MUST reject cleanly WITHOUT clobbering Wake #1's token!
	if err := p.wakeIfHibernated(context.Background(), sessA); err == nil {
		t.Fatal("expected Wake #2 during late_settling to be rejected")
	}

	// Wait for Wake #1 late settlement + native session/close(natA) to complete.
	p.mu.Lock()
	pending := p.findBlockingPhysicalSlotLocked(nativeLaneKey{laneKey: sessA.laneKey, nativeID: sessA.nativeSessionID})
	settling := pending != nil && pending.state == "late_settling"
	p.mu.Unlock()
	if !settling {
		t.Fatal("first wake did not retain its late_settling slot")
	}
	releaseLateReply(t, gate, p, sessA.nativeSessionID, "")

	// Next session create at cap=1 MUST NOT exceed peak=1!
	p.createTimeout = 2 * time.Second
	createOne("sC")

	rawMax, err := os.ReadFile(maxLiveFile)
	if err != nil {
		t.Fatalf("read max_live: %v", err)
	}
	maxSeen, _ := strconv.Atoi(strings.TrimSpace(string(rawMax)))
	if maxSeen > 1 {
		t.Fatalf("consecutive wake retries exceeded cap=1! peak=%d", maxSeen)
	}
}

func TestAntigravityR6_P1_6_TurnOnNewGenerationResumesAndIgnoresStaleGenExit(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()
	rpcLog := filepath.Join(t.TempDir(), "rpcs.log")

	var mu sync.Mutex
	failedCount := 0
	completedCh := make(chan struct{}, 2)
	p, err := NewProxy(ProxyOptions{
		BinaryPath: fakeBin,
		DataDir:    dataDir,
		OSUserHome: synthHome,
		Env: append(os.Environ(),
			"HOME="+synthHome,
			proxysdk.AgentHomeEnv+"="+synthHome,
			"FAKE_AGY_RECORD_RPCS="+rpcLog,
		),
		Emit: func(method string, _ any) {
			mu.Lock()
			if method == proxysdk.NotifyTurnFailed {
				failedCount++
			}
			mu.Unlock()
			if method == proxysdk.NotifyTurnCompleted {
				select {
				case completedCh <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})
	r1, _ := json.Marshal(map[string]any{"sessionId": "s-reused", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
	sRes, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r1})
	if err != nil {
		t.Fatalf("create on gen 1: %v", err)
	}
	streamID := sRes.(proxysdk.SessionResult).Session.StreamID

	// Simulate gen 1 having cleared proc/initResp BEFORE onGenerationStopped/OnRuntimeStopped ran,
	// and gen 2 already started!
	p.plainClient.mu.Lock()
	oldProc := p.plainClient.proc
	oldWriter := p.plainClient.writer
	p.plainClient.proc = nil
	p.plainClient.writer = nil
	p.plainClient.initResp = nil
	p.plainClient.mu.Unlock()
	if oldWriter != nil {
		oldWriter.CloseWithError(errors.New("gen 1 closed"))
	}
	if oldProc != nil {
		_ = oldProc.Stop(time.Second)
	}
	if _, err := p.plainClient.EnsureStarted(context.Background()); err != nil {
		t.Fatalf("start gen 2: %v", err)
	}
	if gen := p.plainClient.RunningGeneration(); gen != 2 {
		t.Fatalf("expected running gen 2, got %d", gen)
	}

	// Start turn on original session (whose slot still carried stale gen=1)!
	tRaw, _ := json.Marshal(map[string]any{
		"sessionId": "s-reused", "streamId": streamID, "turnId": "t-on-gen2",
		"input": []map[string]any{{"type": "text", "text": "slow-ok"}}, "config": map[string]any{},
	})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnStart, Params: tRaw}); err != nil {
		t.Fatalf("turn.start on gen 2: %v", err)
	}

	// Verify attachment & turn are now bound to gen 2!
	p.mu.Lock()
	sess := p.sessions["s-reused"]
	slotGen := int64(0)
	if sess.slot != nil {
		slotGen = sess.slot.gen
	}
	turnGen := int64(0)
	if sess.activeTurn != nil {
		turnGen = sess.activeTurn.gen
	}
	p.mu.Unlock()
	if slotGen != 2 || turnGen != 2 {
		t.Fatalf("expected attachment and turn bound to gen 2, got slotGen=%d turnGen=%d", slotGen, turnGen)
	}

	// Fire delayed stale gen 1 teardown callbacks while gen 2 turn is running!
	p.onGenerationStopped(AgyLaunchProfile{}.Key(), 1)
	p.onLaneRuntimeStopped(AgyLaunchProfile{}.Key(), 1, errors.New("delayed gen 1 exit"))

	select {
	case <-completedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for gen 2 turn.completed")
	}

	mu.Lock()
	fc := failedCount
	mu.Unlock()
	if fc != 0 {
		t.Fatalf("stale gen 1 exit failed gen 2 turn! failedCount=%d", fc)
	}

	// Verify RPC sequence resumed session on gen 2 BEFORE session/prompt!
	rawRPCs, _ := os.ReadFile(rpcLog)
	lines := strings.Split(strings.TrimSpace(string(rawRPCs)), "\n")
	resumeIdx, promptIdx := -1, -1
	for i, l := range lines {
		if l == "session/resume" {
			resumeIdx = i
		}
		if l == "session/prompt" {
			promptIdx = i
		}
	}
	if resumeIdx < 0 || promptIdx < 0 || resumeIdx > promptIdx {
		t.Fatalf("expected session/resume on gen 2 BEFORE session/prompt, got rpcs=%v", lines)
	}
}

func TestAntigravityR6_P1_7_LateCollisionRetainsCollisionHeldSlot(t *testing.T) {
	cases := []struct {
		name string
		capN int
	}{
		{"late_fork", 3},
		{"late_sidechat", 3},
		{"late_session_new", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fakeBin := makeFakeAgyScript(t)
			workspace := t.TempDir()
			dataDir := t.TempDir()
			synthHome := t.TempDir()
			forkOverride := filepath.Join(t.TempDir(), "fork_sid.txt")
			newOverride := filepath.Join(t.TempDir(), "new_sid.txt")
			slowNewFlag := filepath.Join(t.TempDir(), "slow_new.flag")
			gate := filepath.Join(t.TempDir(), "release")
			maxLiveFile := filepath.Join(t.TempDir(), "max_live.txt")

			completedCh := make(chan struct{}, 4)
			env := append(os.Environ(),
				"HOME="+synthHome,
				proxysdk.AgentHomeEnv+"="+synthHome,
				"FAKE_AGY_FORK_RETURN_SID_FILE="+forkOverride,
				"FAKE_AGY_NEW_RETURN_SID_FILE="+newOverride,
				"FAKE_AGY_SLOW_NEW_FLAG_FILE="+slowNewFlag,
				"FAKE_AGY_SLOW_NEW_MS=160",
				"FAKE_AGY_LATE_REPLY_GATE="+gate,
				"FAKE_AGY_RECORD_MAX_LIVE="+maxLiveFile,
			)
			if tc.name != "late_session_new" {
				env = append(env, "FAKE_AGY_SLOW_FORK_MS=160")
			}

			p, err := NewProxy(ProxyOptions{
				BinaryPath:        fakeBin,
				DataDir:           dataDir,
				MaxNativeSessions: tc.capN,
				CreateTimeout:     2 * time.Second,
				OSUserHome:        synthHome,
				Env:               env,
				Emit: func(method string, _ any) {
					if method == proxysdk.NotifyTurnCompleted {
						select {
						case completedCh <- struct{}{}:
						default:
						}
					}
				},
			})
			if err != nil {
				t.Fatalf("NewProxy: %v", err)
			}
			defer func() { _ = p.Close() }()

			_, _ = p.handle(context.Background(), proxysdk.WireRequest{
				Method: proxysdk.MethodInitialize,
				Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
			})

			createOne := func(id string) proxysdk.Session {
				r, _ := json.Marshal(map[string]any{"sessionId": id, "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
				res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r})
				if err != nil {
					t.Fatalf("create %s: %v", id, err)
				}
				return res.(proxysdk.SessionResult).Session
			}

			// Create capN+1 sessions so s1 (nat1) is hibernated while capN sessions are live!
			s1 := createOne("s1")
			nat1 := s1.NativeSession.ID
			var lastSess proxysdk.Session
			for i := 2; i <= tc.capN+1; i++ {
				lastSess = createOne(fmt.Sprintf("s%d", i))
			}

			if tc.name != "late_session_new" {
				// Run 1 turn on lastSess so it has a valid fork boundary.
				tr, _ := json.Marshal(map[string]any{
					"sessionId": lastSess.ID, "streamId": lastSess.StreamID, "turnId": "t-src",
					"input": []map[string]any{{"type": "text", "text": "simple-ok"}}, "config": map[string]any{},
				})
				if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnStart, Params: tr}); err != nil {
					t.Fatalf("turn.start: %v", err)
				}
				<-completedCh
			}

			// Leave time for eviction and dispatch. The fake withholds the reply until released.
			shortCtx, shortCancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer shortCancel()
			switch tc.name {
			case "late_fork":
				_ = os.WriteFile(forkOverride, []byte(nat1), 0o600)
				fr, _ := json.Marshal(map[string]any{
					"sourceSessionId": lastSess.ID, "sourceStreamId": lastSess.StreamID,
					"sessionId": "s-late-fork", "anchor": map[string]any{"type": "head"},
				})
				if _, err := p.handle(shortCtx, proxysdk.WireRequest{Method: proxysdk.MethodSessionFork, Params: fr}); err == nil {
					t.Fatal("expected late_fork to time out")
				}
			case "late_sidechat":
				_ = os.WriteFile(forkOverride, []byte(nat1), 0o600)
				sr, _ := json.Marshal(map[string]any{
					"parentSessionId": lastSess.ID, "parentStreamId": lastSess.StreamID, "sidechatId": "sc-late",
				})
				if _, err := p.handle(shortCtx, proxysdk.WireRequest{Method: proxysdk.MethodSidechatCreate, Params: sr}); err == nil {
					t.Fatal("expected late_sidechat to time out")
				}
			case "late_session_new":
				_ = os.WriteFile(newOverride, []byte(nat1), 0o600)
				_ = os.WriteFile(slowNewFlag, []byte("1"), 0o600)
				p.createTimeout = 300 * time.Millisecond
				nr, _ := json.Marshal(map[string]any{"sessionId": "s-late-new", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
				if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: nr}); err == nil {
					t.Fatal("expected late_session_new to time out")
				}
				p.createTimeout = 2 * time.Second
			}

			releaseLateReply(t, gate, p, nat1, "collision_held")

			p.mu.Lock()
			heldCount := 0
			for _, s := range p.slots {
				if s.state == "collision_held" && s.nativeID == nat1 {
					heldCount++
				}
			}
			lo := p.logicalOwners[nativeLaneKey{laneKey: AgyLaunchProfile{}.Key(), nativeID: nat1}]
			p.mu.Unlock()
			if heldCount != 1 {
				t.Fatalf("%s: expected 1 collision_held slot for late collision, got %d", tc.name, heldCount)
			}
			if lo == nil || lo.sessionID != "s1" || lo.state != "hibernated" {
				t.Fatalf("%s: hibernated s1 logical ownership corrupted: %+v", tc.name, lo)
			}

			// Clear overrides and run another admission — peak MUST stay <= capN!
			_ = os.Remove(forkOverride)
			_ = os.Remove(newOverride)
			_ = os.Remove(slowNewFlag)
			_ = createOne("s-after")

			rawMax, err := os.ReadFile(maxLiveFile)
			if err != nil {
				t.Fatalf("read max_live: %v", err)
			}
			maxSeen, _ := strconv.Atoi(strings.TrimSpace(string(rawMax)))
			if maxSeen > tc.capN {
				t.Fatalf("%s: late collision bypassed collision_held and exceeded cap %d! peak=%d", tc.name, tc.capN, maxSeen)
			}

			// Stopping runtime MUST purge collision_held slot cleanly while keeping s1 hibernated!
			_ = p.plainClient.Stop()
			p.mu.Lock()
			slotsAfterStop := len(p.slots)
			loAfterStop := p.logicalOwners[nativeLaneKey{laneKey: AgyLaunchProfile{}.Key(), nativeID: nat1}]
			p.mu.Unlock()
			if slotsAfterStop != 0 || loAfterStop == nil || loAfterStop.sessionID != "s1" {
				t.Fatalf("%s: after stop expected 0 slots & s1 hibernated, got slots=%d lo=%+v", tc.name, slotsAfterStop, loAfterStop)
			}
		})
	}
}

// --- Round 7 Regression Tests (R7-P1-1..R7-P1-4) ---

type partialWriteCloser struct {
	mu      sync.Mutex
	blockCh chan struct{}
	wait    bool
	writes  int
	closed  bool
}

func (pw *partialWriteCloser) Write(p []byte) (int, error) {
	pw.mu.Lock()
	pw.writes++
	wait := pw.wait
	ch := pw.blockCh
	pw.mu.Unlock()
	if wait && ch != nil {
		<-ch
	}
	if len(p) > 0 {
		// Accept 1 byte of the NDJSON frame, then fail with io.ErrClosedPipe!
		return 1, io.ErrClosedPipe
	}
	return 0, io.ErrClosedPipe
}

func (pw *partialWriteCloser) Close() error {
	pw.mu.Lock()
	if !pw.closed {
		pw.closed = true
		if pw.blockCh != nil {
			close(pw.blockCh)
		}
	}
	pw.mu.Unlock()
	return nil
}

func TestR7_P1_1_PartialWriteNeverStrandsPendingOrLateSettling(t *testing.T) {
	for _, blocked := range []bool{false, true} {
		name := "immediate_partial"
		if blocked {
			name = "blocked_then_cancel_partial"
		}
		t.Run(name, func(t *testing.T) {
			for iter := 0; iter < 10; iter++ {
				pw := &partialWriteCloser{wait: blocked}
				if blocked {
					pw.blockCh = make(chan struct{})
				}
				aw := startACPWriter(pw)
				sp := &proxysdk.SupervisedProcess{}
				c := NewACPClient(ACPClientOptions{})
				c.proc = sp
				c.writer = aw
				c.generation = 1

				p, err := NewProxy(ProxyOptions{DataDir: t.TempDir(), MaxNativeSessions: 1, Emit: func(string, any) {}})
				if err != nil {
					t.Fatalf("NewProxy: %v", err)
				}
				laneKey := AgyLaunchProfile{}.Key()
				nk := nativeLaneKey{laneKey: laneKey, nativeID: "nat-partial"}
				tok := p.attemptSeq.Add(1)
				if err := p.reserveLogicalOwner(context.Background(), nk, "s-partial", tok); err != nil {
					t.Fatalf("reserveLogicalOwner: %v", err)
				}
				slot, err := p.reserveCapacitySlot(context.Background())
				if err != nil {
					t.Fatalf("reserveCapacitySlot: %v", err)
				}
				onLate := func(int64, json.RawMessage, error) {
					p.mu.Lock()
					delete(p.slots, slot.id)
					p.reconcileLogicalOwnerAfterPhysicalReleaseLocked(nk, slot, "s-partial", tok)
					p.mu.Unlock()
				}

				ctx, cancel := context.WithCancel(context.Background())
				doneCh := make(chan struct{})
				go func() {
					defer close(doneCh)
					_, latePending, gen, callErr := c.callOnProcWithLate(ctx, sp, aw, 1, "session/resume", map[string]any{"sessionId": nk.nativeID}, time.Second, onLate)
					if callErr != nil && latePending {
						p.mu.Lock()
						if curSlot, ok := p.slots[slot.id]; ok && curSlot == slot && curSlot.state == "reserved" {
							curSlot.state = "late_settling"
							curSlot.gen = gen
							curSlot.laneKey = laneKey
							curSlot.nativeID = nk.nativeID
							curSlot.ownerSessionID = "s-partial"
							curSlot.attemptToken = tok
							curSlot.client = c
						}
						if lo := p.logicalOwners[nk]; lo != nil && lo.attemptToken == tok && lo.state == "attaching" {
							lo.state = "late_settling"
							lo.lateSlot = slot
						}
						p.mu.Unlock()
					} else if callErr != nil {
						p.releaseSlot(slot)
						p.releaseLogicalOwner(nk, tok)
					}
				}()

				if blocked {
					for {
						pw.mu.Lock()
						w := pw.writes
						pw.mu.Unlock()
						if w >= 1 {
							break
						}
						time.Sleep(time.Millisecond)
					}
					cancel()
					<-doneCh
					_ = pw.Close()
				} else {
					<-doneCh
					cancel()
				}
				<-aw.done

				c.mu.Lock()
				pend := len(c.pending)
				c.mu.Unlock()
				p.mu.Lock()
				slotsLeft := len(p.slots)
				logicalLeft := len(p.logicalOwners)
				p.mu.Unlock()
				if pend != 0 || slotsLeft != 0 || logicalLeft != 0 {
					t.Fatalf("%s iter %d: partial write stranded state: pending=%d slots=%d logical=%d", name, iter, pend, slotsLeft, logicalLeft)
				}

				// Cap-1 retry MUST succeed immediately without CONFLICT!
				tok2 := p.attemptSeq.Add(1)
				if err := p.reserveLogicalOwner(context.Background(), nk, "s-partial-2", tok2); err != nil {
					t.Fatalf("%s iter %d: cap-1 retry logical failed: %v", name, iter, err)
				}
				slot2, err := p.reserveCapacitySlot(context.Background())
				if err != nil {
					t.Fatalf("%s iter %d: cap-1 retry slot failed: %v", name, iter, err)
				}
				p.releaseSlot(slot2)
				p.releaseLogicalOwner(nk, tok2)
			}
		})
	}
}

func TestR7_P1_2_ConsecutiveResumeTimeoutsNeverLeakPriorSettled(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()

	p, err := NewProxy(ProxyOptions{
		BinaryPath:        fakeBin,
		DataDir:           dataDir,
		MaxNativeSessions: 2,
		CreateTimeout:     35 * time.Millisecond,
		OSUserHome:        synthHome,
		Env: append(os.Environ(),
			"HOME="+synthHome,
			proxysdk.AgentHomeEnv+"="+synthHome,
			"FAKE_AGY_SLOW_ALL_RESUMES_MS=140",
		),
		Emit: func(_ string, _ any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})

	rReq, _ := json.Marshal(map[string]any{
		"sessionId": "s-consec", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
		"nativeSession": map[string]any{"id": "nat-consec"},
	})

	// 1. First resume times out at 35ms (1st native resume settles at ~140ms).
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: rReq}); err == nil {
		t.Fatal("expected attempt #1 to time out")
	}

	// 2. Retry starts immediately with 120ms budget (during which Attempt #1 settles at ~140ms into
	//    prior_settled, and then Attempt #2 ALSO times out at ~155ms before its 2nd resume finishes at ~180ms!).
	p.createTimeout = 120 * time.Millisecond
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: rReq}); err == nil {
		t.Fatal("expected attempt #2 to also time out")
	}

	// 3. Wait for both late responses + native session/close cleanup to settle completely!
	deadline := time.After(2 * time.Second)
	for {
		p.mu.Lock()
		ns := len(p.slots)
		nl := len(p.logicalOwners)
		p.mu.Unlock()
		if ns == 0 && nl == 0 {
			break
		}
		select {
		case <-deadline:
			p.mu.Lock()
			var sStates []string
			for _, s := range p.slots {
				sStates = append(sStates, fmt.Sprintf("%d:%s:%s", s.id, s.nativeID, s.state))
			}
			p.mu.Unlock()
			t.Fatalf("consecutive resume timeouts leaked state! slots=%v logical=%d", sStates, nl)
		case <-time.After(20 * time.Millisecond):
		}
	}

	// 4. Third identical retry with sufficient timeout MUST succeed without CONFLICT!
	p.createTimeout = 2 * time.Second
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: rReq}); err != nil {
		t.Fatalf("3rd identical retry after consecutive timeouts failed: %v", err)
	}
}

func TestR7_P1_3_PreHydrationNativeIDCollisionNeverExceedsCap2(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()
	newOverride := filepath.Join(t.TempDir(), "new_sid.txt")
	emptyFlag := filepath.Join(t.TempDir(), "empty_opts.flag")
	maxLiveFile := filepath.Join(t.TempDir(), "max_live.txt")

	p, err := NewProxy(ProxyOptions{
		BinaryPath:        fakeBin,
		DataDir:           dataDir,
		MaxNativeSessions: 2,
		CreateTimeout:     600 * time.Millisecond,
		OSUserHome:        synthHome,
		Env: append(os.Environ(),
			"HOME="+synthHome,
			proxysdk.AgentHomeEnv+"="+synthHome,
			"FAKE_AGY_NEW_RETURN_SID_FILE="+newOverride,
			"FAKE_AGY_EMPTY_OPTIONS_FLAG_FILE="+emptyFlag,
			"FAKE_AGY_RECORD_MAX_LIVE="+maxLiveFile,
		),
		Emit: func(_ string, _ any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})

	createOne := func(id string) proxysdk.Session {
		r, _ := json.Marshal(map[string]any{"sessionId": id, "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
		res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r})
		if err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
		return res.(proxysdk.SessionResult).Session
	}
	s1 := createOne("s1")
	nat1 := s1.NativeSession.ID
	_ = createOne("s2")
	_ = createOne("s3") // hibernates s1; live={s2, s3}

	// Next session/new returns hibernated s1's nat1 WITH EMPTY configOptions!
	_ = os.WriteFile(newOverride, []byte(nat1), 0o600)
	_ = os.WriteFile(emptyFlag, []byte("1"), 0o600)
	rColl, _ := json.Marshal(map[string]any{"sessionId": "s-coll", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
	_, collErr := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: rColl})
	var domErr *proxysdk.DomainError
	if !errors.As(collErr, &domErr) || domErr.Code != proxysdk.DomainConflict {
		t.Fatalf("pre-hydration native-ID collision must immediately return CONFLICT, got %v", collErr)
	}

	p.mu.Lock()
	held := 0
	for _, s := range p.slots {
		if s.state == "collision_held" && s.nativeID == nat1 {
			held++
		}
	}
	p.mu.Unlock()
	if held != 1 {
		t.Fatalf("expected 1 collision_held slot after pre-hydration collision, got %d", held)
	}

	// Remove flags and create s4 — peak MUST stay <= 2!
	_ = os.Remove(newOverride)
	_ = os.Remove(emptyFlag)
	_ = createOne("s4")

	rawMax, err := os.ReadFile(maxLiveFile)
	if err != nil {
		t.Fatalf("read max_live: %v", err)
	}
	maxSeen, _ := strconv.Atoi(strings.TrimSpace(string(rawMax)))
	if maxSeen > 2 {
		t.Fatalf("pre-hydration native-ID collision recycled slot and exceeded cap 2! peak=%d", maxSeen)
	}
}

func TestR7_P1_4_ForkAndSidechatCannotOverwriteSameHostIDUnclosedLeaked(t *testing.T) {
	for _, kind := range []string{"fork", "sidechat"} {
		t.Run(kind, func(t *testing.T) {
			fakeBin := makeFakeAgyScript(t)
			workspace := t.TempDir()
			dataDir := t.TempDir()
			synthHome := t.TempDir()
			failFlag := filepath.Join(t.TempDir(), "fail_close.flag")
			forkOverride := filepath.Join(t.TempDir(), "fork_sid.txt")

			completedCh := make(chan struct{}, 4)
			p, err := NewProxy(ProxyOptions{
				BinaryPath:        fakeBin,
				DataDir:           dataDir,
				MaxNativeSessions: 3,
				OSUserHome:        synthHome,
				Env: append(os.Environ(),
					"HOME="+synthHome,
					proxysdk.AgentHomeEnv+"="+synthHome,
					"FAKE_AGY_CLOSE_FAIL_FLAG_FILE="+failFlag,
					"FAKE_AGY_FORK_RETURN_SID_FILE="+forkOverride,
				),
				Emit: func(method string, _ any) {
					if method == proxysdk.NotifyTurnCompleted {
						select {
						case completedCh <- struct{}{}:
						default:
						}
					}
				},
			})
			if err != nil {
				t.Fatalf("NewProxy: %v", err)
			}
			defer func() { _ = p.Close() }()

			_, _ = p.handle(context.Background(), proxysdk.WireRequest{
				Method: proxysdk.MethodInitialize,
				Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
			})

			createOne := func(id string) proxysdk.Session {
				r, _ := json.Marshal(map[string]any{"sessionId": id, "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
				res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r})
				if err != nil {
					t.Fatalf("create %s: %v", id, err)
				}
				return res.(proxysdk.SessionResult).Session
			}
			src := createOne("src")
			tr, _ := json.Marshal(map[string]any{
				"sessionId": "src", "streamId": src.StreamID, "turnId": "t-src",
				"input": []map[string]any{{"type": "text", "text": "simple-ok"}}, "config": map[string]any{},
			})
			if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnStart, Params: tr}); err != nil {
				t.Fatalf("turn.start: %v", err)
			}
			<-completedCh

			// Create "kid" and close it with refused native cleanup -> leaves unclosed_leaked for natKid!
			kid := createOne("kid")
			natKid := kid.NativeSession.ID
			_ = os.WriteFile(failFlag, []byte("1"), 0o600)
			rc, _ := json.Marshal(map[string]any{"sessionId": "kid", "streamId": kid.StreamID})
			if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionClose, Params: rc}); err != nil {
				t.Fatalf("close kid: %v", err)
			}

			// Attempt fork / sidechat into the SAME Host ID "kid" returning the SAME unresolved natKid!
			_ = os.WriteFile(forkOverride, []byte(natKid), 0o600)
			var opErr error
			if kind == "fork" {
				fr, _ := json.Marshal(map[string]any{
					"sourceSessionId": "src", "sourceStreamId": src.StreamID,
					"sessionId": "kid", "anchor": map[string]any{"type": "head"},
				})
				_, opErr = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionFork, Params: fr})
			} else {
				sr, _ := json.Marshal(map[string]any{
					"parentSessionId": "src", "parentStreamId": src.StreamID, "sidechatId": "kid",
				})
				_, opErr = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSidechatCreate, Params: sr})
			}
			var domErr *proxysdk.DomainError
			if !errors.As(opErr, &domErr) || domErr.Code != proxysdk.DomainConflict {
				t.Fatalf("%s: same-Host-ID over unclosed_leaked must return CONFLICT, got %v", kind, opErr)
			}

			// Must NEVER have simultaneous unclosed_leaked + live slots for natKid!
			p.mu.Lock()
			leakedCount, liveCount := 0, 0
			for _, s := range p.slots {
				if s.nativeID == natKid {
					if s.state == "unclosed_leaked" {
						leakedCount++
					}
					if s.state == "live" {
						liveCount++
					}
				}
			}
			p.mu.Unlock()
			if leakedCount != 1 || liveCount != 0 {
				t.Fatalf("%s: expected 1 unclosed_leaked and 0 live slots for natKid, got leaked=%d live=%d", kind, leakedCount, liveCount)
			}
		})
	}
}

// --- Round 8 Regression Tests (R8-P1-1, R8-P1-2) ---

func TestR8_P1_1_ThirdRetryNeverStrandsPriorSettled(t *testing.T) {
	t.Run("ordinary_session", func(t *testing.T) {
		for _, capN := range []int{2, 3} {
			t.Run(fmt.Sprintf("cap_%d", capN), func(t *testing.T) {
				fakeBin := makeFakeAgyScript(t)
				workspace := t.TempDir()
				dataDir := t.TempDir()
				synthHome := t.TempDir()

				p, err := NewProxy(ProxyOptions{
					BinaryPath:        fakeBin,
					DataDir:           dataDir,
					MaxNativeSessions: capN,
					OSUserHome:        synthHome,
					Env: append(os.Environ(),
						"HOME="+synthHome,
						proxysdk.AgentHomeEnv+"="+synthHome,
						"FAKE_AGY_SLOW_ALL_RESUMES_MS=300",
					),
					Emit: func(string, any) {},
				})
				if err != nil {
					t.Fatalf("NewProxy: %v", err)
				}
				defer func() { _ = p.Close() }()

				_, _ = p.handle(context.Background(), proxysdk.WireRequest{
					Method: proxysdk.MethodInitialize,
					Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
				})

				// Warm up ACP runtime so deadlines hit session/resume directly.
				rWarm, _ := json.Marshal(map[string]any{
					"sessionId": "warm", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{},
				})
				warmRes, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: rWarm})
				if err != nil {
					t.Fatalf("warm create: %v", err)
				}
				warmSess := warmRes.(proxysdk.SessionResult).Session
				rcWarm, _ := json.Marshal(map[string]any{"sessionId": "warm", "streamId": warmSess.StreamID})
				if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionClose, Params: rcWarm}); err != nil {
					t.Fatalf("warm close: %v", err)
				}

				// Exact Codex repro: sequential 115ms -> 225ms -> 45ms deadlines against 300ms fake resume!
				resumeReq, _ := json.Marshal(map[string]any{
					"sessionId":     "s-chain",
					"workspace":     map[string]any{"cwd": workspace},
					"config":        map[string]any{},
					"nativeSession": map[string]any{"id": "nat-chain"},
				})
				for idx, budget := range []time.Duration{115 * time.Millisecond, 225 * time.Millisecond, 45 * time.Millisecond} {
					p.createTimeout = budget
					if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: resumeReq}); err == nil {
						t.Fatalf("attempt %d (budget=%v): expected timeout/failure", idx+1, budget)
					}
				}

				// Wait for all 3 timed-out attempts and late closes to settle cleanly.
				deadline := time.Now().Add(3 * time.Second)
				for time.Now().Before(deadline) {
					p.mu.Lock()
					sc := len(p.slots)
					lc := len(p.logicalOwners)
					p.mu.Unlock()
					if sc == 0 && lc == 0 {
						break
					}
					time.Sleep(15 * time.Millisecond)
				}
				p.mu.Lock()
				slotsLeft := len(p.slots)
				logicalLeft := len(p.logicalOwners)
				p.mu.Unlock()
				if slotsLeft != 0 || logicalLeft != 0 {
					t.Fatalf("cap=%d: 3rd retry stranded prior_settled! slots=%d logical=%d", capN, slotsLeft, logicalLeft)
				}

				// 4th identical retry with healthy budget MUST succeed with zero CONFLICT!
				p.createTimeout = 5 * time.Second
				res4, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: resumeReq})
				if err != nil {
					t.Fatalf("cap=%d: 4th identical retry after 3 chained timeouts failed: %v", capN, err)
				}
				if res4.(proxysdk.SessionResult).Session.NativeSession.ID != "nat-chain" {
					t.Fatalf("unexpected native id on 4th retry: %+v", res4)
				}
			})
		}
	})

	t.Run("detached_sidechat", func(t *testing.T) {
		fakeBin := makeFakeAgyScript(t)
		workspace := t.TempDir()
		dataDir := t.TempDir()
		synthHome := t.TempDir()
		completedCh := make(chan struct{}, 4)

		p, err := NewProxy(ProxyOptions{
			BinaryPath:        fakeBin,
			DataDir:           dataDir,
			MaxNativeSessions: 3,
			OSUserHome:        synthHome,
			Env: append(os.Environ(),
				"HOME="+synthHome,
				proxysdk.AgentHomeEnv+"="+synthHome,
				"FAKE_AGY_SLOW_ALL_RESUMES_MS=300",
			),
			Emit: func(method string, _ any) {
				if method == proxysdk.NotifyTurnCompleted {
					select {
					case completedCh <- struct{}{}:
					default:
					}
				}
			},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		defer func() { _ = p.Close() }()

		_, _ = p.handle(context.Background(), proxysdk.WireRequest{
			Method: proxysdk.MethodInitialize,
			Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
		})

		// Create parent, run 1 turn, create sidechat, then close sidechat cleanly to obtain detached resumeRef.
		rp, _ := json.Marshal(map[string]any{"sessionId": "parent", "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
		parentRes, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: rp})
		if err != nil {
			t.Fatalf("create parent: %v", err)
		}
		parent := parentRes.(proxysdk.SessionResult).Session

		tr, _ := json.Marshal(map[string]any{
			"sessionId": "parent", "streamId": parent.StreamID, "turnId": "t-p1",
			"input": []map[string]any{{"type": "text", "text": "simple-ok"}}, "config": map[string]any{},
		})
		if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnStart, Params: tr}); err != nil {
			t.Fatalf("turn.start parent: %v", err)
		}
		<-completedCh

		scCreate, _ := json.Marshal(map[string]any{
			"parentSessionId": "parent", "parentStreamId": parent.StreamID, "sidechatId": "sc-chain",
		})
		scRes, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSidechatCreate, Params: scCreate})
		if err != nil {
			t.Fatalf("sidechat.create: %v", err)
		}
		sc := scRes.(proxysdk.SidechatResult).Sidechat
		p.mu.Lock()
		scNativeID := p.sessions["sc-chain"].nativeSessionID
		p.mu.Unlock()
		// Close proxy 1 without tombstoning sc.ResumeRef, then start proxy 2 on the same DataDir
		// so sc.ResumeRef is genuinely detached (not tombstoned by sidechat.close).
		_ = p.Close()

		p2, err := NewProxy(ProxyOptions{
			BinaryPath:        fakeBin,
			DataDir:           dataDir,
			MaxNativeSessions: 3,
			OSUserHome:        synthHome,
			Env: append(os.Environ(),
				"HOME="+synthHome,
				proxysdk.AgentHomeEnv+"="+synthHome,
				"FAKE_AGY_SLOW_ALL_RESUMES_MS=300",
			),
			Emit: func(string, any) {},
		})
		if err != nil {
			t.Fatalf("NewProxy p2: %v", err)
		}
		defer func() { _ = p2.Close() }()
		_, _ = p2.handle(context.Background(), proxysdk.WireRequest{
			Method: proxysdk.MethodInitialize,
			Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
		})
		// Warm up p2's ACP runtime and re-attach parent so parent exists while sc-chain is detached.
		parentRes2, err := p2.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: rp})
		if err != nil {
			t.Fatalf("create parent on p2: %v", err)
		}
		_ = parentRes2

		// 3 sequential timed-out detached sidechat.resume retries (115ms -> 225ms -> 45ms)!
		scResume, _ := json.Marshal(map[string]any{
			"sidechatId":      "sc-chain",
			"parentSessionId": "parent",
			"resumeRef":       sc.ResumeRef,
		})
		for idx, budget := range []time.Duration{115 * time.Millisecond, 225 * time.Millisecond, 45 * time.Millisecond} {
			ctx, cancel := context.WithTimeout(context.Background(), budget)
			_, rerr := p2.handle(ctx, proxysdk.WireRequest{Method: proxysdk.MethodSidechatResume, Params: scResume})
			cancel()
			if rerr == nil {
				t.Fatalf("sidechat resume attempt %d (budget=%v): expected timeout/cancel", idx+1, budget)
			}
		}

		scNK := nativeLaneKey{laneKey: AgyLaunchProfile{}.Key(), nativeID: scNativeID}
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			p2.mu.Lock()
			lo := p2.logicalOwners[scNK]
			scSlots := 0
			for _, s := range p2.slots {
				if s.nativeID == scNativeID || s.ownerSessionID == "sc-chain" {
					scSlots++
				}
			}
			p2.mu.Unlock()
			if lo == nil && scSlots == 0 {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}
		p2.mu.Lock()
		lo := p2.logicalOwners[scNK]
		scSlots := 0
		for _, s := range p2.slots {
			if s.nativeID == scNativeID || s.ownerSessionID == "sc-chain" {
				scSlots++
			}
		}
		p2.mu.Unlock()
		if lo != nil || scSlots != 0 {
			t.Fatalf("detached sidechat 3rd retry stranded state! lo=%+v scSlots=%d", lo, scSlots)
		}

		// 4th detached sidechat.resume MUST succeed cleanly!
		res4, err := p2.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSidechatResume, Params: scResume})
		if err != nil {
			t.Fatalf("4th detached sidechat.resume failed after 3 chained timeouts: %v", err)
		}
		if res4.(proxysdk.SidechatResult).Sidechat.ID != "sc-chain" {
			t.Fatalf("unexpected sidechat snapshot: %+v", res4)
		}
		p2.mu.Lock()
		gotNative := p2.sessions["sc-chain"].nativeSessionID
		p2.mu.Unlock()
		if gotNative != scNativeID {
			t.Fatalf("unexpected sidechat native ID: got %q want %q", gotNative, scNativeID)
		}
	})
}

func TestR8_P1_2_LateSameHostIDSidechatCollisionRespectsSingleFlightReclaim(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	dataDir := t.TempDir()
	synthHome := t.TempDir()
	forkOverride := filepath.Join(t.TempDir(), "fork_sid.txt")
	failFlag := filepath.Join(t.TempDir(), "fail_close.flag")
	slowCloseFile := filepath.Join(t.TempDir(), "slow_close_ms.txt")
	closesLog := filepath.Join(t.TempDir(), "closes.log")
	completedCh := make(chan struct{}, 4)

	p, err := NewProxy(ProxyOptions{
		BinaryPath:        fakeBin,
		DataDir:           dataDir,
		MaxNativeSessions: 3,
		OSUserHome:        synthHome,
		Env: append(os.Environ(),
			"HOME="+synthHome,
			proxysdk.AgentHomeEnv+"="+synthHome,
			"FAKE_AGY_SLOW_FORK_MS=150",
			"FAKE_AGY_FORK_RETURN_SID_FILE="+forkOverride,
			"FAKE_AGY_CLOSE_FAIL_FLAG_FILE="+failFlag,
			"FAKE_AGY_SLOW_CLOSE_MS_FILE="+slowCloseFile,
			"FAKE_AGY_RECORD_CLOSES="+closesLog,
		),
		Emit: func(method string, _ any) {
			if method == proxysdk.NotifyTurnCompleted {
				select {
				case completedCh <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, _ = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})

	createOne := func(id string) proxysdk.Session {
		r, _ := json.Marshal(map[string]any{"sessionId": id, "workspace": map[string]any{"cwd": workspace}, "config": map[string]any{}})
		res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: r})
		if err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
		return res.(proxysdk.SessionResult).Session
	}

	parent := createOne("parent")
	tr, _ := json.Marshal(map[string]any{
		"sessionId": "parent", "streamId": parent.StreamID, "turnId": "t-p1",
		"input": []map[string]any{{"type": "text", "text": "simple-ok"}}, "config": map[string]any{},
	})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnStart, Params: tr}); err != nil {
		t.Fatalf("turn.start parent: %v", err)
	}
	<-completedCh

	// 1. Create kid/n and fail its close -> leaves unclosed_leaked slot for (lane, n).
	kid := createOne("kid")
	natKid := kid.NativeSession.ID
	_ = os.WriteFile(failFlag, []byte("1"), 0o600)
	rcKid, _ := json.Marshal(map[string]any{"sessionId": "kid", "streamId": kid.StreamID})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionClose, Params: rcKid}); err != nil {
		t.Fatalf("close kid: %v", err)
	}
	_ = os.Remove(failFlag)

	// 2. Launch delayed Side Chat fork with SAME Host ID "kid" returning natKid after 150ms,
	//    with a 50ms caller deadline so its late callback arrives WHILE reclamation is in flight!
	_ = os.WriteFile(forkOverride, []byte(natKid), 0o600)
	scReq, _ := json.Marshal(map[string]any{
		"parentSessionId": "parent", "parentStreamId": parent.StreamID, "sidechatId": "kid",
	})
	scCtx, scCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	_, scErr := p.handle(scCtx, proxysdk.WireRequest{Method: proxysdk.MethodSidechatCreate, Params: scReq})
	scCancel()
	if scErr == nil {
		t.Fatal("expected delayed sidechat.create to time out at 50ms")
	}

	// 3. Configure slow async close (440ms) and immediately start same-ID resume for kid/natKid,
	//    which triggers single-flight reclamation of the unclosed_leaked slot!
	_ = os.WriteFile(slowCloseFile, []byte("440"), 0o600)
	resumeReq, _ := json.Marshal(map[string]any{
		"sessionId":     "kid",
		"workspace":     map[string]any{"cwd": workspace},
		"config":        map[string]any{},
		"nativeSession": map[string]any{"id": natKid},
	})
	resumeDone := make(chan error, 1)
	go func() {
		_, rerr := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: resumeReq})
		resumeDone <- rerr
	}()

	// Wait past the 150ms delayed Side Chat fork arrival while the 440ms single-flight close is STILL in flight!
	time.Sleep(260 * time.Millisecond)

	nk := nativeLaneKey{laneKey: AgyLaunchProfile{}.Key(), nativeID: natKid}
	p.mu.Lock()
	loMid := p.logicalOwners[nk]
	loState := ""
	if loMid != nil {
		loState = loMid.state
	}
	reclaimingCount, evictingCount, collisionCount := 0, 0, 0
	for _, s := range p.slots {
		if s.nativeID == natKid {
			switch s.state {
			case "reclaiming":
				reclaimingCount++
			case "evicting":
				evictingCount++
			case "collision_held":
				collisionCount++
			}
		}
	}
	p.mu.Unlock()
	if loState != "reclaiming" {
		t.Fatalf("late same-Host-ID sidechat fork mutated reclaiming logical owner! got state=%q want reclaiming", loState)
	}
	if reclaimingCount != 1 || evictingCount != 0 || collisionCount != 1 {
		t.Fatalf("expected 1 reclaiming + 0 evicting + 1 collision_held slot during flight, got reclaiming=%d evicting=%d collision=%d",
			reclaimingCount, evictingCount, collisionCount)
	}

	// Resume must succeed cleanly once the single-flight 440ms close completes!
	if rerr := <-resumeDone; rerr != nil {
		t.Fatalf("same-ID resume after single-flight reclamation failed: %v", rerr)
	}

	// Verify EXACT close count for natKid: ONLY 2 closes total (initial refused close + 1 single-flight reclaim close), NEVER 3!
	rawCloses, err := os.ReadFile(closesLog)
	if err != nil {
		t.Fatalf("read closes.log: %v", err)
	}
	closeLines := strings.Split(strings.TrimSpace(string(rawCloses)), "\n")
	kidCloses := 0
	for _, line := range closeLines {
		if strings.TrimSpace(line) == natKid {
			kidCloses++
		}
	}
	if kidCloses != 2 {
		t.Fatalf("expected exactly 2 session/close calls for %s (1 initial refused + 1 single-flight reclaim), got %d (%q)", natKid, kidCloses, string(rawCloses))
	}
}
