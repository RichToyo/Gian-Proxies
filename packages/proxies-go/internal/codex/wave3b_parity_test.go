package codex

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func waitCodexNotif(t *testing.T, h *codexTestHarness, method string) map[string]any {
	t.Helper()
	deadline := time.After(8 * time.Second)
	for {
		select {
		case msg, ok := <-h.notifs:
			if !ok {
				t.Fatalf("notification channel closed while waiting for %s", method)
			}
			if msg["method"] == method {
				return msg
			}
		case <-deadline:
			t.Fatalf("timed out waiting for notification %s", method)
		}
	}
}

func TestWave3bCodexLocalFileAndModesAndNativeDelete(t *testing.T) {
	recDir := t.TempDir()
	turnRec := filepath.Join(recDir, "turn.json")
	archiveRec := filepath.Join(recDir, "archive.json")
	h := startCodexHarness(t, map[string]string{
		"FAKE_CODEX_RECORD_TURN":    turnRec,
		"FAKE_CODEX_RECORD_ARCHIVE": archiveRec,
	})

	// 1. Initialize advertises input.localFile and session.native.delete.
	initResp := h.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.9.0"},
	})
	caps, _ := initResp["capabilities"].(map[string]any)
	if caps[proxysdk.CapInputLocalFile] != float64(1) {
		t.Fatalf("expected %s=1, got %v", proxysdk.CapInputLocalFile, caps)
	}
	if caps[proxysdk.CapSessionNativeDelete] != float64(1) {
		t.Fatalf("expected %s=1, got %v", proxysdk.CapSessionNativeDelete, caps)
	}

	// 2. Catalog lists localFile input and plan/read-only approval modes.
	catRaw, _ := json.Marshal(h.call(proxysdk.MethodCatalogList, map[string]any{}))
	var cat proxysdk.CatalogResult
	if err := json.Unmarshal(catRaw, &cat); err != nil {
		t.Fatalf("unmarshal catalog: %v", err)
	}
	hasLocalFile := false
	for _, in := range cat.Input {
		if in.Type == "localFile" {
			hasLocalFile = true
		}
	}
	if !hasLocalFile {
		t.Fatalf("expected localFile in catalog.input, got %+v", cat.Input)
	}
	var approvalChoices map[string]bool
	for _, opt := range cat.ConfigOptions {
		if opt.ID == "approval_mode" {
			approvalChoices = make(map[string]bool)
			for _, ch := range opt.Choices {
				if s, ok := ch.Value.(string); ok {
					approvalChoices[s] = true
				}
			}
		}
	}
	if !approvalChoices["plan"] || !approvalChoices["read-only"] {
		t.Fatalf("expected plan and read-only choices in approval_mode, got %+v", approvalChoices)
	}

	// 3. Create session, send turn with localFile + approval_mode=plan, verify mention projection and readOnly sandbox.
	workDir := t.TempDir()
	sessResp := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-w3b",
		"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":    map[string]any{},
	})
	sessObj := sessResp["session"].(map[string]any)
	streamID := sessObj["streamId"].(string)
	nativeID := sessObj["nativeSession"].(map[string]any)["id"].(string)

	// Attempting to delete an attached native session MUST fail with SESSION_BUSY.
	delBusy := h.callRaw(proxysdk.MethodSessionNativeDelete, map[string]any{"nativeSessionId": nativeID})
	errObj, _ := delBusy["error"].(map[string]any)
	if errObj == nil {
		t.Fatalf("expected SESSION_BUSY deleting attached native session, got %v", delBusy)
	}
	errData, _ := errObj["data"].(map[string]any)
	if errData["domainCode"] != string(proxysdk.DomainSessionBusy) {
		t.Fatalf("expected SESSION_BUSY, got %+v", errObj)
	}

	// Start a turn with localFile + approval_mode=plan.
	h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-w3b",
		"streamId":  streamID,
		"turnId":    "t-plan-file",
		"input": []map[string]any{
			{"type": "text", "text": "simple-turn inspect file"},
			{"type": "localFile", "path": "notes/spec.md"},
		},
		"config": map[string]any{"approval_mode": "plan"},
	})
	waitCodexNotif(t, h, proxysdk.NotifyTurnCompleted)

	// Verify the recorded turn/start payload from the fake app-server.
	rawTurn, err := os.ReadFile(turnRec)
	if err != nil {
		t.Fatalf("read recorded turn.json: %v", err)
	}
	var turnPayload map[string]any
	if err := json.Unmarshal(rawTurn, &turnPayload); err != nil {
		t.Fatalf("unmarshal turn.json: %v", err)
	}
	sb, _ := turnPayload["sandboxPolicy"].(map[string]any)
	if sb["type"] != "readOnly" || turnPayload["approvalPolicy"] != "on-request" {
		t.Fatalf("expected plan mode readOnly+on-request, got sandbox=%v approval=%v", sb, turnPayload["approvalPolicy"])
	}
	inputs, _ := turnPayload["input"].([]any)
	if len(inputs) != 2 {
		t.Fatalf("expected 2 inputs, got %+v", inputs)
	}
	mention, _ := inputs[1].(map[string]any)
	wantPath := filepath.Clean(filepath.Join(workDir, "notes/spec.md"))
	if mention["type"] != "mention" || mention["name"] != "spec.md" || mention["path"] != wantPath {
		t.Fatalf("unexpected localFile mention projection: %+v (want path %s)", mention, wantPath)
	}

	// 4. Close session, then session.native.delete archives the thread cleanly.
	h.call(proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "s-w3b",
		"streamId":  streamID,
	})
	delOK := h.call(proxysdk.MethodSessionNativeDelete, map[string]any{"nativeSessionId": nativeID})
	if delOK["ok"] != true {
		t.Fatalf("expected ok:true from session.native.delete, got %+v", delOK)
	}
	rawArchive, err := os.ReadFile(archiveRec)
	if err != nil {
		t.Fatalf("read recorded archive.json: %v", err)
	}
	var archPayload map[string]any
	if err := json.Unmarshal(rawArchive, &archPayload); err != nil || archPayload["threadId"] != nativeID {
		t.Fatalf("unexpected thread/archive payload: %s", string(rawArchive))
	}
}

