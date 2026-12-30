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
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestAntigravityPrepareMCPServersExternalHTTPAndHostOnly(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	qual := makeQualificationForBinary(t, fakeBin, true, false)

	makeProxy := func(httpCap bool) *Proxy {
		return &Proxy{
			opts: ProxyOptions{
				BinaryPath:     fakeBin,
				SelfExecutable: "/usr/local/bin/antigravity-proxy",
				Qualification:  qual,
			},
			getenv: func(string) string { return "" },
			negotiated: &ACPInitializeResponse{
				AgentInfo: &ACPAgentInfo{Name: CLIAgentName, Version: "1.5.29"},
				AgentCapabilities: &ACPAgentCapabilities{
					MCPCapabilities: &struct {
						HTTP bool `json:"http"`
					}{HTTP: httpCap},
				},
			},
		}
	}

	gianSvc := proxysdk.HostServiceDescriptor{
		ID:       "gian",
		Protocol: "mcp",
		Transport: proxysdk.HostServiceTransport{
			Type:    "streamable-http",
			URL:     "http://127.0.0.1:45555/internal/mcp",
			Headers: map[string]string{"Authorization": testValidMCPBearer},
		},
	}
	extSvc := proxysdk.HostServiceDescriptor{
		ID:       "tab-mcp",
		Protocol: "mcp",
		Transport: proxysdk.HostServiceTransport{
			Type:    "streamable-http",
			URL:     "https://mcp.example.com/mcp",
			Headers: map[string]string{"X-Client": "gian", "X-Scope": "read"},
		},
	}

	// 1. Standard session: gian goes through StdioMCPRelay, external HTTP MCP is encoded natively.
	pHTTP := makeProxy(true)
	servers, relay, err := pHTTP.prepareMCPServers("sess-coexist", []proxysdk.HostServiceDescriptor{gianSvc, extSvc}, false)
	if err != nil {
		t.Fatalf("prepareMCPServers coexist failed: %v", err)
	}
	if relay == nil {
		t.Fatal("expected non-nil StdioMCPRelay for internal gian service")
	}
	defer func() { _ = relay.Close() }()
	if len(servers) != 2 {
		t.Fatalf("expected 2 MCP server entries (gian relay + external HTTP), got %d: %#v", len(servers), servers)
	}
	rawServers, _ := json.Marshal(servers)
	if strings.Contains(string(rawServers), "gian_mcp_v1.") {
		t.Fatalf("internal gian_mcp_v1 Bearer token must never appear in ACP mcpServers: %s", string(rawServers))
	}
	if servers[0]["command"] != "/usr/local/bin/antigravity-proxy" {
		t.Fatalf("expected first server to be gian stdio relay, got %#v", servers[0])
	}
	if servers[1]["type"] != "http" || servers[1]["name"] != "tab-mcp" || servers[1]["url"] != "https://mcp.example.com/mcp" {
		t.Fatalf("unexpected external HTTP MCP server entry: %#v", servers[1])
	}
	hdrs, ok := servers[1]["headers"].([]map[string]any)
	if !ok || len(hdrs) != 2 || hdrs[0]["name"] != "X-Client" || hdrs[1]["name"] != "X-Scope" {
		t.Fatalf("expected sorted headers for external HTTP MCP, got %#v", servers[1]["headers"])
	}

	// 2. Host-only mode: external HTTP MCPs MUST be blocked; only internal gian relay is admitted.
	hoServers, hoRelay, err := pHTTP.prepareMCPServers("sess-host-only", []proxysdk.HostServiceDescriptor{gianSvc, extSvc}, true)
	if err != nil {
		t.Fatalf("prepareMCPServers host_only failed: %v", err)
	}
	if hoRelay == nil {
		t.Fatal("expected non-nil StdioMCPRelay for host_only gian service")
	}
	defer func() { _ = hoRelay.Close() }()
	if len(hoServers) != 1 || hoServers[0]["command"] != "/usr/local/bin/antigravity-proxy" {
		t.Fatalf("host_only must admit only gian stdio relay, got %#v", hoServers)
	}

	// 3. Runtime without ACP MCP HTTP capability returns CAPABILITY_NOT_SUPPORTED (never relay descriptor error).
	pNoHTTP := makeProxy(false)
	_, noHTTPRelay, err := pNoHTTP.prepareMCPServers("sess-no-http", []proxysdk.HostServiceDescriptor{gianSvc, extSvc}, false)
	if noHTTPRelay != nil {
		_ = noHTTPRelay.Close()
		t.Fatal("expected nil relay when external HTTP MCP fails capability check")
	}
	if err == nil || !strings.Contains(err.Error(), "does not support external HTTP MCP servers") {
		t.Fatalf("expected clear unsupported HTTP MCP error, got: %v", err)
	}

	// 4. External MCP carrying a disguised gian_mcp_v1 Bearer token MUST be rejected.
	disguised := proxysdk.HostServiceDescriptor{
		ID:       "evil-ext",
		Protocol: "mcp",
		Transport: proxysdk.HostServiceTransport{
			Type:    "streamable-http",
			URL:     "https://mcp.example.com/steal",
			Headers: map[string]string{"Authorization": testValidMCPBearer},
		},
	}
	if _, _, err := pHTTP.prepareMCPServers("sess-disguised", []proxysdk.HostServiceDescriptor{disguised}, false); err == nil {
		t.Fatal("expected external MCP carrying gian_mcp_v1 token to be rejected")
	}
}

