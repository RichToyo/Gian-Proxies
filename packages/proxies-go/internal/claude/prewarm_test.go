package claude

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

type prewarmLogEntry struct {
	Kind      string         `json:"kind"`
	PID       int            `json:"pid"`
	CWD       string         `json:"cwd,omitempty"`
	Args      []string       `json:"args,omitempty"`
	Subtype   string         `json:"subtype,omitempty"`
	Request   map[string]any `json:"request,omitempty"`
	Prompt    string         `json:"prompt,omitempty"`
	ToolName  string         `json:"toolName,omitempty"`
	Behavior  string         `json:"behavior,omitempty"`
	MCPConfig string         `json:"mcpConfig,omitempty"`
	MCPBody   string         `json:"mcpBody,omitempty"`
}

// TestPrewarmHelperProcess emulates the Claude CLI with event logging and
// optional loopback HTTP MCP handshakes for deterministic -race prewarm tests.
func TestPrewarmHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_PREWARM_CLAUDE") != "1" {
		return
	}
	defer os.Exit(0)

	sep := -1
	for i, a := range os.Args {
		if a == "--" {
			sep = i
			break
		}
	}
	var cliArgs []string
	if sep >= 0 {
		cliArgs = os.Args[sep+1:]
	}
	if len(cliArgs) == 0 {
		os.Exit(2)
	}
	if slices.Contains(cliArgs, "--version") {
		fmt.Println("2.1.261 (Claude Code)")
		return
	}
	if slices.Contains(cliArgs, "--help") {
		fmt.Println(`Usage: claude [options]
  --effort <level>  Reasoning effort (low, medium, high, max)
  --permission-mode <mode>  Permission mode (choices: "default", "acceptEdits", "bypassPermissions", "plan", "auto", "dontAsk")`)
		return
	}

	logPath := os.Getenv("PREWARM_LOG_FILE")
	appendLog := func(entry prewarmLogEntry) {
		if logPath == "" {
			return
		}
		entry.PID = os.Getpid()
		raw, err := json.Marshal(entry)
		if err != nil {
			return
		}
		f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			return
		}
		_, _ = f.Write(append(raw, '\n'))
		_ = f.Close()
	}

	// Only stream-json long-lived invocations (starting with "-p") log spawns;
	// probeNativeModels uses "--print" and must not pollute session spawn counts.
	isSessionRun := len(cliArgs) > 0 && cliArgs[0] == "-p"

	mcpConfigPath := ""
	mcpConfigBody := ""
	for i := 0; i < len(cliArgs)-1; i++ {
		if cliArgs[i] == "--mcp-config" {
			mcpConfigPath = cliArgs[i+1]
			if raw, err := os.ReadFile(mcpConfigPath); err == nil {
				mcpConfigBody = string(raw)
			}
		}
	}
	if isSessionRun {
		cwd, _ := os.Getwd()
		appendLog(prewarmLogEntry{
			Kind:      "spawn",
			CWD:       cwd,
			Args:      cliArgs,
			MCPConfig: mcpConfigPath,
			MCPBody:   mcpConfigBody,
		})
	}

	var writeMu sync.Mutex
	writeJSON := func(v any) {
		b, _ := json.Marshal(v)
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}

	type mcpServerCfg struct {
		Type    string            `json:"type"`
		URL     string            `json:"url"`
		Headers map[string]string `json:"headers"`
	}
	var parsedMCP map[string]mcpServerCfg
	if mcpConfigBody != "" {
		var wrapper struct {
			MCPServers map[string]mcpServerCfg `json:"mcpServers"`
		}
		if json.Unmarshal([]byte(mcpConfigBody), &wrapper) == nil {
			parsedMCP = wrapper.MCPServers
		}
	}

	var (
		statusMu    sync.Mutex
		mcpStatuses = make(map[string]string)
		permMu      sync.Mutex
		permWaiters = make(map[string]chan map[string]any)
		reqSeq      int
	)
	for name := range parsedMCP {
		if os.Getenv("PREWARM_CONNECT_MCP") == "1" {
			mcpStatuses[name] = "pending"
		} else {
			mcpStatuses[name] = "connected"
		}
	}

	startMCPHandshake := func() {
		if os.Getenv("PREWARM_CONNECT_MCP") != "1" || len(parsedMCP) == 0 {
			return
		}
		for name, srv := range parsedMCP {
			go func(name string, srv mcpServerCfg) {
				client := &http.Client{Timeout: 5 * time.Second}
				doPost := func(payload map[string]any) error {
					raw, _ := json.Marshal(payload)
					req, err := http.NewRequest(http.MethodPost, srv.URL, bytes.NewReader(raw))
					if err != nil {
						return err
					}
					req.Header.Set("Content-Type", "application/json")
					for k, v := range srv.Headers {
						req.Header.Set(k, v)
					}
					resp, err := client.Do(req)
					if err != nil {
						return err
					}
					_ = resp.Body.Close()
					if resp.StatusCode >= 400 {
						return fmt.Errorf("status %d", resp.StatusCode)
					}
					return nil
				}
				err := doPost(map[string]any{
					"jsonrpc": "2.0",
					"id":      0,
					"method":  "initialize",
					"params":  map[string]any{"protocolVersion": "2025-03-26"},
				})
				if err == nil {
					err = doPost(map[string]any{
						"jsonrpc": "2.0",
						"method":  "notifications/initialized",
					})
				}
				if err == nil {
					err = doPost(map[string]any{
						"jsonrpc": "2.0",
						"id":      1,
						"method":  "tools/list",
						"params":  map[string]any{},
					})
				}
				statusMu.Lock()
				if err != nil {
					mcpStatuses[name] = "failed"
				} else {
					mcpStatuses[name] = "connected"
				}
				statusMu.Unlock()
			}(name, srv)
		}
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var frame map[string]any
		if json.Unmarshal([]byte(line), &frame) != nil {
			continue
		}
		switch frame["type"] {
		case "control_request":
			reqID, _ := frame["request_id"].(string)
			req, _ := frame["request"].(map[string]any)
			sub, _ := req["subtype"].(string)
			if isSessionRun {
				appendLog(prewarmLogEntry{Kind: "control", Subtype: sub, Request: req})
			}
			switch sub {
			case "initialize":
				if isSessionRun && os.Getenv("PREWARM_BLOCK_INIT") == "1" {
					// Block until stdin closes or SIGTERM arrives.
					for scanner.Scan() {
					}
					return
				}
				writeJSON(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "success",
						"request_id": reqID,
						"response": map[string]any{
							"models": []map[string]any{
								{
									"value":                 "default",
									"displayName":           "Claude Sonnet 4.6",
									"description":           "Balanced model",
									"supportsEffort":        true,
									"supportedEffortLevels": []string{"low", "medium", "high"},
								},
								{
									"value":                 "claude-opus-4-6",
									"displayName":           "Claude Opus 4.6",
									"description":           "Deep reasoning",
									"supportsEffort":        true,
									"supportedEffortLevels": []string{"low", "medium", "high", "max"},
								},
							},
						},
					},
				})
				if isSessionRun {
					startMCPHandshake()
				}
			case "mcp_status":
				statusMu.Lock()
				servers := make([]map[string]any, 0, len(mcpStatuses))
				for name, st := range mcpStatuses {
					servers = append(servers, map[string]any{"name": name, "status": st})
				}
				statusMu.Unlock()
				writeJSON(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "success",
						"request_id": reqID,
						"response":   map[string]any{"mcpServers": servers},
					},
				})
			case "set_model":
				if os.Getenv("PREWARM_REJECT_SET_MODEL") == "1" {
					writeJSON(map[string]any{
						"type": "control_response",
						"response": map[string]any{
							"subtype":    "error",
							"request_id": reqID,
							"error":      "set_model rejected by test",
						},
					})
					break
				}
				writeJSON(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "success",
						"request_id": reqID,
						"response":   map[string]any{"ok": true},
					},
				})
			case "set_permission_mode", "apply_flag_settings":
				writeJSON(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "success",
						"request_id": reqID,
						"response":   map[string]any{"ok": true},
					},
				})
			case "interrupt":
				writeJSON(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "success",
						"request_id": reqID,
						"response":   map[string]any{"cancelled": []string{}},
					},
				})
				writeJSON(map[string]any{"type": "result", "subtype": "success", "result": ""})
			}

		case "control_response":
			resp, _ := frame["response"].(map[string]any)
			reqID, _ := resp["request_id"].(string)
			permMu.Lock()
			ch := permWaiters[reqID]
			delete(permWaiters, reqID)
			permMu.Unlock()
			if ch != nil {
				ch <- resp
			}

		case "user":
			uuid, _ := frame["uuid"].(string)
			msg, _ := frame["message"].(map[string]any)
			content, _ := msg["content"].(string)
			appendLog(prewarmLogEntry{Kind: "user", Prompt: content})

			writeJSON(map[string]any{
				"type":    "system",
				"subtype": "init",
				"tools":   []string{"mcp__gian__gian_call"},
				"model":   "claude-sonnet-4-6",
			})
			writeJSON(map[string]any{
				"type":     "user",
				"isReplay": true,
				"uuid":     uuid,
				"message":  map[string]any{"role": "user", "content": content},
			})

			go func(prompt string) {
				if prompt == "check-host-only-perms" {
					for _, tool := range []string{"Bash", "mcp__gian__gian_call"} {
						permMu.Lock()
						reqSeq++
						pid := fmt.Sprintf("perm-%d", reqSeq)
						ch := make(chan map[string]any, 1)
						permWaiters[pid] = ch
						permMu.Unlock()

						writeJSON(map[string]any{
							"type":       "control_request",
							"request_id": pid,
							"request": map[string]any{
								"subtype":     "can_use_tool",
								"tool_name":   tool,
								"description": "Check permission for " + tool,
								"input":       map[string]any{"tool": tool},
							},
						})
						ans := <-ch
						inner, _ := ans["response"].(map[string]any)
						beh, _ := inner["behavior"].(string)
						appendLog(prewarmLogEntry{Kind: "perm", ToolName: tool, Behavior: beh})
					}
				}
				writeJSON(map[string]any{
					"type":    "result",
					"subtype": "success",
					"result":  "ok:" + prompt,
				})
			}(content)
		}
	}
}

