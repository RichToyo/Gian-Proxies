package kimi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// TestStage3_WebInterruptCompactedItemEndedDoesNotFailTurn verifies that when live
// `kimi web` compacts/re-indexes partial items during :abort (dropping reasoning at :0
// and emitting the truncated assistant_message at :0 followed by item.removed at :1
// and turn.ended with outcome="interrupted"), the proxy settles cleanly with
// turn.completed(stopReason="interrupted") instead of failing with RUNTIME_ERROR.
func TestStage3_WebInterruptCompactedItemEndedDoesNotFailTurn(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "message": "", "data": map[string]any{"aborted": true}})
	}))
	defer srv.Close()

	var (
		mu         sync.Mutex
		methods    []string
		stopReason string
	)
	p, sess := setupKimiStubProxy(t, srv, func(method string, params any) {
		mu.Lock()
		defer mu.Unlock()
		methods = append(methods, method)
		if method == proxysdk.NotifyTurnCompleted {
			if tp, ok := params.(proxysdk.TurnNotificationParams); ok {
				if d, ok := tp.Data.(proxysdk.TurnCompletedData); ok {
					stopReason = d.StopReason
				}
			}
		}
	})

	turn := newStubActiveTurn("t-stage3-int", "p-stage3-int")
	p.mu.Lock()
	sess.activeTurn = turn
	p.mu.Unlock()

	p.onWebFrame(map[string]any{
		"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
		"item": map[string]any{"item_id": "msg-uuid:0", "type": "reasoning", "status": "running", "text": "Thinking..."},
	})
	p.onWebFrame(map[string]any{
		"type": "item.started", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
		"item": map[string]any{"item_id": "msg-uuid:1", "type": "assistant_message", "status": "running", "text": "1 river\n"},
	})

	// Simulate accepted turn.interrupt before Kimi emits compacted abort frames.
	p.mu.Lock()
	turn.interrupted = true
	p.mu.Unlock()

	p.onWebFrame(map[string]any{
		"type": "item.ended", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
		"item": map[string]any{"item_id": "msg-uuid:0", "type": "assistant_message", "status": "ended", "outcome": "completed", "text": "1 river\n2 river\n"},
	})
	p.onWebFrame(map[string]any{
		"type": "item.removed", "session_id": sess.nativeSessionID, "agent_id": "main", "turn_id": "nt-1",
		"item_id": "msg-uuid:1",
	})
	p.onWebFrame(map[string]any{
		"type": "turn.ended", "session_id": sess.nativeSessionID, "agent_id": "main",
		"turn": map[string]any{"turn_id": "nt-1", "status": "ended", "outcome": "interrupted", "end_reason": "user_cancelled", "continuation": "none"},
	})
	p.onWebFrame(map[string]any{
		"type": "agent", "session_id": sess.nativeSessionID, "agent_id": "main", "status": "idle",
	})
	p.onWebFrame(map[string]any{
		"type": "session", "change": "updated",
		"session": map[string]any{"id": sess.nativeSessionID, "activity": "idle", "pending_interaction": "none"},
	})

	mu.Lock()
	defer mu.Unlock()
	sawCompleted := false
	for _, m := range methods {
		if m == proxysdk.NotifyTurnFailed {
			t.Fatalf("expected clean turn.completed on interrupt, got turn.failed; methods=%v", methods)
		}
		if m == proxysdk.NotifyTurnCompleted {
			sawCompleted = true
		}
	}
	if !sawCompleted {
		t.Fatalf("expected turn.completed notification, got methods=%v", methods)
	}
	if stopReason != "interrupted" {
		t.Fatalf("expected stopReason=interrupted, got %q", stopReason)
	}
}
