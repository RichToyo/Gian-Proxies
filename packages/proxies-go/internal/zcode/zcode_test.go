package zcode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/profiletest"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// TestHelperProcess emulates ZCode CLI (`--version` and `app-server --stdio --surface desktop`)
// speaking ZCode Protocol v1 (NDJSON without "jsonrpc" key + bidirectional server reverse requests).
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_FAKE_ZCODE") != "1" {
		return
	}
	defer os.Exit(0)

	args := os.Args
	sep := -1
	for i, a := range args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 {
		os.Exit(2)
	}
	cliArgs := args[sep+1:]
	for _, a := range cliArgs {
		if a == "--version" {
			fmt.Printf("zcode %s\n", CertifiedSource.CLIVersion)
			return
		}
	}

	mode := os.Getenv("ZCODE_FAKE_MODE")
	if mode == "" {
		mode = "normal"
	}
	if mode == "unexpected_exit_with_grandchild" {
		gc := exec.Command("sleep", "30")
		gc.Stdout = os.Stdout
		gc.Stderr = os.Stderr
		if err := gc.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "GRANDCHILD_ERR:%v\n", err)
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "GRANDCHILD_PID:%d\n", gc.Process.Pid)
		os.Exit(1)
	}

	var writeMu sync.Mutex
	writeEnv := func(v map[string]any) {
		b, _ := proxysdk.MarshalCompactJSON(v)
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}
	reply := func(id string, res any) {
		writeEnv(map[string]any{"id": id, "result": res})
	}
	replyErr := func(id string, code int, msg string) {
		writeEnv(map[string]any{"id": id, "error": map[string]any{"code": code, "message": msg}})
	}

	var (
		revMu      sync.Mutex
		revSeq     = 0
		revWaiters = make(map[string]chan map[string]any)
	)
	sendReverse := func(method string, params map[string]any) map[string]any {
		revMu.Lock()
		revSeq++
		rid := fmt.Sprintf("server-%d", revSeq)
		ch := make(chan map[string]any, 1)
		revWaiters[rid] = ch
		revMu.Unlock()
		writeEnv(map[string]any{"id": rid, "method": method, "params": params})
		return <-ch
	}

	var (
		mu          sync.Mutex
		sessSeq     = 0
		forkAttempt = 0
		currentMod  = map[string]any{"providerId": "bigmodel", "modelId": "GLM-5.3-Flash", "options": map[string]any{"reasoningLevel": "max"}}
		currentMode = "build"
	)

	modelsPayload := func() []map[string]any {
		return []map[string]any{
			{
				"ref":           map[string]any{"providerId": "bigmodel", "modelId": "GLM-5.3-Flash"},
				"label":         "GLM-5.3-Flash",
				"providerLabel": "BigModel - Coding Plan",
				"contextWindow": 1000000,
				"reasoning": map[string]any{
					"enabled":      true,
					"levels":       []map[string]any{{"value": "low"}, {"value": "high"}, {"value": "max"}},
					"defaultLevel": "max",
				},
			},
			{
				"ref":           map[string]any{"providerId": "bigmodel", "modelId": "GLM-5.3-Pro"},
				"label":         "GLM-5.3-Pro",
				"providerLabel": "BigModel - Coding Plan",
				"contextWindow": 1000000,
				"reasoning": map[string]any{
					"enabled":      true,
					"levels":       []map[string]any{{"value": "medium"}, {"value": "high"}},
					"defaultLevel": "high",
				},
			},
		}
	}

	settingsPayload := func() map[string]any {
		return map[string]any{
			"mode":       map[string]any{"current": currentMode},
			"permission": map[string]any{"mode": currentMode},
			"model": map[string]any{
				"current":   currentMod,
				"available": modelsPayload(),
			},
			"thoughtLevel": map[string]any{
				"available":    []map[string]any{{"value": "low"}, {"value": "high"}, {"value": "max"}},
				"current":      "max",
				"defaultLevel": "max",
				"enabled":      true,
			},
		}
	}

	var turnMu sync.Mutex
	turnCountBySession := make(map[string]int)

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var env map[string]any
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			continue
		}

		// Handle response to a server reverse request.
		method, _ := env["method"].(string)
		id, _ := env["id"].(string)
		if method == "" && id != "" {
			revMu.Lock()
			ch := revWaiters[id]
			delete(revWaiters, id)
			revMu.Unlock()
			if ch != nil {
				ch <- env
			}
			continue
		}
		params, _ := env["params"].(map[string]any)
		if mode == "check-mcp" && (method == "session/resume" || method == "v4/command" && params["type"] == "createSession") {
			scope := strField(params, "sessionId")
			payload := params
			if method == "v4/command" {
				scope = strings.TrimPrefix(strField(params, "clientId"), "gian:")
				payload, _ = params["payload"].(map[string]any)
			}
			want := []any{map[string]any{
				"name": "gian", "type": "http", "url": "http://127.0.0.1:8990/internal/mcp",
				"isolation": "session", "headers": []any{
					map[string]any{"name": "Authorization", "value": "Bearer fixture-" + scope},
					map[string]any{"name": "X-Session", "value": scope},
				},
			}}
			if !reflect.DeepEqual(payload["mcpServers"], want) {
				os.Exit(3)
			}
			if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), filepath.Base(method)+"-"+scope), []byte(method), 0600); err != nil {
				os.Exit(4)
			}
		}

		switch method {
		case "session/list":
			reply(id, map[string]any{
				"sessions": []map[string]any{
					{
						"sessionId":   "sess_existing_1",
						"title":       "Previous ZCode Chat",
						"status":      "idle",
						"sessionKind": "interactive",
						"updatedAt":   time.Now().UnixMilli(),
						"workspace":   map[string]any{"workspacePath": "/tmp"},
					},
				},
			})
			if mode == "wedged_stdin" {
				// Answer liveness probe, then wedge stdin so next request times out.
				time.Sleep(10 * time.Second)
				return
			}

		case "workspace/readPresentation":
			reply(id, map[string]any{
				"workspace": params["workspace"],
				"mode":      currentMode,
				"slashCommands": []map[string]any{
					{"name": "compact", "description": "Compact context", "source": "builtin", "inputHint": "optional note"},
				},
			})

		case "gian/modelCatalog":
			reply(id, map[string]any{
				"schemaVersion": 1,
				"models":        modelsPayload(),
				"selection":     currentMod,
			})

		case "session/resume":
			sid, _ := params["sessionId"].(string)
			reply(id, map[string]any{
				"session":  map[string]any{"sessionId": sid, "status": "idle", "mode": currentMode},
				"settings": settingsPayload(),
				"protocol": map[string]any{"name": InnerProtocolName, "version": InnerProtocolVersion},
			})

		case "session/read":
			sid, _ := params["sessionId"].(string)
			reply(id, map[string]any{
				"session":  map[string]any{"sessionId": sid, "status": "idle", "mode": currentMode},
				"settings": settingsPayload(),
				"protocol": map[string]any{"name": InnerProtocolName, "version": InnerProtocolVersion},
			})

		case "session/subscribe":
			reply(id, map[string]any{"ok": true})

		case "session/lifecycle/getState":
			reply(id, map[string]any{"state": "unloaded"})

		case "session/lifecycle/stop":
			reply(id, map[string]any{"ok": true})

		case "session/setModel":
			if m, ok := params["model"].(map[string]any); ok {
				mu.Lock()
				currentMod = m
				mu.Unlock()
			}
			reply(id, map[string]any{"settings": settingsPayload()})

		case "session/setMode":
			profiletest.Record("mode", params)
			if m, ok := params["mode"].(string); ok {
				mu.Lock()
				currentMode = m
				mu.Unlock()
			}
			reply(id, map[string]any{"ok": true})

		case "session/messages":
			if mode == "bubble" {
				reply(id, map[string]any{"messages": []any{
					map[string]any{"info": map[string]any{"role": "user", "messageId": "msg_user1"}, "parts": []any{
						map[string]any{"type": "text", "text": "visible"},
						map[string]any{"type": "text", "text": "secret system", "synthetic": true},
						map[string]any{"type": "text", "text": "secret model", "visibility": "model-only"},
					}},
					map[string]any{"info": map[string]any{"role": "assistant", "messageId": "msg_answer1", "parentMessageId": "msg_user1"}, "parts": []any{
						map[string]any{"type": "text", "id": "prt_result", "text": "answer"},
						map[string]any{"type": "text", "text": "secret assistant", "semantics": map[string]any{"uiVisibility": "hidden"}},
					}},
					map[string]any{"info": map[string]any{"role": "user", "messageId": "msg_private", "synthetic": true}, "parts": []any{map[string]any{"type": "text", "text": "secret prompt"}}},
					map[string]any{"visibility": "model-only", "info": map[string]any{"role": "user", "messageId": "msg_hidden"}, "parts": []any{map[string]any{"type": "text", "text": "secret input"}}},
					map[string]any{"info": map[string]any{"role": "assistant", "messageId": "msg_hidden2", "semantics": map[string]any{"uiVisibility": "hidden"}}, "parts": []any{map[string]any{"type": "text", "text": "secret output"}}},
				}})
				continue
			}
			reply(id, map[string]any{
				"messages": []map[string]any{
					{
						"info":  map[string]any{"role": "user", "messageId": "m-u1", "time": map[string]any{"created": time.Now().UnixMilli()}},
						"parts": []map[string]any{{"id": "p-u1", "type": "text", "text": "hello zcode"}},
					},
					{
						"info": map[string]any{
							"role":            "assistant",
							"messageId":       "m-a1",
							"parentMessageId": "m-u1",
							"time":            map[string]any{"created": time.Now().UnixMilli()},
							"tokens":          map[string]any{"input": 50, "output": 20, "total": 70},
						},
						"parts": []map[string]any{
							{"id": "p-tl", "type": "timeline", "anchorTurnId": "nturn-1"},
							{"id": "p-a1", "type": "text", "text": "hello back from zcode"},
						},
					},
				},
			})

		case "v4/conversation/rowsRange":
			if mode == "bubble" {
				rows := []map[string]any{
					{"rowId": 41, "kind": "turnHeader", "productTurnId": "msg_user1", "turnId": "msg_user1", "state": "completedSuccess"},
					{"rowId": 42, "kind": "assistantText", "productTurnId": "msg_user1", "turnId": "msg_user1", "entityId": "msg_answer1", "state": "complete", "actions": map[string]any{"canFork": true}},
					{"rowId": 43, "kind": "turnHeader", "productTurnId": "msg_user2", "turnId": "msg_user2", "state": "completedSuccess"},
					{"rowId": 44, "kind": "assistantText", "productTurnId": "msg_user2", "turnId": "msg_user2", "entityId": "msg_answer2", "state": "complete", "actions": map[string]any{"canFork": true}},
				}
				more := params["beforeRowId"] == nil
				if more {
					rows = rows[1:]
				} else {
					rows = rows[:1]
				}
				reply(id, map[string]any{"atRevision": 17, "atLogEpoch": "epoch-real", "atSeq": 82, "hasMore": more, "rows": rows})
				continue
			}
			reply(id, map[string]any{
				"atRevision": 12,
				"atLogEpoch": "epoch-1",
				"hasMore":    false,
				"rows": []map[string]any{
					{"rowId": 1, "kind": "turnHeader", "productTurnId": "nturn-1", "state": "completedSuccess"},
					{"rowId": 2, "kind": "assistantText", "productTurnId": "nturn-1", "entityId": "ent-1", "state": "complete", "actions": map[string]any{"canFork": true}},
				},
			})

		case "skills/referenceCatalog":
			reply(id, map[string]any{
				"skills": []map[string]any{
					{"id": "sk1", "name": "review-pr", "description": "Review PR", "path": "/tmp/skills/review-pr/SKILL.md", "scope": "user", "enabled": true},
				},
			})

		case "mcp/list":
			reply(id, map[string]any{
				"statuses": map[string]any{
					"docs-mcp": map[string]any{"status": "connected", "transport": "http", "toolCount": 3},
				},
			})

		case "v4/command":
			cmdType, _ := params["type"].(string)
			switch cmdType {
			case "createSession":
				profiletest.Record("create", params)
				// Exercise standard reverse handler before creating session.
				go func(reqID string) {
					_ = sendReverse("session/requestRuntimePreferences", map[string]any{"scope": "materialization"})
					mu.Lock()
					sessSeq++
					nid := fmt.Sprintf("sess_%d_%d", os.Getpid(), sessSeq)
					if mode == "check-mcp" {
						nid = strings.TrimPrefix(strField(params, "clientId"), "gian:")
					}
					if logPath := os.Getenv("ZCODE_FAKE_CREATE_LOG_FILE"); logPath != "" {
						if f, ferr := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); ferr == nil {
							_, _ = f.WriteString(nid + "\n")
							_ = f.Close()
						}
					}
					mu.Unlock()
					reply(reqID, map[string]any{
						"ack": map[string]any{
							"status": "accepted",
							"result": map[string]any{"sessionId": nid},
						},
					})
				}(id)

			case "renameSession":
				reply(id, map[string]any{"ack": map[string]any{"status": "accepted"}})

			case "forkAssistant":
				if mode == "bubble" {
					payload, _ := params["payload"].(map[string]any)
					target, _ := payload["target"].(map[string]any)
					if target["rowId"] != float64(42) || target["entityId"] != "msg_answer1" || params["baseRevision"] != float64(17) || params["baseLogEpoch"] != "epoch-real" {
						replyErr(id, -32602, "wrong bubble")
						continue
					}
				}
				mu.Lock()
				forkAttempt++
				att := forkAttempt
				sessSeq++
				childID := fmt.Sprintf("sess_fork_%d_%d", os.Getpid(), sessSeq)
				if logPath := os.Getenv("ZCODE_FAKE_FORK_LOG_FILE"); logPath != "" {
					if f, ferr := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); ferr == nil {
						_, _ = f.WriteString(childID + "\n")
						_ = f.Close()
					}
				}
				mu.Unlock()
				if att == 1 {
					// Trigger single CAS stale retry on first fork attempt!
					reply(id, map[string]any{"ack": map[string]any{"status": "stale", "reasonCode": "revision_moved"}})
					continue
				}
				reply(id, map[string]any{
					"ack": map[string]any{
						"status": "accepted",
						"result": map[string]any{"sessionId": childID},
					},
				})

			case "stop":
				if mode == "stop_fail" {
					reply(id, map[string]any{"ack": map[string]any{"status": "rejected", "reasonCode": "busy"}})
					continue
				}
				reply(id, map[string]any{"ack": map[string]any{"status": "accepted"}})

			case "sendText":
				payload, _ := params["payload"].(map[string]any)
				delivery, _ := payload["requestedDelivery"].(string)
				sid, _ := params["sessionId"].(string)
				reply(id, map[string]any{"ack": map[string]any{"status": "accepted"}})

				if delivery == "guide" {
					writeEnv(map[string]any{
						"method": "session/event",
						"params": map[string]any{
							"sessionId": sid, "seq": 90, "eventId": "ev-steer-1", "type": "turn.steerDrained",
							"payload": map[string]any{"pendingInputId": "pi-1", "delivery": "guide"},
						},
					})
					continue
				}

				if mode == "pause_stdin_perm_cancel" {
					// Keep the stdin reader loop paused synchronously so a 512 KiB permission
					// response from the parent blocks in pipe write while native cancellation lands.
					nativeTurn := "nturn-1"
					writeEnv(map[string]any{
						"method": "computer-use/operation-event",
						"params": map[string]any{
							"eventId": "cu-start-1", "sessionId": sid, "kind": "turn-started", "turnId": nativeTurn,
						},
					})
					writeEnv(map[string]any{
						"id":     "server-pause-perm-1",
						"method": "interaction/requestPermission",
						"params": map[string]any{
							"sessionId":  sid,
							"turnId":     nativeTurn,
							"requestId":  "perm-1",
							"toolCallId": "tc-1",
							"toolName":   "Bash",
							"reason":     "Execute command",
							"riskLevel":  "medium",
							"input":      map[string]any{"command": "echo hi"},
							"options": []map[string]any{
								{
									"optionId": "allow_once",
									"kind":     "allow_once",
									"name":     "Allow once",
									"response": map[string]any{"decision": "allow", "padding": strings.Repeat("P", 512*1024)},
								},
								{
									"optionId": "deny",
									"kind":     "deny",
									"name":     "Deny",
									"response": map[string]any{"decision": "deny"},
								},
							},
						},
					})
					time.Sleep(150 * time.Millisecond)
					writeEnv(map[string]any{
						"method": "session/event",
						"params": map[string]any{
							"sessionId": sid, "seq": 10, "eventId": "ev-cancel-1", "turnId": nativeTurn,
							"payload": map[string]any{"resultType": "cancelled", "response": ""},
						},
					})
					time.Sleep(50 * time.Millisecond)
					continue
				}

				go func(sessionID string) {
					time.Sleep(15 * time.Millisecond)
					turnMu.Lock()
					turnCountBySession[sessionID]++
					turnNum := turnCountBySession[sessionID]
					turnMu.Unlock()
					nativeTurn := fmt.Sprintf("nturn-%d", turnNum)
					if mode == "bubble" {
						for i, payload := range []map[string]any{
							{"kind": "text_delta", "assistantMessageId": "msg_answer1", "delta": "answer"},
							{"kind": "text_end", "assistantMessageId": "msg_answer1"},
							{"resultType": "success"},
						} {
							writeEnv(map[string]any{"method": "session/event", "params": map[string]any{"sessionId": sessionID, "seq": i + 1, "turnId": "turn_execution1", "payload": payload}})
						}
						return
					}
					evSuffix := ""
					seqBase := 0
					if turnNum > 1 {
						evSuffix = fmt.Sprintf("-%d", turnNum)
						seqBase = (turnNum - 1) * 10
					}
					writeEnv(map[string]any{
						"method": "computer-use/operation-event",
						"params": map[string]any{
							"eventId": "cu-start-1" + evSuffix, "sessionId": sessionID, "kind": "turn-started", "turnId": nativeTurn,
						},
					})

					effectiveMode := mode
					if mode == "crash_mid_turn" {
						if onceFile := os.Getenv("ZCODE_FAKE_CRASH_ONCE_FILE"); onceFile != "" {
							f, oerr := os.OpenFile(onceFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
							if oerr != nil {
								effectiveMode = "normal"
							} else {
								_ = f.Close()
							}
						}
					}

					switch effectiveMode {
					case "profile":
						for _, tool := range []string{"Bash", "mcp__other__lookup", "mcp__gian__lookup"} {
							ans := sendReverse("interaction/requestPermission", map[string]any{
								"sessionId": sessionID, "turnId": nativeTurn, "requestId": tool, "toolName": tool,
								"options": []map[string]any{{"kind": "allow_once", "optionId": "yes", "response": map[string]any{"decision": "allow"}}},
							})
							profiletest.Record(tool, ans)
						}
						writeEnv(map[string]any{"method": "session/event", "params": map[string]any{"sessionId": sessionID, "seq": 10, "eventId": "profile-done", "turnId": nativeTurn, "payload": map[string]any{"resultType": "success", "response": "done"}}})
					case "interaction":
						permAns := sendReverse("interaction/requestPermission", map[string]any{
							"sessionId":  sessionID,
							"turnId":     nativeTurn,
							"requestId":  "perm-1",
							"toolCallId": "tc-1",
							"toolName":   "Bash",
							"reason":     "Execute build",
							"riskLevel":  "medium",
							"input":      map[string]any{"command": "go test"},
							"options": []map[string]any{
								{"optionId": "allow_once", "kind": "allow_once", "name": "Allow once", "response": map[string]any{"decision": "allow"}},
								{"optionId": "deny", "kind": "deny", "name": "Deny", "response": map[string]any{"decision": "deny"}},
							},
						})
						_ = permAns
						uiAns := sendReverse("interaction/requestUserInput", map[string]any{
							"sessionId": sessionID,
							"turnId":    nativeTurn,
							"requestId": "ask-1",
							"toolName":  "AskUserQuestion",
							"prompt":    "Pick mode",
							"questions": []map[string]any{
								{
									"question": "Which target?",
									"options":  []map[string]any{{"value": "fast", "label": "Fast"}, {"value": "full", "label": "Full"}},
								},
							},
						})
						_ = uiAns
						writeEnv(map[string]any{
							"method": "session/event",
							"params": map[string]any{
								"sessionId": sessionID, "seq": 10, "eventId": "ev-done-i", "turnId": nativeTurn,
								"payload": map[string]any{"resultType": "success", "response": "Done after approval"},
							},
						})

					case "fail_after_delta":
						amID := "am-" + nativeTurn
						tcID := "tc-open-" + nativeTurn
						writeEnv(map[string]any{
							"method": "session/event",
							"params": map[string]any{
								"sessionId": sessionID, "seq": 2, "eventId": nativeTurn + "-d1", "turnId": nativeTurn,
								"payload": map[string]any{"kind": "text_start", "assistantMessageId": amID},
							},
						})
						writeEnv(map[string]any{
							"method": "session/event",
							"params": map[string]any{
								"sessionId": sessionID, "seq": 3, "eventId": nativeTurn + "-d2", "turnId": nativeTurn,
								"payload": map[string]any{"kind": "text_delta", "assistantMessageId": amID, "delta": "partial"},
							},
						})
						writeEnv(map[string]any{
							"method": "session/event",
							"params": map[string]any{
								"sessionId": sessionID, "seq": 4, "eventId": nativeTurn + "-t1", "turnId": nativeTurn,
								"payload": map[string]any{"kind": "tool_call", "toolCallId": tcID, "toolName": "Bash", "status": "running"},
							},
						})
						writeEnv(map[string]any{
							"method": "session/event",
							"params": map[string]any{
								"sessionId": sessionID, "seq": 5, "eventId": nativeTurn + "-fail", "turnId": nativeTurn, "type": "turn.failed",
								"payload": map[string]any{
									"turnPhase": "model_call",
									"error":     map[string]any{"type": "unauthorized", "message": "HTTP 401 unauthorized"},
								},
							},
						})

					case "stop_no_terminal", "stop_fail":
						// Stay active until stopped by watchdog or test cleanup.
						writeEnv(map[string]any{
							"method": "session/event",
							"params": map[string]any{
								"sessionId": sessionID, "seq": 2, "eventId": "ev-fg", "turnId": nativeTurn,
								"payload": map[string]any{"kind": "text_delta", "assistantMessageId": "am-1", "delta": "working", "foregroundExecutionId": "fg-1"},
							},
						})

					case "crash_mid_turn":
						writeEnv(map[string]any{
							"method": "session/event",
							"params": map[string]any{
								"sessionId": sessionID, "seq": 2, "eventId": "ev-cr", "turnId": nativeTurn,
								"payload": map[string]any{"kind": "text_delta", "assistantMessageId": "am-1", "delta": "before exit"},
							},
						})
						fmt.Fprintln(os.Stderr, "simulated fatal zcode crash")
						time.Sleep(30 * time.Millisecond)
						os.Exit(9)

					default:
						writeEnv(map[string]any{
							"method": "session/event",
							"params": map[string]any{
								"sessionId": sessionID, "seq": seqBase + 2, "eventId": "ev-r1" + evSuffix, "turnId": nativeTurn,
								"payload": map[string]any{"kind": "reasoning_delta", "assistantMessageId": "am-r" + evSuffix, "delta": "step 1"},
							},
						})
						writeEnv(map[string]any{
							"method": "session/event",
							"params": map[string]any{
								"sessionId": sessionID, "seq": seqBase + 3, "eventId": "ev-r2" + evSuffix, "turnId": nativeTurn,
								"payload": map[string]any{"kind": "reasoning_end", "assistantMessageId": "am-r" + evSuffix},
							},
						})
						writeEnv(map[string]any{
							"method": "session/event",
							"params": map[string]any{
								"sessionId": sessionID, "seq": seqBase + 4, "eventId": "ev-p1" + evSuffix, "turnId": nativeTurn,
								"payload": map[string]any{
									"kind": "tool_call", "toolCallId": "tc-todo" + evSuffix, "toolName": "TodoWrite",
									"input": map[string]any{"todos": []map[string]any{{"content": "Build zcode", "status": "completed"}}},
								},
							},
						})
						writeEnv(map[string]any{
							"method": "session/event",
							"params": map[string]any{
								"sessionId": sessionID, "seq": seqBase + 5, "eventId": "ev-e1" + evSuffix, "turnId": nativeTurn,
								"payload": map[string]any{
									"kind": "tool_call", "toolCallId": "tc-edit" + evSuffix, "toolName": "Edit", "status": "running",
									"input": map[string]any{"filePath": "main.go"},
								},
							},
						})
						writeEnv(map[string]any{
							"method": "session/event",
							"params": map[string]any{
								"sessionId": sessionID, "seq": seqBase + 6, "eventId": "ev-e2" + evSuffix, "turnId": nativeTurn,
								"payload": map[string]any{
									"kind": "result", "toolCallId": "tc-edit" + evSuffix, "toolName": "Edit", "status": "completed",
									"result": map[string]any{
										"success": true, "filePath": "main.go", "oldString": "old",
										"structuredPatch": []map[string]any{
											{"oldStart": 1, "oldLines": 1, "newStart": 1, "newLines": 1, "lines": []string{"-old", "+new"}},
										},
									},
								},
							},
						})
						writeEnv(map[string]any{
							"method": "session/event",
							"params": map[string]any{
								"sessionId": sessionID, "seq": seqBase + 7, "eventId": "ev-t1" + evSuffix, "turnId": nativeTurn,
								"payload": map[string]any{"kind": "text_delta", "assistantMessageId": "am-t" + evSuffix, "delta": "Hello from fake ZCode"},
							},
						})
						writeEnv(map[string]any{
							"method": "session/event",
							"params": map[string]any{
								"sessionId": sessionID, "seq": seqBase + 8, "eventId": "ev-t2" + evSuffix, "turnId": nativeTurn,
								"payload": map[string]any{"kind": "text_end", "assistantMessageId": "am-t" + evSuffix},
							},
						})
						writeEnv(map[string]any{
							"method": "session/event",
							"params": map[string]any{
								"sessionId": sessionID, "seq": seqBase + 9, "eventId": "ev-u1" + evSuffix, "turnId": nativeTurn,
								"payload": map[string]any{
									"stopReason":    "stop",
									"contextWindow": 1000000,
									"usage":         map[string]any{"inputTokens": 200, "outputTokens": 50, "cacheReadTokens": 40, "totalTokens": 250},
								},
							},
						})
						writeEnv(map[string]any{
							"method": "session/event",
							"params": map[string]any{
								"sessionId": sessionID, "seq": seqBase + 10, "eventId": "ev-done" + evSuffix, "turnId": nativeTurn,
								"payload": map[string]any{
									"resultType": "success",
									"usage":      map[string]any{"inputTokens": 200, "outputTokens": 50, "cacheReadTokens": 40, "totalTokens": 250},
								},
							},
						})
					}
				}(sid)

			default:
				replyErr(id, -32601, "unknown v4 command "+cmdType)
			}

		default:
			replyErr(id, -32601, "unknown method "+method)
		}
	}
}

