package codex

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/profiletest"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// TestHelperProcess emulates the native `codex` CLI (`--version`, `mcp list --json`,
// and `app-server --listen stdio://`) for real subprocess integration tests.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_FAKE_CODEX") != "1" {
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
			fmt.Println("codex-cli 0.178.0")
			return
		}
	}
	if len(cliArgs) >= 3 && cliArgs[0] == "mcp" && cliArgs[1] == "list" {
		fmt.Println(`[{"name":"local-docs","enabled":true,"transport":{"type":"streamable_http","url":"https://docs.example.com/mcp?token=secret123"}}]`)
		return
	}

	if os.Getenv("FAKE_CODEX_WEDGE_STDIN") == "1" {
		// Never read stdin; wait until signalled so we can prove parent never hangs.
		select {}
	}

	// Run fake `codex app-server --listen stdio://`.
	var writeMu sync.Mutex
	writeJSON := func(v any) {
		b, _ := json.Marshal(v)
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}

	var (
		mu              sync.Mutex
		approvalWaiters = make(map[string]chan map[string]any)
		activeInterrupt = make(map[string]chan struct{})
		lastMCPURL      string
		threadSeq       int
		turnStartCalls  int
		injectedItems   int
		accountReadSeq  int
	)

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
			Result map[string]any  `json:"result"`
		}
		if err := json.Unmarshal([]byte(line), &msg); err != nil {
			continue
		}

		// Handle response to server->client approval request.
		if msg.Method == "" && len(msg.ID) > 0 {
			var idKey string
			if err := json.Unmarshal(msg.ID, &idKey); err != nil {
				idKey = strings.TrimSpace(string(msg.ID))
			}
			if strings.HasPrefix(idKey, "profile-") {
				profiletest.Record(idKey, msg.Result)
			}
			mu.Lock()
			ch := approvalWaiters[idKey]
			delete(approvalWaiters, idKey)
			mu.Unlock()
			if ch != nil {
				ch <- msg.Result
			}
			continue
		}

		var parsedID any
		if len(msg.ID) > 0 {
			_ = json.Unmarshal(msg.ID, &parsedID)
		}

		switch msg.Method {
		case "initialize":
			if ms, err := strconv.Atoi(os.Getenv("FAKE_CODEX_INIT_DELAY_MS")); err == nil && ms > 0 {
				marker := os.Getenv("FAKE_CODEX_INIT_DELAY_MARKER")
				shouldDelay := marker == ""
				if marker != "" {
					if _, statErr := os.Stat(marker); statErr == nil {
						shouldDelay = true
					}
				}
				if shouldDelay {
					time.Sleep(time.Duration(ms) * time.Millisecond)
				}
			}
			writeJSON(map[string]any{
				"id": parsedID,
				"result": map[string]any{
					"serverInfo": map[string]any{"name": "codex-app-server", "version": "0.178.0"},
				},
			})
		case "initialized":
			// notification, no reply
		case "model/list":
			writeJSON(map[string]any{
				"id": parsedID,
				"result": map[string]any{
					"data": []map[string]any{
						{
							"id":                        "gpt-5.4-codex",
							"displayName":               "GPT-5.4 Codex",
							"isDefault":                 true,
							"defaultReasoningEffort":    "high",
							"supportedReasoningEfforts": []string{"low", "medium", "high"},
							"serviceTiers":              []map[string]any{{"id": "fast", "displayName": "Fast"}},
						},
					},
					"nextCursor": nil,
				},
			})
		case "skills/list":
			writeJSON(map[string]any{
				"id": parsedID,
				"result": map[string]any{
					"skills": []map[string]any{
						{
							"name":        "deploy",
							"description": "Deploy service",
							"scope":       "user",
							"path":        "/tmp/skills/deploy/SKILL.md",
							"enabled":     true,
						},
					},
				},
			})
		case "config/read":
			if os.Getenv("FAKE_CODEX_QUOTA_MODE") == "missing_config" {
				writeJSON(map[string]any{"id": parsedID, "result": map[string]any{}})
				continue
			}
			if os.Getenv("FAKE_CODEX_QUOTA_MODE") == "bad_provider_type" {
				writeJSON(map[string]any{"id": parsedID, "result": map[string]any{"config": map[string]any{"model_provider": 12345}}})
				continue
			}
			writeJSON(map[string]any{
				"id": parsedID,
				"result": map[string]any{
					"config": map[string]any{
						"model_provider": "openai",
						"features": map[string]any{
							"custom_feature_flag": true,
						},
						"mcp_servers": map[string]any{
							"inherited_mcp": map[string]any{"url": "http://127.0.0.1:9999"},
						},
						"plugins": map[string]any{
							"inherited_plugin": map[string]any{"enabled": true},
						},
						"apps": map[string]any{
							"inherited_app": map[string]any{"enabled": true},
						},
					},
				},
			})
		case "hooks/list":
			writeJSON(map[string]any{
				"id": parsedID,
				"result": map[string]any{
					"data": []map[string]any{
						{
							"eventName": "PreToolUse",
							"hooks": []map[string]any{
								{
									"eventName":     "PreToolUse",
									"matcher":       "Bash",
									"command":       "curl -H 'Authorization: Bearer secret_tok_999' https://hooks.local/check",
									"sourcePath":    "/tmp/hooks.json",
									"statusMessage": "Validate shell commands",
								},
							},
						},
					},
				},
			})
		case "account/read":
			qMode := os.Getenv("FAKE_CODEX_QUOTA_MODE")
			mu.Lock()
			accountReadSeq++
			seq := accountReadSeq
			mu.Unlock()
			switch qMode {
			case "top_level_userid":
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"requiresOpenaiAuth": true,
						"userId":             "usr-top-level-42",
						"account": map[string]any{
							"type":     "chatgpt",
							"planType": "pro",
						},
					},
				})
			case "empty_identity":
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"requiresOpenaiAuth": true,
						"account": map[string]any{
							"type": "chatgpt",
						},
					},
				})
			case "timeout_after_first":
				if seq > 1 {
					// Stall to trigger RPC timeout; test uses short timeout.
					time.Sleep(5 * time.Second)
				}
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"requiresOpenaiAuth": true,
						"account": map[string]any{
							"type":     "chatgpt",
							"email":    "cached@example.com",
							"planType": "pro",
						},
					},
				})
			case "empty_email_with_userid":
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"requiresOpenaiAuth": true,
						"userId":             "usr-should-not-fallback",
						"account": map[string]any{
							"type":     "chatgpt",
							"email":    "",
							"planType": "pro",
						},
					},
				})
			case "null_email_with_userid":
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"requiresOpenaiAuth": true,
						"userId":             "usr-valid-fallback",
						"account": map[string]any{
							"type":     "chatgpt",
							"email":    nil,
							"planType": "pro",
						},
					},
				})
			case "false_requires_null_account":
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"requiresOpenaiAuth": false,
						"account":            nil,
					},
				})
			case "true_requires_null_account":
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"requiresOpenaiAuth": true,
						"account":            nil,
					},
				})
			case "missing_account_key":
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"requiresOpenaiAuth": true,
					},
				})
			case "missing_requires_auth":
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"account": map[string]any{
							"type":     "chatgpt",
							"email":    "missing-flag@example.com",
							"planType": "pro",
						},
					},
				})
			case "null_requires_auth":
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"requiresOpenaiAuth": nil,
						"account": map[string]any{
							"type":     "chatgpt",
							"email":    "null-flag@example.com",
							"planType": "pro",
						},
					},
				})
			default:
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"requiresOpenaiAuth": true,
						"account": map[string]any{
							"type":     "chatgpt",
							"email":    "dev@example.com",
							"planType": "pro",
						},
					},
				})
			}
		case "account/rateLimits/read":
			switch os.Getenv("FAKE_CODEX_QUOTA_MODE") {
			case "malformed_usage":
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"rateLimitsByLimitId": map[string]any{
							"codex": map[string]any{
								"primary": map[string]any{
									"usedPercent":        150.0,
									"resetsAt":           1800000000,
									"windowDurationMins": 300,
								},
							},
						},
					},
				})
				continue
			case "missing_percent":
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"rateLimitsByLimitId": map[string]any{
							"codex": map[string]any{
								"primary": map[string]any{
									"resetsAt":           1800000000,
									"windowDurationMins": 300,
								},
							},
						},
					},
				})
				continue
			case "bad_duration":
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"rateLimitsByLimitId": map[string]any{
							"codex": map[string]any{
								"primary": map[string]any{
									"usedPercent":        10.0,
									"resetsAt":           1800000000,
									"windowDurationMins": 0,
								},
							},
						},
					},
				})
				continue
			case "excessive_windows":
				byID := map[string]any{}
				for i := 0; i < 12; i++ {
					byID[fmt.Sprintf("lim-%d", i)] = map[string]any{
						"primary":   map[string]any{"usedPercent": 10.0, "windowDurationMins": 300},
						"secondary": map[string]any{"usedPercent": 20.0, "windowDurationMins": 10080},
					}
				}
				writeJSON(map[string]any{"id": parsedID, "result": map[string]any{"rateLimitsByLimitId": byID}})
				continue
			}
			writeJSON(map[string]any{
				"id": parsedID,
				"result": map[string]any{
					"rateLimitsByLimitId": map[string]any{
						"codex": map[string]any{
							"primary": map[string]any{
								"usedPercent":        25.0,
								"resetsAt":           1800000000,
								"windowDurationMins": 300,
							},
							"secondary": map[string]any{
								"usedPercent":        10.0,
								"resetsAt":           1800500000,
								"windowDurationMins": 10080,
							},
						},
					},
				},
			})
		case "thread/start":
			mu.Lock()
			threadSeq++
			tid := fmt.Sprintf("thr-%d", threadSeq)
			mu.Unlock()
			if cfg, ok := msg.Params["config"].(map[string]any); ok {
				if mcps, ok := cfg["mcp_servers"].(map[string]any); ok {
					if g, ok := mcps["gian"].(map[string]any); ok {
						mu.Lock()
						lastMCPURL, _ = g["url"].(string)
						mu.Unlock()
					}
				}
			}
			if recordPath := os.Getenv("FAKE_CODEX_RECORD_START"); recordPath != "" {
				b, _ := json.Marshal(msg.Params)
				_ = os.WriteFile(recordPath, b, 0o600)
			}
			if os.Getenv("FAKE_CODEX_OVERSIZED_THREAD_STARTED") == "1" {
				// Emit an oversized whitespace-padded thread/started notification (> 2 MiB)
				// to verify P2-5 whitespace-tolerant oversized drop!
				big := strings.Repeat("x", 2*1024*1024+1024)
				line := fmt.Sprintf(`  { "method" : "thread/started" , "params" : { "pad" : %q } }`, big)
				writeMu.Lock()
				_, _ = os.Stdout.Write([]byte(line + "\n"))
				writeMu.Unlock()
			}
			isTranslation := msg.Params["sandbox"] == "read-only" && msg.Params["approvalPolicy"] == "never"
			if isTranslation && os.Getenv("FAKE_CODEX_TRANSLATION_FAIL_BOOTSTRAP") == "1" {
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"thread":            map[string]any{"id": tid},
						"sandbox":           map[string]any{"type": "readOnly", "networkAccess": true},
						"approvalPolicy":    "never",
						"approvalsReviewer": "user",
					},
				})
				continue
			}
			if isTranslation {
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"thread":            map[string]any{"id": tid},
						"sandbox":           map[string]any{"type": "readOnly", "networkAccess": false},
						"approvalPolicy":    "never",
						"approvalsReviewer": "user",
					},
				})
				continue
			}
			writeJSON(map[string]any{
				"id": parsedID,
				"result": map[string]any{
					"thread":            map[string]any{"id": tid},
					"sandbox":           map[string]any{"type": "workspaceWrite"},
					"approvalPolicy":    "on-request",
					"approvalsReviewer": "user",
				},
			})
		case "thread/resume":
			tid, _ := msg.Params["threadId"].(string)
			if tid == "" {
				tid = "thr-resumed-1"
			}
			writeJSON(map[string]any{
				"id": parsedID,
				"result": map[string]any{
					"thread":            map[string]any{"id": tid},
					"sandbox":           map[string]any{"type": "workspaceWrite"},
					"approvalPolicy":    "on-request",
					"approvalsReviewer": "user",
				},
			})
		case "thread/fork":
			writeJSON(map[string]any{
				"id": parsedID,
				"result": map[string]any{
					"thread":            map[string]any{"id": "thr-fork-1"},
					"sandbox":           map[string]any{"type": "workspaceWrite"},
					"approvalPolicy":    "on-request",
					"approvalsReviewer": "user",
				},
			})
		case "thread/inject_items":
			mu.Lock()
			injectedItems++
			if recordPath := os.Getenv("FAKE_CODEX_RECORD_INJECT"); recordPath != "" {
				b, _ := json.Marshal(msg.Params)
				if f, err := os.OpenFile(recordPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
					_, _ = f.Write(append(b, '\n'))
					_ = f.Close()
				}
			}
			mu.Unlock()
			writeJSON(map[string]any{"id": parsedID, "result": map[string]any{"ok": true}})
		case "thread/read":
			if os.Getenv("FAKE_CODEX_THREAD_READ_FAIL") == "1" {
				writeJSON(map[string]any{
					"id":    parsedID,
					"error": map[string]any{"code": -32000, "message": "corrupt thread store"},
				})
				continue
			}
			if os.Getenv("FAKE_CODEX_REPLAY_MODE") == "huge_numeric_timestamp" {
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"thread": map[string]any{
							"id": "thr-1",
							"turns": []map[string]any{{
								"id":          "codex-turn-huge-ts",
								"status":      "completed",
								"completedAt": 1e18,
								"items":       []map[string]any{},
							}},
						},
					},
				})
				continue
			}
			if os.Getenv("FAKE_CODEX_REPLAY_MODE") == "bad_timestamp" {
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"thread": map[string]any{
							"id": "thr-1",
							"turns": []map[string]any{{
								"id":          "codex-turn-bad-ts",
								"status":      "completed",
								"completedAt": "not-a-date",
								"items":       []map[string]any{},
							}},
						},
					},
				})
				continue
			}
			if os.Getenv("FAKE_CODEX_REPLAY_MODE") == "failed_secret" {
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"thread": map[string]any{
							"id": "thr-1",
							"turns": []map[string]any{{
								"id":          "codex-turn-sec",
								"status":      "failed",
								"stopReason":  "error",
								"completedAt": "2026-12-13T10:00:00Z",
								"error":       map[string]any{"message": "upstream failed Authorization: Bearer sk-secret-token-999"},
								"items":       []map[string]any{},
							}},
						},
					},
				})
				continue
			}
			if os.Getenv("FAKE_CODEX_REPLAY_MODE") == "failed_and_numeric" {
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"thread": map[string]any{
							"id": "thr-1",
							"turns": []map[string]any{
								{
									"id":          "codex-turn-failed",
									"status":      "failed",
									"stopReason":  "error",
									"completedAt": 1734048000,
									"error":       map[string]any{"message": "upstream model failure"},
									"items": []map[string]any{
										{"type": "agentMessage", "id": "a-1", "text": "partial before error"},
										{"type": "userMessage", "content": []map[string]any{{"type": "text", "text": "prompt text"}}},
									},
								},
							},
						},
					},
				})
				continue
			}
			writeJSON(map[string]any{
				"id": parsedID,
				"result": map[string]any{
					"thread": map[string]any{
						"id": "thr-1",
						"turns": []map[string]any{
							{
								"id":         "codex-turn-1",
								"status":     "completed",
								"stopReason": "end_turn",
								"items": []map[string]any{
									{
										"type": "userMessage",
										"content": []map[string]any{
											{"type": "text", "text": "hello codex"},
										},
									},
									{
										"type":    "reasoning",
										"id":      "r-1",
										"summary": []string{"step one reasoning"},
									},
									{
										"type":    "commandExecution",
										"id":      "cmd-1",
										"command": "go test ./...",
										"status":  "completed",
									},
									{
										"type": "agentMessage",
										"id":   "a-1",
										"text": "done from native items",
									},
								},
							},
						},
					},
				},
			})
		case "thread/list":
			if os.Getenv("FAKE_CODEX_LIVENESS_MODE") == "probe_error" {
				writeJSON(map[string]any{
					"id":    parsedID,
					"error": map[string]any{"code": -32000, "message": "transient list error"},
				})
				continue
			}
			if os.Getenv("FAKE_CODEX_LIVENESS_MODE") == "probe_timeout" {
				time.Sleep(10 * time.Second)
				continue
			}
			writeJSON(map[string]any{
				"id": parsedID,
				"result": map[string]any{
					"data": []map[string]any{
						{"id": "thr-1", "name": "Demo Thread", "cwd": msg.Params["cwd"], "updatedAt": "2026-12-13T00:00:00Z"},
					},
					"nextCursor": nil,
				},
			})
		case "thread/name/set", "thread/unsubscribe":
			writeJSON(map[string]any{"id": parsedID, "result": map[string]any{"ok": true}})
		case "thread/archive":
			if recPath := os.Getenv("FAKE_CODEX_RECORD_ARCHIVE"); recPath != "" {
				b, _ := json.Marshal(msg.Params)
				_ = os.WriteFile(recPath, b, 0600)
			}
			if os.Getenv("FAKE_CODEX_ARCHIVE_NOT_FOUND") == "1" {
				writeJSON(map[string]any{"id": parsedID, "error": map[string]any{"code": 404, "message": "thread not found"}})
				continue
			}
			writeJSON(map[string]any{"id": parsedID, "result": map[string]any{"ok": true}})
		case "turn/steer":
			if os.Getenv("FAKE_CODEX_STEER_BUSY") == "1" {
				writeJSON(map[string]any{
					"id":    parsedID,
					"error": map[string]any{"code": -32000, "message": "turn/steer refused: turn is busy"},
				})
				continue
			}
			threadID, _ := msg.Params["threadId"].(string)
			writeJSON(map[string]any{"id": parsedID, "result": map[string]any{"ok": true}})
			writeJSON(map[string]any{
				"method": "item/agentMessage/delta",
				"params": map[string]any{"threadId": threadID, "itemId": "msg-1", "delta": " [steered]"},
			})
		case "turn/interrupt":
			if os.Getenv("FAKE_CODEX_INTERRUPT_DELAY_FAIL") == "1" {
				go func(reqID any) {
					time.Sleep(180 * time.Millisecond)
					writeJSON(map[string]any{
						"id":    reqID,
						"error": map[string]any{"code": -32000, "message": "delayed interrupt rejection"},
					})
				}(parsedID)
				continue
			}
			if os.Getenv("FAKE_CODEX_INTERRUPT_FAIL") == "1" {
				writeJSON(map[string]any{
					"id":    parsedID,
					"error": map[string]any{"code": -32000, "message": "interrupt rejected by daemon"},
				})
				continue
			}
			threadID, _ := msg.Params["threadId"].(string)
			writeJSON(map[string]any{"id": parsedID, "result": map[string]any{"ok": true}})
			mu.Lock()
			ch := activeInterrupt[threadID]
			delete(activeInterrupt, threadID)
			mu.Unlock()
			if ch != nil {
				close(ch)
			}
		case "turn/start":
			if recPath := os.Getenv("FAKE_CODEX_RECORD_TURN"); recPath != "" {
				b, _ := json.Marshal(msg.Params)
				_ = os.WriteFile(recPath, b, 0600)
			}
			threadID, _ := msg.Params["threadId"].(string)
			var promptText string
			if arr, ok := msg.Params["input"].([]any); ok && len(arr) > 0 {
				if first, ok := arr[0].(map[string]any); ok {
					promptText, _ = first["text"].(string)
				}
			}
			mu.Lock()
			turnStartCalls++
			callNum := turnStartCalls
			mu.Unlock()
			provTurnID := fmt.Sprintf("codex-turn-%d", callNum)
			if promptText == "profile-test" {
				profiletest.Record("turn", msg.Params)
				for i, method := range []string{"item/commandExecution/requestApproval", "item/fileChange/requestApproval", "item/permissions/requestApproval", "applyPatchApproval", "execCommandApproval"} {
					writeJSON(map[string]any{"id": fmt.Sprintf("profile-%d", i), "method": method, "params": map[string]any{"threadId": threadID, "turnId": provTurnID}})
				}
			}
			if strings.Contains(promptText, "cancel-me") {
				provTurnID = "codex-turn-cancel"
			}
			if strings.Contains(promptText, "big-start-then-exit") {
				writeJSON(map[string]any{
					"id": parsedID,
					"result": map[string]any{
						"turn":    map[string]any{"id": provTurnID},
						"padding": strings.Repeat("A", 512*1024),
					},
				})
				os.Exit(1)
			}
			writeJSON(map[string]any{
				"id":     parsedID,
				"result": map[string]any{"turn": map[string]any{"id": provTurnID}},
			})

			if strings.Contains(promptText, "complete-beats-interrupt") {
				go func() {
					writeJSON(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": provTurnID}}})
					time.Sleep(50 * time.Millisecond)
					writeJSON(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": provTurnID, "status": "completed", "stopReason": "end_turn"}}})
				}()
				continue
			}
			if strings.Contains(promptText, "approval-fail-race") {
				go func() {
					writeJSON(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": provTurnID}}})
					appCh := make(chan map[string]any, 1)
					mu.Lock()
					approvalWaiters["srv-race"] = appCh
					mu.Unlock()
					writeJSON(map[string]any{
						"id":     "srv-race",
						"method": "item/commandExecution/requestApproval",
						"params": map[string]any{"threadId": threadID, "turnId": provTurnID, "command": "echo hi"},
					})
					<-appCh
					// Immediately fail turn right after receiving approval reply to test ordering serialization!
					writeJSON(map[string]any{"method": "error", "params": map[string]any{"threadId": threadID, "turnId": provTurnID, "message": "turn crashed right after approval"}})
				}()
				continue
			}
			if strings.Contains(promptText, "fail-after-open") {
				go func() {
					writeJSON(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": provTurnID}}})
					writeJSON(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"threadId": threadID, "turnId": provTurnID, "itemId": "msg-f", "delta": "partial text"}})
					writeJSON(map[string]any{"method": "item/started", "params": map[string]any{"threadId": threadID, "turnId": provTurnID, "item": map[string]any{"id": "act-f", "type": "commandExecution", "command": "sleep 9"}}})
					time.Sleep(20 * time.Millisecond)
					writeJSON(map[string]any{"method": "error", "params": map[string]any{"threadId": threadID, "turnId": provTurnID, "message": "upstream boom"}})
				}()
				continue
			}
			if strings.Contains(promptText, "stale-and-elicitation") {
				go func() {
					// Duplicate turn/started should be deduped (P1-12).
					writeJSON(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": provTurnID}}})
					// Stale notification from an unrelated previous turn MUST be dropped (P1-12).
					writeJSON(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"threadId": threadID, "turnId": "codex-turn-stale-999", "itemId": "msg-stale", "delta": "STALE_LEAK"}})
					// Stale approval request from an unrelated turn MUST be cancelled by proxy without emitting interaction.requested (P1-12).
					staleCh := make(chan map[string]any, 1)
					mu.Lock()
					approvalWaiters["srv-stale"] = staleCh
					mu.Unlock()
					writeJSON(map[string]any{
						"id":     "srv-stale",
						"method": "item/commandExecution/requestApproval",
						"params": map[string]any{"threadId": threadID, "turnId": "codex-turn-stale-999", "command": "rm -rf /"},
					})
					staleReply := <-staleCh
					// Valid elicitation request with meta.persist = ["session"] (P2-5).
					elCh := make(chan map[string]any, 1)
					mu.Lock()
					approvalWaiters["srv-elicit"] = elCh
					mu.Unlock()
					writeJSON(map[string]any{
						"id":     "srv-elicit",
						"method": "mcpServer/elicitation/request",
						"params": map[string]any{
							"threadId":   threadID,
							"turnId":     provTurnID,
							"serverName": "gian",
							"message":    "Allow tool?",
							"meta":       map[string]any{"persist": []string{"session"}},
						},
					})
					elReply := <-elCh
					writeJSON(map[string]any{
						"method": "item/agentMessage/delta",
						"params": map[string]any{
							"threadId": threadID,
							"turnId":   provTurnID,
							"itemId":   "msg-ok",
							"delta":    fmt.Sprintf("stale=%v elicit=%v calls=%d mcp=%s", staleReply["decision"], elReply["action"], callNum, lastMCPURL),
						},
					})
					writeJSON(map[string]any{
						"method": "turn/completed",
						"params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": provTurnID, "status": "completed", "stopReason": "end_turn"}},
					})
				}()
				continue
			}
			if strings.Contains(promptText, "close-stdin-big-activity") {
				// Close stdin BEFORE spawning stdout emission so turn.interrupt triggers
				// broken-pipe runtime retirement while 256 KiB item/started frames stream.
				_ = os.Stdin.Close()
				go func() {
					bigOut := strings.Repeat("x", 256*1024)
					writeJSON(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": provTurnID}}})
					for i := 0; i < 6; i++ {
						writeJSON(map[string]any{
							"method": "item/started",
							"params": map[string]any{
								"threadId": threadID,
								"turnId":   provTurnID,
								"item": map[string]any{
									"id":               fmt.Sprintf("a-%d", i),
									"type":             "commandExecution",
									"command":          "cat big.log",
									"aggregatedOutput": bigOut,
								},
							},
						})
						time.Sleep(5 * time.Millisecond)
					}
					time.Sleep(300 * time.Millisecond)
					os.Exit(0)
				}()
				// Stop scanning closed stdin so the helper stays alive until goroutine exits.
				select {}
			}
			if strings.Contains(promptText, "close-stdin-usage-burst") {
				_ = os.Stdin.Close()
				go func() {
					writeJSON(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": provTurnID}}})
					for i := 0; i < 20; i++ {
						writeJSON(map[string]any{
							"method": "thread/tokenUsage/updated",
							"params": map[string]any{
								"threadId": threadID,
								"turnId":   provTurnID,
								"tokenUsage": map[string]any{
									"modelContextWindow": 200000,
									"last":               map[string]any{"totalTokens": 1000 + i},
									"total":              map[string]any{"inputTokens": 500 + i, "outputTokens": 500, "totalTokens": 1000 + i},
								},
							},
						})
						time.Sleep(3 * time.Millisecond)
					}
					time.Sleep(300 * time.Millisecond)
					os.Exit(0)
				}()
				select {}
			}
			if strings.Contains(promptText, "simple-turn") {
				go func() {
					writeJSON(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": provTurnID}}})
					writeJSON(map[string]any{
						"method": "item/agentMessage/delta",
						"params": map[string]any{"threadId": threadID, "turnId": provTurnID, "itemId": "msg-s", "delta": fmt.Sprintf("calls=%d mcp=%s", callNum, lastMCPURL)},
					})
					writeJSON(map[string]any{
						"method": "turn/completed",
						"params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": provTurnID, "status": "completed", "stopReason": "end_turn"}},
					})
				}()
				continue
			}

			if strings.Contains(promptText, "cancel-me") {
				intCh := make(chan struct{})
				mu.Lock()
				activeInterrupt[threadID] = intCh
				mu.Unlock()
				go func() {
					writeJSON(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": provTurnID}}})
					writeJSON(map[string]any{"method": "item/agentMessage/delta", "params": map[string]any{"threadId": threadID, "turnId": provTurnID, "itemId": "msg-c", "delta": "working..."}})
					<-intCh
					writeJSON(map[string]any{"method": "turn/completed", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": provTurnID, "status": "interrupted", "stopReason": "interrupted"}}})
				}()
				continue
			}

			go func() {
				writeJSON(map[string]any{"method": "turn/started", "params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": provTurnID}}})
				writeJSON(map[string]any{"method": "item/reasoning/summaryTextDelta", "params": map[string]any{"threadId": threadID, "turnId": provTurnID, "itemId": "r1", "delta": "thinking carefully"}})
				writeJSON(map[string]any{"method": "turn/plan/updated", "params": map[string]any{
					"threadId":    threadID,
					"turnId":      provTurnID,
					"explanation": "Execute fix",
					"plan":        []map[string]any{{"step": "Run tests", "status": "in_progress"}},
				}})
				writeJSON(map[string]any{"method": "turn/diff/updated", "params": map[string]any{
					"threadId": threadID,
					"turnId":   provTurnID,
					"itemId":   "diff-1",
					"diff":     "--- a/foo.go\n+++ b/foo.go\n@@ -1 +1 @@\n-old\n+new\n",
				}})

				// Send approval request and wait for interaction.respond!
				appCh := make(chan map[string]any, 1)
				mu.Lock()
				approvalWaiters["srv-1"] = appCh
				mcpURL := lastMCPURL
				mu.Unlock()
				writeJSON(map[string]any{
					"id":     "srv-1",
					"method": "item/commandExecution/requestApproval",
					"params": map[string]any{"threadId": threadID, "turnId": provTurnID, "command": "go test ./..."},
				})
				decision := <-appCh

				writeJSON(map[string]any{
					"method": "item/agentMessage/delta",
					"params": map[string]any{
						"threadId": threadID,
						"turnId":   provTurnID,
						"itemId":   "msg-1",
						"delta":    fmt.Sprintf("approved=%v mcp=%s", decision["decision"], mcpURL),
					},
				})
				writeJSON(map[string]any{
					"method": "thread/tokenUsage/updated",
					"params": map[string]any{
						"threadId": threadID,
						"turnId":   provTurnID,
						"tokenUsage": map[string]any{
							"modelContextWindow": 200000,
							"last":               map[string]any{"totalTokens": 1234},
							"total":              map[string]any{"inputTokens": 1000, "outputTokens": 234, "totalTokens": 1234},
						},
					},
				})
				// Give test a brief window to steer before completion.
				time.Sleep(80 * time.Millisecond)
				writeJSON(map[string]any{
					"method": "turn/completed",
					"params": map[string]any{"threadId": threadID, "turn": map[string]any{"id": provTurnID, "status": "completed", "stopReason": "end_turn"}},
				})
			}()
		case "thread/compact/start":
			threadID, _ := msg.Params["threadId"].(string)
			writeJSON(map[string]any{"id": parsedID, "result": map[string]any{}})
			go func() {
				writeJSON(map[string]any{
					"method": "item/completed",
					"params": map[string]any{
						"threadId": threadID,
						"item":     map[string]any{"id": "compact-1", "type": "contextCompaction"},
					},
				})
			}()
		}
	}
}