func TestWave3bCodexTurnSteerBusyOverWire(t *testing.T) {
	h := startCodexHarness(t, map[string]string{
		"FAKE_CODEX_STEER_BUSY": "1",
	})
	h.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.9.0"},
	})
	workDir := t.TempDir()
	sessResp := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-steer-busy",
		"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":    map[string]any{},
	})
	streamID := sessResp["session"].(map[string]any)["streamId"].(string)

	h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-steer-busy",
		"streamId":  streamID,
		"turnId":    "t-busy",
		"input":     []map[string]any{{"type": "text", "text": "cancel-me"}},
		"config":    map[string]any{},
	})
	waitCodexNotif(t, h, proxysdk.NotifyTurnStarted)

	steerResp := h.callRaw(proxysdk.MethodTurnSteer, map[string]any{
		"sessionId": "s-steer-busy",
		"streamId":  streamID,
		"turnId":    "t-busy",
		"input":     []map[string]any{{"type": "text", "text": "redirect"}},
	})
	errObj, _ := steerResp["error"].(map[string]any)
	if errObj == nil {
		t.Fatalf("expected error on refused turn.steer, got %+v", steerResp)
	}
	errData, _ := errObj["data"].(map[string]any)
	if errData["domainCode"] != string(proxysdk.DomainSessionBusy) || errData["retryable"] != true {
		t.Fatalf("expected retryable SESSION_BUSY for refused steer, got %+v", errObj)
	}

	h.call(proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "s-steer-busy",
		"streamId":  streamID,
		"turnId":    "t-busy",
	})
	waitCodexNotif(t, h, proxysdk.NotifyTurnCompleted)
}

func TestWave3bCodexPermissionConfigPreservesHostOnlyAndReadOnly(t *testing.T) {
	for _, mode := range []string{"plan", "read-only"} {
		tp := map[string]any{}
		applyCodexTurnPermissionConfig(tp, proxysdk.ConfigMap{"approval_mode": mode}, false, "", nil, nil, "")
		sb, _ := tp["sandboxPolicy"].(map[string]any)
		if sb["type"] != "readOnly" || tp["approvalPolicy"] != "on-request" || tp["approvalsReviewer"] != "user" {
			t.Fatalf("mode %s produced unexpected turnParams: %+v", mode, tp)
		}
	}
	for _, mode := range []string{"full-access", "plan", "auto"} {
		tp := map[string]any{}
		applyCodexTurnPermissionConfig(tp, proxysdk.ConfigMap{"approval_mode": mode}, true, "", nil, nil, "")
		sb, _ := tp["sandboxPolicy"].(map[string]any)
		if sb["type"] != "readOnly" || tp["approvalPolicy"] != "never" {
			t.Fatalf("textOnly/host_only with mode %s must stay readOnly+never, got %+v", mode, tp)
		}
	}
}

func TestWave3bCodexRefusedSteerMapsToSessionBusy(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		wantCode  proxysdk.DomainCode
		wantRetry bool
	}{
		{
			name:      "busy_rpc_refusal",
			err:       &AppServerError{Code: -32000, Message: "turn/steer refused: turn is busy processing tool execution"},
			wantCode:  proxysdk.DomainSessionBusy,
			wantRetry: true,
		},
		{
			name:      "generic_rpc_refusal_in_flight",
			err:       &AppServerError{Code: -32600, Message: "cannot steer right now"},
			wantCode:  proxysdk.DomainSessionBusy,
			wantRetry: true,
		},
		{
			name:      "turn_already_ended",
			err:       &AppServerError{Code: -32000, Message: "no active turn to steer"},
			wantCode:  proxysdk.DomainTurnNotFound,
			wantRetry: false,
		},
		{
			name:      "auth_required",
			err:       &AppServerError{Code: -32000, Message: "401 unauthorized: please sign in again"},
			wantCode:  proxysdk.DomainRuntimeAuthRequired,
			wantRetry: false,
		},
		{
			name:      "timeout",
			err:       context.DeadlineExceeded,
			wantCode:  proxysdk.DomainRuntimeUnavailable,
			wantRetry: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mapped := mapCodexSteerErr(tc.err)
			var domErr *proxysdk.DomainError
			if !errors.As(mapped, &domErr) {
				t.Fatalf("expected DomainError, got %T (%v)", mapped, mapped)
			}
			if domErr.Code != tc.wantCode || domErr.Retryable != tc.wantRetry {
				t.Fatalf("got code=%s retryable=%v, want code=%s retryable=%v (msg=%q)",
					domErr.Code, domErr.Retryable, tc.wantCode, tc.wantRetry, domErr.Message)
			}
			if strings.Contains(string(domErr.Code), "INTERNAL") {
				t.Fatalf("must not map to INTERNAL: %+v", domErr)
			}
		})
	}
}
