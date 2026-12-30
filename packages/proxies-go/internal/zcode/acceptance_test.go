package zcode

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestZCodeRestartHistoryAndBubbleFork(t *testing.T) {
	h := startZcodeServer(t, "bubble", 0, 0)
	call := func(method string, params map[string]any) map[string]any {
		t.Helper()
		result, err := h.call(method, params)
		if err != nil {
			t.Fatalf("%s: %v", method, err)
		}
		return result
	}
	call("initialize", map[string]any{"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}}, "host": map[string]any{"name": "test", "version": "0.8.0"}})
	cwd := t.TempDir()
	create := func(history string) string {
		result := call("session.create", map[string]any{"sessionId": "parent", "workspace": map[string]any{"cwd": cwd, "roots": []string{cwd}}, "config": map[string]any{}, "nativeSession": map[string]any{"id": "sess_existing_1", "history": history}})
		return result["session"].(map[string]any)["streamId"].(string)
	}
	stream := create("none")
	page := func(cursor any) map[string]any {
		return call("session.replay", map[string]any{"sessionId": "parent", "streamId": stream, "cursor": cursor, "limit": 2})
	}
	if p := page(nil); p["nextCursor"] != nil || len(p["events"].([]any)) != 0 || p["replayStreamId"] == "" {
		t.Fatalf("history none returned %v", p)
	}
	call("turn.start", map[string]any{"sessionId": "parent", "streamId": stream, "turnId": "local", "input": []map[string]any{{"type": "text", "text": "visible"}}, "config": map[string]any{}})
	live := h.readNotifUntil(func(n map[string]any) bool { return n["method"] == "turn.completed" }, 5*time.Second)["params"].(map[string]any)
	h.mu.Lock()
	frames := append([]map[string]any(nil), h.notifs...)
	h.mu.Unlock()
	for _, frame := range frames {
		params, _ := frame["params"].(map[string]any)
		if params["turnId"] == "local" && params["sourceTurnId"] != "msg_answer1" {
			t.Fatalf("inconsistent live source: %v", frame)
		}
	}
	if live["sourceTurnId"] != "msg_answer1" {
		t.Fatal(live)
	}
	fork := func(child string, source any) {
		res := call("session.fork", map[string]any{"sourceSessionId": "parent", "sourceStreamId": stream, "sessionId": child, "anchor": map[string]any{"type": "turn", "turnId": "local", "sourceTurnId": source}})
		if res["origin"].(map[string]any)["sourceTurnId"] != source {
			t.Fatal(res)
		}
	}
	fork("fresh", live["sourceTurnId"])
	call("session.close", map[string]any{"sessionId": "parent", "streamId": stream})
	stream = create("replay")
	first := page(nil)
	if first["nextCursor"] == nil {
		t.Fatal("missing second page")
	}
	second := page(first["nextCursor"])
	events := append(first["events"].([]any), second["events"].([]any)...)
	raw, _ := json.Marshal(events)
	if len(events) != 4 || second["nextCursor"] != nil || !strings.Contains(string(raw), "visible") || strings.Contains(string(raw), "secret") {
		t.Fatalf("unsafe replay: %s", raw)
	}
	for _, event := range events {
		if event.(map[string]any)["sourceTurnId"] != live["sourceTurnId"] {
			t.Fatal(event)
		}
	}
	terminal := events[3].(map[string]any)
	if terminal["eventId"] != live["eventId"] {
		t.Fatalf("different terminal identities: %v %v", terminal, live)
	}
	fork("restarted", terminal["sourceTurnId"])
	fork("legacy", "msg_user1")
}

func TestZCodeApprovalCommandPreview(t *testing.T) {
	for _, cmd := range []string{"echo " + strings.Repeat("a", 5000), "echo " + strings.Repeat("\u20ac", 2000), "echo \u202echeck\u200b"} {
		var preview string
		p := NewSessionProjector(ProjectorServices{NextSequence: func() int { return 1 }, Emit: func(n OuterNotification) {
			if n.Method == proxysdk.NotifyInteractionRequested {
				ctx := n.Params["data"].(map[string]any)["context"].(map[string]any)
				preview, _ = ctx["command"].(string)
				if preview != ctx["input"].(map[string]any)["command"] {
					t.Fatal("conflicting command previews")
				}
			}
		}})
		p.BindTurn("local", "native")
		p.HandlePermissionRequest(map[string]any{"requestId": "ask", "turnId": "native", "toolName": "Bash", "input": map[string]any{"command": cmd}, "options": []any{map[string]any{"optionId": "allow", "response": map[string]any{"decision": "allow"}}}}, nil)
		p.Dispose()
		if !strings.HasPrefix(preview, "echo ") || len(preview) > 4096 || !utf8.ValidString(preview) || (len(cmd) > 4096 && !strings.HasSuffix(preview, " bytes omitted]")) || (len(cmd) < 4096 && preview != "echo <U+202E>check<U+200B>") {
			t.Fatalf("bad preview: %q", preview)
		}
	}
}

func TestZCodeDeadTransportRejectsQueuedStart(t *testing.T) {
	tr := NewZCodeTransport(TransportOptions{})
	tr.exited = true
	_, err := tr.Request(t.Context(), "v4/command", map[string]any{"type": "sendText"}, time.Second)
	if e, ok := err.(*ServiceError); !ok || e.DomainCode != string(proxysdk.DomainSessionStale) {
		t.Fatalf("unexpected rejection: %v", err)
	}
}

func TestZCodeQueueStartInsideCrashNotification(t *testing.T) {
	tr := NewZCodeTransport(TransportOptions{})
	a := NewZcodeAdapter(tr, AdapterOptions{DataDir: t.TempDir()})
	rec, err := a.registry.BeginAttach("parent", "native", "runtime")
	if err != nil {
		t.Fatal(err)
	}
	a.registry.MarkRunning(rec, "first", "turn_first")
	var failed int
	p := NewSessionProjector(ProjectorServices{GianSessionID: "parent", NativeSessionID: "native", NextSequence: func() int { return 1 }, Emit: func(n OuterNotification) {
		if n.Method != proxysdk.NotifyTurnFailed {
			return
		}
		failed++
		// Race the next turn against quarantine while the old turn is still registered.
		_, err := a.turnStart(t.Context(), map[string]any{"sessionId": "parent", "streamId": rec.StreamID, "turnId": "queued", "input": []any{map[string]any{"type": "text", "text": "queued"}}})
		if e, ok := err.(*ServiceError); !ok || e.DomainCode != string(proxysdk.DomainSessionStale) {
			t.Fatalf("expected stale before quarantine: %v", err)
		}
		if got := a.registry.Get("parent"); got.ActiveTurnID != "first" {
			t.Fatalf("queue rebound dead stream: %+v", got)
		}
	}})
	defer p.Dispose()
	p.BindTurn("first", "turn_first")
	a.projectors["native"] = p
	tr.exited = true
	a.HandleInnerRuntimeExitForGeneration(0, nil, nil)
	if failed != 1 || a.registry.Get("parent").State != StateQuarantined {
		t.Fatalf("terminal count=%d", failed)
	}
}

func TestZCodeForkRejectsUnrelatedOrIncompleteEntity(t *testing.T) {
	header := map[string]any{"rowId": 1, "kind": "turnHeader", "turnId": "msg_user", "state": "completedSuccess"}
	row := map[string]any{"rowId": 2, "kind": "assistantText", "turnId": "msg_user", "entityId": "msg_reply", "state": "complete", "actions": map[string]any{"canFork": true}}
	rows := []map[string]any{header, row}
	for _, id := range []string{"msg_wrong", "msg_reply_prefix", "turn_unrelated"} {
		if got, _ := matchForkAnchor(rows, "turn", id); got != nil {
			t.Fatalf("matched unrelated %s", id)
		}
	}
	header["state"] = "running"
	if got, _ := matchForkAnchor(rows, "turn", "msg_reply"); got != nil {
		t.Fatal("matched running turn")
	}
	header["state"] = "completedSuccess"
	row["actions"] = map[string]any{"canFork": false}
	if got, _ := matchForkAnchor(rows, "turn", "msg_reply"); got != nil {
		t.Fatal("matched non-forkable row")
	}
}
