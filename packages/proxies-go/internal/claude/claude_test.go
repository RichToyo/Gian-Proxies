package claude

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// TestHelperProcess emulates the real `claude` CLI:
// - `--version`
// - `--help`
// - `--print --input-format stream-json --output-format stream-json ...` (model catalog & quota)
// - `-p --input-format stream-json --output-format stream-json ...` (streaming turns, control_request, can_use_tool, steer, interrupt)
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_FAKE_CLAUDE") != "1" {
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
		fmt.Println("2.1.348 (Claude Code)")
		return
	}
	if slices.Contains(cliArgs, "--help") {
		fmt.Println(`Usage: claude [options]
  --effort <level>  Reasoning effort (low, medium, high, max)
  --permission-mode <mode>  Permission mode (choices: "default", "acceptEdits", "bypassPermissions", "plan", "auto", "dontAsk")`)
		return
	}

	// Verify --mcp-config if provided
	mcpConfigFile := ""
	for i := 0; i < len(cliArgs)-1; i++ {
		if cliArgs[i] == "--mcp-config" {
			mcpConfigFile = cliArgs[i+1]
		}
	}

	var writeMu sync.Mutex
	writeJSON := func(v any) {
		b, _ := json.Marshal(v)
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}

	var (
		mu          sync.Mutex
		permWaiters = make(map[string]chan map[string]any)
		reqSeq      int
	)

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
		ftype, _ := frame["type"].(string)

		switch ftype {
		case "control_request":
			reqID, _ := frame["request_id"].(string)
			req, _ := frame["request"].(map[string]any)
			sub, _ := req["subtype"].(string)
			switch sub {
			case "initialize":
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
									"supportedEffortLevels": []string{"medium", "high", "max"},
								},
							},
							"account": map[string]any{
								"apiProvider":      "firstParty",
								"email":            "dev@example.com",
								"organization":     "org-1",
								"subscriptionType": "max",
							},
						},
					},
				})
			case "get_usage":
				writeJSON(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "success",
						"request_id": reqID,
						"response": map[string]any{
							"subscription_type":     "max",
							"rate_limits_available": true,
							"rate_limits": map[string]any{
								"five_hour": map[string]any{
									"utilization": 35.0,
									"resets_at":   "2027-01-01T05:00:00Z",
								},
								"seven_day": map[string]any{
									"utilization": 12.5,
									"resets_at":   "2027-01-07T00:00:00Z",
								},
							},
						},
					},
				})
			case "set_model", "set_permission_mode", "apply_flag_settings":
				writeJSON(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "success",
						"request_id": reqID,
						"response":   map[string]any{"ok": true},
					},
				})
			case "interrupt":
				if os.Getenv("FAKE_CLAUDE_EXIT_ON_INTERRUPT") == "1" {
					// Exit immediately before sending control_response to test P1-I once-only completion!
					os.Exit(0)
				}
				if os.Getenv("FAKE_CLAUDE_FAIL_INTERRUPT") == "1" {
					writeJSON(map[string]any{
						"type": "control_response",
						"response": map[string]any{
							"subtype":    "error",
							"request_id": reqID,
							"error":      "interrupt rejected by test",
						},
					})
					break
				}
				writeJSON(map[string]any{
					"type": "control_response",
					"response": map[string]any{
						"subtype":    "success",
						"request_id": reqID,
						"response":   map[string]any{"cancelled": []string{}},
					},
				})
				writeJSON(map[string]any{
					"type":    "result",
					"subtype": "success",
					"result":  "",
				})
			}

		case "control_response":
			resp, _ := frame["response"].(map[string]any)
			reqID, _ := resp["request_id"].(string)
			mu.Lock()
			ch := permWaiters[reqID]
			delete(permWaiters, reqID)
			mu.Unlock()
			if ch != nil {
				ch <- resp
			}

		case "user":
			uuid, _ := frame["uuid"].(string)
			msg, _ := frame["message"].(map[string]any)
			content, _ := msg["content"].(string)
			// Echo replay
			writeJSON(map[string]any{
				"type":    "system",
				"subtype": "init",
				"model":   "claude-sonnet-4-6",
			})
			writeJSON(map[string]any{
				"type":     "user",
				"isReplay": true,
				"uuid":     uuid,
				"message":  map[string]any{"role": "user", "content": content},
			})

			go func(prompt string) {
				if strings.Contains(prompt, "ask-tool") {
					mu.Lock()
					reqSeq++
					pid := fmt.Sprintf("perm-%d", reqSeq)
					ch := make(chan map[string]any, 1)
					permWaiters[pid] = ch
					mu.Unlock()

					writeJSON(map[string]any{
						"type":       "control_request",
						"request_id": pid,
						"request": map[string]any{
							"subtype":     "can_use_tool",
							"tool_name":   "Bash",
							"description": "Run echo hello",
							"input":       map[string]any{"command": "echo hello"},
						},
					})
					ans := <-ch
					inner, _ := ans["response"].(map[string]any)
					beh, _ := inner["behavior"].(string)
					writeJSON(map[string]any{
						"type": "stream_event",
						"event": map[string]any{
							"type":    "message_start",
							"message": map[string]any{"id": "msg_perm"},
						},
					})
					writeJSON(map[string]any{
						"type": "stream_event",
						"event": map[string]any{
							"type":  "content_block_delta",
							"index": 0,
							"delta": map[string]any{"type": "text_delta", "text": "tool=" + beh},
						},
					})
					writeJSON(map[string]any{
						"type":    "result",
						"subtype": "success",
						"result":  "tool=" + beh,
					})
					return
				}

				if strings.Contains(prompt, "ask-question") {
					mu.Lock()
					reqSeq++
					pid := fmt.Sprintf("q-%d", reqSeq)
					ch := make(chan map[string]any, 1)
					permWaiters[pid] = ch
					mu.Unlock()

					writeJSON(map[string]any{
						"type":       "control_request",
						"request_id": pid,
						"request": map[string]any{
							"subtype":   "can_use_tool",
							"tool_name": "AskUserQuestion",
							"input": map[string]any{
								"questions": []map[string]any{
									{
										"question": "Pick color",
										"options":  []map[string]any{{"label": "Blue"}, {"label": "Green"}},
									},
								},
							},
						},
					})
					ans := <-ch
					inner, _ := ans["response"].(map[string]any)
					upd, _ := inner["updatedInput"].(map[string]any)
					answers, _ := upd["answers"].(map[string]any)
					writeJSON(map[string]any{
						"type":    "result",
						"subtype": "success",
						"result":  fmt.Sprintf("color=%v", answers["Pick color"]),
					})
					return
				}

				if strings.Contains(prompt, "oversized-tool") {
					huge := strings.Repeat("X", 1100*1024)
					writeJSON(map[string]any{
						"type": "assistant",
						"message": map[string]any{
							"id": "msg_big",
							"content": []map[string]any{
								{"type": "tool_use", "id": "tu_big", "name": "Read", "input": map[string]any{"blob": huge}},
							},
						},
					})
					writeJSON(map[string]any{
						"type": "user",
						"message": map[string]any{
							"role": "user",
							"content": []map[string]any{
								{"type": "tool_result", "tool_use_id": "tu_big", "content": huge, "is_error": false},
							},
						},
					})
					writeJSON(map[string]any{
						"type":    "result",
						"subtype": "success",
						"result":  "done big",
					})
					return
				}

				if strings.Contains(prompt, "stream-burst-interrupt") {
					writeJSON(map[string]any{
						"type":  "stream_event",
						"event": map[string]any{"type": "message_start", "message": map[string]any{"id": "msg_burst"}},
					})
					for i := 0; i < 40; i++ {
						writeJSON(map[string]any{
							"type": "stream_event",
							"event": map[string]any{
								"type":  "content_block_delta",
								"index": 0,
								"delta": map[string]any{"type": "text_delta", "text": "tick "},
							},
						})
						time.Sleep(2 * time.Millisecond)
					}
					return
				}

				if strings.Contains(prompt, "hang-until-interrupt") {
					writeJSON(map[string]any{
						"type": "stream_event",
						"event": map[string]any{
							"type":    "message_start",
							"message": map[string]any{"id": "msg_hang"},
						},
					})
					writeJSON(map[string]any{
						"type": "stream_event",
						"event": map[string]any{
							"type":  "content_block_delta",
							"index": 0,
							"delta": map[string]any{"type": "text_delta", "text": "waiting"},
						},
					})
					time.Sleep(5 * time.Second)
					return
				}

				if strings.Contains(prompt, "fail-after-delta") {
					writeJSON(map[string]any{
						"type": "stream_event",
						"event": map[string]any{
							"type":    "message_start",
							"message": map[string]any{"id": "msg_fail"},
						},
					})
					writeJSON(map[string]any{
						"type": "stream_event",
						"event": map[string]any{
							"type":  "content_block_delta",
							"index": 0,
							"delta": map[string]any{"type": "text_delta", "text": "partial before crash"},
						},
					})
					writeJSON(map[string]any{
						"type": "assistant",
						"message": map[string]any{
							"id": "msg_fail",
							"content": []map[string]any{
								{"type": "tool_use", "id": "tu_fail", "name": "Bash", "input": map[string]any{"command": "false"}},
							},
						},
					})
					writeJSON(map[string]any{
						"type":     "result",
						"subtype":  "error_during_execution",
						"is_error": true,
						"errors":   []string{"upstream execution failed"},
					})
					return
				}

				if strings.Contains(prompt, "check-mcp") {
					mcpData := ""
					if mcpConfigFile != "" && strings.HasPrefix(mcpConfigFile, "/") {
						if raw, err := os.ReadFile(mcpConfigFile); err == nil {
							mcpData = string(raw)
						}
					}
					writeJSON(map[string]any{
						"type":    "result",
						"subtype": "success",
						"result":  "mcp=" + mcpData,
					})
					return
				}

				// Standard streaming turn with reasoning, tool_use/tool_result, text, and usage
				writeJSON(map[string]any{
					"type": "stream_event",
					"event": map[string]any{
						"type":    "message_start",
						"message": map[string]any{"id": "msg_1"},
					},
				})
				writeJSON(map[string]any{
					"type": "stream_event",
					"event": map[string]any{
						"type":  "content_block_delta",
						"index": 0,
						"delta": map[string]any{"type": "thinking_delta", "thinking": "thinking hard"},
					},
				})
				writeJSON(map[string]any{
					"type": "stream_event",
					"event": map[string]any{
						"type":  "content_block_delta",
						"index": 1,
						"delta": map[string]any{"type": "text_delta", "text": "Hello from fake claude!"},
					},
				})
				writeJSON(map[string]any{
					"type": "assistant",
					"message": map[string]any{
						"id":    "msg_1",
						"model": "claude-sonnet-4-6",
						"usage": map[string]any{"input_tokens": 100, "cache_read_input_tokens": 50},
						"content": []map[string]any{
							{"type": "tool_use", "id": "tu_1", "name": "Read", "input": map[string]any{"path": "a.go"}},
						},
					},
				})
				writeJSON(map[string]any{
					"type": "user",
					"message": map[string]any{
						"role": "user",
						"content": []map[string]any{
							{"type": "tool_result", "tool_use_id": "tu_1", "content": "ok", "is_error": false},
						},
					},
				})
				writeJSON(map[string]any{
					"type":    "result",
					"subtype": "success",
					"result":  "Hello from fake claude!",
					"modelUsage": map[string]any{
						"claude-sonnet-4-6": map[string]any{
							"inputTokens":          100,
							"outputTokens":         40,
							"cacheReadInputTokens": 50,
							"contextWindow":        200000,
						},
					},
				})
			}(content)
		}
	}
}

