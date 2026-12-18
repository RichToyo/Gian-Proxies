package codex

import (
	"reflect"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestValidateTurnConfigAcceptsPairedNativeFullAccess(t *testing.T) {
	p := &Proxy{}
	validated, _, err := p.validateTurnConfig(proxysdk.ConfigMap{
		"approval_mode": "full-access", "approval_policy": "never", "sandbox_mode": "danger-full-access",
	})
	if err != nil {
		t.Fatal(err)
	}
	if validated["approval_policy"] != "never" || validated["sandbox_mode"] != "danger-full-access" {
		t.Fatalf("native full-access settings were dropped: %+v", validated)
	}
	if _, _, err := p.validateTurnConfig(proxysdk.ConfigMap{"approval_mode": "ask", "approval_policy": "never"}); err == nil {
		t.Fatal("expected native auto-approval without full-access mode to fail")
	}
}

func TestFullAccessPermissionConfigPersistsAcrossTurns(t *testing.T) {
	persisted := proxysdk.ConfigMap{
		"approval_mode": "full-access", "approval_policy": "never", "sandbox_mode": "danger-full-access",
	}
	for turn := 1; turn <= 2; turn++ {
		params := map[string]any{}
		applyCodexTurnPermissionConfig(params, persisted, false, "", nil, nil, "")
		if params["approvalPolicy"] != "never" {
			t.Fatalf("turn %d approvalPolicy = %+v", turn, params["approvalPolicy"])
		}
		if !reflect.DeepEqual(params["sandboxPolicy"], map[string]any{"type": "dangerFullAccess"}) {
			t.Fatalf("turn %d sandboxPolicy = %+v", turn, params["sandboxPolicy"])
		}
	}
}

func TestAcceptForSessionUsesNativeCodexDecision(t *testing.T) {
	for _, method := range []string{"item/commandExecution/requestApproval", "item/fileChange/requestApproval"} {
		reply := buildCodexApprovalReply(&pendingInteraction{method: method}, "acceptForSession", nil)
		if !reflect.DeepEqual(reply, map[string]any{"decision": "acceptForSession"}) {
			t.Fatalf("%s reply = %+v", method, reply)
		}
	}
}
