package pi

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func clearPiAuthEnv(t *testing.T) {
	t.Helper()
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv(sdk.AgentHomeEnv, "")
	for _, key := range piProviderAuthEnvVars {
		t.Setenv(key, "")
	}
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	var out []string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, strings.TrimSpace(line))
		}
	}
	return out
}

func TestAudit2_PreLoginSessionRestartsCleanlyAfterLogin(t *testing.T) {
	clearPiAuthEnv(t)

	agentDir := filepath.Join(t.TempDir(), "pi-agent")
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pidLog := filepath.Join(t.TempDir(), "pids.log")
	argsDump := filepath.Join(t.TempDir(), "args.json")

	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	t.Setenv("PI_FAKE_AUTH_GATE", "1")
	t.Setenv("PI_FAKE_PID_LOG", pidLog)
	t.Setenv("PI_FAKE_ARGS_DUMP", argsDump)

	f := setup(t)

	// Open a session with HostServices while signed out.
	svc := []sdk.HostServiceDescriptor{{
		ID:       "gian-host",
		Protocol: "mcp",
		Transport: sdk.HostServiceTransport{
			Type:    "streamable-http",
			URL:     "http://127.0.0.1:8990/internal/mcp",
			Headers: map[string]string{"Authorization": "Bearer pi_restart_secret_token"},
		},
	}}
	sess := f.call(sdk.MethodSessionCreate, sdk.SessionCreateParams{
		SessionID:    "s-prelogin",
		Workspace:    sdk.WorkspaceDescriptor{CWD: f.cwd},
		HostServices: svc,
	}).(sdk.SessionResult).Session

	// Session opened while signed out must have no model option yet.
	for _, opt := range sess.TurnConfigOptions {
		if opt.ID == "model" {
			t.Fatalf("expected no model option when signed out, got %+v", sess.TurnConfigOptions)
		}
	}
	s := f.p.sessions["s-prelogin"]
	if s == nil || s.hasConfirmedModel() {
		t.Fatalf("expected session to have no confirmed model before login")
	}
	mcpDir := s.mcpDir
	if mcpDir == "" {
		t.Fatal("expected HostServices temp MCP dir")
	}
	if _, err := os.Stat(filepath.Join(mcpDir, "register-mcp.js")); err != nil {
		t.Fatalf("expected temp MCP extension to exist before restart: %v", err)
	}

	pidsBefore := readLines(t, pidLog)
	if len(pidsBefore) == 0 {
		t.Fatal("expected initial Pi RPC PID")
	}
	initialPID := pidsBefore[len(pidsBefore)-1]

	// Sending a turn while STILL signed out restarts cleanly and reports RUNTIME_AUTH_REQUIRED.
	turnOut := sdk.TurnStartParams{
		SessionID: "s-prelogin",
		StreamID:  sess.StreamID,
		TurnID:    "t-still-out",
		Input:     []sdk.InputItem{{Type: "text", Text: "hello"}},
		Config:    sdk.ConfigMap{"model": "other/family/model", "thinking": "high"},
	}
	_, err := f.request(sdk.MethodTurnStart, turnOut)
	if domain, ok := err.(*sdk.DomainError); !ok || domain.Code != sdk.DomainRuntimeAuthRequired {
		t.Fatalf("expected RUNTIME_AUTH_REQUIRED while still signed out, got %v", err)
	}
	if _, err := os.Stat(filepath.Join(mcpDir, "register-mcp.js")); err != nil {
		t.Fatalf("temp MCP extension must survive pre-login restart: %v", err)
	}

	// Simulate user signing in externally (writing auth.json).
	authPath := filepath.Join(agentDir, "auth.json")
	if err := os.WriteFile(authPath, []byte(`{"anthropic":{"type":"oauth","access":"tok_after_login","refresh":"ref_after_login"}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// catalog.list on the already-open session must see the new models (not stale pre-login RPC).
	cat := f.call(sdk.MethodCatalogList, sdk.CatalogResolveParams{
		SessionID: "s-prelogin",
		StreamID:  sess.StreamID,
	}).(sdk.CatalogResult)
	hasModelOpt := false
	for _, opt := range cat.ConfigOptions {
		if opt.ID == "model" && len(opt.Choices) > 0 {
			hasModelOpt = true
		}
	}
	if !hasModelOpt {
		t.Fatalf("expected catalog.list to reflect post-login models, got %+v", cat.ConfigOptions)
	}

	// Sending a turn on the pre-login session must restart Pi RPC cleanly,
	// preserve the HostServices MCP extension, apply set_model, and succeed.
	turnAfterLogin := sdk.TurnStartParams{
		SessionID: "s-prelogin",
		StreamID:  sess.StreamID,
		TurnID:    "t-after-login",
		Input:     []sdk.InputItem{{Type: "text", Text: "hello after login"}},
		Config:    sdk.ConfigMap{"model": "other/family/model", "thinking": "high"},
	}
	f.call(sdk.MethodTurnStart, turnAfterLogin)
	f.next("t-after-login", sdk.NotifyTurnStarted)
	f.next("t-after-login", sdk.NotifyContentDelta)
	f.next("t-after-login", sdk.NotifyContentCompleted)
	f.next("t-after-login", sdk.NotifyTurnCompleted)

	if !s.hasConfirmedModel() {
		t.Fatal("expected session to have confirmed model after post-login restart")
	}
	pidsAfter := readLines(t, pidLog)
	restartedPID := pidsAfter[len(pidsAfter)-1]
	if restartedPID == initialPID {
		t.Fatalf("expected Pi RPC subprocess to restart after login (PID stayed %s)", initialPID)
	}

	// Verify restarted subprocess still received the -e <mcpExtPath> flag and file still exists.
	rawArgs, err := os.ReadFile(argsDump)
	if err != nil {
		t.Fatalf("read args dump: %v", err)
	}
	var argv []string
	if err := json.Unmarshal(rawArgs, &argv); err != nil {
		t.Fatalf("parse argv: %v", err)
	}
	if !slices.Contains(argv, filepath.Join(mcpDir, "register-mcp.js")) {
		t.Fatalf("expected restarted Pi RPC to preserve HostServices MCP extension flag, got %v", argv)
	}

	// Subsequent turn must NOT restart again now that the model is confirmed.
	countBeforeSecond := len(readLines(t, pidLog))
	turnSecond := sdk.TurnStartParams{
		SessionID: "s-prelogin",
		StreamID:  sess.StreamID,
		TurnID:    "t-second",
		Input:     []sdk.InputItem{{Type: "text", Text: "second turn"}},
	}
	f.call(sdk.MethodTurnStart, turnSecond)
	f.next("t-second", sdk.NotifyTurnStarted)
	f.next("t-second", sdk.NotifyContentDelta)
	f.next("t-second", sdk.NotifyContentCompleted)
	f.next("t-second", sdk.NotifyTurnCompleted)
	countAfterSecond := len(readLines(t, pidLog))
	if countAfterSecond != countBeforeSecond {
		t.Fatalf("expected no restart on subsequent turn, PID count grew from %d to %d", countBeforeSecond, countAfterSecond)
	}

	// Closing session cleans up the preserved temp MCP dir.
	f.call(sdk.MethodSessionClose, sdk.SessionCloseParams{SessionID: sess.ID, StreamID: sess.StreamID})
	if _, err := os.Stat(mcpDir); !os.IsNotExist(err) {
		t.Fatalf("expected temp MCP dir %s to be removed on close, stat err=%v", mcpDir, err)
	}
}

func TestAudit3_PiAuthStateDetectionAndProbe(t *testing.T) {
	clearPiAuthEnv(t)

	// 1. Unknown when no home directory is configured.
	if got := detectPiAuthState("", func(string) string { return "" }); got != piAuthUnknown {
		t.Fatalf("expected piAuthUnknown with empty configHome, got %v", got)
	}

	// 2. Signed out when auth.json is missing.
	agentDir := filepath.Join(t.TempDir(), "agent")
	if err := os.MkdirAll(agentDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if got := detectPiAuthState(agentDir, func(string) string { return "" }); got != piAuthSignedOut {
		t.Fatalf("expected piAuthSignedOut when auth.json missing, got %v", got)
	}

	// 3. Signed out when auth.json is empty object {} or has blank keys.
	authPath := filepath.Join(agentDir, "auth.json")
	for _, payload := range []string{"", "{}", `{"anthropic":{"type":"api_key","key":"   "}}`, `{"openai-codex":{"type":"oauth","access":"","refresh":""}}`} {
		if err := os.WriteFile(authPath, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := detectPiAuthState(agentDir, func(string) string { return "" }); got != piAuthSignedOut {
			t.Fatalf("payload %q: expected piAuthSignedOut, got %v", payload, got)
		}
	}

	// 4. Signed in via OAuth or API key in auth.json.
	for _, payload := range []string{
		`{"anthropic":{"type":"oauth","access":"acc_tok_123","refresh":"ref_tok_123"}}`,
		`{"openai":{"type":"api_key","key":"sk-test-key-123"}}`,
		`{"custom":"raw-token-value"}`,
	} {
		if err := os.WriteFile(authPath, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := detectPiAuthState(agentDir, func(string) string { return "" }); got != piAuthSignedIn {
			t.Fatalf("payload %q: expected piAuthSignedIn, got %v", payload, got)
		}
	}

	// 5. Logout cleanup: removing auth.json or clearing it returns piAuthSignedOut.
	if err := os.Remove(authPath); err != nil {
		t.Fatal(err)
	}
	if got := detectPiAuthState(agentDir, func(string) string { return "" }); got != piAuthSignedOut {
		t.Fatalf("expected piAuthSignedOut after removing auth.json, got %v", got)
	}

	// 6. Signed in via provider env var even when auth.json is missing.
	if got := detectPiAuthState(agentDir, func(k string) string {
		if k == "OPENAI_API_KEY" {
			return "sk-env-secret-value"
		}
		return ""
	}); got != piAuthSignedIn {
		t.Fatalf("expected piAuthSignedIn with OPENAI_API_KEY, got %v", got)
	}

	// 7. Signed in via local/custom provider in models.json.
	modelsPath := filepath.Join(agentDir, "models.json")
	if err := os.WriteFile(modelsPath, []byte(`{"providers":{"ollama":{"baseUrl":"http://127.0.0.1:11434/v1"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := detectPiAuthState(agentDir, func(string) string { return "" }); got != piAuthSignedIn {
		t.Fatalf("expected piAuthSignedIn with models.json provider, got %v", got)
	}
	if err := os.Remove(modelsPath); err != nil {
		t.Fatal(err)
	}

	// 8. Unknown when auth.json is malformed JSON (never falsely claim signed out).
	if err := os.WriteFile(authPath, []byte(`{not-valid-json`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := detectPiAuthState(agentDir, func(string) string { return "" }); got != piAuthUnknown {
		t.Fatalf("expected piAuthUnknown for malformed auth.json, got %v", got)
	}
	if err := os.Remove(authPath); err != nil {
		t.Fatal(err)
	}

	// 9. End-to-end Probe checks: signed-out -> signed-in (auth.json) -> logout -> signed-in (env).
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	homeDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", homeDir)
	t.Setenv("PI_CODING_AGENT_DIR", agentDir)
	t.Setenv("PI_FAKE_RPC", "1")
	t.Setenv("PI_FAKE_VERSION", "pi 1.12.0")
	t.Setenv("GORACE", "atexit_sleep_ms=0")

	// Signed-out Probe reports RUNTIME_AUTH_REQUIRED.
	resOut, err := Probe(t.Context(), bin)
	if err != nil {
		t.Fatalf("signed-out Probe failed: %v", err)
	}
	if resOut.ReadinessIssue == nil || resOut.ReadinessIssue.Code != string(sdk.DomainRuntimeAuthRequired) || !resOut.ReadinessIssue.Repairable {
		t.Fatalf("expected repairable RUNTIME_AUTH_REQUIRED readinessIssue, got %+v", resOut.ReadinessIssue)
	}

	// Sign in via auth.json -> ReadinessIssue clears and no secret leaks.
	const authSecret = "sk-ant-never-leak-this-secret-999"
	if err := os.WriteFile(authPath, []byte(`{"anthropic":{"type":"api_key","key":"`+authSecret+`"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	resIn, err := Probe(t.Context(), bin)
	if err != nil {
		t.Fatalf("signed-in Probe failed: %v", err)
	}
	if resIn.ReadinessIssue != nil {
		t.Fatalf("expected nil readinessIssue when signed in via auth.json, got %+v", resIn.ReadinessIssue)
	}
	rawIn, _ := json.Marshal(resIn)
	if strings.Contains(string(rawIn), authSecret) {
		t.Fatalf("secret leaked in Probe result: %s", string(rawIn))
	}

	// Logout cleanup -> auth.json cleared to {} -> ReadinessIssue returns.
	if err := os.WriteFile(authPath, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	resLoggedOut, err := Probe(t.Context(), bin)
	if err != nil {
		t.Fatalf("logged-out Probe failed: %v", err)
	}
	if resLoggedOut.ReadinessIssue == nil || resLoggedOut.ReadinessIssue.Code != string(sdk.DomainRuntimeAuthRequired) {
		t.Fatalf("expected RUNTIME_AUTH_REQUIRED after logout cleanup, got %+v", resLoggedOut.ReadinessIssue)
	}

	// Sign in via provider env var -> ReadinessIssue clears and no secret leaks.
	const envSecret = "sk-openai-env-never-leak-888"
	t.Setenv("OPENAI_API_KEY", envSecret)
	resEnv, err := Probe(t.Context(), bin)
	if err != nil {
		t.Fatalf("env-signed-in Probe failed: %v", err)
	}
	if resEnv.ReadinessIssue != nil {
		t.Fatalf("expected nil readinessIssue when signed in via env, got %+v", resEnv.ReadinessIssue)
	}
	rawEnv, _ := json.Marshal(resEnv)
	if strings.Contains(string(rawEnv), envSecret) {
		t.Fatalf("env secret leaked in Probe result: %s", string(rawEnv))
	}
}