func dumpClaudeSchemaRecord(kind string, payload any) {
	p := os.Getenv("GIAN_SCHEMA_DUMP_FILE")
	if p == "" {
		return
	}
	line, err := proxysdk.MarshalCompactJSON(map[string]any{"proxy": "claude", "kind": kind, "payload": payload})
	if err != nil {
		return
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(append(line, '\n'))
	_ = f.Close()
}

func makeFakeClaudeWrapper(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	wrapper := filepath.Join(t.TempDir(), "claude")
	script := fmt.Sprintf("#!/bin/sh\nGO_WANT_FAKE_CLAUDE=1 exec %q -test.run=^TestHelperProcess$ -- \"$@\"\n", exe)
	if err := os.WriteFile(wrapper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return wrapper
}

func dispatchSyncExt(t *testing.T, p *Proxy, method string, params any, ext any) (any, error) {
	t.Helper()
	raw, _ := proxysdk.MarshalCompactJSON(params)
	if params == nil {
		raw = json.RawMessage(`{}`)
	}
	var rawExt json.RawMessage
	if ext != nil {
		rawExt, _ = proxysdk.MarshalCompactJSON(ext)
	}
	var gotRes any
	var gotErr error
	_ = p.Dispatch(context.Background(), proxysdk.WireRequest{
		ID:         proxysdk.NewUUID(),
		Method:     method,
		Params:     raw,
		Extensions: rawExt,
	}, func(res any, err error) {
		gotRes = res
		gotErr = err
	})
	return gotRes, gotErr
}

func dispatchSync(t *testing.T, p *Proxy, method string, params any) (any, error) {
	return dispatchSyncExt(t, p, method, params, nil)
}

func TestClaudeProxyEndToEnd(t *testing.T) {
	fakeBin := makeFakeClaudeWrapper(t)
	tmpHome := t.TempDir()
	claudeHome := filepath.Join(tmpHome, ".claude")
	wsDir := filepath.Join(tmpHome, "workspace")
	if err := os.MkdirAll(filepath.Join(claudeHome, "skills", "deploy"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(claudeHome, "skills", "deploy", "SKILL.md"), []byte("---\nname: deploy\ndescription: Deploy app\n---\nBody"), 0o600)
	_ = os.WriteFile(filepath.Join(claudeHome, "CLAUDE.md"), []byte("@AGENTS.md\nAlways test.\n"), 0o600)
	_ = os.WriteFile(filepath.Join(claudeHome, "AGENTS.md"), []byte("Shared agent rules.\n"), 0o600)
	_ = os.WriteFile(filepath.Join(claudeHome, "settings.json"), []byte(`{"hooks":{"PreToolUse":[{"matcher":"Bash","hooks":[{"type":"command","command":"API_KEY=secret12345678 echo ok"}]}]}}`), 0o600)
	_ = os.WriteFile(filepath.Join(wsDir, ".mcp.json"), []byte(`{"mcpServers":{"docs":{"type":"http","url":"https://user:pass@docs.example.com/mcp?token=abc"}}}`), 0o600)

	envMap := map[string]string{
		"HOME":              tmpHome,
		"CLAUDE_CONFIG_DIR": claudeHome,
		"GIAN_AGENT_HOME":   claudeHome,
		"GIAN_RUNTIME_BIN":  fakeBin,
	}
	getenv := func(k string) string {
		if v, ok := envMap[k]; ok {
			return v
		}
		return os.Getenv(k)
	}

	type notif struct {
		method string
		params any
	}
	var (
		nMu    sync.Mutex
		notifs []notif
		nCh    = make(chan notif, 128)
	)

	p, err := NewProxy(ProxyOptions{
		BinaryPath: fakeBin,
		DataDir:    t.TempDir(),
		Env:        append(os.Environ(), "HOME="+tmpHome, "CLAUDE_CONFIG_DIR="+claudeHome),
		Getenv:     getenv,
		Emit: func(method string, params any) {
			dumpClaudeSchemaRecord("notification", map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
			ev := notif{method: method, params: params}
			nMu.Lock()
			notifs = append(notifs, ev)
			nMu.Unlock()
			select {
			case nCh <- ev:
			default:
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	// 1. initialize 2.3
	initResAny, err := dispatchSync(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "test-host", "version": "1.0.0"},
	})
	if err != nil {
		t.Fatalf("initialize failed: %v", err)
	}
	initRes := initResAny.(proxysdk.InitializeResult)
	if initRes.Protocol.Version != "2.3" || initRes.Plugin.ID != PluginID || initRes.Plugin.Version != PluginVersion {
		t.Fatalf("unexpected initRes: %+v", initRes)
	}
	for _, capName := range []string{
		proxysdk.CapCatalogResolve, proxysdk.CapIntegrationMCPStreamable, proxysdk.CapInteraction,
		proxysdk.CapCustomizationList, proxysdk.CapAccountQuotaRead, proxysdk.CapSessionForkAtTurn,
	} {
		if initRes.Capabilities[capName] != 1 {
			t.Fatalf("missing capability %s", capName)
		}
	}

	// 2. catalog.list & catalog.resolve
	catAny, err := dispatchSync(t, p, proxysdk.MethodCatalogList, nil)
	if err != nil {
		t.Fatalf("catalog.list failed: %v", err)
	}
	cat := catAny.(proxysdk.CatalogResult)
	if len(cat.ConfigOptions) < 3 || cat.SpecialCatalogs.Model != "model" || cat.SpecialCatalogs.Thinking != "effort" {
		t.Fatalf("unexpected catalog: %+v", cat)
	}
	if _, err := dispatchSync(t, p, proxysdk.MethodCatalogResolve, map[string]any{
		"catalogRevision": cat.CatalogRevision,
		"sessionConfig":   map[string]any{},
		"turnConfig":      map[string]any{"model": "claude-native-claude-opus-4-6"},
	}); err != nil {
		t.Fatalf("catalog.resolve failed: %v", err)
	}

	// 2b. Translation isolation check via Host config["gian.translation"]
	if _, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "tr-config-true",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{"gian.translation": true},
	}); err == nil || !strings.Contains(err.Error(), "CONFIG_VALUE_INVALID") {
		t.Fatalf("expected config gian.translation=true to fail closed with CONFIG_VALUE_INVALID, got: %v", err)
	}
	if _, err := dispatchSyncExt(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "tr-bad-resume",
		"workspace":     map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":        map[string]any{"gian.translation": true},
		"nativeSession": map[string]any{"id": "native-old"},
	}, nil); err == nil {
		t.Fatalf("expected translation session with nativeSession to fail")
	}
	if _, err := dispatchSyncExt(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "tr-bad-mcp",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
		"hostServices": []map[string]any{{
			"id":        "gian",
			"protocol":  "mcp",
			"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:9999/mcp"},
		}},
	}, map[string]any{"gian": map[string]any{"translation": true}}); err == nil {
		t.Fatalf("expected translation session with hostServices to fail")
	}

	// 3. session.create with Streamable HTTP MCP
	sessAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s1",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
		"hostServices": []map[string]any{{
			"id":       "gian",
			"protocol": "mcp",
			"transport": map[string]any{
				"type":    "streamable-http",
				"url":     "http://127.0.0.1:9999/mcp",
				"headers": map[string]string{"Authorization": "Bearer tok123"},
			},
		}},
	})
	if err != nil {
		t.Fatalf("session.create failed: %v", err)
	}
	sess := sessAny.(proxysdk.SessionResult).Session

	// 4. Streaming turn (reasoning + text + tool_use + tool_result + usage + completed)
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID,
		"streamId":  sess.StreamID,
		"turnId":    "t1",
		"input":     []map[string]any{{"type": "text", "text": "hello"}},
		"config":    map[string]any{"permission_mode": "default"},
	}); err != nil {
		t.Fatalf("turn.start failed: %v", err)
	}

	waitForMethod := func(want string) notif {
		deadline := time.After(5 * time.Second)
		for {
			select {
			case ev := <-nCh:
				if ev.method == want {
					return ev
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s", want)
			}
		}
	}
	waitForMethod(proxysdk.NotifyTurnCompleted)

	// 4b. Turn idempotency & CONFLICT check
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID,
		"streamId":  sess.StreamID,
		"turnId":    "t1",
		"input":     []map[string]any{{"type": "text", "text": "hello"}},
		"config":    map[string]any{"permission_mode": "default"},
	}); err != nil {
		t.Fatalf("idempotent turn.start retry failed: %v", err)
	}
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID,
		"streamId":  sess.StreamID,
		"turnId":    "t1",
		"input":     []map[string]any{{"type": "text", "text": "DIFFERENT"}},
		"config":    map[string]any{"permission_mode": "default"},
	}); err == nil || !strings.Contains(err.Error(), "CONFLICT") {
		t.Fatalf("expected CONFLICT on mismatched turn.start reuse, got: %v", err)
	}

	// 4c. Failure-after-delta conformance: open content and running tool close BEFORE turn.failed
	nMu.Lock()
	failStartIdx := len(notifs)
	nMu.Unlock()
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID,
		"streamId":  sess.StreamID,
		"turnId":    "t-fail",
		"input":     []map[string]any{{"type": "text", "text": "fail-after-delta"}},
		"config":    map[string]any{"permission_mode": "default"},
	}); err != nil {
		t.Fatalf("turn.start fail-after-delta failed: %v", err)
	}
	waitForMethod(proxysdk.NotifyTurnFailed)
	nMu.Lock()
	failTail := append([]notif(nil), notifs[failStartIdx:]...)
	nMu.Unlock()
	ccIdx, actFailIdx, tfIdx := -1, -1, -1
	for i, ev := range failTail {
		rawEv, _ := json.Marshal(ev.params)
		var m map[string]any
		_ = json.Unmarshal(rawEv, &m)
		if m["turnId"] != "t-fail" {
			continue
		}
		data, _ := m["data"].(map[string]any)
		if ev.method == proxysdk.NotifyContentCompleted {
			ccIdx = i
		}
		if ev.method == proxysdk.NotifyActivityUpdated && data["status"] == "failed" {
			actFailIdx = i
		}
		if ev.method == proxysdk.NotifyTurnFailed {
			tfIdx = i
		}
	}
	if tfIdx < 0 || ccIdx < 0 || actFailIdx < 0 || ccIdx > tfIdx || actFailIdx > tfIdx {
		t.Fatalf("conformance violation: open content (%d) and running activity (%d) must close BEFORE turn.failed (%d)", ccIdx, actFailIdx, tfIdx)
	}

	// 5. MCP config verification turn
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID,
		"streamId":  sess.StreamID,
		"turnId":    "t2",
		"input":     []map[string]any{{"type": "text", "text": "check-mcp"}},
		"config":    map[string]any{"permission_mode": "default"},
	}); err != nil {
		t.Fatalf("turn.start check-mcp failed: %v", err)
	}
	ccEv := waitForMethod(proxysdk.NotifyContentCompleted)
	ccBytes, _ := json.Marshal(ccEv.params)
	if !strings.Contains(string(ccBytes), "http://127.0.0.1:9999/mcp") {
		t.Fatalf("expected injected MCP config url in reply, got %s", string(ccBytes))
	}
	waitForMethod(proxysdk.NotifyTurnCompleted)

	// 6. Bidirectional can_use_tool approval roundtrip
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID,
		"streamId":  sess.StreamID,
		"turnId":    "t3",
		"input":     []map[string]any{{"type": "text", "text": "ask-tool"}},
		"config":    map[string]any{"permission_mode": "default"},
	}); err != nil {
		t.Fatalf("turn.start ask-tool failed: %v", err)
	}
	intEv := waitForMethod(proxysdk.NotifyInteractionRequested)
	intParams := intEv.params.(proxysdk.TurnNotificationParams)
	intData := intParams.Data.(proxysdk.InteractionRequestedData)
	if _, err := dispatchSync(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId":     sess.ID,
		"streamId":      sess.StreamID,
		"turnId":        "t3",
		"responseId":    "r1",
		"interactionId": intData.InteractionID,
		"actionId":      "allow_once",
		"values":        map[string]any{},
	}); err != nil {
		t.Fatalf("interaction.respond failed: %v", err)
	}
	waitForMethod(proxysdk.NotifyTurnCompleted)

	// 7. AskUserQuestion elicitation roundtrip
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID,
		"streamId":  sess.StreamID,
		"turnId":    "t4",
		"input":     []map[string]any{{"type": "text", "text": "ask-question"}},
		"config":    map[string]any{"permission_mode": "default"},
	}); err != nil {
		t.Fatalf("turn.start ask-question failed: %v", err)
	}
	qEv := waitForMethod(proxysdk.NotifyInteractionRequested)
	qData := qEv.params.(proxysdk.TurnNotificationParams).Data.(proxysdk.InteractionRequestedData)
	if qData.Presentation.Kind != "question" || len(qData.Inputs) != 1 {
		t.Fatalf("unexpected question interaction: %+v", qData)
	}
	if _, err := dispatchSync(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId":     sess.ID,
		"streamId":      sess.StreamID,
		"turnId":        "t4",
		"responseId":    "r2",
		"interactionId": qData.InteractionID,
		"actionId":      "allow_once",
		"values":        map[string]any{qData.Inputs[0].ID: "Blue"},
	}); err != nil {
		t.Fatalf("question respond failed: %v", err)
	}
	qReply := waitForMethod(proxysdk.NotifyContentCompleted)
	qReplyBytes, _ := json.Marshal(qReply.params)
	if !strings.Contains(string(qReplyBytes), "color=Blue") {
		t.Fatalf("expected color=Blue in reply, got %s", string(qReplyBytes))
	}
	waitForMethod(proxysdk.NotifyTurnCompleted)

	// 8. Native history replay, fork, rename, sidechat
	transcriptDir := HistoryProjectDir(wsDir, getenv)
	_ = os.MkdirAll(transcriptDir, 0o700)
	transcriptFile := filepath.Join(transcriptDir, sess.NativeSession.ID+".jsonl")
	_ = os.WriteFile(transcriptFile, []byte(
		`{"type":"user","timestamp":"2026-12-13T00:00:00Z","message":{"role":"user","content":"first prompt"}}`+"\n"+
			`{"type":"assistant","timestamp":"2026-12-13T00:00:01Z","message":{"id":"m1","content":[{"type":"text","text":"first reply"}]}}`+"\n",
	), 0o600)

	if _, err := dispatchSync(t, p, proxysdk.MethodSessionRename, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "name": "Renamed Session",
	}); err != nil {
		t.Fatalf("session.rename failed: %v", err)
	}
	nativeListAny, err := dispatchSync(t, p, proxysdk.MethodSessionNativeList, map[string]any{"cwd": wsDir})
	if err != nil {
		t.Fatalf("session.native.list failed: %v", err)
	}
	if len(nativeListAny.(proxysdk.SessionNativeListResult).Sessions) != 1 {
		t.Fatalf("expected 1 native session")
	}
	replayAny, err := dispatchSync(t, p, proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "cursor": nil, "limit": 50,
	})
	if err != nil || len(replayAny.(proxysdk.SessionReplayResult).Events) < 3 {
		t.Fatalf("session.replay failed: %v %+v", err, replayAny)
	}
	srcTurnID := replayAny.(proxysdk.SessionReplayResult).Events[0].SourceTurnID
	forkAny, err := dispatchSync(t, p, proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": sess.ID,
		"sourceStreamId":  sess.StreamID,
		"sessionId":       "s-fork",
		"anchor":          map[string]any{"type": "turn", "turnId": "t1", "sourceTurnId": srcTurnID},
	})
	if err != nil {
		t.Fatalf("session.fork failed: %v", err)
	}
	if forkAny.(proxysdk.SessionForkResult).Origin.SourceTurnID != srcTurnID {
		t.Fatalf("unexpected fork origin: %+v", forkAny)
	}
	// Fork idempotency & CONFLICT check
	if _, err := dispatchSync(t, p, proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": sess.ID,
		"sourceStreamId":  sess.StreamID,
		"sessionId":       "s-fork",
		"anchor":          map[string]any{"type": "turn", "turnId": "t1", "sourceTurnId": srcTurnID},
	}); err != nil {
		t.Fatalf("idempotent session.fork retry failed: %v", err)
	}
	if _, err := dispatchSync(t, p, proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": sess.ID,
		"sourceStreamId":  sess.StreamID,
		"sessionId":       "s-fork",
		"anchor":          map[string]any{"type": "head"},
	}); err == nil || !strings.Contains(err.Error(), "CONFLICT") {
		t.Fatalf("expected CONFLICT on mismatched session.fork reuse, got: %v", err)
	}

	// Sidechat create -> close -> resume rejected
	scAny, err := dispatchSync(t, p, proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": sess.ID, "parentStreamId": sess.StreamID, "sidechatId": "sc-1",
	})
	if err != nil {
		t.Fatalf("sidechat.create failed: %v", err)
	}
	sc := scAny.(proxysdk.SidechatResult).Sidechat
	if _, err := dispatchSync(t, p, proxysdk.MethodSidechatClose, map[string]any{
		"sidechatId": sc.ID, "streamId": sc.StreamID, "resumeRef": sc.ResumeRef,
	}); err != nil {
		t.Fatalf("sidechat.close failed: %v", err)
	}
	if _, err := dispatchSync(t, p, proxysdk.MethodSidechatResume, map[string]any{
		"sidechatId": sc.ID, "parentSessionId": sess.ID, "resumeRef": sc.ResumeRef,
	}); err == nil {
		t.Fatalf("expected closed sidechat.resume to fail")
	}

	// 9. Customization list & detail across all 4 kinds
	for _, kind := range []string{"skill", "mcp", "hook", "rule"} {
		listAny, err := dispatchSync(t, p, proxysdk.MethodCustomizationList, map[string]any{"kind": kind, "cwd": wsDir})
		if err != nil {
			t.Fatalf("customization.list %s failed: %v", kind, err)
		}
		lr := listAny.(proxysdk.CustomizationListResult)
		if lr.Status != "ok" || len(lr.Items) == 0 {
			t.Fatalf("expected items for kind=%s, got %+v", kind, lr)
		}
		if kind == "hook" && strings.Contains(lr.Items[0].Hook.Handler.TargetSummary, "secret12345678") {
			t.Fatalf("hook secret leaked: %s", lr.Items[0].Hook.Handler.TargetSummary)
		}
		if kind == "mcp" && strings.Contains(lr.Items[0].MCP.TargetSummary, "token=abc") {
			t.Fatalf("mcp query token leaked: %s", lr.Items[0].MCP.TargetSummary)
		}
		detAny, err := dispatchSync(t, p, proxysdk.MethodCustomizationDetail, map[string]any{
			"kind": kind, "id": lr.Items[0].ID, "cwd": wsDir,
		})
		if err != nil || detAny.(proxysdk.CustomizationDetailResult).Status != "ok" {
			t.Fatalf("customization.detail %s failed: %v %+v", kind, err, detAny)
		}
	}

	// 10. Official quota read
	nonce := strings.Repeat("ab", 32)
	qResAny, err := dispatchSync(t, p, proxysdk.MethodAccountQuotaRead, map[string]any{
		"model": nil, "provider": nil, "identityNonce": nonce,
	})
	if err != nil {
		t.Fatalf("account.quota.read failed: %v", err)
	}
	qRes := qResAny.(proxysdk.QuotaReadResult)
	if qRes.Status != "ready" || len(qRes.Windows) != 2 || qRes.AuthRevision == nil {
		t.Fatalf("unexpected quota result: %+v", qRes)
	}

	// 11. Runtime probe, install plan, self-test
	probeRes, err := Probe(context.Background(), fakeBin, getenv)
	if err != nil || probeRes.Version != "2.1.348" || probeRes.RuntimeID != "claude" {
		t.Fatalf("unexpected probe: %v %+v", err, probeRes)
	}
	planRes, err := PlanInstall(context.Background(), proxysdk.RuntimeInstallPlanParams{
		InstallerVersion: 1,
		RuntimeID:        "claude",
		Version:          "2.1.348",
		ArtifactSHA256:   strings.Repeat("0", 64),
		Platform:         "darwin-arm64",
		Distribution:     proxysdk.RuntimeDistribution{Kind: "managed", Format: "raw", EntryRelativePath: "bin/claude"},
	})
	if err != nil || planRes.Operation.EntryRelativePath != "bin/claude" {
		t.Fatalf("unexpected install plan: %v %+v", err, planRes)
	}
	var selfBuf bytes.Buffer
	if !proxysdk.RunSelfTest([]string{"--self-test"}, PluginID, PluginVersion, &selfBuf) {
		t.Fatalf("self-test failed")
	}
	if !strings.Contains(selfBuf.String(), `"schemaVersion":4`) || !strings.Contains(selfBuf.String(), `"id":"claude"`) {
		t.Fatalf("unexpected self-test output: %s", selfBuf.String())
	}

	// Verify P0-1, P1-1, P1-3 invariants across all recorded notifications & install plan.
	dumpClaudeSchemaRecord("install_plan", planRes)
	planJSON, _ := proxysdk.MarshalCompactJSON(planRes)
	if !strings.Contains(string(planJSON), `"candidates":[]`) {
		t.Fatalf("expected managed runtime.install.plan to serialize candidates:[], got: %s", string(planJSON))
	}
	nMu.Lock()
	allNotifs := append([]notif(nil), notifs...)
	nMu.Unlock()
	for _, ev := range allNotifs {
		rawEv, _ := json.Marshal(ev.params)
		var m map[string]any
		_ = json.Unmarshal(rawEv, &m)
		data, _ := m["data"].(map[string]any)
		switch ev.method {
		case proxysdk.NotifyTurnCompleted:
			if sr, _ := data["stopReason"].(string); sr == "end_turn" {
				t.Fatalf("P0-1 violation: invalid stopReason end_turn emitted: %s", string(rawEv))
			}
		case proxysdk.NotifyInteractionResolved:
			if out, _ := data["outcome"].(string); out == "responded" || out == "rejected" {
				t.Fatalf("P1-3 violation: invalid interaction outcome %q emitted: %s", out, string(rawEv))
			}
		case proxysdk.NotifyContentDelta, proxysdk.NotifyContentCompleted:
			if k, _ := data["kind"].(string); k != "text" {
				if _, hasFmt := data["format"]; hasFmt {
					t.Fatalf("P1-3 violation: non-text content %q emitted format: %s", k, string(rawEv))
				}
			}
		}
	}

	// 12. P1-9: Oversized (>1 MiB) live tool payload + replay tool payload capped <= 1 MiB.
	nMu.Lock()
	bigStart := len(notifs)
	nMu.Unlock()
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-big",
		"input":  []map[string]any{{"type": "text", "text": "oversized-tool"}},
		"config": map[string]any{"permission_mode": "default"},
	}); err != nil {
		t.Fatalf("turn.start oversized-tool failed: %v", err)
	}
	waitForMethod(proxysdk.NotifyTurnCompleted)
	nMu.Lock()
	bigNotifs := append([]notif(nil), notifs[bigStart:]...)
	nMu.Unlock()
	sawBigAct := false
	for _, ev := range bigNotifs {
		if ev.method != proxysdk.NotifyActivityUpdated {
			continue
		}
		sawBigAct = true
		rawEv, _ := json.Marshal(ev.params)
		var m map[string]any
		_ = json.Unmarshal(rawEv, &m)
		data, _ := m["data"].(map[string]any)
		pres, _ := data["presentation"].(map[string]any)
		presBytes, _ := proxysdk.MarshalCompactJSON(pres["data"])
		if len(presBytes) > proxysdk.MaxActivityJSONBytes {
			t.Fatalf("P1-9 violation: live presentation.data exceeds 1 MiB (%d bytes)", len(presBytes))
		}
	}
	if !sawBigAct {
		t.Fatalf("expected oversized activity.updated notification")
	}

	// Replay with >1 MiB tool_use + tool_result + reasoning (no format) + stopReason=completed.
	hugeStr := strings.Repeat("Y", 1100*1024)
	bigLine1, _ := json.Marshal(map[string]any{
		"type": "user", "timestamp": "2026-12-13T00:00:00Z",
		"message": map[string]any{"role": "user", "content": "big replay prompt"},
	})
	bigLine2, _ := json.Marshal(map[string]any{
		"type": "assistant", "timestamp": "2026-12-13T00:00:01Z",
		"message": map[string]any{
			"id": "m_big",
			"content": []map[string]any{
				{"type": "thinking", "thinking": "deep thought"},
				{"type": "tool_use", "id": "tu_r1", "name": "Read", "input": map[string]any{"blob": hugeStr}},
			},
		},
	})
	bigLine3, _ := json.Marshal(map[string]any{
		"type": "user", "timestamp": "2026-12-13T00:00:02Z",
		"message": map[string]any{
			"role": "user",
			"content": []map[string]any{
				{"type": "tool_result", "tool_use_id": "tu_r1", "content": hugeStr, "is_error": false},
			},
		},
	})
	_ = os.WriteFile(transcriptFile, append(append(append(bigLine1, '\n'), append(bigLine2, '\n')...), append(bigLine3, '\n')...), 0o600)
	bigRepAny, err := dispatchSync(t, p, proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "cursor": nil, "limit": 50,
	})
	if err != nil {
		t.Fatalf("big replay failed: %v", err)
	}
	dumpClaudeSchemaRecord("replay", bigRepAny)
	for _, ev := range bigRepAny.(proxysdk.SessionReplayResult).Events {
		rawD, _ := proxysdk.MarshalCompactJSON(ev.Data)
		var dm map[string]any
		_ = json.Unmarshal(rawD, &dm)
		switch ev.Method {
		case proxysdk.NotifyTurnCompleted:
			if dm["stopReason"] != "completed" {
				t.Fatalf("replay stopReason must be completed, got: %s", string(rawD))
			}
		case proxysdk.NotifyContentCompleted:
			if dm["kind"] == "reasoning" {
				if _, hasFmt := dm["format"]; hasFmt {
					t.Fatalf("replay reasoning must omit format: %s", string(rawD))
				}
			}
		case proxysdk.NotifyActivityUpdated:
			pres, _ := dm["presentation"].(map[string]any)
			pb, _ := proxysdk.MarshalCompactJSON(pres["data"])
			if len(pb) > proxysdk.MaxActivityJSONBytes {
				t.Fatalf("P1-9 violation: replay presentation.data exceeds 1 MiB (%d bytes)", len(pb))
			}
		}
	}

	// 13. /clear emits stopReason=completed.
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-clear",
		"input":  []map[string]any{{"type": "text", "text": "/clear"}},
		"config": map[string]any{},
	}); err != nil {
		t.Fatalf("/clear failed: %v", err)
	}
	clearComp := waitForMethod(proxysdk.NotifyTurnCompleted)
	clearBytes, _ := json.Marshal(clearComp.params)
	if !strings.Contains(string(clearBytes), `"stopReason":"completed"`) {
		t.Fatalf("/clear must emit stopReason=completed, got: %s", string(clearBytes))
	}
}

