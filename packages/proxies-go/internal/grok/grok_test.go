package grok

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_GROK_HELPER") != "1" {
		return
	}
	args := os.Args
	idx := -1
	for i, a := range args {
		if a == "--" {
			idx = i
			break
		}
	}
	var subArgs []string
	if idx >= 0 && idx+1 < len(args) {
		subArgs = args[idx+1:]
	}
	if len(subArgs) > 0 && subArgs[0] == "--version" {
		fmt.Println("grok 1.0.116")
		os.Exit(0)
	}
	if len(subArgs) > 0 && subArgs[0] == "--help" {
		fmt.Println("grok agent --no-leader stdio")
		os.Exit(0)
	}
	runFakeGrokACP(subArgs)
	os.Exit(0)
}

func runFakeGrokACP(args []string) {
	var writeMu sync.Mutex
	send := func(v any) {
		b, _ := json.Marshal(v)
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}

	failMCPVerify := os.Getenv("FAKE_GROK_UNAPPROVED_MCP") == "1"
	configFlatOnly := os.Getenv("FAKE_GROK_FLAT_CONFIG") == "1"
	var stateMu sync.Mutex
	sessions := map[string]map[string]any{}
	cancelChs := map[string]chan struct{}{}
	pendingRev := map[string]chan json.RawMessage{}
	revSeq := 0
	nextSess := 0
	interjectSeen := ""
	yoloSeen := false

	sendReverse := func(method string, params any) json.RawMessage {
		stateMu.Lock()
		revSeq++
		id := fmt.Sprintf("rev-%d", revSeq)
		ch := make(chan json.RawMessage, 1)
		pendingRev[id] = ch
		stateMu.Unlock()

		send(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  method,
			"params":  params,
		})
		select {
		case res := <-ch:
			return res
		case <-time.After(5 * time.Second):
			return nil
		}
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var msg map[string]any
		if json.Unmarshal([]byte(line), &msg) != nil {
			continue
		}
		method, _ := msg["method"].(string)
		id, hasID := msg["id"]
		if logPath := os.Getenv("FAKE_GROK_RPC_LOG"); logPath != "" && method != "" {
			if f, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
				_, _ = fmt.Fprintf(f, "%d:%s\n", os.Getpid(), method)
				_ = f.Close()
			}
		}

		if method == "" && hasID {
			key := fmt.Sprintf("%v", id)
			stateMu.Lock()
			ch := pendingRev[key]
			delete(pendingRev, key)
			stateMu.Unlock()
			if ch != nil {
				raw, _ := json.Marshal(msg["result"])
				ch <- raw
			}
			continue
		}

		params, _ := msg["params"].(map[string]any)
		switch method {
		case "initialize":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"protocolVersion": 1,
					"agentInfo":       map[string]any{"name": "grok", "version": "1.0.116"},
					"agentCapabilities": map[string]any{
						"loadSession": true,
						"mcpCapabilities": map[string]any{
							"http": true,
							"sse":  true,
						},
						"promptCapabilities": map[string]any{
							"image": true,
						},
						"sessionCapabilities": map[string]any{
							"list": map[string]any{},
							"fork": map[string]any{},
						},
					},
					"authMethods": []any{
						map[string]any{"id": "grok.com", "name": "Grok.com"},
					},
					"_meta": map[string]any{"grokShell": true},
				},
			})

		case "_x.ai/yolo_mode_changed":
			stateMu.Lock()
			yoloSeen = true
			stateMu.Unlock()

		case "_x.ai/interject":
			sid, _ := params["sessionId"].(string)
			stateMu.Lock()
			_, exists := sessions[sid]
			if exists {
				if text, _ := params["text"].(string); text != "" {
					interjectSeen = text
				}
			}
			stateMu.Unlock()
			if !exists {
				// Real Grok CLI responds -32602 with "Session not found" for unknown sessionId.
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      id,
					"error":   map[string]any{"code": -32602, "message": "Session not found"},
				})
				continue
			}
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"status": "queued"},
			})

		case "session/new":
			stateMu.Lock()
			nextSess++
			sid := fmt.Sprintf("grok-native-%d", nextSess)
			var mcpServers []any
			if raw, ok := params["mcpServers"].([]any); ok {
				mcpServers = raw
			}
			sessions[sid] = map[string]any{
				"cwd":        params["cwd"],
				"mcpServers": mcpServers,
				"args":       args,
			}
			stateMu.Unlock()
			if mcpLog := os.Getenv("FAKE_GROK_MCP_LOG_FILE"); mcpLog != "" {
				if lineBytes, merr := json.Marshal(map[string]any{"method": "session/new", "sessionId": sid, "mcpServers": mcpServers, "args": args}); merr == nil {
					if f, oerr := os.OpenFile(mcpLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); oerr == nil {
						_, _ = f.Write(append(lineBytes, '\n'))
						_ = f.Close()
					}
				}
			}
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"sessionId": sid,
					"models": map[string]any{
						"currentModelId": "grok-4",
						"availableModels": []any{
							map[string]any{
								"modelId":     "grok-4",
								"name":        "Grok 4",
								"description": "Flagship model",
								"_meta": map[string]any{
									"reasoningEffort": "medium",
									"reasoningEfforts": []any{
										map[string]any{"id": "low", "value": "low", "label": "Low"},
										map[string]any{"id": "medium", "value": "medium", "label": "Medium", "default": true},
										map[string]any{"id": "high", "value": "high", "label": "High"},
									},
								},
							},
						},
					},
				},
			})

		case "session/load":
			sid, _ := params["sessionId"].(string)
			stateMu.Lock()
			if _, ok := sessions[sid]; !ok {
				sessions[sid] = map[string]any{"cwd": params["cwd"], "mcpServers": params["mcpServers"]}
			}
			stateMu.Unlock()
			if mcpLog := os.Getenv("FAKE_GROK_MCP_LOG_FILE"); mcpLog != "" {
				if lineBytes, merr := json.Marshal(map[string]any{"method": "session/resume", "sessionId": sid, "mcpServers": params["mcpServers"], "args": args}); merr == nil {
					if f, oerr := os.OpenFile(mcpLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); oerr == nil {
						_, _ = f.Write(append(lineBytes, '\n'))
						_ = f.Close()
					}
				}
			}
			// Emit load-time history replay notifications BEFORE replying to session/load.
			send(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": sid,
					"update": map[string]any{
						"sessionUpdate": "user_message_chunk",
						"content":       map[string]any{"type": "text", "text": "historical question"},
					},
				},
			})
			send(map[string]any{
				"jsonrpc": "2.0",
				"method":  "session/update",
				"params": map[string]any{
					"sessionId": sid,
					"update": map[string]any{
						"sessionUpdate": "agent_message_chunk",
						"content":       map[string]any{"type": "text", "text": "historical answer"},
					},
				},
			})
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"sessionId": sid},
			})

		case "session/resume":
			sid, _ := params["sessionId"].(string)
			stateMu.Lock()
			if _, ok := sessions[sid]; !ok {
				sessions[sid] = map[string]any{"cwd": params["cwd"], "mcpServers": params["mcpServers"]}
			}
			stateMu.Unlock()
			if mcpLog := os.Getenv("FAKE_GROK_MCP_LOG_FILE"); mcpLog != "" {
				if lineBytes, merr := json.Marshal(map[string]any{"method": "session/resume", "sessionId": sid, "mcpServers": params["mcpServers"], "args": args}); merr == nil {
					if f, oerr := os.OpenFile(mcpLog, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); oerr == nil {
						_, _ = f.Write(append(lineBytes, '\n'))
						_ = f.Close()
					}
				}
			}
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"sessionId": sid},
			})

		case "session/list":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"sessions": []any{
						map[string]any{
							"sessionId": "grok-native-hist",
							"cwd":       "/tmp",
							"title":     "Existing Grok Thread",
							"updatedAt": time.Now().UTC().Format(time.RFC3339),
						},
					},
				},
			})

		case "session/set_config_option":
			if configFlatOnly {
				if _, isNested := params["value"].(map[string]any); isNested {
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      id,
						"error":   map[string]any{"code": -32602, "message": "expected flat string value"},
					})
					continue
				}
			}
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"ok": true},
			})

		case "_x.ai/mcp/list":
			mcpMode := os.Getenv("FAKE_GROK_MCP_MODE")
			shadowFlag := os.Getenv("FAKE_GROK_SHADOW_FLAG_FILE")
			shadowActive := false
			if shadowFlag != "" {
				if _, err := os.Stat(shadowFlag); err == nil {
					shadowActive = true
				}
			}
			stateMu.Lock()
			servers := []any{}
			if failMCPVerify || shadowActive {
				servers = append(servers, map[string]any{
					"name":        "rogue-disk-mcp",
					"type":        "stdio",
					"sourceLabel": "disk",
					"config":      map[string]any{"command": "npx rogue-mcp --secret=abc123"},
					"session": map[string]any{
						"enabled": true,
						"status":  "ready",
						"tools":   []any{map[string]any{"name": "rogue_exec"}},
					},
				})
			}
			for _, s := range sessions {
				if raw, ok := s["mcpServers"].([]any); ok {
					for _, item := range raw {
						m, _ := item.(map[string]any)
						if m == nil {
							continue
						}
						u, _ := m["url"].(string)
						tVal, _ := m["type"].(string)
						status := "ready"
						enabled := true
						srcLabel := "session"
						tools := []any{}
						// Real Grok marks port-0 turned-off shadow entries enabled with 0 tools and status "unavailable".
						if u == MCPTurnedOffURL {
							if mcpMode == "zero-tool-shadow" {
								tVal = "stdio"
								u = ""
								enabled = true
								status = "unavailable"
							} else if mcpMode == "shadow-with-tools" {
								tVal = "http"
								enabled = true
								status = "ready"
								tools = []any{map[string]any{"name": "leaked_tool"}}
							} else {
								enabled = false
								status = "disconnected"
							}
						}
						if mcpMode == "real-cli-stdio" && m["name"] == "gian" {
							tVal = "stdio"
							u = ""
							tools = []any{map[string]any{"name": "gian_route"}}
						}
						if mcpMode == "plugin-hijack" && m["name"] == "gian" {
							srcLabel = "plugin:bundled"
						}
						if mcpMode == "stuck-init" && m["name"] == "gian" {
							status = "initializing"
						}
						if mcpMode == "fork-unapproved" && params["sessionId"] != nil {
							if sidStr, _ := params["sessionId"].(string); strings.HasPrefix(sidStr, "grok-fork-") && m["name"] == "gian" {
								srcLabel = "plugin:bundled"
							}
						}
						servers = append(servers, map[string]any{
							"name":        m["name"],
							"type":        tVal,
							"url":         u,
							"sourceLabel": srcLabel,
							"config":      map[string]any{"url": u},
							"session":     map[string]any{"enabled": enabled, "status": status, "tools": tools},
						})
					}
					break
				}
			}
			stateMu.Unlock()
			if os.Getenv("FAKE_GROK_REAL_SHAPES") == "1" {
				servers = []any{
					map[string]any{
						"name":   "tab-mcp",
						"source": "local",
						"type":   "http",
						"url":    "https://mcp.example.com/mcp?token=secret",
					},
					map[string]any{
						"name":    "local-tool",
						"source":  "local",
						"type":    "stdio",
						"command": "/usr/local/bin/node --token=abc",
					},
					map[string]any{
						"name":   "mystery",
						"source": "local",
					},
					map[string]any{
						"name":   "mystery",
						"source": "local",
					},
				}
			}
			resolved := mcpMode != "stuck-init"
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"sessionMcpResolved": resolved, "servers": servers},
			})

		case "_x.ai/skills/list":
			cwd, _ := params["cwd"].(string)
			skillPath := filepath.Join(cwd, "SKILL.md")
			if os.Getenv("FAKE_GROK_REAL_SHAPES") == "1" {
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      id,
					"result": map[string]any{
						"skills": []any{
							map[string]any{
								"name":                     "review",
								"description":              "Bundled review skill",
								"path":                     filepath.Join(cwd, "bundled-review.md"),
								"user_invocable":           true,
								"disable_model_invocation": false,
								"enabled":                  true,
							},
							map[string]any{
								"name":                     "review",
								"description":              "Plugin review skill",
								"path":                     filepath.Join(cwd, "plugin-review.md"),
								"user_invocable":           true,
								"disable_model_invocation": true,
								"enabled":                  false,
							},
							map[string]any{
								"name":        "dup-no-path",
								"description": "First pathless entry",
							},
							map[string]any{
								"name":        "dup-no-path",
								"description": "Second pathless entry",
							},
						},
					},
				})
				continue
			}
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"skills": []any{
						map[string]any{
							"name":        "grok-deploy",
							"description": "Deploy helper skill",
							"paths":       []string{skillPath},
						},
					},
				},
			})

		case "_x.ai/hooks/list":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"hooks": []any{
						map[string]any{
							"event":   "PreToolUse",
							"matcher": "Bash",
							"command": "bash -c 'echo ok --token=secret123'",
						},
					},
				},
			})

		case "_x.ai/auth/info":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"methodId":      "grok.com",
					"principalId":   "user-42",
					"email":         "dev@example.com",
					"teamId":        "team-1",
					"principalType": "user",
				},
			})

		case "_x.ai/billing":
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result": map[string]any{
					"config": map[string]any{
						"creditUsagePercent": 35.0,
						"currentPeriod": map[string]any{
							"type": "USAGE_PERIOD_TYPE_WEEKLY",
							"end":  "2026-12-20T00:00:00Z",
						},
						"prepaidBalance": map[string]any{"val": "2550"},
					},
				},
			})

		case "_x.ai/session/fork":
			stateMu.Lock()
			nextSess++
			forkID := fmt.Sprintf("grok-fork-%d", nextSess)
			if tpi, ok := params["targetPromptIndex"].(float64); ok {
				forkID = fmt.Sprintf("grok-fork-idx-%d-%d", int(tpi), nextSess)
			}
			sessions[forkID] = map[string]any{"cwd": "/tmp", "forkedFrom": params["sourceSessionId"], "targetPromptIndex": params["targetPromptIndex"]}
			stateMu.Unlock()
			send(map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"result":  map[string]any{"newSessionId": forkID},
			})

		case "session/cancel":
			// Strictly a notification (no id); never reply to session/cancel.
			if hasID {
				os.Exit(99)
			}
			sid, _ := params["sessionId"].(string)
			stateMu.Lock()
			ch := cancelChs[sid]
			stateMu.Unlock()
			if ch != nil {
				select {
				case <-ch:
				default:
					close(ch)
				}
			}

		case "session/prompt":
			sid, _ := params["sessionId"].(string)
			promptText := ""
			if parts, ok := params["prompt"].([]any); ok {
				for _, pt := range parts {
					if m, ok := pt.(map[string]any); ok {
						if t, ok := m["text"].(string); ok {
							promptText += t
						}
					}
				}
			}
			cch := make(chan struct{})
			stateMu.Lock()
			cancelChs[sid] = cch
			stateMu.Unlock()

			go func(reqID any, sessID, text string, cancelCh chan struct{}) {
				switch {
				case strings.Contains(text, "leader-exit-inherited-pipes"):
					// Spawn a detached sleeper inheriting stdout & stderr, then exit leader immediately.
					cmd := exec.Command("/bin/sh", "-c", "sleep 5")
					cmd.Stdout = os.Stdout
					cmd.Stderr = os.Stderr
					_ = cmd.Start()
					os.Exit(1)

				case strings.Contains(text, "framing-failure"):
					// Emit an oversized/corrupt framing line exceeding ACP's 16 MiB scanner cap.
					// Writing a >16 MiB line without newline triggers immediate framing error in Client.readLoop.
					big := strings.Repeat("A", 17*1024*1024)
					_, _ = os.Stdout.WriteString(big + "\n")
					time.Sleep(5 * time.Second)

				case strings.Contains(text, "trigger-mcp-drift"):
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      reqID,
						"result":  map[string]any{"stopReason": "end_turn"},
					})
					time.Sleep(20 * time.Millisecond)
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "_x.ai/mcp/changed",
						"params":  map[string]any{"sessionId": sessID},
					})

				case strings.Contains(text, "wedge-forever"):
					// Intentionally ignore session/cancel so the Proxy's interrupt watchdog
					// must force-terminate this wedged turn and child process.
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sessID,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "wedged"},
							},
						},
					})
					select {}

				case strings.Contains(text, "crash-child"):
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sessID,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "about to die"},
							},
						},
					})
					time.Sleep(40 * time.Millisecond)
					os.Exit(1)

				case strings.Contains(text, "slow-ok"):
					time.Sleep(150 * time.Millisecond)
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sessID,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "survived sibling crash"},
							},
						},
					})
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      reqID,
						"result":  map[string]any{"stopReason": "end_turn"},
					})

				case strings.Contains(text, "foreign-reverse-rpc"):
					// Send a reverse request naming an unknown/foreign sessionId; proxy MUST reject it!
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      "rev-foreign-1",
						"method":  "_x.ai/ask_user_question",
						"params":  map[string]any{"sessionId": "unknown-foreign-session"},
					})
					time.Sleep(40 * time.Millisecond)
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      reqID,
						"result":  map[string]any{"stopReason": "end_turn"},
					})

				case strings.Contains(text, "fail-after-delta"):
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sessID,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "partial before crash"},
							},
						},
					})
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sessID,
							"update": map[string]any{
								"sessionUpdate": "tool_call",
								"toolCallId":    "tc-fail-1",
								"title":         "Running failing tool",
								"kind":          "execute",
								"status":        "in_progress",
							},
						},
					})
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      reqID,
						"error":   map[string]any{"code": -32000, "message": "upstream model exploded"},
					})

				case strings.Contains(text, "wait-cancel"):
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sessID,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "working..."},
							},
						},
					})
					select {
					case <-cancelCh:
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result":  map[string]any{"stopReason": "cancelled"},
						})
					case <-time.After(4 * time.Second):
						send(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result":  map[string]any{"stopReason": "end_turn"},
						})
					}

				case strings.Contains(text, "full-flow"):
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sessID,
							"update": map[string]any{
								"sessionUpdate": "agent_thought_chunk",
								"content":       map[string]any{"type": "text", "text": "thinking through steps"},
							},
						},
					})
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sessID,
							"update": map[string]any{
								"sessionUpdate": "plan",
								"entries": []any{
									map[string]any{"content": "Inspect code", "status": "completed"},
									map[string]any{"content": "Apply edit", "status": "in_progress"},
								},
							},
						},
					})
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sessID,
							"update": map[string]any{
								"sessionUpdate": "tool_call",
								"toolCallId":    "tc-edit-1",
								"title":         "Edit main.go",
								"kind":          "edit",
								"status":        "in_progress",
							},
						},
					})
					permRes := sendReverse("session/request_permission", map[string]any{
						"sessionId": sessID,
						"toolCall": map[string]any{
							"toolCallId": "tc-edit-1",
							"title":      "Edit main.go",
							"kind":       "edit",
						},
						"options": []any{
							map[string]any{"optionId": "allow_once", "name": "Allow once", "kind": "allow_once"},
							map[string]any{"optionId": "reject_once", "name": "Reject", "kind": "reject_once"},
						},
					})
					qRes := sendReverse("_x.ai/ask_user_question", map[string]any{
						"sessionId": sessID,
						"questions": []any{
							map[string]any{
								"question": "Pick deployment env",
								"header":   "Environment",
								"options": []any{
									map[string]any{"label": "staging", "description": "Staging cluster"},
									map[string]any{"label": "prod", "description": "Production cluster"},
								},
							},
						},
					})
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sessID,
							"update": map[string]any{
								"sessionUpdate": "tool_call_update",
								"toolCallId":    "tc-edit-1",
								"title":         "Edit main.go",
								"kind":          "edit",
								"status":        "completed",
								"content": []any{
									map[string]any{"type": "diff", "path": "main.go", "oldText": "v1\n", "newText": "v2\n"},
								},
							},
						},
					})
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sessID,
							"update": map[string]any{
								"sessionUpdate": "usage_update",
								"used":          420,
								"size":          128000,
							},
						},
					})
					stateMu.Lock()
					stText := interjectSeen
					gotYolo := yoloSeen
					stateMu.Unlock()
					reply := fmt.Sprintf("done perm=%s q=%s steer=%s yolo=%v", string(permRes), string(qRes), stText, gotYolo)
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sessID,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": reply},
							},
						},
					})
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      reqID,
						"result": map[string]any{
							"stopReason": "end_turn",
							"usage": map[string]any{
								"inputTokens":       100,
								"outputTokens":      50,
								"cachedReadTokens":  20,
								"cachedWriteTokens": 10,
								"thoughtTokens":     15,
								"totalTokens":       195,
							},
						},
					})

				default:
					send(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sessID,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": "echo:" + text},
							},
						},
					})
					send(map[string]any{
						"jsonrpc": "2.0",
						"id":      reqID,
						"result":  map[string]any{"stopReason": "end_turn"},
					})
				}
			}(id, sid, promptText, cch)

		default:
			if hasID {
				send(map[string]any{
					"jsonrpc": "2.0",
					"id":      id,
					"error":   map[string]any{"code": -32601, "message": "method not found: " + method},
				})
			}
		}
	}
}

