package claude

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

// Opt-in packaged CLI check. No user frame, user profile or Provider credentials.
func TestClaudeCLILoopbackMCP(t *testing.T) {
	bin := os.Getenv("GIAN_TEST_CLAUDE_BIN")
	if bin == "" {
		t.Skip("set GIAN_TEST_CLAUDE_BIN to a native Claude CLI")
	}
	listed := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Authorization") != "Bearer fixture" || r.Header.Get("Origin") != "" {
			t.Error("unexpected MCP request headers")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var req struct {
			ID     json.RawMessage
			Method string
		}
		if json.NewDecoder(r.Body).Decode(&req) != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		result := map[string]any{}
		switch req.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-03-26", "capabilities": map[string]any{"tools": map[string]any{}}, "serverInfo": map[string]string{"name": "gian-host-mcp", "version": "0.8.1"}}
		case "tools/list":
			result["tools"] = []any{map[string]any{"name": "gian_call", "description": "Fixture", "inputSchema": map[string]string{"type": "object"}}}
			select {
			case listed <- struct{}{}:
			default:
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer server.Close()
	dir := t.TempDir()
	env := []string{"HOME=" + dir, "CLAUDE_CONFIG_DIR=" + dir, "PATH=/usr/bin:/bin", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1", "ANTHROPIC_BASE_URL=http://127.0.0.1:1"}
	sp := NewStreamProcess(bin, dir, env, func(string) string { return "" }, StreamCallbacks{})
	defer sp.Stop()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	services := []MCPServer{{Name: "gian", URL: server.URL + "/internal/mcp", Headers: map[string]string{"Authorization": "Bearer fixture"}}}
	for _, mode := range []string{"default", "plan", "acceptEdits", "dontAsk", "default"} {
		if err := sp.EnsureRunning(ctx, "71111111-1111-4111-8111-111111111111", false, "", mode, "", nil, services, ""); err != nil {
			t.Fatalf("%s: %v", mode, err)
		}
	}
	select {
	case <-listed:
	case <-ctx.Done():
		t.Fatal("no authenticated Claude tools/list during initialization")
	}
}