type zcodeHarness struct {
	home   string
	t      *testing.T
	inW    *io.PipeWriter
	outR   *bufio.Reader
	done   chan int
	mu     sync.Mutex
	notifs []map[string]any
	nextID int
}

func startZcodeServer(t *testing.T, mode string, idleTimeout time.Duration, interruptDeadline time.Duration) *zcodeHarness {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	// Create a real file as RuntimeBin so RuntimeKey() can SHA-256 it.
	tmp := t.TempDir()
	fakeEntry := filepath.Join(tmp, "zcode.cjs")
	if err := os.WriteFile(fakeEntry, []byte("// fake zcode\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan int, 1)

	env := BuildAppServerEnvironment(os.Environ(), tmp, tmp)
	env["GO_WANT_FAKE_ZCODE"] = "1"
	extraArgs := []string{"-test.run=^TestHelperProcess$", "--"}
	if mode == "profile" {
		wrapper := filepath.Join(tmp, "fake-node")
		if err := os.WriteFile(wrapper, []byte(fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^TestHelperProcess$ -- \"$@\"\n", exe)), 0700); err != nil {
			t.Fatal(err)
		}
		exe = wrapper
		extraArgs = nil
	}
	env["ZCODE_FAKE_MODE"] = mode
	env[profiletest.RecordEnv] = os.Getenv(profiletest.RecordEnv)

	go func() {
		code := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
			Tag:             "zcode-proxy-test",
			ErrorMapper:     ErrorMapper,
			BarrierMethods:  BarrierMethods,
			OvertakeMethods: OvertakeMethods,
			LaneKey:         LaneKey,
			Input:           inR,
			Output:          outW,
			Stderr:          io.Discard,
			CreateHandler: func(_ proxysdk.NotificationSink, emitImmediate proxysdk.NotificationSink) (proxysdk.Handler, error) {
				return NewSharedService(SharedServiceOptions{
					RuntimeBin:         fakeEntry,
					NodeBin:            exe,
					ExtraArgs:          extraArgs,
					DataDir:            filepath.Join(tmp, "data"),
					CatalogWorkspace:   filepath.Join(tmp, "catalog"),
					InteractionEnabled: true,
					Env:                env,
					IdleTimeout:        idleTimeout,
					DisableIdleParking: idleTimeout <= 0,
					InterruptDeadline:  interruptDeadline,
					Emit:               emitImmediate,
				}), nil
			},
		})
		_ = outW.Close()
		done <- code
	}()

	h := &zcodeHarness{
		home: tmp,
		t:    t,
		inW:  inW,
		outR: bufio.NewReader(outR),
		done: done,
	}
	t.Cleanup(func() {
		_ = inW.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	})
	return h
}

