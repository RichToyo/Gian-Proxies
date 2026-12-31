package antigravity

import (
	"bufio"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/profiletest"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const testValidMCPBearer = "Bearer gian_mcp_v1.11111111-2222-3333-4444-555555555555.ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopq"
const testValidMCPBearer2 = "Bearer gian_mcp_v1.11111111-2222-3333-4444-555555555555.ZYXWVUTSRQPONMLKJIHGFEDCBAzyxwvutsrqponmlkj"

// TestHelperProcess emulates the native `agy` CLI (`--help`, `changelog`,
// `--output-format json models`, `--output-format json --print /usage`, and `acp`).
// It faithfully matches TS `fake-antigravity-acp.mjs` (including notification-only
// `session/cancel` and rejecting direct Host bearer forwarding).
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_FAKE_AGY") != "1" {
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
	if sep < 0 {
		os.Exit(2)
	}
	cliArgs := os.Args[sep+1:]
	if len(cliArgs) == 0 {
		os.Exit(2)
	}

	switch {
	case cliArgs[0] == "--help":
		fmt.Println("Usage: agy [flags] <command>\n  acp         Run ACP server\n  changelog   Show changelog\n  models      List models")
		return
	case cliArgs[0] == "changelog":
		fmt.Println("# v1.5.29\n- Stable ACP runtime")
		return
	case len(cliArgs) >= 3 && cliArgs[2] == "models":
		if os.Getenv("FAKE_AGY_MODEL_SWITCH_THINKING") == "1" {
			fmt.Println(`{"status":"SUCCESS","command":{"name":"models","data":{"models":[{"id":"gemini-3-pro-low","label":"Gemini 3 Pro (Low)"},{"id":"gemini-3-pro-medium","label":"Gemini 3 Pro (Medium)"},{"id":"gemini-3-pro-high","label":"Gemini 3 Pro (High)"},{"id":"gemini-3-pro-xhigh","label":"Gemini 3 Pro (XHigh)"},{"id":"claude-sonnet-4-low","label":"Claude Sonnet 4 (Low)"},{"id":"claude-sonnet-4-medium","label":"Claude Sonnet 4 (Medium)"},{"id":"claude-sonnet-4-high","label":"Claude Sonnet 4 (High)"}]}}}`)
			return
		}
		fmt.Println(`{"status":"SUCCESS","command":{"name":"models","data":{"models":[{"id":"gemini-3-pro-low","label":"Gemini 3 Pro (Low)"},{"id":"gemini-3-pro-medium","label":"Gemini 3 Pro (Medium)"},{"id":"gemini-3-pro-high","label":"Gemini 3 Pro (High)"}]}}}`)
		return
	case len(cliArgs) >= 4 && cliArgs[2] == "--print" && cliArgs[3] == "/usage":
		if os.Getenv("FAKE_AGY_USAGE_BAD") == "1" {
			fmt.Println(`{"status":"SUCCESS","command":{"name":"usage","data":{"groups":[{"name":"Bad\u0007Group","buckets":[{"id":"b1","name":"5h","window":"5h","remaining_fraction":2.5,"reset_time":"2027-01-01T00:00:00Z"}]}]}}}`)
			return
		}
		fmt.Println(`{"status":"SUCCESS","conversation_id":"","num_turns":0,"usage":{"input_tokens":0,"output_tokens":0,"total_tokens":0},"command":{"name":"usage","data":{"groups":[{"name":"Gemini","buckets":[{"id":"b1","name":"5h Limit Remaining","window":"5h","remaining_fraction":0.7,"reset_time":"2027-01-01T00:00:00Z"},{"id":"b2","name":"Weekly Limit Remaining","window":"weekly","remaining_fraction":1.0,"reset_time":"1970-01-01T00:00:00Z"}]}]}}}`)
		return
	}

	if os.Getenv("FAKE_AGY_WEDGE_STDIN") == "1" {
		select {}
	}

	// R2-P0-2: Real agy 1.5.24+ writes a PID log under `<effectiveAppData>/<--cli_dir_name>/log/agy-<pid>.log`,
	// where effectiveAppData is `<--gemini-dir>/<--app-data-dir>` when provided or `<HOME>/.gemini/antigravity-cli`.
	if os.Getenv("FAKE_AGY_IGNORE_CLI_DIR") != "1" {
		var geminiDir, appDataDir, cliDirName string
		for i := 0; i < len(cliArgs)-1; i++ {
			switch cliArgs[i] {
			case "--gemini-dir", "--gemini_dir":
				geminiDir = cliArgs[i+1]
			case "--app-data-dir", "--app_data_dir":
				appDataDir = cliArgs[i+1]
			case "--cli_dir_name":
				cliDirName = cliArgs[i+1]
			}
		}
		if cliDirName != "" {
			var baseAppData string
			if geminiDir != "" && appDataDir != "" {
				baseAppData = filepath.Join(geminiDir, appDataDir)
			} else if home := os.Getenv("HOME"); home != "" {
				baseAppData = filepath.Join(home, ".gemini", "antigravity-cli")
			}
			if baseAppData != "" {
				logDir := filepath.Join(baseAppData, cliDirName, "log")
				_ = os.MkdirAll(logDir, 0o700)
				_ = os.WriteFile(filepath.Join(logDir, fmt.Sprintf("agy-%d.log", os.Getpid())), []byte("started\n"), 0o600)
			}
		}
	}

	if recPath := os.Getenv("FAKE_AGY_RECORD_LAUNCH"); recPath != "" {
		wd, _ := os.Getwd()
		rec := map[string]any{
			"cwd":  wd,
			"args": cliArgs,
		}
		b, _ := json.Marshal(rec)
		if f, err := os.OpenFile(recPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
			_, _ = f.Write(append(b, '\n'))
			_ = f.Close()
		}
	}

	// Fake `agy acp` NDJSON JSON-RPC 2.0 server.
	var writeMu sync.Mutex
	writeJSON := func(v any) {
		b, _ := json.Marshal(v)
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}

	var (
		mu             sync.Mutex
		sessSeq        int
		resumeSeq      int
		closeSeq       int
		liveSessions   = make(map[string]bool)
		maxLiveSeen    int
		permWaiters    = make(map[string]chan map[string]any)
		cancelWaiters  = make(map[string]chan struct{})
		steeredChans   = make(map[string]chan struct{})
		sessionMCPKind = make(map[string]string)
	)

	defaultOpts := func() []map[string]any {
		return []map[string]any{
			{
				"id":           "model",
				"name":         "Model",
				"category":     "model",
				"type":         "select",
				"currentValue": "gemini-3-pro-high",
				"options": []map[string]any{
					{"value": "gemini-3-pro-low", "name": "Gemini 3 Pro (Low)"},
					{"value": "gemini-3-pro-medium", "name": "Gemini 3 Pro (Medium)"},
					{"value": "gemini-3-pro-high", "name": "Gemini 3 Pro (High)"},
				},
			},
			{
				"id":           "mode",
				"name":         "Mode",
				"category":     "mode",
				"type":         "select",
				"currentValue": "default",
				"options": []map[string]any{
					{"value": "default", "name": "Default"},
					{"value": "accept-edits", "name": "Accept edits"},
					{"value": "auto", "name": "Auto"},
					{"value": "plan", "name": "Plan"},
				},
			},
		}
	}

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

		// Handle response to server->client session/request_permission.
		if msg.Method == "" && len(msg.ID) > 0 {
			idKey := normalizeACPID(msg.ID)
			mu.Lock()
			ch := permWaiters[idKey]
			delete(permWaiters, idKey)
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
		if recRPC := os.Getenv("FAKE_AGY_RECORD_RPCS"); recRPC != "" && msg.Method != "" {
			if f, err := os.OpenFile(recRPC, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
				_, _ = fmt.Fprintf(f, "%s\n", msg.Method)
				_ = f.Close()
			}
		}

		switch msg.Method {
		case "initialize":
			// Even though this fake advertises mcpCapabilities.http = true by default,
			// bound `agy` MUST NEVER receive Host bearer headers directly (P0-1).
			acpVer := os.Getenv("FAKE_AGY_ACP_VERSION")
			if acpVer == "" {
				acpVer = "1.5.29"
			}
			mcpHTTP := os.Getenv("FAKE_AGY_MCP_HTTP") != "0"
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      parsedID,
				"result": map[string]any{
					"protocolVersion": 1,
					"agentInfo":       map[string]any{"name": CLIAgentName, "version": acpVer},
					"agentCapabilities": map[string]any{
						"loadSession":        true,
						"promptCapabilities": map[string]any{"image": true},
						"mcpCapabilities":    map[string]any{"http": mcpHTTP},
						"sessionCapabilities": map[string]any{
							"list":   map[string]any{},
							"resume": map[string]any{},
							"fork":   map[string]any{},
							"close":  map[string]any{},
						},
					},
					"authMethods": []map[string]any{{"id": "oauth-personal", "name": "Google OAuth"}},
				},
			})
			if preSID := os.Getenv("FAKE_AGY_PRECREATE_UPDATE_SID"); preSID != "" {
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": preSID,
						"update": map[string]any{
							"sessionUpdate": "config_option_update",
							"configOptions": defaultOpts(),
						},
					},
				})
			}
		case "session/new":
			profiletest.Record("new", map[string]any{"params": msg.Params, "args": cliArgs})
			slowNewFlag := os.Getenv("FAKE_AGY_SLOW_NEW_FLAG_FILE")
			shouldSlowNew := slowNewFlag == ""
			if slowNewFlag != "" {
				if _, err := os.Stat(slowNewFlag); err == nil {
					shouldSlowNew = true
				}
			}
			if shouldSlowNew && os.Getenv("FAKE_AGY_SLOW_NEW_MS") != "" {
				var ms int
				_, _ = fmt.Sscanf(os.Getenv("FAKE_AGY_SLOW_NEW_MS"), "%d", &ms)
				if ms > 0 {
					go func(reqID any, params map[string]any, delay int) {
						delayFakeReply(delay)
						mu.Lock()
						sessSeq++
						sid := fmt.Sprintf("agy-sess-%d", sessSeq)
						if fixed := os.Getenv("FAKE_AGY_FIXED_NATIVE_ID"); fixed != "" {
							sid = fixed
						}
						if overrideFile := os.Getenv("FAKE_AGY_NEW_RETURN_SID_FILE"); overrideFile != "" {
							if rawSID, err := os.ReadFile(overrideFile); err == nil {
								if s := strings.TrimSpace(string(rawSID)); s != "" {
									sid = s
								}
							}
						}
						liveSessions[sid] = true
						if len(liveSessions) > maxLiveSeen {
							maxLiveSeen = len(liveSessions)
						}
						if capPath := os.Getenv("FAKE_AGY_RECORD_MAX_LIVE"); capPath != "" {
							_ = os.WriteFile(capPath, []byte(fmt.Sprintf("%d", maxLiveSeen)), 0o600)
						}
						mu.Unlock()
						opts := defaultOpts()
						if os.Getenv("FAKE_AGY_EMPTY_OPTIONS") == "1" {
							opts = []map[string]any{}
						}
						writeJSON(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result": map[string]any{
								"sessionId":     sid,
								"configOptions": opts,
							},
						})
					}(parsedID, msg.Params, ms)
					continue
				}
			}
			if os.Getenv("FAKE_AGY_CONCURRENT_SLOW_NEW") == "1" {
				time.Sleep(50 * time.Millisecond)
			}
			if recPath := os.Getenv("FAKE_AGY_RECORD_MCP"); recPath != "" {
				b, _ := json.Marshal(msg.Params["mcpServers"])
				_ = os.WriteFile(recPath, b, 0o600)
			}
			mu.Lock()
			sessSeq++
			sid := fmt.Sprintf("agy-sess-%d", sessSeq)
			if fixed := os.Getenv("FAKE_AGY_FIXED_NATIVE_ID"); fixed != "" {
				sid = fixed
			}
			if overrideFile := os.Getenv("FAKE_AGY_NEW_RETURN_SID_FILE"); overrideFile != "" {
				if rawSID, err := os.ReadFile(overrideFile); err == nil {
					if s := strings.TrimSpace(string(rawSID)); s != "" {
						sid = s
					}
				}
			}
			liveSessions[sid] = true
			if len(liveSessions) > maxLiveSeen {
				maxLiveSeen = len(liveSessions)
			}
			if capPath := os.Getenv("FAKE_AGY_RECORD_MAX_LIVE"); capPath != "" {
				_ = os.WriteFile(capPath, []byte(fmt.Sprintf("%d", maxLiveSeen)), 0o600)
			}
			if mcps, ok := msg.Params["mcpServers"].([]any); ok && len(mcps) > 0 {
				if first, ok := mcps[0].(map[string]any); ok {
					// If an HTTP MCP descriptor with Authorization ever reached bound agy, mark LEAK!
					if _, hasURL := first["url"]; hasURL {
						sessionMCPKind[sid] = "LEAK_DIRECT_HTTP"
					} else if cmd, _ := first["command"].(string); cmd != "" {
						sessionMCPKind[sid] = "stdio-relay"
					}
				}
			}
			mu.Unlock()
			opts := defaultOpts()
			emptyFlag := os.Getenv("FAKE_AGY_EMPTY_OPTIONS_FLAG_FILE")
			wantEmpty := os.Getenv("FAKE_AGY_EMPTY_OPTIONS") == "1" || os.Getenv("FAKE_AGY_DELAYED_OPTIONS") == "1"
			if emptyFlag != "" {
				if _, err := os.Stat(emptyFlag); err == nil {
					wantEmpty = true
				}
			}
			if wantEmpty {
				opts = []map[string]any{}
			} else if os.Getenv("FAKE_AGY_PROBE_HYDRATE_ON") != "" {
				// Cold-start worker initially has mode only (no model choices yet).
				opts = []map[string]any{
					{
						"id": "mode", "name": "Mode", "category": "mode", "type": "select", "currentValue": "default",
						"options": []map[string]any{
							{"value": "default", "name": "Default"},
							{"value": "accept-edits", "name": "Accept edits"},
							{"value": "auto", "name": "Auto"},
							{"value": "plan", "name": "Plan"},
						},
					},
				}
			} else if os.Getenv("FAKE_AGY_MISSING_AUTO_UNTIL_PROBE") == "1" {
				opts = []map[string]any{
					defaultOpts()[0],
					{
						"id": "mode", "name": "Mode", "category": "mode", "type": "select", "currentValue": "default",
						"options": []map[string]any{
							{"value": "default", "name": "Default"},
							{"value": "accept-edits", "name": "Accept edits"},
							{"value": "plan", "name": "Plan"},
						},
					},
				}
			} else if os.Getenv("FAKE_AGY_MODEL_SWITCH_THINKING") == "1" {
				opts = []map[string]any{
					{
						"id": "model", "name": "Model", "category": "model", "type": "select", "currentValue": "gemini-3-pro",
						"options": []map[string]any{
							{"value": "gemini-3-pro", "name": "Gemini 3 Pro"},
							{"value": "claude-sonnet-4", "name": "Claude Sonnet 4"},
						},
					},
					{
						"id": "thought_level", "name": "Thinking", "category": "thought_level", "type": "select", "currentValue": "xhigh",
						"options": []map[string]any{
							{"value": "low", "name": "Low"},
							{"value": "medium", "name": "Medium"},
							{"value": "high", "name": "High"},
							{"value": "xhigh", "name": "XHigh"},
						},
					},
					defaultOpts()[1],
				}
			}
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      parsedID,
				"result": map[string]any{
					"sessionId":     sid,
					"configOptions": opts,
				},
			})
			if os.Getenv("FAKE_AGY_DELAYED_OPTIONS") == "1" {
				go func(targetSID string) {
					time.Sleep(30 * time.Millisecond)
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": targetSID,
							"update": map[string]any{
								"sessionUpdate": "config_option_update",
								"configOptions": defaultOpts(),
							},
						},
					})
				}(sid)
			}
		case "session/resume":
			sid, _ := msg.Params["sessionId"].(string)
			mu.Lock()
			resumeSeq++
			rSeq := resumeSeq
			mu.Unlock()
			if slowAll := os.Getenv("FAKE_AGY_SLOW_ALL_RESUMES_MS"); slowAll != "" {
				var ms int
				_, _ = fmt.Sscanf(slowAll, "%d", &ms)
				if ms > 0 {
					go func(reqID any, targetSID string, delay int) {
						time.Sleep(time.Duration(delay) * time.Millisecond)
						mu.Lock()
						liveSessions[targetSID] = true
						if len(liveSessions) > maxLiveSeen {
							maxLiveSeen = len(liveSessions)
						}
						if capPath := os.Getenv("FAKE_AGY_RECORD_MAX_LIVE"); capPath != "" {
							_ = os.WriteFile(capPath, []byte(fmt.Sprintf("%d", maxLiveSeen)), 0o600)
						}
						mu.Unlock()
						writeJSON(map[string]any{
							"jsonrpc": "2.0",
							"id":      reqID,
							"result": map[string]any{
								"sessionId":     targetSID,
								"configOptions": defaultOpts(),
							},
						})
					}(parsedID, sid, ms)
					continue
				}
			}
			if slowStr := os.Getenv("FAKE_AGY_SLOW_FIRST_RESUME_MS"); slowStr != "" && rSeq == 1 {
				var ms int
				_, _ = fmt.Sscanf(slowStr, "%d", &ms)
				go func(reqID any, targetSID string, delay int) {
					delayFakeReply(delay)
					mu.Lock()
					liveSessions[targetSID] = true
					if len(liveSessions) > maxLiveSeen {
						maxLiveSeen = len(liveSessions)
					}
					if capPath := os.Getenv("FAKE_AGY_RECORD_MAX_LIVE"); capPath != "" {
						_ = os.WriteFile(capPath, []byte(fmt.Sprintf("%d", maxLiveSeen)), 0o600)
					}
					mu.Unlock()
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      reqID,
						"result": map[string]any{
							"sessionId":     targetSID,
							"configOptions": defaultOpts(),
						},
					})
				}(parsedID, sid, ms)
				continue
			}
			mu.Lock()
			liveSessions[sid] = true
			if len(liveSessions) > maxLiveSeen {
				maxLiveSeen = len(liveSessions)
			}
			if capPath := os.Getenv("FAKE_AGY_RECORD_MAX_LIVE"); capPath != "" {
				_ = os.WriteFile(capPath, []byte(fmt.Sprintf("%d", maxLiveSeen)), 0o600)
			}
			mu.Unlock()
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      parsedID,
				"result": map[string]any{
					"sessionId":     sid,
					"configOptions": defaultOpts(),
				},
			})
		case "session/load":
			sid, _ := msg.Params["sessionId"].(string)
			mu.Lock()
			liveSessions[sid] = true
			mu.Unlock()
			// P1-11: Emit load-time history notifications BEFORE sending session/load response!
			if os.Getenv("FAKE_AGY_LOAD_HISTORY") == "1" {
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": sid,
						"update":    map[string]any{"sessionUpdate": "user_message_chunk", "content": map[string]any{"type": "text", "text": "prior user question"}},
					},
				})
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": sid,
						"update":    map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "prior reasoning"}},
					},
				})
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": sid,
						"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "prior assistant answer"}},
					},
				})
			}
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      parsedID,
				"result": map[string]any{
					"sessionId":     sid,
					"configOptions": defaultOpts(),
				},
			})
		case "session/fork":
			slowForkMS := 0
			if sf := os.Getenv("FAKE_AGY_SLOW_FORK_MS"); sf != "" {
				_, _ = fmt.Sscanf(sf, "%d", &slowForkMS)
			}
			respondFork := func(reqID any) {
				if slowForkMS > 0 {
					delayFakeReply(slowForkMS)
				}
				mu.Lock()
				sessSeq++
				sid := fmt.Sprintf("agy-fork-%d", sessSeq)
				if overrideFile := os.Getenv("FAKE_AGY_FORK_RETURN_SID_FILE"); overrideFile != "" {
					if rawSID, err := os.ReadFile(overrideFile); err == nil {
						if s := strings.TrimSpace(string(rawSID)); s != "" {
							sid = s
						}
					}
				}
				liveSessions[sid] = true
				if len(liveSessions) > maxLiveSeen {
					maxLiveSeen = len(liveSessions)
				}
				if capPath := os.Getenv("FAKE_AGY_RECORD_MAX_LIVE"); capPath != "" {
					_ = os.WriteFile(capPath, []byte(fmt.Sprintf("%d", maxLiveSeen)), 0o600)
				}
				mu.Unlock()
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"id":      reqID,
					"result": map[string]any{
						"sessionId":     sid,
						"configOptions": defaultOpts(),
					},
				})
			}
			if slowForkMS > 0 {
				go respondFork(parsedID)
				continue
			}
			respondFork(parsedID)
		case "session/close":
			sid, _ := msg.Params["sessionId"].(string)
			if recClose := os.Getenv("FAKE_AGY_RECORD_CLOSES"); recClose != "" {
				if f, err := os.OpenFile(recClose, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
					_, _ = fmt.Fprintf(f, "%s\n", sid)
					_ = f.Close()
				}
			}
			mu.Lock()
			closeSeq++
			cSeq := closeSeq
			mu.Unlock()
			failByFlag := false
			if flagFile := os.Getenv("FAKE_AGY_CLOSE_FAIL_FLAG_FILE"); flagFile != "" {
				if _, err := os.Stat(flagFile); err == nil {
					failByFlag = true
				}
			}
			if asyncFile := os.Getenv("FAKE_AGY_SLOW_CLOSE_MS_FILE"); asyncFile != "" {
				if rawMS, err := os.ReadFile(asyncFile); err == nil {
					var ms int
					_, _ = fmt.Sscanf(strings.TrimSpace(string(rawMS)), "%d", &ms)
					if ms > 0 {
						go func(reqID any, targetSID string, delay int, failFlag bool, seq int) {
							time.Sleep(time.Duration(delay) * time.Millisecond)
							if failFlag || os.Getenv("FAKE_AGY_CLOSE_FAIL") == "1" || (os.Getenv("FAKE_AGY_CLOSE_FAIL_ONCE") == "1" && seq == 1) {
								writeJSON(map[string]any{
									"jsonrpc": "2.0",
									"id":      reqID,
									"error":   map[string]any{"code": -32000, "message": "native close refused"},
								})
								return
							}
							mu.Lock()
							delete(liveSessions, targetSID)
							mu.Unlock()
							writeJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"ok": true}})
						}(parsedID, sid, ms, failByFlag, cSeq)
						continue
					}
				}
			}
			if os.Getenv("FAKE_AGY_SLOW_CLOSE_MS") != "" {
				var ms int
				_, _ = fmt.Sscanf(os.Getenv("FAKE_AGY_SLOW_CLOSE_MS"), "%d", &ms)
				if ms > 0 {
					time.Sleep(time.Duration(ms) * time.Millisecond)
				}
			}
			if failByFlag || os.Getenv("FAKE_AGY_CLOSE_FAIL") == "1" || (os.Getenv("FAKE_AGY_CLOSE_FAIL_ONCE") == "1" && cSeq == 1) {
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"id":      parsedID,
					"error":   map[string]any{"code": -32000, "message": "native close refused"},
				})
				continue
			}
			mu.Lock()
			delete(liveSessions, sid)
			mu.Unlock()
			writeJSON(map[string]any{"jsonrpc": "2.0", "id": parsedID, "result": map[string]any{"ok": true}})
		case "session/set_config_option":
			cfgID, _ := msg.Params["configId"].(string)
			cfgVal, _ := msg.Params["value"].(string)
			if recFile := os.Getenv("FAKE_AGY_RECORD_CONFIG_WRITES"); recFile != "" {
				if f, err := os.OpenFile(recFile, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600); err == nil {
					_, _ = fmt.Fprintf(f, "%s=%s\n", cfgID, cfgVal)
					_ = f.Close()
				}
			}
			if probeOnStr := os.Getenv("FAKE_AGY_PROBE_HYDRATE_ON"); probeOnStr != "" {
				var probeTarget int
				_, _ = fmt.Sscanf(probeOnStr, "%d", &probeTarget)
				mu.Lock()
				closeSeq++
				cur := closeSeq
				mu.Unlock()
				if cur < probeTarget {
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      parsedID,
						"result": map[string]any{
							"configOptions": []map[string]any{
								{
									"id": "mode", "name": "Mode", "category": "mode", "type": "select", "currentValue": "default",
									"options": []map[string]any{
										{"value": "default", "name": "Default"},
										{"value": "accept-edits", "name": "Accept edits"},
										{"value": "auto", "name": "Auto"},
										{"value": "plan", "name": "Plan"},
									},
								},
							},
						},
					})
					continue
				}
				writeJSON(map[string]any{"jsonrpc": "2.0", "id": parsedID, "result": map[string]any{"configOptions": defaultOpts()}})
				continue
			}
			if os.Getenv("FAKE_AGY_MODEL_SWITCH_THINKING") == "1" {
				curModel := "gemini-3-pro"
				curThink := "xhigh"
				if cfgID == "model" {
					curModel = cfgVal
					if curModel == "claude-sonnet-4" {
						curThink = "medium"
					} else {
						curThink = "xhigh"
					}
				} else if cfgID == "thought_level" {
					curThink = cfgVal
					if cfgVal == "xhigh" {
						curModel = "gemini-3-pro"
					} else {
						curModel = "claude-sonnet-4"
					}
				}
				thinkOpts := []map[string]any{
					{"value": "low", "name": "Low"},
					{"value": "medium", "name": "Medium"},
					{"value": "high", "name": "High"},
				}
				if curModel == "gemini-3-pro" {
					thinkOpts = append(thinkOpts, map[string]any{"value": "xhigh", "name": "XHigh"})
				}
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"id":      parsedID,
					"result": map[string]any{
						"configOptions": []map[string]any{
							{
								"id": "model", "name": "Model", "category": "model", "type": "select", "currentValue": curModel,
								"options": []map[string]any{
									{"value": "gemini-3-pro", "name": "Gemini 3 Pro"},
									{"value": "claude-sonnet-4", "name": "Claude Sonnet 4"},
								},
							},
							{
								"id": "thought_level", "name": "Thinking", "category": "thought_level", "type": "select", "currentValue": curThink,
								"options": thinkOpts,
							},
							defaultOpts()[1],
						},
					},
				})
				continue
			}
			writeJSON(map[string]any{"jsonrpc": "2.0", "id": parsedID, "result": map[string]any{"configOptions": defaultOpts()}})
		case "session/list":
			writeJSON(map[string]any{
				"jsonrpc": "2.0",
				"id":      parsedID,
				"result": map[string]any{
					"sessions":   []map[string]any{{"sessionId": "agy-sess-1", "title": "Main", "cwd": msg.Params["cwd"]}},
					"nextCursor": nil,
				},
			})
		case "session/cancel":
			// P1-2: ACP session/cancel MUST be a JSON-RPC notification (no id, NO reply!).
			// Matching TS fake-antigravity-acp.mjs:106-108: if an id was sent, refuse to cancel so tests fail loudly!
			if len(msg.ID) > 0 && string(msg.ID) != "null" {
				continue
			}
			sid, _ := msg.Params["sessionId"].(string)
			mu.Lock()
			ch := cancelWaiters[sid]
			delete(cancelWaiters, sid)
			mu.Unlock()
			if ch != nil {
				close(ch)
			}
		case "session/prompt":
			sid, _ := msg.Params["sessionId"].(string)
			var promptText string
			if blocks, ok := msg.Params["prompt"].([]any); ok && len(blocks) > 0 {
				if first, ok := blocks[0].(map[string]any); ok {
					promptText, _ = first["text"].(string)
				}
			}

			if strings.Contains(promptText, "approval-fail-race") {
				go func(reqID any) {
					permCh := make(chan map[string]any, 1)
					mu.Lock()
					permWaiters["perm-race"] = permCh
					mu.Unlock()
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      "perm-race",
						"method":  "session/request_permission",
						"params": map[string]any{
							"sessionId": sid,
							"toolCall":  map[string]any{"title": "Race op", "kind": "edit"},
							"options": []map[string]any{
								{"optionId": "allow_1", "name": "Allow once", "kind": "allow_once"},
								{"optionId": "reject_1", "name": "Reject", "kind": "reject_once"},
							},
						},
					})
					<-permCh
					writeJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "error": map[string]any{"code": -32000, "message": "failed right after perm"}})
				}(parsedID)
				continue
			}

			if strings.Contains(promptText, "fail-after-open") {
				go func(reqID any) {
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sid,
							"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "partial before crash"}},
						},
					})
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sid,
							"update":    map[string]any{"sessionUpdate": "tool_call", "toolCallId": "tc-fail", "title": "Run task", "kind": "execute", "status": "in_progress"},
						},
					})
					time.Sleep(20 * time.Millisecond)
					writeJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "error": map[string]any{"code": -32000, "message": "provider prompt failed"}})
				}(parsedID)
				continue
			}

			if strings.Contains(promptText, "steer-refuse") {
				writeJSON(map[string]any{"jsonrpc": "2.0", "id": parsedID, "error": map[string]any{"code": -32000, "message": "steer refused while busy"}})
				continue
			}

			if strings.Contains(promptText, "steer-wait-finish") {
				sCh := make(chan struct{})
				mu.Lock()
				steeredChans[sid] = sCh
				mu.Unlock()
				go func(reqID any, ch chan struct{}) {
					select {
					case <-ch:
						writeJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "cancelled"}})
					case <-time.After(180 * time.Millisecond):
						writeJSON(map[string]any{
							"jsonrpc": "2.0",
							"method":  "session/update",
							"params": map[string]any{
								"sessionId": sid,
								"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "initial-completed"}},
							},
						})
						writeJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "end_turn"}})
					}
				}(parsedID, sCh)
				continue
			}

			if strings.Contains(promptText, "steer-chain-1") {
				nextCh := make(chan struct{})
				mu.Lock()
				prev := steeredChans[sid]
				steeredChans[sid] = nextCh
				mu.Unlock()
				if prev != nil {
					close(prev)
				}
				go func(reqID any, ch chan struct{}) {
					<-ch
					writeJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "cancelled"}})
				}(parsedID, nextCh)
				continue
			}

			if strings.Contains(promptText, "steer-chain-2") {
				mu.Lock()
				prev := steeredChans[sid]
				delete(steeredChans, sid)
				mu.Unlock()
				if prev != nil {
					close(prev)
				}
				go func(reqID any) {
					time.Sleep(40 * time.Millisecond)
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sid,
							"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "double-steered-ok"}},
						},
					})
					writeJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "end_turn"}})
				}(parsedID)
				continue
			}

			if strings.Contains(promptText, "uncancellable-turn") {
				// Intentionally ignore cancelWaiters to test bounded Force recover timeout.
				go func(reqID any) {
					time.Sleep(2 * time.Second)
					writeJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "end_turn"}})
				}(parsedID)
				continue
			}

			if strings.Contains(promptText, "perm-then-cancel") {
				cCh := make(chan struct{})
				permCh := make(chan map[string]any, 1)
				mu.Lock()
				cancelWaiters[sid] = cCh
				permWaiters["perm-close-cancel"] = permCh
				mu.Unlock()
				go func(reqID any) {
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"id":      "perm-close-cancel",
						"method":  "session/request_permission",
						"params": map[string]any{
							"sessionId": sid,
							"toolCall":  map[string]any{"title": "Pending approval before close", "kind": "edit"},
							"options": []map[string]any{
								{"optionId": "allow_1", "name": "Allow once", "kind": "allow_once"},
								{"optionId": "reject_1", "name": "Reject", "kind": "reject_once"},
							},
						},
					})
					select {
					case <-permCh:
					case <-cCh:
					}
					<-cCh
					writeJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "cancelled"}})
				}(parsedID)
				continue
			}

			if strings.Contains(promptText, "steer-followup") {
				mu.Lock()
				if prev := steeredChans[sid]; prev != nil {
					close(prev)
					delete(steeredChans, sid)
				}
				mu.Unlock()
				go func(reqID any) {
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sid,
							"update": map[string]any{
								"sessionUpdate": "agent_message_chunk",
								"content":       map[string]any{"type": "text", "text": " [steered-ok]"},
							},
						},
					})
					writeJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "end_turn",
						"usage": map[string]any{"inputTokens": 17, "outputTokens": 4, "cachedReadTokens": 10, "totalTokens": 21}}})
				}(parsedID)
				continue
			}

			if strings.Contains(promptText, "cancel-me") {
				cCh := make(chan struct{})
				mu.Lock()
				cancelWaiters[sid] = cCh
				mu.Unlock()
				go func(reqID any) {
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sid,
							"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "working"}},
						},
					})
					<-cCh
					writeJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "cancelled"}})
				}(parsedID)
				continue
			}

			if strings.Contains(promptText, "simple-wake") || strings.Contains(promptText, "simple-ok") || strings.Contains(promptText, "slow-ok") {
				slow := strings.Contains(promptText, "slow-ok")
				go func(reqID any) {
					if slow {
						time.Sleep(80 * time.Millisecond)
					}
					writeJSON(map[string]any{
						"jsonrpc": "2.0",
						"method":  "session/update",
						"params": map[string]any{
							"sessionId": sid,
							"update":    map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "woke-ok"}},
						},
					})
					writeJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "end_turn"}})
				}(parsedID)
				continue
			}

			go func(reqID any) {
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": sid,
						"update":    map[string]any{"sessionUpdate": "agent_thought_chunk", "content": map[string]any{"type": "text", "text": "planning edits"}},
					},
				})
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": sid,
						"update": map[string]any{
							"sessionUpdate": "plan",
							"entries":       []map[string]any{{"content": "Edit main.go", "status": "in_progress"}},
						},
					},
				})
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": sid,
						"update": map[string]any{
							"sessionUpdate": "tool_call",
							"toolCallId":    "tc-1",
							"title":         "main.go",
							"kind":          "edit",
							"status":        "in_progress",
							"content":       []map[string]any{{"type": "diff", "path": "main.go", "oldText": "v1\n", "newText": "v2\n"}},
						},
					},
				})

				permCh := make(chan map[string]any, 1)
				mu.Lock()
				permWaiters["perm-rpc-1"] = permCh
				mcpKind := sessionMCPKind[sid]
				mu.Unlock()

				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"id":      "perm-rpc-1",
					"method":  "session/request_permission",
					"params": map[string]any{
						"sessionId": sid,
						"toolCall":  map[string]any{"title": "Edit main.go", "kind": "edit", "name": "edit_file"},
						"options": []map[string]any{
							{"optionId": "allow_1", "name": "Allow once", "kind": "allow_once"},
							{"optionId": "reject_1", "name": "Reject", "kind": "reject_once"},
						},
					},
				})
				permReply := <-permCh
				profiletest.Record("edit", permReply)

				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": sid,
						"update": map[string]any{
							"sessionUpdate": "tool_call_update",
							"toolCallId":    "tc-1",
							"status":        "completed",
						},
					},
				})
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": sid,
						"update": map[string]any{
							"sessionUpdate": "usage_update",
							"used":          2048,
							"size":          1000000,
						},
					},
				})
				outcome, _ := permReply["outcome"].(map[string]any)
				writeJSON(map[string]any{
					"jsonrpc": "2.0",
					"method":  "session/update",
					"params": map[string]any{
						"sessionId": sid,
						"update": map[string]any{
							"sessionUpdate": "agent_message_chunk",
							"content":       map[string]any{"type": "text", "text": fmt.Sprintf("perm=%v mcp=%s", outcome["optionId"], mcpKind)},
						},
					},
				})

				steerCh := make(chan struct{})
				mu.Lock()
				steeredChans[sid] = steerCh
				mu.Unlock()
				select {
				case <-steerCh:
					writeJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "cancelled"}})
				case <-time.After(400 * time.Millisecond):
					writeJSON(map[string]any{"jsonrpc": "2.0", "id": reqID, "result": map[string]any{"stopReason": "end_turn"}})
				}
			}(parsedID)
		}
	}
}