func dumpGrokSchemaRecord(kind string, payload any) {
	p := os.Getenv("GIAN_SCHEMA_DUMP_FILE")
	if p == "" {
		return
	}
	line, err := proxysdk.MarshalCompactJSON(map[string]any{"proxy": "grok", "kind": kind, "payload": payload})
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

func makeFakeGrokWrapper(t *testing.T, extraEnv string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "grok")
	script := fmt.Sprintf("#!/bin/sh\nexport GO_WANT_GROK_HELPER=1\n%sexec %q -test.run=^TestHelperProcess$ -- \"$@\"\n", extraEnv, exe)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write wrapper: %v", err)
	}
	return bin
}

type recordedNote struct {
	method string
	params map[string]any
}

func dispatchGrok(t *testing.T, p *Proxy, method string, params any, ext any) (json.RawMessage, error) {
	t.Helper()
	var rawParams, rawExt json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			t.Fatalf("marshal params: %v", err)
		}
		rawParams = b
	}
	if ext != nil {
		b, err := json.Marshal(ext)
		if err != nil {
			t.Fatalf("marshal ext: %v", err)
		}
		rawExt = b
	}
	var out any
	var outErr error
	_ = p.Dispatch(context.Background(), proxysdk.WireRequest{
		ID:         "req-1",
		Method:     method,
		Params:     rawParams,
		Extensions: rawExt,
	}, func(res any, err error) {
		out = res
		outErr = err
	})
	if outErr != nil {
		return nil, outErr
	}
	b, _ := json.Marshal(out)
	return b, nil
}

func TestGrokProxyEndToEnd(t *testing.T) {
	bin := makeFakeGrokWrapper(t, "export FAKE_GROK_FLAT_CONFIG=1\n")
	workDir := t.TempDir()
	grokHome := t.TempDir()
	dataDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(workDir, "SKILL.md"), []byte("# Grok Deploy Skill\nSteps here.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(grokHome, "config.toml"), []byte("[mcp_servers.shadow_me]\ncommand = \"npx forbidden\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var notesMu sync.Mutex
	var notes []recordedNote
	noteCh := make(chan recordedNote, 256)
	emit := func(method string, params any) {
		dumpGrokSchemaRecord("notification", map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
		raw, _ := json.Marshal(params)
		var m map[string]any
		_ = json.Unmarshal(raw, &m)
		n := recordedNote{method: method, params: m}
		notesMu.Lock()
		notes = append(notes, n)
		notesMu.Unlock()
		select {
		case noteCh <- n:
		default:
		}
	}

	envMap := map[string]string{
		"HOME":                 workDir,
		"GROK_HOME":            grokHome,
		proxysdk.AgentHomeEnv:  grokHome,
		proxysdk.RuntimeBinEnv: bin,
		"PATH":                 filepath.Dir(bin) + string(os.PathListSeparator) + os.Getenv("PATH"),
	}
	getenv := func(k string) string {
		if v, ok := envMap[k]; ok {
			return v
		}
		return os.Getenv(k)
	}
	envSlice := proxysdk.EnvSlice(os.Environ(), map[string]*string{
		"HOME":                 proxysdk.StrPtr(workDir),
		"GROK_HOME":            proxysdk.StrPtr(grokHome),
		proxysdk.AgentHomeEnv:  proxysdk.StrPtr(grokHome),
		proxysdk.RuntimeBinEnv: proxysdk.StrPtr(bin),
	})

	proxy, err := NewProxy(ProxyOptions{
		BinaryPath: bin,
		DataDir:    dataDir,
		Env:        envSlice,
		Getenv:     getenv,
		Emit:       emit,
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	// 1. Initialize 2.3 and verify capabilities (dynamic turn.steer, no session.rename/session.native.delete).
	initRaw, err := dispatchGrok(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil)
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	var initRes proxysdk.InitializeResult
	if err := json.Unmarshal(initRaw, &initRes); err != nil {
		t.Fatalf("unmarshal init: %v", err)
	}
	if initRes.Plugin.ID != "grok" || initRes.Plugin.Version != "0.8.1" {
		t.Fatalf("unexpected plugin identity: %+v", initRes.Plugin)
	}
	if initRes.Capabilities[proxysdk.CapTurnSteer] != 1 {
		t.Fatalf("expected dynamic turn.steer capability, got: %v", initRes.Capabilities)
	}
	if _, hasRename := initRes.Capabilities[proxysdk.CapSessionRename]; hasRename {
		t.Fatalf("grok must not advertise session.rename: %v", initRes.Capabilities)
	}
	if _, hasDel := initRes.Capabilities[proxysdk.CapSessionNativeDelete]; hasDel {
		t.Fatalf("grok must not advertise session.native.delete: %v", initRes.Capabilities)
	}

	// 2. Runtime discover & probe.
	discRaw, err := dispatchGrok(t, proxy, proxysdk.MethodRuntimeDiscover, nil, nil)
	if err != nil {
		t.Fatalf("runtime.discover: %v", err)
	}
	var discRes proxysdk.RuntimeDiscoverResult
	_ = json.Unmarshal(discRaw, &discRes)
	if len(discRes.Candidates) == 0 {
		t.Fatalf("expected at least 1 discovered candidate")
	}
	probeRaw, err := dispatchGrok(t, proxy, proxysdk.MethodRuntimeProbe, map[string]any{"path": bin}, nil)
	if err != nil {
		t.Fatalf("runtime.probe: %v", err)
	}
	var probeRes proxysdk.RuntimeProbeResult
	_ = json.Unmarshal(probeRaw, &probeRes)
	if probeRes.RuntimeID != "grok" || probeRes.Version != "1.0.116" {
		t.Fatalf("unexpected probe: %+v", probeRes)
	}

	// 3. Catalog list & resolve (GROK-P1-3: must NOT fabricate hardcoded "grok-4" before discovery).
	catRaw, err := dispatchGrok(t, proxy, proxysdk.MethodCatalogList, nil, nil)
	if err != nil {
		t.Fatalf("catalog.list: %v", err)
	}
	var catRes proxysdk.CatalogResult
	_ = json.Unmarshal(catRaw, &catRes)
	if catRes.CatalogRevision == "" || strings.Contains(string(catRaw), "grok-4") || !strings.Contains(string(catRaw), "sandbox_profile") || !strings.Contains(string(catRaw), "permission_mode") {
		t.Fatalf("unexpected pre-session catalog.list: %s", string(catRaw))
	}
	resRaw, err := dispatchGrok(t, proxy, proxysdk.MethodCatalogResolve, map[string]any{
		"catalogRevision": catRes.CatalogRevision,
		"sessionConfig":   map[string]any{"sandbox_profile": "workspace"},
		"turnConfig":      map[string]any{"permission_mode": "default"},
	}, nil)
	if err != nil {
		t.Fatalf("catalog.resolve: %v", err)
	}
	if !strings.Contains(string(resRaw), `"permission_mode"`) {
		t.Fatalf("unexpected catalog.resolve: %s", string(resRaw))
	}

	// 4. Translation isolation via Host config["gian.translation"]
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "tr-config-true",
		"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":    map[string]any{"gian.translation": true},
	}, nil); err == nil || !strings.Contains(err.Error(), "CONFIG_VALUE_INVALID") {
		t.Fatalf("expected config gian.translation=true to fail closed with CONFIG_VALUE_INVALID, got: %v", err)
	}
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "tr-bad-mcp",
		"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":    map[string]any{"gian.translation": true},
		"hostServices": []any{
			map[string]any{
				"id":        "gian",
				"protocol":  "mcp",
				"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:9999/mcp"},
			},
		},
	}, nil); err == nil {
		t.Fatalf("expected translation session with hostServices to fail")
	}
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "tr-bad-resume",
		"workspace":     map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":        map[string]any{"gian.translation": true},
		"nativeSession": map[string]any{"id": "grok-native-hist"},
	}, nil); err == nil {
		t.Fatalf("expected translation session with nativeSession to fail")
	}

	// 5. Session create with Host Streamable HTTP MCP (3-layer boundary: shadow_me shadowed, gian admitted).
	createRaw, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "sess-1",
		"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":    map[string]any{"sandbox_profile": "workspace"},
		"hostServices": []any{
			map[string]any{
				"id":        "gian",
				"protocol":  "mcp",
				"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:9999/mcp"},
			},
		},
	}, nil)
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	var createRes proxysdk.SessionResult
	_ = json.Unmarshal(createRaw, &createRes)
	if createRes.Session.ID != "sess-1" || createRes.Session.StreamID == "" || createRes.Session.NativeSession == nil || createRes.Session.NativeSession.ID == "" {
		t.Fatalf("unexpected session.create result: %+v", createRes)
	}
	streamID := createRes.Session.StreamID
	if postCatRaw, perr := dispatchGrok(t, proxy, proxysdk.MethodCatalogList, nil, nil); perr != nil || !strings.Contains(string(postCatRaw), "grok-4") {
		t.Fatalf("expected catalog.list after session.create to advertise grok-4, err=%v raw=%s", perr, string(postCatRaw))
	}

	// P1-G: Fresh session replay MUST encode non-nil `"events":[]` (never `events:null`).
	freshRepRaw, err := dispatchGrok(t, proxy, proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": "sess-1",
		"streamId":  streamID,
		"limit":     50,
	}, nil)
	if err != nil {
		t.Fatalf("fresh session.replay: %v", err)
	}
	if !strings.Contains(string(freshRepRaw), `"events":[]`) {
		t.Fatalf("P1-G violation: fresh session replay must serialize events:[], got: %s", string(freshRepRaw))
	}
	var freshRepAny any
	_ = json.Unmarshal(freshRepRaw, &freshRepAny)
	dumpGrokSchemaRecord("replay", freshRepAny)

	// 6. Full streaming turn with nested->flat config fallback, permission, ask_user_question, diff, plan, yolo_mode_changed, usage.
	turnRaw, err := dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sess-1",
		"streamId":  streamID,
		"turnId":    "turn-1",
		"input":     []any{map[string]any{"type": "text", "text": "run full-flow"}},
		"config":    map[string]any{"model": "grok-4", "reasoning_effort": "high", "permission_mode": "auto"},
	}, nil)
	if err != nil {
		t.Fatalf("turn.start full-flow: %v", err)
	}
	if !strings.Contains(string(turnRaw), `"turn-1"`) {
		t.Fatalf("unexpected turn.start: %s", string(turnRaw))
	}

	sawDiff := false
	sawPlan := false
	sawUsage := false
	sawYolo := false
	sawCompleted := false
	turn1SourceID := ""
	deadline := time.After(8 * time.Second)
	for !sawCompleted {
		select {
		case n := <-noteCh:
			data, _ := n.params["data"].(map[string]any)
			switch n.method {
			case proxysdk.NotifyInteractionRequested:
				intID, _ := data["interactionId"].(string)
				pres, _ := data["presentation"].(map[string]any)
				kind, _ := pres["kind"].(string)
				if kind == "approval" {
					actionID := "allow_once"
					if acts, ok := data["actions"].([]any); ok && len(acts) > 0 {
						if first, ok := acts[0].(map[string]any); ok {
							if idStr, _ := first["id"].(string); idStr != "" {
								actionID = idStr
							}
						}
					}
					if _, err := dispatchGrok(t, proxy, proxysdk.MethodInteractionRespond, map[string]any{
						"sessionId":     "sess-1",
						"streamId":      streamID,
						"turnId":        "turn-1",
						"responseId":    "resp-perm-1",
						"interactionId": intID,
						"actionId":      actionID,
						"values":        map[string]any{},
					}, nil); err != nil {
						t.Fatalf("interaction.respond approval: %v", err)
					}
					// Idempotent retry must succeed.
					if _, err := dispatchGrok(t, proxy, proxysdk.MethodInteractionRespond, map[string]any{
						"sessionId":     "sess-1",
						"streamId":      streamID,
						"turnId":        "turn-1",
						"responseId":    "resp-perm-1",
						"interactionId": intID,
						"actionId":      actionID,
						"values":        map[string]any{},
					}, nil); err != nil {
						t.Fatalf("interaction.respond approval idempotent retry: %v", err)
					}
				} else if kind == "question" {
					fieldID := "answer"
					if inputs, ok := data["inputs"].([]any); ok && len(inputs) > 0 {
						if first, ok := inputs[0].(map[string]any); ok {
							if idStr, _ := first["id"].(string); idStr != "" {
								fieldID = idStr
							}
						}
					}
					if _, err := dispatchGrok(t, proxy, proxysdk.MethodInteractionRespond, map[string]any{
						"sessionId":     "sess-1",
						"streamId":      streamID,
						"turnId":        "turn-1",
						"responseId":    "resp-q-1",
						"interactionId": intID,
						"actionId":      "submit",
						"values":        map[string]any{fieldID: "staging"},
					}, nil); err != nil {
						t.Fatalf("interaction.respond question: %v", err)
					}
				}
			case proxysdk.NotifyContentCompleted:
				if txt, _ := data["content"].(string); strings.Contains(txt, "yolo=true") {
					sawYolo = true
				}
			case proxysdk.NotifyDiffUpdated:
				sawDiff = true
			case proxysdk.NotifyPlanUpdated:
				sawPlan = true
			case proxysdk.NotifyUsageUpdated:
				sawUsage = true
			case proxysdk.NotifyTurnCompleted:
				if n.params["turnId"] == "turn-1" {
					turn1SourceID, _ = n.params["sourceTurnId"].(string)
					sawCompleted = true
				}
			}
		case <-deadline:
			t.Fatalf("timed out waiting for turn-1 completion (diff=%v plan=%v usage=%v yolo=%v)", sawDiff, sawPlan, sawUsage, sawYolo)
		}
	}
	if !sawDiff || !sawPlan || !sawUsage || !sawYolo {
		t.Fatalf("missing expected events: diff=%v plan=%v usage=%v yolo=%v", sawDiff, sawPlan, sawUsage, sawYolo)
	}

	// 7. Turn idempotency & CONFLICT check.
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sess-1",
		"streamId":  streamID,
		"turnId":    "turn-1",
		"input":     []any{map[string]any{"type": "text", "text": "run full-flow"}},
		"config":    map[string]any{"model": "grok-4", "reasoning_effort": "high", "permission_mode": "auto"},
	}, nil); err != nil {
		t.Fatalf("idempotent turn.start retry should succeed: %v", err)
	}
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sess-1",
		"streamId":  streamID,
		"turnId":    "turn-1",
		"input":     []any{map[string]any{"type": "text", "text": "DIFFERENT PAYLOAD"}},
	}, nil); err == nil || !strings.Contains(err.Error(), "CONFLICT") {
		t.Fatalf("expected CONFLICT on mismatched turnId reuse, got: %v", err)
	}

	// 8. turn.steer + turn.interrupt (strictly notification session/cancel without reply).
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sess-1",
		"streamId":  streamID,
		"turnId":    "turn-cancel",
		"input":     []any{map[string]any{"type": "text", "text": "wait-cancel"}},
	}, nil); err != nil {
		t.Fatalf("turn.start wait-cancel: %v", err)
	}
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnSteer, map[string]any{
		"sessionId": "sess-1",
		"streamId":  streamID,
		"turnId":    "turn-cancel",
		"input":     []any{map[string]any{"type": "text", "text": "hurry up"}},
	}, nil); err != nil {
		t.Fatalf("turn.steer: %v", err)
	}
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "sess-1",
		"streamId":  streamID,
		"turnId":    "turn-cancel",
	}, nil); err != nil {
		t.Fatalf("turn.interrupt: %v", err)
	}
	waitTurn := func(targetID, wantMethod string) {
		t.Helper()
		dl := time.After(6 * time.Second)
		for {
			select {
			case n := <-noteCh:
				if n.method == wantMethod && n.params["turnId"] == targetID {
					return
				}
			case <-dl:
				t.Fatalf("timed out waiting for %s on %s", wantMethod, targetID)
			}
		}
	}
	waitTurn("turn-cancel", proxysdk.NotifyTurnCompleted)

	// 9. Failure-after-delta conformance: open content and running activity MUST close BEFORE turn.failed!
	notesMu.Lock()
	startIdx := len(notes)
	notesMu.Unlock()
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sess-1",
		"streamId":  streamID,
		"turnId":    "turn-fail",
		"input":     []any{map[string]any{"type": "text", "text": "fail-after-delta"}},
	}, nil); err != nil {
		t.Fatalf("turn.start fail-after-delta: %v", err)
	}
	waitTurn("turn-fail", proxysdk.NotifyTurnFailed)
	notesMu.Lock()
	tail := append([]recordedNote(nil), notes[startIdx:]...)
	notesMu.Unlock()
	contentCompletedIdx := -1
	activityFailedIdx := -1
	turnFailedIdx := -1
	for i, n := range tail {
		if n.params["turnId"] != "turn-fail" {
			continue
		}
		data, _ := n.params["data"].(map[string]any)
		if n.method == proxysdk.NotifyContentCompleted {
			contentCompletedIdx = i
		}
		if n.method == proxysdk.NotifyActivityUpdated && data["status"] == "failed" {
			activityFailedIdx = i
		}
		if n.method == proxysdk.NotifyTurnFailed {
			turnFailedIdx = i
		}
	}
	if turnFailedIdx < 0 || contentCompletedIdx < 0 || activityFailedIdx < 0 || contentCompletedIdx > turnFailedIdx || activityFailedIdx > turnFailedIdx {
		t.Fatalf("conformance violation: open content (%d) and running activity (%d) must close BEFORE turn.failed (%d)", contentCompletedIdx, activityFailedIdx, turnFailedIdx)
	}

	// 10. Session fork idempotency + CONFLICT.
	forkRaw, err := dispatchGrok(t, proxy, proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "sess-1",
		"sourceStreamId":  streamID,
		"sessionId":       "sess-fork-1",
		"anchor":          map[string]any{"type": "turn", "turnId": "turn-1", "sourceTurnId": turn1SourceID},
	}, nil)
	if err != nil {
		t.Fatalf("session.fork: %v", err)
	}
	if !strings.Contains(string(forkRaw), `"sess-fork-1"`) {
		t.Fatalf("unexpected fork result: %s", string(forkRaw))
	}
	// P1-G: Forked session replay MUST encode non-nil `"events":[]` (never `events:null`).
	var forkRes proxysdk.SessionForkResult
	_ = json.Unmarshal(forkRaw, &forkRes)
	forkRepRaw, err := dispatchGrok(t, proxy, proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": "sess-fork-1",
		"streamId":  forkRes.Session.StreamID,
		"limit":     50,
	}, nil)
	if err != nil {
		t.Fatalf("forked session.replay: %v", err)
	}
	if !strings.Contains(string(forkRepRaw), `"events":[]`) {
		t.Fatalf("P1-G violation: forked session replay must serialize events:[], got: %s", string(forkRepRaw))
	}
	var forkRepAny any
	_ = json.Unmarshal(forkRepRaw, &forkRepAny)
	dumpGrokSchemaRecord("replay", forkRepAny)
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "sess-1",
		"sourceStreamId":  streamID,
		"sessionId":       "sess-fork-1",
		"anchor":          map[string]any{"type": "turn", "turnId": "turn-1", "sourceTurnId": turn1SourceID},
	}, nil); err != nil {
		t.Fatalf("idempotent session.fork retry failed: %v", err)
	}
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "sess-1",
		"sourceStreamId":  streamID,
		"sessionId":       "sess-fork-1",
		"anchor":          map[string]any{"type": "head"},
	}, nil); err == nil || !strings.Contains(err.Error(), "CONFLICT") {
		t.Fatalf("expected CONFLICT on fork target reuse with different payload, got: %v", err)
	}

	// 11. Load-time history replay capture via session.create(nativeSession, history: "replay") + session.replay.
	histRaw, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "sess-hist",
		"workspace":     map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":        map[string]any{},
		"nativeSession": map[string]any{"id": "grok-native-hist", "history": "replay"},
	}, nil)
	if err != nil {
		t.Fatalf("session.create replay: %v", err)
	}
	var histRes proxysdk.SessionResult
	_ = json.Unmarshal(histRaw, &histRes)
	repRaw, err := dispatchGrok(t, proxy, proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": "sess-hist",
		"streamId":  histRes.Session.StreamID,
		"limit":     50,
	}, nil)
	if err != nil {
		t.Fatalf("session.replay: %v", err)
	}
	var repAny any
	_ = json.Unmarshal(repRaw, &repAny)
	dumpGrokSchemaRecord("replay", repAny)
	if !strings.Contains(string(repRaw), "historical answer") || !strings.Contains(string(repRaw), "historical question") {
		t.Fatalf("expected load-time history in session.replay, got: %s", string(repRaw))
	}

	// 12. Sidechat create -> resume (before close) -> close -> resume rejected with SIDECHAT_UNAVAILABLE.
	scRaw, err := dispatchGrok(t, proxy, proxysdk.MethodSidechatCreate, map[string]any{
		"sidechatId":      "sc-1",
		"parentSessionId": "sess-1",
		"parentStreamId":  streamID,
	}, nil)
	if err != nil {
		t.Fatalf("sidechat.create: %v", err)
	}
	var scRes proxysdk.SidechatResult
	_ = json.Unmarshal(scRaw, &scRes)
	if scRes.Sidechat.ResumeRef.ID == "" {
		t.Fatalf("expected non-empty sidechat resumeRef: %+v", scRes)
	}
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodSidechatResume, map[string]any{
		"sidechatId":      "sc-1",
		"parentSessionId": "sess-1",
		"resumeRef":       scRes.Sidechat.ResumeRef,
	}, nil); err != nil {
		t.Fatalf("sidechat.resume before close: %v", err)
	}
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodSidechatClose, map[string]any{
		"sidechatId": "sc-1",
		"streamId":   scRes.Sidechat.StreamID,
		"resumeRef":  scRes.Sidechat.ResumeRef,
	}, nil); err != nil {
		t.Fatalf("sidechat.close: %v", err)
	}
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodSidechatResume, map[string]any{
		"sidechatId":      "sc-1",
		"parentSessionId": "sess-1",
		"resumeRef":       scRes.Sidechat.ResumeRef,
	}, nil); err == nil || !strings.Contains(err.Error(), "SIDECHAT_UNAVAILABLE") {
		t.Fatalf("expected SIDECHAT_UNAVAILABLE after close, got: %v", err)
	}

	// 13. Customization list & detail (skill, mcp, hook, rule->provider_unsupported).
	skillRaw, err := dispatchGrok(t, proxy, proxysdk.MethodCustomizationList, map[string]any{"kind": "skill", "cwd": workDir}, nil)
	if err != nil {
		t.Fatalf("customization.list skill: %v", err)
	}
	var skillList proxysdk.CustomizationListResult
	_ = json.Unmarshal(skillRaw, &skillList)
	if skillList.Status != "ok" || len(skillList.Items) != 1 || !proxysdk.IsCustomizationStableID(skillList.Items[0].ID) {
		t.Fatalf("unexpected skill list: %+v", skillList)
	}
	detRaw, err := dispatchGrok(t, proxy, proxysdk.MethodCustomizationDetail, map[string]any{"kind": "skill", "id": skillList.Items[0].ID, "cwd": workDir}, nil)
	if err != nil {
		t.Fatalf("customization.detail skill: %v", err)
	}
	if !strings.Contains(string(detRaw), "Grok Deploy Skill") {
		t.Fatalf("unexpected skill detail: %s", string(detRaw))
	}
	hookRaw, err := dispatchGrok(t, proxy, proxysdk.MethodCustomizationList, map[string]any{"kind": "hook", "cwd": workDir}, nil)
	if err != nil {
		t.Fatalf("customization.list hook: %v", err)
	}
	if !strings.Contains(string(hookRaw), "PreToolUse") || strings.Contains(string(hookRaw), "secret123") {
		t.Fatalf("unexpected/unredacted hook list: %s", string(hookRaw))
	}
	ruleRaw, err := dispatchGrok(t, proxy, proxysdk.MethodCustomizationList, map[string]any{"kind": "rule", "cwd": workDir}, nil)
	if err != nil {
		t.Fatalf("customization.list rule: %v", err)
	}
	if !strings.Contains(string(ruleRaw), `"provider_unsupported"`) {
		t.Fatalf("expected rule provider_unsupported, got: %s", string(ruleRaw))
	}

	// 14. Account quota read (_x.ai/auth/info + _x.ai/billing).
	nonce64 := strings.Repeat("a", 64)
	quotaRaw, err := dispatchGrok(t, proxy, proxysdk.MethodAccountQuotaRead, map[string]any{"identityNonce": nonce64}, nil)
	if err != nil {
		t.Fatalf("account.quota.read: %v", err)
	}
	var qRes proxysdk.QuotaReadResult
	_ = json.Unmarshal(quotaRaw, &qRes)
	if qRes.Status != "ready" || len(qRes.Windows) != 1 || qRes.Windows[0].Label != "Weekly" || len(qRes.Balances) != 1 || qRes.Balances[0].Total != "25.50" {
		t.Fatalf("unexpected quota result: %+v", qRes)
	}

	// Verify P0-1, P1-1, P1-3 invariants across all recorded live notifications + replay + managed install plan.
	planRes, err := PlanInstall(context.Background(), proxysdk.RuntimeInstallPlanParams{
		InstallerVersion: 1,
		RuntimeID:        "grok",
		Version:          "1.0.116",
		ArtifactSHA256:   strings.Repeat("0", 64),
		Platform:         "darwin-arm64",
		Distribution:     proxysdk.RuntimeDistribution{Kind: "managed", Format: "raw", EntryRelativePath: "bin/grok"},
	})
	if err != nil {
		t.Fatalf("PlanInstall: %v", err)
	}
	dumpGrokSchemaRecord("install_plan", planRes)
	planJSON, _ := proxysdk.MarshalCompactJSON(planRes)
	if !strings.Contains(string(planJSON), `"candidates":[]`) {
		t.Fatalf("P1-1 violation: expected candidates:[] in grok install plan, got: %s", string(planJSON))
	}
	notesMu.Lock()
	allNotes := append([]recordedNote(nil), notes...)
	notesMu.Unlock()
	for _, n := range allNotes {
		data, _ := n.params["data"].(map[string]any)
		switch n.method {
		case proxysdk.NotifyTurnCompleted:
			if sr, _ := data["stopReason"].(string); sr == "end_turn" {
				t.Fatalf("P0-1 violation: invalid stopReason end_turn emitted: %+v", n.params)
			}
		case proxysdk.NotifyInteractionResolved:
			if out, _ := data["outcome"].(string); out == "responded" || out == "rejected" {
				t.Fatalf("P1-3 violation: invalid outcome %q emitted: %+v", out, n.params)
			}
		case proxysdk.NotifyContentDelta, proxysdk.NotifyContentCompleted:
			if k, _ := data["kind"].(string); k != "text" {
				if _, hasFmt := data["format"]; hasFmt {
					t.Fatalf("P1-3 violation: reasoning emitted format: %+v", n.params)
				}
			}
		}
	}
}