func makePrewarmClaudeWrapper(t *testing.T, logPath string, extraEnv map[string]string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	var envExports strings.Builder
	envExports.WriteString("export GO_WANT_PREWARM_CLAUDE=1\n")
	envExports.WriteString(fmt.Sprintf("export PREWARM_LOG_FILE=%q\n", logPath))
	for k, v := range extraEnv {
		envExports.WriteString(fmt.Sprintf("export %s=%q\n", k, v))
	}
	wrapper := filepath.Join(t.TempDir(), "claude-prewarm")
	script := fmt.Sprintf("#!/bin/sh\n%sexec %q -test.run=^TestPrewarmHelperProcess$ -- \"$@\"\n", envExports.String(), exe)
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return wrapper
}

func readPrewarmLog(t *testing.T, logPath string) []prewarmLogEntry {
	t.Helper()
	raw, err := os.ReadFile(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var entries []prewarmLogEntry
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var e prewarmLogEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("decode prewarm log line %q: %v", line, err)
		}
		entries = append(entries, e)
	}
	return entries
}

func filterPrewarmLog(entries []prewarmLogEntry, kind string) []prewarmLogEntry {
	var out []prewarmLogEntry
	for _, e := range entries {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

func waitForPrewarmSpawnCount(t *testing.T, logPath string, want int) []prewarmLogEntry {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		spawns := filterPrewarmLog(readPrewarmLog(t, logPath), "spawn")
		if len(spawns) >= want {
			return spawns
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %d spawns in %s", want, logPath)
	return nil
}

func waitForProcessDead(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if !prewarmProcessAlive(pid) {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("process pid %d remained alive after teardown", pid)
}

func newPrewarmTestProxy(t *testing.T, bin string, homeDir string, doneCh chan string) *Proxy {
	t.Helper()
	env := []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + homeDir,
		"CLAUDE_CONFIG_DIR=" + filepath.Join(homeDir, ".claude"),
	}
	p, err := NewProxy(ProxyOptions{
		DataDir:    t.TempDir(),
		BinaryPath: bin,
		Env:        env,
		Getenv: func(k string) string {
			switch k {
			case "HOME":
				return homeDir
			case "CLAUDE_CONFIG_DIR":
				return filepath.Join(homeDir, ".claude")
			default:
				return ""
			}
		},
		Emit: func(method string, data any) {
			if doneCh != nil && (method == proxysdk.NotifyTurnCompleted || method == proxysdk.NotifyTurnFailed) {
				select {
				case doneCh <- method:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := dispatchSync(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{proxysdk.ProtocolV23}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.8"},
	}); err != nil {
		t.Fatal(err)
	}
	return p
}

// 1. SessionCreate prewarm + zero-respawn reuse on first TurnStart (plus idle crash recovery).
func TestPrewarmSessionCreateAndZeroRespawnReuse(t *testing.T) {
	t.Run("ZeroRespawnWithHotSwappableTurnConfig", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "prewarm.jsonl")
		bin := makePrewarmClaudeWrapper(t, logPath, nil)
		done := make(chan string, 4)
		p := newPrewarmTestProxy(t, bin, t.TempDir(), done)
		defer p.Close()

		workDir := t.TempDir()
		resAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, proxysdk.SessionCreateParams{
			ToolProfile: proxysdk.HostOnly,
			SessionID:   "s1-prewarm",
			Workspace:   proxysdk.WorkspaceDescriptor{CWD: workDir, Roots: []string{workDir}},
			HostServices: []proxysdk.HostServiceDescriptor{{
				ID:       "gian",
				Protocol: "mcp",
				Transport: proxysdk.HostServiceTransport{
					Type:    "streamable-http",
					URL:     "http://127.0.0.1:9999/internal/mcp",
					Headers: map[string]string{"Authorization": "Bearer tok"},
				},
			}},
		})
		if err != nil {
			t.Fatalf("session.create failed: %v", err)
		}
		sessRes := resAny.(proxysdk.SessionResult)

		// Immediately after SessionCreate: subprocess MUST already be running with 0 user prompts sent.
		p.mu.Lock()
		sess := p.sessions["s1-prewarm"]
		p.mu.Unlock()
		if sess == nil || sess.proc == nil || !sess.proc.HasRunningProcess() {
			t.Fatal("expected prewarmed subprocess to be running immediately after host_only session.create")
		}
		prewarmPID := sess.proc.ProcessPID()
		entries := readPrewarmLog(t, logPath)
		spawns := filterPrewarmLog(entries, "spawn")
		if len(spawns) != 1 {
			t.Fatalf("expected spawn count == 1 during session.create, got %d", len(spawns))
		}
		if users := filterPrewarmLog(entries, "user"); len(users) != 0 {
			t.Fatalf("expected 0 user prompts during session.create prewarm, got %d", len(users))
		}

		// First TurnStart with #288-style turn config (model + effort): MUST reuse same process with 0 respawn!
		if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, proxysdk.TurnStartParams{
			SessionID: sessRes.Session.ID,
			StreamID:  sessRes.Session.StreamID,
			TurnID:    "t1",
			Config:    proxysdk.ConfigMap{"model": "claude-native-claude-opus-4-6", "effort": "low"},
			Input:     []proxysdk.InputItem{{Type: "text", Text: "hello warm standby"}},
		}); err != nil {
			t.Fatalf("turn.start failed: %v", err)
		}
		select {
		case m := <-done:
			if m != proxysdk.NotifyTurnCompleted {
				t.Fatalf("expected turn.completed, got %s", m)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("turn timed out")
		}

		if gotPID := sess.proc.ProcessPID(); gotPID != prewarmPID {
			t.Fatalf("expected zero-respawn reuse of PID %d, got %d", prewarmPID, gotPID)
		}
		entries = readPrewarmLog(t, logPath)
		if spawns := filterPrewarmLog(entries, "spawn"); len(spawns) != 1 {
			t.Fatalf("expected spawn count == 1 after first turn.start, got %d", len(spawns))
		}
		controls := filterPrewarmLog(entries, "control")
		var sawSetModel, sawEffort bool
		for _, c := range controls {
			if c.Subtype == "set_model" && c.Request["model"] == "claude-opus-4-6" {
				sawSetModel = true
			}
			if c.Subtype == "apply_flag_settings" {
				if settings, _ := c.Request["settings"].(map[string]any); settings["effortLevel"] == "low" {
					sawEffort = true
				}
			}
		}
		if !sawSetModel || !sawEffort {
			t.Fatalf("expected hot-swap set_model + apply_flag_settings on reused process; controls=%+v", controls)
		}
	})

	t.Run("IdleCrashBeforeTurnRebuildsCleanly", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "prewarm-crash.jsonl")
		bin := makePrewarmClaudeWrapper(t, logPath, nil)
		done := make(chan string, 4)
		p := newPrewarmTestProxy(t, bin, t.TempDir(), done)
		defer p.Close()

		workDir := t.TempDir()
		resAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, proxysdk.SessionCreateParams{
			ToolProfile: proxysdk.HostOnly,
			SessionID:   "s1-crash",
			Workspace:   proxysdk.WorkspaceDescriptor{CWD: workDir, Roots: []string{workDir}},
			HostServices: []proxysdk.HostServiceDescriptor{{
				ID:        "gian",
				Protocol:  "mcp",
				Transport: proxysdk.HostServiceTransport{Type: "streamable-http", URL: "http://127.0.0.1:9999/mcp"},
			}},
		})
		if err != nil {
			t.Fatalf("session.create failed: %v", err)
		}
		sessRes := resAny.(proxysdk.SessionResult)
		p.mu.Lock()
		sess := p.sessions["s1-crash"]
		sess.proc.mu.Lock()
		oldPipe := sess.proc.pipe
		oldMCP := oldPipe.mcpConfigPath
		sess.proc.mu.Unlock()
		p.mu.Unlock()

		// Simulate unexpected idle exit of the prewarmed subprocess.
		_ = oldPipe.sp.Cmd.Process.Kill()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) && sess.proc.HasRunningProcess() {
			time.Sleep(15 * time.Millisecond)
		}
		if sess.proc.HasRunningProcess() {
			t.Fatal("expected exited prewarmed process to clear running state")
		}
		if oldMCP != "" {
			if _, statErr := os.Stat(oldMCP); !os.IsNotExist(statErr) {
				t.Fatalf("expected temp MCP config %s to be cleaned up on idle exit", oldMCP)
			}
		}

		// First TurnStart must cleanly spawn a replacement subprocess and succeed.
		if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, proxysdk.TurnStartParams{
			SessionID: sessRes.Session.ID,
			StreamID:  sessRes.Session.StreamID,
			TurnID:    "t1-after-crash",
			Input:     []proxysdk.InputItem{{Type: "text", Text: "recover"}},
		}); err != nil {
			t.Fatalf("turn.start after idle crash failed: %v", err)
		}
		select {
		case m := <-done:
			if m != proxysdk.NotifyTurnCompleted {
				t.Fatalf("expected turn.completed, got %s", m)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("turn after idle crash timed out")
		}
		if spawns := filterPrewarmLog(readPrewarmLog(t, logPath), "spawn"); len(spawns) != 2 {
			t.Fatalf("expected spawn count == 2 after crash rebuild, got %d", len(spawns))
		}
	})
}