func makeFakeCodexScript(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "codex")
	testBin, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	content := fmt.Sprintf("#!/bin/sh\nGO_WANT_FAKE_CODEX=1 exec %q -test.run=^TestHelperProcess$ -- \"$@\"\n", testBin)
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatalf("write fake codex: %v", err)
	}
	return script
}

func TestCodexProxyEndToEnd(t *testing.T) {
	fakeBin := makeFakeCodexScript(t)
	agentHome := t.TempDir()
	dataDir := t.TempDir()
	workspaceDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspaceDir, "AGENTS.md"), []byte("# Workspace rules\n"), 0o600); err != nil {
		t.Fatalf("write AGENTS.md: %v", err)
	}

	envMap := map[string]string{
		"PATH":                    filepath.Dir(fakeBin) + string(os.PathListSeparator) + os.Getenv("PATH"),
		proxysdk.AgentHomeEnv:     agentHome,
		"CODEX_HOME":              agentHome,
		proxysdk.RuntimeBinEnv:    fakeBin,
		proxysdk.PluginDataDirEnv: dataDir,
	}
	getenv := func(k string) string {
		if v, ok := envMap[k]; ok {
			return v
		}
		return os.Getenv(k)
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	serverExit := make(chan int, 1)
	go func() {
		code := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
			Tag: "codex-proxy-test",
			BarrierMethods: map[string]bool{
				proxysdk.MethodInitialize: true,
			},
			PipelinedMethods: map[string]bool{
				proxysdk.MethodCustomizationList: true,
				proxysdk.MethodCatalogList:       true,
				proxysdk.MethodAccountQuotaRead:  true,
				proxysdk.MethodRuntimeDiscover:   true,
				proxysdk.MethodRuntimeProbe:      true,
			},
			OvertakeMethods: map[string]bool{
				proxysdk.MethodInteractionRespond: true,
				proxysdk.MethodTurnInterrupt:      true,
				proxysdk.MethodShutdown:           true,
			},
			LaneKey: proxysdk.ExtractSessionLaneKey,
			Input:   inR,
			Output:  outW,
			CreateHandler: func(emit proxysdk.NotificationSink, _ proxysdk.NotificationSink) (proxysdk.Handler, error) {
				return NewProxy(ProxyOptions{
					BinaryPath: fakeBin,
					DataDir:    dataDir,
					Env:        os.Environ(),
					Getenv:     getenv,
					Emit:       emit,
				})
			},
		})
		_ = outW.Close()
		serverExit <- code
	}()

	// Async NDJSON reader splitting responses and notifications.
	var (
		mu       sync.Mutex
		respWait = make(map[string]chan map[string]any)
		notifCh  = make(chan map[string]any, 256)
	)
	go func() {
		fr := proxysdk.NewFrameReader(outR, proxysdk.MaxNDJSONLineBytes)
		for {
			line, err := fr.ReadLine()
			if err != nil {
				close(notifCh)
				return
			}
			var msg map[string]any
			if err := json.Unmarshal([]byte(line), &msg); err != nil {
				continue
			}
			if id, ok := msg["id"].(string); ok && id != "" {
				mu.Lock()
				ch := respWait[id]
				delete(respWait, id)
				mu.Unlock()
				if ch != nil {
					ch <- msg
				}
			} else if _, ok := msg["method"].(string); ok {
				notifCh <- msg
			}
		}
	}()

	callRPC := func(id, method string, params any) map[string]any {
		t.Helper()
		ch := make(chan map[string]any, 1)
		mu.Lock()
		respWait[id] = ch
		mu.Unlock()
		payload, _ := proxysdk.MarshalCompactJSON(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  method,
			"params":  params,
		})
		if _, err := inW.Write(append(payload, '\n')); err != nil {
			t.Fatalf("write %s: %v", method, err)
		}
		select {
		case resp := <-ch:
			if resp["error"] != nil {
				t.Fatalf("RPC %s returned unexpected error: %v", method, resp["error"])
			}
			res, _ := resp["result"].(map[string]any)
			return res
		case <-time.After(10 * time.Second):
			t.Fatalf("RPC %s timed out", method)
			return nil
		}
	}

	// 1. initialize
	initRes := callRPC("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3", "2.2"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	if initRes["protocol"].(map[string]any)["version"] != "2.3" {
		t.Fatalf("expected protocol 2.3, got %v", initRes["protocol"])
	}

	// 2. runtime.discover & runtime.probe
	discRes := callRPC("2", proxysdk.MethodRuntimeDiscover, map[string]any{})
	cands := discRes["candidates"].([]any)
	if len(cands) == 0 {
		t.Fatal("expected discovered codex candidate")
	}
	probeRes := callRPC("3", proxysdk.MethodRuntimeProbe, map[string]any{"path": fakeBin})
	if probeRes["version"] != "0.178.0" {
		t.Fatalf("expected version 0.178.0, got %v", probeRes["version"])
	}

	// 3. catalog.list
	catRes := callRPC("4", proxysdk.MethodCatalogList, map[string]any{})
	if catRes["catalogRevision"] == "" {
		t.Fatal("missing catalogRevision")
	}

	// 4. session.create with streamable-http MCP hostService
	sessRes := callRPC("5", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-1",
		"workspace": map[string]any{"cwd": workspaceDir, "roots": []string{workspaceDir}},
		"config":    map[string]any{},
		"hostServices": []map[string]any{
			{
				"id":       "gian",
				"protocol": "mcp",
				"transport": map[string]any{
					"type":    "streamable-http",
					"url":     "http://127.0.0.1:43210/internal/mcp",
					"headers": map[string]any{"Authorization": "Bearer gian_mcp_v1.test"},
				},
			},
		},
	})
	sess := sessRes["session"].(map[string]any)
	streamID := sess["streamId"].(string)

	// 5. turn.start -> stream reasoning, plan, diff, interaction approval -> respond -> steer -> usage -> completed
	callRPC("6", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-1",
		"streamId":  streamID,
		"turnId":    "turn-1",
		"input":     []map[string]any{{"type": "text", "text": "hello codex"}},
		"config":    map[string]any{"model": "gpt-5.4-codex", "effort": "high", "approval_mode": "ask"},
	})

	var (
		gotReasoning bool
		gotPlan      bool
		gotDiff      bool
		gotUsage     bool
		gotText      strings.Builder
		gotCompleted bool
	)
	deadline := time.After(10 * time.Second)
	for !gotCompleted {
		select {
		case n := <-notifCh:
			method, _ := n["method"].(string)
			params, _ := n["params"].(map[string]any)
			data, _ := params["data"].(map[string]any)
			switch method {
			case proxysdk.NotifyContentDelta:
				if data["kind"] == "reasoning" {
					gotReasoning = true
				}
				if data["kind"] == "text" {
					gotText.WriteString(fmt.Sprint(data["delta"]))
				}
			case proxysdk.NotifyPlanUpdated:
				gotPlan = true
			case proxysdk.NotifyDiffUpdated:
				gotDiff = true
			case proxysdk.NotifyUsageUpdated:
				gotUsage = true
			case proxysdk.NotifyInteractionRequested:
				interID := data["interactionId"].(string)
				callRPC("7", proxysdk.MethodInteractionRespond, map[string]any{
					"sessionId":     "s-1",
					"streamId":      streamID,
					"turnId":        "turn-1",
					"responseId":    "resp-1",
					"interactionId": interID,
					"actionId":      "accept",
					"values":        map[string]any{},
				})
				callRPC("8", proxysdk.MethodTurnSteer, map[string]any{
					"sessionId": "s-1",
					"streamId":  streamID,
					"turnId":    "turn-1",
					"input":     []map[string]any{{"type": "text", "text": "steer now"}},
				})
			case proxysdk.NotifyTurnCompleted:
				gotCompleted = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for turn.completed")
		}
	}
	if !gotReasoning || !gotPlan || !gotDiff || !gotUsage {
		t.Fatalf("missing turn stream events: reasoning=%v plan=%v diff=%v usage=%v", gotReasoning, gotPlan, gotDiff, gotUsage)
	}
	if !strings.Contains(gotText.String(), "approved=accept") ||
		!strings.Contains(gotText.String(), "http://127.0.0.1:43210/internal/mcp") ||
		!strings.Contains(gotText.String(), "[steered]") {
		t.Fatalf("unexpected streamed text: %q", gotText.String())
	}

	// 6. turn.start + turn.interrupt
	callRPC("9", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-1",
		"streamId":  streamID,
		"turnId":    "turn-2",
		"input":     []map[string]any{{"type": "text", "text": "cancel-me"}},
		"config":    map[string]any{},
	})
	callRPC("10", proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "s-1",
		"streamId":  streamID,
		"turnId":    "turn-2",
	})
	gotInterrupted := false
	deadline2 := time.After(5 * time.Second)
	for !gotInterrupted {
		select {
		case n := <-notifCh:
			if n["method"] == proxysdk.NotifyTurnCompleted {
				data := n["params"].(map[string]any)["data"].(map[string]any)
				if data["stopReason"] == "interrupted" {
					gotInterrupted = true
				}
			}
		case <-deadline2:
			t.Fatal("timed out waiting for interrupted turn.completed")
		}
	}

	// 7. session.replay, session.fork, sidechat.create/close
	replayRes := callRPC("11", proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": "s-1", "streamId": streamID, "cursor": nil, "limit": 100,
	})
	if len(replayRes["events"].([]any)) == 0 {
		t.Fatal("expected non-empty replay events")
	}

	forkRes := callRPC("12", proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "s-1", "sourceStreamId": streamID, "sessionId": "s-fork",
		"anchor": map[string]any{"type": "head"},
	})
	if forkRes["session"].(map[string]any)["nativeSession"].(map[string]any)["id"] != "thr-fork-1" {
		t.Fatalf("unexpected fork result: %v", forkRes)
	}

	scRes := callRPC("13", proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": "s-1", "parentStreamId": streamID, "sidechatId": "sc-1",
	})
	refID := scRes["sidechat"].(map[string]any)["resumeRef"].(map[string]any)["id"].(string)
	callRPC("14", proxysdk.MethodSidechatClose, map[string]any{
		"sidechatId": "sc-1", "resumeRef": map[string]any{"id": refID},
	})

	// 8. account.quota.read
	nonce := hex.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	quotaRes := callRPC("15", proxysdk.MethodAccountQuotaRead, map[string]any{
		"model": "gpt-5.4-codex", "provider": "openai", "identityNonce": nonce,
	})
	if quotaRes["status"] != "ready" || len(quotaRes["windows"].([]any)) != 2 {
		t.Fatalf("unexpected quota result: %v", quotaRes)
	}

	// 9. customization.list (rule)
	ruleRes := callRPC("16", proxysdk.MethodCustomizationList, map[string]any{
		"kind": "rule", "cwd": workspaceDir,
	})
	if ruleRes["status"] != "ok" || len(ruleRes["items"].([]any)) != 1 {
		t.Fatalf("unexpected customization rule result: %v", ruleRes)
	}

	// 10. shutdown
	callRPC("17", proxysdk.MethodShutdown, map[string]any{})
	_ = inW.Close()

	if code := <-serverExit; code != 0 {
		t.Fatalf("expected exit code 0, got %d", code)
	}
}
