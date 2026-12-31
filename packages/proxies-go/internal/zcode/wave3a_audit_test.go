package zcode

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestWave3a_ZCodePostLoginSignedOutSessionRecovery(t *testing.T) {
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	fakeNode := filepath.Join(dir, "fake-node.sh")
	script := fmt.Sprintf("#!/bin/sh\nGO_WANT_ZCD_W3A_RECOVERY=1 exec %q -test.run=^TestWave3a_ZCodeRecoveryHelper$ -- \"$@\"\n", selfExe)
	if err := os.WriteFile(fakeNode, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake node: %v", err)
	}
	fakeBin := filepath.Join(dir, "zcode.cjs")
	if err := os.WriteFile(fakeBin, []byte("// fake\n"), 0o644); err != nil {
		t.Fatalf("write fake bin: %v", err)
	}
	stateFile := filepath.Join(dir, "logged_in.flag")
	logFile := filepath.Join(dir, "rpc.log")

	facts := NewModelFactStore()
	tr := NewZCodeTransport(TransportOptions{
		RuntimeBin: fakeBin,
		NodeBin:    fakeNode,
		CWD:        dir,
		Env: map[string]string{
			"ZCD_W3A_STATE_FILE": stateFile,
			"ZCD_W3A_LOG_FILE":   logFile,
		},
	})
	if err := tr.Start(); err != nil {
		t.Fatalf("transport start: %v", err)
	}
	defer func() { _ = tr.Stop() }()

	adapter := NewZcodeAdapter(tr, AdapterOptions{
		CatalogWorkspace: dir,
		RuntimeBin:       fakeBin,
		ModelFacts:       facts,
	})
	ctx := context.Background()

	// 1. Open session while signed out: catalog has 0 models and session has no confirmed model.
	catBefore, err := adapter.readModelCatalog(ctx)
	if err != nil {
		t.Fatalf("readModelCatalog while signed out: %v", err)
	}
	if len(availableModelsFrom(catBefore.Settings)) != 0 {
		t.Fatalf("expected 0 models while signed out, got %+v", catBefore.Settings)
	}
	adapter.mu.Lock()
	adapter.catalogModelState = catBefore
	adapter.mu.Unlock()

	rec, err := adapter.registry.BeginAttach("s-signedout", "ns-signedout", "rk-1")
	if err != nil {
		t.Fatalf("BeginAttach: %v", err)
	}
	// Simulate signed-out placeholder model (or nil model) recorded at session creation.
	adapter.registry.SetConfirmedSettings("s-signedout", ConfirmedNativeSettings{
		Model: &ConfirmedModelRef{ProviderID: "zcode-unconfigured", ModelID: "none"},
	})

	// 2. Simulate user signing in via `zcode login`: catalog now advertises default model.
	if err := os.WriteFile(stateFile, []byte("1"), 0o600); err != nil {
		t.Fatalf("write state flag: %v", err)
	}

	// 3. Call turnStart WITHOUT explicit turn_config.model: must fall back to catalog
	// default model, invoke session/setModel with default reasoning level, and pass
	// modelSelection in sendText so the turn succeeds cleanly!
	res, err := adapter.turnStart(ctx, map[string]any{
		"sessionId": "s-signedout",
		"streamId":  rec.StreamID,
		"turnId":    "t-after-login",
		"input":     []any{map[string]any{"type": "text", "text": "hello after login"}},
		"config":    map[string]any{},
	})
	if err != nil {
		t.Fatalf("turnStart after login failed: %v", err)
	}
	acc, ok := res.(proxysdk.AcceptedTurnResult)
	if !ok || !acc.Accepted || acc.TurnID != "t-after-login" {
		t.Fatalf("unexpected turnStart result: %#v", res)
	}

	// Verify rec now has confirmed default model + thought level persisted.
	updated := adapter.registry.Get("s-signedout")
	if updated == nil || updated.ConfirmedNativeSettings.Model == nil ||
		updated.ConfirmedNativeSettings.Model.ProviderID != "bigmodel" ||
		updated.ConfirmedNativeSettings.Model.ModelID != "glm-5.1" ||
		updated.ConfirmedNativeSettings.ThoughtLevel != "high" {
		t.Fatalf("expected confirmed default model bigmodel/glm-5.1 (high), got %+v", updated)
	}

	// Verify RPC log recorded session/setModel and sendText with modelSelection.
	rawLog, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatalf("read rpc log: %v", err)
	}
	logStr := string(rawLog)
	if !strings.Contains(logStr, `"method":"session/setModel"`) || !strings.Contains(logStr, `"modelId":"glm-5.1"`) {
		t.Fatalf("expected session/setModel with default model glm-5.1, got log:\n%s", logStr)
	}
	if !strings.Contains(logStr, `"type":"sendText"`) || !strings.Contains(logStr, `"modelSelection"`) {
		t.Fatalf("expected sendText with modelSelection, got log:\n%s", logStr)
	}
}