func (h *zcodeHarness) callRaw(method string, params any, extensions map[string]any) (map[string]any, map[string]any) {
	h.t.Helper()
	h.nextID++
	id := fmt.Sprintf("zreq-%d", h.nextID)
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
	if extensions != nil {
		req["extensions"] = extensions
	}
	b, _ := proxysdk.MarshalCompactJSON(req)
	if _, err := h.inW.Write(append(b, '\n')); err != nil {
		h.t.Fatalf("write request %s: %v", method, err)
	}
	for {
		line, err := h.outR.ReadString('\n')
		if err != nil {
			h.t.Fatalf("read response for %s: %v", method, err)
		}
		var env map[string]any
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			h.t.Fatalf("invalid json frame: %v", err)
		}
		if env["id"] == id {
			res, _ := env["result"].(map[string]any)
			errObj, _ := env["error"].(map[string]any)
			return res, errObj
		}
		h.mu.Lock()
		h.notifs = append(h.notifs, env)
		h.mu.Unlock()
	}
}

func (h *zcodeHarness) call(method string, params any) (map[string]any, map[string]any) {
	return h.callRaw(method, params, nil)
}

func (h *zcodeHarness) readNotifUntil(pred func(map[string]any) bool, timeout time.Duration) map[string]any {
	h.t.Helper()
	h.mu.Lock()
	for _, n := range h.notifs {
		if pred(n) {
			h.mu.Unlock()
			return n
		}
	}
	h.mu.Unlock()

	deadline := time.Now().Add(timeout)
	type rr struct {
		line string
		err  error
	}
	for time.Now().Before(deadline) {
		ch := make(chan rr, 1)
		go func() {
			l, e := h.outR.ReadString('\n')
			ch <- rr{line: l, err: e}
		}()
		select {
		case r := <-ch:
			if r.err != nil {
				h.t.Fatalf("read notification failed: %v", r.err)
			}
			var env map[string]any
			if err := json.Unmarshal([]byte(r.line), &env); err != nil {
				continue
			}
			h.mu.Lock()
			h.notifs = append(h.notifs, env)
			h.mu.Unlock()
			if pred(env) {
				return env
			}
		case <-time.After(time.Until(deadline)):
			h.t.Fatalf("timed out waiting for notification")
		}
	}
	h.t.Fatalf("timed out waiting for notification")
	return nil
}