// The late-reply tests release the fake only after the caller has timed out.
func delayFakeReply(ms int) {
	gate := os.Getenv("FAKE_AGY_LATE_REPLY_GATE")
	if gate == "" {
		time.Sleep(time.Duration(ms) * time.Millisecond)
		return
	}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
		if _, err := os.Stat(gate); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	os.Exit(2)
}

func makeFakeAgyScript(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "agy")
	testBin, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	content := fmt.Sprintf("#!/bin/sh\nGO_WANT_FAKE_AGY=1 exec %q -test.run=^TestHelperProcess$ -- \"$@\"\n", testBin)
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatalf("write fake agy: %v", err)
	}
	return script
}

func makeQualificationForBinary(t *testing.T, binPath string, isolated bool, subOnly bool) *QualificationConfig {
	t.Helper()
	sum, err := BinarySHA256(binPath)
	if err != nil {
		t.Fatalf("BinarySHA256: %v", err)
	}
	qc := &QualificationConfig{
		RelayBuilds:          []QualifiedBuild{{ACPVersion: "1.5.29", Platform: currentPlatform(), SHA256: sum}},
		AllowAnyPlatformTest: true,
	}
	if isolated {
		qc.IsolatedDigests = map[string]bool{sum: true}
	}
	if subOnly {
		qc.SubscriptionDigests = map[string]bool{sum: true}
	}
	return qc
}

