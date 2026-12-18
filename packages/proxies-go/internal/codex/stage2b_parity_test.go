package codex

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func callProxyErr(p *Proxy, method string, params any) (any, error) {
	raw, _ := json.Marshal(params)
	return p.handle(context.Background(), proxysdk.WireRequest{
		ID:     proxysdk.NewUUID(),
		Method: method,
		Params: raw,
	})
}

func assertDomainErrCode(t *testing.T, err error, want proxysdk.DomainCode) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected domain error %s, got nil", want)
	}
	var domErr *proxysdk.DomainError
	if !errors.As(err, &domErr) {
		t.Fatalf("expected *proxysdk.DomainError(%s), got %T: %v", want, err, err)
	}
	if domErr.Code != want {
		t.Fatalf("expected domain error %s, got %s (%s)", want, domErr.Code, domErr.Message)
	}
}

func assertWireErrCode(t *testing.T, err error, want int) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected wire error %d, got nil", want)
	}
	var wireErr *proxysdk.WireRequestError
	if !errors.As(err, &wireErr) {
		t.Fatalf("expected *proxysdk.WireRequestError(%d), got %T: %v", want, err, err)
	}
	if wireErr.Code != want {
		t.Fatalf("expected wire error %d, got %d (%s)", want, wireErr.Code, wireErr.Message)
	}
}