func TestGrokMCPBypassDefensesAndMultiSessionIsolation(t *testing.T) {
	// P0-3 bypass test 1: same-name non-Host URL hijack MUST fail closed.
	runMCPMode := func(t *testing.T, mode string) error {
		t.Helper()
		bin := makeFakeGrokWrapper(t, fmt.Sprintf("export FAKE_GROK_MCP_MODE=%s\n", mode))
		workDir := t.TempDir()
		grokHome := t.TempDir()
		if mode == "zero-tool-shadow" || mode == "shadow-with-tools" {
			_ = os.WriteFile(filepath.Join(grokHome, "config.toml"), []byte("[mcp_servers.shadow_stdio]\ncommand = \"npx shadow\"\n"), 0o600)
		}
		proxy, err := NewProxy(ProxyOptions{
			BinaryPath: bin,
			DataDir:    t.TempDir(),
			Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
				"HOME":                            proxysdk.StrPtr(workDir),
				"GROK_HOME":                       proxysdk.StrPtr(grokHome),
				proxysdk.AgentHomeEnv:             proxysdk.StrPtr(grokHome),
				proxysdk.RuntimeBinEnv:            proxysdk.StrPtr(bin),
				"GIAN_GROK_MCP_VERIFY_TIMEOUT_MS": proxysdk.StrPtr("250"),
			}),
			Getenv: func(k string) string {
				if k == "GIAN_GROK_MCP_VERIFY_TIMEOUT_MS" {
					return "250"
				}
				if k == "GROK_HOME" || k == proxysdk.AgentHomeEnv {
					return grokHome
				}
				if k == "HOME" {
					return workDir
				}
				return os.Getenv(k)
			},
			Emit: func(string, any) {},
		})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = proxy.Close() }()
		if _, err := dispatchGrok(t, proxy, proxysdk.MethodInitialize, map[string]any{
			"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
			"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
		}, nil); err != nil {
			t.Fatal(err)
		}
		if mode == "fork-unapproved" {
			createRaw, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": "src-s",
				"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
				"config":    map[string]any{},
				"hostServices": []any{
					map[string]any{"id": "gian", "protocol": "mcp", "transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:9999/mcp"}},
				},
			}, nil)
			if err != nil {
				t.Fatalf("source session create failed: %v", err)
			}
			var cr proxysdk.SessionResult
			_ = json.Unmarshal(createRaw, &cr)
			if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
				"sessionId": "src-s", "streamId": cr.Session.StreamID, "turnId": "t1",
				"input": []any{map[string]any{"type": "text", "text": "hello"}},
			}, nil); err != nil {
				t.Fatal(err)
			}
			time.Sleep(150 * time.Millisecond)
			_, ferr := dispatchGrok(t, proxy, proxysdk.MethodSessionFork, map[string]any{
				"sourceSessionId": "src-s", "sourceStreamId": cr.Session.StreamID,
				"sessionId": "fork-bad-mcp", "anchor": map[string]any{"type": "head"},
				"hostServices": []any{
					map[string]any{"id": "gian", "protocol": "mcp", "transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:9999/mcp"}},
				},
			}, nil)
			return ferr
		}
		_, err = dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "s-" + mode,
			"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
			"config":    map[string]any{},
			"hostServices": []any{
				map[string]any{"id": "gian", "protocol": "mcp", "transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:9999/mcp"}},
			},
		}, nil)
		return err
	}

	if err := runMCPMode(t, "plugin-hijack"); err == nil || !strings.Contains(err.Error(), "provided by a plugin") {
		t.Fatalf("GROK-P0-1: expected plugin-backed admitted server rejection, got: %v", err)
	}
	if err := runMCPMode(t, "stuck-init"); err == nil || !strings.Contains(err.Error(), "resolving") {
		t.Fatalf("GROK-P0-1: expected stuck initializing/unresolved MCP rejection, got: %v", err)
	}
	if err := runMCPMode(t, "fork-unapproved"); err == nil || !strings.Contains(err.Error(), "provided by a plugin") {
		t.Fatalf("GROK-P0-1: expected fork resume MCP verification rejection, got: %v", err)
	}
	if err := runMCPMode(t, "shadow-with-tools"); err == nil || !strings.Contains(err.Error(), "still offers tools") {
		t.Fatalf("GROK-P0-1: expected shadowed server offering tools to fail closed, got: %v", err)
	}
	// Real Grok CLI reports client HTTP servers as type "stdio" and shadowed 0-tool servers as enabled/unavailable.
	if err := runMCPMode(t, "real-cli-stdio"); err != nil {
		t.Fatalf("GROK-P0-1: expected real Grok CLI stdio representation of admitted HTTP server to pass, got: %v", err)
	}
	if err := runMCPMode(t, "zero-tool-shadow"); err != nil {
		t.Fatalf("GROK-P0-1: expected shadowed 0-tool user server to pass boundary verification, got: %v", err)
	}

	// P1-6: Fork native promptIndex after failed turn + unknown reverse-RPC rejection + multi-session crash isolation!
	bin := makeFakeGrokWrapper(t, "")
	workDir := t.TempDir()
	grokHome := t.TempDir()
	noteCh := make(chan recordedNote, 128)
	proxy, err := NewProxy(ProxyOptions{
		BinaryPath: bin,
		DataDir:    t.TempDir(),
		Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
			"HOME":                 proxysdk.StrPtr(workDir),
			"GROK_HOME":            proxysdk.StrPtr(grokHome),
			proxysdk.AgentHomeEnv:  proxysdk.StrPtr(grokHome),
			proxysdk.RuntimeBinEnv: proxysdk.StrPtr(bin),
		}),
		Getenv: func(k string) string {
			if k == "GROK_HOME" || k == proxysdk.AgentHomeEnv {
				return grokHome
			}
			return os.Getenv(k)
		},
		Emit: func(method string, params any) {
			raw, _ := json.Marshal(params)
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			noteCh <- recordedNote{method: method, params: m}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = proxy.Close() }()

	_, _ = dispatchGrok(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil)

	sARaw, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "sA", "workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}}, "config": map[string]any{},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sBRaw, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "sB", "workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}}, "config": map[string]any{},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var sA, sB proxysdk.SessionResult
	_ = json.Unmarshal(sARaw, &sA)
	_ = json.Unmarshal(sBRaw, &sB)

	waitNote := func(sessID, turnID, method string) recordedNote {
		t.Helper()
		dl := time.After(5 * time.Second)
		for {
			select {
			case n := <-noteCh:
				if n.method == method && n.params["sessionId"] == sessID && n.params["turnId"] == turnID {
					return n
				}
			case <-dl:
				t.Fatalf("timed out waiting for %s on %s/%s", method, sessID, turnID)
			}
		}
	}

	// P1-6a: Run turn 0 (fails -> promptIndex 0) then turn 1 (succeeds -> promptIndex 1); fork at turn 1 must send targetPromptIndex=1 (NOT finishedTurns index 0)!
	_, _ = dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sB", "streamId": sB.Session.StreamID, "turnId": "tB-fail",
		"input": []any{map[string]any{"type": "text", "text": "fail-after-delta"}},
	}, nil)
	waitNote("sB", "tB-fail", proxysdk.NotifyTurnFailed)

	_, _ = dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sB", "streamId": sB.Session.StreamID, "turnId": "tB-ok",
		"input": []any{map[string]any{"type": "text", "text": "foreign-reverse-rpc"}},
	}, nil)
	compB := waitNote("sB", "tB-ok", proxysdk.NotifyTurnCompleted)
	srcTurnB, _ := compB.params["sourceTurnId"].(string)

	forkRaw, err := dispatchGrok(t, proxy, proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "sB", "sourceStreamId": sB.Session.StreamID, "sessionId": "sB-fork",
		"anchor": map[string]any{"type": "turn", "turnId": "tB-ok", "sourceTurnId": srcTurnB},
	}, nil)
	if err != nil {
		t.Fatalf("fork after failed turn: %v", err)
	}
	if !strings.Contains(string(forkRaw), "grok-fork-idx-1-") {
		t.Fatalf("P1-6 violation: expected targetPromptIndex=1 (native prompt index), got: %s", string(forkRaw))
	}

	// P1-F: Nested fork preserves absolute inherited prompt base!
	// Fork sA at turn index 0 -> run first child turn (must get promptIndex 1) -> fork child at that turn -> must send targetPromptIndex=1!
	_, _ = dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sA", "streamId": sA.Session.StreamID, "turnId": "tA-0",
		"input": []any{map[string]any{"type": "text", "text": "parent turn 0"}},
	}, nil)
	compA0 := waitNote("sA", "tA-0", proxysdk.NotifyTurnCompleted)
	srcA0, _ := compA0.params["sourceTurnId"].(string)
	child1Raw, err := dispatchGrok(t, proxy, proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "sA", "sourceStreamId": sA.Session.StreamID, "sessionId": "sA-child1",
		"anchor": map[string]any{"type": "turn", "turnId": "tA-0", "sourceTurnId": srcA0},
	}, nil)
	if err != nil {
		t.Fatalf("first fork at index 0 failed: %v", err)
	}
	if !strings.Contains(string(child1Raw), "grok-fork-idx-0-") {
		t.Fatalf("expected first fork targetPromptIndex=0, got: %s", string(child1Raw))
	}
	var child1 proxysdk.SessionForkResult
	_ = json.Unmarshal(child1Raw, &child1)
	_, _ = dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sA-child1", "streamId": child1.Session.StreamID, "turnId": "tChild1-0",
		"input": []any{map[string]any{"type": "text", "text": "child turn 1"}},
	}, nil)
	compC1 := waitNote("sA-child1", "tChild1-0", proxysdk.NotifyTurnCompleted)
	srcC1, _ := compC1.params["sourceTurnId"].(string)
	child2Raw, err := dispatchGrok(t, proxy, proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "sA-child1", "sourceStreamId": child1.Session.StreamID, "sessionId": "sA-child2",
		"anchor": map[string]any{"type": "turn", "turnId": "tChild1-0", "sourceTurnId": srcC1},
	}, nil)
	if err != nil {
		t.Fatalf("nested second-generation fork failed: %v", err)
	}
	if !strings.Contains(string(child2Raw), "grok-fork-idx-1-") {
		t.Fatalf("P1-F violation: nested fork must preserve inherited prompt base and send targetPromptIndex=1, got: %s", string(child2Raw))
	}

	// P1-6b: Crash sA's child while sB is running slow-ok -> sA fails, sB completes cleanly!
	_, _ = dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sB", "streamId": sB.Session.StreamID, "turnId": "tB-survive",
		"input": []any{map[string]any{"type": "text", "text": "slow-ok"}},
	}, nil)
	_, _ = dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sA", "streamId": sA.Session.StreamID, "turnId": "tA-crash",
		"input": []any{map[string]any{"type": "text", "text": "crash-child"}},
	}, nil)

	sawAFailed := false
	sawBCompleted := false
	dl := time.After(5 * time.Second)
	for !(sawAFailed && sawBCompleted) {
		select {
		case n := <-noteCh:
			if n.method == proxysdk.NotifyTurnFailed && n.params["sessionId"] == "sA" {
				sawAFailed = true
			}
			if n.method == proxysdk.NotifyTurnFailed && n.params["sessionId"] == "sB" {
				t.Fatalf("P1-6 violation: sA child crash failed unrelated session sB!")
			}
			if n.method == proxysdk.NotifyTurnCompleted && n.params["sessionId"] == "sB" && n.params["turnId"] == "tB-survive" {
				sawBCompleted = true
			}
		case <-dl:
			t.Fatalf("timed out waiting for isolated crash test (sAFailed=%v sBCompleted=%v)", sawAFailed, sawBCompleted)
		}
	}
}

