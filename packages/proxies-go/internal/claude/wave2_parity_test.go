package claude

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestWave2_InitializeAdvertisesPlanAndDiff(t *testing.T) {
	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit:    func(string, any) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	resAny, err := dispatchSync(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "1.0.0"},
	})
	if err != nil {
		t.Fatalf("initialize failed: %v", err)
	}
	res := resAny.(proxysdk.InitializeResult)
	for _, capName := range []string{proxysdk.CapEventPlan, proxysdk.CapEventDiff, proxysdk.CapEventUsage, proxysdk.CapEventReasoning} {
		if res.Capabilities[capName] != 1 {
			t.Fatalf("expected capability %s=1, got %v", capName, res.Capabilities)
		}
	}
}

func TestWave2_PlanLiveAndReplayParityWithRedaction(t *testing.T) {
	const secretToken = "Bearer plan_secret_token_99887766"
	const secretKey = "sk-plansecret1234567890abcdef"

	var (
		mu    sync.Mutex
		plans []proxysdk.PlanUpdatedData
	)
	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit: func(method string, params any) {
			if method != proxysdk.NotifyPlanUpdated {
				return
			}
			tp, ok := params.(proxysdk.TurnNotificationParams)
			if !ok {
				return
			}
			if pd, ok := tp.Data.(proxysdk.PlanUpdatedData); ok {
				mu.Lock()
				plans = append(plans, pd)
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	s := &claudeSession{
		id:              "s-plan",
		nativeSessionID: "native-plan-1",
		streamID:        "stream-plan",
		activeTurn: &activeTurn{
			turnID:       "turn-1",
			sourceTurnID: "turn-1",
			toolOpen:     make(map[string]string),
			toolEdits:    make(map[string]claudePendingEdit),
			interactions: make(map[string]*pendingInteraction),
		},
	}

	todos := []any{
		map[string]any{"id": "t1", "content": "Inspect auth header " + secretToken, "status": "completed"},
		map[string]any{"id": "t2", "content": "Rotate key " + secretKey, "status": "in_progress"},
		map[string]any{"content": "Verify rollout", "status": "cancelled"},
	}
	p.onToolUse(s, "tu-todo-1", "TodoWrite", map[string]any{"todos": todos})
	p.orderedSink.WaitPublished(s.streamID)

	mu.Lock()
	gotLive := append([]proxysdk.PlanUpdatedData(nil), plans...)
	mu.Unlock()

	if len(gotLive) != 1 {
		t.Fatalf("expected 1 live plan.updated, got %d", len(gotLive))
	}
	livePlan := gotLive[0]
	if livePlan.PlanID != "claude:plan:native-plan-1" || len(livePlan.Steps) != 3 {
		t.Fatalf("unexpected live plan: %+v", livePlan)
	}
	if livePlan.Steps[0].Status != "completed" || livePlan.Steps[1].Status != "in_progress" || livePlan.Steps[2].Status != "failed" {
		t.Fatalf("unexpected normalized plan step statuses: %+v", livePlan.Steps)
	}
	liveJSON, _ := proxysdk.MarshalCompactJSON(livePlan)
	if strings.Contains(string(liveJSON), "plan_secret_token_99887766") || strings.Contains(string(liveJSON), secretKey) {
		t.Fatalf("secret leaked in live plan.updated: %s", string(liveJSON))
	}
	if !strings.Contains(string(liveJSON), proxysdk.RedactedPlaceholder) {
		t.Fatalf("expected redaction placeholder in live plan.updated: %s", string(liveJSON))
	}

	// Verify transcript replay projects the same plan consistently.
	fakeHome := t.TempDir()
	workDir := t.TempDir()
	getenv := func(k string) string {
		if k == "HOME" {
			return fakeHome
		}
		return ""
	}
	transcriptPath := sessionTranscriptPath("native-plan-1", workDir, getenv)
	if err := os.MkdirAll(filepath.Dir(transcriptPath), 0o700); err != nil {
		t.Fatal(err)
	}
	todoInputJSON, _ := json.Marshal(map[string]any{"todos": todos})
	lines := []string{
		`{"type":"user","uuid":"u1","timestamp":"2026-12-30T00:00:00Z","message":{"role":"user","content":"plan the work"}}`,
		`{"type":"assistant","uuid":"a1","timestamp":"2026-12-30T00:00:01Z","message":{"id":"m1","role":"assistant","content":[{"type":"tool_use","id":"tu-todo-1","name":"TodoWrite","input":` + string(todoInputJSON) + `}]}}`,
	}
	if err := os.WriteFile(transcriptPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, replayEvents := ReplayNativeSession("s-plan", "native-plan-1", workDir, getenv)
	var replayPlans []proxysdk.PlanUpdatedData
	for _, ev := range replayEvents {
		if ev.Method == proxysdk.NotifyPlanUpdated {
			if pd, ok := ev.Data.(proxysdk.PlanUpdatedData); ok {
				replayPlans = append(replayPlans, pd)
			}
		}
	}
	if len(replayPlans) != 1 {
		t.Fatalf("expected 1 replayed plan.updated, got %d", len(replayPlans))
	}
	replayJSON, _ := proxysdk.MarshalCompactJSON(replayPlans[0])
	if string(replayJSON) != string(liveJSON) {
		t.Fatalf("live vs replay plan mismatch:\n  live:   %s\n  replay: %s", string(liveJSON), string(replayJSON))
	}
}

func TestWave2_DiffLiveAndReplayWithRedactionAndErrorSuppression(t *testing.T) {
	const secretBearer = "Bearer diff_secret_bearer_44556677"
	const secretKey = "sk-diffsecret1234567890abcdef"

	var (
		mu    sync.Mutex
		diffs []proxysdk.DiffUpdatedData
	)
	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit: func(method string, params any) {
			if method != proxysdk.NotifyDiffUpdated {
				return
			}
			tp, ok := params.(proxysdk.TurnNotificationParams)
			if !ok {
				return
			}
			if dd, ok := tp.Data.(proxysdk.DiffUpdatedData); ok {
				mu.Lock()
				diffs = append(diffs, dd)
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	s := &claudeSession{
		id:              "s-diff",
		nativeSessionID: "native-diff-1",
		streamID:        "stream-diff",
		activeTurn: &activeTurn{
			turnID:       "turn-1",
			sourceTurnID: "turn-1",
			toolOpen:     make(map[string]string),
			toolEdits:    make(map[string]claudePendingEdit),
			interactions: make(map[string]*pendingInteraction),
		},
	}

	// 1. Edit with structuredPatch in tool_use_result.
	p.onToolUse(s, "call-edit-1", "Edit", map[string]any{
		"file_path":  "/work/app.go",
		"old_string": "token := old",
		"new_string": "token := " + secretBearer,
	})
	p.onToolResultWithMeta(s, "call-edit-1", "ok", false, map[string]any{
		"filePath": "/work/app.go",
		"type":     "update",
		"structuredPatch": []any{
			map[string]any{
				"oldStart": float64(10),
				"oldLines": float64(1),
				"newStart": float64(10),
				"newLines": float64(1),
				"lines":    []any{"-token := old", "+token := " + secretBearer},
			},
		},
	})

	// 2. Write without structuredPatch -> synthesized added diff.
	p.onToolUse(s, "call-write-1", "Write", map[string]any{
		"file_path": "/work/new.env",
		"content":   "API_KEY=" + secretKey + "\nMODE=prod\n",
	})
	p.onToolResultWithMeta(s, "call-write-1", "wrote file", false, nil)

	// 3. MultiEdit -> synthesized multi-hunk modified diff.
	p.onToolUse(s, "call-multi-1", "MultiEdit", map[string]any{
		"file_path": "/work/multi.go",
		"edits": []any{
			map[string]any{"old_string": "a := 1", "new_string": "a := 2"},
			map[string]any{"old_string": "b := 3", "new_string": "b := 4"},
		},
	})
	p.onToolResultWithMeta(s, "call-multi-1", "ok", false, nil)

	// 4. Failed Edit -> must NOT emit diff.updated.
	p.onToolUse(s, "call-edit-fail", "Edit", map[string]any{
		"file_path":  "/work/fail.go",
		"old_string": "missing",
		"new_string": "replacement",
	})
	p.onToolResultWithMeta(s, "call-edit-fail", "old_string not found", true, nil)

	p.orderedSink.WaitPublished(s.streamID)

	mu.Lock()
	gotDiffs := append([]proxysdk.DiffUpdatedData(nil), diffs...)
	mu.Unlock()

	if len(gotDiffs) != 3 {
		t.Fatalf("expected 3 diff.updated events (failed edit suppressed), got %d: %+v", len(gotDiffs), gotDiffs)
	}
	rawAll, _ := proxysdk.MarshalCompactJSON(gotDiffs)
	blob := string(rawAll)
	if strings.Contains(blob, "diff_secret_bearer_44556677") || strings.Contains(blob, secretKey) {
		t.Fatalf("secret leaked in Claude diff.updated: %s", blob)
	}
	if !strings.Contains(blob, proxysdk.RedactedPlaceholder) {
		t.Fatalf("expected redaction placeholder in Claude diff.updated: %s", blob)
	}
	if gotDiffs[0].Files[0].Status != "modified" || gotDiffs[0].Files[0].Path != "/work/app.go" {
		t.Fatalf("unexpected Edit diff files: %+v", gotDiffs[0].Files)
	}
	if gotDiffs[1].Files[0].Status != "added" || !strings.Contains(gotDiffs[1].Diff, "--- /dev/null") {
		t.Fatalf("unexpected Write diff: %+v", gotDiffs[1])
	}
	if gotDiffs[2].Files[0].Status != "modified" || !strings.Contains(gotDiffs[2].Diff, "+b := 4") {
		t.Fatalf("unexpected MultiEdit diff: %+v", gotDiffs[2])
	}

	// Verify transcript replay emits redacted diff.updated too.
	fakeHome := t.TempDir()
	workDir := t.TempDir()
	getenv := func(k string) string {
		if k == "HOME" {
			return fakeHome
		}
		return ""
	}
	transcriptPath := sessionTranscriptPath("native-diff-1", workDir, getenv)
	if err := os.MkdirAll(filepath.Dir(transcriptPath), 0o700); err != nil {
		t.Fatal(err)
	}
	lines := []string{
		`{"type":"user","uuid":"u1","timestamp":"2026-12-30T00:00:00Z","message":{"role":"user","content":"edit file"}}`,
		`{"type":"assistant","uuid":"a1","timestamp":"2026-12-30T00:00:01Z","message":{"id":"m1","role":"assistant","content":[{"type":"tool_use","id":"tu-e1","name":"Edit","input":{"file_path":"/work/app.go","old_string":"x","new_string":"` + secretBearer + `"}}]}}`,
		`{"type":"user","uuid":"u2","timestamp":"2026-12-30T00:00:02Z","toolUseResult":{"filePath":"/work/app.go","type":"update","structuredPatch":[{"oldStart":1,"oldLines":1,"newStart":1,"newLines":1,"lines":["-x","+` + secretBearer + `"]}]},"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu-e1","content":"ok","is_error":false}]}}`,
	}
	if err := os.WriteFile(transcriptPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, replayEvents := ReplayNativeSession("s-diff", "native-diff-1", workDir, getenv)
	var replayDiffs []proxysdk.DiffUpdatedData
	for _, ev := range replayEvents {
		if ev.Method == proxysdk.NotifyDiffUpdated {
			if dd, ok := ev.Data.(proxysdk.DiffUpdatedData); ok {
				replayDiffs = append(replayDiffs, dd)
			}
		}
	}
	if len(replayDiffs) != 1 {
		t.Fatalf("expected 1 replayed diff.updated, got %d", len(replayDiffs))
	}
	replayJSON, _ := proxysdk.MarshalCompactJSON(replayDiffs[0])
	if strings.Contains(string(replayJSON), "diff_secret_bearer_44556677") || !strings.Contains(string(replayJSON), proxysdk.RedactedPlaceholder) {
		t.Fatalf("replay diff secret redaction failed: %s", string(replayJSON))
	}
}

func TestWave2_ToolProgressAndSubagentStreamingAndHostOnly(t *testing.T) {
	if got := classifyClaudeStreamEvent(map[string]any{"type": "tool_progress"}); got != "handled" {
		t.Fatalf("expected tool_progress to be handled, got %q", got)
	}
	if got := classifyClaudeStreamEvent(map[string]any{"type": "system", "subtype": "task_progress"}); got != "handled" {
		t.Fatalf("expected system:task_progress to be handled, got %q", got)
	}
	if !ParseForwardSubagentTextFromHelp("Options:\n  --forward-subagent-text  Forward subagent text\n") {
		t.Fatal("expected ParseForwardSubagentTextFromHelp to detect flag")
	}
	if ParseForwardSubagentTextFromHelp("Options:\n  --verbose  Verbose\n") {
		t.Fatal("expected ParseForwardSubagentTextFromHelp false when absent")
	}

	stdArgs := BuildStreamArgs(StreamArgsSpec{
		ClaudeSessionID:     "sess-sub",
		ForwardSubagentText: true,
	})
	if !slices.Contains(stdArgs, "--forward-subagent-text") {
		t.Fatalf("expected --forward-subagent-text in standard args: %v", stdArgs)
	}
	hoArgs := BuildStreamArgs(StreamArgsSpec{
		HostOnly:            true,
		ClaudeSessionID:     "sess-ho",
		ForwardSubagentText: true,
	})
	if slices.Contains(hoArgs, "--forward-subagent-text") {
		t.Fatalf("host_only must NEVER include --forward-subagent-text: %v", hoArgs)
	}

	// Build a fake Claude script that emits tool_progress, task_progress, and subagent messages with parent_tool_use_id.
	const secretBearer = "Bearer progress_secret_token_11223344"
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "fake-claude-wave2.sh")
	initDump := filepath.Join(dir, "init-req.json")
	script := `#!/bin/sh
if [ "$1" = "--help" ]; then
  echo "  --forward-subagent-text  Forward subagent text and thinking blocks"
  echo "  --permission-mode <mode> (choices: \"default\", \"acceptEdits\", \"bypassPermissions\", \"plan\")"
  exit 0
fi
while IFS= read -r line; do
  case "$line" in
    *'"subtype":"initialize"'*)
      printf '%s\n' "$line" > "` + initDump + `"
      req_id=$(printf '%s' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
      printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s","response":{}}}\n' "$req_id"
      ;;
    *'"type":"user"'*)
      uuid=$(printf '%s' "$line" | sed -n 's/.*"uuid":"\([^"]*\)".*/\1/p')
      printf '{"type":"user","isReplay":true,"uuid":"%s","message":{"role":"user","content":"go"}}\n' "$uuid"
      printf '{"type":"system","subtype":"init","model":"claude-sonnet-4-6"}\n'
      printf '{"type":"assistant","message":{"id":"m1","content":[{"type":"tool_use","id":"tool-bash-1","name":"Bash","input":{"command":"pytest"}}]}}\n'
      printf '{"type":"tool_progress","tool_use_id":"tool-bash-1","tool_name":"Bash","elapsed_time_seconds":5,"description":"Running with ` + secretBearer + `"}\n'
      printf '{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tool-bash-1","content":"ok","is_error":false}]}}\n'
      printf '{"type":"system","subtype":"task_started","task_id":"task-1","tool_use_id":"tool-agent-1","description":"Explore repo","subagent_type":"Explore"}\n'
      printf '{"type":"system","subtype":"task_progress","task_id":"task-1","tool_use_id":"tool-agent-1","description":"Explore repo","last_tool_name":"Grep","summary":"Scanning with ` + secretBearer + `","usage":{"total_tokens":500,"tool_uses":2,"duration_ms":1200}}\n'
      printf '{"type":"stream_event","parent_tool_use_id":"tool-agent-1","event":{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"subagent secret ` + secretBearer + `"}}}\n'
      printf '{"type":"assistant","parent_tool_use_id":"tool-agent-1","message":{"id":"sub-m1","content":[{"type":"text","text":"Subagent inspected 4 files"}]}}\n'
      printf '{"type":"system","subtype":"task_notification","task_id":"task-1","tool_use_id":"tool-agent-1","status":"completed","summary":"Finished exploring"}\n'
      printf '{"type":"assistant","message":{"id":"m2","content":[{"type":"text","text":"Main reply only."}]}}\n'
      printf '{"type":"result","subtype":"success","result":"Main reply only."}\n'
      ;;
  esac
done
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	var (
		mu         sync.Mutex
		activities []proxysdk.ActivityUpdatedData
		deltas     []proxysdk.ContentDeltaData
		doneCh     = make(chan struct{}, 1)
	)
	wsDir := t.TempDir()
	p, err := NewProxy(ProxyOptions{
		BinaryPath: fakeBin,
		DataDir:    t.TempDir(),
		Emit: func(method string, params any) {
			tp, ok := params.(proxysdk.TurnNotificationParams)
			if !ok {
				return
			}
			mu.Lock()
			defer mu.Unlock()
			switch method {
			case proxysdk.NotifyActivityUpdated:
				if ad, ok := tp.Data.(proxysdk.ActivityUpdatedData); ok {
					activities = append(activities, ad)
				}
			case proxysdk.NotifyContentDelta:
				if cd, ok := tp.Data.(proxysdk.ContentDeltaData); ok {
					deltas = append(deltas, cd)
				}
			case proxysdk.NotifyTurnCompleted:
				select {
				case doneCh <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	initTestProxy(t, p)

	srAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-wave2-sub",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	sess := srAny.(proxysdk.SessionResult).Session

	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID,
		"streamId":  sess.StreamID,
		"turnId":    "turn-sub-1",
		"input":     []map[string]any{{"type": "text", "text": "go"}},
		"config":    map[string]any{},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-doneCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for turn completion")
	}
	p.orderedSink.WaitPublished(sess.StreamID)

	// Verify initialize control_request enabled forwardSubagentText + agentProgressSummaries.
	initBytes, err := os.ReadFile(initDump)
	if err != nil {
		t.Fatalf("missing init dump: %v", err)
	}
	if !strings.Contains(string(initBytes), `"forwardSubagentText":true`) || !strings.Contains(string(initBytes), `"agentProgressSummaries":true`) {
		t.Fatalf("expected forwardSubagentText and agentProgressSummaries in initialize request, got: %s", string(initBytes))
	}

	mu.Lock()
	gotActs := append([]proxysdk.ActivityUpdatedData(nil), activities...)
	gotDeltas := append([]proxysdk.ContentDeltaData(nil), deltas...)
	mu.Unlock()

	// Verify main text deltas did NOT receive subagent text.
	var mainText strings.Builder
	for _, d := range gotDeltas {
		if d.Kind == "text" {
			mainText.WriteString(d.Delta)
		}
	}
	if mainText.String() != "Main reply only." {
		t.Fatalf("subagent text leaked into main assistant stream: %q", mainText.String())
	}

	// Verify tool_progress and task_progress projected cleanly with redaction.
	rawActs, _ := proxysdk.MarshalCompactJSON(gotActs)
	actBlob := string(rawActs)
	if strings.Contains(actBlob, "progress_secret_token_11223344") {
		t.Fatalf("secret leaked in tool_progress or subagent activity: %s", actBlob)
	}
	sawToolProgress := false
	sawTaskProgress := false
	sawSubagentText := false
	for _, a := range gotActs {
		if a.Kind == "tool" && a.Status == "running" && strings.Contains(a.Summary, proxysdk.RedactedPlaceholder) {
			sawToolProgress = true
		}
		if a.Kind == "agent" && a.ActivityID == "task-1" && a.Status == "running" {
			if m, ok := a.Presentation.Data.(map[string]any); ok {
				if m["lastToolName"] == "Grep" {
					sawTaskProgress = true
				}
				if out, _ := m["output"].(string); strings.Contains(out, "Subagent inspected 4 files") {
					sawSubagentText = true
				}
			}
		}
	}
	if !sawToolProgress {
		t.Fatalf("expected redacted tool_progress update, got: %s", actBlob)
	}
	if !sawTaskProgress {
		t.Fatalf("expected task_progress update with lastToolName=Grep, got: %s", actBlob)
	}
	if !sawSubagentText {
		t.Fatalf("expected forwarded subagent assistant text on agent activity, got: %s", actBlob)
	}
}

func TestWave2_SessionApprovalUpdatedPermissions(t *testing.T) {
	dir := t.TempDir()
	fakeBin := filepath.Join(dir, "fake-claude-perm.sh")
	respDump := filepath.Join(dir, "perm-responses.jsonl")
	script := `#!/bin/sh
if [ "$1" = "--help" ]; then
  echo "  --permission-mode <mode> (choices: \"default\", \"acceptEdits\", \"bypassPermissions\", \"plan\")"
  exit 0
fi
while IFS= read -r line; do
  case "$line" in
    *'"subtype":"initialize"'*)
      req_id=$(printf '%s' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
      printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s","response":{}}}\n' "$req_id"
      ;;
    *'"type":"user"'*)
      uuid=$(printf '%s' "$line" | sed -n 's/.*"uuid":"\([^"]*\)".*/\1/p')
      printf '{"type":"user","isReplay":true,"uuid":"%s","message":{"role":"user","content":"run"}}\n' "$uuid"
      printf '{"type":"system","subtype":"init","model":"claude-sonnet-4-6"}\n'
      printf '{"type":"control_request","request_id":"req-suggested","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"git status"},"description":"Run git status","permission_suggestions":[{"type":"addRules","rules":[{"toolName":"Bash","ruleContent":"git status"}],"behavior":"allow","destination":"localSettings"}]}}\n'
      ;;
    *'"request_id":"req-suggested"'*)
      printf '%s\n' "$line" >> "` + respDump + `"
      printf '{"type":"control_request","request_id":"req-fallback","request":{"subtype":"can_use_tool","tool_name":"WebFetch","input":{"url":"https://example.com"},"description":"Fetch page"}}\n'
      ;;
    *'"request_id":"req-fallback"'*)
      printf '%s\n' "$line" >> "` + respDump + `"
      printf '{"type":"control_request","request_id":"req-managed","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"ls"},"description":"Run ls","allow_managed_permission_rules_only":true}}\n'
      ;;
    *'"request_id":"req-managed"'*)
      printf '%s\n' "$line" >> "` + respDump + `"
      printf '{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"All approved."}]}}\n'
      printf '{"type":"result","subtype":"success","result":"All approved."}\n'
      ;;
  esac
done
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	reqCh := make(chan proxysdk.InteractionRequestedData, 8)
	doneCh := make(chan struct{}, 1)
	wsDir := t.TempDir()
	p, err := NewProxy(ProxyOptions{
		BinaryPath: fakeBin,
		DataDir:    t.TempDir(),
		Emit: func(method string, params any) {
			tp, ok := params.(proxysdk.TurnNotificationParams)
			if !ok {
				return
			}
			switch method {
			case proxysdk.NotifyInteractionRequested:
				if rd, ok := tp.Data.(proxysdk.InteractionRequestedData); ok {
					reqCh <- rd
				}
			case proxysdk.NotifyTurnCompleted:
				select {
				case doneCh <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	initTestProxy(t, p)

	srAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-perm-w2",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	sess := srAny.(proxysdk.SessionResult).Session

	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID,
		"streamId":  sess.StreamID,
		"turnId":    "turn-perm-1",
		"input":     []map[string]any{{"type": "text", "text": "run"}},
		"config":    map[string]any{},
	}); err != nil {
		t.Fatal(err)
	}

	hasAction := func(actions []proxysdk.InteractionAction, id string) bool {
		for _, a := range actions {
			if a.ID == id {
				return true
			}
		}
		return false
	}

	// 1. Permission with suggestions -> allow_session advertised & sent.
	req1 := <-reqCh
	if !hasAction(req1.Actions, "allow_session") || !hasAction(req1.Actions, "allow_once") {
		t.Fatalf("expected allow_session and allow_once actions, got %+v", req1.Actions)
	}
	if _, err := dispatchSync(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId":     sess.ID,
		"streamId":      sess.StreamID,
		"turnId":        "turn-perm-1",
		"responseId":    "resp-1",
		"interactionId": req1.InteractionID,
		"actionId":      "allow_session",
		"values":        map[string]any{},
	}); err != nil {
		t.Fatalf("allow_session respond 1 failed: %v", err)
	}

	// 2. Permission without suggestions -> synthesized session rule.
	req2 := <-reqCh
	if !hasAction(req2.Actions, "allow_session") {
		t.Fatalf("expected allow_session action for req2, got %+v", req2.Actions)
	}
	if _, err := dispatchSync(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId":     sess.ID,
		"streamId":      sess.StreamID,
		"turnId":        "turn-perm-1",
		"responseId":    "resp-2",
		"interactionId": req2.InteractionID,
		"actionId":      "allow_session",
		"values":        map[string]any{},
	}); err != nil {
		t.Fatalf("allow_session respond 2 failed: %v", err)
	}

	// 3. Managed rules only -> allow_session must NOT be advertised; respond with allow_once.
	req3 := <-reqCh
	if hasAction(req3.Actions, "allow_session") {
		t.Fatalf("allow_managed_permission_rules_only must omit allow_session, got %+v", req3.Actions)
	}
	if _, err := dispatchSync(t, p, proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId":     sess.ID,
		"streamId":      sess.StreamID,
		"turnId":        "turn-perm-1",
		"responseId":    "resp-3",
		"interactionId": req3.InteractionID,
		"actionId":      "allow_once",
		"values":        map[string]any{},
	}); err != nil {
		t.Fatalf("allow_once respond 3 failed: %v", err)
	}

	select {
	case <-doneCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for permission turn completion")
	}

	rawDump, err := os.ReadFile(respDump)
	if err != nil {
		t.Fatalf("read respDump: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(rawDump)), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 control_response lines, got %d: %s", len(lines), string(rawDump))
	}

	var r1, r2, r3 map[string]any
	_ = json.Unmarshal([]byte(lines[0]), &r1)
	_ = json.Unmarshal([]byte(lines[1]), &r2)
	_ = json.Unmarshal([]byte(lines[2]), &r3)

	resp1 := r1["response"].(map[string]any)["response"].(map[string]any)
	up1, ok := resp1["updatedPermissions"].([]any)
	if !ok || len(up1) != 1 || up1[0].(map[string]any)["destination"] != "session" {
		t.Fatalf("expected session-scoped updatedPermissions from suggestions, got %+v", resp1)
	}
	resp2 := r2["response"].(map[string]any)["response"].(map[string]any)
	up2, ok := resp2["updatedPermissions"].([]any)
	if !ok || len(up2) != 1 || up2[0].(map[string]any)["type"] != "addRules" || up2[0].(map[string]any)["destination"] != "session" {
		t.Fatalf("expected synthesized session addRules updatedPermissions, got %+v", resp2)
	}
	rules2 := up2[0].(map[string]any)["rules"].([]any)
	if rules2[0].(map[string]any)["toolName"] != "WebFetch" {
		t.Fatalf("expected WebFetch tool rule, got %+v", rules2)
	}
	resp3 := r3["response"].(map[string]any)["response"].(map[string]any)
	if _, exists := resp3["updatedPermissions"]; exists {
		t.Fatalf("allow_once must not include updatedPermissions, got %+v", resp3)
	}
}

func TestWave2_MultimodalLocalImageAndLocalFileAndAddDir(t *testing.T) {
	wsDir := t.TempDir()
	imgDir := t.TempDir()
	pdfDir := t.TempDir()
	txtDir := t.TempDir()

	// Valid minimal PNG header + bytes.
	pngBytes := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x02\x00\x00\x00\x90wS\xde")
	pngPath := filepath.Join(imgDir, "shot.png")
	if err := os.WriteFile(pngPath, pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Valid minimal PDF header + bytes.
	pdfBytes := []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\n%%EOF\n")
	pdfPath := filepath.Join(pdfDir, "spec.pdf")
	if err := os.WriteFile(pdfPath, pdfBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	// Plain text file (should fall back to text attachment reference).
	txtPath := filepath.Join(txtDir, "notes.txt")
	if err := os.WriteFile(txtPath, []byte("hello plain text"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Invalid MIME image (plain text disguised as .png -> must fall back cleanly).
	badImgPath := filepath.Join(imgDir, "fake.png")
	if err := os.WriteFile(badImgPath, []byte("not really a png"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Oversized image (> 5 MiB -> must fall back cleanly).
	bigImgPath := filepath.Join(imgDir, "huge.png")
	bigBuf := make([]byte, maxClaudeImageBytes+16)
	copy(bigBuf, pngBytes)
	if err := os.WriteFile(bigImgPath, bigBuf, 0o600); err != nil {
		t.Fatal(err)
	}

	items := []proxysdk.InputItem{
		{Type: "text", Text: "Analyze these attachments"},
		{Type: "localImage", Path: pngPath},
		{Type: "localFile", Path: pdfPath, Name: "Design Spec.pdf"},
		{Type: "localFile", Path: txtPath},
		{Type: "localImage", Path: badImgPath},
		{Type: "localImage", Path: bigImgPath},
	}

	built, err := buildClaudePrompt(items, wsDir)
	if err != nil {
		t.Fatalf("buildClaudePrompt failed: %v", err)
	}
	if !built.HasMultimodal {
		t.Fatal("expected HasMultimodal=true")
	}
	blocks, ok := built.WireContent.([]any)
	if !ok || len(blocks) != 6 {
		t.Fatalf("expected 6 content blocks, got %T len=%d", built.WireContent, len(blocks))
	}
	// Block 0: user text
	if blocks[0].(map[string]any)["type"] != "text" || blocks[0].(map[string]any)["text"] != "Analyze these attachments" {
		t.Fatalf("unexpected text block: %+v", blocks[0])
	}
	// Block 1: native image block
	imgBlock := blocks[1].(map[string]any)
	imgSrc := imgBlock["source"].(map[string]any)
	if imgBlock["type"] != "image" || imgSrc["type"] != "base64" || imgSrc["media_type"] != "image/png" || imgSrc["data"] != base64.StdEncoding.EncodeToString(pngBytes) {
		t.Fatalf("unexpected image block: %+v", imgBlock)
	}
	// Block 2: native PDF document block
	docBlock := blocks[2].(map[string]any)
	docSrc := docBlock["source"].(map[string]any)
	if docBlock["type"] != "document" || docBlock["title"] != "Design Spec.pdf" || docSrc["type"] != "base64" || docSrc["media_type"] != "application/pdf" || docSrc["data"] != base64.StdEncoding.EncodeToString(pdfBytes) {
		t.Fatalf("unexpected document block: %+v", docBlock)
	}
	// Block 3, 4, 5: clean text fallbacks for plain text, spoofed image, and oversized image.
	for _, idx := range []int{3, 4, 5} {
		b := blocks[idx].(map[string]any)
		if b["type"] != "text" || !strings.HasPrefix(b["text"].(string), "[Attached ") {
			t.Fatalf("expected fallback text block at index %d, got %+v", idx, b)
		}
	}

	// Text-only input must remain a plain string for wire backward compatibility.
	textOnly, err := buildClaudePrompt([]proxysdk.InputItem{{Type: "text", Text: "just text"}}, wsDir)
	if err != nil {
		t.Fatal(err)
	}
	if textOnly.HasMultimodal {
		t.Fatal("expected text-only prompt HasMultimodal=false")
	}
	if s, ok := textOnly.WireContent.(string); !ok || s != "just text" {
		t.Fatalf("expected string wire content for text-only turn, got %T %v", textOnly.WireContent, textOnly.WireContent)
	}

	// Verify extraDirectories grants --add-dir for BOTH localImage and localFile parent directories.
	dirs := extraDirectories(wsDir, []string{wsDir}, []proxysdk.InputItem{
		{Type: "localImage", Path: pngPath},
		{Type: "localFile", Path: pdfPath},
	})
	if !slices.Contains(dirs, filepath.Clean(imgDir)) || !slices.Contains(dirs, filepath.Clean(pdfDir)) {
		t.Fatalf("expected extraDirectories to contain both localImage and localFile dirs, got %v", dirs)
	}

	// End-to-end check: verify the JSON user frame written to Claude stdin carries native multimodal blocks and --add-dir includes imgDir.
	binDir := t.TempDir()
	fakeBin := filepath.Join(binDir, "fake-claude-mm.sh")
	argsDump := filepath.Join(binDir, "args.txt")
	userDump := filepath.Join(binDir, "user-frame.json")
	script := `#!/bin/sh
if [ "$1" = "--help" ]; then
  echo "  --permission-mode <mode> (choices: \"default\", \"acceptEdits\")"
  exit 0
fi
printf '%s\n' "$@" > "` + argsDump + `"
while IFS= read -r line; do
  case "$line" in
    *'"subtype":"initialize"'*)
      req_id=$(printf '%s' "$line" | sed -n 's/.*"request_id":"\([^"]*\)".*/\1/p')
      printf '{"type":"control_response","response":{"subtype":"success","request_id":"%s","response":{}}}\n' "$req_id"
      ;;
    *'"type":"user"'*)
      printf '%s\n' "$line" > "` + userDump + `"
      uuid=$(printf '%s' "$line" | sed -n 's/.*"uuid":"\([^"]*\)".*/\1/p')
      printf '{"type":"user","isReplay":true,"uuid":"%s","message":{"role":"user","content":"ok"}}\n' "$uuid"
      printf '{"type":"assistant","message":{"id":"m1","content":[{"type":"text","text":"Seen image and PDF."}]}}\n'
      printf '{"type":"result","subtype":"success","result":"Seen image and PDF."}\n'
      ;;
  esac
done
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}

	doneCh := make(chan struct{}, 1)
	p, err := NewProxy(ProxyOptions{
		BinaryPath: fakeBin,
		DataDir:    t.TempDir(),
		Emit: func(method string, _ any) {
			if method == proxysdk.NotifyTurnCompleted {
				select {
				case doneCh <- struct{}{}:
				default:
				}
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	initTestProxy(t, p)

	srAny, err := dispatchSync(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-mm",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	})
	if err != nil {
		t.Fatal(err)
	}
	sess := srAny.(proxysdk.SessionResult).Session

	if _, err := dispatchSync(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.ID,
		"streamId":  sess.StreamID,
		"turnId":    "turn-mm-1",
		"input": []map[string]any{
			{"type": "text", "text": "Inspect both"},
			{"type": "localImage", "path": pngPath},
			{"type": "localFile", "path": pdfPath},
		},
		"config": map[string]any{},
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-doneCh:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for multimodal turn")
	}

	argsBytes, err := os.ReadFile(argsDump)
	if err != nil {
		t.Fatalf("read args dump: %v", err)
	}
	if !strings.Contains(string(argsBytes), filepath.Clean(imgDir)) || !strings.Contains(string(argsBytes), filepath.Clean(pdfDir)) {
		t.Fatalf("expected --add-dir to include both imgDir and pdfDir, got:\n%s", string(argsBytes))
	}

	userBytes, err := os.ReadFile(userDump)
	if err != nil {
		t.Fatalf("read user frame dump: %v", err)
	}
	var userFrame map[string]any
	if err := json.Unmarshal(userBytes, &userFrame); err != nil {
		t.Fatalf("invalid user frame json: %v", err)
	}
	msg := userFrame["message"].(map[string]any)
	wireBlocks, ok := msg["content"].([]any)
	if !ok || len(wireBlocks) != 3 {
		t.Fatalf("expected 3 multimodal content blocks on stdin, got %+v", msg["content"])
	}
	if wireBlocks[1].(map[string]any)["type"] != "image" || wireBlocks[2].(map[string]any)["type"] != "document" {
		t.Fatalf("expected native image and document blocks on stdin, got %+v", wireBlocks)
	}
}