// Item 1 (CX-P1-2): Rollout path cache (90b127c5), local rollout JSONL replay,
// thread/read fallback, nativeSession.history modes, deterministic EventIDs,
// and native rollout file watcher emitting history.changed with clean teardown.
func TestStage2B_CX_P1_2_RolloutPathCacheLocalReplayHistoryModeAndWatcher(t *testing.T) {
	t.Run("rollout_path_cache_hints_misses_and_invalidation", func(t *testing.T) {
		codexHome := filepath.Join(t.TempDir(), ".codex")
		dayDir := filepath.Join(codexHome, "sessions", "2026", "12", "14")
		archDir := filepath.Join(codexHome, "archived_sessions")
		if err := os.MkdirAll(dayDir, 0o755); err != nil {
			t.Fatalf("mkdir dayDir: %v", err)
		}
		if err := os.MkdirAll(archDir, 0o755); err != nil {
			t.Fatalf("mkdir archDir: %v", err)
		}

		cache := newRolloutPathCache()
		tid := "019ab000-0000-7000-8000-000000000001"
		metaLine := fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":"/work"}}`+"\n", tid)
		livePath := filepath.Join(dayDir, fmt.Sprintf("rollout-2026-12-14T00-00-00-%s.jsonl", tid))
		if err := os.WriteFile(livePath, []byte(metaLine), 0o600); err != nil {
			t.Fatalf("write live rollout: %v", err)
		}

		before := cache.FullScans()
		f1, err := cache.FindSession(codexHome, tid, false)
		if err != nil || f1 == nil || f1.path != livePath {
			t.Fatalf("first FindSession got file=%+v err=%v", f1, err)
		}
		f2, err := cache.FindSession(codexHome, tid, false)
		if err != nil || f2 == nil || f2.path != livePath {
			t.Fatalf("cached FindSession got file=%+v err=%v", f2, err)
		}
		f3, err := cache.FindSession(codexHome, tid, true)
		if err != nil || f3 == nil || f3.path != livePath {
			t.Fatalf("poll FindSession got file=%+v err=%v", f3, err)
		}
		if got := cache.FullScans() - before; got != 1 {
			t.Fatalf("expected exactly 1 full scan before move, got %d", got)
		}

		// Move rollout to archived_sessions: stale confirmed path must invalidate and rescan once.
		archPath := filepath.Join(archDir, fmt.Sprintf("rollout-2026-12-14T00-00-00-%s.jsonl", tid))
		if err := os.Rename(livePath, archPath); err != nil {
			t.Fatalf("rename rollout: %v", err)
		}
		fa, err := cache.FindSession(codexHome, tid, false)
		if err != nil || fa == nil || fa.path != archPath {
			t.Fatalf("archived FindSession got file=%+v err=%v", fa, err)
		}
		if got := cache.FullScans() - before; got != 2 {
			t.Fatalf("expected 2 full scans after archive move, got %d", got)
		}
		cache.Forget(codexHome, tid)
		fb, err := cache.FindSession(codexHome, tid, false)
		if err != nil || fb == nil || fb.path != archPath {
			t.Fatalf("post-Forget FindSession got file=%+v err=%v", fb, err)
		}
		if got := cache.FullScans() - before; got != 3 {
			t.Fatalf("expected 3 full scans after Forget, got %d", got)
		}

		// Hinted path for not-yet-written rollout spares poll lookups from scanning.
		tid2 := "019ab000-0000-7000-8000-000000000002"
		hintPath := filepath.Join(dayDir, fmt.Sprintf("rollout-2026-12-14T00-00-01-%s.jsonl", tid2))
		cache.Remember(codexHome, tid2, hintPath)
		cache.Remember(codexHome, tid2, filepath.Join(dayDir, "rollout-wrong-id.jsonl"))
		beforeHint := cache.FullScans()
		for i := 0; i < 5; i++ {
			if f, err := cache.FindSession(codexHome, tid2, true); err != nil || f != nil {
				t.Fatalf("expected nil during hint poll %d, got file=%+v err=%v", i, f, err)
			}
		}
		if cache.FullScans() != beforeHint {
			t.Fatalf("poll scans should trust hint for unwritten rollout; scans=%d want %d", cache.FullScans(), beforeHint)
		}
		// Non-poll lookup scans on miss.
		if f, err := cache.FindSession(codexHome, tid2, false); err != nil || f != nil {
			t.Fatalf("expected nil on non-poll miss, got file=%+v err=%v", f, err)
		}
		if cache.FullScans() != beforeHint+1 {
			t.Fatalf("expected non-poll lookup to scan once, got %d", cache.FullScans()-beforeHint)
		}
		// Once written, both poll and non-poll confirm without extra scan.
		if err := os.WriteFile(hintPath, []byte(fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":"/work"}}`+"\n", tid2)), 0o600); err != nil {
			t.Fatalf("write hinted rollout: %v", err)
		}
		fh, err := cache.FindSession(codexHome, tid2, true)
		if err != nil || fh == nil || fh.path != hintPath {
			t.Fatalf("expected hinted path to resolve, got file=%+v err=%v", fh, err)
		}
		if cache.FullScans() != beforeHint+1 {
			t.Fatalf("confirming hinted file must not trigger a scan, got %d", cache.FullScans()-beforeHint)
		}

		// Missing thread scanned at most once per miss window in poll mode.
		beforeMiss := cache.FullScans()
		for i := 0; i < 5; i++ {
			if f, err := cache.FindSession(codexHome, "missing-thread-xyz", true); err != nil || f != nil {
				t.Fatalf("expected nil for missing thread, got file=%+v err=%v", f, err)
			}
		}
		if cache.FullScans() != beforeMiss+1 {
			t.Fatalf("expected 1 scan during miss TTL window, got %d", cache.FullScans()-beforeMiss)
		}
	})

	t.Run("local_rollout_replay_history_modes_watcher_and_thread_read_fallback", func(t *testing.T) {
		codexHome := filepath.Join(t.TempDir(), ".codex")
		dayDir := filepath.Join(codexHome, "sessions", "2026", "12", "14")
		if err := os.MkdirAll(dayDir, 0o755); err != nil {
			t.Fatalf("mkdir dayDir: %v", err)
		}
		workDir := t.TempDir()
		threadReadLog := filepath.Join(t.TempDir(), "thread_read.log")

		localThread := "thr-local-01"
		localRollout := filepath.Join(dayDir, fmt.Sprintf("rollout-2026-12-14T00-10-00-%s.jsonl", localThread))
		initialJSONL := strings.Join([]string{
			fmt.Sprintf(`{"type":"session_meta","timestamp":"2026-12-14T00:10:00Z","payload":{"id":%q,"cwd":%q}}`, localThread, workDir),
			`{"type":"event_msg","timestamp":"2026-12-14T00:10:01Z","payload":{"type":"task_started","turn_id":"native-t1"}}`,
			`{"type":"response_item","timestamp":"2026-12-14T00:10:01Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hello from rollout"}]}}`,
			`{"type":"response_item","timestamp":"2026-12-14T00:10:02Z","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"answer from rollout"}]}}`,
			`{"type":"event_msg","timestamp":"2026-12-14T00:10:03Z","payload":{"type":"task_complete","turn_id":"native-t1"}}`,
		}, "\n") + "\n"
		if err := os.WriteFile(localRollout, []byte(initialJSONL), 0o600); err != nil {
			t.Fatalf("write rollout: %v", err)
		}

		script := writeCustomFakeCodexScript(t, fmt.Sprintf(`
while IFS= read -r line; do
  id=$(printf '%%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"id":%%s,"result":{"ok":true}}\n' "$id"
      ;;
    *'"method":"thread/resume"'*)
      tid=$(printf '%%s\n' "$line" | sed -n 's/.*"threadId":"\([^"]*\)".*/\1/p')
      if [ "$tid" = "%s" ]; then
        printf '{"id":%%s,"result":{"thread":{"id":"%s","path":"%s"},"sandbox":{"type":"workspaceWrite"},"approvalPolicy":"on-request","approvalsReviewer":"user"}}\n' "$id"
      else
        printf '{"id":%%s,"result":{"thread":{"id":"%%s"},"sandbox":{"type":"workspaceWrite"},"approvalPolicy":"on-request","approvalsReviewer":"user"}}\n' "$id" "$tid"
      fi
      ;;
    *'"method":"thread/read"'*)
      printf '%%s\n' "$line" >> %q
      printf '{"id":%%s,"result":{"thread":{"turns":[{"id":"fb-t1","status":"completed","stopReason":"end_turn","completedAt":"2026-12-14T01:00:00Z","items":[{"type":"userMessage","text":"fallback prompt"},{"type":"agentMessage","text":"fallback reply"}]}]}}}\n' "$id"
      ;;
    *'"method":"thread/unsubscribe"'*)
      printf '{"id":%%s,"result":{"ok":true}}\n' "$id"
      ;;
  esac
done
`, localThread, localThread, localRollout, threadReadLog))

		col := newStage2ACollector()
		p, err := NewProxy(ProxyOptions{
			BinaryPath:          script,
			DataDir:             t.TempDir(),
			HistoryPollInterval: 20 * time.Millisecond,
			Getenv: func(k string) string {
				if k == "CODEX_HOME" {
					return codexHome
				}
				return os.Getenv(k)
			},
			Emit: col.emit,
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		defer func() { _ = p.Close() }()
		initStage2AProxy(t, p)

		// 1. history="replay" reads local rollout JSONL without calling thread/read and emits deterministic EventIDs.
		sReplay := mustCallProxy(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId":     "s-local-replay",
			"workspace":     map[string]any{"cwd": workDir, "roots": []string{workDir}},
			"nativeSession": map[string]any{"id": localThread, "history": "replay"},
			"config":        map[string]any{},
		}).(proxysdk.SessionResult)

		rep1 := mustCallProxy(t, p, proxysdk.MethodSessionReplay, map[string]any{
			"sessionId": "s-local-replay",
			"streamId":  sReplay.Session.StreamID,
			"cursor":    nil,
			"limit":     100,
		}).(proxysdk.SessionReplayResult)
		rep2 := mustCallProxy(t, p, proxysdk.MethodSessionReplay, map[string]any{
			"sessionId": "s-local-replay",
			"streamId":  sReplay.Session.StreamID,
			"cursor":    nil,
			"limit":     100,
		}).(proxysdk.SessionReplayResult)

		if len(rep1.Events) != 4 {
			t.Fatalf("expected 4 local rollout events (started, input, content, completed), got %d: %+v", len(rep1.Events), rep1.Events)
		}
		if rep1.ReplayStreamID != rep2.ReplayStreamID {
			t.Fatalf("expected deterministic replayStreamId, got %q vs %q", rep1.ReplayStreamID, rep2.ReplayStreamID)
		}
		for i := range rep1.Events {
			if rep1.Events[i].EventID == "" || rep1.Events[i].EventID != rep2.Events[i].EventID {
				t.Fatalf("event %d EventID not deterministic: %q vs %q", i, rep1.Events[i].EventID, rep2.Events[i].EventID)
			}
		}
		if _, statErr := os.Stat(threadReadLog); statErr == nil {
			t.Fatal("local rollout replay unexpectedly invoked thread/read RPC")
		}
		if p.rolloutCache.FullScans() != 0 {
			t.Fatalf("thread.path hint should have avoided any full scan, got %d", p.rolloutCache.FullScans())
		}
		mustCallProxy(t, p, proxysdk.MethodSessionClose, map[string]any{
			"sessionId": "s-local-replay",
			"streamId":  sReplay.Session.StreamID,
		})

		// 2. history="none" suppresses pre-existing rollout turns, then watcher emits history.changed on external append.
		sNone := mustCallProxy(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId":     "s-local-none",
			"workspace":     map[string]any{"cwd": workDir, "roots": []string{workDir}},
			"nativeSession": map[string]any{"id": localThread, "history": "none"},
			"config":        map[string]any{},
		}).(proxysdk.SessionResult)

		repNone := mustCallProxy(t, p, proxysdk.MethodSessionReplay, map[string]any{
			"sessionId": "s-local-none",
			"streamId":  sNone.Session.StreamID,
			"cursor":    nil,
			"limit":     100,
		}).(proxysdk.SessionReplayResult)
		if len(repNone.Events) != 0 {
			t.Fatalf("expected 0 replay events with history=none, got %d", len(repNone.Events))
		}

		// Externally append a second turn to the rollout JSONL file.
		appendedTurn := strings.Join([]string{
			`{"type":"event_msg","timestamp":"2026-12-14T00:11:01Z","payload":{"type":"task_started","turn_id":"native-t2"}}`,
			`{"type":"response_item","timestamp":"2026-12-14T00:11:01Z","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"external append"}]}}`,
			`{"type":"response_item","timestamp":"2026-12-14T00:11:02Z","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"external answer"}]}}`,
			`{"type":"event_msg","timestamp":"2026-12-14T00:11:03Z","payload":{"type":"task_complete","turn_id":"native-t2"}}`,
		}, "\n") + "\n"
		f, err := os.OpenFile(localRollout, os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatalf("open rollout for append: %v", err)
		}
		if _, err := f.WriteString(appendedTurn); err != nil {
			_ = f.Close()
			t.Fatalf("append rollout: %v", err)
		}
		_ = f.Close()

		// Wait for native history watcher to emit history.changed.
		col.waitFor(t, 3*time.Second, func(ev recordedNotif) bool {
			return ev.Method == proxysdk.NotifyHistoryChanged && ev.Params["sessionId"] == "s-local-none"
		})

		repAfter := mustCallProxy(t, p, proxysdk.MethodSessionReplay, map[string]any{
			"sessionId": "s-local-none",
			"streamId":  sNone.Session.StreamID,
			"cursor":    nil,
			"limit":     100,
		}).(proxysdk.SessionReplayResult)
		if len(repAfter.Events) != 4 {
			t.Fatalf("expected only the 4 newly appended events after history=none, got %d: %+v", len(repAfter.Events), repAfter.Events)
		}
		if repAfter.Events[0].SourceTurnID != "native-t2" {
			t.Fatalf("expected newly appended sourceTurnId=native-t2, got %q", repAfter.Events[0].SourceTurnID)
		}

		// Close session and confirm watcher stops cleanly (further file writes emit no history.changed).
		mustCallProxy(t, p, proxysdk.MethodSessionClose, map[string]any{
			"sessionId": "s-local-none",
			"streamId":  sNone.Session.StreamID,
		})
		countBefore := len(col.snapshot())
		if err := os.WriteFile(localRollout, []byte(initialJSONL+appendedTurn+`{"type":"event_msg","timestamp":"2026-12-14T00:12:00Z","payload":{"type":"user_message","message":"after close"}}`+"\n"), 0o600); err != nil {
			t.Fatalf("write after close: %v", err)
		}
		time.Sleep(80 * time.Millisecond)
		for _, ev := range col.snapshot()[countBefore:] {
			if ev.Method == proxysdk.NotifyHistoryChanged && ev.Params["sessionId"] == "s-local-none" {
				t.Fatal("received history.changed after session.close watcher teardown")
			}
		}

		// 3. Fallback to thread/read when rollout file is absent, still with deterministic EventIDs.
		sFallback := mustCallProxy(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId":     "s-fallback",
			"workspace":     map[string]any{"cwd": workDir, "roots": []string{workDir}},
			"nativeSession": map[string]any{"id": "thr-no-rollout", "history": "replay"},
			"config":        map[string]any{},
		}).(proxysdk.SessionResult)
		fb1 := mustCallProxy(t, p, proxysdk.MethodSessionReplay, map[string]any{
			"sessionId": "s-fallback",
			"streamId":  sFallback.Session.StreamID,
			"cursor":    nil,
			"limit":     100,
		}).(proxysdk.SessionReplayResult)
		fb2 := mustCallProxy(t, p, proxysdk.MethodSessionReplay, map[string]any{
			"sessionId": "s-fallback",
			"streamId":  sFallback.Session.StreamID,
			"cursor":    nil,
			"limit":     100,
		}).(proxysdk.SessionReplayResult)
		if len(fb1.Events) != 4 || fb1.ReplayStreamID != fb2.ReplayStreamID {
			t.Fatalf("unexpected fallback replay: len=%d id1=%q id2=%q", len(fb1.Events), fb1.ReplayStreamID, fb2.ReplayStreamID)
		}
		for i := range fb1.Events {
			if fb1.Events[i].EventID == "" || fb1.Events[i].EventID != fb2.Events[i].EventID {
				t.Fatalf("fallback event %d EventID not deterministic: %q vs %q", i, fb1.Events[i].EventID, fb2.Events[i].EventID)
			}
		}
	})
}