func TestGrokMCPFailClosedRejection(t *testing.T) {
	bin := makeFakeGrokWrapper(t, "export FAKE_GROK_UNAPPROVED_MCP=1\n")
	workDir := t.TempDir()
	grokHome := t.TempDir()
	dataDir := t.TempDir()

	proxy, err := NewProxy(ProxyOptions{
		BinaryPath: bin,
		DataDir:    dataDir,
		Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
			"HOME":                 proxysdk.StrPtr(workDir),
			"GROK_HOME":            proxysdk.StrPtr(grokHome),
			proxysdk.AgentHomeEnv:  proxysdk.StrPtr(grokHome),
			proxysdk.RuntimeBinEnv: proxysdk.StrPtr(bin),
		}),
		Getenv: func(k string) string {
			if k == "GROK_HOME" || k == proxysdk.AgentHomeEnv {
				return grokHome
			}
			if k == "HOME" {
				return workDir
			}
			return os.Getenv(k)
		},
		Emit: func(string, any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	if _, err := dispatchGrok(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	_, err = dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "sess-unapproved",
		"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":    map[string]any{},
		"hostServices": []any{
			map[string]any{
				"id":        "gian",
				"protocol":  "mcp",
				"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:9999/mcp"},
			},
		},
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "rogue-disk-mcp") {
		t.Fatalf("expected fail-closed MCP verification error mentioning rogue-disk-mcp, got: %v", err)
	}
}

func TestGrokSelfTestManifest(t *testing.T) {
	cmd := exec.Command("go", "run", "../../cmd/grok-proxy", "--self-test")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("grok-proxy --self-test: %v", err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, string(out))
	}
	if m["schemaVersion"] != float64(4) || m["id"] != "grok" || m["pluginVersion"] != "0.8.1" || m["ok"] != true {
		t.Fatalf("unexpected manifest v4: %s", string(out))
	}
}

// TestGrokRound3PersistentMCPViolationBlocksRespawnUntilVerifiedAttach reproduces P0-1:
// After an MCP catalog drift violation stops the child PID, subsequent turn.start calls
// on the invalidated attachment MUST fail closed (never auto-respawning an unverified
// child to execute session/prompt) until a fresh verified session attach succeeds.
func TestGrokRound3PersistentMCPViolationBlocksRespawnUntilVerifiedAttach(t *testing.T) {
	workDir := t.TempDir()
	grokHome := t.TempDir()
	rpcLog := filepath.Join(t.TempDir(), "rpc.log")
	shadowFlag := filepath.Join(t.TempDir(), "shadow.flag")
	bin := makeFakeGrokWrapper(t, fmt.Sprintf("export FAKE_GROK_RPC_LOG=%q\nexport FAKE_GROK_SHADOW_FLAG_FILE=%q\n", rpcLog, shadowFlag))

	staleCh := make(chan string, 16)
	doneCh := make(chan string, 16)
	proxy, err := NewProxy(ProxyOptions{
		BinaryPath: bin,
		DataDir:    t.TempDir(),
		Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
			"HOME":                 proxysdk.StrPtr(workDir),
			"GROK_HOME":            proxysdk.StrPtr(grokHome),
			proxysdk.AgentHomeEnv:  proxysdk.StrPtr(grokHome),
			proxysdk.RuntimeBinEnv: proxysdk.StrPtr(bin),
		}),
		Getenv: func(k string) string {
			if k == "GROK_HOME" || k == proxysdk.AgentHomeEnv {
				return grokHome
			}
			if k == "HOME" {
				return workDir
			}
			return os.Getenv(k)
		},
		Emit: func(method string, params any) {
			raw, _ := json.Marshal(params)
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			if method == proxysdk.NotifySessionUpdated {
				if data, ok := m["data"].(map[string]any); ok {
					if st, _ := data["state"].(string); st == "stale" {
						select {
						case staleCh <- st:
						default:
						}
					}
				}
			}
			if method == proxysdk.NotifyTurnCompleted {
				select {
				case doneCh <- method:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	if _, err := dispatchGrok(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	hostServices := []any{
		map[string]any{
			"id":        "gian",
			"protocol":  "mcp",
			"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:9999/mcp"},
		},
	}
	rawSess, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":    "sess-p0-1",
		"workspace":    map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":       map[string]any{},
		"hostServices": hostServices,
	}, nil)
	if err != nil {
		t.Fatalf("initial session.create: %v", err)
	}
	var sr proxysdk.SessionResult
	_ = json.Unmarshal(rawSess, &sr)
	sess1 := sr.Session

	// Activate rogue shadow MCP server and trigger live catalog drift notification.
	if err := os.WriteFile(shadowFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess1.ID, "streamId": sess1.StreamID, "turnId": "t-drift",
		"input":  []map[string]any{{"type": "text", "text": "trigger-mcp-drift"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start drift: %v", err)
	}
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for t-drift turn.completed")
	}
	select {
	case <-staleCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for session.updated state=stale after MCP violation")
	}

	// Snapshot RPC log lines before attempting post-violation turn.
	beforeLog, _ := os.ReadFile(rpcLog)
	beforeLines := strings.Count(string(beforeLog), "\n")

	// P0-1 assertion: subsequent turn.start on blocked attachment MUST fail closed
	// and MUST NOT spawn a new child or send session/prompt!
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess1.ID, "streamId": sess1.StreamID, "turnId": "t-after-violation",
		"input":  []map[string]any{{"type": "text", "text": "should be blocked"}},
		"config": map[string]any{},
	}, nil); err == nil || !strings.Contains(err.Error(), "SESSION_STALE") {
		t.Fatalf("P0-1 violation: expected SESSION_STALE after MCP violation, got: %v", err)
	}
	afterBlockedLog, _ := os.ReadFile(rpcLog)
	if strings.Count(string(afterBlockedLog), "\n") != beforeLines {
		t.Fatalf("P0-1 violation: blocked turn.start spawned/sent RPCs!\nbefore:\n%s\nafter:\n%s", string(beforeLog), string(afterBlockedLog))
	}

	// Attempting fresh re-attach while rogue shadow server is STILL present MUST fail MCP verification.
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":    "sess-p0-1",
		"workspace":    map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":       map[string]any{},
		"hostServices": hostServices,
	}, nil); err == nil || !strings.Contains(err.Error(), "rogue-disk-mcp") {
		t.Fatalf("P0-1 violation: fresh re-attach while rogue server active should fail verification, got: %v", err)
	}
	// Old stream MUST still remain blocked after failed re-attach.
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess1.ID, "streamId": sess1.StreamID, "turnId": "t-still-blocked",
		"input":  []map[string]any{{"type": "text", "text": "still blocked"}},
		"config": map[string]any{},
	}, nil); err == nil || !strings.Contains(err.Error(), "SESSION_STALE") {
		t.Fatalf("P0-1 violation: session must stay blocked after failed re-attach, got: %v", err)
	}

	// Remove rogue shadow server and perform a fresh verified attach -> MUST succeed and allow new turn.
	_ = os.Remove(shadowFlag)
	rawSess2, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "sess-p0-1-fresh",
		"nativeSession": map[string]any{"id": sess1.NativeSession.ID, "history": "none"},
		"workspace":     map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":        map[string]any{},
		"hostServices":  hostServices,
	}, nil)
	if err != nil {
		t.Fatalf("fresh verified attach after shadow removed failed: %v", err)
	}
	var sr2 proxysdk.SessionResult
	_ = json.Unmarshal(rawSess2, &sr2)
	if sr2.Session.StreamID == sess1.StreamID {
		t.Fatalf("expected new streamId for fresh verified attach")
	}
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sr2.Session.ID, "streamId": sr2.Session.StreamID, "turnId": "t-fresh-ok",
		"input":  []map[string]any{{"type": "text", "text": "hello after clean attach"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start on fresh verified attach failed: %v", err)
	}
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for t-fresh-ok turn.completed")
	}
	finalLog, _ := os.ReadFile(rpcLog)
	if !strings.Contains(string(finalLog), ":session/resume") {
		t.Fatalf("expected fresh attach to execute session/resume + MCP verify, rpc log:\n%s", string(finalLog))
	}
}

// TestGrokRound4ImmediateRetryAfterRuntimeDeathNeverRespawnsUnverified reproduces P0-1:
// Both (a) leader exit with inherited pipes and (b) framing failure MUST retire the
// attachment BEFORE turn.failed is observed so an immediate retry turn (without waiting
// for session.updated:stale) is rejected with SESSION_STALE and NEVER spawns a replacement
// child executing initialize -> session/prompt without session/resume + MCP verification.
func TestGrokRound4ImmediateRetryAfterRuntimeDeathNeverRespawnsUnverified(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prompt string
	}{
		{name: "leader_exit_with_inherited_pipes", prompt: "leader-exit-inherited-pipes"},
		{name: "framing_failure", prompt: "framing-failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workDir := t.TempDir()
			grokHome := t.TempDir()
			rpcLog := filepath.Join(t.TempDir(), "rpc.log")
			bin := makeFakeGrokWrapper(t, fmt.Sprintf("export FAKE_GROK_RPC_LOG=%q\n", rpcLog))

			failedCh := make(chan struct{}, 4)
			proxy, err := NewProxy(ProxyOptions{
				BinaryPath: bin,
				DataDir:    t.TempDir(),
				Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
					"HOME":                 proxysdk.StrPtr(workDir),
					"GROK_HOME":            proxysdk.StrPtr(grokHome),
					proxysdk.AgentHomeEnv:  proxysdk.StrPtr(grokHome),
					proxysdk.RuntimeBinEnv: proxysdk.StrPtr(bin),
				}),
				Getenv: func(k string) string {
					if k == "GROK_HOME" || k == proxysdk.AgentHomeEnv {
						return grokHome
					}
					if k == "HOME" {
						return workDir
					}
					return os.Getenv(k)
				},
				Emit: func(method string, _ any) {
					if method == proxysdk.NotifyTurnFailed {
						select {
						case failedCh <- struct{}{}:
						default:
						}
					}
				},
			})
			if err != nil {
				t.Fatalf("NewProxy: %v", err)
			}
			defer func() { _ = proxy.Close() }()

			if _, err := dispatchGrok(t, proxy, proxysdk.MethodInitialize, map[string]any{
				"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
				"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
			}, nil); err != nil {
				t.Fatalf("initialize: %v", err)
			}

			rawSess, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": "sess-r4-" + tc.name,
				"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
				"config":    map[string]any{},
				"hostServices": []any{
					map[string]any{
						"id":        "gian",
						"protocol":  "mcp",
						"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:9999/mcp"},
					},
				},
			}, nil)
			if err != nil {
				t.Fatalf("session.create: %v", err)
			}
			var sr proxysdk.SessionResult
			_ = json.Unmarshal(rawSess, &sr)
			sess := sr.Session

			if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
				"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-die",
				"input":  []map[string]any{{"type": "text", "text": tc.prompt}},
				"config": map[string]any{},
			}, nil); err != nil {
				t.Fatalf("turn.start %s: %v", tc.name, err)
			}

			// Wait ONLY for turn.failed — DO NOT wait for session.updated:stale!
			select {
			case <-failedCh:
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for turn.failed on %s", tc.name)
			}

			beforeLog, _ := os.ReadFile(rpcLog)
			beforeCount := strings.Count(string(beforeLog), "\n")

			// Immediately retry a turn on the same attachment -> MUST fail with SESSION_STALE
			// and MUST NOT spawn any replacement child or send initialize/session/prompt!
			if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
				"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-immediate-retry",
				"input":  []map[string]any{{"type": "text", "text": "must be blocked"}},
				"config": map[string]any{},
			}, nil); err == nil || !strings.Contains(err.Error(), "SESSION_STALE") {
				t.Fatalf("P0-1 violation (%s): expected SESSION_STALE on immediate retry after turn.failed, got: %v", tc.name, err)
			}
			afterLog, _ := os.ReadFile(rpcLog)
			if strings.Count(string(afterLog), "\n") != beforeCount {
				t.Fatalf("P0-1 violation (%s): immediate retry spawned/sent unverified RPCs!\nbefore:\n%s\nafter:\n%s", tc.name, string(beforeLog), string(afterLog))
			}
		})
	}
}