func TestResolveNodeBinary(t *testing.T) {
	tmp := t.TempDir()
	fakeNode := filepath.Join(tmp, "node")
	_ = os.WriteFile(fakeNode, []byte("#!/bin/sh\nexit 0\n"), 0o755)

	got, err := ResolveNodeBinary(func(k string) string {
		if k == NodeBinEnv {
			return fakeNode
		}
		return ""
	})
	if err != nil || got != fakeNode {
		t.Fatalf("expected %s, got %q err=%v", fakeNode, got, err)
	}

	_, err = ResolveNodeBinary(func(k string) string {
		if k == NodeBinEnv {
			return filepath.Join(tmp, "missing-node")
		}
		return ""
	})
	var domErr *proxysdk.DomainError
	if !errors.As(err, &domErr) || domErr.Details["reason"] != ReasonRuntimeNotFound {
		t.Fatalf("expected RUNTIME_NOT_FOUND, got %#v", err)
	}

	if runtime.GOOS != "windows" {
		nonExec := filepath.Join(tmp, "noexec")
		_ = os.WriteFile(nonExec, []byte("x"), 0o644)
		_, err = ResolveNodeBinary(func(k string) string {
			if k == NodeBinEnv {
				return nonExec
			}
			return ""
		})
		if !errors.As(err, &domErr) || domErr.Details["reason"] != ReasonRuntimeUnhealthy {
			t.Fatalf("expected RUNTIME_UNHEALTHY, got %#v", err)
		}
	}
}

func TestOperationTraceIsOptInAndMetadataOnly(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		var events []OuterNotification
		p := NewSessionProjector(ProjectorServices{
			TraceEvents: enabled,
			Emit:        func(n OuterNotification) { events = append(events, n) },
		})
		p.HandleNotification("computer-use/operation-event", map[string]any{
			"kind": "diagnostic", "eventId": "example", "payload": "private-input",
		})
		if !enabled && len(events) != 0 {
			t.Fatal("unexpected trace")
		}
		if enabled {
			if len(events) != 1 || events[0].Method != "debug" {
				t.Fatalf("unexpected events: %v", events)
			}
			msg := events[0].Params["message"].(string)
			if !strings.Contains(msg, "eventId=example") || strings.Contains(msg, "private-input") {
				t.Fatalf("unexpected trace: %s", msg)
			}
		}
	}
}

func TestBuildAppServerEnvironment(t *testing.T) {
	src := []string{
		"PATH=/custom/bin",
		"HOME=/wrong/home",
		"SHELL=/bin/zsh",
		"GIAN_PLUGIN_ID=com.zhipu.zcode",
		"GIAN_PLUGIN_DATA_DIR=/data/zcode",
		"GIAN_AGENT_HOME=/secret/home",
		"GIAN_RUNTIME_BIN=/secret/zcode.cjs",
		"NODE_OPTIONS=--inspect",
		"ELECTRON_RUN_AS_NODE=1",
	}
	env := BuildAppServerEnvironment(src, "/isolated/home", "/tmp")
	if env["HOME"] != "/isolated/home" {
		t.Fatalf("expected HOME override, got %q", env["HOME"])
	}
	if env["GIAN_PLUGIN_ID"] != PluginID || env["GIAN_PLUGIN_DATA_DIR"] != "/data/zcode" {
		t.Fatalf("expected kept GIAN vars, got %#v", env)
	}
	for _, stripped := range []string{"GIAN_AGENT_HOME", "GIAN_RUNTIME_BIN", "NODE_OPTIONS", "ELECTRON_RUN_AS_NODE"} {
		if _, exists := env[stripped]; exists {
			t.Fatalf("expected %s to be stripped", stripped)
		}
	}
	if !strings.HasPrefix(env["PATH"], "/custom/bin:") || !strings.Contains(env["PATH"], "/opt/homebrew/bin") {
		t.Fatalf("unexpected PATH: %q", env["PATH"])
	}
}

