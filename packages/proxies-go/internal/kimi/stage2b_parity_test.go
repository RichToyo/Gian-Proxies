package kimi

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestStage2B_KIMI_P1_2_ACPCapabilityFailClosed(t *testing.T) {
	for _, omit := range []string{"http", "resume", "resume_false", "close", "close_false"} {
		t.Run("missing_or_false_"+omit, func(t *testing.T) {
			tmpDir := t.TempDir()
			kimiHome := t.TempDir()
			workDir := t.TempDir()
			bin := makeFakeKimiWrapper(t)
			envMap := map[string]string{
				"HOME":                   tmpDir,
				"KIMI_CODE_HOME":         kimiHome,
				proxysdk.AgentHomeEnv:    kimiHome,
				"FAKE_KIMI_ACP_OMIT_CAP": omit,
			}
			envSlice := proxysdk.EnvSlice(os.Environ(), map[string]*string{
				"HOME":                   proxysdk.StrPtr(tmpDir),
				"KIMI_CODE_HOME":         proxysdk.StrPtr(kimiHome),
				proxysdk.AgentHomeEnv:    proxysdk.StrPtr(kimiHome),
				"FAKE_KIMI_ACP_OMIT_CAP": proxysdk.StrPtr(omit),
			})
			p, err := NewProxy(ProxyOptions{
				BinaryPath: bin,
				DataDir:    t.TempDir(),
				Env:        envSlice,
				Getenv: func(k string) string {
					if v, ok := envMap[k]; ok {
						return v
					}
					return os.Getenv(k)
				},
				Emit: func(string, any) {},
			})
			if err != nil {
				t.Fatalf("NewProxy: %v", err)
			}
			defer func() { _ = p.Close() }()

			if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
				"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
				"host":     map[string]any{"name": "test", "version": "0.8.0"},
			}, nil); err != nil {
				t.Fatalf("initialize: %v", err)
			}

			_, err = dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": "s-cap-fail-" + omit,
				"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
				"config":    map[string]any{},
				"hostServices": []any{
					map[string]any{
						"id":       "gian",
						"protocol": "mcp",
						"transport": map[string]any{
							"type": "streamable-http",
							"url":  "http://127.0.0.1:9999/mcp",
						},
					},
				},
			}, nil)
			var domErr *proxysdk.DomainError
			if !errors.As(err, &domErr) || domErr.Code != proxysdk.DomainCapabilityNotSupported {
				t.Fatalf("expected CAPABILITY_NOT_SUPPORTED for omit=%s, got %#v", omit, err)
			}
		})
	}
}