func TestClaudeFailedInterruptFreesTurnAndStaleExitKeepsMCP(t *testing.T) {
	fakeBin := makeFakeClaudeWrapper(t)
	tmpHome := t.TempDir()
	wsDir := filepath.Join(tmpHome, "ws")
	_ = os.MkdirAll(wsDir, 0o700)

	nCh := make(chan string, 64)
	p, err := NewProxy(ProxyOptions{
		BinaryPath: fakeBin,
		DataDir:    t.TempDir(),
		Env:        append(os.Environ(), "HOME="+tmpHome, "FAKE_CLAUDE_FAIL_INTERRUPT=1"),
		Getenv: func(k string) string {
			if k == "HOME" {
				return tmpHome
			}
			return os.Getenv(k)
		},
		Emit: func(method string, params any) {
			if method == proxysdk.NotifyTurnCompleted {
				raw, _ := json.Marshal(params)
				nCh <- string(raw)
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	_, _ = dispatchSync(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "1.0.0"},
	})
	sessAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-int",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
		"hostServices": []map[string]any{{
			"id":        "gian",
			"protocol":  "mcp",
			"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:9999/mcp"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sess := sessAny.(proxysdk.SessionResult).Session

	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-hang",
		"input":  []map[string]any{{"type": "text", "text": "hang-until-interrupt"}},
		"config": map[string]any{"permission_mode": "default"},
	}); err != nil {
		t.Fatal(err)
	}
	// Interrupt control fails -> process killed, terminal completion emitted ONCE, session freed!
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-hang",
	}); err == nil {
		t.Fatalf("expected failed interrupt control to return error")
	}
	select {
	case raw := <-nCh:
		if !strings.Contains(raw, `"stopReason":"interrupted"`) {
			t.Fatalf("expected stopReason=interrupted, got: %s", raw)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for interrupted turn.completed")
	}
	// Next turn MUST succeed (not SESSION_BUSY) and its freshly written MCP config must NOT be clobbered by old process exit!
	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-after-int",
		"input":  []map[string]any{{"type": "text", "text": "check-mcp"}},
		"config": map[string]any{"permission_mode": "default"},
	}); err != nil {
		t.Fatalf("turn after failed interrupt must not be busy: %v", err)
	}
	select {
	case raw := <-nCh:
		if !strings.Contains(raw, `"stopReason":"completed"`) {
			t.Fatalf("expected next turn to complete, got: %s", raw)
		}
	case <-time.After(4 * time.Second):
		t.Fatalf("timed out waiting for t-after-int completion")
	}
}