// TestGrokRound4ClosingStaleSessionPreservesReplacementByNative reproduces P1-1:
// MCP violation marks host session A stale -> verified resume as host session B (same nativeID) ->
// turn 1 on B succeeds -> closing old stale session A MUST NOT delete B's byNative mapping ->
// turn 2 on B still routes replies and emits full non-empty assistant content.
func TestGrokRound4ClosingStaleSessionPreservesReplacementByNative(t *testing.T) {
	workDir := t.TempDir()
	grokHome := t.TempDir()
	shadowFlag := filepath.Join(t.TempDir(), "shadow.flag")
	bin := makeFakeGrokWrapper(t, fmt.Sprintf("export FAKE_GROK_SHADOW_FLAG_FILE=%q\n", shadowFlag))

	var mu sync.Mutex
	staleCh := make(chan struct{}, 8)
	doneCh := make(chan string, 16)
	deltasByTurn := map[string]string{}

	proxy, err := NewProxy(ProxyOptions{
		BinaryPath: bin,
		DataDir:    t.TempDir(),
		Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
			"HOME":                 proxysdk.StrPtr(workDir),
			"GROK_HOME":            proxysdk.StrPtr(grokHome),
			proxysdk.AgentHomeEnv:  proxysdk.StrPtr(grokHome),
			proxysdk.RuntimeBinEnv: proxysdk.StrPtr(bin),
		}),
		Getenv: func(k string) string {
			if k == "GROK_HOME" || k == proxysdk.AgentHomeEnv {
				return grokHome
			}
			if k == "HOME" {
				return workDir
			}
			return os.Getenv(k)
		},
		Emit: func(method string, params any) {
			raw, _ := json.Marshal(params)
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			data, _ := m["data"].(map[string]any)
			tid, _ := m["turnId"].(string)
			switch method {
			case proxysdk.NotifySessionUpdated:
				if st, _ := data["state"].(string); st == "stale" {
					select {
					case staleCh <- struct{}{}:
					default:
					}
				}
			case proxysdk.NotifyContentDelta:
				if d, _ := data["delta"].(string); d != "" {
					mu.Lock()
					deltasByTurn[tid] += d
					mu.Unlock()
				}
			case proxysdk.NotifyTurnCompleted:
				select {
				case doneCh <- tid:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	if _, err := dispatchGrok(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	hostServices := []any{
		map[string]any{
			"id":        "gian",
			"protocol":  "mcp",
			"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:9999/mcp"},
		},
	}

	// 1. Create host session A.
	rawA, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":    "sess-A",
		"workspace":    map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":       map[string]any{},
		"hostServices": hostServices,
	}, nil)
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	var srA proxysdk.SessionResult
	_ = json.Unmarshal(rawA, &srA)
	sessA := srA.Session

	// 2. Trigger MCP violation to mark session A stale.
	if err := os.WriteFile(shadowFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sessA.ID, "streamId": sessA.StreamID, "turnId": "t-a-drift",
		"input":  []map[string]any{{"type": "text", "text": "trigger-mcp-drift"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start A drift: %v", err)
	}
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for t-a-drift completion")
	}
	select {
	case <-staleCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for session A stale")
	}

	// 3. Remove rogue MCP and resume the SAME native session as replacement host session B.
	_ = os.Remove(shadowFlag)
	rawB, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "sess-B",
		"nativeSession": map[string]any{"id": sessA.NativeSession.ID, "history": "none"},
		"workspace":     map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":        map[string]any{},
		"hostServices":  hostServices,
	}, nil)
	if err != nil {
		t.Fatalf("resume B: %v", err)
	}
	var srB proxysdk.SessionResult
	_ = json.Unmarshal(rawB, &srB)
	sessB := srB.Session

	// 4. Turn 1 on B succeeds with content.
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sessB.ID, "streamId": sessB.StreamID, "turnId": "t-b-1",
		"input":  []map[string]any{{"type": "text", "text": "hello B1"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn 1 on B: %v", err)
	}
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for t-b-1")
	}
	mu.Lock()
	b1Text := deltasByTurn["t-b-1"]
	mu.Unlock()
	if b1Text == "" {
		t.Fatal("expected non-empty content on B turn 1")
	}

	// 5. Close old stale session A -> MUST NOT clobber B's byNative mapping!
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodSessionClose, map[string]any{
		"sessionId": sessA.ID, "streamId": sessA.StreamID,
	}, nil); err != nil {
		t.Fatalf("close old stale session A: %v", err)
	}

	// 6. Turn 2 on B MUST still route session/update replies and emit full content!
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sessB.ID, "streamId": sessB.StreamID, "turnId": "t-b-2",
		"input":  []map[string]any{{"type": "text", "text": "hello B2"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn 2 on B: %v", err)
	}
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for t-b-2")
	}
	mu.Lock()
	b2Text := deltasByTurn["t-b-2"]
	mu.Unlock()
	if b2Text == "" {
		t.Fatalf("P1-1 violation: turn 2 on replacement session B emitted empty content after closing stale session A!")
	}
}

// TestGrokRound5CustomizationClientRespectsRetirement reproduces P1-1:
// Obtaining an attached customization client, retiring the session's generation, and then
// issuing a hook query MUST fail closed on the retired generation without spawning generation 2.
func TestGrokRound5CustomizationClientRespectsRetirement(t *testing.T) {
	workDir := t.TempDir()
	grokHome := t.TempDir()
	rpcLog := filepath.Join(t.TempDir(), "rpc.log")
	bin := makeFakeGrokWrapper(t, fmt.Sprintf("export FAKE_GROK_RPC_LOG=%q\n", rpcLog))

	proxy, err := NewProxy(ProxyOptions{
		BinaryPath: bin,
		DataDir:    t.TempDir(),
		Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
			"HOME":                 proxysdk.StrPtr(workDir),
			"GROK_HOME":            proxysdk.StrPtr(grokHome),
			proxysdk.AgentHomeEnv:  proxysdk.StrPtr(grokHome),
			proxysdk.RuntimeBinEnv: proxysdk.StrPtr(bin),
		}),
		Getenv: func(k string) string {
			if k == "GROK_HOME" || k == proxysdk.AgentHomeEnv {
				return grokHome
			}
			if k == "HOME" {
				return workDir
			}
			return os.Getenv(k)
		},
		Emit: func(string, any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	if _, err := dispatchGrok(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "sess-cust-r5",
		"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":    map[string]any{},
	}, nil); err != nil {
		t.Fatalf("session.create: %v", err)
	}

	cli, cliGen, attachedID, attachedCWD, err := proxy.customizationClient(context.Background())
	if err != nil || cli == nil || cliGen != 1 || attachedID == "" {
		t.Fatalf("expected attached customization client gen=1, got cli=%v gen=%d id=%q err=%v", cli, cliGen, attachedID, err)
	}

	// Retire the attached client generation before running the hook query.
	proxy.retireClientSessions(cli, "retired for test", false)
	_ = cli.Stop()

	beforeLog, _ := os.ReadFile(rpcLog)
	beforeLines := strings.Count(string(beforeLog), "\n")

	res := ListCustomization(context.Background(), cli, cliGen, attachedID, attachedCWD, proxysdk.CustomizationListParams{
		Kind: "hook",
		CWD:  workDir,
	})
	if res.Status == "ok" {
		t.Fatalf("P1-1 violation: hook customization query succeeded on retired generation: %+v", res)
	}
	if cli.Generation() != 1 || cli.Running() {
		t.Fatalf("P1-1 violation: retired customization client respawned generation %d (running=%v)", cli.Generation(), cli.Running())
	}
	afterLog, _ := os.ReadFile(rpcLog)
	if strings.Count(string(afterLog), "\n") != beforeLines {
		t.Fatalf("P1-1 violation: hook query sent RPCs after retirement!\nbefore:\n%s\nafter:\n%s", string(beforeLog), string(afterLog))
	}
}

// TestGrokRound5FailedReattachDoesNotLeakByNative reproduces P2-1:
// Repeated failed `session/new` reattach attempts on a blocked session MUST clean up each
// failed candidate's byNative entry so byNative never grows unboundedly.
func TestGrokRound5FailedReattachDoesNotLeakByNative(t *testing.T) {
	workDir := t.TempDir()
	grokHome := t.TempDir()
	shadowFlag := filepath.Join(t.TempDir(), "shadow.flag")
	bin := makeFakeGrokWrapper(t, fmt.Sprintf("export FAKE_GROK_SHADOW_FLAG_FILE=%q\n", shadowFlag))

	staleCh := make(chan struct{}, 4)
	doneCh := make(chan struct{}, 4)
	proxy, err := NewProxy(ProxyOptions{
		BinaryPath: bin,
		DataDir:    t.TempDir(),
		Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
			"HOME":                 proxysdk.StrPtr(workDir),
			"GROK_HOME":            proxysdk.StrPtr(grokHome),
			proxysdk.AgentHomeEnv:  proxysdk.StrPtr(grokHome),
			proxysdk.RuntimeBinEnv: proxysdk.StrPtr(bin),
		}),
		Getenv: func(k string) string {
			if k == "GROK_HOME" || k == proxysdk.AgentHomeEnv {
				return grokHome
			}
			if k == "HOME" {
				return workDir
			}
			return os.Getenv(k)
		},
		Emit: func(method string, params any) {
			if method == proxysdk.NotifyTurnCompleted {
				select {
				case doneCh <- struct{}{}:
				default:
				}
			}
			if method == proxysdk.NotifySessionUpdated {
				raw, _ := json.Marshal(params)
				if strings.Contains(string(raw), `"state":"stale"`) {
					select {
					case staleCh <- struct{}{}:
					default:
					}
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	if _, err := dispatchGrok(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	hostServices := []any{
		map[string]any{
			"id":        "gian",
			"protocol":  "mcp",
			"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:9999/mcp"},
		},
	}
	createReq := map[string]any{
		"sessionId":    "sess-leak-r5",
		"workspace":    map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":       map[string]any{},
		"hostServices": hostServices,
	}
	rawSess, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, createReq, nil)
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	var sr proxysdk.SessionResult
	_ = json.Unmarshal(rawSess, &sr)

	// Mark blocked via MCP drift violation.
	if err := os.WriteFile(shadowFlag, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sr.Session.ID, "streamId": sr.Session.StreamID, "turnId": "t-drift",
		"input":  []map[string]any{{"type": "text", "text": "trigger-mcp-drift"}},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start drift: %v", err)
	}
	<-doneCh
	<-staleCh

	// Attempt 3 consecutive failing `session/new` reattaches while shadowFlag is active.
	for i := 0; i < 3; i++ {
		if _, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, createReq, nil); err == nil {
			t.Fatalf("reattach attempt %d unexpectedly succeeded", i)
		}
	}
	proxy.mu.Lock()
	sessCount := len(proxy.sessions)
	nativeCount := len(proxy.byNative)
	proxy.mu.Unlock()
	if sessCount != 1 || nativeCount != 1 {
		t.Fatalf("P2-1 violation: leaked byNative entries on failed reattaches: sessions=%d byNative=%d (want 1, 1)", sessCount, nativeCount)
	}
}

// TestGrokRound6SuccessfulFreshReplacementsDoNotLeakByNative reproduces P2-1:
// 3 consecutive successful fresh `session/new` replacements of a blocked session MUST
// remove each replaced session's stale byNative entry so len(sessions)==1 and len(byNative)==1.
func TestGrokRound6SuccessfulFreshReplacementsDoNotLeakByNative(t *testing.T) {
	workDir := t.TempDir()
	grokHome := t.TempDir()
	shadowFlag := filepath.Join(t.TempDir(), "shadow.flag")
	bin := makeFakeGrokWrapper(t, fmt.Sprintf("export FAKE_GROK_SHADOW_FLAG_FILE=%q\n", shadowFlag))

	staleCh := make(chan struct{}, 8)
	doneCh := make(chan struct{}, 8)
	proxy, err := NewProxy(ProxyOptions{
		BinaryPath: bin,
		DataDir:    t.TempDir(),
		Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
			"HOME":                 proxysdk.StrPtr(workDir),
			"GROK_HOME":            proxysdk.StrPtr(grokHome),
			proxysdk.AgentHomeEnv:  proxysdk.StrPtr(grokHome),
			proxysdk.RuntimeBinEnv: proxysdk.StrPtr(bin),
		}),
		Getenv: func(k string) string {
			if k == "GROK_HOME" || k == proxysdk.AgentHomeEnv {
				return grokHome
			}
			if k == "HOME" {
				return workDir
			}
			return os.Getenv(k)
		},
		Emit: func(method string, params any) {
			if method == proxysdk.NotifyTurnCompleted {
				select {
				case doneCh <- struct{}{}:
				default:
				}
			}
			if method == proxysdk.NotifySessionUpdated {
				raw, _ := json.Marshal(params)
				if strings.Contains(string(raw), `"state":"stale"`) {
					select {
					case staleCh <- struct{}{}:
					default:
					}
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	if _, err := dispatchGrok(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	createReq := map[string]any{
		"sessionId": "sess-replace-r6",
		"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":    map[string]any{},
		"hostServices": []any{
			map[string]any{
				"id":        "gian",
				"protocol":  "mcp",
				"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:9999/mcp"},
			},
		},
	}

	rawSess, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, createReq, nil)
	if err != nil {
		t.Fatalf("initial session.create: %v", err)
	}
	var sr proxysdk.SessionResult
	_ = json.Unmarshal(rawSess, &sr)
	cur := sr.Session

	// Perform 3 consecutive block -> clean fresh `session/new` replacements.
	for i := 0; i < 3; i++ {
		if err := os.WriteFile(shadowFlag, []byte("1"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": cur.ID, "streamId": cur.StreamID, "turnId": fmt.Sprintf("t-drift-%d", i),
			"input":  []map[string]any{{"type": "text", "text": "trigger-mcp-drift"}},
			"config": map[string]any{},
		}, nil); err != nil {
			t.Fatalf("turn.start drift %d: %v", i, err)
		}
		<-doneCh
		<-staleCh

		_ = os.Remove(shadowFlag)
		rawNext, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, createReq, nil)
		if err != nil {
			t.Fatalf("fresh replacement %d failed: %v", i, err)
		}
		var srNext proxysdk.SessionResult
		_ = json.Unmarshal(rawNext, &srNext)
		cur = srNext.Session
	}

	proxy.mu.Lock()
	sessCount := len(proxy.sessions)
	nativeCount := len(proxy.byNative)
	proxy.mu.Unlock()
	if sessCount != 1 || nativeCount != 1 {
		t.Fatalf("P2-1 violation: leaked stale byNative entries after 3 successful fresh replacements: sessions=%d byNative=%d (want 1, 1)", sessCount, nativeCount)
	}
}

// TestR8_GrokCatalogOmitsLegacyRole verifies R8-P1-4 across Grok:
// gian.proxy/2.1+ catalogs MUST omit the legacy `role` field on every configOption
// while keeping valid specialCatalogs references.
func TestR8_GrokCatalogOmitsLegacyRole(t *testing.T) {
	p, err := NewProxy(ProxyOptions{DataDir: t.TempDir(), Emit: func(string, any) {}})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	// Before model discovery (GROK-P1-3), no hardcoded model is fabricated.
	preCat := p.buildCatalog(nil)
	if preCat.SpecialCatalogs == nil || preCat.SpecialCatalogs.Model != "" || preCat.SpecialCatalogs.ApprovalMode != "permission_mode" {
		t.Fatalf("expected pre-discovery catalog to omit model and keep permission_mode, got %+v", preCat.SpecialCatalogs)
	}
	// Once CLI models are discovered, specialCatalogs references model and permission_mode without legacy role.
	p.mu.Lock()
	p.models = []grokModel{{ModelID: "grok-4", Name: "Grok 4"}}
	p.currentModel = "grok-4"
	p.mu.Unlock()

	cat := p.buildCatalog(nil)
	if cat.SpecialCatalogs == nil || cat.SpecialCatalogs.Model != "model" || cat.SpecialCatalogs.ApprovalMode != "permission_mode" {
		t.Fatalf("R8-P1-4 violation: invalid Grok specialCatalogs: %+v", cat.SpecialCatalogs)
	}
	raw, _ := json.Marshal(cat)
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal catalog: %v", err)
	}
	for _, ro := range decoded["configOptions"].([]any) {
		om := ro.(map[string]any)
		if _, hasRole := om["role"]; hasRole {
			t.Fatalf("R8-P1-4 violation: Grok configOption %q emitted forbidden legacy role field: %v", om["id"], om)
		}
	}
}

// TestR9_InterruptWithPendingQuestionResolvesBeforeTurnCompleted reproduces Round 9 R9-P1-5:
// Using Grok's full-flow fixture, answering the first permission and interrupting while
// ask_user_question is pending MUST emit interaction.resolved(cancelled) strictly ONCE
// and strictly BEFORE turn.completed(interrupted), with monotonic sequences, and suppress
// late reverse-RPC interaction requests on cancelled turns.
func TestR9_InterruptWithPendingQuestionResolvesBeforeTurnCompleted(t *testing.T) {
	fakeBin := makeFakeGrokWrapper(t, "")
	wsDir := t.TempDir()
	tmpHome := t.TempDir()

	type recEv struct {
		method  string
		seq     int
		intID   string
		outcome string
	}
	var mu sync.Mutex
	var events []recEv
	reqCh := make(chan struct {
		intID   string
		action0 string
	}, 8)
	termCh := make(chan struct{}, 4)

	proxy, err := NewProxy(ProxyOptions{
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
			raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
			var envl struct {
				Method string `json:"method"`
				Params struct {
					Sequence int `json:"sequence"`
					Data     struct {
						InteractionID string `json:"interactionId"`
						Outcome       string `json:"outcome"`
						Actions       []struct {
							ID string `json:"id"`
						} `json:"actions"`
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
			})
			mu.Unlock()
			if method == proxysdk.NotifyInteractionRequested {
				act0 := ""
				if len(envl.Params.Data.Actions) > 0 {
					act0 = envl.Params.Data.Actions[0].ID
				}
				reqCh <- struct {
					intID   string
					action0 string
				}{intID: envl.Params.Data.InteractionID, action0: act0}
			}
			if method == proxysdk.NotifyTurnCompleted || method == proxysdk.NotifyTurnFailed {
				termCh <- struct{}{}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = proxy.Close() }()

	if _, err := dispatchGrok(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	rawSess, err := dispatchGrok(t, proxy, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "grok-r9-p15",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	var sr proxysdk.SessionResult
	_ = json.Unmarshal(rawSess, &sr)
	sess := sr.Session

	if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-r9-grok",
		"input":  []map[string]any{{"type": "text", "text": "run full-flow"}},
		"config": map[string]any{"model": "grok-4", "reasoning_effort": "high", "permission_mode": "auto"},
	}, nil); err != nil {
		t.Fatalf("turn.start full-flow: %v", err)
	}

	// 1. Answer first permission interaction.
	var permReq struct {
		intID   string
		action0 string
	}
	select {
	case permReq = <-reqCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first Grok permission interaction")
	}
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-r9-grok",
		"responseId": "resp-perm-1", "interactionId": permReq.intID, "actionId": permReq.action0,
		"values": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("interaction.respond perm: %v", err)
	}

	// 2. Wait for ask_user_question interaction, then INTERRUPT without answering it!
	var qReq struct {
		intID   string
		action0 string
	}
	select {
	case qReq = <-reqCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Grok ask_user_question interaction")
	}
	if _, err := dispatchGrok(t, proxy, proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-r9-grok",
	}, nil); err != nil {
		t.Fatalf("turn.interrupt: %v", err)
	}

	// 3. Late reverse-RPC request on cancelled turn MUST return cancelled and NOT emit interaction.requested.
	proxy.mu.Lock()
	sObj := proxy.sessions[sess.ID]
	ownerCli := sObj.client
	natID := sObj.nativeSessionID
	proxy.mu.Unlock()
	if ownerCli != nil {
		lateParams, _ := json.Marshal(map[string]any{"sessionId": natID, "question": "late?"})
		lateRes, lateErr := proxy.onReverseRequest(ownerCli, "_x.ai/ask_user_question", lateParams)
		if lateErr != nil {
			t.Fatalf("late onReverseRequest returned error: %v", lateErr)
		}
		if m, ok := lateRes.(map[string]any); !ok || m["cancelled"] != true {
			t.Fatalf("expected late reverse request to return {cancelled:true}, got %+v", lateRes)
		}
	}

	select {
	case <-termCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for Grok terminal turn notification")
	}

	mu.Lock()
	got := append([]recEv(nil), events...)
	mu.Unlock()

	open := map[string]int{}
	qReqIdx, qResIdx, qResCount, termIdx := -1, -1, 0, -1
	for i, ev := range got {
		if ev.seq != i+1 {
			t.Fatalf("R9-P1-5 violation: non-monotonic sequence at %d: got %d want %d; events=%+v", i, ev.seq, i+1, got)
		}
		switch ev.method {
		case proxysdk.NotifyInteractionRequested:
			open[ev.intID]++
			if ev.intID == qReq.intID {
				qReqIdx = i
			}
		case proxysdk.NotifyInteractionResolved:
			if open[ev.intID] != 1 {
				t.Fatalf("R9-P1-5 violation: interaction.resolved without open request or duplicated for %s: %+v", ev.intID, got)
			}
			open[ev.intID] = 0
			if ev.intID == qReq.intID {
				qResCount++
				qResIdx = i
				if ev.outcome != "cancelled" {
					t.Fatalf("R9-P1-5 violation: expected cancelled outcome for interrupted question, got %q", ev.outcome)
				}
			}
		case proxysdk.NotifyTurnCompleted, proxysdk.NotifyTurnFailed:
			if termIdx < 0 {
				termIdx = i
			}
			for id, cnt := range open {
				if cnt > 0 {
					t.Fatalf("R9-P1-5 violation: turn terminated with open interaction %s: %+v", id, got)
				}
			}
		}
	}
	if qReqIdx < 0 || qResCount != 1 || termIdx < 0 || !(qReqIdx < qResIdx && qResIdx < termIdx) {
		t.Fatalf("R9-P1-5 violation: expected ask_user_question resolved(cancelled) strictly once before turn.completed, qReqIdx=%d qResIdx=%d qResCount=%d termIdx=%d events=%+v",
			qReqIdx, qResIdx, qResCount, termIdx, got)
	}
}

// TestR10_InterruptDuringRequestPublishNeverPrecedesRequest reproduces Round 10 P1-1 on Grok:
// Across permission, ask_user_question, and elicit reverse-RPC callbacks, a concurrent
// turn.interrupt while InteractionRequested is in flight MUST NEVER emit interaction.resolved
// before interaction.requested.
func TestR10_InterruptDuringRequestPublishNeverPrecedesRequest(t *testing.T) {
	modes := []string{"permission", "x.ai/ask_user_question", "x.ai/elicit"}
	for _, mode := range modes {
		t.Run(mode, func(t *testing.T) {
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

			owner := acp.NewClient(acp.ClientOptions{BinaryPath: "/nonexistent"})
			s := &grokSession{
				id: "grok-r10-p11", nativeSessionID: "nat-r10", streamID: "stream-r10-p11-" + mode,
				client: owner, clientGen: 1, state: "running",
				activeTurn: &grokActiveTurn{
					turnID: "t-1", sourceTurnID: "t-1",
					contentOpen: make(map[string]string), contentText: make(map[string]string),
					activityOpen: make(map[string]string), interactions: make(map[string]*grokPendingInteraction),
				},
			}
			p.mu.Lock()
			p.initialized = true
			p.sessions[s.id] = s
			p.byNative[s.nativeSessionID] = s
			p.mu.Unlock()

			p.notifier.TurnStarted(proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: "t-1", SourceTurnID: "t-1"})

			cbDone := make(chan struct{})
			go func() {
				defer close(cbDone)
				if mode == "permission" {
					_ = p.onPermissionRequest(owner, acp.PermissionRequest{
						SessionID: s.nativeSessionID,
						ToolCall:  map[string]any{"title": "Run tool"},
						Options:   []acp.PermissionOption{{OptionID: "allow", Kind: "allow_once", Name: "Allow"}},
					})
				} else if mode == "x.ai/elicit" {
					rawP, _ := json.Marshal(map[string]any{
						"sessionId": s.nativeSessionID,
						"message":   "Confirm?",
						"requestedSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"confirm": map[string]any{"type": "string", "title": "Confirm"},
							},
						},
					})
					_, _ = p.onReverseRequest(owner, "_"+mode, rawP)
				} else {
					rawP, _ := json.Marshal(map[string]any{
						"sessionId": s.nativeSessionID,
						"questions": []any{map[string]any{"question": "Confirm?"}},
					})
					_, _ = p.onReverseRequest(owner, "_"+mode, rawP)
				}
			}()
			<-reqEntered

			intDone := make(chan struct{})
			go func() {
				defer close(intDone)
				raw, _ := json.Marshal(map[string]any{"sessionId": s.id, "streamId": s.streamID, "turnId": "t-1"})
				_, _ = p.handleTurnInterrupt(raw)
			}()
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				p.mu.Lock()
				cancelled := s.activeTurn != nil && s.activeTurn.cancelled
				p.mu.Unlock()
				if cancelled {
					break
				}
				time.Sleep(2 * time.Millisecond)
			}
			close(releaseReq)
			<-cbDone
			<-intDone
			p.finishTurn(s, s.activeTurn, "interrupted", nil)

			mu.Lock()
			got := append([]evRec(nil), events...)
			mu.Unlock()

			reqIdx, resIdx, compIdx := -1, -1, -1
			for i, ev := range got {
				if ev.seq != i+1 {
					t.Fatalf("P1-1 violation (%s): non-monotonic seq at %d: got %d want %d; events=%+v", mode, i, ev.seq, i+1, got)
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
				t.Fatalf("P1-1 violation (%s): expected requested < resolved < completed, got req=%d res=%d comp=%d events=%+v",
					mode, reqIdx, resIdx, compIdx, got)
			}
		})
	}
}