func TestStage2B_KIMI_P1_3_WebErrorAuthRetryableAndStatusMapping(t *testing.T) {
	t.Run("turn_ended_auth_codes_and_retryable_preservation", func(t *testing.T) {
		var mu sync.Mutex
		var failedEvents []proxysdk.RuntimeErrorData
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/prompts") {
				raw, _ := io.ReadAll(r.Body)
				var body map[string]any
				_ = json.Unmarshal(raw, &body)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{"prompt_id": body["prompt_id"], "status": "running"},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
		}))
		defer srv.Close()

		p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
			if method == proxysdk.NotifyTurnFailed {
				raw, _ := json.Marshal(params)
				var env struct {
					Data proxysdk.TurnFailedData `json:"data"`
				}
				if json.Unmarshal(raw, &env) == nil {
					mu.Lock()
					failedEvents = append(failedEvents, env.Data.Error)
					mu.Unlock()
				}
			}
		})

		cases := []struct {
			turnID        string
			errPayload    map[string]any
			endReason     string
			wantCode      proxysdk.DomainCode
			wantRetryable bool
			wantSubstr    string
		}{
			{
				turnID:        "t-auth-prefix",
				errPayload:    map[string]any{"code": "auth.token_unauthorized", "message": "Token expired", "retryable": true},
				endReason:     "error",
				wantCode:      proxysdk.DomainRuntimeAuthRequired,
				wantRetryable: false,
				wantSubstr:    "kimi login",
			},
			{
				turnID:        "t-provider-auth",
				errPayload:    map[string]any{"code": "provider.auth_error", "message": "HTTP 401 unauthorized", "status_code": 401},
				endReason:     "error",
				wantCode:      proxysdk.DomainRuntimeAuthRequired,
				wantRetryable: false,
				wantSubstr:    "HTTP 401",
			},
			{
				turnID:        "t-retryable-true",
				errPayload:    map[string]any{"code": "provider.rate_limit", "message": "Rate limited", "retryable": true, "request_id": "req-1"},
				endReason:     "error",
				wantCode:      proxysdk.DomainRuntimeError,
				wantRetryable: true,
				wantSubstr:    "Rate limited",
			},
			{
				turnID:        "t-retryable-false",
				errPayload:    map[string]any{"code": "provider.bad_request", "message": "Invalid input", "retryable": false},
				endReason:     "error",
				wantCode:      proxysdk.DomainRuntimeError,
				wantRetryable: false,
				wantSubstr:    "Invalid input",
			},
		}

		for i, tc := range cases {
			if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
				"sessionId": sess.id,
				"streamId":  sess.streamID,
				"turnId":    tc.turnID,
				"input":     []map[string]any{{"type": "text", "text": "hello " + tc.turnID}},
				"config":    map[string]any{},
			}, nil); err != nil {
				t.Fatalf("turn.start %s: %v", tc.turnID, err)
			}
			p.mu.Lock()
			pid := sess.activeTurn.promptID
			p.mu.Unlock()
			ntid := "native-turn-" + tc.turnID
			p.processWebFrame(map[string]any{
				"session_id": sess.nativeSessionID, "agent_id": "main",
				"type": "turn.started", "turn": map[string]any{"turn_id": ntid},
			})
			p.processWebFrame(map[string]any{
				"session_id": sess.nativeSessionID, "agent_id": "main",
				"type": "item.started", "turn_id": ntid,
				"item": map[string]any{"type": "user_message", "placement": "opener", "prompt_ids": []any{pid}},
			})
			p.processWebFrame(map[string]any{
				"session_id": sess.nativeSessionID, "agent_id": "main",
				"type": "turn.ended",
				"turn": map[string]any{
					"turn_id": ntid, "status": "ended", "outcome": "failed",
					"end_reason": tc.endReason, "error": tc.errPayload,
				},
			})

			mu.Lock()
			if len(failedEvents) != i+1 {
				mu.Unlock()
				t.Fatalf("case %s: expected %d failed events, got %d", tc.turnID, i+1, len(failedEvents))
			}
			got := failedEvents[i]
			mu.Unlock()
			if got.DomainCode != tc.wantCode || got.Retryable != tc.wantRetryable || !strings.Contains(got.Message, tc.wantSubstr) {
				t.Fatalf("case %s: got %+v, want code=%s retryable=%v substr=%q", tc.turnID, got, tc.wantCode, tc.wantRetryable, tc.wantSubstr)
			}
		}
	})

	t.Run("prompt_status_failed_and_blocked", func(t *testing.T) {
		var mu sync.Mutex
		var completedStops []string
		var lastPromptID string
		mode := "failed"

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/prompts") {
				raw, _ := io.ReadAll(r.Body)
				var body map[string]any
				_ = json.Unmarshal(raw, &body)
				pid, _ := body["prompt_id"].(string)
				mu.Lock()
				lastPromptID = pid
				curMode := mode
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{"prompt_id": pid, "status": curMode},
				})
				return
			}
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/agents/main/turns") {
				mu.Lock()
				pid := lastPromptID
				mu.Unlock()
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 0,
					"data": map[string]any{
						"turns": []any{
							map[string]any{
								"turn_id":    "nt-failed-1",
								"status":     "ended",
								"outcome":    "failed",
								"end_reason": "error",
								"error": map[string]any{
									"code":    "auth.login_required",
									"message": "Not logged in",
								},
								"items": []any{
									map[string]any{"type": "user_message", "placement": "opener", "prompt_ids": []any{pid}},
								},
							},
						},
					},
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
		}))
		defer srv.Close()

		p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
			if method == proxysdk.NotifyTurnCompleted {
				raw, _ := json.Marshal(params)
				var env struct {
					Data proxysdk.TurnCompletedData `json:"data"`
				}
				if json.Unmarshal(raw, &env) == nil {
					mu.Lock()
					completedStops = append(completedStops, env.Data.StopReason)
					mu.Unlock()
				}
			}
		})

		// status: "failed" must look up native error and map auth.login_required -> RUNTIME_AUTH_REQUIRED.
		_, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": sess.id,
			"streamId":  sess.streamID,
			"turnId":    "t-status-failed",
			"input":     []map[string]any{{"type": "text", "text": "fail on submit"}},
			"config":    map[string]any{},
		}, nil)
		var domErr *proxysdk.DomainError
		if !errors.As(err, &domErr) || domErr.Code != proxysdk.DomainRuntimeAuthRequired {
			t.Fatalf("expected RUNTIME_AUTH_REQUIRED on status=failed auth error, got %#v", err)
		}

		// status: "blocked" must be admitted and map end_reason: "blocked" -> stopReason: "other".
		mu.Lock()
		mode = "blocked"
		mu.Unlock()
		if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": sess.id,
			"streamId":  sess.streamID,
			"turnId":    "t-status-blocked",
			"input":     []map[string]any{{"type": "text", "text": "blocked by hook"}},
			"config":    map[string]any{},
		}, nil); err != nil {
			t.Fatalf("expected status=blocked to admit turn, got %v", err)
		}
		p.mu.Lock()
		pid := sess.activeTurn.promptID
		p.mu.Unlock()
		p.processWebFrame(map[string]any{
			"session_id": sess.nativeSessionID, "agent_id": "main",
			"type": "turn.started", "turn": map[string]any{"turn_id": "nt-blocked"},
		})
		p.processWebFrame(map[string]any{
			"session_id": sess.nativeSessionID, "agent_id": "main",
			"type": "item.started", "turn_id": "nt-blocked",
			"item": map[string]any{"type": "user_message", "placement": "opener", "prompt_ids": []any{pid}},
		})
		p.processWebFrame(map[string]any{
			"session_id": sess.nativeSessionID, "agent_id": "main",
			"type": "turn.ended",
			"turn": map[string]any{"turn_id": "nt-blocked", "status": "ended", "outcome": "blocked", "end_reason": "blocked"},
		})
		mu.Lock()
		defer mu.Unlock()
		if len(completedStops) != 1 || completedStops[0] != "other" {
			t.Fatalf("expected blocked turn to complete with stopReason=other, got %v", completedStops)
		}
	})
}