func TestCatalogEncodingAttachmentsOwnershipAndCipher(t *testing.T) {
	enc := EncodeModelValue("bigmodel", "GLM-5.3-Flash")
	p, m, err := DecodeModelValue(enc)
	if err != nil || p != "bigmodel" || m != "GLM-5.3-Flash" {
		t.Fatalf("decode failed: %q %q %v", p, m, err)
	}
	if _, _, err := DecodeModelValue("bad-value"); err == nil {
		t.Fatal("expected error for invalid model encoding")
	}

	tmp := t.TempDir()
	imgPath := filepath.Join(tmp, "shot.png")
	_ = os.WriteFile(imgPath, []byte("fakepng"), 0o644)
	val, err := ValidateLocalAttachment("localImage", imgPath, "", "", nil)
	if err != nil || val.Kind != "image" || val.Ref.Mime != "image/png" {
		t.Fatalf("expected valid localImage, got %#v err=%v", val, err)
	}
	txtPath := filepath.Join(tmp, "notes.txt")
	_ = os.WriteFile(txtPath, []byte("hello"), 0o644)
	if _, err := ValidateLocalAttachment("localImage", txtPath, "", "", nil); err == nil {
		t.Fatal("expected localImage to reject text/plain")
	}
	if !strings.Contains(BuildManualSkillPrompt("review", "check diff"), "`review`") {
		t.Fatal("unexpected skill prompt")
	}

	// Ownership persistence & crash-to-quarantine recovery.
	dataDir := filepath.Join(tmp, "own")
	reg := NewSessionRegistry(dataDir)
	rec, err := reg.BeginAttach("g1", "sess_1", "rk1")
	if err != nil {
		t.Fatalf("BeginAttach failed: %v", err)
	}
	reg.MarkRunning(rec, "t1", "nt1")
	reg2 := NewSessionRegistry(dataDir)
	loaded := reg2.Get("g1")
	if loaded == nil || loaded.State != StateQuarantined {
		t.Fatalf("expected running session to reload as quarantined, got %#v", loaded)
	}

	// Credential cipher reverse handler.
	ansBad := AnswerCredentialCipherRequest(map[string]any{"requestId": "not-uuid"})
	if ansBad.Error == nil || ansBad.Error.Code != proxysdk.CodeInvalidParams {
		t.Fatalf("expected -32602 for malformed cipher request, got %#v", ansBad)
	}
	ansOK := AnswerCredentialCipherRequest(map[string]any{
		"requestId": "11111111-2222-3333-4444-555555555555",
		"operation": "decrypt",
		"value":     "ciphertext",
	})
	if ansOK.Error != nil || ansOK.Result == nil {
		t.Fatalf("expected typed unavailable result, got %#v", ansOK)
	}

	// ProviderBusinessError stderr parsing & DescribeNativeTurnError auth mapping.
	pbe := ParseInnerRuntimeFailure("ProviderBusinessError: [1113][no resource package]")
	if pbe == nil || pbe.ProviderCode != "1113" || !strings.Contains(pbe.Message, "resource package") {
		t.Fatalf("unexpected ProviderBusinessError parse: %#v", pbe)
	}
	domCode, msg, retryable, _ := DescribeNativeTurnError(map[string]any{
		"code":    "credential_secure_storage_unavailable",
		"message": "keychain locked",
	}, "model_call")
	if domCode != string(proxysdk.DomainRuntimeAuthRequired) || retryable || !strings.Contains(msg, "Keychain") {
		t.Fatalf("unexpected keychain auth error: code=%s retryable=%v msg=%s", domCode, retryable, msg)
	}

	// Plan approval user-input interaction mapping (approve, feedback, decline).
	var emitted []OuterNotification
	seq := 0
	proj := NewSessionProjector(ProjectorServices{
		GianSessionID:   "gs1",
		NativeSessionID: "ns1",
		NextSequence:    func() int { seq++; return seq },
		Emit:            func(n OuterNotification) { emitted = append(emitted, n) },
	})
	proj.SetStreamID("stream-1")
	proj.BindTurn("t1", "nt1")
	entry := proj.HandleUserInputRequest(map[string]any{
		"requestId": "plan-req-1",
		"turnId":    "nt1",
		"schema":    map[string]any{"interaction": "plan_approval"},
		"questions": []any{map[string]any{"question": PlanApprovalQuestionText, "options": []any{map[string]any{"value": "approve", "label": "Approve"}}}},
	}, nil)
	if entry == nil {
		t.Fatal("expected plan approval entry")
	}
	approveResp, err := entry.Respond("approve", map[string]any{})
	if err != nil || approveResp["action"] != "accept" {
		t.Fatalf("unexpected approve response: %#v err=%v", approveResp, err)
	}
	fbResp, err := entry.Respond("feedback", map[string]any{"feedback": "add tests"})
	if err != nil || fbResp["content"].(map[string]any)["answer"] != "add tests" {
		t.Fatalf("unexpected feedback response: %#v err=%v", fbResp, err)
	}
	if _, err := entry.Respond("feedback", map[string]any{}); err == nil {
		t.Fatal("expected error for empty plan approval feedback")
	}
	decResp, err := entry.Respond("decline", map[string]any{})
	if err != nil || decResp["action"] != "decline" {
		t.Fatalf("unexpected decline response: %#v err=%v", decResp, err)
	}
}

func TestDiscoverProbeAndInstallPlan(t *testing.T) {
	tmp := t.TempDir()
	agentDir := filepath.Join(tmp, "zcode", "agent")
	_ = os.MkdirAll(agentDir, 0o755)
	entry := filepath.Join(agentDir, "zcode.cjs")
	_ = os.WriteFile(entry, []byte(fmt.Sprintf("console.log('%s');\n", CertifiedSource.CLIVersion)), 0o755)

	fakeNode := filepath.Join(tmp, "fake-node")
	_ = os.WriteFile(fakeNode, []byte(fmt.Sprintf("#!/bin/sh\necho 'zcode %s'\n", CertifiedSource.CLIVersion)), 0o755)

	getenv := func(k string) string {
		switch k {
		case NodeBinEnv:
			return fakeNode
		case "HOME":
			return tmp
		}
		return ""
	}

	disc, err := Discover(context.Background(), getenv)
	if err != nil || len(disc.Candidates) != 0 || len(disc.SetupActions) != 2 {
		t.Fatalf("unexpected Discover result: %#v err=%v", disc, err)
	}

	// 1. Missing builtin provider config -> highest-priority readiness issue.
	p1, err := Probe(context.Background(), entry, getenv)
	if err != nil || p1.ReadinessIssue == nil || p1.ReadinessIssue.Code != BuiltinProviderConfigReadinessIssue.Code {
		t.Fatalf("expected builtin provider readiness issue, got %#v err=%v", p1, err)
	}

	// 2. Add builtin provider config, still missing provenance -> source mismatch.
	_ = os.MkdirAll(filepath.Join(agentDir, "provider"), 0o755)
	_ = os.WriteFile(filepath.Join(agentDir, "provider", "zcode-builtin.json"), []byte(`{}`), 0o644)
	p2, err := Probe(context.Background(), entry, getenv)
	if err != nil || p2.ReadinessIssue == nil || p2.ReadinessIssue.Code != SourceReadinessIssue.Code {
		t.Fatalf("expected source mismatch issue, got %#v err=%v", p2, err)
	}

	// 3. Add certified provenance -> missing CLI config issue.
	runtimeRoot := filepath.Join(tmp, "zcode")
	srcBytes, _ := json.Marshal(CertifiedSource)
	_ = os.WriteFile(filepath.Join(runtimeRoot, "gian-source.json"), srcBytes, 0o644)
	intBytes, _ := json.Marshal(map[string]any{
		"schemaVersion":              CertifiedSource.IntegrationVersion,
		"upstreamEntrypointSha256":   CertifiedSource.ProtocolEntrypointSHA256,
		"integratedEntrypointSha256": strings.Repeat("1", 64),
		"catalogProjectionSha256":    strings.Repeat("2", 64),
	})
	_ = os.WriteFile(filepath.Join(runtimeRoot, "gian-integration.json"), intBytes, 0o644)
	p3, err := Probe(context.Background(), entry, getenv)
	if err != nil || p3.ReadinessIssue == nil || p3.ReadinessIssue.Code != CLIConfigReadinessIssue.Code {
		t.Fatalf("expected cli config missing issue, got %#v err=%v", p3, err)
	}

	// 3b. OPENAI_API_KEY, ZCODE_PERSONAL_PROVIDER_CONFIG_FILE, and ZCODE_SKIP_OFFICIAL_LOGIN=1 bypass official login.
	withEnv := func(extra map[string]string) func(string) string {
		return func(k string) string {
			if v, ok := extra[k]; ok {
				return v
			}
			return getenv(k)
		}
	}
	if pOpenAI, err := Probe(context.Background(), entry, withEnv(map[string]string{"OPENAI_API_KEY": "sk-test-dummy"})); err != nil || pOpenAI.ReadinessIssue != nil {
		t.Fatalf("expected OPENAI_API_KEY probe to be ready without official login, got %#v err=%v", pOpenAI, err)
	}
	customCfg := filepath.Join(tmp, "custom-provider.json")
	customProviderJSON := `{"schemaVersion":1,"config":{"providerConfigRules":{"providerRules":[{"providerId":"custom-openai","config":{"access":{"type":"api-key","apiKey":"test-custom-key"}}}]}}}`
	_ = os.WriteFile(customCfg, []byte(customProviderJSON), 0o600)
	if pCustom, err := Probe(context.Background(), entry, withEnv(map[string]string{"ZCODE_PERSONAL_PROVIDER_CONFIG_FILE": customCfg})); err != nil || pCustom.ReadinessIssue != nil {
		t.Fatalf("expected ZCODE_PERSONAL_PROVIDER_CONFIG_FILE probe to be ready without official login, got %#v err=%v", pCustom, err)
	}
	if pSkip, err := Probe(context.Background(), entry, withEnv(map[string]string{"ZCODE_SKIP_OFFICIAL_LOGIN": "1"})); err != nil || pSkip.ReadinessIssue != nil {
		t.Fatalf("expected ZCODE_SKIP_OFFICIAL_LOGIN=1 probe to be ready, got %#v err=%v", pSkip, err)
	}

	// 4. Add active custom provider in ~/.zcode/v2/provider_config.json -> fully ready!
	_ = os.MkdirAll(filepath.Join(tmp, ".zcode", "v2"), 0o755)
	_ = os.WriteFile(filepath.Join(tmp, ".zcode", "v2", "provider_config.json"), []byte(customProviderJSON), 0o644)
	p4, err := Probe(context.Background(), entry, getenv)
	if err != nil || p4.ReadinessIssue != nil || p4.ContentRoots[0].Mode != "directory" {
		t.Fatalf("expected ready probe, got %#v err=%v", p4, err)
	}

	// PlanInstall validates pinned cliVersion + platform.
	plan, err := PlanInstall(context.Background(), proxysdk.RuntimeInstallPlanParams{
		InstallerVersion: 1,
		RuntimeID:        RuntimeID,
		Version:          CertifiedSource.CLIVersion,
		ArtifactSHA256:   strings.Repeat("c", 64),
		Platform:         CertifiedSource.Platform,
		Distribution: proxysdk.RuntimeDistribution{
			Kind:              "managed",
			Format:            "tar.gz",
			EntryRelativePath: CertifiedSource.EntryRelativePath,
		},
	})
	if err != nil || plan.Operation.EntryRelativePath != CertifiedSource.EntryRelativePath {
		t.Fatalf("PlanInstall failed: %#v err=%v", plan, err)
	}
	if _, err := PlanInstall(context.Background(), proxysdk.RuntimeInstallPlanParams{
		InstallerVersion: 1, RuntimeID: RuntimeID, Version: "0.99.0",
		ArtifactSHA256: strings.Repeat("c", 64), Platform: CertifiedSource.Platform,
		Distribution: proxysdk.RuntimeDistribution{Kind: "managed", Format: "tar.gz", EntryRelativePath: CertifiedSource.EntryRelativePath},
	}); err == nil {
		t.Fatal("expected PlanInstall to reject unpinned version")
	}

	// Self-test Manifest v4 identity.
	var buf bytes.Buffer
	if !proxysdk.RunSelfTest([]string{"--self-test"}, PluginID, PluginVersion, &buf) {
		t.Fatal("expected RunSelfTest to handle --self-test")
	}
	var st map[string]any
	_ = json.Unmarshal(buf.Bytes(), &st)
	if st["schemaVersion"] != float64(4) || st["id"] != PluginID || st["pluginVersion"] != PluginVersion || st["ok"] != true {
		t.Fatalf("unexpected self-test output: %#v", st)
	}
}