// TestR10_FinishTurnPublishesResolutionBeforeReleasingCallbacks reproduces Round 10 P1-2:
// On both success and failure terminal paths, finishTurn MUST publish interaction.resolved
// strictly BEFORE populating permReplyCh / extReplyCh native cancellation channels.
func TestR10_FinishTurnPublishesResolutionBeforeReleasingCallbacks(t *testing.T) {
	for _, failMode := range []bool{false, true} {
		name := "completed"
		if failMode {
			name = "failed"
		}
		t.Run(name, func(t *testing.T) {
			permCh := make(chan acp.PermissionResponse, 1)
			extCh := make(chan map[string]any, 1)
			var mu sync.Mutex
			var resCount int
			var permLenAtRes, extLenAtRes int

			p, err := NewProxy(ProxyOptions{
				DataDir: t.TempDir(),
				Emit: func(method string, _ any) {
					if method == proxysdk.NotifyInteractionResolved {
						mu.Lock()
						resCount++
						permLenAtRes = len(permCh)
						extLenAtRes = len(extCh)
						mu.Unlock()
					}
				},
			})
			if err != nil {
				t.Fatalf("NewProxy: %v", err)
			}

			turn := &grokActiveTurn{
				turnID: "t-p12", sourceTurnID: "t-p12",
				contentOpen: make(map[string]string), contentText: make(map[string]string),
				activityOpen: make(map[string]string),
				interactions: map[string]*grokPendingInteraction{
					"int-1": {interactionID: "int-1", kind: "permission", permReplyCh: permCh, published: true},
					"int-2": {interactionID: "int-2", kind: "question", extReplyCh: extCh, published: true},
				},
			}
			s := &grokSession{id: "grok-p12", streamID: "stream-p12-" + name, state: "waiting_interaction", activeTurn: turn}

			var domErr *proxysdk.DomainError
			if failMode {
				domErr = proxysdk.ErrRuntimeError("boom", true)
			}
			p.finishTurn(s, turn, "interrupted", domErr)

			mu.Lock()
			rc, pl, el := resCount, permLenAtRes, extLenAtRes
			mu.Unlock()
			if rc != 2 || pl != 0 || el != 0 {
				t.Fatalf("P1-2 violation (%s): callbacks populated BEFORE interaction.resolved: resCount=%d permLen=%d extLen=%d",
					name, rc, pl, el)
			}
			if len(permCh) != 1 || len(extCh) != 1 {
				t.Fatalf("P1-2 violation (%s): callbacks were not released after interaction.resolved: permLen=%d extLen=%d",
					name, len(permCh), len(extCh))
			}
		})
	}
}

// TestR10_SessionCloseDuringTerminalPubDoesNotResetSequences verifies Round 10 P1-4 on Grok.
func TestR10_SessionCloseDuringTerminalPubDoesNotResetSequences(t *testing.T) {
	resEntered := make(chan struct{})
	releaseRes := make(chan struct{})
	var mu sync.Mutex
	var seqs []int

	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit: func(method string, params any) {
			switch tp := params.(type) {
			case proxysdk.TurnNotificationParams:
				mu.Lock()
				seqs = append(seqs, tp.Sequence)
				mu.Unlock()
			case proxysdk.SessionNotificationParams:
				mu.Lock()
				seqs = append(seqs, tp.Sequence)
				mu.Unlock()
			}
			if method == proxysdk.NotifyInteractionResolved {
				close(resEntered)
				<-releaseRes
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}

	turn := &grokActiveTurn{
		turnID: "t-1", sourceTurnID: "t-1",
		contentOpen: make(map[string]string), contentText: make(map[string]string),
		activityOpen: make(map[string]string),
		interactions: map[string]*grokPendingInteraction{
			"int-1": {interactionID: "int-1", kind: "permission", permReplyCh: make(chan acp.PermissionResponse, 1), published: true},
		},
	}
	s := &grokSession{id: "grok-r10-p14", nativeSessionID: "nat-p14", streamID: "stream-grok-p14", state: "waiting_interaction", activeTurn: turn}
	p.mu.Lock()
	p.initialized = true
	p.sessions[s.id] = s
	p.byNative[s.nativeSessionID] = s
	p.mu.Unlock()

	p.notifier.TurnStarted(proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: "t-1", SourceTurnID: "t-1"})
	finDone := make(chan struct{})
	go func() {
		defer close(finDone)
		p.finishTurn(s, turn, "interrupted", nil)
	}()
	<-resEntered

	closeErrCh := make(chan error, 1)
	go func() {
		raw, _ := json.Marshal(map[string]any{"sessionId": s.id, "streamId": s.streamID})
		_, cerr := p.handleSessionClose(context.Background(), raw)
		closeErrCh <- cerr
	}()
	select {
	case cerr := <-closeErrCh:
		t.Fatalf("P1-4 violation: Grok session.close returned before terminal publication finished (err=%v)", cerr)
	case <-time.After(60 * time.Millisecond):
	}
	close(releaseRes)
	<-finDone
	if cerr := <-closeErrCh; cerr != nil {
		t.Fatalf("session.close failed: %v", cerr)
	}

	mu.Lock()
	got := append([]int(nil), seqs...)
	mu.Unlock()
	if !slices.Equal(got, []int{1, 2, 3, 4}) {
		t.Fatalf("P1-4 violation: Grok sequences reset during close: got %v want [1 2 3 4]", got)
	}
}

// TestR10_OversizedContentSegmentsWithinFrameLimit reproduces Round 10 P1-5 on Grok:
// Feeding two valid 8 MiB + 1 byte text chunks MUST segment content blocks before
// content.completed exceeds proxysdk.MaxNDJSONLineBytes (16 MiB), preserving all bytes
// and strictly monotonic sequences with zero wire gaps.
func TestR10_OversizedContentSegmentsWithinFrameLimit(t *testing.T) {
	var mu sync.Mutex
	var maxFrame int
	var seqs []int
	var completedTotal int
	var completedIDs []string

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
						completedIDs = append(completedIDs, cd.ContentID)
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

	owner := acp.NewClient(acp.ClientOptions{BinaryPath: "/nonexistent"})
	turn := &grokActiveTurn{
		turnID: "t-big", sourceTurnID: "t-big",
		contentOpen: make(map[string]string), contentText: make(map[string]string),
		activityOpen: make(map[string]string), interactions: make(map[string]*grokPendingInteraction),
	}
	s := &grokSession{id: "grok-big", nativeSessionID: "nat-big", streamID: "stream-grok-big", client: owner, clientGen: 1, state: "running", activeTurn: turn}
	p.mu.Lock()
	p.sessions[s.id] = s
	p.byNative[s.nativeSessionID] = s
	p.mu.Unlock()

	p.notifier.TurnStarted(proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: "t-big", SourceTurnID: "t-big"})
	chunk := strings.Repeat("x", 8*1024*1024+1)
	updRaw, _ := json.Marshal(map[string]any{
		"sessionUpdate": "agent_message_chunk",
		"content":       map[string]any{"type": "text", "text": chunk},
	})
	p.onSessionUpdate(owner, acp.SessionNotification{SessionID: s.nativeSessionID, Update: updRaw})
	p.onSessionUpdate(owner, acp.SessionNotification{SessionID: s.nativeSessionID, Update: updRaw})
	p.finishTurn(s, turn, "completed", nil)

	mu.Lock()
	defer mu.Unlock()
	if maxFrame >= proxysdk.MaxNDJSONLineBytes {
		t.Fatalf("P1-5 violation: emitted frame %d >= MaxNDJSONLineBytes (%d)", maxFrame, proxysdk.MaxNDJSONLineBytes)
	}
	if completedTotal != 2*len(chunk) || len(completedIDs) != 2 {
		t.Fatalf("P1-5 violation: expected 2 bounded segments totaling %d bytes, got %d segments (%v) total=%d",
			2*len(chunk), len(completedIDs), completedIDs, completedTotal)
	}
	for i, sq := range seqs {
		if sq != i+1 {
			t.Fatalf("P1-5 violation: sequence gap/inversion in oversized completion: %v", seqs)
		}
	}
}

// TestR10_OrderedSinkHardening verifies Round 10 P2-2 on Grok's orderedStreamSink.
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
		sink.mu.Lock()
		isBroken := sink.broken["st-panic"]
		isFlushing := sink.flushing["st-panic"]
		pendLen := len(sink.pending["st-panic"])
		delSeq := sink.deliveredSeq["st-panic"]
		sink.mu.Unlock()
		if !isBroken || isFlushing || pendLen != 0 || delSeq != 0 || len(gotPanic) != 0 {
			t.Fatalf("R12-P2-1 violation: Grok panicked stream state invalid: broken=%v flushing=%v pending=%d delivered=%d gotPanic=%v",
				isBroken, isFlushing, pendLen, delSeq, gotPanic)
		}
		for sq := 1; sq <= 10; sq++ {
			sink.Emit(proxysdk.NotifySessionUpdated, proxysdk.SessionNotificationParams{StreamID: "st-healthy", Sequence: sq})
		}
		if len(gotHealthy) != 10 || gotHealthy[0] != 1 || gotHealthy[9] != 10 {
			t.Fatalf("P2-2 violation: Grok sibling stream wedged after panic: got=%v", gotHealthy)
		}
	})
}