func TestWave3a_ZCodeRecoveryHelper(t *testing.T) {
	if os.Getenv("GO_WANT_ZCD_W3A_RECOVERY") != "1" {
		return
	}
	defer os.Exit(0)

	stateFile := os.Getenv("ZCD_W3A_STATE_FILE")
	logFile := os.Getenv("ZCD_W3A_LOG_FILE")
	appendLog := func(v any) {
		b, _ := json.Marshal(v)
		if f, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			_, _ = f.Write(append(b, '\n'))
			_ = f.Close()
		}
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var req map[string]any
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		id, _ := req["id"].(string)
		method, _ := req["method"].(string)
		params, _ := req["params"].(map[string]any)
		appendLog(map[string]any{"method": method, "params": params})

		var resp map[string]any
		switch method {
		case "gian/modelCatalog":
			_, loggedIn := os.Stat(stateFile)
			if loggedIn != nil {
				resp = map[string]any{
					"id":     id,
					"result": map[string]any{"schemaVersion": 1, "models": []any{}},
				}
			} else {
				resp = map[string]any{
					"id": id,
					"result": map[string]any{
						"schemaVersion": 1,
						"models": []map[string]any{
							{
								"ref":   map[string]any{"providerId": "bigmodel", "modelId": "glm-5.1"},
								"label": "GLM-5.1",
								"reasoning": map[string]any{
									"enabled":      true,
									"levels":       []map[string]any{{"value": "low"}, {"value": "high"}},
									"defaultLevel": "high",
								},
							},
						},
						"selection": map[string]any{"providerId": "bigmodel", "modelId": "glm-5.1"},
					},
				}
			}
		case "session/setModel":
			modelMap, _ := params["model"].(map[string]any)
			if modelMap["providerId"] != "bigmodel" || modelMap["modelId"] != "glm-5.1" {
				resp = map[string]any{"id": id, "error": map[string]any{"code": -32602, "message": "unexpected model"}}
			} else {
				resp = map[string]any{"id": id, "result": map[string]any{}}
			}
		case "v4/command":
			payload, _ := params["payload"].(map[string]any)
			if payload["modelSelection"] == nil {
				resp = map[string]any{"id": id, "error": map[string]any{"code": -32000, "message": "no model configured"}}
			} else {
				resp = map[string]any{"id": id, "result": map[string]any{"status": "accepted"}}
			}
		default:
			resp = map[string]any{"id": id, "result": map[string]any{}}
		}
		b, _ := json.Marshal(resp)
		_, _ = os.Stdout.Write(append(b, '\n'))
	}
}

