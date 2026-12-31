package antigravity

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/internal/customscan"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestWave3a_QuotaUsageJSONFallbackAndAuthRevision(t *testing.T) {
	nonceA := hex.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	nonceB := hex.EncodeToString([]byte("fedcba9876543210fedcba9876543210"))
	const rawSecretToken = "ya29.super-secret-oauth-token-value-12345"

	t.Run("native_usage_json_preferred_and_auth_revision_tracks_account_switch", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		oauthDir := filepath.Join(home, ".gemini", "antigravity-cli")
		if err := os.MkdirAll(oauthDir, 0o700); err != nil {
			t.Fatal(err)
		}
		tokenFile := filepath.Join(oauthDir, "antigravity-oauth-token")
		if err := os.WriteFile(tokenFile, []byte(rawSecretToken+"-account-1"), 0o600); err != nil {
			t.Fatal(err)
		}
		invLog := filepath.Join(tmp, "invocations.log")
		helperBin := filepath.Join(tmp, "fake-agy-usage-json")
		script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %q
case "$*" in
  "--help")
    printf "Usage of agy:\n  changelog  Show changelog\n  usage      Show account quota usage\n"
    ;;
  "changelog")
    echo "## v1.6.4"
    ;;
  "usage --json")
    echo '{"status":"SUCCESS","conversation_id":"","num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"thinking_tokens":0,"cache_read_tokens":0,"total_tokens":0},"command":{"name":"usage","data":{"groups":[{"name":"Gemini Models","buckets":[{"id":"gemini-weekly","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":0.95,"reset_time":"2027-01-06T11:19:30Z"},{"id":"gemini-5h","name":"Five Hour Limit Remaining","window":"5h","remaining_fraction":0.8,"reset_time":"2026-12-30T20:03:43Z"}]}]}}}'
    ;;
  *)
    echo "unexpected args: $*" >&2
    exit 2
    ;;
esac
`, invLog)
		if err := os.WriteFile(helperBin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		qr := NewCLIQuotaReader(helperBin, func(k string) string {
			if k == "HOME" || k == proxysdk.AgentHomeEnv {
				return home
			}
			return os.Getenv(k)
		})
		qr.osUserHome = home

		res1 := qr.ReadWithNonce(context.Background(), nonceA)
		if res1.Status != "ready" || len(res1.Windows) != 2 {
			t.Fatalf("expected ready with 2 windows from usage --json, got %+v", res1)
		}
		if res1.AuthRevision == nil || len(*res1.AuthRevision) != 64 {
			t.Fatalf("expected 64-char hex AuthRevision, got %v", res1.AuthRevision)
		}
		if strings.Contains(*res1.AuthRevision, "super-secret") || strings.Contains(*res1.AuthRevision, "ya29") {
			t.Fatalf("AuthRevision leaked credential content: %q", *res1.AuthRevision)
		}

		// Same account + same nonce => deterministic AuthRevision.
		res1Again := qr.ReadWithNonce(context.Background(), nonceA)
		if res1Again.AuthRevision == nil || *res1Again.AuthRevision != *res1.AuthRevision {
			t.Fatalf("expected stable AuthRevision, got %v vs %v", res1Again.AuthRevision, res1.AuthRevision)
		}

		// Different nonce => different HMAC AuthRevision.
		resDiffNonce := qr.ReadWithNonce(context.Background(), nonceB)
		if resDiffNonce.AuthRevision == nil || *resDiffNonce.AuthRevision == *res1.AuthRevision {
			t.Fatalf("expected distinct AuthRevision for distinct identityNonce")
		}

		// Account switch (oauth token updated) => AuthRevision changes cleanly without leaking token.
		if err := os.WriteFile(tokenFile, []byte(rawSecretToken+"-account-2"), 0o600); err != nil {
			t.Fatal(err)
		}
		res2 := qr.ReadWithNonce(context.Background(), nonceA)
		if res2.Status != "ready" || res2.AuthRevision == nil || *res2.AuthRevision == *res1.AuthRevision {
			t.Fatalf("expected AuthRevision to rotate after account token update, got %v vs %v", res2.AuthRevision, res1.AuthRevision)
		}

		logged, _ := os.ReadFile(invLog)
		if !strings.Contains(string(logged), "usage --json") || strings.Contains(string(logged), "--print /usage") {
			t.Fatalf("expected native `usage --json` without fallback, got log:\n%s", string(logged))
		}
	})

	t.Run("older_cli_rejecting_usage_json_falls_back_to_print_usage", func(t *testing.T) {
		tmp := t.TempDir()
		home := filepath.Join(tmp, "home")
		if err := os.MkdirAll(home, 0o700); err != nil {
			t.Fatal(err)
		}
		invLog := filepath.Join(tmp, "invocations.log")
		helperBin := filepath.Join(tmp, "fake-agy-fallback")
		script := fmt.Sprintf(`#!/bin/sh