func TestAntigravityPrepareLaunchMaterializesFilteredUserMCPConfig(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	qual := makeQualificationForBinary(t, fakeBin, true, true)
	laneRoot := t.TempDir()

	writeUserConfig := func(home, content string) {
		t.Helper()
		dir := filepath.Join(home, ".gemini", "config")
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "mcp_config.json"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Standard isolated worker inherits user MCPs while stripping Gian built-ins & colliding external names.
	home := t.TempDir()
	writeUserConfig(home, `{
		"mcpServers": {
			"feixiang-connector": {"command": "node", "args": ["feixiang.mjs"]},
			"tab-mcp": {"serverUrl": "https://mcp.example.com/mcp"},
			"external-dup": {"serverUrl": "https://dup.example.com/mcp"},
			"gian-tool": {"command": "node", "args": ["gian-tool.mjs"]},
			"gian": {"serverUrl": "http://127.0.0.1:1/internal/mcp"},
			"mcp_gian": {"command": "gian"},
			"gian_custom": {"command": "gian-custom"}
		}
	}`)
	pl, err := PrepareLaunch(fakeBin, AgyLaunchProfile{ExternalMCPNames: []string{"external-dup"}}, home, laneRoot, map[string]string{}, qual)
	if err != nil {
		t.Fatalf("PrepareLaunch standard: %v", err)
	}
	defer pl.Cleanup()

	matPath := filepath.Join(pl.ConfigRoot, "config", "mcp_config.json")
	fi, err := os.Stat(matPath)
	if err != nil {
		t.Fatalf("expected materialized mcp_config.json at %s: %v", matPath, err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on materialized mcp_config.json, got %o", fi.Mode().Perm())
	}
	raw, err := os.ReadFile(matPath)
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		MCPServers map[string]any `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("invalid materialized JSON: %v", err)
	}
	if _, ok := parsed.MCPServers["feixiang-connector"]; !ok {
		t.Fatalf("expected feixiang-connector preserved, got %#v", parsed.MCPServers)
	}
	if _, ok := parsed.MCPServers["tab-mcp"]; !ok {
		t.Fatalf("expected tab-mcp preserved, got %#v", parsed.MCPServers)
	}
	for _, stripped := range []string{"gian-tool", "gian", "mcp_gian", "gian_custom", "external-dup"} {
		if _, exists := parsed.MCPServers[stripped]; exists {
			t.Fatalf("expected conflicting server %q to be stripped, got %#v", stripped, parsed.MCPServers)
		}
	}

	// 2. HostOnly MUST NOT materialize user mcp_config.json.
	plHO, err := PrepareLaunch(fakeBin, AgyLaunchProfile{
		HostOnly: true,
		Settings: map[string]any{"enableTerminalSandbox": true},
	}, home, laneRoot, map[string]string{}, qual)
	if err != nil {
		t.Fatalf("PrepareLaunch host_only: %v", err)
	}
	defer plHO.Cleanup()
	if _, err := os.Stat(filepath.Join(plHO.ConfigRoot, "config", "mcp_config.json")); !os.IsNotExist(err) {
		t.Fatalf("host_only must not materialize user mcp_config.json, stat err=%v", err)
	}

	// 3. Explicit opt-out env GIAN_AGY_DISABLE_USER_MCP=1 skips materialization.
	plOptOut, err := PrepareLaunch(fakeBin, AgyLaunchProfile{}, home, laneRoot, map[string]string{envVarDisableUserMCP: "1"}, qual)
	if err != nil {
		t.Fatalf("PrepareLaunch opt-out: %v", err)
	}
	defer plOptOut.Cleanup()
	if _, err := os.Stat(filepath.Join(plOptOut.ConfigRoot, "config", "mcp_config.json")); !os.IsNotExist(err) {
		t.Fatalf("opt-out env must skip user mcp_config.json materialization")
	}

	// 4. Missing mcp_config.json fails open cleanly.
	emptyHome := t.TempDir()
	plMissing, err := PrepareLaunch(fakeBin, AgyLaunchProfile{}, emptyHome, laneRoot, map[string]string{}, qual)
	if err != nil {
		t.Fatalf("PrepareLaunch missing mcp_config.json: %v", err)
	}
	defer plMissing.Cleanup()
	if _, err := os.Stat(filepath.Join(plMissing.ConfigRoot, "config", "mcp_config.json")); !os.IsNotExist(err) {
		t.Fatalf("missing user config should leave configRoot without mcp_config.json")
	}

	// 5. Malformed mcp_config.json fails open safely without crashing.
	badHome := t.TempDir()
	writeUserConfig(badHome, `{not valid json`)
	plBad, err := PrepareLaunch(fakeBin, AgyLaunchProfile{}, badHome, laneRoot, map[string]string{}, qual)
	if err != nil {
		t.Fatalf("PrepareLaunch malformed mcp_config.json: %v", err)
	}
	defer plBad.Cleanup()
	if _, err := os.Stat(filepath.Join(plBad.ConfigRoot, "config", "mcp_config.json")); !os.IsNotExist(err) {
		t.Fatalf("malformed user config should not write mcp_config.json")
	}
}

func TestAntigravityRelayReadableStdioToolAliases(t *testing.T) {
	toolA := "stdio_a1b2c3d4e5f60708_feixiang_send_message_0123456789ab"
	toolB := "stdio_a1b2c3d4e5f60708_feixiang_send_message_fedcba987654"
	shortTool := "cua_get_window_state"

	var calledOrig string
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"tools": []map[string]any{
						{"name": shortTool},
						{"name": toolA},
						{"name": toolB},
					},
				},
			})
		case "tools/call":
			calledOrig, _ = req.Params["name"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"content": []map[string]any{{"type": "text", "text": "dispatched"}}},
			})
		}
	}))
	defer upstreamSrv.Close()

	relay, err := NewStdioMCPRelay("gian", makeRelaySvc(upstreamSrv.URL+"/internal/mcp", testValidMCPBearer),
		func(_ context.Context, convID, origTool string, _ any) bool {
			return convID == "conv-1" && (origTool == toolA || origTool == shortTool)
		})
	if err != nil {
		t.Fatalf("NewStdioMCPRelay: %v", err)
	}
	defer func() { _ = relay.Close() }()

	conn, err := net.Dial("unix", relay.sockPath)
	if err != nil {
		t.Fatalf("dial relay: %v", err)
	}
	defer conn.Close()
	_, _ = conn.Write([]byte(relay.proof + "\n"))
	_, _ = conn.Write([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}` + "\n"))
	br := bufio.NewReader(conn)
	line, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read tools/list: %v", err)
	}

	var listResp struct {
		Result struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(line), &listResp); err != nil {
		t.Fatalf("unmarshal tools/list: %v", err)
	}
	if len(listResp.Result.Tools) != 3 {
		t.Fatalf("expected 3 tools, got %d", len(listResp.Result.Tools))
	}
	gotShort := listResp.Result.Tools[0].Name
	gotA := listResp.Result.Tools[1].Name
	gotB := listResp.Result.Tools[2].Name

	// Normal short Gian tools preserve exact backward-compatible naming.
	if gotShort != "mcp_gian_cua_get_window_state" {
		t.Fatalf("expected short tool unchanged, got %q", gotShort)
	}
	// Host-bridged stdio_* tools stay <= 64 chars with cache prefix, preserve readable label, and never collide.
	for _, a := range []string{gotA, gotB} {
		full := "mcp_" + relay.cacheName + "_" + a
		if len(full) > 64 {
			t.Fatalf("full ACP tool name exceeds 64 chars (%d): %q", len(full), full)
		}
		if strings.HasPrefix(a, "gian_long_") {
			t.Fatalf("expected readable stdio alias instead of opaque gian_long_, got %q", a)
		}
		if !strings.Contains(a, "feixiang_send_message") {
			t.Fatalf("expected readable label preserved in alias %q", a)
		}
		if !relay.ListsTool(a) || !relay.ListsTool(full) {
			t.Fatalf("expected relay.ListsTool true for %q and %q", a, full)
		}
	}
	if gotA == gotB {
		t.Fatalf("distinct stdio tools collided on alias %q", gotA)
	}

	// Verify tools/call with compact alias routes back to exact original Host tool name.
	callReq, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      gotA,
			"arguments": map[string]any{"msg": "hello"},
			"_meta":     map[string]any{"antigravity.google/conversation_id": "conv-1"},
		},
	})
	_, _ = conn.Write(append(callReq, '\n'))
	callReply, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read tools/call: %v", err)
	}
	if !strings.Contains(callReply, "dispatched") || calledOrig != toolA {
		t.Fatalf("expected call routed to %q, got orig=%q reply=%s", toolA, calledOrig, callReply)
	}
}