type testClient struct {
	t       *testing.T
	dataDir string
	inW     *io.PipeWriter
	mu      sync.Mutex
	waiters map[string]chan map[string]any
	notifCh chan map[string]any
}

type harnessOpts struct {
	maxNative             int
	qual                  *QualificationConfig
	extraEnv              map[string]string
	createTimeout         time.Duration
	launchConfirmTimeout  time.Duration
	coldStartModelWait    time.Duration
	coldStartModeWait     time.Duration
	coldStartPollInterval time.Duration
	configRefreshTimeout  time.Duration
	steerAcceptWait       time.Duration
	cancelTimeout         time.Duration
	osUserHome            string
}

func newTestHarnessWithOpts(t *testing.T, fakeBin string, opts harnessOpts) (*testClient, chan int) {
	t.Helper()
	agentHome := t.TempDir()
	dataDir := t.TempDir()

	// R2-P2-1: Inject synthetic matching HOME & OSUserHome so positive tests are
	// 100% independent of ambient HOME / isolated `HOME=$(mktemp -d)` environments,
	// while preserving the production default-home guard for negative tests!
	osUserHome := opts.osUserHome
	if osUserHome == "" {
		osUserHome = agentHome
	}

	envMap := map[string]string{
		"HOME":                    agentHome,
		"PATH":                    filepath.Dir(fakeBin) + string(os.PathListSeparator) + os.Getenv("PATH"),
		proxysdk.AgentHomeEnv:     agentHome,
		proxysdk.RuntimeBinEnv:    fakeBin,
		proxysdk.PluginDataDirEnv: dataDir,
	}
	for k, v := range opts.extraEnv {
		envMap[k] = v
	}
	envSlice := append([]string(nil), os.Environ()...)
	for k, v := range envMap {
		envSlice = append(envSlice, k+"="+v)
	}
	getenv := func(k string) string {
		if v, ok := envMap[k]; ok {
			return v
		}
		return os.Getenv(k)
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	exitCh := make(chan int, 1)

	go func() {
		code := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
			Tag:            "antigravity-proxy-test",
			BarrierMethods: map[string]bool{proxysdk.MethodInitialize: true},
			PipelinedMethods: map[string]bool{
				proxysdk.MethodRuntimeDiscover:    true,
				proxysdk.MethodRuntimeProbe:       true,
				proxysdk.MethodRuntimeInstallPlan: true,
			},
			OvertakeMethods: map[string]bool{
				proxysdk.MethodInteractionRespond: true,
				proxysdk.MethodTurnInterrupt:      true,
				proxysdk.MethodShutdown:           true,
			},
			LaneKey: func(req proxysdk.WireRequest) string {
				if req.Method == proxysdk.MethodAccountQuotaRead {
					return "__quota__"
				}
				if k := proxysdk.ExtractSessionLaneKey(req); k != "" {
					return k
				}
				if req.Method == proxysdk.MethodCatalogList || req.Method == proxysdk.MethodCatalogResolve {
					return "__catalog__"
				}
				return ""
			},
			Input:  inR,
			Output: outW,
			CreateHandler: func(emit proxysdk.NotificationSink, _ proxysdk.NotificationSink) (proxysdk.Handler, error) {
				return NewProxy(ProxyOptions{
					BinaryPath:            fakeBin,
					DataDir:               dataDir,
					Env:                   envSlice,
					Getenv:                getenv,
					Emit:                  emit,
					MaxNativeSessions:     opts.maxNative,
					Qualification:         opts.qual,
					CreateTimeout:         opts.createTimeout,
					LaunchConfirmTimeout:  opts.launchConfirmTimeout,
					ColdStartModelWait:    opts.coldStartModelWait,
					ColdStartModeWait:     opts.coldStartModeWait,
					ColdStartPollInterval: opts.coldStartPollInterval,
					ConfigRefreshTimeout:  opts.configRefreshTimeout,
					SteerAcceptWait:       opts.steerAcceptWait,
					CancelTimeout:         opts.cancelTimeout,
					OSUserHome:            osUserHome,
				})
			},
		})
		_ = outW.Close()
		exitCh <- code
	}()

	tc := &testClient{
		t:       t,
		dataDir: dataDir,
		inW:     inW,
		waiters: make(map[string]chan map[string]any),
		notifCh: make(chan map[string]any, 512),
	}
	go func() {
		fr := proxysdk.NewFrameReader(outR, proxysdk.MaxNDJSONLineBytes)
		for {
			line, err := fr.ReadLine()
			if err != nil {
				close(tc.notifCh)
				return
			}
			var msg map[string]any
			if err := json.Unmarshal([]byte(line), &msg); err != nil {
				continue
			}
			if id, ok := msg["id"].(string); ok && id != "" {
				tc.mu.Lock()
				ch := tc.waiters[id]
				delete(tc.waiters, id)
				tc.mu.Unlock()
				if ch != nil {
					ch <- msg
				}
			} else if _, ok := msg["method"].(string); ok {
				tc.notifCh <- msg
			}
		}
	}()
	return tc, exitCh
}