// Item 2 (CX-P1-5): contextCompactionUsageGuards invalidate stale context usage
// on contextCompaction and suppress pre-compaction / heuristic usage until
// post-compaction usage arrives (or next ordinary turn for manual /compact).
func TestStage2B_CX_P1_5_ContextCompactionUsageGuards(t *testing.T) {
	script := writeCustomFakeCodexScript(t, `
turn_seq=0
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"id":%s,"result":{"ok":true}}\n' "$id"
      ;;
    *'"method":"thread/start"'*)
      printf '{"id":%s,"result":{"thread":{"id":"thr-cmp"},"sandbox":{"type":"workspaceWrite"},"approvalPolicy":"on-request","approvalsReviewer":"user"}}\n' "$id"
      ;;
    *'"method":"turn/start"'*)
      turn_seq=$((turn_seq + 1))
      if echo "$line" | grep -q "auto-compact"; then
        printf '{"id":%s,"result":{"turn":{"id":"rt-auto"}}}\n' "$id"
        printf '{"method":"turn/started","params":{"threadId":"thr-cmp","turn":{"id":"rt-auto"}}}\n'
        printf '{"method":"item/started","params":{"threadId":"thr-cmp","turnId":"rt-auto","item":{"id":"cmp-auto","type":"contextCompaction"}}}\n'
        # Pre-compaction sample during running compaction: MUST be suppressed!
        printf '{"method":"thread/tokenUsage/updated","params":{"threadId":"thr-cmp","turnId":"rt-auto","tokenUsage":{"modelContextWindow":200000,"last":{"totalTokens":195000}}}}\n'
        printf '{"method":"item/completed","params":{"threadId":"thr-cmp","turnId":"rt-auto","item":{"id":"cmp-auto","type":"contextCompaction"}}}\n'
        # Post-compaction authoritative sample: MUST be emitted!
        printf '{"method":"thread/tokenUsage/updated","params":{"threadId":"thr-cmp","turnId":"rt-auto","tokenUsage":{"modelContextWindow":200000,"last":{"totalTokens":12000}}}}\n'
        printf '{"method":"turn/completed","params":{"threadId":"thr-cmp","turn":{"id":"rt-auto","status":"completed","stopReason":"end_turn"}}}\n'
      else
        printf '{"id":%s,"result":{"turn":{"id":"rt-next"}}}\n' "$id"
        printf '{"method":"turn/started","params":{"threadId":"thr-cmp","turn":{"id":"rt-next"}}}\n'
        printf '{"method":"thread/tokenUsage/updated","params":{"threadId":"thr-cmp","turnId":"rt-next","tokenUsage":{"modelContextWindow":200000,"last":{"totalTokens":15000}}}}\n'
        printf '{"method":"turn/completed","params":{"threadId":"thr-cmp","turn":{"id":"rt-next","status":"completed","stopReason":"end_turn"}}}\n'
      fi
      ;;
    *'"method":"thread/compact/start"'*)
      printf '{"id":%s,"result":{"ok":true}}\n' "$id"
      printf '{"method":"item/started","params":{"threadId":"thr-cmp","item":{"id":"cmp-man","type":"contextCompaction"}}}\n'
      # Stale pre-summary sample during manual compaction: MUST be suppressed!
      printf '{"method":"thread/tokenUsage/updated","params":{"threadId":"thr-cmp","tokenUsage":{"modelContextWindow":200000,"last":{"totalTokens":188000}}}}\n'
      printf '{"method":"item/completed","params":{"threadId":"thr-cmp","item":{"id":"cmp-man","type":"contextCompaction"}}}\n'
      # Heuristic post-summary sample BEFORE next ordinary turn: MUST STILL be suppressed!
      printf '{"method":"thread/tokenUsage/updated","params":{"threadId":"thr-cmp","tokenUsage":{"modelContextWindow":200000,"last":{"totalTokens":99000}}}}\n'
      ;;
  esac
done
`)

	col := newStage2ACollector()
	p, err := NewProxy(ProxyOptions{BinaryPath: script, DataDir: t.TempDir(), Emit: col.emit})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()
	initStage2AProxy(t, p)

	workDir := t.TempDir()
	sRes := mustCallProxy(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-cmp", "workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}}, "config": map[string]any{},
	}).(proxysdk.SessionResult)
	streamID := sRes.Session.StreamID

	// 1. Auto-compaction mid-turn.
	mustCallProxy(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-cmp", "streamId": streamID, "turnId": "t-auto",
		"input": []map[string]any{{"type": "text", "text": "auto-compact"}}, "config": map[string]any{},
	})
	col.waitFor(t, 5*time.Second, func(ev recordedNotif) bool {
		return ev.Method == proxysdk.NotifyTurnCompleted && ev.Params["turnId"] == "t-auto"
	})

	var sawReset, sawStaleAuto, sawPostAuto bool
	for _, ev := range col.snapshot() {
		if ev.Method != proxysdk.NotifyUsageUpdated {
			continue
		}
		data, _ := ev.Params["data"].(map[string]any)
		ctxVal, hasCtx := data["context"]
		if hasCtx && ctxVal == nil {
			sawReset = true
		}
		if cm, ok := ctxVal.(map[string]any); ok {
			used, _ := cm["used"].(float64)
			if used == 195000 {
				sawStaleAuto = true
			}
			if used == 12000 {
				sawPostAuto = true
			}
		}
	}
	if !sawReset || sawStaleAuto || !sawPostAuto {
		t.Fatalf("auto-compaction guard mismatch: sawReset=%v sawStaleAuto=%v sawPostAuto=%v", sawReset, sawStaleAuto, sawPostAuto)
	}

	// 2. Manual /compact suppresses both in-flight (188000) and post-compact heuristic (99000)
	// until the next ordinary turn starts and reports 15000.
	beforeMan := len(col.snapshot())
	mustCallProxy(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-cmp", "streamId": streamID, "turnId": "t-manual",
		"input": []map[string]any{{"type": "text", "text": "/compact"}}, "config": map[string]any{},
	})
	col.waitFor(t, 5*time.Second, func(ev recordedNotif) bool {
		return ev.Method == proxysdk.NotifyTurnCompleted && ev.Params["turnId"] == "t-manual"
	})
	time.Sleep(60 * time.Millisecond)

	mustCallProxy(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-cmp", "streamId": streamID, "turnId": "t-after-manual",
		"input": []map[string]any{{"type": "text", "text": "ordinary next turn"}}, "config": map[string]any{},
	})
	col.waitFor(t, 5*time.Second, func(ev recordedNotif) bool {
		return ev.Method == proxysdk.NotifyTurnCompleted && ev.Params["turnId"] == "t-after-manual"
	})

	var sawManReset, sawStale188, sawHeuristic99, sawAfterNext15 bool
	for _, ev := range col.snapshot()[beforeMan:] {
		if ev.Method != proxysdk.NotifyUsageUpdated {
			continue
		}
		data, _ := ev.Params["data"].(map[string]any)
		ctxVal, hasCtx := data["context"]
		if hasCtx && ctxVal == nil {
			sawManReset = true
		}
		if cm, ok := ctxVal.(map[string]any); ok {
			used, _ := cm["used"].(float64)
			switch used {
			case 188000:
				sawStale188 = true
			case 99000:
				sawHeuristic99 = true
			case 15000:
				sawAfterNext15 = true
			}
		}
	}
	if !sawManReset || sawStale188 || sawHeuristic99 || !sawAfterNext15 {
		t.Fatalf("manual compaction guard mismatch: reset=%v stale188=%v heuristic99=%v afterNext15=%v",
			sawManReset, sawStale188, sawHeuristic99, sawAfterNext15)
	}
}