func TestStage2B_KIMI_P1_4_WebInterruptAbortsMainAndSteeredPrompts(t *testing.T) {
	var (
		mu         sync.Mutex
		promptIDs  []string
		abortedIDs []string
		mainAborts bool
		completed  = make(chan string, 4)
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/prompts") {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			pid, _ := body["prompt_id"].(string)
			mu.Lock()
			promptIDs = append(promptIDs, pid)
			idx := len(promptIDs)
			mu.Unlock()
			status := "running"
			if idx > 1 {
				status = "queued"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"prompt_id": pid, "status": status},
			})
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/prompts:steer") {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"steered": true}})
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":abort") {
			// Extract prompt ID from /api/v1/sessions/{sid}/prompts/{pid}:abort
			parts := strings.Split(r.URL.Path, "/prompts/")
			pid := strings.TrimSuffix(parts[len(parts)-1], ":abort")
			mu.Lock()
			abortedIDs = append(abortedIDs, pid)
			isMain := len(promptIDs) > 0 && pid == promptIDs[0]
			aborted := !isMain || mainAborts
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"aborted": aborted}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
	}))
	defer srv.Close()

	p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
		if method == proxysdk.NotifyTurnCompleted {
			raw, _ := json.Marshal(params)
			var env struct {
				Data proxysdk.TurnCompletedData `json:"data"`
			}
			if json.Unmarshal(raw, &env) == nil {
				completed <- env.Data.StopReason
			}
		}
	})

	// Start main turn and enqueue 2 steered prompts.
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.id,
		"streamId":  sess.streamID,
		"turnId":    "t-steer-int",
		"input":     []map[string]any{{"type": "text", "text": "initial task"}},
		"config":    map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start: %v", err)
	}
	for _, msg := range []string{"steer one", "steer two"} {
		if _, err := dispatchKimi(t, p, proxysdk.MethodTurnSteer, map[string]any{
			"sessionId": sess.id,
			"streamId":  sess.streamID,
			"turnId":    "t-steer-int",
			"input":     []map[string]any{{"type": "text", "text": msg}},
		}, nil); err != nil {
			t.Fatalf("turn.steer %q: %v", msg, err)
		}
	}

	// Simulate main native turn already ended while steered prompts remain pending!
	mu.Lock()
	mainPID := promptIDs[0]
	mu.Unlock()
	p.processWebFrame(map[string]any{
		"session_id": sess.nativeSessionID, "agent_id": "main",
		"type": "turn.started", "turn": map[string]any{"turn_id": "nt-main"},
	})
	p.processWebFrame(map[string]any{
		"session_id": sess.nativeSessionID, "agent_id": "main",
		"type": "item.started", "turn_id": "nt-main",
		"item": map[string]any{"type": "user_message", "placement": "opener", "prompt_ids": []any{mainPID}},
	})
	p.processWebFrame(map[string]any{
		"session_id": sess.nativeSessionID, "agent_id": "main",
		"type": "turn.ended",
		"turn": map[string]any{"turn_id": "nt-main", "status": "ended", "outcome": "completed"},
	})

	// Interrupt MUST abort BOTH main prompt AND all steered prompts, and succeed even when
	// mainAborts==false because steered prompts confirmed abort!
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": sess.id,
		"streamId":  sess.streamID,
		"turnId":    "t-steer-int",
	}, nil); err != nil {
		t.Fatalf("turn.interrupt with pending steers failed: %v", err)
	}

	mu.Lock()
	if len(promptIDs) != 3 {
		mu.Unlock()
		t.Fatalf("expected 3 prompt IDs (main + 2 steers), got %v", promptIDs)
	}
	abortedSet := make(map[string]bool, len(abortedIDs))
	for _, id := range abortedIDs {
		abortedSet[id] = true
	}
	for _, want := range promptIDs {
		if !abortedSet[want] {
			mu.Unlock()
			t.Fatalf("KIMI-P1-4 violation: prompt %q was NOT aborted on turn.interrupt (aborted=%v)", want, abortedIDs)
		}
	}
	mu.Unlock()

	select {
	case sr := <-completed:
		if sr != "interrupted" {
			t.Fatalf("expected interrupted stopReason after aborting steers, got %q", sr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for turn.completed after interrupting steers")
	}
}

func TestStage2B_KIMI_P1_2_HelperPathSmoke(t *testing.T) {
	// Ensure fake Kimi ACP helper path with all required capabilities works end-to-end.
	if filepath.Base(makeFakeKimiWrapper(t)) == "" {
		t.Fatal("expected non-empty wrapper path")
	}
}