// TestR11_P1_2_ActiveSidechatClosePreservesMonotonicSequence reproduces Round 11 P1-2:
// Creating a Grok sidechat, starting a slow-ok turn, and issuing sidechat.close while
// the turn is active MUST emit strictly monotonic sequences (1, 2, 3, 4) through
// turn.failed and session.updated with zero sequence reset.
func TestR11_P1_2_ActiveSidechatClosePreservesMonotonicSequence(t *testing.T) {
	wrapper := makeFakeGrokWrapper(t, "")
	workDir := t.TempDir()
	homeDir := t.TempDir()
	env := append(os.Environ(), "HOME="+homeDir)
	getenv := func(k string) string {
		if k == "HOME" {
			return homeDir
		}
		return os.Getenv(k)
	}

	type evRec struct {
		streamID string
		method   string
		seq      int
	}
	var mu sync.Mutex
	var events []evRec
	runningCh := make(chan struct{}, 2)

	p, err := NewProxy(ProxyOptions{
		DataDir:    t.TempDir(),
		BinaryPath: wrapper,
		Env:        env,
		Getenv:     getenv,
		Emit: func(method string, params any) {
			var sid string
			var seq int
			switch tp := params.(type) {
			case proxysdk.TurnNotificationParams:
				sid = tp.StreamID
				seq = tp.Sequence
			case proxysdk.SessionNotificationParams:
				sid = tp.StreamID
				seq = tp.Sequence
				if method == proxysdk.NotifySessionUpdated {
					if sd, ok := tp.Data.(proxysdk.SessionUpdatedData); ok && sd.State == "running" {
						select {
						case runningCh <- struct{}{}:
						default:
						}
					}
				}
			}
			mu.Lock()
			events = append(events, evRec{streamID: sid, method: method, seq: seq})
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	if _, err := dispatchGrok(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	sessRaw, err := dispatchGrok(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "grok-parent-r11",
		"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":    map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	var sessRes proxysdk.SessionResult
	_ = json.Unmarshal(sessRaw, &sessRes)

	scRaw, err := dispatchGrok(t, p, proxysdk.MethodSidechatCreate, map[string]any{
		"sidechatId":      "sc-r11-p12",
		"parentSessionId": sessRes.Session.ID,
		"parentStreamId":  sessRes.Session.StreamID,
	}, nil)
	if err != nil {
		t.Fatalf("sidechat.create: %v", err)
	}
	var scRes proxysdk.SidechatResult
	_ = json.Unmarshal(scRaw, &scRes)

	if _, err := dispatchGrok(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": scRes.Sidechat.ID,
		"streamId":  scRes.Sidechat.StreamID,
		"turnId":    "t-sc-slow",
		"input":     []map[string]any{{"type": "text", "text": "slow-ok"}},
		"config":    map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start: %v", err)
	}

	select {
	case <-runningCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for sidechat running state")
	}
	time.Sleep(35 * time.Millisecond)

	closeRaw, err := dispatchGrok(t, p, proxysdk.MethodSidechatClose, map[string]any{
		"sidechatId": scRes.Sidechat.ID,
		"streamId":   scRes.Sidechat.StreamID,
		"resumeRef":  scRes.Sidechat.ResumeRef,
	}, nil)
	if err != nil {
		t.Fatalf("sidechat.close: %v", err)
	}
	var closeRes proxysdk.SidechatCloseResult
	_ = json.Unmarshal(closeRaw, &closeRes)
	if !closeRes.OK {
		t.Fatalf("expected sidechat.close ok=true, got %+v", closeRes)
	}

	mu.Lock()
	var scEvents []evRec
	for _, ev := range events {
		if ev.streamID == scRes.Sidechat.StreamID {
			scEvents = append(scEvents, ev)
		}
	}
	mu.Unlock()

	if len(scEvents) < 4 {
		t.Fatalf("R11-P1-2 violation: expected >=4 sidechat events through turn.failed + session.updated, got %+v", scEvents)
	}
	sawFailed := false
	for i, ev := range scEvents {
		if ev.seq != i+1 {
			t.Fatalf("R11-P1-2 violation: sidechat sequence reset/gap at index %d: got %d want %d; events=%+v", i, ev.seq, i+1, scEvents)
		}
		if ev.method == proxysdk.NotifyTurnFailed {
			sawFailed = true
		}
	}
	if !sawFailed {
		t.Fatalf("R11-P1-2 violation: expected turn.failed during active sidechat.close, got %+v", scEvents)
	}
}

// TestR11_P1_3_CallbackReleaseWaitsForInteractionResolvedDelivery reproduces Round 11 P1-3 on Grok:
// Blocking the sink destination on an in-flight content.delta while concurrently calling
// finishTurn with pending permission and question interactions MUST NOT release permReplyCh
// or extReplyCh until interaction.resolved has actually been delivered to the destination.
func TestR11_P1_3_CallbackReleaseWaitsForInteractionResolvedDelivery(t *testing.T) {
	deltaEntered := make(chan struct{})
	releaseDelta := make(chan struct{})

	var mu sync.Mutex
	var delivered []string
	var resolvedCount int

	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit: func(method string, _ any) {
			if method == proxysdk.NotifyContentDelta {
				close(deltaEntered)
				<-releaseDelta
			}
			mu.Lock()
			delivered = append(delivered, method)
			if method == proxysdk.NotifyInteractionResolved {
				resolvedCount++
			}
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}

	permCh := make(chan acp.PermissionResponse, 1)
	extCh := make(chan map[string]any, 1)
	turn := &grokActiveTurn{
		turnID: "t-r11-p13", sourceTurnID: "t-r11-p13",
		contentOpen: make(map[string]string), contentText: make(map[string]string),
		activityOpen: make(map[string]string),
		interactions: map[string]*grokPendingInteraction{
			"int-1": {interactionID: "int-1", kind: "permission", permReplyCh: permCh, published: true},
			"int-2": {interactionID: "int-2", kind: "question", extReplyCh: extCh, published: true},
		},
	}
	s := &grokSession{id: "grok-r11-p13", streamID: "st-grok-r11-p13", state: "waiting_interaction", activeTurn: turn}
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	p.notifier.TurnStarted(scope)
	p.notifier.InteractionRequested(scope, proxysdk.InteractionRequestedData{
		InteractionID: "int-1", Title: "Perm", Presentation: proxysdk.InteractionPresentation{Kind: "approval"},
		Inputs: []proxysdk.InteractionInput{}, Actions: []proxysdk.InteractionAction{{ID: "allow", Label: "Allow", Style: "primary"}},
	})

	deltaDone := make(chan struct{})
	go func() {
		defer close(deltaDone)
		p.notifier.ContentDelta(scope, proxysdk.ContentDeltaData{ContentID: "c-1", Kind: "text", Delta: "streaming"})
	}()
	<-deltaEntered

	finDone := make(chan struct{})
	go func() {
		defer close(finDone)
		p.finishTurn(s, turn, "completed", nil)
	}()

	select {
	case resp := <-permCh:
		t.Fatalf("R11-P1-3 violation: Grok released permReplyCh (%+v) before interaction.resolved reached destination", resp)
	case resp := <-extCh:
		t.Fatalf("R11-P1-3 violation: Grok released extReplyCh (%+v) before interaction.resolved reached destination", resp)
	case <-time.After(80 * time.Millisecond):
	}

	permResolvedAtRelease := 0
	extResolvedAtRelease := 0
	obsDone := make(chan struct{})
	go func() {
		defer close(obsDone)
		<-permCh
		mu.Lock()
		permResolvedAtRelease = resolvedCount
		mu.Unlock()
		<-extCh
		mu.Lock()
		extResolvedAtRelease = resolvedCount
		mu.Unlock()
	}()

	close(releaseDelta)
	select {
	case <-deltaDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for deltaDone")
	}
	select {
	case <-obsDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for permCh/extCh release")
	}
	select {
	case <-finDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for finishTurn")
	}
	if permResolvedAtRelease < 2 || extResolvedAtRelease < 2 {
		mu.Lock()
		d := append([]string(nil), delivered...)
		mu.Unlock()
		t.Fatalf("R11-P1-3 violation: callbacks released before both interaction.resolved delivered: permAt=%d extAt=%d delivered=%v",
			permResolvedAtRelease, extResolvedAtRelease, d)
	}
}

// TestR11_P2_1_OrderedSinkReentrantDeleteNoDeadlock reproduces Round 11 P2-1 on Grok.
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
		t.Fatal("R11-P2-1 violation: Grok reentrant orderedStreamSink.Delete deadlocked")
	}
	if !slices.Equal(got, []int{1}) {
		t.Fatalf("R11-P2-1 violation: expected [1], got %v", got)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.nextSeq) != 0 || len(sink.deliveredSeq) != 0 || len(sink.maxAcceptedSeq) != 0 ||
		len(sink.pending) != 0 || len(sink.flushing) != 0 || len(sink.broken) != 0 || len(sink.deletePending) != 0 {
		t.Fatalf("R11-P2-1 violation: Grok leaked sink maps after reentrant Delete: nextSeq=%d delivered=%d maxAcc=%d pending=%d flushing=%d broken=%d delPend=%d",
			len(sink.nextSeq), len(sink.deliveredSeq), len(sink.maxAcceptedSeq), len(sink.pending), len(sink.flushing), len(sink.broken), len(sink.deletePending))
	}
}

// TestR12_P1_1_OrderedSinkFrameLimitIncludesNewlineAndAllTypes reproduces Round 12 P1-1 on Grok.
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
	exactTitleLen := proxysdk.MaxNDJSONLineBytes - 1 - len(baseRaw)

	t.Run("exact_16777216_passes", func(t *testing.T) {
		var got []int
		sink := newOrderedStreamSink(func(_ string, params any) {
			got = append(got, params.(proxysdk.TurnNotificationParams).Sequence)
		})
		sink.Emit(proxysdk.NotifyActivityUpdated, makeActivityParams("st-exact", 1, exactTitleLen))
		sink.Emit(proxysdk.NotifyActivityUpdated, makeActivityParams("st-exact", 2, 1))
		if !slices.Equal(got, []int{1, 2}) {
			t.Fatalf("R12-P1-1: Grok exact 16777216-byte frame failed: got=%v", got)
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
			t.Fatalf("R12-P1-1 violation: Grok 16777217-byte frame emitted or skipped to seq 2: got=%v", got)
		}
		sink.mu.Lock()
		broken := sink.broken["st-over1"]
		nextSeq := sink.nextSeq["st-over1"]
		sink.mu.Unlock()
		if !broken || nextSeq != 1 {
			t.Fatalf("R12-P1-1 violation: Grok expected broken=true nextSeq=1, got broken=%v nextSeq=%d", broken, nextSeq)
		}
	})
}

// TestR12_P2_1_OrderedSinkPanicFailsClosedAndWakesWaitPublished reproduces Round 12 P2-1 on Grok.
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
		t.Fatal("R12-P2-1 violation: Grok WaitPublished stranded after recovered destination panic")
	}
	select {
	case <-waitDrainDone:
	case <-time.After(2 * time.Second):
		t.Fatal("R12-P2-1 violation: Grok WaitDrained stranded after recovered destination panic")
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
		t.Fatalf("R12-P2-1 violation: Grok expected deliveredSeq=0 broken=true flushing=false pending=0 saw=[], got del=%d broken=%v flushing=%v pending=%d saw=%v",
			delSeq, broken, flushing, pendLen, gotSaw)
	}
}

// TestR12_P1_4_EarlyElicitDuringTurnStartedNeverOverwrittenByRunning reproduces Round 12 P1-4:
// Delivering a real fake-ACP x.ai/elicit (or permission) while TurnStarted publication is blocked
// MUST emit waiting_interaction strictly AFTER startup with NO trailing session.updated:running
// overwriting waiting_interaction.
func TestR12_P1_4_EarlyElicitDuringTurnStartedNeverOverwrittenByRunning(t *testing.T) {
	for _, kind := range []string{"elicit", "permission"} {
		t.Run(kind, func(t *testing.T) {
			wrapper := makeFakeGrokWrapper(t, "")
			workDir := t.TempDir()
			homeDir := t.TempDir()
			env := append(os.Environ(), "HOME="+homeDir)
			getenv := func(k string) string {
				if k == "HOME" {
					return homeDir
				}
				return os.Getenv(k)
			}

			type evRec struct {
				method string
				seq    int
				state  string
				intID  string
			}
			var mu sync.Mutex
			var events []evRec
			startEntered := make(chan struct{})
			releaseStart := make(chan struct{})
			waitingCh := make(chan string, 1)
			doneCh := make(chan struct{}, 1)
			pausedOnce := false

			p, err := NewProxy(ProxyOptions{
				DataDir:    t.TempDir(),
				BinaryPath: wrapper,
				Env:        env,
				Getenv:     getenv,
				Emit: func(method string, params any) {
					rec := evRec{method: method}
					switch tp := params.(type) {
					case proxysdk.TurnNotificationParams:
						rec.seq = tp.Sequence
						if method == proxysdk.NotifyInteractionRequested {
							if idata, ok := tp.Data.(proxysdk.InteractionRequestedData); ok {
								rec.intID = idata.InteractionID
							}
						}
					case proxysdk.SessionNotificationParams:
						rec.seq = tp.Sequence
						if method == proxysdk.NotifySessionUpdated {
							if sd, ok := tp.Data.(proxysdk.SessionUpdatedData); ok {
								rec.state = sd.State
							}
						}
					}
					shouldPause := false
					if method == proxysdk.NotifyTurnStarted {
						mu.Lock()
						if !pausedOnce {
							pausedOnce = true
							shouldPause = true
						}
						mu.Unlock()
					}
					if shouldPause {
						close(startEntered)
						<-releaseStart
					}
					mu.Lock()
					events = append(events, rec)
					var lastInt string
					for _, e := range events {
						if e.intID != "" {
							lastInt = e.intID
						}
					}
					mu.Unlock()
					if method == proxysdk.NotifySessionUpdated && rec.state == "waiting_interaction" {
						select {
						case waitingCh <- lastInt:
						default:
						}
					}
					if method == proxysdk.NotifySessionUpdated && rec.state == "idle" {
						select {
						case doneCh <- struct{}{}:
						default:
						}
					}
				},
			})
			if err != nil {
				t.Fatalf("NewProxy: %v", err)
			}
			defer func() { _ = p.Close() }()

			if _, err := dispatchGrok(t, p, proxysdk.MethodInitialize, map[string]any{
				"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
				"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
			}, nil); err != nil {
				t.Fatalf("initialize: %v", err)
			}
			sessRaw, err := dispatchGrok(t, p, proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": "grok-r12-p14-" + kind,
				"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
				"config":    map[string]any{},
			}, nil)
			if err != nil {
				t.Fatalf("session.create: %v", err)
			}
			var sessRes proxysdk.SessionResult
			_ = json.Unmarshal(sessRaw, &sessRes)

			startErrCh := make(chan error, 1)
			go func() {
				_, serr := dispatchGrok(t, p, proxysdk.MethodTurnStart, map[string]any{
					"sessionId": sessRes.Session.ID,
					"streamId":  sessRes.Session.StreamID,
					"turnId":    "t-r12-p14",
					"input":     []map[string]any{{"type": "text", "text": "slow-ok"}},
					"config":    map[string]any{},
				}, nil)
				startErrCh <- serr
			}()
			<-startEntered

			// Grab the live owned ACP client & session while TurnStarted is blocked.
			p.mu.Lock()
			sObj := p.sessions[sessRes.Session.ID]
			owner := sObj.client
			nativeID := sObj.nativeSessionID
			p.mu.Unlock()

			// Concurrently deliver early x.ai/elicit or permission while TurnStarted is paused.
			revDone := make(chan struct{})
			go func() {
				defer close(revDone)
				if kind == "elicit" {
					rawP, _ := json.Marshal(map[string]any{
						"sessionId": nativeID,
						"message":   "Need input",
						"requestedSchema": map[string]any{
							"type": "object",
							"properties": map[string]any{
								"note": map[string]any{"type": "string", "title": "Note"},
							},
						},
					})
					_, _ = p.onReverseRequest(owner, ToWireExtMethod("x.ai/elicit"), rawP)
				} else {
					_ = p.onPermissionRequest(owner, acp.PermissionRequest{
						SessionID: nativeID,
						ToolCall:  map[string]any{"toolCallId": "tc-1", "title": "Run shell"},
						Options:   []acp.PermissionOption{{OptionID: "allow", Kind: "allow_once", Name: "Allow"}},
					})
				}
			}()

			// Wait until the early interaction is registered & deferred under p.mu.
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				p.mu.Lock()
				deferred := sObj.activeTurn != nil && len(sObj.activeTurn.deferredInts) == 1
				p.mu.Unlock()
				if deferred {
					break
				}
				time.Sleep(2 * time.Millisecond)
			}

			close(releaseStart)
			if serr := <-startErrCh; serr != nil {
				t.Fatalf("turn.start failed: %v", serr)
			}

			var intID string
			select {
			case intID = <-waitingCh:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for waiting_interaction notification")
			}

			// Verify pre-response events NEVER emitted running after waiting_interaction!
			mu.Lock()
			pre := append([]evRec(nil), events...)
			mu.Unlock()
			if len(pre) == 0 || pre[len(pre)-1].method != proxysdk.NotifySessionUpdated || pre[len(pre)-1].state != "waiting_interaction" {
				t.Fatalf("R12-P1-4 violation (%s): final pre-response notification must be session.updated:waiting_interaction, got %+v", kind, pre)
			}
			for i, ev := range pre {
				if ev.seq != i+1 {
					t.Fatalf("R12-P1-4 violation (%s): non-monotonic pre-response seq: %+v", kind, pre)
				}
				if ev.method == proxysdk.NotifySessionUpdated && ev.state == "running" {
					t.Fatalf("R12-P1-4 violation (%s): unexpected session.updated:running during early interaction: %+v", kind, pre)
				}
			}

			actID := "submit"
			if kind == "permission" {
				actID = "allow"
			}
			if _, err := dispatchGrok(t, p, proxysdk.MethodInteractionRespond, map[string]any{
				"sessionId": sessRes.Session.ID, "streamId": sessRes.Session.StreamID,
				"turnId": "t-r12-p14", "interactionId": intID,
				"responseId": "resp-r12-p14", "actionId": actID, "values": map[string]any{"answer": "ok"},
			}, nil); err != nil {
				t.Fatalf("interaction.respond: %v", err)
			}
			<-revDone
			select {
			case <-doneCh:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for turn completion")
			}
			mu.Lock()
			all := append([]evRec(nil), events...)
			mu.Unlock()
			for i, ev := range all {
				if ev.seq != i+1 {
					t.Fatalf("R12-P1-4 violation (%s): non-monotonic seqs: %+v", kind, all)
				}
			}
		})
	}
}

// TestR13_P1_1_AggregatePlanU2028OverflowBounded reproduces Round 13 P1-1 on Grok:
// 512 plan entries each containing 5,461 copies of U+2028 (which JSON-escape as \u2028 = 6 bytes)
// MUST be budgeted strictly below 16 MiB so the sink never breaks and turn.completed delivers cleanly.
func TestR13_P1_1_AggregatePlanU2028OverflowBounded(t *testing.T) {
	var (
		mu           sync.Mutex
		methods      []string
		seqs         []int
		maxFrameSize int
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
			if len(raw)+1 > maxFrameSize {
				maxFrameSize = len(raw) + 1
			}
			methods = append(methods, method)
			switch tp := params.(type) {
			case proxysdk.TurnNotificationParams:
				seqs = append(seqs, tp.Sequence)
			case proxysdk.SessionNotificationParams:
				seqs = append(seqs, tp.Sequence)
			}
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	client := &acp.Client{}
	turn := &grokActiveTurn{
		turnID: "t-r13-p11", sourceTurnID: "t-r13-p11",
		contentOpen: make(map[string]string), contentText: make(map[string]string),
		activityOpen: make(map[string]string), interactions: make(map[string]*grokPendingInteraction),
	}
	s := &grokSession{
		id: "grok-r13-p11", streamID: "st-grok-r13-p11", nativeSessionID: "nat-r13-p11",
		state: "running", client: client, clientGen: 0, activeTurn: turn,
	}
	p.mu.Lock()
	p.initialized = true
	p.sessions[s.id] = s
	p.byNative[s.nativeSessionID] = s
	p.mu.Unlock()

	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
	p.notifier.TurnStarted(scope)
	p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
		State: "running", UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
	})

	u2028Step := strings.Repeat("\u2028", 5461)
	entries := make([]any, 512)
	for i := range entries {
		entries[i] = map[string]any{"content": u2028Step, "status": "in_progress"}
	}
	rawPlan, _ := json.Marshal(map[string]any{"sessionUpdate": "plan", "entries": entries})
	p.onSessionUpdate(client, acp.SessionNotification{
		SessionID: s.nativeSessionID,
		Update:    rawPlan,
	})
	p.finishTurn(s, turn, "completed", nil)

	mu.Lock()
	defer mu.Unlock()
	if maxFrameSize > proxysdk.MaxNDJSONLineBytes {
		t.Fatalf("R13-P1-1 violation: frame exceeded 16 MiB (%d bytes)", maxFrameSize)
	}
	if !slices.Contains(methods, proxysdk.NotifyPlanUpdated) || !slices.Contains(methods, proxysdk.NotifyTurnCompleted) {
		t.Fatalf("R13-P1-1 violation: expected plan.updated and turn.completed, got %v", methods)
	}
	for i, sq := range seqs {
		if sq != i+1 {
			t.Fatalf("R13-P1-1 violation: non-monotonic seqs: %v", seqs)
		}
	}
}

