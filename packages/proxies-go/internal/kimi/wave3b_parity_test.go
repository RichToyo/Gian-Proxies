package kimi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/RichToyo/gian-proxies-go/internal/eventorder"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestWave3bKimiWebDiffRedactionAndFailureSuppression(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "", "data": map[string]any{}})
	}))
	defer srv.Close()

	var mu sync.Mutex
	var diffs []proxysdk.DiffUpdatedData
	p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
		if method != proxysdk.NotifyDiffUpdated {
			return
		}
		raw, _ := json.Marshal(params)
		var env struct {
			Data proxysdk.DiffUpdatedData `json:"data"`
		}
		if json.Unmarshal(raw, &env) == nil {
			mu.Lock()
			diffs = append(diffs, env.Data)
			mu.Unlock()
		}
	})

	turn := newStubActiveTurn("t-diff", "p-diff")
	p.mu.Lock()
	sess.activeTurn = turn
	sess.state = "running"
	p.mu.Unlock()

	secret := "sk-kimi" + "1234567890abcdef123456"

	// 1. Succeeded WriteFile MUST emit redacted diff.updated.
	p.onWebFrame(map[string]any{
		"type": "item.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
		"item": map[string]any{
			"item_id": "tc-write-ok",
			"type":    "tool_call",
			"name":    "WriteFile",
			"status":  "ended",
			"outcome": "completed",
			"input": map[string]any{
				"path":    "config.env",
				"content": "API_KEY=" + secret + "\nMODE=prod",
			},
		},
	})

	// 2. Succeeded StrReplaceFile MUST emit redacted diff.updated.
	p.onWebFrame(map[string]any{
		"type": "item.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
		"item": map[string]any{
			"item_id": "tc-replace-ok",
			"type":    "tool_call",
			"name":    "StrReplaceFile",
			"status":  "ended",
			"outcome": "completed",
			"input": map[string]any{
				"path": "app.go",
				"edit": []any{
					map[string]any{"old": "const tok = \"old\"", "new": "const tok = \"" + secret + "\""},
				},
			},
		},
	})

	// 3. Failed WriteFile MUST NOT emit diff.updated!
	p.onWebFrame(map[string]any{
		"type": "item.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
		"item": map[string]any{
			"item_id": "tc-write-fail",
			"type":    "tool_call",
			"name":    "WriteFile",
			"status":  "ended",
			"outcome": "failed",
			"input": map[string]any{
				"path":    "broken.txt",
				"content": "should not emit",
			},
		},
	})

	p.orderedSink.WaitPublished(sess.streamID)

	mu.Lock()
	gotDiffs := append([]proxysdk.DiffUpdatedData(nil), diffs...)
	mu.Unlock()
	if len(gotDiffs) != 2 {
		t.Fatalf("expected exactly 2 diff.updated events (suppressing failed edit), got %d: %+v", len(gotDiffs), gotDiffs)
	}
	for _, d := range gotDiffs {
		if strings.Contains(d.Diff, secret) {
			t.Fatalf("diff.updated leaked unredacted secret: %q", d.Diff)
		}
		if !strings.Contains(d.Diff, "+++ b/") {
			t.Fatalf("expected unified diff header, got %q", d.Diff)
		}
	}
}