// 2. Parameter mismatch safe invalidation & deterministic rebuild on first TurnStart.
func TestPrewarmMismatchInvalidationAndRebuild(t *testing.T) {
	t.Run("SystemPromptMismatch", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "mismatch-sysprompt.jsonl")
		bin := makePrewarmClaudeWrapper(t, logPath, nil)
		done := make(chan string, 4)
		p := newPrewarmTestProxy(t, bin, t.TempDir(), done)
		defer p.Close()

		workDir := t.TempDir()
		resAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, proxysdk.SessionCreateParams{
			ToolProfile: proxysdk.HostOnly,
			SessionID:   "s-sysprompt",
			Workspace:   proxysdk.WorkspaceDescriptor{CWD: workDir, Roots: []string{workDir}},
		})
		if err != nil {
			t.Fatal(err)
		}
		sessRes := resAny.(proxysdk.SessionResult)
		p.mu.Lock()
		sess := p.sessions["s-sysprompt"]
		p.mu.Unlock()
		oldPID := sess.proc.ProcessPID()

		sess.proc.SetSystemPrompt("Updated host system prompt.")
		if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, proxysdk.TurnStartParams{
			SessionID: sessRes.Session.ID,
			StreamID:  sessRes.Session.StreamID,
			TurnID:    "t1",
			Input:     []proxysdk.InputItem{{Type: "text", Text: "run"}},
		}); err != nil {
			t.Fatal(err)
		}
		<-done

		waitForProcessDead(t, oldPID)
		spawns := filterPrewarmLog(readPrewarmLog(t, logPath), "spawn")
		if len(spawns) != 2 {
			t.Fatalf("expected spawn count == 2 on systemPrompt mismatch, got %d", len(spawns))
		}
		idx := slices.Index(spawns[1].Args, "--system-prompt")
		if idx < 0 || spawns[1].Args[idx+1] != "Updated host system prompt." {
			t.Fatalf("rebuilt process missing updated --system-prompt: %v", spawns[1].Args)
		}
	})

	t.Run("CWDMismatch", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "mismatch-cwd.jsonl")
		bin := makePrewarmClaudeWrapper(t, logPath, nil)
		done := make(chan string, 4)
		p := newPrewarmTestProxy(t, bin, t.TempDir(), done)
		defer p.Close()

		workDir1 := t.TempDir()
		workDir2 := t.TempDir()
		resAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, proxysdk.SessionCreateParams{
			ToolProfile: proxysdk.HostOnly,
			SessionID:   "s-cwd",
			Workspace:   proxysdk.WorkspaceDescriptor{CWD: workDir1, Roots: []string{workDir1}},
		})
		if err != nil {
			t.Fatal(err)
		}
		sessRes := resAny.(proxysdk.SessionResult)
		p.mu.Lock()
		sess := p.sessions["s-cwd"]
		p.mu.Unlock()
		oldPID := sess.proc.ProcessPID()

		sess.proc.SetCWD(workDir2)
		if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, proxysdk.TurnStartParams{
			SessionID: sessRes.Session.ID,
			StreamID:  sessRes.Session.StreamID,
			TurnID:    "t1",
			Input:     []proxysdk.InputItem{{Type: "text", Text: "run"}},
		}); err != nil {
			t.Fatal(err)
		}
		<-done

		waitForProcessDead(t, oldPID)
		spawns := filterPrewarmLog(readPrewarmLog(t, logPath), "spawn")
		if len(spawns) != 2 {
			t.Fatalf("expected spawn count == 2 on cwd mismatch, got %d", len(spawns))
		}
		wantDir, _ := filepath.EvalSymlinks(workDir2)
		gotDir, _ := filepath.EvalSymlinks(spawns[1].CWD)
		if gotDir != wantDir {
			t.Fatalf("rebuilt process ran in %q, want %q", gotDir, wantDir)
		}
	})

	t.Run("MCPServersMismatch", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "mismatch-mcp.jsonl")
		bin := makePrewarmClaudeWrapper(t, logPath, nil)
		done := make(chan string, 4)
		p := newPrewarmTestProxy(t, bin, t.TempDir(), done)
		defer p.Close()

		workDir := t.TempDir()
		resAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, proxysdk.SessionCreateParams{
			ToolProfile: proxysdk.HostOnly,
			SessionID:   "s-mcp",
			Workspace:   proxysdk.WorkspaceDescriptor{CWD: workDir, Roots: []string{workDir}},
			HostServices: []proxysdk.HostServiceDescriptor{{
				ID:        "gian",
				Protocol:  "mcp",
				Transport: proxysdk.HostServiceTransport{Type: "streamable-http", URL: "http://127.0.0.1:9001/mcp"},
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		sessRes := resAny.(proxysdk.SessionResult)
		p.mu.Lock()
		sess := p.sessions["s-mcp"]
		sess.proc.mu.Lock()
		oldMCPFile := sess.proc.pipe.mcpConfigPath
		sess.proc.mu.Unlock()
		oldPID := sess.proc.ProcessPID()
		sess.mcpServers = []MCPServer{{Name: "gian", URL: "http://127.0.0.1:9002/mcp"}}
		p.mu.Unlock()

		if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, proxysdk.TurnStartParams{
			SessionID: sessRes.Session.ID,
			StreamID:  sessRes.Session.StreamID,
			TurnID:    "t1",
			Input:     []proxysdk.InputItem{{Type: "text", Text: "run"}},
		}); err != nil {
			t.Fatal(err)
		}
		<-done

		waitForProcessDead(t, oldPID)
		if _, statErr := os.Stat(oldMCPFile); !os.IsNotExist(statErr) {
			t.Fatalf("expected old temp MCP config %s to be deleted on rebuild", oldMCPFile)
		}
		spawns := filterPrewarmLog(readPrewarmLog(t, logPath), "spawn")
		if len(spawns) != 2 {
			t.Fatalf("expected spawn count == 2 on MCP mismatch, got %d", len(spawns))
		}
		if !strings.Contains(spawns[1].MCPBody, "http://127.0.0.1:9002/mcp") {
			t.Fatalf("expected rebuilt process to load updated MCP config, got %s", spawns[1].MCPBody)
		}
	})

	t.Run("HotSwapControlRejectionRebuildsWithCLIModelFlag", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "mismatch-reject-model.jsonl")
		bin := makePrewarmClaudeWrapper(t, logPath, map[string]string{
			"PREWARM_REJECT_SET_MODEL": "1",
		})
		done := make(chan string, 4)
		p := newPrewarmTestProxy(t, bin, t.TempDir(), done)
		defer p.Close()

		workDir := t.TempDir()
		resAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, proxysdk.SessionCreateParams{
			ToolProfile: proxysdk.HostOnly,
			SessionID:   "s-reject-model",
			Workspace:   proxysdk.WorkspaceDescriptor{CWD: workDir, Roots: []string{workDir}},
		})
		if err != nil {
			t.Fatal(err)
		}
		sessRes := resAny.(proxysdk.SessionResult)
		p.mu.Lock()
		oldPID := p.sessions["s-reject-model"].proc.ProcessPID()
		p.mu.Unlock()

		if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, proxysdk.TurnStartParams{
			SessionID: sessRes.Session.ID,
			StreamID:  sessRes.Session.StreamID,
			TurnID:    "t1",
			Config:    proxysdk.ConfigMap{"model": "claude-native-claude-opus-4-6"},
			Input:     []proxysdk.InputItem{{Type: "text", Text: "run"}},
		}); err != nil {
			t.Fatalf("turn.start should rebuild cleanly when set_model is rejected on prewarmed process: %v", err)
		}
		<-done

		waitForProcessDead(t, oldPID)
		spawns := filterPrewarmLog(readPrewarmLog(t, logPath), "spawn")
		if len(spawns) != 2 {
			t.Fatalf("expected spawn count == 2 after set_model rejection rebuild, got %d", len(spawns))
		}
		idx := slices.Index(spawns[1].Args, "--model")
		if idx < 0 || spawns[1].Args[idx+1] != "claude-opus-4-6" {
			t.Fatalf("expected rebuilt process to launch with --model claude-opus-4-6, got %v", spawns[1].Args)
		}
	})

	t.Run("EffortClearPermissionBypassCustomArgsAndEnvMismatch", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "mismatch-direct.jsonl")
		bin := makePrewarmClaudeWrapper(t, logPath, nil)
		dir := t.TempDir()
		envVal := "v1"
		sp := NewStreamProcess(bin, dir, []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir}, func(k string) string {
			if k == "ANTHROPIC_BASE_URL" {
				return "https://example.test/" + envVal
			}
			return ""
		}, StreamCallbacks{})
		defer sp.Stop()

		ctx := context.Background()
		if err := sp.Prewarm(ctx, "sid-1", "", "default", "high", nil, nil, ""); err != nil {
			t.Fatal(err)
		}
		pid1 := sp.ProcessPID()

		// 1. Clearing non-empty effort requires rebuild.
		if err := sp.EnsureRunning(ctx, "sid-1", false, "", "default", "", nil, nil, ""); err != nil {
			t.Fatal(err)
		}
		waitForProcessDead(t, pid1)
		pid2 := sp.ProcessPID()

		// 2. Flipping permissionMode to bypassPermissions requires rebuild.
		if err := sp.EnsureRunning(ctx, "sid-1", false, "", "bypassPermissions", "", nil, nil, ""); err != nil {
			t.Fatal(err)
		}
		waitForProcessDead(t, pid2)
		pid3 := sp.ProcessPID()

		// 3. Changing customArgs requires rebuild.
		sp.SetCustomArgs([]string{"--debug"})
		if err := sp.EnsureRunning(ctx, "sid-1", false, "", "bypassPermissions", "", nil, nil, ""); err != nil {
			t.Fatal(err)
		}
		waitForProcessDead(t, pid3)
		pid4 := sp.ProcessPID()

		// 4. Changing env (LaunchEnv hash) requires rebuild.
		sp.mu.Lock()
		sp.env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "EXTRA_FLAG=changed"}
		sp.mu.Unlock()
		if err := sp.EnsureRunning(ctx, "sid-1", false, "", "bypassPermissions", "", nil, nil, ""); err != nil {
			t.Fatal(err)
		}
		waitForProcessDead(t, pid4)

		spawns := filterPrewarmLog(readPrewarmLog(t, logPath), "spawn")
		if len(spawns) != 5 {
			t.Fatalf("expected 5 spawns across 4 non-hot-swappable mismatches, got %d", len(spawns))
		}
		if slices.Contains(spawns[1].Args, "--effort") {
			t.Fatalf("expected effort-cleared rebuild to omit --effort: %v", spawns[1].Args)
		}
		if !slices.Contains(spawns[2].Args, "--dangerously-skip-permissions") {
			t.Fatalf("expected bypass rebuild to pass --dangerously-skip-permissions: %v", spawns[2].Args)
		}
		if !slices.Contains(spawns[3].Args, "--debug") {
			t.Fatalf("expected customArgs rebuild to pass --debug: %v", spawns[3].Args)
		}
	})
}

