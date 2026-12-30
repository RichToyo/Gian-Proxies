package grok

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestGrokUserMCPUnblockingAndRestrictedLanes(t *testing.T) {
	// 1. Standard interactive session (restrictUserMCP=false, no hostServices):
	// must NOT pass --deny MCPTool(*) or --disallowed-tools search_tool,use_tool.
	stdArgs := BuildSpawnArgs(nil, []string{"user_srv"}, false)
	if slices.Contains(stdArgs, "--deny") || slices.Contains(stdArgs, "MCPTool(*)") || slices.Contains(stdArgs, "search_tool,use_tool") {
		t.Fatalf("standard session without hostServices should allow user MCPs, got args: %v", stdArgs)
	}
	if !slices.Equal(stdArgs, []string{"agent", "--no-leader", "stdio"}) {
		t.Fatalf("unexpected standard spawn args: %v", stdArgs)
	}

	// 2. Restricted lane (host_only / sidechat / aux) without hostServices:
	// MUST keep --deny MCPTool(*) and --disallowed-tools search_tool,use_tool.
	restrictedArgs := BuildSpawnArgs(nil, []string{"user_srv"}, true)
	if !slices.Contains(restrictedArgs, "MCPTool(*)") || !slices.Contains(restrictedArgs, "search_tool,use_tool") {
		t.Fatalf("restricted lane without hostServices must deny all MCP tools, got args: %v", restrictedArgs)
	}

	// 3. Host MCP admitted session (restrictUserMCP=true, admitted={"gian"}):
	// MUST deny non-admitted disk servers while allowing admitted "gian".
	admitted := &AdmittedHostMCP{
		Servers: []map[string]any{{"type": "http", "name": "gian", "url": "http://127.0.0.1:9999/mcp"}},
		Names:   []string{"gian"},
	}
	admittedArgs := BuildSpawnArgs(admitted, []string{"gian", "rogue_srv"}, true)
	if !slices.Contains(admittedArgs, "MCPTool(rogue_srv__*)") {
		t.Fatalf("expected non-admitted disk server denied, got args: %v", admittedArgs)
	}
	if slices.Contains(admittedArgs, "MCPTool(gian__*)") {
		t.Fatalf("admitted server must not be denied, got args: %v", admittedArgs)
	}
}

func TestGrokToolDiffAndApprovalRedaction(t *testing.T) {
	const (
		secretKey    = "ghp_1234567890abcdefghij1234567890abcd"
		secretBearer = "Bearer grok_secret_token_abcdef123456"
		safeURL      = "https://api.example.com/v1/items?limit=10"
	)

	var emitted []map[string]any
	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit: func(method string, params any) {
			raw, _ := json.Marshal(params)
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			m["_method"] = method
			emitted = append(emitted, m)
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	turn := &grokActiveTurn{
		turnID:       "t-1",
		sourceTurnID: "t-1",
		activityOpen: make(map[string]string),
		interactions: make(map[string]*grokPendingInteraction),
	}
	s := &grokSession{
		id:         "s-grok-redact",
		streamID:   "stream-grok",
		activeTurn: turn,
	}

	p.publishTurnUpdate(s, turn, map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    "tc-1",
		"title":         "Run curl -H 'Authorization: " + secretBearer + "' " + safeURL,
		"status":        "completed",
		"rawInput":      map[string]any{"command": "export GITHUB_TOKEN=" + secretKey + " && curl " + safeURL},
		"rawOutput":     map[string]any{"stdout": "fetched " + safeURL + " with " + secretKey},
		"content": []any{
			map[string]any{
				"type":    "diff",
				"path":    "config.env",
				"oldText": "API_TOKEN=old_value_123456",
				"newText": "API_TOKEN=" + secretKey + "\nDOCS=" + safeURL,
			},
		},
	})

	rawEmitted, _ := json.Marshal(emitted)
	blob := string(rawEmitted)
	if strings.Contains(blob, secretKey) || strings.Contains(blob, "grok_secret_token_abcdef123456") {
		t.Fatalf("secret leaked in Grok tool/diff events: %s", blob)
	}
	if !strings.Contains(blob, proxysdk.RedactedPlaceholder) {
		t.Fatalf("expected redaction placeholder in Grok tool/diff events: %s", blob)
	}
	if !strings.Contains(blob, safeURL) {
		t.Fatalf("expected non-secret URL preserved in Grok tool/diff events: %s", blob)
	}

	// Verify permission approval context redaction.
	turn.publishingStart = true // capture via deferred early queue without blocking
	req := acp.PermissionRequest{
		SessionID: "nat-1",
		ToolCall: map[string]any{
			"title":    "Execute with " + secretBearer,
			"rawInput": map[string]any{"token": secretKey, "url": safeURL},
		},
		Options: []acp.PermissionOption{{OptionID: "allow", Name: "Allow", Kind: "allow_once"}},
	}
	owner := &acp.Client{}
	s.client = owner
	s.nativeSessionID = "nat-1"
	p.mu.Lock()
	p.sessions[s.id] = s
	p.byNative[s.nativeSessionID] = s
	p.mu.Unlock()

	doneCh := make(chan acp.PermissionResponse, 1)
	go func() {
		doneCh <- p.onPermissionRequest(owner, req)
	}()

	// Wait until early approval is queued, then inspect and cancel it.
	for {
		p.mu.Lock()
		n := len(turn.early)
		if n > 0 {
			earlyData := turn.early[0].data
			turn.dropEarlyLocked()
			p.mu.Unlock()
			rawPerm, _ := json.Marshal(earlyData)
			permBlob := string(rawPerm)
			if strings.Contains(permBlob, secretKey) || strings.Contains(permBlob, "grok_secret_token_abcdef123456") {
				t.Fatalf("secret leaked in Grok approval context: %s", permBlob)
			}
			if !strings.Contains(permBlob, proxysdk.RedactedPlaceholder) || !strings.Contains(permBlob, safeURL) {
				t.Fatalf("expected redaction and safe URL in Grok approval context: %s", permBlob)
			}
			break
		}
		p.mu.Unlock()
	}
	<-doneCh
}
