package claude

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestPrintProbeRequiresExplicitOptIn(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("GIAN_ALLOW_CLAUDE_PRINT_PROBE", "")
	bin := filepath.Join(dir, "claude")
	script := `#!/bin/sh
if [ "$1" != "-p" ]; then exit 0; fi
case "$*" in
 *--no-session-persistence*) echo "unknown option --no-session-persistence" >&2; exit 1 ;;
esac
echo '{"type":"system","subtype":"init","model":"fixture-model"}'
`
	if err := os.WriteFile(bin, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	for _, flag := range []string{"", "1"} {
		t.Setenv("GIAN_ALLOW_CLAUDE_PRINT_PROBE", flag)
		caps := DiscoverCapabilities(context.Background(), bin, nil, os.Getenv)
		if strings.Contains(caps.Models[0].DisplayName, "fixture-model") != (flag == "1") {
			t.Fatal(caps.Models[0])
		}
	}
}

func TestClaudeApprovalCatalogAndTurn(t *testing.T) {
	for _, ask := range []string{"manual", "default"} {
		modes := ParsePermissionModesFromHelp(`--permission-mode <mode> Permission mode
 (choices: "acceptEdits", "auto", "bypassPermissions", "` + ask + `", "dontAsk", "plan")`)
		cat := BuildCatalog(DiscoveredCapabilities{PermissionModes: modes}, nil, nil)
		for _, tc := range [][3]string{
			{"approval_mode", "plan", "plan"}, {"approval_mode", "ask", ask}, {"approval_mode", "custom", ask},
			{"approval_mode", "auto", "acceptEdits"}, {"approval_mode", "full-access", "bypassPermissions"},
			{"permission_mode", "auto", "auto"}, {"permission_mode", "manual", ask}, {"permission_mode", "default", ask},
			{"permission_mode", "acceptEdits", "acceptEdits"}, {"permission_mode", "dontAsk", "dontAsk"}, {"permission_mode", "bypassPermissions", "bypassPermissions"},
		} {
			cfg := proxysdk.ConfigMap{tc[0]: tc[1]}
			normalizePermissionMode(cfg, modes)
			if err := validateConfig(cat.ConfigOptions, cfg, "turn"); err != nil || cfg["permission_mode"] != tc[2] {
				t.Fatalf("%v: got %v: %v", tc, cfg, err)
			}
			if err := validateConfig(cat.ConfigOptions, cfg, "session"); err == nil {
				t.Fatal("turn permission accepted in session config")
			}
		}
		if validateConfig(cat.ConfigOptions, proxysdk.ConfigMap{"permission_mode": "invalid"}, "turn") == nil {
			t.Fatal("invalid choice accepted")
		}
	}
}

func TestClaudeStrictMCPAndModeTransitions(t *testing.T) {
	var services []proxysdk.HostServiceDescriptor
	if err := json.Unmarshal([]byte(`[{"id":"gian","protocol":"mcp","transport":{"type":"streamable-http","url":"http://127.0.0.1:8990/internal/mcp","headers":{"Authorization":"Bearer fixture"}}}]`), &services); err != nil {
		t.Fatal(err)
	}
	servers, err := parseHostServices(services)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseHostServices(append(services, services...)); err == nil {
		t.Fatal("duplicate service accepted")
	}
	sp := NewStreamProcess(makeFakeClaudeWrapper(t), t.TempDir(), nil, os.Getenv, StreamCallbacks{})
	defer sp.Stop()
	var last string
	for _, mode := range []string{"default", "plan", "acceptEdits", "dontAsk", "auto", "bypassPermissions", "default"} {
		if err := sp.EnsureRunning(context.Background(), "session", false, "", mode, "", nil, servers, ""); err != nil {
			t.Fatal(err)
		}
		sp.mu.Lock()
		path, actual := sp.pipe.mcpConfigPath, sp.permissionMode
		sp.mu.Unlock()
		if actual != mode {
			t.Fatalf("mode %s, got %s", mode, actual)
		}
		if last != "" {
			restart := mode == "bypassPermissions" || mode == "default"
			if (last != path) != restart {
				t.Fatalf("incorrect pipe reuse for %s", mode)
			}
			if restart {
				if _, err := os.Stat(last); !os.IsNotExist(err) {
					t.Fatal("stale MCP configuration")
				}
			}
		}
		last = path
		fi, err := os.Stat(path)
		if err != nil || fi.Mode().Perm() != 0600 {
			t.Fatal("MCP permissions")
		}
		raw, err := os.ReadFile(path)
		var config struct {
			Servers map[string]struct {
				Type, URL string
				Headers   map[string]string
			} `json:"mcpServers"`
		}
		if err != nil || json.Unmarshal(raw, &config) != nil {
			t.Fatal("invalid MCP JSON")
		}
		entry := config.Servers["gian"]
		if entry.Type != "http" || entry.URL != servers[0].URL || entry.Headers["Authorization"] != "Bearer fixture" {
			t.Fatal("MCP relay mismatch")
		}
		args := BuildStreamArgs(StreamArgsSpec{MCPConfigPath: path, PermissionMode: mode})
		if slices.Contains(args, "--strict-mcp-config") || !strings.Contains(strings.Join(args, " "), "--mcp-config "+path) || slices.Contains(args, "--dangerously-skip-permissions") != (mode == "bypassPermissions") || slices.Contains(args, "--permission-prompt-tool") == (mode == "bypassPermissions") {
			t.Fatalf("bad launch flags for %s: %v", mode, args)
		}
		hoArgs := BuildStreamArgs(StreamArgsSpec{HostOnly: true, MCPConfigPath: path, PermissionMode: mode})
		if !slices.Contains(hoArgs, "--strict-mcp-config") || !strings.Contains(strings.Join(hoArgs, " "), "--mcp-config "+path) {
			t.Fatalf("bad host_only launch flags for %s: %v", mode, hoArgs)
		}
	}
}
