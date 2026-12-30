package dsh

import (
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestDSHToolResultPreservesOriginalToolNameAndRedactsSecrets(t *testing.T) {
	const (
		secretKey    = "sk-dsh1234567890abcdef12345678"
		secretBearer = "Bearer dsh_secret_token_abcdef1234"
		safeURL      = "https://example.com/api/status?format=json"
	)

	// 1. Live path (service.go)
	svc := NewDshProxyService(ServiceOptions{})
	sess := &AttachedSession{
		ID:              "s-dsh-live",
		NativeSessionID: "nat-dsh-live",
		StreamID:        "stream-dsh-live",
		ActiveTurn:      "t-1",
		TurnOrder:       []string{"t-1"},
		TurnState: map[string]*TurnState{
			"t-1": {
				GianTurnID:   "t-1",
				SourceTurnID: SourceTurnID("nat-dsh-live", 0),
				Activities:   make(map[string]*ActivityState),
				Interactions: make(map[string]*InteractionState),
			},
		},
	}

	callEvs := svc.onToolCallLocked(sess, map[string]any{
		"turn":      0,
		"step":      0,
		"callId":    "call_opaque_999",
		"name":      "bash",
		"arguments": `{"command":"curl -H 'Authorization: ` + secretBearer + `' '` + safeURL + `'","api_key":"` + secretKey + `"}`,
	}, 1)
	if len(callEvs) != 1 {
		t.Fatalf("expected 1 tool call event, got %d", len(callEvs))
	}
	resEvs := svc.onToolResultLocked(sess, map[string]any{
		"turn": 0,
		"message": map[string]any{
			"callId":  "call_opaque_999",
			"content": "fetched " + safeURL + " token=" + secretKey,
		},
		"meta": map[string]any{
			"diffs": []any{
				map[string]any{
					"path":    "env.txt",
					"oldText": "TOKEN=old_token_123456",
					"newText": "TOKEN=" + secretKey + "\nURL=" + safeURL,
				},
			},
		},
	}, 2)
	if len(resEvs) < 2 {
		t.Fatalf("expected tool/result activity + diff event, got %d", len(resEvs))
	}

	actData := resEvs[0].Params["data"].(map[string]any)
	if actData["activityId"] != "call_opaque_999" {
		t.Fatalf("expected activityId call_opaque_999, got %v", actData["activityId"])
	}
	if actData["kind"] != "bash" || actData["title"] != "bash" {
		t.Fatalf("live tool/result overwrote tool name with callId: kind=%v title=%v", actData["kind"], actData["title"])
	}
	pres := actData["presentation"].(map[string]any)["data"].(map[string]any)
	if pres["name"] != "bash" {
		t.Fatalf("live tool/result presentation.data.name = %v, want bash", pres["name"])
	}

	rawLive, _ := proxysdk.MarshalCompactJSON(append(callEvs, resEvs...))
	liveBlob := string(rawLive)
	if strings.Contains(liveBlob, secretKey) || strings.Contains(liveBlob, "dsh_secret_token_abcdef1234") {
		t.Fatalf("secret leaked in live DSH tool/diff events: %s", liveBlob)
	}
	if !strings.Contains(liveBlob, proxysdk.RedactedPlaceholder) || !strings.Contains(liveBlob, safeURL) {
		t.Fatalf("expected redaction and preserved safe URL in live DSH events: %s", liveBlob)
	}

	// 2. Live interaction redaction
	intEvs := svc.onInteractionRequestedLocked(sess, BridgeNotification{
		Params: map[string]any{
			"turn":          0,
			"interactionId": "int-1",
			"kind":          "approval",
			"title":         "Run curl " + secretBearer,
			"description":   "uses " + secretKey + " on " + safeURL,
			"context":       map[string]any{"command": "API_KEY=" + secretKey + " curl " + safeURL},
		},
	})
	rawInt, _ := proxysdk.MarshalCompactJSON(intEvs)
	if strings.Contains(string(rawInt), secretKey) || strings.Contains(string(rawInt), "dsh_secret_token_abcdef1234") {
		t.Fatalf("secret leaked in DSH interaction event: %s", string(rawInt))
	}
	if !strings.Contains(string(rawInt), safeURL) {
		t.Fatalf("safe URL missing in DSH interaction event: %s", string(rawInt))
	}

	// 3. Replay path (adapter.go)
	proxy := &DshProxy{service: svc}
	seq := 0
	var cw *int64
	rCall := proxy.replayEventsFor("s-dsh-rep", "nat-dsh-rep", "rev", "replay-stream-1", "tool/call", map[string]any{
		"turn":      0,
		"step":      0,
		"callId":    "call_rep_42",
		"name":      "edit_file",
		"arguments": `{"path":"a.go","token":"` + secretKey + `","url":"` + safeURL + `"}`,
	}, 10, &seq, &cw)
	rRes := proxy.replayEventsFor("s-dsh-rep", "nat-dsh-rep", "rev", "replay-stream-1", "tool/result", map[string]any{
		"turn": 0,
		"message": map[string]any{
			"callId":  "call_rep_42",
			"content": "updated " + safeURL + " with " + secretBearer,
		},
		"meta": map[string]any{
			"diffs": []any{
				map[string]any{
					"path":    "a.go",
					"oldText": "const k = \"old\"",
					"newText": "const k = \"" + secretKey + "\"\n// " + safeURL,
				},
			},
		},
	}, 11, &seq, &cw)
	if len(rRes) < 2 {
		t.Fatalf("expected replay tool/result + diff events, got %d", len(rRes))
	}
	rData := rRes[0]["data"].(map[string]any)
	if rData["kind"] != "edit_file" || rData["title"] != "edit_file" {
		t.Fatalf("replay tool/result overwrote tool name with callId: kind=%v title=%v", rData["kind"], rData["title"])
	}
	rPres := rData["presentation"].(map[string]any)["data"].(map[string]any)
	if rPres["name"] != "edit_file" {
		t.Fatalf("replay tool/result presentation.data.name = %v, want edit_file", rPres["name"])
	}

	rawReplay, _ := proxysdk.MarshalCompactJSON(append(rCall, rRes...))
	replayBlob := string(rawReplay)
	if strings.Contains(replayBlob, secretKey) || strings.Contains(replayBlob, "dsh_secret_token_abcdef1234") {
		t.Fatalf("secret leaked in replayed DSH tool/diff events: %s", replayBlob)
	}
	if !strings.Contains(replayBlob, proxysdk.RedactedPlaceholder) || !strings.Contains(replayBlob, safeURL) {
		t.Fatalf("expected redaction and preserved safe URL in replayed DSH events: %s", replayBlob)
	}
}