func TestClaudeConcurrentInterruptAndEarlyExitOnceOnly(t *testing.T) {
	fakeBin := makeFakeClaudeWrapper(t)
	tmpHome := t.TempDir()
	wsDir := filepath.Join(tmpHome, "ws")
	_ = os.MkdirAll(wsDir, 0o700)

	var compMu sync.Mutex
	compCount := 0
	compCh := make(chan struct{}, 8)
	sp := NewStreamProcess(fakeBin, wsDir, append(os.Environ(), "HOME="+tmpHome, "FAKE_CLAUDE_EXIT_ON_INTERRUPT=1"), func(k string) string {
		if k == "HOME" {
			return tmpHome
		}
		return os.Getenv(k)
	}, StreamCallbacks{
		OnTurnCompleted: func(_ string) {
			compMu.Lock()
			compCount++
			compMu.Unlock()
			compCh <- struct{}{}
		},
	})
	defer func() { _ = sp.Stop() }()

	if err := sp.EnsureRunning(context.Background(), proxysdk.NewUUID(), false, "", "default", "", nil, nil, ""); err != nil {
		t.Fatalf("EnsureRunning: %v", err)
	}
	if err := sp.SendPrompt("stream-burst-interrupt"); err != nil {
		t.Fatalf("SendPrompt: %v", err)
	}
	// Race Interrupt directly against incoming stream_event bursts + early process exit!
	time.Sleep(15 * time.Millisecond)
	_ = sp.Interrupt(context.Background())

	select {
	case <-compCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("expected OnTurnCompleted on early exit during interrupt")
	}
	// Wait briefly to confirm no duplicate completion callback fires.
	time.Sleep(120 * time.Millisecond)
	compMu.Lock()
	got := compCount
	compMu.Unlock()
	if got != 1 {
		t.Fatalf("P1-I violation: expected exactly 1 OnTurnCompleted callback, got %d", got)
	}
}

// TestR8_ClaudeCatalogOmitsLegacyRole verifies R8-P1-4 across Claude:
// gian.proxy/2.1+ catalogs MUST omit the legacy `role` field on every configOption
// while keeping valid specialCatalogs references.
func TestR8_ClaudeCatalogOmitsLegacyRole(t *testing.T) {
	caps := DiscoveredCapabilities{
		Models: []ModelInfo{{
			ID:               "claude-sonnet-4-6",
			DisplayName:      "Claude Sonnet 4.6",
			SupportedEfforts: []string{"low", "medium", "high"},
			DefaultEffort:    "medium",
			IsDefault:        true,
		}},
		PermissionModes: []string{"manual", "auto"},
	}
	cat := BuildCatalog(caps, nil, nil)
	if cat.SpecialCatalogs == nil || cat.SpecialCatalogs.Model != "model" || cat.SpecialCatalogs.Thinking != "effort" || cat.SpecialCatalogs.ApprovalMode != "permission_mode" {
		t.Fatalf("R8-P1-4 violation: invalid Claude specialCatalogs: %+v", cat.SpecialCatalogs)
	}
	raw, _ := json.Marshal(cat)
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal catalog: %v", err)
	}
	for _, ro := range decoded["configOptions"].([]any) {
		om := ro.(map[string]any)
		if _, hasRole := om["role"]; hasRole {
			t.Fatalf("R8-P1-4 violation: Claude configOption %q emitted forbidden legacy role field: %v", om["id"], om)
		}
	}
}