// Item 3 (CX-P1-6): Side Chats inherit parent hostServices mcp_servers on both
// sidechat.create and sidechat.resume, and populate cwd/roots on sidechat.resume.
func TestStage2B_CX_P1_6_SidechatInheritsHostServicesAndWorkspace(t *testing.T) {
	recFile := filepath.Join(t.TempDir(), "rpc.jsonl")
	script := writeCustomFakeCodexScript(t, fmt.Sprintf(`
while IFS= read -r line; do
  printf '%%s\n' "$line" >> %q
  id=$(printf '%%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"id":%%s,"result":{"ok":true}}\n' "$id"
      ;;
    *'"method":"thread/start"'*)
      printf '{"id":%%s,"result":{"thread":{"id":"thr-parent"},"sandbox":{"type":"workspaceWrite"},"approvalPolicy":"on-request","approvalsReviewer":"user"}}\n' "$id"
      ;;
    *'"method":"thread/fork"'*)
      printf '{"id":%%s,"result":{"thread":{"id":"thr-sidechat"},"sandbox":{"type":"workspaceWrite"},"approvalPolicy":"on-request","approvalsReviewer":"user"}}\n' "$id"
      ;;
    *'"method":"thread/resume"'*)
      tid=$(printf '%%s\n' "$line" | sed -n 's/.*"threadId":"\([^"]*\)".*/\1/p')
      printf '{"id":%%s,"result":{"thread":{"id":"%%s"},"sandbox":{"type":"workspaceWrite"},"approvalPolicy":"on-request","approvalsReviewer":"user"}}\n' "$id" "$tid"
      ;;
    *'"method":"turn/start"'*)
      tid=$(printf '%%s\n' "$line" | sed -n 's/.*"threadId":"\([^"]*\)".*/\1/p')
      printf '{"id":%%s,"result":{"turn":{"id":"rt-sc"}}}\n' "$id"
      printf '{"method":"turn/started","params":{"threadId":"%%s","turn":{"id":"rt-sc"}}}\n' "$tid"
      printf '{"method":"turn/completed","params":{"threadId":"%%s","turn":{"id":"rt-sc","status":"completed","stopReason":"end_turn"}}}\n' "$tid"
      ;;
  esac
done
`, recFile))

	dataDir := t.TempDir()
	workDir := t.TempDir()
	extraRoot := t.TempDir()
	hostServices := []map[string]any{{
		"id":       "gian",
		"protocol": "mcp",
		"transport": map[string]any{
			"type":    "streamable-http",
			"url":     "http://127.0.0.1:44445/internal/mcp",
			"headers": map[string]any{"Authorization": "Bearer sidechat-test-token"},
		},
	}}

	col1 := newStage2ACollector()
	p1, err := NewProxy(ProxyOptions{BinaryPath: script, DataDir: dataDir, Emit: col1.emit})
	if err != nil {
		t.Fatalf("NewProxy 1: %v", err)
	}
	initStage2AProxy(t, p1)

	parentRes := mustCallProxy(t, p1, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":    "s-parent",
		"workspace":    map[string]any{"cwd": workDir, "roots": []string{workDir, extraRoot}},
		"config":       map[string]any{},
		"hostServices": hostServices,
	}).(proxysdk.SessionResult)

	scCreate := mustCallProxy(t, p1, proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": "s-parent",
		"parentStreamId":  parentRes.Session.StreamID,
		"sidechatId":      "sc-1",
	}).(proxysdk.SidechatResult)
	resumeRefID := scCreate.Sidechat.ResumeRef.ID
	_ = p1.Close()

	// Start a fresh Proxy with the same DataDir (simulating restart), re-attach parent, and call sidechat.resume.
	col2 := newStage2ACollector()
	p2, err := NewProxy(ProxyOptions{BinaryPath: script, DataDir: dataDir, Emit: col2.emit})
	if err != nil {
		t.Fatalf("NewProxy 2: %v", err)
	}
	defer func() { _ = p2.Close() }()
	initStage2AProxy(t, p2)

	mustCallProxy(t, p2, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "s-parent",
		"workspace":     map[string]any{"cwd": workDir, "roots": []string{workDir, extraRoot}},
		"nativeSession": map[string]any{"id": "thr-parent", "history": "none"},
		"config":        map[string]any{},
		"hostServices":  hostServices,
	})

	scResumed := mustCallProxy(t, p2, proxysdk.MethodSidechatResume, map[string]any{
		"parentSessionId": "s-parent",
		"sidechatId":      "sc-1",
		"resumeRef":       map[string]any{"id": resumeRefID},
	}).(proxysdk.SidechatResult)

	// Verify resumed sidechat populated cwd, roots, and hostServices.
	p2.mu.Lock()
	sc := p2.sessions["sc-1"]
	gotCWD := sc.cwd
	gotRoots := append([]string(nil), sc.roots...)
	gotHostSvcs := len(sc.hostServices)
	p2.mu.Unlock()
	if gotCWD != workDir || len(gotRoots) != 2 || gotHostSvcs != 1 {
		t.Fatalf("resumed sidechat missing workspace/hostServices: cwd=%q roots=%v hostSvcs=%d", gotCWD, gotRoots, gotHostSvcs)
	}

	// Start a turn on the resumed sidechat to confirm runtimeWorkspaceRoots are passed.
	mustCallProxy(t, p2, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sc-1",
		"streamId":  scResumed.Sidechat.StreamID,
		"turnId":    "t-sc-1",
		"input":     []map[string]any{{"type": "text", "text": "check sidechat workspace"}},
		"config":    map[string]any{},
	})
	col2.waitFor(t, 5*time.Second, func(ev recordedNotif) bool {
		return ev.Method == proxysdk.NotifyTurnCompleted && ev.Params["turnId"] == "t-sc-1"
	})

	rawLog, err := os.ReadFile(recFile)
	if err != nil {
		t.Fatalf("read rpc log: %v", err)
	}
	var sawForkMCP, sawResumeSidechatMCP, sawTurnRoots bool
	for _, line := range strings.Split(string(rawLog), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		if strings.Contains(line, `"method":"thread/fork"`) && strings.Contains(line, `"mcp_servers"`) && strings.Contains(line, "44445/internal/mcp") {
			sawForkMCP = true
		}
		if strings.Contains(line, `"method":"thread/resume"`) && strings.Contains(line, `"threadId":"thr-sidechat"`) && strings.Contains(line, `"mcp_servers"`) && strings.Contains(line, "44445/internal/mcp") {
			sawResumeSidechatMCP = true
		}
		if strings.Contains(line, `"method":"turn/start"`) && strings.Contains(line, `"threadId":"thr-sidechat"`) && strings.Contains(line, extraRoot) {
			sawTurnRoots = true
		}
	}
	if !sawForkMCP || !sawResumeSidechatMCP || !sawTurnRoots {
		t.Fatalf("sidechat inheritance check failed: forkMCP=%v resumeSidechatMCP=%v turnRoots=%v\nlog:\n%s",
			sawForkMCP, sawResumeSidechatMCP, sawTurnRoots, string(rawLog))
	}
}