func newTestHarness(t *testing.T, fakeBin string, maxNative int) (*testClient, chan int) {
	t.Helper()
	return newTestHarnessWithOpts(t, fakeBin, harnessOpts{
		maxNative: maxNative,
		qual:      makeQualificationForBinary(t, fakeBin, true, false),
	})
}

func (tc *testClient) callRaw(id, method string, params any) map[string]any {
	tc.t.Helper()
	ch := make(chan map[string]any, 1)
	tc.mu.Lock()
	tc.waiters[id] = ch
	tc.mu.Unlock()
	b, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if _, err := tc.inW.Write(append(b, '\n')); err != nil {
		tc.t.Fatalf("write %s: %v", method, err)
	}
	select {
	case resp := <-ch:
		return resp
	case <-time.After(10 * time.Second):
		tc.t.Fatalf("RPC %s timed out", method)
		return nil
	}
}

func (tc *testClient) call(id, method string, params any) map[string]any {
	tc.t.Helper()
	resp := tc.callRaw(id, method, params)
	if resp["error"] != nil {
		tc.t.Fatalf("RPC %s failed: %v", method, resp["error"])
	}
	res, _ := resp["result"].(map[string]any)
	return res
}

func (tc *testClient) callErrCode(id, method string, params any) proxysdk.DomainCode {
	tc.t.Helper()
	resp := tc.callRaw(id, method, params)
	errObj, ok := resp["error"].(map[string]any)
	if !ok {
		tc.t.Fatalf("expected error from %s, got result %v", method, resp["result"])
	}
	data, _ := errObj["data"].(map[string]any)
	code, _ := data["domainCode"].(string)
	return proxysdk.DomainCode(code)
}