func TestWave3bKimiACPDiffRedactionAndFailureSuppression(t *testing.T) {
	secret := "ghp_" + "1234567890abcdefghij1234567890abcd"
	var mu sync.Mutex
	var diffs []proxysdk.DiffUpdatedData
	sink := func(method string, params any) {
		if method != proxysdk.NotifyDiffUpdated {
			return
		}
		raw, _ := json.Marshal(params)
		var env struct {
			Data proxysdk.DiffUpdatedData `json:"data"`
		}
		if json.Unmarshal(raw, &env) == nil {
			mu.Lock()
			diffs = append(diffs, env.Data)
			mu.Unlock()
		}
	}
	ordered := eventorder.NewOrderedStreamSink(sink)
	notifier := proxysdk.NewNotifier(ordered.Emit, proxysdk.NewStreamSequencer())
	lane := NewACPLane("", PluginVersion, nil, os.Getenv, notifier, ordered)
	s := &acpSession{
		id:              "s-acp-diff",
		nativeSessionID: "ns-acp-diff",
		streamID:        "st-acp-diff",
	}
	turn := &acpTurn{
		turnID:       "t-acp-diff",
		sourceTurnID: "src-1",
		contentOpen:  make(map[string]string),
		contentText:  make(map[string]string),
		activityOpen: make(map[string]string),
		perms:        make(map[string]*acpPendingPerm),
	}
	s.turn = turn

	// Running edit -> no diff yet.
	lane.publishTurnUpdate(s, turn, map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    "tc-1",
		"title":         "StrReplaceFile",
		"status":        "in_progress",
		"content": []any{
			map[string]any{"type": "diff", "path": "main.go", "oldText": "a", "newText": "b"},
		},
	})
	// Failed edit -> suppressed.
	lane.publishTurnUpdate(s, turn, map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    "tc-2",
		"title":         "StrReplaceFile",
		"status":        "failed",
		"content": []any{
			map[string]any{"type": "diff", "path": "main.go", "oldText": "a", "newText": "bad"},
		},
	})
	// Completed edit with secret -> emitted and redacted.
	lane.publishTurnUpdate(s, turn, map[string]any{
		"sessionUpdate": "tool_call_update",
		"toolCallId":    "tc-3",
		"title":         "StrReplaceFile",
		"status":        "completed",
		"content": []any{
			map[string]any{"type": "diff", "path": "auth.go", "oldText": "tok := \"\"", "newText": "tok := \"" + secret + "\""},
		},
	})
	lane.orderedSink.WaitPublished(s.streamID)

	mu.Lock()
	got := append([]proxysdk.DiffUpdatedData(nil), diffs...)
	mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("expected 1 ACP diff.updated event, got %d: %+v", len(got), got)
	}
	if strings.Contains(got[0].Diff, secret) {
		t.Fatalf("ACP diff.updated leaked secret: %q", got[0].Diff)
	}
	if !strings.Contains(got[0].Diff, "+++ b/auth.go") {
		t.Fatalf("unexpected ACP diff payload: %q", got[0].Diff)
	}
}

func TestWave3bKimiSubagentIsolationAndRedaction(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "", "data": map[string]any{}})
	}))
	defer srv.Close()

	var mu sync.Mutex
	var agentActs []proxysdk.ActivityUpdatedData
	var contentDeltas []proxysdk.ContentDeltaData
	completedTurns := 0
	p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
		raw, _ := json.Marshal(params)
		mu.Lock()
		defer mu.Unlock()
		switch method {
		case proxysdk.NotifyActivityUpdated:
			var env struct {
				Data proxysdk.ActivityUpdatedData `json:"data"`
			}
			if json.Unmarshal(raw, &env) == nil && env.Data.Kind == "agent" {
				agentActs = append(agentActs, env.Data)
			}
		case proxysdk.NotifyContentDelta:
			var env struct {
				Data proxysdk.ContentDeltaData `json:"data"`
			}
			if json.Unmarshal(raw, &env) == nil {
				contentDeltas = append(contentDeltas, env.Data)
			}
		case proxysdk.NotifyTurnCompleted:
			completedTurns++
		}
	})

	turn := newStubActiveTurn("t-sub", "p-sub")
	p.mu.Lock()
	sess.activeTurn = turn
	sess.state = "running"
	p.mu.Unlock()

	secret := "sk-proj" + "1234567890abcdef123456"

	// Main agent starts streaming.
	p.onWebFrame(map[string]any{
		"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
		"item": map[string]any{"item_id": "main-msg-1", "type": "assistant_message", "text": "Main start"},
	})

	// Non-main subagent streams tool + output with secret + ends its turn.
	p.onWebFrame(map[string]any{
		"type": "turn.started", "session_id": sess.nativeSessionID, "agent_id": "sub-explore-1", "agent_name": "Explorer",
	})
	p.onWebFrame(map[string]any{
		"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "sub-explore-1",
		"item": map[string]any{"item_id": "sub-msg-1", "type": "assistant_message", "text": "Found token " + secret},
	})
	p.onWebFrame(map[string]any{
		"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "sub-explore-1",
		"turn": map[string]any{"turn_id": "sub-nt-1", "status": "ended", "outcome": "completed"},
	})

	p.orderedSink.WaitPublished(sess.streamID)

	mu.Lock()
	acts := append([]proxysdk.ActivityUpdatedData(nil), agentActs...)
	deltas := append([]proxysdk.ContentDeltaData(nil), contentDeltas...)
	comp := completedTurns
	mu.Unlock()

	// Main turn MUST still be active (subagent turn.ended must NOT finish main turn!).
	if comp != 0 {
		t.Fatalf("subagent turn.ended prematurely completed main turn (completed=%d)", comp)
	}
	p.mu.Lock()
	stillActive := sess.activeTurn == turn && !turn.finished
	p.mu.Unlock()
	if !stillActive {
		t.Fatal("main turn was corrupted or finished by subagent frames")
	}

	// Main content must only contain main text, never subagent text.
	if len(deltas) != 1 || deltas[0].Delta != "Main start" {
		t.Fatalf("subagent corrupted main content deltas: %+v", deltas)
	}

	// Subagent emitted redacted Kind:"agent" activities ending in succeeded.
	if len(acts) < 3 {
		t.Fatalf("expected >=3 subagent agent activities, got %d: %+v", len(acts), acts)
	}
	last := acts[len(acts)-1]
	if last.Kind != "agent" || last.Status != "succeeded" || last.Title != "Explorer" {
		t.Fatalf("unexpected terminal subagent activity: %+v", last)
	}
	rawActs, _ := json.Marshal(acts)
	if strings.Contains(string(rawActs), secret) {
		t.Fatalf("subagent activity leaked secret: %s", string(rawActs))
	}
}