// TestR9_InterruptWithPendingApprovalResolvesBeforeTurnCompleted reproduces Round 9 R9-P1-4:
// Interrupting Claude while a tool approval is pending MUST emit interaction.resolved
// (outcome="cancelled") strictly ONCE and strictly BEFORE turn.completed(interrupted),
// with strictly monotonic notification sequence numbers, and suppress late permission requests.
func TestR9_InterruptWithPendingApprovalResolvesBeforeTurnCompleted(t *testing.T) {
	fakeBin := makeFakeClaudeWrapper(t)
	tmpHome := t.TempDir()
	wsDir := t.TempDir()

	type recEv struct {
		method  string
		seq     int
		intID   string
		outcome string
		state   string
	}
	var mu sync.Mutex
	var events []recEv
	reqCh := make(chan string, 4)
	termCh := make(chan struct{}, 4)

	p, err := NewProxy(ProxyOptions{
		BinaryPath: fakeBin,
		DataDir:    t.TempDir(),
		Env:        append(os.Environ(), "HOME="+tmpHome),
		Getenv: func(k string) string {
			if k == "HOME" {
				return tmpHome
			}
			return os.Getenv(k)
		},
		Emit: func(method string, params any) {
			if method == proxysdk.NotifyCatalogChanged {
				// Process-scoped notification; not part of the per-stream sequence.
				return
			}
			raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
			var envl struct {
				Method string `json:"method"`
				Params struct {
					Sequence int `json:"sequence"`
					Data     struct {
						InteractionID string `json:"interactionId"`
						Outcome       string `json:"outcome"`
						State         string `json:"state"`
					} `json:"data"`
				} `json:"params"`
			}
			_ = json.Unmarshal(raw, &envl)
			mu.Lock()
			events = append(events, recEv{
				method:  method,
				seq:     envl.Params.Sequence,
				intID:   envl.Params.Data.InteractionID,
				outcome: envl.Params.Data.Outcome,
				state:   envl.Params.Data.State,
			})
			mu.Unlock()
			if method == proxysdk.NotifyInteractionRequested {
				reqCh <- envl.Params.Data.InteractionID
			}
			if method == proxysdk.NotifyTurnCompleted || method == proxysdk.NotifyTurnFailed {
				termCh <- struct{}{}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	dispatch := func(method string, params any) (any, error) {
		raw, _ := json.Marshal(params)
		var out any
		var outErr error
		_ = p.Dispatch(context.Background(), proxysdk.WireRequest{ID: "1", Method: method, Params: raw}, func(res any, err error) {
			out, outErr = res, err
		})
		return out, outErr
	}

	if _, err := dispatch(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	srAny, err := dispatch(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "cc-r9-p14",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	})
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	sess := srAny.(proxysdk.SessionResult).Session

	if _, err := dispatch(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-r9-cc",
		"input":  []map[string]any{{"type": "text", "text": "ask-tool"}},
		"config": map[string]any{},
	}); err != nil {
		t.Fatalf("turn.start: %v", err)
	}

	var intID string
	select {
	case intID = <-reqCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Claude interaction.requested")
	}

	if _, err := dispatch(proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-r9-cc",
	}); err != nil {
		t.Fatalf("turn.interrupt: %v", err)
	}

	// Late permission request on cancelled/terminal turn MUST be suppressed.
	p.mu.Lock()
	sObj := p.sessions[sess.ID]
	p.mu.Unlock()
	p.onPermissionRequest(sObj, "late-req", "Bash", "late", map[string]any{})

	select {
	case <-termCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Claude terminal turn notification")
	}

	mu.Lock()
	got := append([]recEv(nil), events...)
	mu.Unlock()

	reqIdx, resIdx, termIdx, resCount := -1, -1, -1, 0
	for i, ev := range got {
		if ev.seq != i+1 {
			t.Fatalf("R9-P1-4 violation: non-monotonic sequence at %d: got %d want %d; events=%+v", i, ev.seq, i+1, got)
		}
		switch ev.method {
		case proxysdk.NotifyInteractionRequested:
			if ev.intID == "claude-int-late-req" {
				t.Fatalf("R9-P1-4 violation: late permission request on cancelled turn was emitted: %+v", got)
			}
			if ev.intID == intID {
				reqIdx = i
			}
		case proxysdk.NotifyInteractionResolved:
			if ev.intID == intID {
				resCount++
				resIdx = i
				if ev.outcome != "cancelled" {
					t.Fatalf("R9-P1-4 violation: expected cancelled outcome, got %q", ev.outcome)
				}
			}
		case proxysdk.NotifyTurnCompleted, proxysdk.NotifyTurnFailed:
			if termIdx < 0 {
				termIdx = i
			}
		}
	}
	if reqIdx < 0 || resCount != 1 || termIdx < 0 || !(reqIdx < resIdx && resIdx < termIdx) {
		t.Fatalf("R9-P1-4 violation: expected interaction.requested -> 1x interaction.resolved(cancelled) -> turn.completed, got reqIdx=%d resIdx=%d resCount=%d termIdx=%d events=%+v",
			reqIdx, resIdx, resCount, termIdx, got)
	}
}

// TestR10_InterruptDuringRequestPublishNeverPrecedesRequest reproduces Round 10 P1-1 on Claude:
// A concurrent turn.interrupt while InteractionRequested is in flight MUST NEVER allocate
// or emit interaction.resolved before interaction.requested.
func TestR10_InterruptDuringRequestPublishNeverPrecedesRequest(t *testing.T) {
	reqEntered := make(chan struct{})
	releaseReq := make(chan struct{})
	type evRec struct {
		method string
		seq    int
		intID  string
	}
	var mu sync.Mutex
	var events []evRec

	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit: func(method string, params any) {
			raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
			var envl struct {
				Params struct {
					Sequence int `json:"sequence"`
					Data     struct {
						InteractionID string `json:"interactionId"`
					} `json:"data"`
				} `json:"params"`
			}
			_ = json.Unmarshal(raw, &envl)
			if method == proxysdk.NotifyInteractionRequested {
				close(reqEntered)
				<-releaseReq
			}
			mu.Lock()
			events = append(events, evRec{method: method, seq: envl.Params.Sequence, intID: envl.Params.Data.InteractionID})
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}

	s := &claudeSession{
		id: "cc-r10-p11", streamID: "stream-r10-p11", state: "running",
		activeTurn: &activeTurn{
			turnID: "t-1", sourceTurnID: "t-1",
			contentOpen: make(map[string]string), contentText: make(map[string]string),
			toolOpen: make(map[string]string), interactions: make(map[string]*pendingInteraction),
		},
	}
	p.mu.Lock()
	p.initialized = true
	p.sessions[s.id] = s
	p.mu.Unlock()

	p.notifier.TurnStarted(proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: "t-1", SourceTurnID: "t-1"})

	permDone := make(chan struct{})
	go func() {
		defer close(permDone)
		p.onPermissionRequest(s, "req-1", "Bash", "Run cmd", map[string]any{"command": "ls"})
	}()
	<-reqEntered

	// Interrupt concurrently while onPermissionRequest is paused inside InteractionRequested.
	intDone := make(chan struct{})
	go func() {
		defer close(intDone)
		raw, _ := json.Marshal(map[string]any{"sessionId": s.id, "streamId": s.streamID, "turnId": "t-1"})
		_, _ = p.handleTurnInterrupt(context.Background(), raw)
	}()
	// Wait until interrupt marks turn.interrupted = true.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		p.mu.Lock()
		interrupted := s.activeTurn != nil && s.activeTurn.interrupted
		p.mu.Unlock()
		if interrupted {
			break
		}
		time.Sleep(2 * time.Millisecond)
	}
	close(releaseReq)
	<-permDone
	<-intDone
	p.onTurnCompleted(s, "")

	mu.Lock()
	got := append([]evRec(nil), events...)
	mu.Unlock()

	reqIdx, resIdx, compIdx := -1, -1, -1
	for i, ev := range got {
		if ev.seq != i+1 {
			t.Fatalf("P1-1 violation: non-monotonic seq at %d: got %d want %d; events=%+v", i, ev.seq, i+1, got)
		}
		if ev.method == proxysdk.NotifyInteractionRequested {
			reqIdx = i
		}
		if ev.method == proxysdk.NotifyInteractionResolved {
			resIdx = i
		}
		if ev.method == proxysdk.NotifyTurnCompleted {
			compIdx = i
		}
	}
	if reqIdx < 0 || resIdx < 0 || compIdx < 0 || !(reqIdx < resIdx && resIdx < compIdx) {
		t.Fatalf("P1-1 violation: expected requested < resolved < completed, got req=%d res=%d comp=%d events=%+v", reqIdx, resIdx, compIdx, got)
	}
}

// TestR10_SessionCloseDuringTerminalPubDoesNotResetSequences reproduces Round 10 P1-4:
// Calling session.close while onTurnCompleted is paused emitting interaction.resolved MUST
// wait until terminal publication completes and MUST NOT reset sequence numbers back to 1.
func TestR10_SessionCloseDuringTerminalPubDoesNotResetSequences(t *testing.T) {
	resEntered := make(chan struct{})
	releaseRes := make(chan struct{})
	type evRec struct {
		method string
		seq    int
	}
	var mu sync.Mutex
	var events []evRec

	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit: func(method string, params any) {
			raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
			var envl struct {
				Params struct {
					Sequence int `json:"sequence"`
				} `json:"params"`
			}
			_ = json.Unmarshal(raw, &envl)
			mu.Lock()
			events = append(events, evRec{method: method, seq: envl.Params.Sequence})
			mu.Unlock()
			if method == proxysdk.NotifyInteractionResolved {
				close(resEntered)
				<-releaseRes
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}

	s := &claudeSession{
		id: "cc-r10-p14", streamID: "stream-r10-p14", state: "running",
		activeTurn: &activeTurn{
			turnID: "t-1", sourceTurnID: "t-1",
			contentOpen: make(map[string]string), contentText: make(map[string]string),
			toolOpen: make(map[string]string), interactions: make(map[string]*pendingInteraction),
		},
	}
	p.mu.Lock()
	p.initialized = true
	p.sessions[s.id] = s
	p.mu.Unlock()

	p.notifier.TurnStarted(proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: "t-1", SourceTurnID: "t-1"})
	p.onPermissionRequest(s, "req-close", "Bash", "Run", map[string]any{})

	compDone := make(chan struct{})
	go func() {
		defer close(compDone)
		p.onTurnCompleted(s, "")
	}()
	<-resEntered

	closeErrCh := make(chan error, 1)
	go func() {
		raw, _ := json.Marshal(map[string]any{"sessionId": s.id, "streamId": s.streamID})
		_, cerr := p.handleSessionClose(context.Background(), raw)
		closeErrCh <- cerr
	}()

	// Verify session.close does NOT return prematurely while terminal publication is paused.
	select {
	case cerr := <-closeErrCh:
		t.Fatalf("P1-4 violation: session.close returned before terminal publication finished (err=%v)", cerr)
	case <-time.After(60 * time.Millisecond):
	}

	close(releaseRes)
	<-compDone
	if cerr := <-closeErrCh; cerr != nil {
		t.Fatalf("session.close failed: %v", cerr)
	}

	mu.Lock()
	got := append([]evRec(nil), events...)
	mu.Unlock()
	if len(got) != 6 {
		t.Fatalf("P1-4 violation: expected 6 events (started, req, waiting, res, completed, idle), got %+v", got)
	}
	for i, ev := range got {
		if ev.seq != i+1 {
			t.Fatalf("P1-4 violation: sequence reset during close at index %d: got seq=%d want %d; events=%+v", i, ev.seq, i+1, got)
		}
	}
}