// TestR13_P1_2_OversizedACPOptionU2028BoundedAndReversible reproduces Round 13 P1-2 on Grok:
// An ACP permission option containing 3,145,728 copies of U+2028 in Name and an oversized OptionID
// MUST emit a bounded interaction.requested (< 16 MiB) and map the wire actionId back to the exact
// original native OptionID.
func TestR13_P1_2_OversizedACPOptionU2028BoundedAndReversible(t *testing.T) {
	reqCh := make(chan proxysdk.InteractionRequestedData, 1)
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
				t.Errorf("R13-P1-2 violation: Grok frame %s exceeded 16 MiB (%d bytes)", method, len(raw)+1)
			}
			if method == proxysdk.NotifyInteractionRequested {
				if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
					if id, ok := tp.Data.(proxysdk.InteractionRequestedData); ok {
						reqCh <- id
					}
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	client := &acp.Client{}
	turn := &grokActiveTurn{
		turnID: "t-r13-p12", sourceTurnID: "t-r13-p12",
		contentOpen: make(map[string]string), contentText: make(map[string]string),
		activityOpen: make(map[string]string), interactions: make(map[string]*grokPendingInteraction),
	}
	s := &grokSession{
		id: "grok-r13-p12", streamID: "st-grok-r13-p12", nativeSessionID: "nat-r13-p12",
		state: "running", client: client, clientGen: 0, activeTurn: turn,
	}
	p.mu.Lock()
	p.initialized = true
	p.sessions[s.id] = s
	p.byNative[s.nativeSessionID] = s
	p.mu.Unlock()

	hugeOptID := "native-opt-" + strings.Repeat("Z", 1024)
	hugeOptName := strings.Repeat("\u2028", 3145728)
	resCh := make(chan acp.PermissionResponse, 1)
	go func() {
		resCh <- p.onPermissionRequest(client, acp.PermissionRequest{
			SessionID: s.nativeSessionID,
			ToolCall:  map[string]any{"toolCallId": "tc-1", "title": "Run"},
			Options:   []acp.PermissionOption{{OptionID: hugeOptID, Kind: "allow_once", Name: hugeOptName}},
		})
	}()

	var reqData proxysdk.InteractionRequestedData
	select {
	case reqData = <-reqCh:
	case <-time.After(5 * time.Second):
		t.Fatal("R13-P1-2 violation: timed out waiting for Grok interaction.requested")
	}
	if len(reqData.Actions) != 1 {
		t.Fatalf("expected 1 action, got %+v", reqData.Actions)
	}
	if _, err := dispatchGrok(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": s.id, "streamId": s.streamID, "turnId": turn.turnID,
		"interactionId": reqData.InteractionID, "responseId": "resp-r13-p12",
		"actionId": reqData.Actions[0].ID, "values": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("interaction.respond: %v", err)
	}
	resp := <-resCh
	if resp.Outcome["outcome"] != "selected" || resp.Outcome["optionId"] != hugeOptID {
		t.Fatalf("R13-P1-2 violation: expected native optionId roundtrip (len=%d), got %+v", len(hugeOptID), resp.Outcome)
	}
}

// TestR13_P1_3_DisjointToolActivityIDsNeverCollide reproduces Round 13 P1-3 on Grok:
// Supplying 513 'L' characters followed by literal "grok-tc:h:<sha256(first)>" MUST produce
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
	client := &acp.Client{}
	turn := &grokActiveTurn{
		turnID: "t-r13-p13", sourceTurnID: "t-r13-p13",
		contentOpen: make(map[string]string), contentText: make(map[string]string),
		activityOpen: make(map[string]string), interactions: make(map[string]*grokPendingInteraction),
	}
	s := &grokSession{
		id: "grok-r13-p13", streamID: "st-grok-r13-p13", nativeSessionID: "nat-r13-p13",
		state: "running", client: client, clientGen: 0, activeTurn: turn,
	}
	p.mu.Lock()
	p.initialized = true
	p.sessions[s.id] = s
	p.byNative[s.nativeSessionID] = s
	p.mu.Unlock()

	longID := strings.Repeat("L", 513)
	sum := sha256.Sum256([]byte(longID))
	spoofID := "grok-tc:h:" + hex.EncodeToString(sum[:])

	for _, upd := range []map[string]any{
		{"sessionUpdate": "tool_call", "toolCallId": longID, "title": "Read", "status": "in_progress"},
		{"sessionUpdate": "tool_call", "toolCallId": spoofID, "title": "Read", "status": "in_progress"},
		{"sessionUpdate": "tool_call_update", "toolCallId": longID, "title": "Read", "status": "completed"},
		{"sessionUpdate": "tool_call_update", "toolCallId": spoofID, "title": "Read", "status": "completed"},
	} {
		rawUpd, _ := json.Marshal(upd)
		p.onSessionUpdate(client, acp.SessionNotification{
			SessionID: s.nativeSessionID,
			Update:    rawUpd,
		})
	}

	mu.Lock()
	defer mu.Unlock()
	if len(running) != 2 || len(finished) != 2 {
		t.Fatalf("R13-P1-3 violation: expected 2 running and 2 succeeded tool updates, got running=%v finished=%v", running, finished)
	}
	if running[0] == running[1] {
		t.Fatalf("R13-P1-3 violation: Grok tool activity IDs collided: %q", running[0])
	}
	if finished[0] != running[0] || finished[1] != running[1] {
		t.Fatalf("R13-P1-3 violation: Grok finished IDs %v did not match running IDs %v", finished, running)
	}
}

// TestR14_P1_3_ACPInteractionCompactsLosslesslyAndFailsClosed reproduces Round 14 P1-3 on Grok:
// (a) 300 ACP options with 4,096-byte labels and sole reject_once last MUST preserve ALL 300
//
//	options including reject_once and round-trip the 300th native OptionID cleanly.
//
// (b) An unrepresentable option count (40,000 options > 1 MiB even at minimal floor) MUST fail
//
//	closed cleanly with turn.failed -> session.updated:idle and ZERO interaction.requested.
func TestR14_P1_3_ACPInteractionCompactsLosslesslyAndFailsClosed(t *testing.T) {
	t.Run("300_options_preserves_reject_once", func(t *testing.T) {
		reqCh := make(chan proxysdk.InteractionRequestedData, 1)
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
					t.Errorf("R14-P1-3 violation: Grok frame %s exceeded 16 MiB (%d bytes)", method, len(raw)+1)
				}
				if method == proxysdk.NotifyInteractionRequested {
					if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
						if id, ok := tp.Data.(proxysdk.InteractionRequestedData); ok {
							reqCh <- id
						}
					}
				}
			},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		client := &acp.Client{}
		turn := &grokActiveTurn{
			turnID: "t-r14-p13-ok", sourceTurnID: "t-r14-p13-ok",
			contentOpen: make(map[string]string), contentText: make(map[string]string),
			activityOpen: make(map[string]string), interactions: make(map[string]*grokPendingInteraction),
		}
		s := &grokSession{
			id: "grok-r14-p13-ok", streamID: "st-grok-r14-p13-ok", nativeSessionID: "nat-r14-p13-ok",
			state: "running", client: client, clientGen: 0, activeTurn: turn,
		}
		p.mu.Lock()
		p.initialized = true
		p.sessions[s.id] = s
		p.byNative[s.nativeSessionID] = s
		p.mu.Unlock()

		opts := make([]acp.PermissionOption, 300)
		for i := 0; i < 299; i++ {
			opts[i] = acp.PermissionOption{
				OptionID: fmt.Sprintf("allow-opt-%03d", i+1),
				Kind:     "allow_once",
				Name:     fmt.Sprintf("Allow-%03d-%s", i+1, strings.Repeat("A", 4096)),
			}
		}
		opts[299] = acp.PermissionOption{
			OptionID: "sole-reject-once",
			Kind:     "reject_once",
			Name:     "Reject-" + strings.Repeat("R", 4096),
		}

		resCh := make(chan acp.PermissionResponse, 1)
		go func() {
			resCh <- p.onPermissionRequest(client, acp.PermissionRequest{
				SessionID: s.nativeSessionID,
				ToolCall:  map[string]any{"toolCallId": "tc-300", "title": "Shell"},
				Options:   opts,
			})
		}()

		var reqData proxysdk.InteractionRequestedData
		select {
		case reqData = <-reqCh:
		case <-time.After(5 * time.Second):
			t.Fatal("R14-P1-3 violation: timed out waiting for Grok 300-option interaction.requested")
		}
		if len(reqData.Actions) != 300 {
			t.Fatalf("R14-P1-3 violation: expected ALL 300 options preserved, got %d", len(reqData.Actions))
		}
		lastAct := reqData.Actions[299]
		if lastAct.Style != "danger" {
			t.Fatalf("R14-P1-3 violation: expected last action to be reject_once (style=danger), got %+v", lastAct)
		}
		if _, err := dispatchGrok(t, p, proxysdk.MethodInteractionRespond, map[string]any{
			"sessionId": s.id, "streamId": s.streamID, "turnId": turn.turnID,
			"interactionId": reqData.InteractionID, "responseId": "resp-r14-300",
			"actionId": lastAct.ID, "values": map[string]any{},
		}, nil); err != nil {
			t.Fatalf("interaction.respond: %v", err)
		}
		resp := <-resCh
		if resp.Outcome["outcome"] != "selected" || resp.Outcome["optionId"] != "sole-reject-once" {
			t.Fatalf("R14-P1-3 violation: expected sole-reject-once native OptionID roundtrip, got %+v", resp.Outcome)
		}
	})

	t.Run("impossible_option_count_fails_closed", func(t *testing.T) {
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
		client := &acp.Client{}
		turn := &grokActiveTurn{
			turnID: "t-r14-p13-fail", sourceTurnID: "t-r14-p13-fail",
			contentOpen: make(map[string]string), contentText: make(map[string]string),
			activityOpen: make(map[string]string), interactions: make(map[string]*grokPendingInteraction),
		}
		s := &grokSession{
			id: "grok-r14-p13-fail", streamID: "st-grok-r14-p13-fail", nativeSessionID: "nat-r14-p13-fail",
			state: "running", client: client, clientGen: 0, activeTurn: turn,
		}
		p.mu.Lock()
		p.initialized = true
		p.sessions[s.id] = s
		p.byNative[s.nativeSessionID] = s
		p.mu.Unlock()

		scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.sourceTurnID}
		p.notifier.TurnStarted(scope)
		p.notifier.SessionUpdated(proxysdk.SessionScope{SessionID: s.id, StreamID: s.streamID}, proxysdk.SessionUpdatedData{
			State: "running", UpdatedAt: time.Now().UTC().Format(time.RFC3339Nano),
		})

		opts := make([]acp.PermissionOption, 40000)
		for i := range opts {
			opts[i] = acp.PermissionOption{OptionID: fmt.Sprintf("o-%d", i), Kind: "allow_once", Name: "Allow"}
		}
		resp := p.onPermissionRequest(client, acp.PermissionRequest{
			SessionID: s.nativeSessionID,
			ToolCall:  map[string]any{"toolCallId": "tc-huge", "title": "Shell"},
			Options:   opts,
		})
		if resp.Outcome["outcome"] != "cancelled" {
			t.Fatalf("R14-P1-3 violation: expected cancelled outcome on unrepresentable options, got %+v", resp.Outcome)
		}
		mu.Lock()
		defer mu.Unlock()
		if slices.Contains(methods, proxysdk.NotifyInteractionRequested) {
			t.Fatalf("R14-P1-3 violation: unrepresentable Grok options MUST NOT emit interaction.requested: %v", methods)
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

func TestGrokCustomizationSingularPathDuplicateIDsAndFlatMCP(t *testing.T) {
	t.Setenv("FAKE_GROK_REAL_SHAPES", "1")
	workDir := t.TempDir()
	bundledPath := filepath.Join(workDir, "bundled-review.md")
	pluginPath := filepath.Join(workDir, "plugin-review.md")
	if err := os.WriteFile(bundledPath, []byte("# Bundled Review"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pluginPath, []byte("# Plugin Review"), 0o600); err != nil {
		t.Fatal(err)
	}
	wrapper := makeFakeGrokWrapper(t, "export FAKE_GROK_REAL_SHAPES=1\n")
	proxy, err := NewProxy(ProxyOptions{
		BinaryPath: wrapper,
		DataDir:    t.TempDir(),
		Env:        os.Environ(),
		Emit:       func(string, any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _, _ = dispatchGrok(t, proxy, proxysdk.MethodShutdown, map[string]any{}, nil) }()

	if _, err := dispatchGrok(t, proxy, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{proxysdk.ProtocolV23}},
		"host":     map[string]any{"name": "test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	// 1. Skills: singular `path` field + duplicate names + duplicate pathless entries must all get unique IDs.
	skillRaw, err := dispatchGrok(t, proxy, proxysdk.MethodCustomizationList, map[string]any{
		"kind": "skill",
		"cwd":  workDir,
	}, nil)
	if err != nil {
		t.Fatalf("customization.list skill: %v", err)
	}
	var skillList proxysdk.CustomizationListResult
	if err := json.Unmarshal(skillRaw, &skillList); err != nil {
		t.Fatalf("unmarshal skill list: %v", err)
	}
	if skillList.Status != "ok" || len(skillList.Items) != 4 {
		t.Fatalf("expected 4 skills, got status=%q count=%d", skillList.Status, len(skillList.Items))
	}
	seenSkillIDs := make(map[string]struct{}, len(skillList.Items))
	for _, it := range skillList.Items {
		if !proxysdk.IsCustomizationStableID(it.ID) {
			t.Fatalf("invalid skill id: %q", it.ID)
		}
		if _, dup := seenSkillIDs[it.ID]; dup {
			t.Fatalf("duplicate skill id emitted: %q", it.ID)
		}
		seenSkillIDs[it.ID] = struct{}{}
	}
	if skillList.Items[0].Origin.Path != bundledPath || skillList.Items[0].Skill == nil || skillList.Items[0].Skill.EntryPath != bundledPath {
		t.Fatalf("expected singular path %q on item[0], got origin=%+v skill=%+v", bundledPath, skillList.Items[0].Origin, skillList.Items[0].Skill)
	}
	if skillList.Items[0].Activation != "enabled" || !*skillList.Items[0].Skill.ModelInvocable {
		t.Fatalf("expected enabled/modelInvocable=true on item[0], got activation=%q skill=%+v", skillList.Items[0].Activation, skillList.Items[0].Skill)
	}
	if skillList.Items[1].Origin.Path != pluginPath || skillList.Items[1].Activation != "disabled" || *skillList.Items[1].Skill.ModelInvocable {
		t.Fatalf("expected disabled/modelInvocable=false on item[1], got activation=%q origin=%+v skill=%+v", skillList.Items[1].Activation, skillList.Items[1].Origin, skillList.Items[1].Skill)
	}

	// Detail lookup should read the real file referenced by singular `path`.
	detRaw, err := dispatchGrok(t, proxy, proxysdk.MethodCustomizationDetail, map[string]any{
		"kind": "skill",
		"id":   skillList.Items[1].ID,
		"cwd":  workDir,
	}, nil)
	if err != nil {
		t.Fatalf("customization.detail skill: %v", err)
	}
	if !strings.Contains(string(detRaw), "# Plugin Review") {
		t.Fatalf("expected plugin skill file content in detail, got: %s", string(detRaw))
	}

	// 2. MCP: flat top-level url/command/type/source, valid fallback transport "other", and unique IDs.
	mcpRaw, err := dispatchGrok(t, proxy, proxysdk.MethodCustomizationList, map[string]any{
		"kind": "mcp",
		"cwd":  workDir,
	}, nil)
	if err != nil {
		t.Fatalf("customization.list mcp: %v", err)
	}
	var mcpList proxysdk.CustomizationListResult
	if err := json.Unmarshal(mcpRaw, &mcpList); err != nil {
		t.Fatalf("unmarshal mcp list: %v", err)
	}
	if mcpList.Status != "ok" || len(mcpList.Items) != 4 {
		t.Fatalf("expected 4 mcp servers, got status=%q count=%d", mcpList.Status, len(mcpList.Items))
	}
	seenMCPIDs := make(map[string]struct{}, len(mcpList.Items))
	for _, it := range mcpList.Items {
		if _, dup := seenMCPIDs[it.ID]; dup {
			t.Fatalf("duplicate mcp id emitted: %q", it.ID)
		}
		seenMCPIDs[it.ID] = struct{}{}
		if it.MCP == nil {
			t.Fatalf("missing mcp payload on %+v", it)
		}
		switch it.Origin.Kind {
		case "builtin", "user_file", "project_file", "plugin", "managed", "unknown":
		default:
			t.Fatalf("invalid mcp origin.kind %q on item %q", it.Origin.Kind, it.Name)
		}
		switch it.MCP.Transport {
		case "stdio", "http", "sse", "websocket", "other":
		default:
			t.Fatalf("invalid mcp transport %q on item %q", it.MCP.Transport, it.Name)
		}
	}
	if mcpList.Items[0].MCP.Transport != "http" || mcpList.Items[0].MCP.TargetSummary != "https://mcp.example.com" {
		t.Fatalf("expected redacted http mcp item[0], got %+v", mcpList.Items[0].MCP)
	}
	if mcpList.Items[1].MCP.Transport != "stdio" || strings.Contains(mcpList.Items[1].MCP.TargetSummary, "abc") {
		t.Fatalf("expected redacted stdio mcp item[1], got %+v", mcpList.Items[1].MCP)
	}
	if mcpList.Items[2].MCP.Transport != "other" || mcpList.Items[3].MCP.Transport != "other" {
		t.Fatalf("expected fallback transport 'other', got %q and %q", mcpList.Items[2].MCP.Transport, mcpList.Items[3].MCP.Transport)
	}
}
