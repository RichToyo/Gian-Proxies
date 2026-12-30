package claude

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestClaudeUserMCPUnblockingAndHostOnlyStrictness(t *testing.T) {
	// Standard session omits --strict-mcp-config while keeping --mcp-config for Gian services.
	stdArgs := BuildStreamArgs(StreamArgsSpec{
		ClaudeSessionID: "sess-std",
		MCPConfigPath:   "/tmp/gian-mcp.json",
		PermissionMode:  "default",
	})
	if slices.Contains(stdArgs, "--strict-mcp-config") {
		t.Fatalf("standard session must omit --strict-mcp-config so user/project MCPs merge: %v", stdArgs)
	}
	if !slices.Contains(stdArgs, "--mcp-config") {
		t.Fatalf("standard session must keep --mcp-config when hostServices are present: %v", stdArgs)
	}

	// Standard session without hostServices omits both flags.
	plainArgs := BuildStreamArgs(StreamArgsSpec{
		ClaudeSessionID: "sess-plain",
		PermissionMode:  "default",
	})
	if slices.Contains(plainArgs, "--strict-mcp-config") || slices.Contains(plainArgs, "--mcp-config") {
		t.Fatalf("plain standard session should not pass strict or empty mcp flags: %v", plainArgs)
	}

	// host_only MUST preserve --strict-mcp-config even with no MCPConfigPath.
	hoArgs := BuildStreamArgs(StreamArgsSpec{
		HostOnly:        true,
		ClaudeSessionID: "sess-ho",
		MCPConfigPath:   "/tmp/gian-mcp.json",
		PermissionMode:  "bypassPermissions",
	})
	if !slices.Contains(hoArgs, "--strict-mcp-config") {
		t.Fatalf("host_only session must keep --strict-mcp-config: %v", hoArgs)
	}
	if !slices.Contains(hoArgs, "--mcp-config") {
		t.Fatalf("host_only session must keep --mcp-config when hostServices exist: %v", hoArgs)
	}
}

func TestClaudeToolRedactionLiveAndReplay(t *testing.T) {
	const (
		secretBearer = "Bearer super_secret_token_9876543210"
		secretKey    = "sk-live1234567890abcdef123456"
		safeURL      = "https://docs.example.com/search?q=golang&page=2"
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
	defer p.Close()

	s := &claudeSession{
		id:       "s-redact",
		streamID: "stream-redact",
		activeTurn: &activeTurn{
			turnID:       "turn-1",
			sourceTurnID: "turn-1",
			toolOpen:     make(map[string]string),
			interactions: make(map[string]*pendingInteraction),
		},
	}

	p.onToolUse(s, "call-1", "Bash", map[string]any{
		"command": "curl -H 'Authorization: " + secretBearer + "' '" + safeURL + "'",
		"api_key": secretKey,
	})
	p.onToolResult(s, "call-1", "fetched "+safeURL+" with token="+secretKey, false)

	rawEmitted, _ := proxysdk.MarshalCompactJSON(emitted)
	blob := string(rawEmitted)
	if strings.Contains(blob, "super_secret_token_9876543210") || strings.Contains(blob, secretKey) {
		t.Fatalf("secret leaked in live Claude tool events: %s", blob)
	}
	if !strings.Contains(blob, proxysdk.RedactedPlaceholder) {
		t.Fatalf("expected redaction placeholder in live Claude tool events: %s", blob)
	}
	if !strings.Contains(blob, safeURL) {
		t.Fatalf("expected non-secret URL preserved in live Claude tool events: %s", blob)
	}

	// Replay path (history.go) must also redact tool_use inputs and tool_result outputs.
	fakeHome := t.TempDir()
	workDir := t.TempDir()
	getenv := func(k string) string {
		if k == "HOME" {
			return fakeHome
		}
		return ""
	}
	transcriptPath := sessionTranscriptPath("claude-s1", workDir, getenv)
	if err := os.MkdirAll(filepath.Dir(transcriptPath), 0o700); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"user","uuid":"u1","timestamp":"2026-12-30T00:00:00Z","message":{"role":"user","content":"run curl"}}`,
		`{"type":"assistant","uuid":"a1","timestamp":"2026-12-30T00:00:01Z","message":{"id":"m1","role":"assistant","content":[{"type":"tool_use","id":"tu-r1","name":"Bash","input":{"command":"curl -H \"Authorization: ` + secretBearer + `\" ` + safeURL + `","token":"` + secretKey + `"}}]}}`,
		`{"type":"user","uuid":"u2","timestamp":"2026-12-30T00:00:02Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu-r1","content":"ok ` + safeURL + ` api_key=` + secretKey + `","is_error":false}]}}`,
	}
	if err := os.WriteFile(transcriptPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, events := ReplayNativeSession("s-redact", "claude-s1", workDir, getenv)
	rawReplay, _ := proxysdk.MarshalCompactJSON(events)
	replayBlob := string(rawReplay)
	if strings.Contains(replayBlob, "super_secret_token_9876543210") || strings.Contains(replayBlob, secretKey) {
		t.Fatalf("secret leaked in replayed Claude tool events: %s", replayBlob)
	}
	if !strings.Contains(replayBlob, proxysdk.RedactedPlaceholder) {
		t.Fatalf("expected redaction placeholder in replayed Claude tool events: %s", replayBlob)
	}
	if !strings.Contains(replayBlob, safeURL) {
		t.Fatalf("expected non-secret URL preserved in replayed Claude tool events: %s", replayBlob)
	}
}