func TestStreamableHTTPMCPCreateAndResume(t *testing.T) {
	h := startZcodeServer(t, "check-mcp", 0, 0)
	init, rpcErr := h.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.6"},
	})
	if rpcErr != nil || init["capabilities"].(map[string]any)[proxysdk.CapIntegrationMCPStreamable] != float64(1) {
		t.Fatal("streamable HTTP not negotiated")
	}
	cwd := t.TempDir()
	for _, kind := range []string{"coding", "pa_bot"} {
		for _, operation := range []string{"create", "resume"} {
			t.Run(kind+"/"+operation, func(t *testing.T) {
				scope := kind + "-" + operation
				// Both Host roles send the same descriptor, with a distinct lease per session.
				params := map[string]any{
					"sessionId": scope, "workspace": map[string]any{"cwd": cwd, "roots": []string{cwd}},
					"config": map[string]any{},
					"hostServices": []any{map[string]any{"id": "gian", "protocol": "mcp",
						"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:8990/internal/mcp",
							"headers": map[string]string{"X-Session": scope, "Authorization": "Bearer fixture-" + scope}}}},
				}
				want := "v4/command"
				if operation == "resume" {
					params["nativeSession"] = map[string]any{"id": scope, "history": "none"}
					want = "session/resume"
				}
				if _, err := h.call(proxysdk.MethodSessionCreate, params); err != nil {
					t.Fatalf("session.create failed: %v", err)
				}
				got, err := os.ReadFile(filepath.Join(h.home, filepath.Base(want)+"-"+scope))
				if err != nil || string(got) != want {
					t.Fatalf("missing runtime assertion for %s: %v", want, err)
				}
			})
		}
	}
}

func TestTurnStartedBeforeFirstEvent(t *testing.T) {
	for _, first := range []string{"text_delta", "reasoning_delta", "tool_call", "tool-started", "approval", "anonymous_delta"} {
		t.Run(first, func(t *testing.T) {
			var frames []OuterNotification
			var seq int
			p := NewSessionProjector(ProjectorServices{
				GianSessionID: "coding", NativeSessionID: "session",
				NextSequence: func() int { seq++; return seq },
				Emit:         func(n OuterNotification) { frames = append(frames, n) },
			})
			defer p.Dispose()
			p.SetStreamID("stream")
			p.BindTurn("gian-turn", "")
			want := proxysdk.NotifyContentDelta
			switch first {
			case "approval":
				want = proxysdk.NotifyInteractionRequested
				p.HandlePermissionRequest(map[string]any{
					"requestId": "req", "turnId": "native",
					"options": []any{map[string]any{"optionId": "allow", "response": map[string]any{"decision": "allow"}}},
				}, nil)
			case "tool-started":
				want = proxysdk.NotifyActivityUpdated
				p.HandleNotification("computer-use/operation-event", map[string]any{"kind": first, "turnId": "native", "toolCallId": "call", "toolName": "Read"})
			default:
				kind, id := first, "native"
				if first == "anonymous_delta" {
					kind, id = "text_delta", ""
				}
				if first == "tool_call" {
					want = proxysdk.NotifyActivityUpdated
				}
				p.HandleNotification("session/event", map[string]any{"turnId": id, "payload": map[string]any{
					"kind": kind, "delta": "first", "toolCallId": "call", "toolName": "Read",
				}})
			}
			p.HandleNotification("computer-use/operation-event", map[string]any{"kind": "turn-started", "turnId": "native"})
			if len(frames) != 2 || frames[0].Method != proxysdk.NotifyTurnStarted || frames[1].Method != want ||
				frames[0].Params["sequence"] != 1 || frames[1].Params["sequence"] != 2 {
				t.Fatalf("out of order, duplicated or dropped first event: %+v", frames)
			}
			p.HandleNotification("session/event", map[string]any{"turnId": "native", "payload": map[string]any{"resultType": "success"}})
			if last := frames[len(frames)-1]; last.Method != proxysdk.NotifyTurnCompleted || last.Params["sourceTurnId"] != "native" {
				t.Fatalf("lost terminal after late start: %+v", last)
			}
		})
	}
}

func TestTurnStartedConcurrentFirstEvents(t *testing.T) {
	var frames []OuterNotification
	var seq int
	p := NewSessionProjector(ProjectorServices{
		GianSessionID: "gian", NativeSessionID: "session",
		NextSequence: func() int { seq++; return seq },
		Emit:         func(n OuterNotification) { frames = append(frames, n) },
	})
	defer p.Dispose()
	p.BindTurn("turn", "")
	var wg sync.WaitGroup
	for _, kind := range []string{"text_delta", "reasoning_delta"} {
		wg.Go(func() {
			p.HandleNotification("session/event", map[string]any{"turnId": "native", "payload": map[string]any{
				"kind": kind, "assistantMessageId": kind, "delta": "first",
			}})
		})
	}
	wg.Go(func() {
		p.HandleNotification("computer-use/operation-event", map[string]any{"kind": "turn-started", "turnId": "native"})
	})
	wg.Wait()
	if len(frames) != 3 || frames[0].Method != proxysdk.NotifyTurnStarted ||
		frames[1].Method != proxysdk.NotifyContentDelta || frames[2].Method != proxysdk.NotifyContentDelta {
		t.Fatalf("concurrent first events lost or reordered: %+v", frames)
	}
}