func TestWave3a_ZCodeSignedInLogoutDetection(t *testing.T) {
	// Helper to create a certified ZCode probe layout in an isolated temp HOME.
	setupProbeEnv := func(t *testing.T) (home, entry string, getenv func(string) string) {
		t.Helper()
		home = t.TempDir()
		agentDir := filepath.Join(home, "zcode", "agent")
		if err := os.MkdirAll(filepath.Join(agentDir, "provider"), 0o755); err != nil {
			t.Fatal(err)
		}
		entry = filepath.Join(agentDir, "zcode.cjs")
		_ = os.WriteFile(entry, []byte("// fake\n"), 0o755)
		_ = os.WriteFile(filepath.Join(agentDir, "provider", "zcode-builtin.json"), []byte(`{}`), 0o644)
		fakeNode := filepath.Join(home, "fake-node")
		_ = os.WriteFile(fakeNode, []byte("#!/bin/sh\necho \""+CertifiedSource.CLIVersion+"\"\n"), 0o755)

		runtimeRoot := filepath.Join(home, "zcode")
		srcBytes, _ := json.Marshal(CertifiedSource)
		_ = os.WriteFile(filepath.Join(runtimeRoot, "gian-source.json"), srcBytes, 0o644)
		intBytes, _ := json.Marshal(map[string]any{
			"schemaVersion":              CertifiedSource.IntegrationVersion,
			"upstreamEntrypointSha256":   CertifiedSource.ProtocolEntrypointSHA256,
			"integratedEntrypointSha256": strings.Repeat("1", 64),
			"catalogProjectionSha256":    strings.Repeat("2", 64),
		})
		_ = os.WriteFile(filepath.Join(runtimeRoot, "gian-integration.json"), intBytes, 0o644)

		getenv = func(k string) string {
			switch k {
			case NodeBinEnv:
				return fakeNode
			case "HOME":
				return home
			}
			return ""
		}
		return home, entry, getenv
	}

	t.Run("post_logout_leftover_config_files_report_signed_out", func(t *testing.T) {
		home, entry, getenv := setupProbeEnv(t)
		_ = os.MkdirAll(filepath.Join(home, ".zcode", "v2"), 0o700)
		_ = os.MkdirAll(filepath.Join(home, ".zcode", "cli"), 0o700)

		// Typical post-`zcode logout` filesystem state:
		// 1. v2/provider_config.json remains with defaultModelSelection and empty providerRules.
		_ = os.WriteFile(filepath.Join(home, ".zcode", "v2", "provider_config.json"), []byte(`{
			"schemaVersion": 1,
			"config": {
				"providerConfigRules": {"providerRules": []},
				"defaultModelSelection": {"providerId": "bigmodel", "modelId": "glm-5.1"}
			}
		}`), 0o600)
		// 2. v2/credentials.json remains with only non-login metadata/empty token.
		_ = os.WriteFile(filepath.Join(home, ".zcode", "v2", "credentials.json"), []byte(`{
			"oauth:active_provider": "bigmodel",
			"oauth:bigmodel:access_token": "",
			"web-remote-control:external-relay:pass_hash": "hash-not-login"
		}`), 0o600)
		// 3. cli/config.json remains with hooks and a provider entry whose apiKey is empty.
		_ = os.WriteFile(filepath.Join(home, ".zcode", "cli", "config.json"), []byte(`{
			"provider": {
				"bigmodel": {"kind": "openai", "options": {"apiKeyRequired": true, "apiKey": ""}}
			},
			"hooks": {"enabled": false}
		}`), 0o600)

		res, err := Probe(context.Background(), entry, getenv)
		if err != nil {
			t.Fatalf("Probe failed: %v", err)
		}
		if res.ReadinessIssue == nil || res.ReadinessIssue.Code != CLIConfigReadinessIssue.Code {
			t.Fatalf("Audit #3 violation: post-logout config files MUST report %q, got %+v", CLIConfigReadinessIssue.Code, res.ReadinessIssue)
		}
	})

	t.Run("active_official_oauth_or_jwt_credentials_report_signed_in_without_leaking_secrets", func(t *testing.T) {
		home, entry, getenv := setupProbeEnv(t)
		_ = os.MkdirAll(filepath.Join(home, ".zcode", "v2"), 0o700)
		const secretToken = "enc:v2:keychain:abc123:super-secret-oauth-token-value"
		_ = os.WriteFile(filepath.Join(home, ".zcode", "v2", "credentials.json"), []byte(fmt.Sprintf(`{
			"oauth:bigmodel:access_token": %q
		}`, secretToken)), 0o600)

		res, err := Probe(context.Background(), entry, getenv)
		if err != nil {
			t.Fatalf("Probe failed: %v", err)
		}
		if res.ReadinessIssue != nil {
			t.Fatalf("expected signed-in probe to have nil ReadinessIssue, got %+v", res.ReadinessIssue)
		}
		rawRes, _ := json.Marshal(res)
		if strings.Contains(string(rawRes), "super-secret-oauth-token") {
			t.Fatalf("Probe result leaked credential value: %s", string(rawRes))
		}

		// Simulate `zcode logout` clearing credentials.json -> immediately reports signed out!
		_ = os.WriteFile(filepath.Join(home, ".zcode", "v2", "credentials.json"), []byte(`{}`), 0o600)
		resAfterLogout, err := Probe(context.Background(), entry, getenv)
		if err != nil {
			t.Fatalf("Probe after logout failed: %v", err)
		}
		if resAfterLogout.ReadinessIssue == nil || resAfterLogout.ReadinessIssue.Code != CLIConfigReadinessIssue.Code {
			t.Fatalf("expected signed-out issue after clearing credentials.json, got %+v", resAfterLogout.ReadinessIssue)
		}
	})

	t.Run("cli_config_with_api_key_or_keyless_endpoint_reports_configured", func(t *testing.T) {
		home, entry, getenv := setupProbeEnv(t)
		_ = os.MkdirAll(filepath.Join(home, ".zcode", "cli"), 0o700)
		_ = os.WriteFile(filepath.Join(home, ".zcode", "cli", "config.json"), []byte(`{
			"provider": {
				"local-vllm": {"options": {"apiKeyRequired": false, "baseURL": "http://127.0.0.1:8000/v1"}}
			}
		}`), 0o600)
		res, err := Probe(context.Background(), entry, getenv)
		if err != nil || res.ReadinessIssue != nil {
			t.Fatalf("expected keyless local provider to be ready, got %+v err=%v", res, err)
		}
	})
}