// Item 4 (CX-P1-7): parseThreadBootstrap parses activePermissionProfile.id
// and custom approval_mode forwards permissions (without conflicting sandboxPolicy)
// or configured sandboxPolicy cleanly.
func TestStage2B_CX_P1_7_ActivePermissionProfileAndCustomMode(t *testing.T) {
	// Unit check on parseThreadBootstrap with activePermissionProfile.
	rawWithProfile := json.RawMessage(`{
		"thread": {"id": "thr-prof", "path": "/tmp/rollout-thr-prof.jsonl"},
		"approvalPolicy": {"granular": {"sandbox_approval": true, "rules": true, "mcp_elicitations": false}},
		"approvalsReviewer": "guardian_subagent",
		"sandbox": {"type": "workspaceWrite"},
		"activePermissionProfile": {"id": "corp-strict"}
	}`)
	bs := parseThreadBootstrap(rawWithProfile, "")
	if bs.threadID != "thr-prof" || bs.permissionProf != "corp-strict" || bs.sandbox != nil || bs.reviewer != "guardian_subagent" {
		t.Fatalf("unexpected parseThreadBootstrap result: %+v", bs)
	}

	// End-to-end check: turn.start with approval_mode="custom" forwards permissions="corp-strict" and omits sandboxPolicy.
	recFile := filepath.Join(t.TempDir(), "custom_rpc.jsonl")
	script := writeCustomFakeCodexScript(t, fmt.Sprintf(`
while IFS= read -r line; do
  printf '%%s\n' "$line" >> %q
  id=$(printf '%%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"id":%%s,"result":{"ok":true}}\n' "$id"
      ;;
    *'"method":"thread/start"'*)
      printf '{"id":%%s,"result":{"thread":{"id":"thr-prof"},"approvalPolicy":"untrusted","approvalsReviewer":"guardian_subagent","activePermissionProfile":{"id":"corp-strict"}}}\n' "$id"
      ;;
    *'"method":"turn/start"'*)
      printf '{"id":%%s,"result":{"turn":{"id":"rt-prof"}}}\n' "$id"
      printf '{"method":"turn/started","params":{"threadId":"thr-prof","turn":{"id":"rt-prof"}}}\n'
      printf '{"method":"turn/completed","params":{"threadId":"thr-prof","turn":{"id":"rt-prof","status":"completed","stopReason":"end_turn"}}}\n'
      ;;
  esac
done
`, recFile))

	col := newStage2ACollector()
	p, err := NewProxy(ProxyOptions{BinaryPath: script, DataDir: t.TempDir(), Emit: col.emit})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()
	initStage2AProxy(t, p)

	workDir := t.TempDir()
	sRes := mustCallProxy(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-prof", "workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}}, "config": map[string]any{},
	}).(proxysdk.SessionResult)
	mustCallProxy(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-prof",
		"streamId":  sRes.Session.StreamID,
		"turnId":    "t-custom",
		"input":     []map[string]any{{"type": "text", "text": "run custom"}},
		"config":    map[string]any{"approval_mode": "custom"},
	})
	col.waitFor(t, 5*time.Second, func(ev recordedNotif) bool {
		return ev.Method == proxysdk.NotifyTurnCompleted && ev.Params["turnId"] == "t-custom"
	})

	rawLog, err := os.ReadFile(recFile)
	if err != nil {
		t.Fatalf("read custom rpc log: %v", err)
	}
	var checkedTurnStart bool
	for _, line := range strings.Split(string(rawLog), "\n") {
		if !strings.Contains(line, `"method":"turn/start"`) {
			continue
		}
		var req struct {
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			t.Fatalf("unmarshal turn/start: %v", err)
		}
		checkedTurnStart = true
		if req.Params["permissions"] != "corp-strict" {
			t.Fatalf("expected permissions=corp-strict, got %v", req.Params["permissions"])
		}
		if _, hasSandbox := req.Params["sandboxPolicy"]; hasSandbox {
			t.Fatalf("expected sandboxPolicy omitted when permissions profile is active, got %v", req.Params["sandboxPolicy"])
		}
		if req.Params["approvalPolicy"] != "untrusted" || req.Params["approvalsReviewer"] != "guardian_subagent" {
			t.Fatalf("unexpected custom approval policy/reviewer: %+v", req.Params)
		}
	}
	if !checkedTurnStart {
		t.Fatal("did not observe turn/start in rpc log")
	}
}