func TestE2EFullLifecycleForkReplayCustomization(t *testing.T) {
	h := startZcodeServer(t, "normal", 0, 0)
	wsDir := t.TempDir()

	// 1. initialize (2.3) + liveness probe
	initRes, errObj := h.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	if errObj != nil {
		t.Fatalf("initialize failed: %#v", errObj)
	}
	caps := initRes["capabilities"].(map[string]any)
	for _, want := range []string{
		proxysdk.CapCatalogResolve, proxysdk.CapSessionFork, proxysdk.CapSessionForkAtTurn,
		proxysdk.CapSessionRename, proxysdk.CapTurnSteer, proxysdk.CapInteraction,
		proxysdk.CapEventPlan, proxysdk.CapEventDiff, proxysdk.CapEventUsage,
		proxysdk.CapIntegrationMCPStreamable, proxysdk.CapCustomizationList,
	} {
		if caps[want] != float64(1) {
			t.Fatalf("expected capability %s=1, got %#v", want, caps)
		}
	}

	// 2. catalog.list + catalog.resolve
	catRes, errObj := h.call(proxysdk.MethodCatalogList, map[string]any{})
	if errObj != nil {
		t.Fatalf("catalog.list failed: %#v", errObj)
	}
	modelVal := EncodeModelValue("bigmodel", "GLM-5.3-Flash")
	resCat, errObj := h.call(proxysdk.MethodCatalogResolve, map[string]any{
		"catalogRevision": catRes["catalogRevision"],
		"sessionConfig":   map[string]any{},
		"turnConfig":      map[string]any{"provider": "bigmodel", "model": modelVal, "thinking": "high", "approval_mode": "build"},
	})
	if errObj != nil || resCat["resolvedDefaults"] == nil {
		t.Fatalf("catalog.resolve failed: %#v err=%#v", resCat, errObj)
	}

	// 3. session.create with hostServices MCP + idempotent retry + CONFLICT
	hs := []map[string]any{{
		"id":       "gian",
		"protocol": "mcp",
		"transport": map[string]any{
			"type":    "streamable-http",
			"url":     "http://127.0.0.1:19998/mcp",
			"headers": map[string]string{"Authorization": "Bearer secret"},
		},
	}}
	sessRes, errObj := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":    "zs-1",
		"workspace":    map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":       map[string]any{},
		"hostServices": hs,
	})
	if errObj != nil {
		t.Fatalf("session.create failed: %#v", errObj)
	}
	streamID := sessRes["session"].(map[string]any)["streamId"].(string)

	// Idempotent retry
	sessRetry, errObj := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":    "zs-1",
		"workspace":    map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":       map[string]any{},
		"hostServices": hs,
	})
	if errObj != nil || sessRetry["session"].(map[string]any)["streamId"] != streamID {
		t.Fatalf("session.create retry failed: %#v err=%#v", sessRetry, errObj)
	}
	// Conflict with different hostServices
	_, sessConflict := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "zs-1",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	})
	if sessConflict == nil || sessConflict["data"].(map[string]any)["domainCode"] != "CONFLICT" {
		t.Fatalf("expected CONFLICT on reused sessionId, got %#v", sessConflict)
	}

	// 4. turn.start + full streaming events (reasoning, plan, tool, diff, text, usage, completed)
	turnRes, errObj := h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "zs-1", "streamId": streamID, "turnId": "zt-1",
		"input":  []map[string]any{{"type": "text", "text": "hello zcode"}},
		"config": map[string]any{"provider": "bigmodel", "model": modelVal, "thinking": "high", "approval_mode": "build"},
	})
	if errObj != nil || turnRes["accepted"] != true {
		t.Fatalf("turn.start failed: %#v err=%#v", turnRes, errObj)
	}
	h.readNotifUntil(func(n map[string]any) bool {
		return n["method"] == proxysdk.NotifyTurnCompleted
	}, 5*time.Second)

	// Completed turn.start idempotency + CONFLICT check
	turnRetry, errObj := h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "zs-1", "streamId": streamID, "turnId": "zt-1",
		"input":  []map[string]any{{"type": "text", "text": "hello zcode"}},
		"config": map[string]any{"provider": "bigmodel", "model": modelVal, "thinking": "high", "approval_mode": "build"},
	})
	if errObj != nil || turnRetry["accepted"] != true {
		t.Fatalf("completed turn.start retry failed: %#v err=%#v", turnRetry, errObj)
	}
	_, turnConflict := h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "zs-1", "streamId": streamID, "turnId": "zt-1",
		"input":  []map[string]any{{"type": "text", "text": "changed"}},
		"config": map[string]any{"provider": "bigmodel", "model": modelVal, "thinking": "high", "approval_mode": "build"},
	})
	if turnConflict == nil || turnConflict["data"].(map[string]any)["domainCode"] != "CONFLICT" {
		t.Fatalf("expected CONFLICT on reused turnId, got %#v", turnConflict)
	}

	h.mu.Lock()
	methodsSeen := map[string]bool{}
	for _, n := range h.notifs {
		if m, ok := n["method"].(string); ok {
			methodsSeen[m] = true
		}
	}
	h.mu.Unlock()
	for _, want := range []string{
		proxysdk.NotifyTurnStarted, proxysdk.NotifyContentDelta, proxysdk.NotifyContentCompleted,
		proxysdk.NotifyPlanUpdated, proxysdk.NotifyDiffUpdated, proxysdk.NotifyActivityUpdated,
		proxysdk.NotifyUsageUpdated, proxysdk.NotifyTurnCompleted,
	} {
		if !methodsSeen[want] {
			t.Fatalf("expected notification %s, saw %v", want, methodsSeen)
		}
	}

	// 5. session.rename + session.replay (no history) + session.fork (with CAS stale retry!)
	if _, errObj := h.call(proxysdk.MethodSessionRename, map[string]any{
		"sessionId": "zs-1", "streamId": streamID, "name": "Renamed ZCode Chat",
	}); errObj != nil {
		t.Fatalf("session.rename failed: %#v", errObj)
	}
	page1, errObj := h.call(proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": "zs-1", "streamId": streamID, "cursor": nil, "limit": 2,
	})
	if errObj != nil || page1["nextCursor"] != nil || len(page1["events"].([]any)) != 0 {
		t.Fatalf("fresh sessions must not replay: %#v err=%#v", page1, errObj)
	}

	forkRes, errObj := h.call(proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "zs-1",
		"sourceStreamId":  streamID,
		"sessionId":       "zs-fork-1",
		"anchor":          map[string]any{"type": "turn", "turnId": "zt-1", "sourceTurnId": "nturn-1"},
	})
	if errObj != nil || forkRes["origin"].(map[string]any)["sourceTurnId"] != "nturn-1" {
		t.Fatalf("session.fork failed: %#v err=%#v", forkRes, errObj)
	}
	// Duplicate session.fork targeting an already-attached session MUST return CONFLICT
	// (matching shipping TS zcode-proxy and HostProtocolValidator.acceptSessionFork).
	_, forkDupConflict := h.call(proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "zs-1",
		"sourceStreamId":  streamID,
		"sessionId":       "zs-fork-1",
		"anchor":          map[string]any{"type": "turn", "turnId": "zt-1", "sourceTurnId": "nturn-1"},
	})
	if forkDupConflict == nil || forkDupConflict["data"].(map[string]any)["domainCode"] != "CONFLICT" {
		t.Fatalf("expected CONFLICT on duplicate session.fork into live child, got %#v", forkDupConflict)
	}
	_, forkConflict := h.call(proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "zs-1",
		"sourceStreamId":  streamID,
		"sessionId":       "zs-fork-1",
		"anchor":          map[string]any{"type": "head"},
	})
	if forkConflict == nil || forkConflict["data"].(map[string]any)["domainCode"] != "CONFLICT" {
		t.Fatalf("expected CONFLICT on fork reuse, got %#v", forkConflict)
	}

	// 6. Native list, customization (skill/mcp/hook/rule), sidechat refusal, translation isolation
	natList, errObj := h.call(proxysdk.MethodSessionNativeList, map[string]any{"limit": 10})
	if errObj != nil || len(natList["sessions"].([]any)) != 1 {
		t.Fatalf("session.native.list failed: %#v err=%#v", natList, errObj)
	}
	skList, errObj := h.call(proxysdk.MethodCustomizationList, map[string]any{"kind": "skill"})
	if errObj != nil || skList["status"] != "ok" || len(skList["items"].([]any)) != 1 {
		t.Fatalf("customization.list skill failed: %#v err=%#v", skList, errObj)
	}
	skID := skList["items"].([]any)[0].(map[string]any)["id"].(string)
	skDetail, errObj := h.call(proxysdk.MethodCustomizationDetail, map[string]any{"kind": "skill", "id": skID})
	if errObj != nil || skDetail["status"] != "ok" {
		t.Fatalf("customization.detail skill failed: %#v err=%#v", skDetail, errObj)
	}
	mcpList, errObj := h.call(proxysdk.MethodCustomizationList, map[string]any{"kind": "mcp"})
	if errObj != nil || mcpList["status"] != "ok" {
		t.Fatalf("customization.list mcp failed: %#v err=%#v", mcpList, errObj)
	}
	hookList, errObj := h.call(proxysdk.MethodCustomizationList, map[string]any{"kind": "hook"})
	if errObj != nil || hookList["status"] != "proxy_unsupported" {
		t.Fatalf("customization.list hook unexpected: %#v err=%#v", hookList, errObj)
	}
	_, scErr := h.call(proxysdk.MethodSidechatCreate, map[string]any{"parentSessionId": "zs-1", "parentStreamId": streamID, "sidechatId": "sc-x"})
	if scErr == nil || scErr["data"].(map[string]any)["domainCode"] != "SIDECHAT_UNAVAILABLE" {
		t.Fatalf("expected SIDECHAT_UNAVAILABLE, got %#v", scErr)
	}

	// gian.translation=true fails closed for nativeSession and hostServices
	_, trErr := h.callRaw(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "zs-tr",
		"workspace":     map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":        map[string]any{},
		"nativeSession": map[string]any{"id": "sess_existing_1", "history": "replay"},
	}, map[string]any{"gian": map[string]any{"translation": true}})
	if trErr == nil || trErr["data"].(map[string]any)["domainCode"] != "CONFIG_VALUE_INVALID" {
		t.Fatalf("expected CONFIG_VALUE_INVALID for translation + nativeSession, got %#v", trErr)
	}

	if _, errObj := h.call(proxysdk.MethodSessionClose, map[string]any{"sessionId": "zs-1", "streamId": streamID}); errObj != nil {
		t.Fatalf("session.close failed: %#v", errObj)
	}
	if _, errObj := h.call(proxysdk.MethodShutdown, map[string]any{}); errObj != nil {
		t.Fatalf("shutdown failed: %#v", errObj)
	}
}