// 3. Unused prewarmed SessionClose & Proxy shutdown cleanup (0 zombies, 0 leaked FDs/goroutines/temp files).
func TestPrewarmUnusedSessionCloseAndShutdownCleanup(t *testing.T) {
	t.Run("SessionCloseUnusedCyclesNoLeaks", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "close-cycles.jsonl")
		bin := makePrewarmClaudeWrapper(t, logPath, nil)
		p := newPrewarmTestProxy(t, bin, t.TempDir(), nil)
		defer p.Close()

		workDir := t.TempDir()
		runCycle := func(id string) {
			resAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, proxysdk.SessionCreateParams{
				ToolProfile: proxysdk.HostOnly,
				SessionID:   id,
				Workspace:   proxysdk.WorkspaceDescriptor{CWD: workDir, Roots: []string{workDir}},
				HostServices: []proxysdk.HostServiceDescriptor{{
					ID:        "gian",
					Protocol:  "mcp",
					Transport: proxysdk.HostServiceTransport{Type: "streamable-http", URL: "http://127.0.0.1:9999/mcp"},
				}},
			})
			if err != nil {
				t.Fatalf("session.create %s failed: %v", id, err)
			}
			sessRes := resAny.(proxysdk.SessionResult)
			p.mu.Lock()
			sess := p.sessions[id]
			sess.proc.mu.Lock()
			mcpPath := sess.proc.pipe.mcpConfigPath
			sess.proc.mu.Unlock()
			pid := sess.proc.ProcessPID()
			p.mu.Unlock()

			if mcpPath == "" {
				t.Fatal("expected temp MCP config path to be created")
			}
			if _, err := os.Stat(mcpPath); err != nil {
				t.Fatalf("expected temp MCP config %s to exist while prewarmed: %v", mcpPath, err)
			}
			if _, err := dispatchSync(t, p, proxysdk.MethodSessionClose, proxysdk.SessionCloseParams{
				SessionID: sessRes.Session.ID,
				StreamID:  sessRes.Session.StreamID,
			}); err != nil {
				t.Fatalf("session.close %s failed: %v", id, err)
			}
			waitForProcessDead(t, pid)
			if _, err := os.Stat(mcpPath); !os.IsNotExist(err) {
				t.Fatalf("expected temp MCP config %s to be deleted on session.close", mcpPath)
			}
		}

		// Warm up one cycle before taking baseline FD & goroutine counts.
		runCycle("warmup")
		runtime.GC()
		time.Sleep(50 * time.Millisecond)
		baseGoroutines := runtime.NumGoroutine()

		defer debug.SetGCPercent(debug.SetGCPercent(-1))
		baseFDs, hasFDs := prewarmOpenFDCount(t)

		for i := range 6 {
			runCycle(fmt.Sprintf("cycle-%d", i))
		}
		if hasFDs {
			afterFDs, _ := prewarmOpenFDCount(t)
			if delta := afterFDs - baseFDs; delta > 2 {
				t.Fatalf("leaked %d file descriptors across 6 prewarm+close cycles (before=%d after=%d)", delta, baseFDs, afterFDs)
			}
		}
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) && runtime.NumGoroutine() > baseGoroutines+2 {
			time.Sleep(20 * time.Millisecond)
		}
		if afterG := runtime.NumGoroutine(); afterG > baseGoroutines+2 {
			t.Fatalf("leaked goroutines across 6 prewarm+close cycles: before=%d after=%d", baseGoroutines, afterG)
		}
		if users := filterPrewarmLog(readPrewarmLog(t, logPath), "user"); len(users) != 0 {
			t.Fatalf("expected 0 user prompts across unused close cycles, got %d", len(users))
		}
	})

	t.Run("ProxyCloseIdlePrewarmed", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "proxy-close-idle.jsonl")
		bin := makePrewarmClaudeWrapper(t, logPath, nil)
		p := newPrewarmTestProxy(t, bin, t.TempDir(), nil)

		workDir := t.TempDir()
		if _, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, proxysdk.SessionCreateParams{
			ToolProfile: proxysdk.HostOnly,
			SessionID:   "idle-prewarm",
			Workspace:   proxysdk.WorkspaceDescriptor{CWD: workDir, Roots: []string{workDir}},
			HostServices: []proxysdk.HostServiceDescriptor{{
				ID:        "gian",
				Protocol:  "mcp",
				Transport: proxysdk.HostServiceTransport{Type: "streamable-http", URL: "http://127.0.0.1:9999/mcp"},
			}},
		}); err != nil {
			t.Fatalf("session.create failed: %v", err)
		}
		p.mu.Lock()
		sess := p.sessions["idle-prewarm"]
		pid := sess.proc.ProcessPID()
		sess.proc.mu.Lock()
		mcpPath := sess.proc.pipe.mcpConfigPath
		sess.proc.mu.Unlock()
		p.mu.Unlock()

		if err := p.Close(); err != nil {
			t.Fatalf("proxy.Close failed: %v", err)
		}
		waitForProcessDead(t, pid)
		if _, err := os.Stat(mcpPath); !os.IsNotExist(err) {
			t.Fatalf("expected temp MCP config %s to be deleted after proxy.Close", mcpPath)
		}
	})

	t.Run("ProxyCloseWhileUnusedAndMidPrewarm", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "proxy-close-mid.jsonl")
		bin := makePrewarmClaudeWrapper(t, logPath, map[string]string{
			"PREWARM_BLOCK_INIT": "1",
		})
		p := newPrewarmTestProxy(t, bin, t.TempDir(), nil)

		workDir := t.TempDir()
		errCh := make(chan error, 1)
		go func() {
			raw, _ := proxysdk.MarshalCompactJSON(proxysdk.SessionCreateParams{
				ToolProfile: proxysdk.HostOnly,
				SessionID:   "mid-prewarm",
				Workspace:   proxysdk.WorkspaceDescriptor{CWD: workDir, Roots: []string{workDir}},
				HostServices: []proxysdk.HostServiceDescriptor{{
					ID:        "gian",
					Protocol:  "mcp",
					Transport: proxysdk.HostServiceTransport{Type: "streamable-http", URL: "http://127.0.0.1:9999/mcp"},
				}},
			})
			var gotErr error
			_ = p.Dispatch(context.Background(), proxysdk.WireRequest{
				ID:     "1",
				Method: proxysdk.MethodSessionCreate,
				Params: raw,
			}, func(_ any, err error) {
				gotErr = err
			})
			errCh <- gotErr
		}()

		spawns := waitForPrewarmSpawnCount(t, logPath, 1)
		childPID := spawns[0].PID
		mcpPath := spawns[0].MCPConfig

		if err := p.Close(); err != nil {
			t.Fatalf("proxy.Close failed: %v", err)
		}

		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("expected mid-prewarm session.create to fail when proxy closes")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("mid-prewarm session.create did not unblock on proxy.Close")
		}

		waitForProcessDead(t, childPID)
		if mcpPath != "" {
			if _, err := os.Stat(mcpPath); !os.IsNotExist(err) {
				t.Fatalf("expected temp MCP config %s to be deleted after mid-prewarm proxy.Close", mcpPath)
			}
		}
		p.mu.Lock()
		leakedSessions := len(p.sessions)
		leakedPrewarming := len(p.prewarming)
		p.mu.Unlock()
		if leakedSessions != 0 || leakedPrewarming != 0 {
			t.Fatalf("expected 0 leaked sessions/prewarming entries, got sessions=%d prewarming=%d", leakedSessions, leakedPrewarming)
		}
	})

	t.Run("ContextCancelMidPrewarmCleansUp", func(t *testing.T) {
		logPath := filepath.Join(t.TempDir(), "ctx-cancel-mid.jsonl")
		bin := makePrewarmClaudeWrapper(t, logPath, map[string]string{
			"PREWARM_BLOCK_INIT": "1",
		})
		p := newPrewarmTestProxy(t, bin, t.TempDir(), nil)
		defer p.Close()

		workDir := t.TempDir()
		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			raw, _ := proxysdk.MarshalCompactJSON(proxysdk.SessionCreateParams{
				ToolProfile: proxysdk.HostOnly,
				SessionID:   "cancel-mid",
				Workspace:   proxysdk.WorkspaceDescriptor{CWD: workDir, Roots: []string{workDir}},
				HostServices: []proxysdk.HostServiceDescriptor{{
					ID:        "gian",
					Protocol:  "mcp",
					Transport: proxysdk.HostServiceTransport{Type: "streamable-http", URL: "http://127.0.0.1:9999/mcp"},
				}},
			})
			var gotErr error
			_ = p.Dispatch(ctx, proxysdk.WireRequest{
				ID:     "2",
				Method: proxysdk.MethodSessionCreate,
				Params: raw,
			}, func(_ any, err error) {
				gotErr = err
			})
			errCh <- gotErr
		}()

		spawns := waitForPrewarmSpawnCount(t, logPath, 1)
		childPID := spawns[0].PID
		mcpPath := spawns[0].MCPConfig

		cancel()
		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("expected cancelled session.create to return error")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("cancelled session.create did not return promptly")
		}

		waitForProcessDead(t, childPID)
		if mcpPath != "" {
			if _, err := os.Stat(mcpPath); !os.IsNotExist(err) {
				t.Fatalf("expected temp MCP config %s to be deleted after ctx cancellation", mcpPath)
			}
		}
		p.mu.Lock()
		_, exists := p.sessions["cancel-mid"]
		p.mu.Unlock()
		if exists {
			t.Fatal("cancelled prewarm must not register a session")
		}
	})
}