// Item 5 (CX-P1-9): serverRequest/resolved cleans up pending interactions
// immediately and emits interaction.resolved (outcome: cancelled), and also
// cancels buffered requests arriving during turnStarting.
func TestStage2B_CX_P1_9_ServerRequestResolvedCleanup(t *testing.T) {
	t.Run("live_pending_interaction_resolved_externally", func(t *testing.T) {
		script := writeCustomFakeCodexScript(t, `
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"id":%s,"result":{"ok":true}}\n' "$id"
      ;;
    *'"method":"thread/start"'*)
      printf '{"id":%s,"result":{"thread":{"id":"thr-srr"},"sandbox":{"type":"workspaceWrite"},"approvalPolicy":"on-request","approvalsReviewer":"user"}}\n' "$id"
      ;;
    *'"method":"turn/start"'*)
      printf '{"id":%s,"result":{"turn":{"id":"rt-srr"}}}\n' "$id"
      printf '{"method":"turn/started","params":{"threadId":"thr-srr","turn":{"id":"rt-srr"}}}\n'
      printf '{"id":77,"method":"item/commandExecution/requestApproval","params":{"threadId":"thr-srr","turnId":"rt-srr","command":"curl example.com"}}\n'
      sleep 0.08
      printf '{"method":"serverRequest/resolved","params":{"threadId":"thr-srr","requestId":77}}\n'
      sleep 0.05
      printf '{"method":"turn/completed","params":{"threadId":"thr-srr","turn":{"id":"rt-srr","status":"completed","stopReason":"end_turn"}}}\n'
      ;;
  esac
done
`)
		col := newStage2ACollector()
		p, err := NewProxy(ProxyOptions{BinaryPath: script, DataDir: t.TempDir(), Emit: col.emit})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		defer func() { _ = p.Close() }()
		initStage2AProxy(t, p)

		workDir := t.TempDir()
		sRes := mustCallProxy(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "s-srr", "workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}}, "config": map[string]any{},
		}).(proxysdk.SessionResult)
		streamID := sRes.Session.StreamID

		mustCallProxy(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "s-srr", "streamId": streamID, "turnId": "t-srr",
			"input": []map[string]any{{"type": "text", "text": "trigger approval"}}, "config": map[string]any{},
		})

		reqEv := col.waitFor(t, 5*time.Second, func(ev recordedNotif) bool {
			return ev.Method == proxysdk.NotifyInteractionRequested
		})
		interID := reqEv.Params["data"].(map[string]any)["interactionId"].(string)

		resEv := col.waitFor(t, 5*time.Second, func(ev recordedNotif) bool {
			return ev.Method == proxysdk.NotifyInteractionResolved
		})
		resData := resEv.Params["data"].(map[string]any)
		if resData["interactionId"] != interID || resData["outcome"] != "cancelled" {
			t.Fatalf("expected interaction.resolved(cancelled) for %q, got %+v", interID, resData)
		}

		col.waitFor(t, 5*time.Second, func(ev recordedNotif) bool {
			return ev.Method == proxysdk.NotifyTurnCompleted && ev.Params["turnId"] == "t-srr"
		})

		p.mu.Lock()
		leaked := len(p.interactionsByID)
		p.mu.Unlock()
		if leaked != 0 {
			t.Fatalf("expected 0 interactions in p.interactionsByID after serverRequest/resolved, got %d", leaked)
		}

		// Responding to the externally resolved interaction must fail (turn already ended or interaction not found).
		_, rerr := callProxyErr(p, proxysdk.MethodInteractionRespond, map[string]any{
			"sessionId": "s-srr", "streamId": streamID, "turnId": "t-srr",
			"responseId": "resp-late", "interactionId": interID, "actionId": "accept", "values": map[string]any{},
		})
		if rerr == nil {
			t.Fatal("expected error responding to externally resolved interaction")
		}
	})

	t.Run("buffered_request_dropped_before_turn_start_completes", func(t *testing.T) {
		script := writeCustomFakeCodexScript(t, `
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"id":%s,"result":{"ok":true}}\n' "$id"
      ;;
    *'"method":"thread/start"'*)
      printf '{"id":%s,"result":{"thread":{"id":"thr-buf"},"sandbox":{"type":"workspaceWrite"},"approvalPolicy":"on-request","approvalsReviewer":"user"}}\n' "$id"
      ;;
    *'"method":"turn/start"'*)
      # Emit request + serverRequest/resolved BEFORE replying to turn/start!
      printf '{"id":88,"method":"item/commandExecution/requestApproval","params":{"threadId":"thr-buf","turnId":"rt-buf","command":"echo hi"}}\n'
      printf '{"method":"serverRequest/resolved","params":{"threadId":"thr-buf","requestId":88}}\n'
      sleep 0.05
      printf '{"id":%s,"result":{"turn":{"id":"rt-buf"}}}\n' "$id"
      printf '{"method":"turn/completed","params":{"threadId":"thr-buf","turn":{"id":"rt-buf","status":"completed","stopReason":"end_turn"}}}\n'
      ;;
  esac
done
`)
		col := newStage2ACollector()
		p, err := NewProxy(ProxyOptions{BinaryPath: script, DataDir: t.TempDir(), Emit: col.emit})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		defer func() { _ = p.Close() }()
		initStage2AProxy(t, p)

		workDir := t.TempDir()
		sRes := mustCallProxy(t, p, proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "s-buf", "workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}}, "config": map[string]any{},
		}).(proxysdk.SessionResult)
		mustCallProxy(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "s-buf", "streamId": sRes.Session.StreamID, "turnId": "t-buf",
			"input": []map[string]any{{"type": "text", "text": "buffered expiry"}}, "config": map[string]any{},
		})
		col.waitFor(t, 5*time.Second, func(ev recordedNotif) bool {
			return ev.Method == proxysdk.NotifyTurnCompleted && ev.Params["turnId"] == "t-buf"
		})
		for _, ev := range col.snapshot() {
			if ev.Method == proxysdk.NotifyInteractionRequested {
				t.Fatalf("buffered expired serverRequest 88 should never surface interaction.requested: %+v", ev)
			}
		}
	})
}

