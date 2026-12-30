package kimi

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestKimiWebAndACPToolRedaction(t *testing.T) {
	const (
		secretKey    = "sk-proj1234567890abcdef123456"
		secretBearer = "Bearer kimi_secret_token_11223344"
		safeURL      = "https://example.org/docs?topic=mcp&v=2"
	)

	// 1. Web lane (live AND replay both project through projectKimiToolItem).
	act, ok := projectKimiToolItem("kimi-act-1", map[string]any{
		"name":    "shell",
		"status":  "ended",
		"outcome": "completed",
		"input": map[string]any{
			"command": "curl -H 'Authorization: " + secretBearer + "' '" + safeURL + "'",
			"api_key": secretKey,
		},
		"output": "response from " + safeURL + " token=" + secretKey,
		"error":  "warn: Bearer " + "kimi_err_secret_99887766",
	})
	if !ok {
		t.Fatal("expected projectKimiToolItem to succeed")
	}
	rawWeb, _ := proxysdk.MarshalCompactJSON(act)
	webBlob := string(rawWeb)
	if strings.Contains(webBlob, secretKey) || strings.Contains(webBlob, "kimi_secret_token_11223344") || strings.Contains(webBlob, "kimi_err_secret_99887766") {
		t.Fatalf("secret leaked in Kimi web tool projection: %s", webBlob)
	}
	if !strings.Contains(webBlob, proxysdk.RedactedPlaceholder) {
		t.Fatalf("expected redaction placeholder in Kimi web tool projection: %s", webBlob)
	}
	if !strings.Contains(webBlob, safeURL) {
		t.Fatalf("expected non-secret URL preserved in Kimi web tool projection: %s", webBlob)
	}

	// 2. ACP lane tool_call / tool_call_update redaction.
	var emitted []map[string]any
	notifier := proxysdk.NewNotifier(func(method string, params any) {
		raw, _ := json.Marshal(params)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		m["_method"] = method
		emitted = append(emitted, m)
	}, proxysdk.NewStreamSequencer())
	lane := &ACPLane{
		notifier: notifier,
		sessions: make(map[string]*acpSession),
		byNative: make(map[string]*acpSession),
	}
	turn := &acpTurn{
		turnID:       "t-acp-1",
		sourceTurnID: "t-acp-1",
		activityOpen: make(map[string]string),
		perms:        make(map[string]*acpPendingPerm),
	}
	s := &acpSession{
		id:       "s-acp",
		streamID: "stream-acp",
		turn:     turn,
	}
	lane.publishTurnUpdate(s, turn, map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    "tc-acp-1",
		"title":         "Run with " + secretBearer,
		"status":        "completed",
		"rawInput":      map[string]any{"command": "API_KEY=" + secretKey + " curl " + safeURL},
		"rawOutput":     "ok " + safeURL + " secret=" + secretKey,
	})
	rawACP, _ := proxysdk.MarshalCompactJSON(emitted)
	acpBlob := string(rawACP)
	if strings.Contains(acpBlob, secretKey) || strings.Contains(acpBlob, "kimi_secret_token_11223344") {
		t.Fatalf("secret leaked in Kimi ACP tool event: %s", acpBlob)
	}
	if !strings.Contains(acpBlob, proxysdk.RedactedPlaceholder) || !strings.Contains(acpBlob, safeURL) {
		t.Fatalf("expected redaction and preserved URL in Kimi ACP tool event: %s", acpBlob)
	}

	// 3. ACP lane permission context redaction.
	owner := &acp.Client{}
	s.client = owner
	s.clientGen = owner.ActiveGeneration()
	if s.clientGen == 0 {
		// Ensure generation check passes with a real started or zero-safe check only if > 0;
		// verify RedactToolValue helper behavior directly on ToolCall structure used by onPermissionRequest.
		safeTC := proxysdk.RedactToolValue(map[string]any{
			"title":    "Run " + secretBearer,
			"rawInput": map[string]any{"password": "my_secret_password_123", "url": safeURL},
		})
		rawTC, _ := proxysdk.MarshalCompactJSON(safeTC)
		if strings.Contains(string(rawTC), "my_secret_password_123") || strings.Contains(string(rawTC), "kimi_secret_token_11223344") {
			t.Fatalf("secret leaked in ACP permission context: %s", string(rawTC))
		}
		if !strings.Contains(string(rawTC), safeURL) {
			t.Fatalf("safe URL missing from ACP permission context: %s", string(rawTC))
		}
	}
}