func TestAntigravityProxyEndToEnd(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	tc, exitCh := newTestHarness(t, fakeBin, 32)

	// 1. initialize
	initRes := tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3", "2.2"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	caps := initRes["capabilities"].(map[string]any)
	if caps[proxysdk.CapCatalogModeSemantics] != float64(1) || caps[proxysdk.CapIntegrationMCPStreamable] != float64(1) {
		t.Fatalf("missing expected capabilities: %v", caps)
	}

	// 2. runtime.discover & runtime.probe (real ACP initialize probe)
	discRes := tc.call("2", proxysdk.MethodRuntimeDiscover, map[string]any{})
	if len(discRes["candidates"].([]any)) == 0 {
		t.Fatal("expected discovered agy candidate")
	}
	probeRes := tc.call("3", proxysdk.MethodRuntimeProbe, map[string]any{"path": fakeBin})
	if probeRes["version"] != "1.5.29" || probeRes["runtimeId"] != RuntimeID {
		t.Fatalf("unexpected probe result: %v", probeRes)
	}

	// 3. catalog.list & catalog.resolve (verifying family+thinking projection & modeKind)
	catRes := tc.call("4", proxysdk.MethodCatalogList, map[string]any{})
	rev := catRes["catalogRevision"].(string)
	foundModeSemantics := false
	foundThinking := false
	for _, rawOpt := range catRes["configOptions"].([]any) {
		opt := rawOpt.(map[string]any)
		if opt["id"] == "mode" && opt["modeKind"] == "provider-native" {
			foundModeSemantics = true
		}
		if opt["id"] == "thinking" {
			foundThinking = true
		}
	}
	if !foundModeSemantics || !foundThinking {
		t.Fatalf("catalog projection missing modeSemantics=%v thinking=%v", foundModeSemantics, foundThinking)
	}
	tc.call("5", proxysdk.MethodCatalogResolve, map[string]any{
		"catalogRevision": rev,
		"sessionConfig":   map[string]any{},
		"turnConfig":      map[string]any{"model": "gemini-3-pro", "thinking": "high"},
	})

	// 4. session.create with streamable-http MCP hostServices -> routed via stdio relay (NEVER direct HTTP!)
	sessRes := tc.call("6", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "agy-s1",
		"workspace": map[string]any{"cwd": workspace, "roots": []string{workspace}},
		"config":    map[string]any{},
		"hostServices": []map[string]any{
			{
				"id":       "gian",
				"protocol": "mcp",
				"transport": map[string]any{
					"type":    "streamable-http",
					"url":     "http://127.0.0.1:45555/internal/mcp",
					"headers": map[string]any{"Authorization": testValidMCPBearer},
				},
			},
		},
	})
	// v0.1.10 CONFLICT-wedge fix: retry same idle never-used sessionId with rotated bearer token!
	sessRes2 := tc.call("6b", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "agy-s1",
		"workspace": map[string]any{"cwd": workspace, "roots": []string{workspace}},
		"config":    map[string]any{},
		"hostServices": []map[string]any{
			{
				"id":       "gian",
				"protocol": "mcp",
				"transport": map[string]any{
					"type":    "streamable-http",
					"url":     "http://127.0.0.1:45555/internal/mcp",
					"headers": map[string]any{"Authorization": testValidMCPBearer2},
				},
			},
		},
	})
	if sessRes2["session"].(map[string]any)["streamId"] == sessRes["session"].(map[string]any)["streamId"] {
		t.Fatal("expected fresh streamId on orphaned bearer-token takeover")
	}
	streamID := sessRes2["session"].(map[string]any)["streamId"].(string)

	// Verify real parameter change (different cwd) STILL fails strictly with CONFLICT.
	if code := tc.callErrCode("6c", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "agy-s1",
		"workspace": map[string]any{"cwd": t.TempDir(), "roots": []string{workspace}},
		"config":    map[string]any{},
	}); code != proxysdk.DomainConflict {
		t.Fatalf("expected CONFLICT for mismatched cwd on existing sessionId, got %q", code)
	}

	// 5. turn.start -> reasoning, plan, tool+diff, permission approval roundtrip -> steer -> usage -> completed
	tc.call("7", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "agy-s1",
		"streamId":  streamID,
		"turnId":    "t1",
		"input":     []map[string]any{{"type": "text", "text": "edit main.go"}},
		"config":    map[string]any{"model": "gemini-3-pro", "thinking": "high", "mode": "default"},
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
		case n := <-tc.notifCh:
			method, _ := n["method"].(string)
			data, _ := n["params"].(map[string]any)["data"].(map[string]any)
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
				if strings.Contains(fmt.Sprint(data["diff"]), "+v2") {
					gotDiff = true
				}
			case proxysdk.NotifyUsageUpdated:
				if c, ok := data["conversation"].(map[string]any); ok && c["totalTokens"] == float64(21) && c["cachedInputTokens"] == float64(10) {
					gotUsage = true
				}
			case proxysdk.NotifyInteractionRequested:
				interID := data["interactionId"].(string)
				tc.call("8", proxysdk.MethodInteractionRespond, map[string]any{
					"sessionId":     "agy-s1",
					"streamId":      streamID,
					"turnId":        "t1",
					"responseId":    "r-1",
					"interactionId": interID,
					"actionId":      "allow_1",
					"values":        map[string]any{},
				})
				tc.call("9", proxysdk.MethodTurnSteer, map[string]any{
					"sessionId": "agy-s1",
					"streamId":  streamID,
					"turnId":    "t1",
					"input":     []map[string]any{{"type": "text", "text": "steer-followup"}},
				})
			case proxysdk.NotifyTurnCompleted:
				gotCompleted = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for antigravity turn.completed")
		}
	}
	if !gotReasoning || !gotPlan || !gotDiff || !gotUsage {
		t.Fatalf("missing stream events: reasoning=%v plan=%v diff=%v usage=%v", gotReasoning, gotPlan, gotDiff, gotUsage)
	}
	if !strings.Contains(gotText.String(), "perm=allow_1") ||
		!strings.Contains(gotText.String(), "mcp=stdio-relay") ||
		!strings.Contains(gotText.String(), "[steered-ok]") {
		t.Fatalf("unexpected streamed text (must use stdio-relay, never direct HTTP!): %q", gotText.String())
	}

	// 6. turn.start + turn.interrupt (P1-2: notification-only session/cancel, NO reply!)
	tc.call("10", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "agy-s1",
		"streamId":  streamID,
		"turnId":    "t2",
		"input":     []map[string]any{{"type": "text", "text": "cancel-me"}},
		"config":    map[string]any{},
	})
	tc.call("11", proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "agy-s1",
		"streamId":  streamID,
		"turnId":    "t2",
	})
	gotCancelDone := false
	deadlineCancel := time.After(5 * time.Second)
	for !gotCancelDone {
		select {
		case n := <-tc.notifCh:
			if n["method"] == proxysdk.NotifyTurnCompleted {
				gotCancelDone = true
			}
		case <-deadlineCancel:
			t.Fatal("timed out waiting for cancelled turn completion (notification-only session/cancel)")
		}
	}

	// 7. account.quota.read (verifies source="cli", non-empty HMAC authRevision, epoch placeholder resetAt=null)
	nonce := hex.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	quotaRes := tc.call("12", proxysdk.MethodAccountQuotaRead, map[string]any{
		"model": nil, "provider": nil, "identityNonce": nonce,
	})
	authRev, _ := quotaRes["authRevision"].(string)
	if quotaRes["source"] != "cli" || quotaRes["status"] != "ready" || len(authRev) != 64 {
		t.Fatalf("unexpected quota result: %v", quotaRes)
	}
	wins := quotaRes["windows"].([]any)
	if len(wins) != 2 {
		t.Fatalf("expected 2 quota windows, got %d", len(wins))
	}
	if wins[1].(map[string]any)["resetAt"] != nil {
		t.Fatalf("expected 1970 epoch placeholder resetAt to normalize to nil, got %v", wins[1])
	}

	// 8. shutdown
	tc.call("13", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	if code := <-exitCh; code != 0 {
		t.Fatalf("expected clean exit 0, got %d", code)
	}
}