// TestR10_OversizedContentSegmentsWithinFrameLimit verifies P1-5 audit on Claude:
// Two 8 MiB + 1 byte text chunks MUST segment so every emitted JSON frame stays < 16 MiB.
func TestR10_OversizedContentSegmentsWithinFrameLimit(t *testing.T) {
	var mu sync.Mutex
	var maxFrame int
	var seqs []int
	var completedTotal int

	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit: func(method string, params any) {
			raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
			mu.Lock()
			if len(raw) > maxFrame {
				maxFrame = len(raw)
			}
			switch tp := params.(type) {
			case proxysdk.TurnNotificationParams:
				seqs = append(seqs, tp.Sequence)
				if method == proxysdk.NotifyContentCompleted {
					if cd, ok := tp.Data.(proxysdk.ContentCompletedData); ok {
						completedTotal += len(cd.Content)
					}
				}
			case proxysdk.SessionNotificationParams:
				seqs = append(seqs, tp.Sequence)
			}
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	s := &claudeSession{
		id: "cc-r10-p15", streamID: "stream-r10-p15", state: "running",
		activeTurn: &activeTurn{
			turnID: "t-big", sourceTurnID: "t-big",
			contentOpen: make(map[string]string), contentText: make(map[string]string),
			toolOpen: make(map[string]string), interactions: make(map[string]*pendingInteraction),
		},
	}
	chunk := strings.Repeat("a", 8*1024*1024+1)
	p.notifier.TurnStarted(proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: "t-big", SourceTurnID: "t-big"})
	p.onContentDelta(s, "msg-t-big", "text", chunk)
	p.onContentDelta(s, "msg-t-big", "text", chunk)
	p.onTurnCompleted(s, "")

	mu.Lock()
	defer mu.Unlock()
	if maxFrame >= proxysdk.MaxNDJSONLineBytes {
		t.Fatalf("P1-5 violation: emitted frame %d >= MaxNDJSONLineBytes (%d)", maxFrame, proxysdk.MaxNDJSONLineBytes)
	}
	if completedTotal != 2*len(chunk) {
		t.Fatalf("P1-5 violation: lost content across segmentation: got %d want %d", completedTotal, 2*len(chunk))
	}
	for i, sq := range seqs {
		if sq != i+1 {
			t.Fatalf("P1-5 violation: non-monotonic seqs: %v", seqs)
		}
	}
}

// TestR10_OrderedSinkHardening verifies Round 10 P2-2 on Claude's orderedStreamSink:
// late duplicates dropped, missing-seq pending gap bounded, and recovered panic un-wedged.
func TestR10_OrderedSinkHardening(t *testing.T) {
	t.Run("rejects_late_duplicate", func(t *testing.T) {
		var got []int
		sink := newOrderedStreamSink(func(_ string, params any) {
			got = append(got, params.(proxysdk.SessionNotificationParams).Sequence)
		})
		for _, sq := range []int{1, 2, 1, 2, 3} {
			sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-dup", Sequence: sq})
		}
		if !slices.Equal(got, []int{1, 2, 3}) {
			t.Fatalf("P2-2 violation: expected [1 2 3], got %v", got)
		}
	})
	t.Run("bounds_missing_seq_gap", func(t *testing.T) {
		sink := newOrderedStreamSink(func(string, any) {})
		for sq := 2; sq <= 5001; sq++ {
			sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-gap", Sequence: sq})
		}
		sink.mu.Lock()
		pendLen := len(sink.pending["st-gap"])
		isBroken := sink.broken["st-gap"]
		sink.mu.Unlock()
		if !isBroken || pendLen != 0 {
			t.Fatalf("P2-2 violation: expected broken=true and pending=0 behind missing seq 1, got broken=%v pending=%d", isBroken, pendLen)
		}
	})
	t.Run("recovers_after_dest_panic", func(t *testing.T) {
		var gotPanic []int
		var gotHealthy []int
		panicked := false
		sink := newOrderedStreamSink(func(_ string, params any) {
			p := params.(proxysdk.SessionNotificationParams)
			if p.StreamID == "st-panic" {
				if p.Sequence == 1 && !panicked {
					panicked = true
					panic("simulated dest panic")
				}
				gotPanic = append(gotPanic, p.Sequence)
				return
			}
			gotHealthy = append(gotHealthy, p.Sequence)
		})
		func() {
			defer func() { _ = recover() }()
			sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-panic", Sequence: 1})
		}()
		for sq := 2; sq <= 1001; sq++ {
			sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-panic", Sequence: sq})
		}
		// R12-P2-1: Panicked stream fails closed (broken=true, flushing=false, pending=0,
		// deliveredSeq=0) while sibling streams continue unaffected.
		sink.mu.Lock()
		isBroken := sink.broken["st-panic"]
		isFlushing := sink.flushing["st-panic"]
		pendLen := len(sink.pending["st-panic"])
		delSeq := sink.deliveredSeq["st-panic"]
		sink.mu.Unlock()
		if !isBroken || isFlushing || pendLen != 0 || delSeq != 0 || len(gotPanic) != 0 {
			t.Fatalf("R12-P2-1 violation: panicked stream state invalid: broken=%v flushing=%v pending=%d delivered=%d gotPanic=%v",
				isBroken, isFlushing, pendLen, delSeq, gotPanic)
		}
		for sq := 1; sq <= 10; sq++ {
			sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-healthy", Sequence: sq})
		}
		if len(gotHealthy) != 10 || gotHealthy[0] != 1 || gotHealthy[9] != 10 {
			t.Fatalf("P2-2 violation: sibling stream wedged after panic: got=%v", gotHealthy)
		}
	})
}

// TestR11_P1_4_SteerVsFinishTurnFailedRace reproduces Round 11 P1-4:
// Concurrent handleTurnSteer vs finishTurnFailed MUST be race-free under -race.
func TestR11_P1_4_SteerVsFinishTurnFailedRace(t *testing.T) {
	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit:    func(string, any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	p.mu.Lock()
	p.initialized = true
	p.mu.Unlock()

	const iters = 2000
	for i := 0; i < iters; i++ {
		turnID := fmt.Sprintf("t-race-%d", i)
		turn := &activeTurn{
			turnID:       turnID,
			sourceTurnID: turnID,
			contentOpen:  make(map[string]string),
			contentText:  make(map[string]string),
			toolOpen:     make(map[string]string),
			interactions: make(map[string]*pendingInteraction),
			done:         make(chan struct{}),
		}
		s := &claudeSession{
			id:         "cc-race",
			streamID:   "st-race",
			cwd:        t.TempDir(),
			state:      "running",
			activeTurn: turn,
			proc:       NewStreamProcess("/nonexistent", t.TempDir(), nil, os.Getenv, StreamCallbacks{}),
		}
		p.mu.Lock()
		p.sessions[s.id] = s
		p.mu.Unlock()

		steerRaw, _ := json.Marshal(map[string]any{
			"sessionId": s.id,
			"streamId":  s.streamID,
			"turnId":    turnID,
			"input":     []map[string]any{{"type": "text", "text": "steer-it"}},
		})
		start := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			_, _ = p.handleTurnSteer(steerRaw)
		}()
		go func() {
			defer wg.Done()
			<-start
			p.finishTurnFailed(s, turn, "boom", true)
		}()
		close(start)
		wg.Wait()
	}
}