// Item 6 (CX-P1-10): Catalog config validation (including enabledWhen on
// service_tier) in session.create/turn.start, and interaction.respond values
// validation against advertised interaction inputs.
func TestStage2B_CX_P1_10_CatalogConfigAndInteractionValuesValidation(t *testing.T) {
	script := writeCustomFakeCodexScript(t, `
while IFS= read -r line; do
  id=$(printf '%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"id":%s,"result":{"ok":true}}\n' "$id"
      ;;
    *'"method":"model/list"'*)
      printf '{"id":%s,"result":{"data":[{"id":"gpt-fast","displayName":"GPT Fast","isDefault":true,"defaultReasoningEffort":"medium","supportedReasoningEfforts":["low","medium","high"],"serviceTiers":["fast"]},{"id":"gpt-slow","displayName":"GPT Slow","isDefault":false,"defaultReasoningEffort":"low","supportedReasoningEfforts":["low"]}]}}\n' "$id"
      ;;
    *'"method":"skills/list"'*)
      printf '{"id":%s,"result":{"data":[]}}\n' "$id"
      ;;
    *'"method":"thread/start"'*)
      printf '{"id":%s,"result":{"thread":{"id":"thr-val"},"sandbox":{"type":"workspaceWrite"},"approvalPolicy":"on-request","approvalsReviewer":"user"}}\n' "$id"
      ;;
    *'"method":"turn/start"'*)
      printf '{"id":%s,"result":{"turn":{"id":"rt-val"}}}\n' "$id"
      printf '{"method":"turn/started","params":{"threadId":"thr-val","turn":{"id":"rt-val"}}}\n'
      if echo "$line" | grep -q "ask-question"; then
        printf '{"id":91,"method":"item/tool/requestUserInput","params":{"threadId":"thr-val","turnId":"rt-val","questions":[{"id":"q1","question":"Pick mode","options":[{"label":"fast"},{"label":"safe"}]},{"id":"q2","question":"Notes"}]}}\n'
      else
        printf '{"method":"turn/completed","params":{"threadId":"thr-val","turn":{"id":"rt-val","status":"completed","stopReason":"end_turn"}}}\n'
      fi
      ;;
    *'"id":91'*)
      printf '{"method":"turn/completed","params":{"threadId":"thr-val","turn":{"id":"rt-val","status":"completed","stopReason":"end_turn"}}}\n'
      ;;
  esac
done
`)

	col := newStage2ACollector()
	p, err := NewProxy(ProxyOptions{BinaryPath: script, DataDir: t.TempDir(), Emit: col.emit})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()
	initStage2AProxy(t, p)

	// Populate advertised catalog options with fast/slow models (service_tier enabledWhen model in ["gpt-fast"]).
	cat := mustCallProxy(t, p, proxysdk.MethodCatalogList, map[string]any{}).(proxysdk.CatalogResult)
	if cat.SpecialCatalogs == nil || cat.SpecialCatalogs.Fast != "service_tier" {
		t.Fatalf("expected service_tier in catalog specialCatalogs, got %+v", cat.SpecialCatalogs)
	}

	workDir := t.TempDir()

	// session.create validation checks.
	_, err = callProxyErr(p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-bad-opt", "workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config": map[string]any{"unknown_option": true},
	})
	assertDomainErrCode(t, err, proxysdk.DomainConfigValueInvalid)

	_, err = callProxyErr(p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-bad-bind", "workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config": map[string]any{"model": "gpt-fast"},
	})
	assertDomainErrCode(t, err, proxysdk.DomainConfigBindingInvalid)

	_, err = callProxyErr(p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-bad-type", "workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config": map[string]any{"gian.translation": "yes"},
	})
	assertDomainErrCode(t, err, proxysdk.DomainConfigValueInvalid)

	sRes := mustCallProxy(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-val", "workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config": map[string]any{},
	}).(proxysdk.SessionResult)
	streamID := sRes.Session.StreamID

	// turn.start validation checks.
	_, err = callProxyErr(p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-val", "streamId": streamID, "turnId": "t-bad-1",
		"input":  []map[string]any{{"type": "text", "text": "hi"}},
		"config": map[string]any{"unknown_turn_opt": 1},
	})
	assertDomainErrCode(t, err, proxysdk.DomainConfigValueInvalid)

	_, err = callProxyErr(p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-val", "streamId": streamID, "turnId": "t-bad-2",
		"input":  []map[string]any{{"type": "text", "text": "hi"}},
		"config": map[string]any{"gian.translation": true},
	})
	assertDomainErrCode(t, err, proxysdk.DomainConfigBindingInvalid)

	_, err = callProxyErr(p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-val", "streamId": streamID, "turnId": "t-bad-3",
		"input":  []map[string]any{{"type": "text", "text": "hi"}},
		"config": map[string]any{"approval_mode": "yolo"},
	})
	assertDomainErrCode(t, err, proxysdk.DomainConfigValueInvalid)

	// enabledWhen check: service_tier is disabled when model="gpt-slow".
	_, err = callProxyErr(p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-val", "streamId": streamID, "turnId": "t-bad-fast",
		"input":  []map[string]any{{"type": "text", "text": "hi"}},
		"config": map[string]any{"model": "gpt-slow", "service_tier": true},
	})
	assertDomainErrCode(t, err, proxysdk.DomainConfigValueInvalid)

	// Wrong type for boolean service_tier.
	_, err = callProxyErr(p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-val", "streamId": streamID, "turnId": "t-bad-fast-type",
		"input":  []map[string]any{{"type": "text", "text": "hi"}},
		"config": map[string]any{"model": "gpt-fast", "service_tier": "fast"},
	})
	assertDomainErrCode(t, err, proxysdk.DomainConfigValueInvalid)

	// Valid fast turn succeeds.
	mustCallProxy(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-val", "streamId": streamID, "turnId": "t-good-fast",
		"input":  []map[string]any{{"type": "text", "text": "fast ok"}},
		"config": map[string]any{"model": "gpt-fast", "service_tier": true},
	})
	col.waitFor(t, 5*time.Second, func(ev recordedNotif) bool {
		return ev.Method == proxysdk.NotifyTurnCompleted && ev.Params["turnId"] == "t-good-fast"
	})

	// interaction.respond values validation checks.
	mustCallProxy(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-val", "streamId": streamID, "turnId": "t-q",
		"input":  []map[string]any{{"type": "text", "text": "ask-question"}},
		"config": map[string]any{"model": "gpt-fast"},
	})
	qEv := col.waitFor(t, 5*time.Second, func(ev recordedNotif) bool {
		return ev.Method == proxysdk.NotifyInteractionRequested && ev.Params["turnId"] == "t-q"
	})
	interID := qEv.Params["data"].(map[string]any)["interactionId"].(string)

	// Unknown input key -> -32602.
	_, err = callProxyErr(p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": "s-val", "streamId": streamID, "turnId": "t-q",
		"responseId": "r-1", "interactionId": interID, "actionId": "submit",
		"values": map[string]any{"unknown_field": "x"},
	})
	assertWireErrCode(t, err, proxysdk.CodeInvalidParams)

	// Invalid single_select choice -> -32602.
	_, err = callProxyErr(p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": "s-val", "streamId": streamID, "turnId": "t-q",
		"responseId": "r-2", "interactionId": interID, "actionId": "submit",
		"values": map[string]any{"q1": "not-a-choice"},
	})
	assertWireErrCode(t, err, proxysdk.CodeInvalidParams)

	// Non-string value -> -32602.
	_, err = callProxyErr(p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": "s-val", "streamId": streamID, "turnId": "t-q",
		"responseId": "r-3", "interactionId": interID, "actionId": "submit",
		"values": map[string]any{"q2": 42},
	})
	assertWireErrCode(t, err, proxysdk.CodeInvalidParams)

	// Valid values succeed!
	mustCallProxy(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": "s-val", "streamId": streamID, "turnId": "t-q",
		"responseId": "r-ok", "interactionId": interID, "actionId": "submit",
		"values": map[string]any{"q1": "fast", "q2": "ship it"},
	})
	col.waitFor(t, 5*time.Second, func(ev recordedNotif) bool {
		return ev.Method == proxysdk.NotifyTurnCompleted && ev.Params["turnId"] == "t-q"
	})
}