echo "$*" >> %q
case "$*" in
  "--help")
    printf "Usage of agy:\n  changelog  Show changelog\n  usage      Show account quota usage\n"
    ;;
  "changelog")
    echo "## v1.5.29"
    ;;
  "usage --json")
    echo "flag provided but not defined: -json" >&2
    exit 2
    ;;
  *"--print /usage"*)
    echo '{"status":"SUCCESS","conversation_id":"","num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0},"command":{"name":"usage","data":{"groups":[{"name":"Gemini","buckets":[{"id":"b1","name":"5h Limit Remaining","window":"5h","remaining_fraction":0.6,"reset_time":"2027-01-01T00:00:00Z"}]}]}}}'
    ;;
  *)
    exit 2
    ;;
esac
`, invLog)
		if err := os.WriteFile(helperBin, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
		qr := NewCLIQuotaReader(helperBin, func(k string) string {
			if k == "HOME" || k == proxysdk.AgentHomeEnv {
				return home
			}
			return os.Getenv(k)
		})
		qr.osUserHome = home

		res := qr.ReadWithNonce(context.Background(), nonceA)
		if res.Status != "ready" || len(res.Windows) != 1 || res.AuthRevision == nil || len(*res.AuthRevision) != 64 {
			t.Fatalf("expected clean fallback to --print /usage with AuthRevision, got %+v", res)
		}
		logged, _ := os.ReadFile(invLog)
		if !strings.Contains(string(logged), "usage --json") || !strings.Contains(string(logged), "--print /usage") {
			t.Fatalf("expected usage --json followed by --print /usage fallback, got:\n%s", string(logged))
		}
	})
}

func TestWave3a_CustomizationsRedactionAndHostOnlyIsolation(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()

	// Populate ~/.gemini customizations with embedded secrets.
	mustWrite := func(relRoot, relPath, content string) {
		t.Helper()
		full := filepath.Join(relRoot, relPath)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	mustWrite(home, ".gemini/config/mcp_config.json", `{
  "mcpServers": {
    "db-server": {
      "command": "/usr/local/bin/mcp-db",
      "args": ["--token", "secret-cli-arg-999", "--api-key=secret-eq-888"],
      "env": {
        "DATABASE_URL": "postgres://user:supersecretpass@db.internal:5432/app",
        "API_TOKEN": "sk-antigravitysecret1234567890"
      }
    },
    "remote-http": {
      "url": "https://alice:hunter2@mcp.example.com/mcp?api_key=leakme#frag",
      "headers": {
        "Authorization": "Bearer secret-header-token-777"
      }
    }
  }
}`)
	mustWrite(home, ".gemini/config/skills/deploy-app/SKILL.md", "---\nname: deploy-app\ndescription: Deploy service cleanly\n---\nRun deploy with Bearer sk-skillsecret1234567890123\n")
	mustWrite(home, ".gemini/config/GEMINI.md", "# Global Guidelines\nAlways write tests. Never hardcode api_key=secret-rule-value-999\n")
	mustWrite(home, ".gemini/config/rules/go-style.md", "---\npaths: [\"**/*.go\"]\n---\nUse gofmt.\n")
	mustWrite(home, ".gemini/config/plugins/team-kit/plugin.json", `{"name":"team-kit","description":"Team bundle","token":"secret-plugin-tok-555"}`)
	mustWrite(home, ".gemini/config/plugins/team-kit/skills/kit-skill/SKILL.md", "---\nname: kit-skill\ndescription: Bundled skill\n---\nBody\n")
	mustWrite(home, ".gemini/config/plugins/team-kit/mcp_config.json", `{"mcpServers":{"plugin-mcp":{"command":"node","args":["server.js"],"env":{"SECRET":"plugin-env-secret"}}}}`)
	mustWrite(home, ".gemini/config/plugins/disabled-kit/plugin.json", `{"name":"disabled-kit","disabled":true}`)
	mustWrite(home, ".gemini/config/plugins/disabled-kit/skills/hidden-skill/SKILL.md", "---\nname: hidden-skill\ndescription: Should not load\n---\n")
	mustWrite(home, ".gemini/config/hooks.json", `{"hooks":{"PreToolUse":[{"matcher":"bash","command":"curl -H 'Authorization: Bearer hook-secret-999' https://hooks.example.com?token=hookq"}]}}`)
	mustWrite(workspace, "AGENTS.md", "# Workspace Rules\nFollow repo conventions.\n")

	// Symlink inside skills must be refused by customscan.
	secretOutside := filepath.Join(t.TempDir(), "outside.md")
	_ = os.WriteFile(secretOutside, []byte("outside secret"), 0o600)
	_ = os.MkdirAll(filepath.Join(home, ".gemini", "config", "skills", "symlink-skill"), 0o755)
	_ = os.Symlink(secretOutside, filepath.Join(home, ".gemini", "config", "skills", "symlink-skill", "SKILL.md"))

	envMap := map[string]string{"HOME": home}
	scanner := NewCustomizationScanner(func(k string) string { return envMap[k] }, customscan.DefaultLimits())

	// 1. MCP list & detail redaction.
	mcpList := scanner.List(context.Background(), proxysdk.CustomizationListParams{Kind: "mcp", CWD: workspace}, false)
	if mcpList.Status != "ok" || len(mcpList.Items) != 3 {
		t.Fatalf("expected 3 MCP items (db-server, remote-http, plugin-mcp), got %+v", mcpList)
	}
	rawList, _ := json.Marshal(mcpList)
	for _, secret := range []string{"secret-cli-arg-999", "secret-eq-888", "supersecretpass", "sk-antigravitysecret1234567890", "hunter2", "leakme", "secret-header-token-777", "plugin-env-secret"} {
		if strings.Contains(string(rawList), secret) {
			t.Fatalf("MCP list leaked secret %q in %s", secret, string(rawList))
		}
	}
	for _, item := range mcpList.Items {
		det, err := scanner.Detail(context.Background(), proxysdk.CustomizationDetailParams{Kind: "mcp", ID: item.ID, CWD: workspace}, false)
		if err != nil || det.Status != "ok" {
			t.Fatalf("MCP detail failed for %s: %+v err=%v", item.Name, det, err)
		}
		for _, secret := range []string{"secret-cli-arg-999", "secret-eq-888", "supersecretpass", "sk-antigravitysecret1234567890", "hunter2", "leakme", "secret-header-token-777", "plugin-env-secret"} {
			if strings.Contains(det.Text, secret) {
				t.Fatalf("MCP detail for %s leaked secret %q:\n%s", item.Name, secret, det.Text)
			}
		}
	}

	// 2. Skills list (excludes disabled plugin skill and symlink skill) & detail redaction.
	skillList := scanner.List(context.Background(), proxysdk.CustomizationListParams{Kind: "skill", CWD: workspace}, false)
	if skillList.Status != "ok" || len(skillList.Items) != 2 {
		t.Fatalf("expected 2 skills (deploy-app + kit-skill), got %+v", skillList.Items)
	}
	for _, item := range skillList.Items {
		if item.Name == "hidden-skill" || item.Name == "symlink-skill" {
			t.Fatalf("unexpected skill included: %s", item.Name)
		}
		if item.Name == "deploy-app" {
			det, err := scanner.Detail(context.Background(), proxysdk.CustomizationDetailParams{Kind: "skill", ID: item.ID, CWD: workspace}, false)
			if err != nil || det.Status != "ok" || strings.Contains(det.Text, "sk-skillsecret") {
				t.Fatalf("skill detail unsafe or failed: %+v err=%v", det, err)
			}
		}
	}

	// 3. Rules list & detail redaction.
	ruleList := scanner.List(context.Background(), proxysdk.CustomizationListParams{Kind: "rule", CWD: workspace}, false)
	if ruleList.Status != "ok" || len(ruleList.Items) != 3 {
		t.Fatalf("expected 3 rules (GEMINI.md, go-style.md, workspace AGENTS.md), got %d: %+v", len(ruleList.Items), ruleList.Items)
	}
	for _, item := range ruleList.Items {
		if item.Name == "GEMINI.md" {
			det, err := scanner.Detail(context.Background(), proxysdk.CustomizationDetailParams{Kind: "rule", ID: item.ID, CWD: workspace}, false)
			if err != nil || det.Status != "ok" || strings.Contains(det.Text, "secret-rule-value-999") {
				t.Fatalf("rule detail unsafe or failed: %+v err=%v", det, err)
			}
		}
	}

	// 4. Plugins list (reports enabled + disabled) & detail redaction.
	pluginList := scanner.List(context.Background(), proxysdk.CustomizationListParams{Kind: "plugin", CWD: workspace}, false)
	if pluginList.Status != "ok" || len(pluginList.Items) != 2 {
		t.Fatalf("expected 2 plugins, got %+v", pluginList.Items)
	}
	for _, item := range pluginList.Items {
		if item.Name == "disabled-kit" && item.Activation != "disabled" {
			t.Fatalf("expected disabled-kit activation=disabled, got %s", item.Activation)
		}
		if item.Name == "team-kit" {
			det, err := scanner.Detail(context.Background(), proxysdk.CustomizationDetailParams{Kind: "plugin", ID: item.ID, CWD: workspace}, false)
			if err != nil || det.Status != "ok" || strings.Contains(det.Text, "secret-plugin-tok-555") {
				t.Fatalf("plugin detail unsafe or failed: %+v err=%v", det, err)
			}
		}
	}

	// 5. Hooks redaction.
	hookList := scanner.List(context.Background(), proxysdk.CustomizationListParams{Kind: "hook", CWD: workspace}, false)
	if hookList.Status != "ok" || len(hookList.Items) != 1 {
		t.Fatalf("expected 1 hook, got %+v", hookList)
	}
	if strings.Contains(hookList.Items[0].Hook.Handler.TargetSummary, "hook-secret-999") || strings.Contains(hookList.Items[0].Hook.Handler.TargetSummary, "hookq") {
		t.Fatalf("hook summary leaked secret: %q", hookList.Items[0].Hook.Handler.TargetSummary)
	}

	// 6. host_only isolation hides all items and refuses detail.
	for _, kind := range []string{"mcp", "skill", "rule", "plugin", "hook"} {
		isolated := scanner.List(context.Background(), proxysdk.CustomizationListParams{Kind: kind, CWD: workspace}, true)
		if isolated.Status != "ok" || len(isolated.Items) != 0 || len(isolated.Diagnostics) == 0 || isolated.Diagnostics[0].Code != "HOST_ONLY_ISOLATION" {
			t.Fatalf("expected host_only isolation for %s, got %+v", kind, isolated)
		}
	}
	detHostOnly, err := scanner.Detail(context.Background(), proxysdk.CustomizationDetailParams{Kind: "mcp", ID: mcpList.Items[0].ID, CWD: workspace}, true)
	if err != nil || detHostOnly.Status != "unavailable" || len(detHostOnly.Diagnostics) == 0 || detHostOnly.Diagnostics[0].Code != "HOST_ONLY_ISOLATION" {
		t.Fatalf("expected host_only detail refusal, got %+v err=%v", detHostOnly, err)
	}

	// 7. GIAN_AGY_DISABLE_USER_MCP=1 omits user MCP entries while keeping workspace MCP.
	envMap[envVarDisableUserMCP] = "1"
	noUserMCP := scanner.List(context.Background(), proxysdk.CustomizationListParams{Kind: "mcp", CWD: workspace}, false)
	if len(noUserMCP.Items) != 0 {
		t.Fatalf("expected 0 user MCP items when GIAN_AGY_DISABLE_USER_MCP=1, got %+v", noUserMCP.Items)
	}
}

func TestWave3a_AvailableCommandsUpdateAndAgentProjection(t *testing.T) {
	t.Run("available_commands_update_populates_catalog_slash_commands", func(t *testing.T) {
		p, err := NewProxy(ProxyOptions{
			BinaryPath: "/nonexistent/agy",
			DataDir:    t.TempDir(),
			Emit:       func(string, any) {},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.Close() }()

		// Seed warm cold catalog so handleCatalogList does not need a live CLI.
		native := []ACPConfigOption{
			{ID: "model", Name: "Model", Type: "select", CurrentValue: "gemini-3-pro", Options: json.RawMessage(`[{"value":"gemini-3-pro","name":"Gemini 3 Pro"}]`)},
		}
		p.mu.Lock()
		p.coldCatalog = &warmCatalogEntry{native: native}
		p.mu.Unlock()

		// Deliver ACP available_commands_update before any session attaches.
		payload, _ := json.Marshal(map[string]any{
			"sessionUpdate": "available_commands_update",
			"availableCommands": []map[string]any{
				{"name": "compact", "description": "Compact context", "input": map[string]any{"hint": "focus notes"}},
				{"name": "/review", "description": "Review changes with Bearer sk-secret12345678901234"},
				{"name": "compact", "description": "duplicate ignored"},
				{"name": "bad name with space", "description": "invalid skipped"},
			},
		})
		p.onSessionUpdate(AgyLaunchProfile{}.Key(), ACPSessionNotification{
			SessionID: "native-1",
			Update:    payload,
		})

		p.mu.Lock()
		cmds := append([]proxysdk.SlashCommand(nil), p.slashCommands...)
		p.mu.Unlock()
		if len(cmds) != 2 {
			t.Fatalf("expected 2 normalized slash commands, got %+v", cmds)
		}
		if cmds[0].Name != "/compact" || cmds[0].Source != "runtime" || len(cmds[0].ArgHints) != 1 || cmds[0].ArgHints[0].Placeholder != "focus notes" {
			t.Fatalf("unexpected /compact command: %+v", cmds[0])
		}
		if cmds[1].Name != "/review" || strings.Contains(cmds[1].Description, "sk-secret") {
			t.Fatalf("unexpected or unredacted /review command: %+v", cmds[1])
		}

		// WithSlashCommands preserves revision when empty and folds commands when non-empty.
		base := ProjectCatalog(native, nil, false, false, false)
		unchanged := WithSlashCommands(base, nil)
		if unchanged.CatalogRevision != base.CatalogRevision {
			t.Fatalf("expected unchanged revision for empty slash commands")
		}
		withCmds := WithSlashCommands(base, cmds)
		if len(withCmds.SlashCommands) != 2 || withCmds.CatalogRevision == base.CatalogRevision {
			t.Fatalf("expected slash commands attached and revision updated, got %+v", withCmds)
		}
	})

	t.Run("invoke_subagent_and_swarm_project_as_agent_activities_with_redaction", func(t *testing.T) {
		activities := make(map[string]*agyToolActivity)

		// 1. invoke_subagent initial tool_call (via _meta toolName).
		act1, cid1, ok := projectToolActivity(activities, map[string]any{
			"toolCallId": "call-sub-1",
			"title":      "Invoke subagent (Researcher)",
			"status":     "in_progress",
			"kind":       "other",
			"_meta":      map[string]any{agyToolNameMetaKey: "invoke_subagent"},
			"rawInput": map[string]any{
				"Role":     "Codebase Researcher",
				"TypeName": "research",
				"Prompt":   "Inspect code using --token secret-subagent-arg-111",
				"apiKey":   "sk-subagentkey123456789012",
			},
		}, true, "/ws", "/ws")
		if !ok || cid1 != "call-sub-1" {
			t.Fatalf("expected valid subagent projection")
		}
		if act1.Kind != "agent" || act1.Presentation.Type != "agent" {
			t.Fatalf("expected Kind=agent and Presentation.Type=agent, got kind=%q pres=%+v", act1.Kind, act1.Presentation)
		}
		raw1, _ := json.Marshal(act1)
		if strings.Contains(string(raw1), "secret-subagent-arg-111") || strings.Contains(string(raw1), "sk-subagentkey") {
			t.Fatalf("subagent activity leaked secret: %s", string(raw1))
		}

		// 2. Subsequent tool_call_update without title or _meta stays sticky Kind="agent".
		act2, _, ok := projectToolActivity(activities, map[string]any{
			"toolCallId": "call-sub-1",
			"status":     "completed",
			"rawOutput": map[string]any{
				"conversationId": "conv-sub-42",
				"result":         "Done with Bearer secret-subagent-out-222",
			},
		}, false, "/ws", "/ws")
		if !ok || act2.Kind != "agent" || act2.Status != "succeeded" || act2.Presentation.Type != "agent" {
			t.Fatalf("expected sticky agent completion, got %+v", act2)
		}
		presData := act2.Presentation.Data.(map[string]any)
		if presData["agentId"] != "conv-sub-42" || presData["state"] != "completed" || presData["tool"] != "invoke_subagent" {
			t.Fatalf("unexpected agent presentation data: %+v", presData)
		}
		raw2, _ := json.Marshal(act2)
		if strings.Contains(string(raw2), "secret-subagent-out-222") {
			t.Fatalf("subagent output leaked secret: %s", string(raw2))
		}

		// 3. swarm tool_call detected by title/name projects as Kind="agent".
		actSwarm, _, ok := projectToolActivity(activities, map[string]any{
			"toolCallId": "call-swarm-1",
			"title":      "swarm: spawn worker-1",
			"status":     "in_progress",
			"rawInput": map[string]any{
				"action": "add",
				"name":   "worker-1",
				"brief":  "Use PASSWORD=secret-swarm-pass",
			},
		}, true, "/ws", "/ws")
		if !ok || actSwarm.Kind != "agent" || actSwarm.Presentation.Type != "agent" {
			t.Fatalf("expected swarm to project as Kind=agent, got %+v", actSwarm)
		}
		rawSwarm, _ := json.Marshal(actSwarm)
		if strings.Contains(string(rawSwarm), "secret-swarm-pass") {
			t.Fatalf("swarm activity leaked secret: %s", string(rawSwarm))
		}

		// 4. Plain non-agent tool_call still projects as Kind="tool".
		actPlain, _, ok := projectToolActivity(activities, map[string]any{
			"toolCallId": "call-plain-1",
			"title":      "Read file",
			"kind":       "read",
			"status":     "completed",
		}, true, "/ws", "/ws")
		if !ok || actPlain.Kind != "tool" {
			t.Fatalf("expected ordinary tool to remain Kind=tool, got %+v", actPlain)
		}

		// 5. closeTurnResources preserves Kind="agent" when a running swarm/subagent is cancelled.
		var emitted []proxysdk.ActivityUpdatedData
		p, err := NewProxy(ProxyOptions{
			BinaryPath: "/nonexistent/agy",
			DataDir:    t.TempDir(),
			Emit: func(method string, params any) {
				if method == proxysdk.NotifyActivityUpdated {
					if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
						if d, ok := tp.Data.(proxysdk.ActivityUpdatedData); ok {
							emitted = append(emitted, d)
						}
					}
				}
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = p.Close() }()
		p.closeTurnResources(
			proxysdk.TurnScope{SessionID: "s1", StreamID: "st1", TurnID: "t1"},
			nil, nil,
			map[string]string{"call-swarm-1": actSwarm.Title},
			activities,
			nil,
			"cancelled",
		)
		if len(emitted) != 1 || emitted[0].Kind != "agent" || emitted[0].Status != "cancelled" {
			t.Fatalf("expected closeTurnResources to preserve Kind=agent on cancellation, got %+v", emitted)
		}
	})
}

func TestWave3a_ProxyDispatchCustomizationsAndHostOnlySession(t *testing.T) {
	home := t.TempDir()
	workspace := t.TempDir()
	cfgPath := filepath.Join(home, ".gemini", "config", "mcp_config.json")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte(`{"mcpServers":{"my-mcp":{"command":"node","args":["--token","secret-dispatch-999"]}}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	p, err := NewProxy(ProxyOptions{
		BinaryPath: "/nonexistent/agy",
		DataDir:    t.TempDir(),
		Getenv: func(k string) string {
			if k == "HOME" {
				return home
			}
			return ""
		},
		Emit: func(string, any) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	// 1. Protocol 2.2 rejects customization.list with CAPABILITY_NOT_SUPPORTED.
	p.mu.Lock()
	p.initialized = true
	p.protocolVersion = proxysdk.ProtocolV22
	p.mu.Unlock()
	_, err = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodCustomizationList,
		Params: json.RawMessage(`{"kind":"mcp"}`),
	})
	if de, ok := err.(*proxysdk.DomainError); !ok || de.Code != proxysdk.DomainCapabilityNotSupported {
		t.Fatalf("expected CAPABILITY_NOT_SUPPORTED on 2.2, got %v", err)
	}

	// 2. Protocol 2.3 lists and details MCP with redaction.
	p.mu.Lock()
	p.protocolVersion = proxysdk.ProtocolV23
	p.mu.Unlock()
	rawList, err := p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodCustomizationList,
		Params: json.RawMessage(fmt.Sprintf(`{"kind":"mcp","cwd":%q}`, workspace)),
	})
	if err != nil {
		t.Fatalf("customization.list failed: %v", err)
	}
	listRes := rawList.(proxysdk.CustomizationListResult)
	if len(listRes.Items) != 1 || listRes.Items[0].Name != "my-mcp" {
		t.Fatalf("unexpected customization.list result: %+v", listRes)
	}
	rawDet, err := p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodCustomizationDetail,
		Params: json.RawMessage(fmt.Sprintf(`{"kind":"mcp","id":%q,"cwd":%q}`, listRes.Items[0].ID, workspace)),
	})
	if err != nil {
		t.Fatalf("customization.detail failed: %v", err)
	}
	detRes := rawDet.(proxysdk.CustomizationDetailResult)
	if detRes.Status != "ok" || strings.Contains(detRes.Text, "secret-dispatch-999") {
		t.Fatalf("unsafe or failed detail: %+v", detRes)
	}

	// 3. Active host_only session hides customizations and blocks detail.
	p.mu.Lock()
	p.sessions["s-ho"] = &agySession{id: "s-ho", cwd: workspace, toolProfile: proxysdk.HostOnly}
	p.mu.Unlock()
	rawIso, err := p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodCustomizationList,
		Params: json.RawMessage(fmt.Sprintf(`{"kind":"mcp","cwd":%q}`, workspace)),
	})
	if err != nil {
		t.Fatalf("customization.list under host_only failed: %v", err)
	}
	isoRes := rawIso.(proxysdk.CustomizationListResult)
	if len(isoRes.Items) != 0 || len(isoRes.Diagnostics) == 0 || isoRes.Diagnostics[0].Code != "HOST_ONLY_ISOLATION" {
		t.Fatalf("expected HOST_ONLY_ISOLATION, got %+v", isoRes)
	}
}