// 4. host_only + Gian loopback MCP pre-handshake path (initialize + tools/list before TurnStart, 0 tools/call, host_only enforced).
func TestPrewarmHostOnlyLoopbackMCPHandshake(t *testing.T) {
	var (
		initCalls  atomic.Int32
		listCalls  atomic.Int32
		toolCalls  atomic.Int32
		authErrors atomic.Int32
	)
	mcpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Authorization") != "Bearer prewarm-secret" {
			authErrors.Add(1)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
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
			initCalls.Add(1)
			result = map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]string{"name": "gian-host-mcp", "version": "0.8.8"},
			}
		case "tools/list":
			// Simulate loopback processing time to prove SessionCreate waits for mcp_status connected.
			time.Sleep(60 * time.Millisecond)
			listCalls.Add(1)
			result["tools"] = []any{map[string]any{
				"name":        "gian_call",
				"description": "Host dispatch",
				"inputSchema": map[string]string{"type": "object"},
			}}
		case "tools/call":
			toolCalls.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer mcpServer.Close()

	logPath := filepath.Join(t.TempDir(), "mcp-handshake.jsonl")
	bin := makePrewarmClaudeWrapper(t, logPath, map[string]string{
		"PREWARM_CONNECT_MCP": "1",
	})
	homeDir := t.TempDir()
	done := make(chan string, 4)
	p := newPrewarmTestProxy(t, bin, homeDir, done)
	defer p.Close()

	workDir := t.TempDir()
	resAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, proxysdk.SessionCreateParams{
		ToolProfile: proxysdk.HostOnly,
		SessionID:   "s1-mcp",
		Workspace:   proxysdk.WorkspaceDescriptor{CWD: workDir, Roots: []string{workDir}},
		HostServices: []proxysdk.HostServiceDescriptor{{
			ID:       "gian",
			Protocol: "mcp",
			Transport: proxysdk.HostServiceTransport{
				Type:    "streamable-http",
				URL:     mcpServer.URL + "/internal/mcp",
				Headers: map[string]string{"Authorization": "Bearer prewarm-secret"},
			},
		}},
	})
	if err != nil {
		t.Fatalf("session.create failed: %v", err)
	}
	sessRes := resAny.(proxysdk.SessionResult)

	// Immediately after SessionCreate (BEFORE any TurnStart): MCP initialize + tools/list MUST be complete!
	if initCalls.Load() != 1 || listCalls.Load() != 1 {
		t.Fatalf("expected MCP initialize==1 and tools/list==1 during session.create, got init=%d list=%d", initCalls.Load(), listCalls.Load())
	}
	if toolCalls.Load() != 0 {
		t.Fatalf("expected 0 tools/call before TurnStart, got %d", toolCalls.Load())
	}
	if authErrors.Load() != 0 {
		t.Fatalf("unexpected MCP auth header errors: %d", authErrors.Load())
	}
	if users := filterPrewarmLog(readPrewarmLog(t, logPath), "user"); len(users) != 0 {
		t.Fatalf("expected 0 user prompts before TurnStart, got %d", len(users))
	}
	if _, err := os.Stat(filepath.Join(homeDir, ".claude", "projects")); !os.IsNotExist(err) {
		t.Fatal("expected zero ghost session transcripts on disk after prewarm")
	}

	// First TurnStart: attempts bypassPermissions, must still enforce host_only and reuse the prewarmed process!
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, proxysdk.TurnStartParams{
		SessionID: sessRes.Session.ID,
		StreamID:  sessRes.Session.StreamID,
		TurnID:    "t-perms",
		Config:    proxysdk.ConfigMap{"permission_mode": "bypassPermissions"},
		Input:     []proxysdk.InputItem{{Type: "text", Text: "check-host-only-perms"}},
	}); err != nil {
		t.Fatalf("turn.start failed: %v", err)
	}
	select {
	case m := <-done:
		if m != proxysdk.NotifyTurnCompleted {
			t.Fatalf("expected turn.completed, got %s", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("turn timed out")
	}

	entries := readPrewarmLog(t, logPath)
	spawns := filterPrewarmLog(entries, "spawn")
	if len(spawns) != 1 {
		t.Fatalf("expected spawn count == 1 (zero respawn), got %d", len(spawns))
	}
	args := spawns[0].Args
	for flag, want := range map[string]string{
		"--permission-mode": "default",
		"--tools":           "",
		"--setting-sources": "",
		"--settings":        `{"disableAllHooks":true}`,
	} {
		idx := slices.Index(args, flag)
		if idx < 0 || args[idx+1] != want {
			t.Fatalf("host_only launch flag %s=%q missing from %v", flag, want, args)
		}
	}
	if !slices.Contains(args, "--strict-mcp-config") || !slices.Contains(args, "--no-session-persistence") || slices.Contains(args, "--dangerously-skip-permissions") {
		t.Fatalf("host_only strict flags violated: %v", args)
	}

	perms := filterPrewarmLog(entries, "perm")
	decisions := make(map[string]string, len(perms))
	for _, pe := range perms {
		decisions[pe.ToolName] = pe.Behavior
	}
	if decisions["Bash"] != "deny" || decisions["mcp__gian__gian_call"] != "allow" {
		t.Fatalf("host_only permission enforcement regressed: %+v", decisions)
	}
}

// 5. Normal interactive / resume / fork / sidechat zero-regression checks (no prewarm subprocess bloat).
func TestPrewarmZeroRegressionNonHostOnlySessions(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "non-host-only.jsonl")
	bin := makePrewarmClaudeWrapper(t, logPath, nil)
	homeDir := t.TempDir()
	done := make(chan string, 8)
	p := newPrewarmTestProxy(t, bin, homeDir, done)
	defer p.Close()

	workDir := t.TempDir()

	// 1. Default interactive session: NO spawn during SessionCreate.
	interactiveResAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, proxysdk.SessionCreateParams{
		SessionID: "interactive-1",
		Workspace: proxysdk.WorkspaceDescriptor{CWD: workDir, Roots: []string{workDir}},
	})
	if err != nil {
		t.Fatal(err)
	}
	interactiveRes := interactiveResAny.(proxysdk.SessionResult)
	if spawns := filterPrewarmLog(readPrewarmLog(t, logPath), "spawn"); len(spawns) != 0 {
		t.Fatalf("normal interactive session.create must not prewarm; got %d spawns", len(spawns))
	}

	// 2. Explicit "full" profile session: NO spawn during SessionCreate.
	if _, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, proxysdk.SessionCreateParams{
		ToolProfile: proxysdk.Full,
		SessionID:   "full-1",
		Workspace:   proxysdk.WorkspaceDescriptor{CWD: workDir, Roots: []string{workDir}},
	}); err != nil {
		t.Fatal(err)
	}
	if spawns := filterPrewarmLog(readPrewarmLog(t, logPath), "spawn"); len(spawns) != 0 {
		t.Fatalf("explicit full session.create must not prewarm; got %d spawns", len(spawns))
	}

	// 3. Resume session: NO spawn during SessionCreate; spawns with --resume on TurnStart.
	resumeResAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, proxysdk.SessionCreateParams{
		SessionID:     "resume-1",
		Workspace:     proxysdk.WorkspaceDescriptor{CWD: workDir, Roots: []string{workDir}},
		NativeSession: &proxysdk.NativeSessionRef{ID: "native-resume-id", History: "none"},
	})
	if err != nil {
		t.Fatal(err)
	}
	resumeRes := resumeResAny.(proxysdk.SessionResult)
	if spawns := filterPrewarmLog(readPrewarmLog(t, logPath), "spawn"); len(spawns) != 0 {
		t.Fatalf("resume session.create must not prewarm; got %d spawns", len(spawns))
	}
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, proxysdk.TurnStartParams{
		SessionID: resumeRes.Session.ID,
		StreamID:  resumeRes.Session.StreamID,
		TurnID:    "t-resume",
		Input:     []proxysdk.InputItem{{Type: "text", Text: "continue"}},
	}); err != nil {
		t.Fatal(err)
	}
	<-done
	spawns := filterPrewarmLog(readPrewarmLog(t, logPath), "spawn")
	if len(spawns) != 1 || !slices.Contains(spawns[0].Args, "--resume") {
		t.Fatalf("expected 1 --resume spawn on resume turn.start, got %+v", spawns)
	}

	// 4. Sidechat create: NO spawn during SidechatCreate; spawns on sidechat TurnStart.
	scResAny, err := dispatchSync(t, p, proxysdk.MethodSidechatCreate, proxysdk.SidechatCreateParams{
		ParentSessionID: interactiveRes.Session.ID,
		ParentStreamID:  interactiveRes.Session.StreamID,
		SidechatID:      "sc-1",
	})
	if err != nil {
		t.Fatal(err)
	}
	scRes := scResAny.(proxysdk.SidechatResult)
	if spawns := filterPrewarmLog(readPrewarmLog(t, logPath), "spawn"); len(spawns) != 1 {
		t.Fatalf("sidechat.create must not prewarm; got %d spawns", len(spawns))
	}
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, proxysdk.TurnStartParams{
		SessionID: scRes.Sidechat.ID,
		StreamID:  scRes.Sidechat.StreamID,
		TurnID:    "t-sc",
		Input:     []proxysdk.InputItem{{Type: "text", Text: "sidechat turn"}},
	}); err != nil {
		t.Fatal(err)
	}
	<-done
	if spawns := filterPrewarmLog(readPrewarmLog(t, logPath), "spawn"); len(spawns) != 2 {
		t.Fatalf("expected 2 total spawns after sidechat turn, got %d", len(spawns))
	}

	// 5. Fork session: run 1 turn on interactive parent, write native transcript, call SessionFork -> NO spawn during fork!
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, proxysdk.TurnStartParams{
		SessionID: interactiveRes.Session.ID,
		StreamID:  interactiveRes.Session.StreamID,
		TurnID:    "t-parent",
		Input:     []proxysdk.InputItem{{Type: "text", Text: "parent turn"}},
	}); err != nil {
		t.Fatal(err)
	}
	<-done
	if spawns := filterPrewarmLog(readPrewarmLog(t, logPath), "spawn"); len(spawns) != 3 {
		t.Fatalf("expected 3 total spawns after parent turn, got %d", len(spawns))
	}

	// Write minimal native JSONL transcript so ForkNativeSession can copy it.
	projDir := HistoryProjectDir(workDir, p.getenv)
	if err := os.MkdirAll(projDir, 0o700); err != nil {
		t.Fatal(err)
	}
	transcriptPath := filepath.Join(projDir, interactiveRes.Session.NativeSession.ID+".jsonl")
	transcriptLine := `{"type":"user","uuid":"u1","sessionId":"` + interactiveRes.Session.NativeSession.ID + `","message":{"role":"user","content":"parent turn"}}` + "\n" +
		`{"type":"assistant","uuid":"a1","parentUuid":"u1","sessionId":"` + interactiveRes.Session.NativeSession.ID + `","message":{"role":"assistant","content":[{"type":"text","text":"ok:parent turn"}]}}` + "\n"
	if err := os.WriteFile(transcriptPath, []byte(transcriptLine), 0o600); err != nil {
		t.Fatal(err)
	}

	forkResAny, err := dispatchSync(t, p, proxysdk.MethodSessionFork, proxysdk.SessionForkParams{
		SourceSessionID: interactiveRes.Session.ID,
		SourceStreamID:  interactiveRes.Session.StreamID,
		SessionID:       "fork-1",
		Anchor:          proxysdk.ForkAnchor{Type: "head"},
	})
	if err != nil {
		t.Fatalf("session.fork failed: %v", err)
	}
	forkRes := forkResAny.(proxysdk.SessionForkResult)
	if spawns := filterPrewarmLog(readPrewarmLog(t, logPath), "spawn"); len(spawns) != 3 {
		t.Fatalf("session.fork must not prewarm; got %d spawns", len(spawns))
	}
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, proxysdk.TurnStartParams{
		SessionID: forkRes.Session.ID,
		StreamID:  forkRes.Session.StreamID,
		TurnID:    "t-fork",
		Input:     []proxysdk.InputItem{{Type: "text", Text: "forked turn"}},
	}); err != nil {
		t.Fatal(err)
	}
	<-done
	if spawns := filterPrewarmLog(readPrewarmLog(t, logPath), "spawn"); len(spawns) != 4 {
		t.Fatalf("expected 4 total spawns after forked turn, got %d", len(spawns))
	}
}