func TestAntigravityLRUHibernationAndWake(t *testing.T) {
	fakeBin := makeFakeAgyScript(t)
	workspace := t.TempDir()
	// Configure tiny cap of 2 to exercise v0.1.8 LRU idle hibernation & transparent wake.
	tc, exitCh := newTestHarness(t, fakeBin, 2)

	tc.call("1", proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
	sA := tc.call("2", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-a", "workspace": map[string]any{"cwd": workspace, "roots": []string{workspace}}, "config": map[string]any{},
	})["session"].(map[string]any)["streamId"].(string)
	tc.call("3", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-b", "workspace": map[string]any{"cwd": workspace, "roots": []string{workspace}}, "config": map[string]any{},
	})
	// Creating 3rd session hibernates s-a (LRU) via session/close instead of throwing CONFLICT!
	tc.call("4", proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-c", "workspace": map[string]any{"cwd": workspace, "roots": []string{workspace}}, "config": map[string]any{},
	})

	// Sending a turn to hibernated s-a transparently wakes it via session/resume and completes!
	tc.call("5", proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-a",
		"streamId":  sA,
		"turnId":    "t-wake",
		"input":     []map[string]any{{"type": "text", "text": "simple-wake"}},
		"config":    map[string]any{},
	})
	gotWake := false
	deadline := time.After(5 * time.Second)
	for !gotWake {
		select {
		case n := <-tc.notifCh:
			if n["method"] == proxysdk.NotifyTurnCompleted {
				gotWake = true
			}
		case <-deadline:
			t.Fatal("timed out waiting for hibernated session wake turn.completed")
		}
	}

	tc.call("6", proxysdk.MethodShutdown, map[string]any{})
	_ = tc.inW.Close()
	if code := <-exitCh; code != 0 {
		t.Fatalf("expected clean exit 0, got %d", code)
	}
}