// Item 7 (CX-P1-11): session.updated with accurate availableActions on turn
// state transitions (idle <-> running <-> waiting_interaction), textOnly
// sessions disable sidechat.create with reason, session.close interrupts active
// turns before detaching, and stale/closed streams return SESSION_STALE.
func TestStage2B_CX_P1_11_SessionUpdatedTextOnlyActionsCloseInterruptAndStaleStream(t *testing.T) {
	recFile := filepath.Join(t.TempDir(), "p11_rpc.jsonl")
	script := writeCustomFakeCodexScript(t, fmt.Sprintf(`
while IFS= read -r line; do
  printf '%%s\n' "$line" >> %q
  id=$(printf '%%s\n' "$line" | sed -n 's/.*"id":\([0-9][0-9]*\).*/\1/p')
  case "$line" in
    *'"method":"initialize"'*)
      printf '{"id":%%s,"result":{"ok":true}}\n' "$id"
      ;;
    *'"method":"config/read"'*)
      printf '{"id":%%s,"result":{"config":{"features":{},"mcp_servers":{},"plugins":{},"apps":{}}}}\n' "$id"
      ;;
    *'"method":"thread/start"'*)
      if echo "$line" | grep -q '"sandbox":"read-only"'; then
        printf '{"id":%%s,"result":{"thread":{"id":"thr-trans"},"sandbox":{"type":"readOnly","networkAccess":false},"approvalPolicy":"never","approvalsReviewer":"user"}}\n' "$id"
      else
        printf '{"id":%%s,"result":{"thread":{"id":"thr-p11"},"sandbox":{"type":"workspaceWrite"},"approvalPolicy":"on-request","approvalsReviewer":"user"}}\n' "$id"
      fi
      ;;
    *'"method":"turn/start"'*)
      if echo "$line" | grep -q "with-approval"; then
        printf '{"id":%%s,"result":{"turn":{"id":"rt-app"}}}\n' "$id"
        printf '{"method":"turn/started","params":{"threadId":"thr-p11","turn":{"id":"rt-app"}}}\n'
        printf '{"id":55,"method":"item/commandExecution/requestApproval","params":{"threadId":"thr-p11","turnId":"rt-app","command":"ls"}}\n'
      else
        printf '{"id":%%s,"result":{"turn":{"id":"rt-long"}}}\n' "$id"
        printf '{"method":"turn/started","params":{"threadId":"thr-p11","turn":{"id":"rt-long"}}}\n'
      fi
      ;;
    *'"id":55'*)
      printf '{"method":"turn/completed","params":{"threadId":"thr-p11","turn":{"id":"rt-app","status":"completed","stopReason":"end_turn"}}}\n'
      ;;
    *'"method":"turn/interrupt"'*)
      printf '{"id":%%s,"result":{"ok":true}}\n' "$id"
      ;;
    *'"method":"thread/unsubscribe"'*)
      printf '{"id":%%s,"result":{"ok":true}}\n' "$id"
      ;;
  esac
done
`, recFile))

	col := newStage2ACollector()
	p, err := NewProxy(ProxyOptions{BinaryPath: script, DataDir: t.TempDir(), Emit: col.emit})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()
	initStage2AProxy(t, p)

	workDir := t.TempDir()

	// 1. textOnly (gian.translation) session MUST NOT hardcode sidechat.create=true.
	transRes := mustCallProxy(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-trans",
		"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":    map[string]any{"gian.translation": true},
	}).(proxysdk.SessionResult)
	scAct := transRes.Session.AvailableActions["sidechat.create"]
	if scAct.Enabled || strings.TrimSpace(scAct.Reason) == "" {
		t.Fatalf("expected sidechat.create disabled with reason on textOnly session, got %+v", scAct)
	}
	forkAct := transRes.Session.AvailableActions["session.fork"]
	if forkAct.Enabled || strings.TrimSpace(forkAct.Reason) == "" {
		t.Fatalf("expected session.fork disabled with reason on textOnly session, got %+v", forkAct)
	}

	// 2. Ordinary session transitions: idle -> running -> waiting_interaction -> running -> idle.
	sRes := mustCallProxy(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-p11",
		"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":    map[string]any{},
	}).(proxysdk.SessionResult)
	streamID := sRes.Session.StreamID
	if !sRes.Session.AvailableActions["sidechat.create"].Enabled {
		t.Fatalf("expected sidechat.create enabled on empty idle ordinary session: %+v", sRes.Session.AvailableActions)
	}
	if sRes.Session.AvailableActions["session.fork"].Enabled {
		t.Fatalf("expected session.fork disabled before any finished turn: %+v", sRes.Session.AvailableActions)
	}

	mustCallProxy(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-p11", "streamId": streamID, "turnId": "t-app",
		"input": []map[string]any{{"type": "text", "text": "with-approval"}}, "config": map[string]any{},
	})
	reqEv := col.waitFor(t, 5*time.Second, func(ev recordedNotif) bool {
		return ev.Method == proxysdk.NotifyInteractionRequested && ev.Params["turnId"] == "t-app"
	})
	interID := reqEv.Params["data"].(map[string]any)["interactionId"].(string)

	mustCallProxy(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": "s-p11", "streamId": streamID, "turnId": "t-app",
		"responseId": "r-55", "interactionId": interID, "actionId": "accept", "values": map[string]any{},
	})
	col.waitFor(t, 5*time.Second, func(ev recordedNotif) bool {
		return ev.Method == proxysdk.NotifyTurnCompleted && ev.Params["turnId"] == "t-app"
	})
	// Wait briefly for post-completion session.updated(idle).
	col.waitFor(t, 5*time.Second, func(ev recordedNotif) bool {
		if ev.Method != proxysdk.NotifySessionUpdated || ev.Params["sessionId"] != "s-p11" {
			return false
		}
		d, _ := ev.Params["data"].(map[string]any)
		return d["state"] == "idle"
	})

	var states []string
	var finalForkEnabled bool
	for _, ev := range col.snapshot() {
		if ev.Method != proxysdk.NotifySessionUpdated || ev.Params["sessionId"] != "s-p11" {
			continue
		}
		d, _ := ev.Params["data"].(map[string]any)
		st, _ := d["state"].(string)
		if st != "" {
			states = append(states, st)
		}
		if st == "idle" {
			if acts, ok := d["availableActions"].(map[string]any); ok {
				if fa, ok := acts["session.fork"].(map[string]any); ok {
					finalForkEnabled, _ = fa["enabled"].(bool)
				}
			}
		}
	}
	wantStates := []string{"running", "waiting_interaction", "running", "idle"}
	if strings.Join(states, "->") != strings.Join(wantStates, "->") {
		t.Fatalf("expected session.updated states %v, got %v", wantStates, states)
	}
	if !finalForkEnabled {
		t.Fatal("expected session.fork enabled in idle session.updated after first completed turn")
	}

	// 3. session.close interrupts active turn cleanly BEFORE thread/unsubscribe.
	mustCallProxy(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-p11", "streamId": streamID, "turnId": "t-long",
		"input": []map[string]any{{"type": "text", "text": "long-running"}}, "config": map[string]any{},
	})
	col.waitFor(t, 5*time.Second, func(ev recordedNotif) bool {
		return ev.Method == proxysdk.NotifyTurnStarted && ev.Params["turnId"] == "t-long"
	})

	// Stale stream on live session MUST return SESSION_STALE (not SESSION_NOT_FOUND).
	_, err = callProxyErr(p, proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "s-p11", "streamId": "wrong-stream-id",
	})
	assertDomainErrCode(t, err, proxysdk.DomainSessionStale)

	// Real close interrupts active turn then unsubscribes.
	mustCallProxy(t, p, proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "s-p11", "streamId": streamID,
	})

	rawLog, err := os.ReadFile(recFile)
	if err != nil {
		t.Fatalf("read p11 rpc log: %v", err)
	}
	interruptLine := -1
	unsubLine := -1
	for idx, line := range strings.Split(string(rawLog), "\n") {
		if strings.Contains(line, `"method":"turn/interrupt"`) && strings.Contains(line, `"turnId":"rt-long"`) {
			interruptLine = idx
		}
		if strings.Contains(line, `"method":"thread/unsubscribe"`) && strings.Contains(line, `"threadId":"thr-p11"`) {
			unsubLine = idx
		}
	}
	if interruptLine < 0 || unsubLine < 0 || interruptLine >= unsubLine {
		t.Fatalf("expected turn/interrupt before thread/unsubscribe on session.close: interruptLine=%d unsubLine=%d\nlog:\n%s",
			interruptLine, unsubLine, string(rawLog))
	}

	// 4. Idempotent close with closed streamId succeeds; mismatched streamId returns SESSION_STALE;
	// operations on closed/stale stream return SESSION_STALE; unknown sessionId returns SESSION_NOT_FOUND.
	mustCallProxy(t, p, proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "s-p11", "streamId": streamID,
	})
	_, err = callProxyErr(p, proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "s-p11", "streamId": "stale-after-close",
	})
	assertDomainErrCode(t, err, proxysdk.DomainSessionStale)

	for _, tc := range []struct {
		method string
		params map[string]any
	}{
		{proxysdk.MethodTurnStart, map[string]any{"sessionId": "s-p11", "streamId": streamID, "turnId": "t-after-close", "input": []map[string]any{{"type": "text", "text": "x"}}, "config": map[string]any{}}},
		{proxysdk.MethodSessionReplay, map[string]any{"sessionId": "s-p11", "streamId": streamID, "cursor": nil, "limit": 10}},
		{proxysdk.MethodSessionRename, map[string]any{"sessionId": "s-p11", "streamId": streamID, "name": "new name"}},
		{proxysdk.MethodSessionFork, map[string]any{"sourceSessionId": "s-p11", "sourceStreamId": streamID, "sessionId": "s-fork-stale", "anchor": map[string]any{"type": "head"}}},
		{proxysdk.MethodSidechatCreate, map[string]any{"parentSessionId": "s-p11", "parentStreamId": streamID, "sidechatId": "sc-stale"}},
	} {
		_, err = callProxyErr(p, tc.method, tc.params)
		assertDomainErrCode(t, err, proxysdk.DomainSessionStale)
	}

	_, err = callProxyErr(p, proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "never-existed", "streamId": "any",
	})
	assertDomainErrCode(t, err, proxysdk.DomainSessionNotFound)

	// Concurrent safety check under -race: parallel stale-stream probes.
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, cerr := callProxyErr(p, proxysdk.MethodSessionClose, map[string]any{
				"sessionId": "s-p11",
				"streamId":  fmt.Sprintf("stale-%d", i),
			})
			var domErr *proxysdk.DomainError
			if !errors.As(cerr, &domErr) || domErr.Code != proxysdk.DomainSessionStale {
				t.Errorf("concurrent stale close %d: expected SESSION_STALE, got %v", i, cerr)
			}
		}(i)
	}
	wg.Wait()
}