// Opt-in zero-token verification against a real installed Claude CLI binary.
// Sends ZERO user prompts and consumes ZERO LLM tokens.
func TestPrewarmRealCLIZeroTokenLoopbackMCP(t *testing.T) {
	bin := os.Getenv("GIAN_TEST_CLAUDE_BIN")
	if bin == "" {
		t.Skip("set GIAN_TEST_CLAUDE_BIN to a native Claude CLI")
	}
	var initCalls, listCalls, toolCalls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if r.Header.Get("Authorization") != "Bearer real-prewarm-fixture" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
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
			initCalls.Add(1)
			result = map[string]any{
				"protocolVersion": "2025-03-26",
				"capabilities":    map[string]any{"tools": map[string]any{}},
				"serverInfo":      map[string]string{"name": "gian-host-mcp", "version": "0.8.8"},
			}
		case "tools/list":
			listCalls.Add(1)
			result["tools"] = []any{map[string]any{
				"name":        "gian_call",
				"description": "Fixture",
				"inputSchema": map[string]string{"type": "object"},
			}}
		case "tools/call":
			toolCalls.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
	}))
	defer srv.Close()

	homeDir := t.TempDir()
	cfgDir := filepath.Join(homeDir, "cfg")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"HOME=" + homeDir,
		"CLAUDE_CONFIG_DIR=" + cfgDir,
		"PATH=/usr/bin:/bin",
		"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1",
		"ANTHROPIC_BASE_URL=http://127.0.0.1:1",
	}
	p, err := NewProxy(ProxyOptions{
		DataDir:    t.TempDir(),
		BinaryPath: bin,
		Env:        env,
		Getenv: func(k string) string {
			switch k {
			case "HOME":
				return homeDir
			case "CLAUDE_CONFIG_DIR":
				return cfgDir
			case "ANTHROPIC_BASE_URL":
				return "http://127.0.0.1:1"
			default:
				return ""
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()

	if _, err := dispatchSync(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{proxysdk.ProtocolV23}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.8"},
	}); err != nil {
		t.Fatal(err)
	}

	workDir := t.TempDir()
	start := time.Now()
	resAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, proxysdk.SessionCreateParams{
		ToolProfile: proxysdk.HostOnly,
		SessionID:   "real-s1-prewarm",
		Workspace:   proxysdk.WorkspaceDescriptor{CWD: workDir, Roots: []string{workDir}},
		HostServices: []proxysdk.HostServiceDescriptor{{
			ID:       "gian",
			Protocol: "mcp",
			Transport: proxysdk.HostServiceTransport{
				Type:    "streamable-http",
				URL:     srv.URL + "/internal/mcp",
				Headers: map[string]string{"Authorization": "Bearer real-prewarm-fixture"},
			},
		}},
	})
	if err != nil {
		t.Fatalf("real CLI session.create prewarm failed: %v", err)
	}
	createDur := time.Since(start)
	sessRes := resAny.(proxysdk.SessionResult)

	p.mu.Lock()
	sess := p.sessions["real-s1-prewarm"]
	pid := sess.proc.ProcessPID()
	sess.proc.mu.Lock()
	mcpPath := sess.proc.pipe.mcpConfigPath
	sess.proc.mu.Unlock()
	p.mu.Unlock()

	if initCalls.Load() < 1 || listCalls.Load() < 1 {
		t.Fatalf("expected real CLI MCP initialize + tools/list during session.create, got init=%d list=%d", initCalls.Load(), listCalls.Load())
	}
	if toolCalls.Load() != 0 {
		t.Fatalf("expected 0 tools/call during prewarm, got %d", toolCalls.Load())
	}
	if _, err := os.Stat(filepath.Join(cfgDir, "projects")); !os.IsNotExist(err) {
		t.Fatal("expected 0 ghost session transcript files under CLAUDE_CONFIG_DIR/projects")
	}

	// Verify warm hot-swap EnsureRunning on the same session takes milliseconds with zero respawn!
	reuseStart := time.Now()
	if err := sess.proc.EnsureRunning(context.Background(), sess.nativeSessionID, false, "claude-sonnet-4-6", "default", "low", nil, sess.mcpServers, ""); err != nil {
		t.Fatalf("real CLI warm EnsureRunning failed: %v", err)
	}
	reuseDur := time.Since(reuseStart)
	if sess.proc.ProcessPID() != pid {
		t.Fatalf("expected real CLI prewarmed PID %d to be reused, got %d", pid, sess.proc.ProcessPID())
	}
	t.Logf("real CLI zero-token prewarm: session.create=%v (init=%d list=%d tools/call=%d), warm EnsureRunning(model+effort)=%v (pid=%d reused)",
		createDur, initCalls.Load(), listCalls.Load(), toolCalls.Load(), reuseDur, pid)

	if _, err := dispatchSync(t, p, proxysdk.MethodSessionClose, proxysdk.SessionCloseParams{
		SessionID: sessRes.Session.ID,
		StreamID:  sessRes.Session.StreamID,
	}); err != nil {
		t.Fatalf("session.close failed: %v", err)
	}
	waitForProcessDead(t, pid)
	if _, err := os.Stat(mcpPath); !os.IsNotExist(err) {
		t.Fatalf("expected temp MCP config %s to be deleted after session.close", mcpPath)
	}
}