func TestWave3bKimiSteerContentIDRotationWebAndACP(t *testing.T) {
	t.Run("web_lane_rotates_content_id_on_steer", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if strings.HasSuffix(r.URL.Path, "/prompts:steer") {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "", "data": map[string]any{"steered": true}})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "", "data": map[string]any{"status": "queued"}})
		}))
		defer srv.Close()

		type ev struct {
			method string
			cid    string
			text   string
		}
		var mu sync.Mutex
		var events []ev
		p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
			raw, _ := json.Marshal(params)
			var env struct {
				Data struct {
					ContentID string `json:"contentId"`
					Delta     string `json:"delta"`
					Content   string `json:"content"`
				} `json:"data"`
			}
			_ = json.Unmarshal(raw, &env)
			mu.Lock()
			if method == proxysdk.NotifyContentDelta {
				events = append(events, ev{method: method, cid: env.Data.ContentID, text: env.Data.Delta})
			} else if method == proxysdk.NotifyContentCompleted {
				events = append(events, ev{method: method, cid: env.Data.ContentID, text: env.Data.Content})
			}
			mu.Unlock()
		})

		turn := newStubActiveTurn("t-steer-rot", "p-steer-rot")
		p.mu.Lock()
		sess.activeTurn = turn
		sess.state = "running"
		p.mu.Unlock()

		// Pre-steer streaming text on item-1.
		p.onWebFrame(map[string]any{
			"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
			"item": map[string]any{"item_id": "item-1", "type": "assistant_message", "text": "Pre-steer answer."},
		})
		p.orderedSink.WaitPublished(sess.streamID)

		// User steers mid-turn -> MUST complete pre-steer contentId before returning!
		if _, err := dispatchKimi(t, p, proxysdk.MethodTurnSteer, map[string]any{
			"sessionId": sess.id, "streamId": sess.streamID, "turnId": "t-steer-rot",
			"input": []map[string]any{{"type": "text", "text": "Change direction"}},
		}, nil); err != nil {
			t.Fatalf("turn.steer failed: %v", err)
		}

		mu.Lock()
		afterSteerCount := len(events)
		mu.Unlock()
		if afterSteerCount != 2 || events[1].method != proxysdk.NotifyContentCompleted || events[1].text != "Pre-steer answer." {
			t.Fatalf("expected pre-steer content.completed before turn.steer returned, got: %+v", events)
		}
		preCID := events[0].cid

		// Post-steer delta (even on same item_id!) MUST use a fresh contentId!
		p.onWebFrame(map[string]any{
			"type": "item.delta", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
			"item_id": "item-1", "field": "text", "delta": " Post-steer answer.",
		})
		p.onWebFrame(map[string]any{
			"type": "item.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
			"item": map[string]any{"item_id": "item-1", "type": "assistant_message", "text": "Pre-steer answer. Post-steer answer."},
		})
		p.orderedSink.WaitPublished(sess.streamID)

		mu.Lock()
		all := append([]ev(nil), events...)
		mu.Unlock()
		if len(all) != 4 {
			t.Fatalf("expected 4 content events (delta, completed, delta, completed), got %d: %+v", len(all), all)
		}
		postCID := all[2].cid
		if postCID == preCID {
			t.Fatalf("post-steer contentId MUST differ from pre-steer contentId: both %q", preCID)
		}
		if all[3].method != proxysdk.NotifyContentCompleted || all[3].cid != postCID || all[3].text != " Post-steer answer." {
			t.Fatalf("unexpected post-steer completion: %+v", all[3])
		}
	})

	t.Run("acp_lane_rotates_content_id_on_steer", func(t *testing.T) {
		type ev struct {
			method string
			cid    string
			text   string
		}
		var mu sync.Mutex
		var events []ev
		ordered := eventorder.NewOrderedStreamSink(func(method string, params any) {
			raw, _ := json.Marshal(params)
			var env struct {
				Data struct {
					ContentID string `json:"contentId"`
					Delta     string `json:"delta"`
					Content   string `json:"content"`
				} `json:"data"`
			}
			_ = json.Unmarshal(raw, &env)
			mu.Lock()
			if method == proxysdk.NotifyContentDelta {
				events = append(events, ev{method: method, cid: env.Data.ContentID, text: env.Data.Delta})
			} else if method == proxysdk.NotifyContentCompleted {
				events = append(events, ev{method: method, cid: env.Data.ContentID, text: env.Data.Content})
			}
			mu.Unlock()
		})
			notifier := proxysdk.NewNotifier(ordered.Emit, proxysdk.NewStreamSequencer())
		lane := NewACPLane("", PluginVersion, nil, os.Getenv, notifier, ordered)
		s := &acpSession{id: "s-acp-steer", nativeSessionID: "ns-1", streamID: "st-1"}
		turn := &acpTurn{
			turnID:       "t-acp-steer",
			sourceTurnID: "src-1",
			contentOpen:  make(map[string]string),
			contentText:  make(map[string]string),
			activityOpen: make(map[string]string),
			perms:        make(map[string]*acpPendingPerm),
		}
		s.turn = turn
		lane.sessions[s.id] = s

		lane.publishTurnUpdate(s, turn, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content":       map[string]any{"type": "text", "text": "Before steer"},
		})
		lane.orderedSink.WaitPublished(s.streamID)

		if err := lane.SteerTurn(proxysdk.TurnSteerParams{
			SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID,
			Input: []proxysdk.InputItem{{Type: "text", Text: "Steer now"}},
		}); err != nil {
			t.Fatalf("ACP SteerTurn: %v", err)
		}

		lane.publishTurnUpdate(s, turn, map[string]any{
			"sessionUpdate": "agent_message_chunk",
			"content":       map[string]any{"type": "text", "text": "After steer"},
		})
		lane.orderedSink.WaitPublished(s.streamID)

		mu.Lock()
		all := append([]ev(nil), events...)
		mu.Unlock()
		if len(all) != 3 {
			t.Fatalf("expected [delta, completed, delta], got %+v", all)
		}
		if all[1].method != proxysdk.NotifyContentCompleted || all[1].cid != all[0].cid || all[1].text != "Before steer" {
			t.Fatalf("expected pre-steer completion on steer, got %+v", all)
		}
		if all[2].cid == all[0].cid {
			t.Fatalf("ACP post-steer contentId MUST differ from pre-steer contentId: both %q", all[0].cid)
		}
	})
}

