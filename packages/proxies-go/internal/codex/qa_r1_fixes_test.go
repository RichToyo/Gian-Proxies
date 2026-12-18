package codex

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestQAR1_Case3_CodexDiscoverAndResolveMinimalPath(t *testing.T) {
	tmpHome := t.TempDir()
	codexHome := filepath.Join(tmpHome, ".codex")
	if err := os.MkdirAll(codexHome, 0o700); err != nil {
		t.Fatalf("mkdir codex home: %v", err)
	}
	cfgBin := filepath.Join(tmpHome, "custom-codex")
	if err := os.WriteFile(cfgBin, []byte("#!/bin/sh\necho codex-cli 0.177.4\n"), 0o755); err != nil {
		t.Fatalf("write fake codex bin: %v", err)
	}
	if err := os.WriteFile(filepath.Join(codexHome, "config.toml"), []byte("CODEX_CLI_PATH = \""+cfgBin+"\"\n"), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}

	envMap := map[string]string{
		"HOME": tmpHome,
		"PATH": "/usr/bin:/bin",
	}
	getenv := func(k string) string { return envMap[k] }

	res, err := Discover(context.Background(), getenv)
	if err != nil {
		t.Fatalf("Discover: %v", err)
	}
	if len(res.Candidates) == 0 || res.Candidates[0].Path != cfgBin {
		t.Fatalf("expected config.toml CODEX_CLI_PATH %q first, got %+v", cfgBin, res.Candidates)
	}

	resolved := ResolveCodexBinary(map[string]string{}, getenv)
	if resolved != cfgBin {
		t.Fatalf("ResolveCodexBinary expected %q, got %q", cfgBin, resolved)
	}

	// Verify ~/.local/bin/codex discovery when config.toml has no CODEX_CLI_PATH.
	_ = os.Remove(filepath.Join(codexHome, "config.toml"))
	localBinDir := filepath.Join(tmpHome, ".local", "bin")
	if err := os.MkdirAll(localBinDir, 0o755); err != nil {
		t.Fatalf("mkdir .local/bin: %v", err)
	}
	localCodex := filepath.Join(localBinDir, "codex")
	if err := os.WriteFile(localCodex, []byte("#!/bin/sh\necho codex-cli 0.177.4\n"), 0o755); err != nil {
		t.Fatalf("write local codex: %v", err)
	}
	res2, err := Discover(context.Background(), getenv)
	if err != nil {
		t.Fatalf("Discover local: %v", err)
	}
	foundLocal := false
	for _, c := range res2.Candidates {
		if c.Path == localCodex {
			foundLocal = true
			break
		}
	}
	if !foundLocal {
		t.Fatalf("expected %q in candidates, got %+v", localCodex, res2.Candidates)
	}
}

func TestQAR1_Case8_ParseCodexRuntimeErrorNested(t *testing.T) {
	body := map[string]any{
		"threadId":  "thr-1",
		"turnId":    "turn-1",
		"willRetry": false,
		"error": map[string]any{
			"message":           "The model `gpt-6.2-astra` does not exist",
			"additionalDetails": "provider returned 404",
			"codexErrorInfo":    "modelNotFound",
		},
	}
	got := parseCodexRuntimeError(body, "Codex runtime error.")
	if !strings.Contains(got.Message, "gpt-6.2-astra") || !strings.Contains(got.Message, "provider returned 404") {
		t.Fatalf("expected nested message and details, got: %+v", got)
	}
	if got.DomainCode != proxysdk.DomainRuntimeError {
		t.Fatalf("expected RUNTIME_ERROR, got %s", got.DomainCode)
	}
	if got.Details["codexErrorInfo"] != "modelNotFound" {
		t.Fatalf("expected codexErrorInfo detail, got %+v", got.Details)
	}

	authBody := map[string]any{
		"error": map[string]any{
			"message":        "Token expired",
			"codexErrorInfo": map[string]any{"responseStreamConnectionFailed": map[string]any{"httpStatusCode": float64(401)}},
		},
	}
	gotAuth := parseCodexRuntimeError(authBody, "Codex runtime error.")
	if gotAuth.DomainCode != proxysdk.DomainRuntimeAuthRequired {
		t.Fatalf("expected RUNTIME_AUTH_REQUIRED on 401, got %+v", gotAuth)
	}
}