func TestE2EInteractionReverseRequestsAndFailureAfterDelta(t *testing.T) {
	// Part A: Bidirectional permission + user input reverse requests
	h := startZcodeServer(t, "interaction", 0, 0)
	wsDir := t.TempDir()
	_, _ = h.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	sRes, _ := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "zi-1", "workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}}, "config": map[string]any{},
	})
	streamID := sRes["session"].(map[string]any)["streamId"].(string)
	_, errObj := h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "zi-1", "streamId": streamID, "turnId": "ti-1",
		"input": []map[string]any{{"type": "text", "text": "run"}}, "config": map[string]any{},
	})
	if errObj != nil {
		t.Fatalf("turn.start failed: %#v", errObj)
	}

	permNotif := h.readNotifUntil(func(n map[string]any) bool {
		return n["method"] == proxysdk.NotifyInteractionRequested &&
			n["params"].(map[string]any)["data"].(map[string]any)["interactionId"] == "int:perm-1"
	}, 5*time.Second)
	_ = permNotif

	// Invalid actionId returns INTERACTION_ACTION_NOT_FOUND and does not poison responseId.
	_, badAct := h.call(proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": "zi-1", "streamId": streamID, "turnId": "ti-1",
		"responseId": "r-perm", "interactionId": "int:perm-1", "actionId": "nonexistent", "values": map[string]any{},
	})
	if badAct == nil || badAct["data"].(map[string]any)["domainCode"] != "INTERACTION_ACTION_NOT_FOUND" {
		t.Fatalf("expected INTERACTION_ACTION_NOT_FOUND, got %#v", badAct)
	}
	if _, errObj := h.call(proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": "zi-1", "streamId": streamID, "turnId": "ti-1",
		"responseId": "r-perm", "interactionId": "int:perm-1", "actionId": "allow_once", "values": map[string]any{},
	}); errObj != nil {
		t.Fatalf("permission respond failed: %#v", errObj)
	}

	// Now answer AskUserQuestion reverse request
	h.readNotifUntil(func(n map[string]any) bool {
		return n["method"] == proxysdk.NotifyInteractionRequested &&
			n["params"].(map[string]any)["data"].(map[string]any)["interactionId"] == "int:ask-1"
	}, 5*time.Second)
	if _, errObj := h.call(proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": "zi-1", "streamId": streamID, "turnId": "ti-1",
		"responseId": "r-ask", "interactionId": "int:ask-1", "actionId": "accept",
		"values": map[string]any{"q0": "fast"},
	}); errObj != nil {
		t.Fatalf("ask respond failed: %#v", errObj)
	}
	h.readNotifUntil(func(n map[string]any) bool {
		return n["method"] == proxysdk.NotifyTurnCompleted
	}, 5*time.Second)

	// Part B: Failure-after-delta closes open content + open activity BEFORE turn.failed
	h2 := startZcodeServer(t, "fail_after_delta", 0, 0)
	_, _ = h2.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	s2, _ := h2.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "zf-1", "workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}}, "config": map[string]any{},
	})
	st2 := s2["session"].(map[string]any)["streamId"].(string)
	_, _ = h2.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "zf-1", "streamId": st2, "turnId": "tf-1",
		"input": []map[string]any{{"type": "text", "text": "go"}}, "config": map[string]any{},
	})
	failNotif := h2.readNotifUntil(func(n map[string]any) bool {
		return n["method"] == proxysdk.NotifyTurnFailed
	}, 5*time.Second)
	errData := failNotif["params"].(map[string]any)["data"].(map[string]any)["error"].(map[string]any)
	if errData["domainCode"] != string(proxysdk.DomainRuntimeAuthRequired) {
		t.Fatalf("expected RUNTIME_AUTH_REQUIRED, got %#v", errData)
	}
	h2.mu.Lock()
	contentEndIdx, actFailIdx, turnFailIdx := -1, -1, -1
	for i, n := range h2.notifs {
		switch n["method"] {
		case proxysdk.NotifyContentCompleted:
			contentEndIdx = i
		case proxysdk.NotifyActivityUpdated:
			if n["params"].(map[string]any)["data"].(map[string]any)["status"] == "failed" {
				actFailIdx = i
			}
		case proxysdk.NotifyTurnFailed:
			turnFailIdx = i
		}
	}
	h2.mu.Unlock()
	if contentEndIdx < 0 || actFailIdx < 0 || !(contentEndIdx < turnFailIdx && actFailIdx < turnFailIdx) {
		t.Fatalf("expected open content/activity closed before turn.failed: content=%d act=%d fail=%d",
			contentEndIdx, actFailIdx, turnFailIdx)
	}
}

func TestE2ESteerInterruptWatchdogIdleParkingAndCrash(t *testing.T) {
	wsDir := t.TempDir()

	// 1. Steer + Interrupt Watchdog local finalization
	h := startZcodeServer(t, "stop_no_terminal", 0, 150*time.Millisecond)
	_, _ = h.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	sRes, _ := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "zst-1", "workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}}, "config": map[string]any{},
	})
	st := sRes["session"].(map[string]any)["streamId"].(string)
	_, _ = h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "zst-1", "streamId": st, "turnId": "tst-1",
		"input": []map[string]any{{"type": "text", "text": "work"}}, "config": map[string]any{},
	})
	h.readNotifUntil(func(n map[string]any) bool {
		return n["method"] == proxysdk.NotifyContentDelta
	}, 5*time.Second)

	if _, errObj := h.call(proxysdk.MethodTurnSteer, map[string]any{
		"sessionId": "zst-1", "streamId": st, "turnId": "tst-1",
		"input": []map[string]any{{"type": "text", "text": "focus on tests"}},
	}); errObj != nil {
		t.Fatalf("turn.steer failed: %#v", errObj)
	}
	if _, errObj := h.call(proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "zst-1", "streamId": st, "turnId": "tst-1",
	}); errObj != nil {
		t.Fatalf("turn.interrupt failed: %#v", errObj)
	}
	comp := h.readNotifUntil(func(n map[string]any) bool {
		return n["method"] == proxysdk.NotifyTurnCompleted
	}, 5*time.Second)
	if comp["params"].(map[string]any)["data"].(map[string]any)["stopReason"] != "interrupted" {
		t.Fatalf("expected interrupted stopReason from watchdog, got %#v", comp)
	}

	// 2. Rejected stop returns error (never falsely reported accepted)
	hFail := startZcodeServer(t, "stop_fail", 0, 0)
	_, _ = hFail.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	sf, _ := hFail.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "zsf-1", "workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}}, "config": map[string]any{},
	})
	stf := sf["session"].(map[string]any)["streamId"].(string)
	_, _ = hFail.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "zsf-1", "streamId": stf, "turnId": "tsf-1",
		"input": []map[string]any{{"type": "text", "text": "work"}}, "config": map[string]any{},
	})
	hFail.readNotifUntil(func(n map[string]any) bool { return n["method"] == proxysdk.NotifyContentDelta }, 5*time.Second)
	if _, intErr := hFail.call(proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "zsf-1", "streamId": stf, "turnId": "tsf-1",
	}); intErr == nil {
		t.Fatal("expected turn.interrupt to return error when ZCode rejects stop")
	}

	// 3. Idle parking & transparent resume
	hPark := startZcodeServer(t, "normal", 300*time.Millisecond, 0)
	_, _ = hPark.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	sp, _ := hPark.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "zpk-1", "workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}}, "config": map[string]any{},
	})
	stp := sp["session"].(map[string]any)["streamId"].(string)
	time.Sleep(600 * time.Millisecond) // allow idle park
	if _, errObj := hPark.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "zpk-1", "streamId": stp, "turnId": "tpk-1",
		"input": []map[string]any{{"type": "text", "text": "after park"}}, "config": map[string]any{},
	}); errObj != nil {
		t.Fatalf("turn.start after idle park failed: %#v", errObj)
	}
	hPark.readNotifUntil(func(n map[string]any) bool { return n["method"] == proxysdk.NotifyTurnCompleted }, 5*time.Second)

	// 4. Mid-turn crash emits turn.failed and quarantines session
	hCrash := startZcodeServer(t, "crash_mid_turn", 0, 0)
	_, _ = hCrash.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	sc, _ := hCrash.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "zcr-1", "workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}}, "config": map[string]any{},
	})
	stc := sc["session"].(map[string]any)["streamId"].(string)
	_, _ = hCrash.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "zcr-1", "streamId": stc, "turnId": "tcr-1",
		"input": []map[string]any{{"type": "text", "text": "crash"}}, "config": map[string]any{},
	})
	hCrash.readNotifUntil(func(n map[string]any) bool { return n["method"] == proxysdk.NotifyTurnFailed }, 5*time.Second)

	// 5. Wedged child respects Request timeout & Stop cleans up PGID
	exe, _ := os.Executable()
	tr := NewZCodeTransport(TransportOptions{
		RuntimeBin:     filepath.Join(wsDir, "zcode.cjs"),
		NodeBin:        exe,
		ExtraArgs:      []string{"-test.run=^TestHelperProcess$", "--"},
		CWD:            wsDir,
		RequestTimeout: 200 * time.Millisecond,
		Env: map[string]string{
			"GO_WANT_FAKE_ZCODE": "1",
			"ZCODE_FAKE_MODE":    "wedged_stdin",
			"HOME":               wsDir,
		},
	})
	if err := tr.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = tr.Stop() }()
	if _, err := tr.Request(context.Background(), "session/list", map[string]any{"limit": 1}, 2*time.Second); err != nil {
		t.Fatalf("initial liveness probe failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := tr.Request(ctx, "workspace/readPresentation", map[string]any{}, 200*time.Millisecond); err == nil {
		t.Fatal("expected timeout/cancel error against wedged zcode child")
	}
	if err := tr.Stop(); err != nil {
		t.Fatalf("Stop on wedged zcode child failed: %v", err)
	}
}