// TestR11_P1_3_RespondWaitsForInteractionResolvedDelivery verifies Round 11 P1-3 parity on Claude:
// Blocking the sink destination on an in-flight content.delta MUST prevent handleInteractionRespond
// from returning/forwarding before interaction.resolved has actually been delivered.
func TestR11_P1_3_RespondWaitsForInteractionResolvedDelivery(t *testing.T) {
	deltaEntered := make(chan struct{})
	releaseDelta := make(chan struct{})
	var mu sync.Mutex
	var resolvedDelivered bool

	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit: func(method string, _ any) {
			if method == proxysdk.NotifyContentDelta {
				close(deltaEntered)
				<-releaseDelta
			}
			if method == proxysdk.NotifyInteractionResolved {
				mu.Lock()
				resolvedDelivered = true
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}

	turn := &activeTurn{
		turnID: "t-r11-p13", sourceTurnID: "t-r11-p13",
		contentOpen: make(map[string]string), contentText: make(map[string]string),
		toolOpen: make(map[string]string),
		interactions: map[string]*pendingInteraction{
			"int-1": {
				interactionID: "int-1", reqID: "req-1", toolName: "Bash",
				actionIDs: map[string]bool{"allow_once": true}, published: true,
			},
		},
	}
	s := &claudeSession{id: "cc-r11-p13", streamID: "st-cc-r11-p13", state: "waiting_interaction", activeTurn: turn}
	p.mu.Lock()
	p.initialized = true
	p.sessions[s.id] = s
	p.interactions["int-1"] = s
	p.mu.Unlock()

	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	p.notifier.TurnStarted(scope)
	p.notifier.InteractionRequested(scope, proxysdk.InteractionRequestedData{
		InteractionID: "int-1", Title: "Bash requires approval", Presentation: proxysdk.InteractionPresentation{Kind: "permission", Tone: "warning"},
		Inputs: []proxysdk.InteractionInput{}, Actions: []proxysdk.InteractionAction{{ID: "allow_once", Label: "Allow once", Style: "primary"}},
	})

	deltaDone := make(chan struct{})
	go func() {
		defer close(deltaDone)
		p.notifier.ContentDelta(scope, proxysdk.ContentDeltaData{ContentID: "c-1", Kind: "text", Delta: "delta"})
	}()
	<-deltaEntered

	respDone := make(chan error, 1)
	go func() {
		raw, _ := json.Marshal(map[string]any{
			"sessionId": s.id, "streamId": s.streamID, "turnId": turn.turnID,
			"interactionId": "int-1", "responseId": "resp-1", "actionId": "allow_once",
		})
		_, rerr := p.handleInteractionRespond(raw)
		respDone <- rerr
	}()

	select {
	case rerr := <-respDone:
		t.Fatalf("R11-P1-3 violation: Claude interaction.respond finished (err=%v) before interaction.resolved reached destination", rerr)
	case <-time.After(80 * time.Millisecond):
	}

	close(releaseDelta)
	<-deltaDone
	if rerr := <-respDone; rerr != nil {
		t.Fatalf("handleInteractionRespond: %v", rerr)
	}
	mu.Lock()
	ok := resolvedDelivered
	mu.Unlock()
	if !ok {
		t.Fatal("R11-P1-3 violation: interaction.resolved was not delivered before handleInteractionRespond returned")
	}
}

// TestR11_P2_1_OrderedSinkReentrantDeleteNoDeadlock reproduces Round 11 P2-1 on Claude.
func TestR11_P2_1_OrderedSinkReentrantDeleteNoDeadlock(t *testing.T) {
	var sink *orderedStreamSink
	var got []int
	sink = newOrderedStreamSink(func(_ string, params any) {
		sq := params.(proxysdk.SessionNotificationParams).Sequence
		got = append(got, sq)
		if sq == 1 {
			sink.Delete("st-reentrant")
		}
	})

	done := make(chan struct{})
	go func() {
		defer close(done)
		sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-reentrant", Sequence: 1})
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("R11-P2-1 violation: Claude reentrant orderedStreamSink.Delete deadlocked")
	}
	if !slices.Equal(got, []int{1}) {
		t.Fatalf("R11-P2-1 violation: expected [1], got %v", got)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.nextSeq) != 0 || len(sink.deliveredSeq) != 0 || len(sink.maxAcceptedSeq) != 0 ||
		len(sink.pending) != 0 || len(sink.flushing) != 0 || len(sink.broken) != 0 || len(sink.deletePending) != 0 {
		t.Fatalf("R11-P2-1 violation: Claude leaked sink maps after reentrant Delete: nextSeq=%d delivered=%d maxAcc=%d pending=%d flushing=%d broken=%d delPend=%d",
			len(sink.nextSeq), len(sink.deliveredSeq), len(sink.maxAcceptedSeq), len(sink.pending), len(sink.flushing), len(sink.broken), len(sink.deletePending))
	}
}

// TestR12_P1_1_OrderedSinkFrameLimitIncludesNewlineAndAllTypes reproduces Round 12 P1-1 on Claude:
// Exact 16777216-byte wire line (including '\n') MUST pass; 16777217 bytes on ANY notification
// type (including non-content activity/session notifications) MUST fail closed without emitting seq 2.
func TestR12_P1_1_OrderedSinkFrameLimitIncludesNewlineAndAllTypes(t *testing.T) {
	makeActivityParams := func(streamID string, seq int, titleLen int) proxysdk.TurnNotificationParams {
		return proxysdk.TurnNotificationParams{
			SessionID: "s-1", StreamID: streamID, TurnID: "t-1", SourceTurnID: "t-1",
			EventID: "e-1", Sequence: seq, EmittedAt: "2026-12-13T00:00:00Z",
			Data: proxysdk.ActivityUpdatedData{
				ActivityID: "a-1", Kind: "tool", Title: strings.Repeat("x", titleLen), Status: "running",
				Presentation: proxysdk.ActivityPresentation{Type: "tool", Data: map[string]any{}},
			},
		}
	}
	baseRaw, err := proxysdk.MarshalCompactJSON(struct {
		JSONRPC string `json:"jsonrpc"`
		Method  string `json:"method"`
		Params  any    `json:"params"`
	}{JSONRPC: proxysdk.JSONRPCVersion, Method: proxysdk.NotifyActivityUpdated, Params: makeActivityParams("st-exact", 1, 0)})
	if err != nil {
		t.Fatalf("MarshalCompactJSON: %v", err)
	}
	exactTitleLen := proxysdk.MaxNDJSONLineBytes - 1 - len(baseRaw) // +'\n' == 16777216

	t.Run("exact_16777216_passes", func(t *testing.T) {
		var got []int
		sink := newOrderedStreamSink(func(_ string, params any) {
			got = append(got, params.(proxysdk.TurnNotificationParams).Sequence)
		})
		sink.Emit(proxysdk.NotifyActivityUpdated, makeActivityParams("st-exact", 1, exactTitleLen))
		sink.Emit(proxysdk.NotifyActivityUpdated, makeActivityParams("st-exact", 2, 1))
		if !slices.Equal(got, []int{1, 2}) {
			t.Fatalf("R12-P1-1: expected exact 16777216-byte frame to pass [1 2], got %v", got)
		}
	})

	t.Run("over_16777217_fails_closed_no_gap", func(t *testing.T) {
		var got []int
		sink := newOrderedStreamSink(func(_ string, params any) {
			switch p := params.(type) {
			case proxysdk.TurnNotificationParams:
				got = append(got, p.Sequence)
			case proxysdk.SessionNotificationParams:
				got = append(got, p.Sequence)
			}
		})
		sink.Emit(proxysdk.NotifyActivityUpdated, makeActivityParams("st-over1", 1, exactTitleLen+1))
		sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-over1", Sequence: 2})
		if len(got) != 0 {
			t.Fatalf("R12-P1-1 violation: 16777217-byte non-content frame emitted or skipped to seq 2: got=%v", got)
		}
		sink.mu.Lock()
		broken := sink.broken["st-over1"]
		nextSeq := sink.nextSeq["st-over1"]
		sink.mu.Unlock()
		if !broken || nextSeq != 1 {
			t.Fatalf("R12-P1-1 violation: expected broken=true nextSeq=1, got broken=%v nextSeq=%d", broken, nextSeq)
		}
	})
}

// TestR12_P2_1_OrderedSinkPanicFailsClosedAndWakesWaitPublished reproduces Round 12 P2-1 on Claude:
// Blocking seq 1, enqueuing seq 2, calling WaitPublished, then releasing seq 1 with a recovered
// destination panic MUST NOT mark seq 1 delivered, MUST mark broken=true, MUST NOT deliver seq 2,
// and MUST wake WaitPublished and WaitDrained promptly.
func TestR12_P2_1_OrderedSinkPanicFailsClosedAndWakesWaitPublished(t *testing.T) {
	entered1 := make(chan struct{})
	release1 := make(chan struct{})
	var mu sync.Mutex
	var saw []int

	sink := newOrderedStreamSink(func(_ string, params any) {
		sq := params.(proxysdk.SessionNotificationParams).Sequence
		if sq == 1 {
			close(entered1)
			<-release1
			panic("simulated dest panic on seq 1")
		}
		mu.Lock()
		saw = append(saw, sq)
		mu.Unlock()
	})

	emit1Done := make(chan struct{})
	go func() {
		defer close(emit1Done)
		defer func() { _ = recover() }()
		sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-p21", Sequence: 1})
	}()
	<-entered1

	// Enqueue seq 2 while seq 1 is actively flushing.
	sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-p21", Sequence: 2})

	waitPubDone := make(chan struct{})
	go func() {
		defer close(waitPubDone)
		sink.WaitPublished("st-p21")
	}()
	waitDrainDone := make(chan struct{})
	go func() {
		defer close(waitDrainDone)
		sink.WaitDrained("st-p21")
	}()
	time.Sleep(25 * time.Millisecond)

	close(release1)
	<-emit1Done

	select {
	case <-waitPubDone:
	case <-time.After(2 * time.Second):
		t.Fatal("R12-P2-1 violation: Claude WaitPublished stranded after recovered destination panic")
	}
	select {
	case <-waitDrainDone:
	case <-time.After(2 * time.Second):
		t.Fatal("R12-P2-1 violation: Claude WaitDrained stranded after recovered destination panic")
	}

	sink.mu.Lock()
	delSeq := sink.deliveredSeq["st-p21"]
	broken := sink.broken["st-p21"]
	flushing := sink.flushing["st-p21"]
	pendLen := len(sink.pending["st-p21"])
	sink.mu.Unlock()
	mu.Lock()
	gotSaw := append([]int(nil), saw...)
	mu.Unlock()
	if delSeq != 0 || !broken || flushing || pendLen != 0 || len(gotSaw) != 0 {
		t.Fatalf("R12-P2-1 violation: expected deliveredSeq=0 broken=true flushing=false pending=0 saw=[], got del=%d broken=%v flushing=%v pending=%d saw=%v",
			delSeq, broken, flushing, pendLen, gotSaw)
	}
}

// TestR12_P1_2_InjectiveSegmentIDsNoCollision verifies R12-P1-2 parity on Claude segment IDs.
func TestR12_P1_2_InjectiveSegmentIDsNoCollision(t *testing.T) {
	if claudeSegmentCID("reply", 1) == claudeSegmentCID("reply:2", 0) {
		t.Fatalf("R12-P1-2 violation: Claude segment ID collision: %q", claudeSegmentCID("reply", 1))
	}
	if claudeSegmentCID("reply|2", 0) == claudeSegmentCID("reply", 1) {
		t.Fatalf("R12-P1-2 violation: Claude delimiter collision")
	}
}

// TestR13_P1_2_OversizedAskUserQuestionBoundedAndReversible reproduces Round 13 P1-2 on Claude:
// AskUserQuestion with a 9 MiB question (which previously duplicated into input ID and label,
// overflowing the 16 MiB NDJSON frame limit) MUST emit a bounded interaction.requested strictly
// below MaxNDJSONLineBytes while mapping wire input/choice IDs losslessly back to the exact
// 9 MiB native question key and native choice label.
func TestR13_P1_2_OversizedAskUserQuestionBoundedAndReversible(t *testing.T) {
	var (
		mu       sync.Mutex
		reqFrame []byte
		reqData  proxysdk.InteractionRequestedData
		gotReq   bool
	)
	p, err := NewProxy(ProxyOptions{
		Emit: func(method string, params any) {
			raw, merr := proxysdk.MarshalCompactJSON(struct {
				JSONRPC string `json:"jsonrpc"`
				Method  string `json:"method"`
				Params  any    `json:"params"`
			}{JSONRPC: proxysdk.JSONRPCVersion, Method: method, Params: params})
			if merr != nil {
				t.Errorf("MarshalCompactJSON: %v", merr)
				return
			}
			if len(raw)+1 > proxysdk.MaxNDJSONLineBytes {
				t.Errorf("R13-P1-2 violation: emitted frame %s exceeded 16 MiB (%d bytes)", method, len(raw)+1)
			}
			if method == proxysdk.NotifyInteractionRequested {
				if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
					if id, ok := tp.Data.(proxysdk.InteractionRequestedData); ok {
						mu.Lock()
						reqFrame = raw
						reqData = id
						gotReq = true
						mu.Unlock()
					}
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}

	turn := &activeTurn{
		turnID: "t-r13-p12", sourceTurnID: "t-r13-p12",
		contentOpen: make(map[string]string), contentText: make(map[string]string),
		toolOpen: make(map[string]string), interactions: make(map[string]*pendingInteraction),
	}
	s := &claudeSession{id: "cc-r13-p12", streamID: "st-cc-r13-p12", state: "running", activeTurn: turn}
	p.mu.Lock()
	p.initialized = true
	p.sessions[s.id] = s
	p.mu.Unlock()

	hugeQuestion := strings.Repeat("Q", 9*1024*1024)
	hugeOption := strings.Repeat("O", 2*1024*1024)
	p.onPermissionRequest(s, "req-huge-q", "AskUserQuestion", "Answer question", map[string]any{
		"questions": []any{
			map[string]any{
				"question": hugeQuestion,
				"header":   strings.Repeat("H", 4096),
				"options": []any{
					map[string]any{"label": hugeOption, "description": strings.Repeat("D", 4096)},
				},
			},
		},
	})

	mu.Lock()
	ok := gotReq
	frameLen := len(reqFrame) + 1
	data := reqData
	mu.Unlock()
	if !ok {
		t.Fatal("R13-P1-2 violation: expected interaction.requested to be emitted for 9 MiB AskUserQuestion")
	}
	if frameLen > proxysdk.MaxNDJSONLineBytes {
		t.Fatalf("R13-P1-2 violation: interaction.requested frame exceeded 16 MiB: %d", frameLen)
	}
	if len(data.Inputs) != 1 || len(data.Inputs[0].Choices) != 1 {
		t.Fatalf("expected 1 bounded input with 1 choice, got %+v", data.Inputs)
	}
	wireInputID := data.Inputs[0].ID
	wireChoiceVal := data.Inputs[0].Choices[0].Value
	if len(wireInputID) > 64 || len(wireChoiceVal) > 64 {
		t.Fatalf("expected compact wire IDs, got input=%q choice=%q", wireInputID, wireChoiceVal)
	}

	p.mu.Lock()
	pi := turn.interactions[data.InteractionID]
	p.mu.Unlock()
	if pi == nil {
		t.Fatalf("expected pendingInteraction for wire ID %q", data.InteractionID)
	}
	answers := flattenInteractionValues(map[string]any{wireInputID: wireChoiceVal}, pi.inputKeyMap, pi.choiceValMap)
	if answers[hugeQuestion] != hugeOption {
		t.Fatalf("R13-P1-2 violation: reversible wire->native mapping lost exact 9 MiB question/option (got len=%d)", len(answers[hugeQuestion]))
	}
}

// TestR13_P1_3_DisjointToolActivityIDsNeverCollide reproduces Round 13 P1-3 on Claude:
// Supplying 513 'L' characters followed by literal "cc-tc:h:<sha256(first)>" MUST produce
// two strictly distinct wire activity IDs and complete both independently without collision.
func TestR13_P1_3_DisjointToolActivityIDsNeverCollide(t *testing.T) {
	var (
		mu       sync.Mutex
		running  []string
		finished []string
	)
	p, err := NewProxy(ProxyOptions{
		Emit: func(method string, params any) {
			if method != proxysdk.NotifyActivityUpdated {
				return
			}
			tp, ok := params.(proxysdk.TurnNotificationParams)
			if !ok {
				return
			}
			ad, ok := tp.Data.(proxysdk.ActivityUpdatedData)
			if !ok {
				return
			}
			mu.Lock()
			switch ad.Status {
			case "running":
				running = append(running, ad.ActivityID)
			case "succeeded":
				finished = append(finished, ad.ActivityID)
			}
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	turn := &activeTurn{
		turnID: "t-r13-p13", sourceTurnID: "t-r13-p13",
		contentOpen: make(map[string]string), contentText: make(map[string]string),
		toolOpen: make(map[string]string), interactions: make(map[string]*pendingInteraction),
	}
	s := &claudeSession{id: "cc-r13-p13", streamID: "st-cc-r13-p13", state: "running", activeTurn: turn}
	p.mu.Lock()
	p.initialized = true
	p.sessions[s.id] = s
	p.mu.Unlock()

	longID := strings.Repeat("L", 513)
	sum := sha256.Sum256([]byte(longID))
	spoofID := "cc-tc:h:" + hex.EncodeToString(sum[:])

	p.onToolUse(s, longID, "Bash", map[string]any{"command": "echo 1"})
	p.onToolUse(s, spoofID, "Bash", map[string]any{"command": "echo 2"})
	p.onToolResult(s, longID, "ok1", false)
	p.onToolResult(s, spoofID, "ok2", false)

	mu.Lock()
	defer mu.Unlock()
	if len(running) != 2 || len(finished) != 2 {
		t.Fatalf("R13-P1-3 violation: expected 2 running and 2 succeeded tool updates, got running=%v finished=%v", running, finished)
	}
	if running[0] == running[1] {
		t.Fatalf("R13-P1-3 violation: tool activity IDs collided: %q", running[0])
	}
	if finished[0] != running[0] || finished[1] != running[1] {
		t.Fatalf("R13-P1-3 violation: finished IDs %v did not match running IDs %v", finished, running)
	}
}

// TestR14_P1_3_AskUserQuestionPreservesAllDecisionsAndFailsClosed reproduces Round 14 P1-3 on Claude:
// (a) 12 questions x 60 long choices MUST preserve ALL 12 questions and ALL 60 choices per question
//
//	via metadata compaction and map all 12 wire answers losslessly back to exact native keys/choices.
//
// (b) An unrepresentable interaction that cannot fit within the frame budget even at minimal metadata
//
//	floor MUST fail closed cleanly with turn.failed -> session.updated:idle and ZERO interaction.requested.
func TestR14_P1_3_AskUserQuestionPreservesAllDecisionsAndFailsClosed(t *testing.T) {
	t.Run("12_questions_60_long_choices_preserves_all", func(t *testing.T) {
		var (
			mu      sync.Mutex
			reqData proxysdk.InteractionRequestedData
			gotReq  bool
			maxLine int
		)
		p, err := NewProxy(ProxyOptions{
			Emit: func(method string, params any) {
				raw, merr := proxysdk.MarshalCompactJSON(struct {
					JSONRPC string `json:"jsonrpc"`
					Method  string `json:"method"`
					Params  any    `json:"params"`
				}{JSONRPC: proxysdk.JSONRPCVersion, Method: method, Params: params})
				if merr != nil {
					t.Errorf("MarshalCompactJSON: %v", merr)
					return
				}
				mu.Lock()
				if len(raw)+1 > maxLine {
					maxLine = len(raw) + 1
				}
				if method == proxysdk.NotifyInteractionRequested {
					if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
						if id, ok := tp.Data.(proxysdk.InteractionRequestedData); ok {
							reqData = id
							gotReq = true
						}
					}
				}
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		turn := &activeTurn{
			turnID: "t-r14-p13-ok", sourceTurnID: "t-r14-p13-ok",
			contentOpen: make(map[string]string), contentText: make(map[string]string),
			toolOpen: make(map[string]string), interactions: make(map[string]*pendingInteraction),
		}
		s := &claudeSession{id: "cc-r14-p13-ok", streamID: "st-cc-r14-p13-ok", state: "running", activeTurn: turn}
		p.mu.Lock()
		p.initialized = true
		p.sessions[s.id] = s
		p.mu.Unlock()

		questions := make([]any, 12)
		wantQ := make([]string, 12)
		wantLastOpt := make([]string, 12)
		for qi := 0; qi < 12; qi++ {
			qText := fmt.Sprintf("Question-%02d-%s", qi+1, strings.Repeat("Q", 4096))
			wantQ[qi] = qText
			opts := make([]any, 60)
			for oi := 0; oi < 60; oi++ {
				optLabel := fmt.Sprintf("Q%02d-Choice-%02d-%s", qi+1, oi+1, strings.Repeat("C", 4096))
				if oi == 59 {
					wantLastOpt[qi] = optLabel
				}
				opts[oi] = map[string]any{"label": optLabel, "description": strings.Repeat("D", 2048)}
			}
			questions[qi] = map[string]any{
				"question": qText,
				"header":   fmt.Sprintf("Header-%02d-%s", qi+1, strings.Repeat("H", 2048)),
				"options":  opts,
			}
		}

		p.onPermissionRequest(s, "req-r14-12x60", "AskUserQuestion", "Answer all 12 questions", map[string]any{
			"questions": questions,
		})

		mu.Lock()
		ok := gotReq
		data := reqData
		lineLen := maxLine
		mu.Unlock()
		if !ok {
			t.Fatal("R14-P1-3 violation: expected 12x60 AskUserQuestion to fit via lossless metadata compaction")
		}
		if lineLen > proxysdk.MaxNDJSONLineBytes {
			t.Fatalf("R14-P1-3 violation: emitted line exceeded 16 MiB (%d bytes)", lineLen)
		}
		if len(data.Inputs) != 12 {
			t.Fatalf("R14-P1-3 violation: expected ALL 12 questions preserved, got %d", len(data.Inputs))
		}
		wireVals := make(map[string]any, 12)
		for qi, inp := range data.Inputs {
			if len(inp.Choices) != 60 {
				t.Fatalf("R14-P1-3 violation: question %d expected ALL 60 choices preserved, got %d", qi+1, len(inp.Choices))
			}
			wireVals[inp.ID] = inp.Choices[59].Value
		}
		p.mu.Lock()
		pi := turn.interactions[data.InteractionID]
		p.mu.Unlock()
		if pi == nil {
			t.Fatalf("missing pendingInteraction for %q", data.InteractionID)
		}
		answers := flattenInteractionValues(wireVals, pi.inputKeyMap, pi.choiceValMap)
		if len(answers) != 12 {
			t.Fatalf("R14-P1-3 violation: expected 12 native answers, got %d", len(answers))
		}
		for qi := 0; qi < 12; qi++ {
			if answers[wantQ[qi]] != wantLastOpt[qi] {
				t.Fatalf("R14-P1-3 violation: question %d native answer mismatch", qi+1)
			}
		}
	})

	t.Run("impossible_question_set_fails_closed", func(t *testing.T) {
		var (
			mu      sync.Mutex
			methods []string
			seqs    []int
		)
		p, err := NewProxy(ProxyOptions{
			Emit: func(method string, params any) {
				mu.Lock()
				defer mu.Unlock()
				methods = append(methods, method)
				switch tp := params.(type) {
				case proxysdk.TurnNotificationParams:
					seqs = append(seqs, tp.Sequence)
				case proxysdk.SessionNotificationParams:
					seqs = append(seqs, tp.Sequence)
				}
			},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		turn := &activeTurn{
			turnID: "t-r14-p13-fail", sourceTurnID: "t-r14-p13-fail",
			contentOpen: make(map[string]string), contentText: make(map[string]string),
			toolOpen: make(map[string]string), interactions: make(map[string]*pendingInteraction),
		}
		s := &claudeSession{id: "cc-r14-p13-fail", streamID: "st-cc-r14-p13-fail", state: "running", activeTurn: turn}
		p.mu.Lock()
		p.initialized = true
		p.sessions[s.id] = s
		p.mu.Unlock()

		scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
		p.notifier.TurnStarted(scope)
		p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
			State: "running", UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		})

		// 400 questions x 100 choices = 40,000 choices > 1 MiB even at minimal label floor.
		questions := make([]any, 400)
		for qi := 0; qi < 400; qi++ {
			opts := make([]any, 100)
			for oi := 0; oi < 100; oi++ {
				opts[oi] = map[string]any{"label": fmt.Sprintf("Choice-%d-%d", qi, oi)}
			}
			questions[qi] = map[string]any{"question": fmt.Sprintf("Q-%d", qi), "options": opts}
		}
		p.onPermissionRequest(s, "req-r14-huge", "AskUserQuestion", "Impossible", map[string]any{
			"questions": questions,
		})

		mu.Lock()
		defer mu.Unlock()
		if slices.Contains(methods, proxysdk.NotifyInteractionRequested) {
			t.Fatalf("R14-P1-3 violation: unrepresentable interaction MUST NOT emit interaction.requested: %v", methods)
		}
		if !slices.Contains(methods, proxysdk.NotifyTurnFailed) || slices.Contains(methods, proxysdk.NotifyTurnCompleted) {
			t.Fatalf("R14-P1-3 violation: expected turn.failed and NO turn.completed, got %v", methods)
		}
		for i, sq := range seqs {
			if sq != i+1 {
				t.Fatalf("R14-P1-3 violation: non-monotonic seqs: %v", seqs)
			}
		}
	})
}