func TestQAR1_Case8_SessionModelForwardedToThreadAndTurn(t *testing.T) {
	recFile := filepath.Join(t.TempDir(), "recorded.jsonl")
	script := filepath.Join(t.TempDir(), "fake-codex.sh")
	body := `#!/bin/sh
while IFS= read -r line; do
  printf '%s\n' "$line" >> "` + recFile + `"
  id=$(printf '%s' "$line" | sed -n 's/.*"id":\([0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"id":%s,"result":{"serverInfo":{"name":"codex-app-server","version":"0.177.4"}}}\n' "$id"
      ;;
    *'"method":"thread/start"'*)
      printf '{"id":%s,"result":{"thread":{"id":"thr-model-1"}}}\n' "$id"
      ;;
    *'"method":"turn/start"'*)
      printf '{"id":%s,"result":{"turn":{"id":"rt-1","status":"inProgress"}}}\n' "$id"
      printf '{"method":"turn/started","params":{"threadId":"thr-model-1","turn":{"id":"rt-1"}}}\n'
      printf '{"method":"turn/completed","params":{"threadId":"thr-model-1","turn":{"id":"rt-1","status":"completed","stopReason":"end_turn"}}}\n'
      ;;
  esac
done
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write fake codex script: %v", err)
	}

	p, err := NewProxy(ProxyOptions{
		BinaryPath: script,
		Emit:       func(string, any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	ctx := context.Background()
	if _, err := p.handle(ctx, proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"gian-test","version":"0.8.0"}}`),
	}); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	sRaw, err := p.handle(ctx, proxysdk.WireRequest{
		Method: proxysdk.MethodSessionCreate,
		Params: json.RawMessage(`{
		"sessionId":"sess-model-1",
		"workspace":{"cwd":"` + t.TempDir() + `"},
		"config":{"model":"gpt-6.1-terra","effort":"high"}
	}`),
	})
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	var sRes proxysdk.SessionResult
	rawBytes, _ := json.Marshal(sRaw)
	_ = json.Unmarshal(rawBytes, &sRes)

	// Send turn.start WITHOUT repeating model in turn config; proxy must inherit session model.
	turnReq, _ := json.Marshal(map[string]any{
		"sessionId": "sess-model-1",
		"streamId":  sRes.Session.StreamID,
		"turnId":    "turn-1",
		"input":     []map[string]any{{"type": "text", "text": "hello"}},
		"config":    map[string]any{},
	})
	if _, err := p.handle(ctx, proxysdk.WireRequest{
		Method: proxysdk.MethodTurnStart,
		Params: turnReq,
	}); err != nil {
		t.Fatalf("turn.start: %v", err)
	}

	rawRec, err := os.ReadFile(recFile)
	if err != nil {
		t.Fatalf("read recorded: %v", err)
	}
	recText := string(rawRec)
	var sawThreadModel, sawTurnModel bool
	for _, line := range strings.Split(recText, "\n") {
		if strings.Contains(line, `"method":"thread/start"`) && strings.Contains(line, `"model":"gpt-6.1-terra"`) {
			sawThreadModel = true
		}
		if strings.Contains(line, `"method":"turn/start"`) && strings.Contains(line, `"model":"gpt-6.1-terra"`) {
			sawTurnModel = true
		}
	}
	if !sawThreadModel {
		t.Fatalf("expected thread/start to receive model gpt-6.1-terra; recorded:\n%s", recText)
	}
	if !sawTurnModel {
		t.Fatalf("expected turn/start to inherit session model gpt-6.1-terra; recorded:\n%s", recText)
	}
}