func TestWave3bKimiRefusedSteerMapsToSessionBusyAndPlanCatalog(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/api/v1/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0, "msg": "",
				"data": map[string]any{"items": []any{map[string]any{"model": "kimi-k2", "display_name": "Kimi K2"}}},
			})
		case r.URL.Path == "/api/v1/config":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "", "data": map[string]any{"default_model": "kimi-k2"}})
		case strings.HasSuffix(r.URL.Path, "/prompts"):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "", "data": map[string]any{"status": "queued"}})
		case strings.HasSuffix(r.URL.Path, "/prompts:steer"):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "", "data": map[string]any{"steered": false}})
		case strings.HasSuffix(r.URL.Path, ":abort"):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "", "data": map[string]any{"aborted": true}})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "msg": "", "data": map[string]any{}})
		}
	}))
	defer srv.Close()

	p, sess := setupKimiStubProxy(t, srv, func(string, any) {})

	// Catalog exposes plan approval_mode.
	catAny, err := dispatchKimi(t, p, proxysdk.MethodCatalogList, nil, nil)
	if err != nil {
		t.Fatalf("catalog.list: %v", err)
	}
	catRaw, _ := json.Marshal(catAny)
	var cat proxysdk.CatalogResult
	_ = json.Unmarshal(catRaw, &cat)
	hasPlan := false
	for _, opt := range cat.ConfigOptions {
		if opt.ID == "approval_mode" {
			for _, ch := range opt.Choices {
				if ch.Value == "plan" {
					hasPlan = true
				}
			}
		}
	}
	if !hasPlan {
		t.Fatalf("expected plan choice in Kimi approval_mode catalog: %+v", cat.ConfigOptions)
	}

	// Refused steer ({steered: false}) MUST map to retryable SESSION_BUSY.
	turn := newStubActiveTurn("t-refuse", "p-refuse")
	p.mu.Lock()
	sess.activeTurn = turn
	sess.state = "running"
	p.mu.Unlock()

	_, err = dispatchKimi(t, p, proxysdk.MethodTurnSteer, map[string]any{
		"sessionId": sess.id, "streamId": sess.streamID, "turnId": "t-refuse",
		"input": []map[string]any{{"type": "text", "text": "steer while busy"}},
	}, nil)
	var domErr *proxysdk.DomainError
	if !errors.As(err, &domErr) || domErr.Code != proxysdk.DomainSessionBusy || !domErr.Retryable {
		t.Fatalf("expected retryable SESSION_BUSY on refused steer, got %v", err)
	}
}
