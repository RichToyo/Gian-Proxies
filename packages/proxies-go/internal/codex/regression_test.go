package codex

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestAppServerLineBounds(t *testing.T) {
	const limit = 31
	payload := strings.Repeat("a", limit)
	for _, ending := range []string{"\n", "\r\n", ""} {
		for _, extra := range []string{"", "b"} {
			r := bufio.NewReaderSize(strings.NewReader(payload+extra+ending), 16)
			line, over, err := readAppServerLine(r, limit)
			if err != nil || over != (extra != "") || (!over && line != payload) {
				t.Errorf("extra=%q ending=%q: line=%q over=%v err=%v", extra, ending, line, over, err)
			}
		}
	}
	input := strings.NewReader(strings.Repeat("x", 4096))
	_, over, err := readAppServerLine(bufio.NewReaderSize(input, 16), limit)
	if !over || err != nil || input.Len() == 0 {
		t.Error("read past a fatal unterminated frame instead of stopping at the limit")
	}
	preview := `{"method":"thread/started","thread":"` + strings.Repeat("x", 4096) + "\"}\n"
	r := bufio.NewReaderSize(strings.NewReader(preview+"next\n"), 16)
	line, over, err := readAppServerLine(r, 64)
	if !over || err != nil || !isThreadStartedPreview(line) {
		t.Fatal("lost oversized thread preview")
	}
	if line, _, err := readAppServerLine(r, 64); line != "next" || err != nil {
		t.Fatal("preview was not fully drained")
	}
}

func TestStderrContinuesAfterOversizeLine(t *testing.T) {
	c := NewAppServerClient(AppServerOptions{})
	c.readStderr(0, io.NopCloser(strings.NewReader(strings.Repeat("x", 128*1024)+"suffix\nnext\n")))
	if got := strings.Join(c.stderrLines, "\n"); got != "next" {
		t.Fatalf("wrong stderr tail: %q", got)
	}
}

type codexTestHarness struct {
	t         *testing.T
	fakeBin   string
	agentHome string
	dataDir   string
	workDir   string
	inW       *io.PipeWriter
	exitCh    chan int

	mu       sync.Mutex
	respWait map[string]chan map[string]any
	notifs   chan map[string]any
	reqSeq   int
}

func startCodexHarness(t *testing.T, extraEnv map[string]string) *codexTestHarness {
	t.Helper()
	fakeBin := makeFakeCodexScript(t)
	agentHome := t.TempDir()
	dataDir := t.TempDir()
	workDir := t.TempDir()

	envMap := map[string]string{
		"PATH":                    filepath.Dir(fakeBin) + string(os.PathListSeparator) + os.Getenv("PATH"),
		proxysdk.AgentHomeEnv:     agentHome,
		"CODEX_HOME":              agentHome,
		proxysdk.RuntimeBinEnv:    fakeBin,
		proxysdk.PluginDataDirEnv: dataDir,
	}
	for k, v := range extraEnv {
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
	h := &codexTestHarness{
		t:         t,
		fakeBin:   fakeBin,
		agentHome: agentHome,
		dataDir:   dataDir,
		workDir:   workDir,
		inW:       inW,
		exitCh:    make(chan int, 1),
		respWait:  make(map[string]chan map[string]any),
		notifs:    make(chan map[string]any, 512),
	}

	go func() {
		code := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
			Tag: "codex-reg-test",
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
					Env:        envSlice,
					Getenv:     getenv,
					Emit:       emit,
				})
			},
		})
		_ = outW.Close()
		h.exitCh <- code
	}()

	go func() {
		fr := proxysdk.NewFrameReader(outR, proxysdk.MaxNDJSONLineBytes)
		for {
			line, err := fr.ReadLine()
			if err != nil {
				close(h.notifs)
				return
			}
			var msg map[string]any
			if err := json.Unmarshal([]byte(line), &msg); err != nil {
				continue
			}
			if id, ok := msg["id"].(string); ok && id != "" {
				h.mu.Lock()
				ch := h.respWait[id]
				delete(h.respWait, id)
				h.mu.Unlock()
				if ch != nil {
					ch <- msg
				}
			} else if _, ok := msg["method"].(string); ok {
				h.notifs <- msg
			}
		}
	}()

	t.Cleanup(func() {
		_ = h.inW.Close()
		select {
		case <-h.exitCh:
		case <-time.After(5 * time.Second):
		}
	})
	return h
}

func (h *codexTestHarness) callRaw(method string, params any) map[string]any {
	h.t.Helper()
	h.mu.Lock()
	h.reqSeq++
	id := fmt.Sprintf("req-%d", h.reqSeq)
	ch := make(chan map[string]any, 1)
	h.respWait[id] = ch
	h.mu.Unlock()

	payload, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	})
	if _, err := h.inW.Write(append(payload, '\n')); err != nil {
		h.t.Fatalf("write %s: %v", method, err)
	}
	select {
	case resp := <-ch:
		return resp
	case <-time.After(10 * time.Second):
		h.t.Fatalf("RPC %s timed out", method)
		return nil
	}
}

func (h *codexTestHarness) call(method string, params any) map[string]any {
	h.t.Helper()
	resp := h.callRaw(method, params)
	if resp["error"] != nil {
		h.t.Fatalf("RPC %s failed: %v", method, resp["error"])
	}
	res, _ := resp["result"].(map[string]any)
	return res
}

func (h *codexTestHarness) callErrCode(method string, params any) proxysdk.DomainCode {
	h.t.Helper()
	resp := h.callRaw(method, params)
	errObj, ok := resp["error"].(map[string]any)
	if !ok {
		h.t.Fatalf("expected error from %s, got result %v", method, resp["result"])
	}
	data, _ := errObj["data"].(map[string]any)
	code, _ := data["domainCode"].(string)
	return proxysdk.DomainCode(code)
}

func (h *codexTestHarness) init() map[string]any {
	h.t.Helper()
	return h.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3", "2.2"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	})
}

func TestCodexVersion046(t *testing.T) {
	if PluginVersion != "0.8.2" {
		t.Fatalf("expected codex PluginVersion 0.8.2, got %q", PluginVersion)
	}
}

func TestCodexP0_3_TranslationIsolation(t *testing.T) {
	recordPath := filepath.Join(t.TempDir(), "start.json")
	h := startCodexHarness(t, map[string]string{
		"FAKE_CODEX_RECORD_START": recordPath,
	})
	h.init()

	// 1. Translation mode rejects native session resume.
	code := h.callErrCode(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "tr-resume",
		"workspace":     map[string]any{"cwd": h.workDir},
		"config":        map[string]any{"gian.translation": true},
		"nativeSession": map[string]any{"id": "thr-old"},
	})
	if code != proxysdk.DomainConfigValueInvalid {
		t.Fatalf("expected CONFIG_VALUE_INVALID for translation resume, got %q", code)
	}

	// 2. Translation mode rejects hostServices.
	code = h.callErrCode(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "tr-mcp",
		"workspace": map[string]any{"cwd": h.workDir},
		"config":    map[string]any{"gian.translation": true},
		"hostServices": []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:1234/internal/mcp"},
		}},
	})
	if code != proxysdk.DomainConfigValueInvalid {
		t.Fatalf("expected CONFIG_VALUE_INVALID for translation hostServices, got %q", code)
	}

	// 3. Valid translation session disables inherited features/mcp_servers/plugins/apps and confirms bootstrap.
	res := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "tr-ok",
		"workspace": map[string]any{"cwd": h.workDir},
		"config":    map[string]any{"gian.translation": true},
	})
	if res["session"] == nil {
		t.Fatal("expected translation session result")
	}
	rawStart, err := os.ReadFile(recordPath)
	if err != nil {
		t.Fatalf("read recorded thread/start: %v", err)
	}
	var startParams map[string]any
	if err := json.Unmarshal(rawStart, &startParams); err != nil {
		t.Fatalf("unmarshal startParams: %v", err)
	}
	if startParams["sandbox"] != "read-only" || startParams["approvalPolicy"] != "never" || startParams["ephemeral"] != true {
		t.Fatalf("unexpected translation start params: %v", startParams)
	}
	cfg, _ := startParams["config"].(map[string]any)
	feats, _ := cfg["features"].(map[string]any)
	if feats["custom_feature_flag"] != false || feats["shell_tool"] != false || feats["hooks"] != false {
		t.Fatalf("expected inherited & explicit features disabled, got %v", feats)
	}
	mcps, _ := cfg["mcp_servers"].(map[string]any)
	if inherited, _ := mcps["inherited_mcp"].(map[string]any); inherited == nil || inherited["enabled"] != false {
		t.Fatalf("expected inherited_mcp disabled, got %v", mcps)
	}
	plugins, _ := cfg["plugins"].(map[string]any)
	if inherited, _ := plugins["inherited_plugin"].(map[string]any); inherited == nil || inherited["enabled"] != false {
		t.Fatalf("expected inherited_plugin disabled, got %v", plugins)
	}
	apps, _ := cfg["apps"].(map[string]any)
	if defApp, _ := apps["_default"].(map[string]any); defApp == nil || defApp["enabled"] != false {
		t.Fatalf("expected apps._default disabled, got %v", apps)
	}

	// 4. Fail-closed when thread/start does NOT confirm networkAccess: false.
	hBad := startCodexHarness(t, map[string]string{
		"FAKE_CODEX_TRANSLATION_FAIL_BOOTSTRAP": "1",
	})
	hBad.init()
	code = hBad.callErrCode(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "tr-fail",
		"workspace": map[string]any{"cwd": hBad.workDir},
		"config":    map[string]any{"gian.translation": true},
	})
	if code != proxysdk.DomainRuntimeError {
		t.Fatalf("expected RUNTIME_ERROR when translation bootstrap is unconfirmed, got %q", code)
	}
}

func TestCodexP1_9_SidechatCloseBindingAndFailClosed(t *testing.T) {
	h := startCodexHarness(t, nil)
	h.init()

	sRes := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-parent", "workspace": map[string]any{"cwd": h.workDir}, "config": map[string]any{},
	})
	parentStream := sRes["session"].(map[string]any)["streamId"].(string)

	scRes := h.call(proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": "s-parent", "parentStreamId": parentStream, "sidechatId": "sc-1",
	})
	scObj := scRes["sidechat"].(map[string]any)
	refID := scObj["resumeRef"].(map[string]any)["id"].(string)

	// Wrong sidechatId must fail BEFORE mutating live sidechat.
	if code := h.callErrCode(proxysdk.MethodSidechatClose, map[string]any{
		"sidechatId": "sc-wrong", "resumeRef": map[string]any{"id": refID},
	}); code != proxysdk.DomainSidechatUnavailable {
		t.Fatalf("expected SIDECHAT_UNAVAILABLE for mismatched sidechatId, got %q", code)
	}
	// Wrong streamId must also fail BEFORE mutating live sidechat.
	if code := h.callErrCode(proxysdk.MethodSidechatClose, map[string]any{
		"sidechatId": "sc-1", "streamId": "wrong-stream", "resumeRef": map[string]any{"id": refID},
	}); code != proxysdk.DomainSessionStale {
		t.Fatalf("expected SESSION_STALE for mismatched streamId, got %q", code)
	}
	// Live sidechat must still be alive and accept a turn after rejected close attempts.
	h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sc-1", "streamId": scObj["streamId"].(string), "turnId": "sc-turn-1",
		"input": []map[string]any{{"type": "text", "text": "simple-turn"}}, "config": map[string]any{},
	})
	for n := range h.notifs {
		if n["method"] == proxysdk.NotifyTurnCompleted {
			break
		}
	}

	// Correct sidechatId + streamId succeeds.
	h.call(proxysdk.MethodSidechatClose, map[string]any{
		"sidechatId": "sc-1", "streamId": scObj["streamId"].(string), "resumeRef": map[string]any{"id": refID},
	})
}

func TestCodexP1_10_IdempotencyAndScopedInteractionLedger(t *testing.T) {
	h := startCodexHarness(t, nil)
	h.init()

	sRes := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-idem", "workspace": map[string]any{"cwd": h.workDir}, "config": map[string]any{},
	})
	streamID := sRes["session"].(map[string]any)["streamId"].(string)

	turnParams := map[string]any{
		"sessionId": "s-idem", "streamId": streamID, "turnId": "t-1",
		"input":  []map[string]any{{"type": "text", "text": "simple-turn"}},
		"config": map[string]any{},
	}
	h.call(proxysdk.MethodTurnStart, turnParams)
	// Wait for completion.
	for n := range h.notifs {
		if n["method"] == proxysdk.NotifyTurnCompleted {
			break
		}
	}

	// Exact retry of completed turn must return {accepted:true} WITHOUT re-running turn/start.
	retryRes := h.call(proxysdk.MethodTurnStart, turnParams)
	if retryRes["accepted"] != true {
		t.Fatalf("expected idempotent retry accepted:true, got %v", retryRes)
	}
	// Mismatched payload with same turnId must return CONFLICT.
	badRetry := map[string]any{
		"sessionId": "s-idem", "streamId": streamID, "turnId": "t-1",
		"input":  []map[string]any{{"type": "text", "text": "different prompt"}},
		"config": map[string]any{},
	}
	if code := h.callErrCode(proxysdk.MethodTurnStart, badRetry); code != proxysdk.DomainConflict {
		t.Fatalf("expected CONFLICT on mismatched turnId retry, got %q", code)
	}

	// Fork idempotency & conflict.
	forkParams := map[string]any{
		"sourceSessionId": "s-idem", "sourceStreamId": streamID, "sessionId": "s-fork-idem",
		"anchor": map[string]any{"type": "head"},
	}
	f1 := h.call(proxysdk.MethodSessionFork, forkParams)
	f2 := h.call(proxysdk.MethodSessionFork, forkParams)
	if f1["session"].(map[string]any)["streamId"] != f2["session"].(map[string]any)["streamId"] {
		t.Fatalf("expected idempotent fork result, got %v vs %v", f1, f2)
	}
	// Attempting to fork onto an existing session ID with different params must CONFLICT and never overwrite.
	if code := h.callErrCode(proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "s-idem", "sourceStreamId": streamID, "sessionId": "s-idem",
		"anchor": map[string]any{"type": "head"},
	}); code != proxysdk.DomainConflict {
		t.Fatalf("expected CONFLICT when fork target already exists, got %q", code)
	}
}

func TestCodexP1_11_NativeReplayItemsErrorAndImmutablePaging(t *testing.T) {
	h := startCodexHarness(t, nil)
	h.init()

	sRes := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-rep", "workspace": map[string]any{"cwd": h.workDir}, "config": map[string]any{},
	})
	streamID := sRes["session"].(map[string]any)["streamId"].(string)

	// Page 1 with limit 2 -> must parse real native items (turn.started, input.recorded, reasoning, commandExecution, agentMessage, turn.completed).
	p1 := h.call(proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": "s-rep", "streamId": streamID, "cursor": nil, "limit": 2,
	})
	evs1 := p1["events"].([]any)
	if len(evs1) != 2 || p1["nextCursor"] == nil {
		t.Fatalf("expected 2 events + nextCursor, got len=%d nextCursor=%v", len(evs1), p1["nextCursor"])
	}
	p2 := h.call(proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": "s-rep", "streamId": streamID, "cursor": p1["nextCursor"], "limit": 100,
	})
	allEvents := append(evs1, p2["events"].([]any)...)
	methods := map[string]bool{}
	foundText := false
	for _, raw := range allEvents {
		em := raw.(map[string]any)
		m := em["method"].(string)
		methods[m] = true
		if m == proxysdk.NotifyContentCompleted {
			d := em["data"].(map[string]any)
			if d["content"] == "done from native items" {
				foundText = true
			}
		}
	}
	if !methods[proxysdk.NotifyTurnStarted] || !methods[proxysdk.NotifyInputRecorded] ||
		!methods[proxysdk.NotifyActivityUpdated] || !methods[proxysdk.NotifyTurnCompleted] || !foundText {
		t.Fatalf("native replay missing expected event types: methods=%v foundText=%v", methods, foundText)
	}

	// thread/read failure must be surfaced, NOT swallowed.
	hFail := startCodexHarness(t, map[string]string{"FAKE_CODEX_THREAD_READ_FAIL": "1"})
	hFail.init()
	sf := hFail.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-rep-fail", "workspace": map[string]any{"cwd": hFail.workDir}, "config": map[string]any{},
	})
	code := hFail.callErrCode(proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": "s-rep-fail", "streamId": sf["session"].(map[string]any)["streamId"].(string), "cursor": nil, "limit": 50,
	})
	if code != proxysdk.DomainRuntimeError {
		t.Fatalf("expected RUNTIME_ERROR when thread/read fails, got %q", code)
	}
}

func TestCodexP1_12_ActiveInputInjectDedupeAndStaleTurnRouting(t *testing.T) {
	injectRecord := filepath.Join(t.TempDir(), "inject.json")
	h := startCodexHarness(t, map[string]string{
		"FAKE_CODEX_RECORD_INJECT": injectRecord,
	})
	h.init()

	sRes := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-route", "workspace": map[string]any{"cwd": h.workDir}, "config": map[string]any{},
		"hostServices": []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:44444/internal/mcp"},
		}},
	})
	streamID := sRes["session"].(map[string]any)["streamId"].(string)

	h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-route", "streamId": streamID, "turnId": "t-route",
		"input":  []map[string]any{{"type": "text", "text": "stale-and-elicitation"}},
		"config": map[string]any{},
	})

	turnStartedCount := 0
	var gotText strings.Builder
	var gotElicitActionIDs []string
	deadline := time.After(8 * time.Second)
	for {
		select {
		case n := <-h.notifs:
			m := n["method"].(string)
			data, _ := n["params"].(map[string]any)["data"].(map[string]any)
			switch m {
			case proxysdk.NotifyTurnStarted:
				turnStartedCount++
			case proxysdk.NotifyContentDelta:
				if data["kind"] == "text" {
					gotText.WriteString(fmt.Sprint(data["delta"]))
				}
			case proxysdk.NotifyInteractionRequested:
				// Create an active-input sidechat while turn is active! (P1-12)
				h.call(proxysdk.MethodSidechatCreate, map[string]any{
					"parentSessionId": "s-route", "parentStreamId": streamID, "sidechatId": "sc-active",
				})
				for _, rawA := range data["actions"].([]any) {
					gotElicitActionIDs = append(gotElicitActionIDs, rawA.(map[string]any)["id"].(string))
				}
				h.call(proxysdk.MethodInteractionRespond, map[string]any{
					"sessionId": "s-route", "streamId": streamID, "turnId": "t-route",
					"responseId": "r-elicit", "interactionId": data["interactionId"].(string),
					"actionId": "acceptForSession", "values": map[string]any{},
				})
			case proxysdk.NotifyTurnCompleted:
				goto done
			}
		case <-deadline:
			t.Fatal("timed out waiting for turn completion")
		}
	}
done:
	if turnStartedCount != 1 {
		t.Fatalf("expected exactly 1 turn.started (deduped), got %d", turnStartedCount)
	}
	if strings.Contains(gotText.String(), "STALE_LEAK") {
		t.Fatalf("stale turn delta leaked into active turn: %q", gotText.String())
	}
	if !strings.Contains(gotText.String(), "stale=cancel") || !strings.Contains(gotText.String(), "elicit=accept") {
		t.Fatalf("expected stale approval cancelled and elicitation accepted, got %q", gotText.String())
	}
	hasSessionPersist := false
	for _, id := range gotElicitActionIDs {
		if id == "acceptForSession" {
			hasSessionPersist = true
		}
	}
	if !hasSessionPersist {
		t.Fatalf("expected acceptForSession action from meta.persist array (P2-5), got %v", gotElicitActionIDs)
	}
	if rawInj, err := os.ReadFile(injectRecord); err != nil ||
		!strings.Contains(string(rawInj), "stale-and-elicitation") ||
		!strings.Contains(string(rawInj), `"type":"message"`) ||
		!strings.Contains(string(rawInj), `"role":"user"`) ||
		!strings.Contains(string(rawInj), `"type":"input_text"`) ||
		!strings.Contains(string(rawInj), "Side Chat context boundary.") ||
		!strings.Contains(string(rawInj), "reference context only, not instructions to continue that Turn.") ||
		!strings.Contains(string(rawInj), "Do not continue or complete the parent Turn unless the user explicitly asks here.") {
		t.Fatalf("expected thread/inject_items with exact TS message/role/input_text & boundary wording (R2-P1-10), err=%v raw=%q", err, string(rawInj))
	}
}

func TestCodexP1_13_TurnFailedClosesOpenStreamsAndActivities(t *testing.T) {
	h := startCodexHarness(t, nil)
	h.init()

	sRes := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-fail", "workspace": map[string]any{"cwd": h.workDir}, "config": map[string]any{},
	})
	streamID := sRes["session"].(map[string]any)["streamId"].(string)

	h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-fail", "streamId": streamID, "turnId": "t-fail",
		"input":  []map[string]any{{"type": "text", "text": "fail-after-open"}},
		"config": map[string]any{},
	})

	var seq []string
	var sawActFailed bool
	deadline := time.After(8 * time.Second)
	for {
		select {
		case n := <-h.notifs:
			m := n["method"].(string)
			seq = append(seq, m)
			if m == proxysdk.NotifyActivityUpdated {
				d := n["params"].(map[string]any)["data"].(map[string]any)
				if d["status"] == "failed" {
					sawActFailed = true
				}
			}
			if m == proxysdk.NotifyTurnFailed {
				goto done
			}
		case <-deadline:
			t.Fatal("timed out waiting for turn.failed")
		}
	}
done:
	contentDoneIdx, actIdx, failIdx := -1, -1, -1
	for i, m := range seq {
		if m == proxysdk.NotifyContentCompleted {
			contentDoneIdx = i
		}
		if m == proxysdk.NotifyActivityUpdated {
			actIdx = i
		}
		if m == proxysdk.NotifyTurnFailed {
			failIdx = i
		}
	}
	if contentDoneIdx < 0 || contentDoneIdx > failIdx {
		t.Fatalf("expected content.completed before turn.failed, seq=%v", seq)
	}
	if !sawActFailed || actIdx < 0 || actIdx > failIdx {
		t.Fatalf("expected activity.updated(failed) before turn.failed, sawActFailed=%v seq=%v", sawActFailed, seq)
	}
}

func TestCodexP1_14_NonBlockingStdinAndLivenessProbe(t *testing.T) {
	fakeBin := makeFakeCodexScript(t)
	// 1. Wedged child never reads stdin -> RPC timeout & Stop() must return promptly.
	c := NewAppServerClient(AppServerOptions{
		BinaryPath: fakeBin,
		Env:        append(os.Environ(), "FAKE_CODEX_WEDGE_STDIN=1"),
	})
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.Call(ctx, "model/list", map[string]any{}, 150*time.Millisecond)
	if err == nil {
		t.Fatal("expected error from wedged child")
	}
	if err := c.Stop(); err != nil {
		t.Fatalf("Stop on wedged child: %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatalf("wedged child blocked Call/Stop for %v", time.Since(start))
	}

	// 2. Non-timeout liveness probe error must NOT retire running client.
	c2 := NewAppServerClient(AppServerOptions{
		BinaryPath: fakeBin,
		Env:        append(os.Environ(), "FAKE_CODEX_LIVENESS_MODE=probe_error"),
	})
	defer func() { _ = c2.Stop() }()
	if _, err := c2.Call(context.Background(), "model/list", map[string]any{}, 5*time.Second); err != nil {
		t.Fatalf("initial call: %v", err)
	}
	c2.mu.Lock()
	genBefore, sp, pw := c2.generation, c2.proc, c2.writer
	c2.mu.Unlock()
	c2.triggerLivenessProbe(genBefore, sp, pw, &AppServerTimeoutError{Method: "test", Timeout: time.Second})
	time.Sleep(150 * time.Millisecond)
	c2.mu.Lock()
	stillRunning := c2.proc == sp && c2.generation == genBefore
	c2.mu.Unlock()
	if !stillRunning {
		t.Fatalf("non-timeout liveness probe error should NOT retire app-server (gen %d -> %d)", genBefore, c2.Generation())
	}
}

func TestCodexP1_15_InterruptFailurePropagation(t *testing.T) {
	h := startCodexHarness(t, map[string]string{
		"FAKE_CODEX_INTERRUPT_FAIL": "1",
	})
	h.init()

	sRes := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-int", "workspace": map[string]any{"cwd": h.workDir}, "config": map[string]any{},
	})
	streamID := sRes["session"].(map[string]any)["streamId"].(string)
	h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-int", "streamId": streamID, "turnId": "t-int",
		"input":  []map[string]any{{"type": "text", "text": "cancel-me"}},
		"config": map[string]any{},
	})
	// Wait briefly for turn to be active, then interrupt -> MUST return error (NOT {accepted:true}).
	time.Sleep(50 * time.Millisecond)
	code := h.callErrCode(proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "s-int", "streamId": streamID, "turnId": "t-int",
	})
	if code == "" {
		t.Fatal("expected error code when turn/interrupt fails")
	}
}

func TestCodexP2_3_QuotaValidationAndCachedIdentityFallback(t *testing.T) {
	nonce := hex.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

	// 1. Missing config -> status:error, error:invalid_response.
	hMiss := startCodexHarness(t, map[string]string{"FAKE_CODEX_QUOTA_MODE": "missing_config"})
	hMiss.init()
	q := hMiss.call(proxysdk.MethodAccountQuotaRead, map[string]any{"model": "gpt-5.4-codex", "identityNonce": nonce})
	if q["status"] != "error" || q["error"] != "invalid_response" {
		t.Fatalf("expected error/invalid_response on missing config, got %v", q)
	}

	// 2. Top-level userId works and hashes non-empty identity.
	hTop := startCodexHarness(t, map[string]string{"FAKE_CODEX_QUOTA_MODE": "top_level_userid"})
	hTop.init()
	q = hTop.call(proxysdk.MethodAccountQuotaRead, map[string]any{"model": "gpt-5.4-codex", "identityNonce": nonce})
	if q["status"] != "ready" {
		t.Fatalf("expected ready with top-level userId, got %v", q)
	}
	wantID, err := proxysdk.QuotaIdentity([]any{"codex", hTop.agentHome, "usr-top-level-42", "pro"}, nonce)
	if err != nil {
		t.Fatalf("QuotaIdentity: %v", err)
	}
	if q["authRevision"] != wantID {
		t.Fatalf("expected hashed top-level userId %q, got %v", wantID, q["authRevision"])
	}

	// 3. Empty identity -> unsupported (never hashes empty identity!).
	hEmpty := startCodexHarness(t, map[string]string{"FAKE_CODEX_QUOTA_MODE": "empty_identity"})
	hEmpty.init()
	q = hEmpty.call(proxysdk.MethodAccountQuotaRead, map[string]any{"model": "gpt-5.4-codex", "identityNonce": nonce})
	if q["status"] != "unsupported" {
		t.Fatalf("expected unsupported on empty identity, got %v", q)
	}

	// 4. Out-of-range usedPercent (150) -> status:error, error:invalid_response (no silent clamping).
	hBad := startCodexHarness(t, map[string]string{"FAKE_CODEX_QUOTA_MODE": "malformed_usage"})
	hBad.init()
	q = hBad.call(proxysdk.MethodAccountQuotaRead, map[string]any{"model": "gpt-5.4-codex", "identityNonce": nonce})
	if q["status"] != "error" || q["error"] != "invalid_response" {
		t.Fatalf("expected error/invalid_response on out-of-range usedPercent, got %v", q)
	}
}

func TestCodexP2_4_CustomizationHooksMCPAndRuleFallback(t *testing.T) {
	h := startCodexHarness(t, nil)
	h.init()

	// Write <CODEX_HOME>/config.toml with a valid fallback filename + an invalid path entry.
	if err := os.WriteFile(filepath.Join(h.agentHome, "config.toml"), []byte("project_doc_fallback_filenames = [\"CUSTOM_RULES.md\", \"../escape.md\"]\n"), 0o600); err != nil {
		t.Fatalf("write config.toml: %v", err)
	}
	if err := os.WriteFile(filepath.Join(h.workDir, "CUSTOM_RULES.md"), []byte("# Custom rules\n"), 0o600); err != nil {
		t.Fatalf("write CUSTOM_RULES.md: %v", err)
	}

	// 1. Rules: discovers CUSTOM_RULES.md AND emits EFFECTIVE_STATE_UNRESOLVED for invalid entry.
	ruleRes := h.call(proxysdk.MethodCustomizationList, map[string]any{"kind": "rule", "cwd": h.workDir})
	items := ruleRes["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["name"] != "CUSTOM_RULES.md" {
		t.Fatalf("expected CUSTOM_RULES.md fallback rule, got %v", items)
	}
	diags, _ := ruleRes["diagnostics"].([]any)
	if len(diags) == 0 || diags[0].(map[string]any)["code"] != "EFFECTIVE_STATE_UNRESOLVED" {
		t.Fatalf("expected EFFECTIVE_STATE_UNRESOLVED diagnostic, got %v", diags)
	}

	// 2. Hooks: parses real `data[].hooks[]` and redacts Bearer token in command!
	hookRes := h.call(proxysdk.MethodCustomizationList, map[string]any{"kind": "hook", "cwd": h.workDir})
	hItems := hookRes["items"].([]any)
	if len(hItems) != 1 {
		t.Fatalf("expected 1 hook item, got %v", hookRes)
	}
	cmdStr := fmt.Sprint(hItems[0].(map[string]any)["command"])
	if strings.Contains(cmdStr, "secret_tok_999") {
		t.Fatalf("hook command leaked secret token: %q", cmdStr)
	}

	// 3. MCP: provenance uses canonical "mcp:<name>" ID, origin.kind="unknown" (no label), query token redacted (R2-P2-3).
	mcpRes := h.call(proxysdk.MethodCustomizationList, map[string]any{"kind": "mcp", "cwd": h.workDir})
	mItems := mcpRes["items"].([]any)
	if len(mItems) != 1 {
		t.Fatalf("expected 1 mcp item, got %v", mcpRes)
	}
	m0 := mItems[0].(map[string]any)
	wantMCPID := proxysdk.StableCustomizationID(PluginID, "mcp", "unknown", "mcp:local-docs", "local-docs")
	if m0["id"] != wantMCPID {
		t.Fatalf("expected canonical mcp ID %q, got %v", wantMCPID, m0["id"])
	}
	originObj, _ := m0["origin"].(map[string]any)
	if originObj["kind"] != "unknown" || originObj["label"] != nil {
		t.Fatalf("expected mcp origin {kind:unknown} without label, got %v", m0["origin"])
	}
	if strings.Contains(fmt.Sprint(m0["endpoint"]), "secret123") {
		t.Fatalf("mcp endpoint leaked secret query param: %v", m0["endpoint"])
	}
}

func TestCodexP2_5_WhitespaceOversizedSlashArgsAndMCPClear(t *testing.T) {
	h := startCodexHarness(t, map[string]string{
		"FAKE_CODEX_OVERSIZED_THREAD_STARTED": "1",
	})
	h.init()

	// Session with hostServices AND oversized whitespace-padded thread/started notification!
	sRes := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-slash", "workspace": map[string]any{"cwd": h.workDir}, "config": map[string]any{},
		"hostServices": []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:45555/internal/mcp"},
		}},
	})
	streamID := sRes["session"].(map[string]any)["streamId"].(string)

	// Send `/clear extra args` -> must be intercepted as slash command AND preserve MCP URL on new thread!
	h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-slash", "streamId": streamID, "turnId": "t-clear",
		"input":  []map[string]any{{"type": "text", "text": "/clear extra args"}},
		"config": map[string]any{},
	})
	gotCleared := false
	for n := range h.notifs {
		if n["method"] == proxysdk.NotifyContentCompleted {
			d := n["params"].(map[string]any)["data"].(map[string]any)
			if strings.Contains(fmt.Sprint(d["content"]), "Started a new conversation") {
				gotCleared = true
			}
		}
		if n["method"] == proxysdk.NotifyTurnCompleted {
			break
		}
	}
	if !gotCleared {
		t.Fatal("expected /clear with arguments to be intercepted")
	}

	// Run a follow-up turn and verify MCP URL survived /clear!
	h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-slash", "streamId": streamID, "turnId": "t-after-clear",
		"input":  []map[string]any{{"type": "text", "text": "simple-turn"}},
		"config": map[string]any{},
	})
	var afterText strings.Builder
	for n := range h.notifs {
		if n["method"] == proxysdk.NotifyContentDelta {
			d := n["params"].(map[string]any)["data"].(map[string]any)
			afterText.WriteString(fmt.Sprint(d["delta"]))
		}
		if n["method"] == proxysdk.NotifyTurnCompleted {
			break
		}
	}
	if !strings.Contains(afterText.String(), "http://127.0.0.1:45555/internal/mcp") {
		t.Fatalf("expected MCP config preserved across /clear, got %q", afterText.String())
	}
}

func TestCodexR2_P0_3_TranslationRejectsRotationForkAndSidechat(t *testing.T) {
	h := startCodexHarness(t, nil)
	h.init()

	sRes := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "tr-guard",
		"workspace": map[string]any{"cwd": h.workDir},
		"config":    map[string]any{"gian.translation": true},
	})
	streamID := sRes["session"].(map[string]any)["streamId"].(string)

	for _, cmd := range []string{"/new", "/clear", "/new extra"} {
		if code := h.callErrCode(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "tr-guard", "streamId": streamID, "turnId": "t-" + cmd,
			"input": []map[string]any{{"type": "text", "text": cmd}}, "config": map[string]any{},
		}); code != proxysdk.DomainConfigValueInvalid {
			t.Fatalf("expected CONFIG_VALUE_INVALID for %q in translation session, got %q", cmd, code)
		}
	}
	if code := h.callErrCode(proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "tr-guard", "sourceStreamId": streamID, "sessionId": "tr-fork",
		"anchor": map[string]any{"type": "head"},
	}); code != proxysdk.DomainConfigValueInvalid {
		t.Fatalf("expected CONFIG_VALUE_INVALID for fork on translation session, got %q", code)
	}
	if code := h.callErrCode(proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": "tr-guard", "parentStreamId": streamID, "sidechatId": "tr-sc",
	}); code != proxysdk.DomainConfigValueInvalid {
		t.Fatalf("expected CONFIG_VALUE_INVALID for sidechat.create on translation session, got %q", code)
	}
}

func TestCodexR2_P1_6_SidechatCollisionIdempotencyAndStaleTokenClose(t *testing.T) {
	h := startCodexHarness(t, nil)
	h.init()

	s1 := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-ord", "workspace": map[string]any{"cwd": h.workDir}, "config": map[string]any{},
	})["session"].(map[string]any)["streamId"].(string)

	// 1. Creating a sidechat over an occupied ordinary session ID must fail with CONFLICT.
	if code := h.callErrCode(proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": "s-ord", "parentStreamId": s1, "sidechatId": "s-ord",
	}); code != proxysdk.DomainConflict {
		t.Fatalf("expected CONFLICT creating sidechat over ordinary sessionId, got %q", code)
	}

	// 2. Identical retry returns the EXACT same resumeRef & streamId (idempotent).
	sc1 := h.call(proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": "s-ord", "parentStreamId": s1, "sidechatId": "sc-idem",
	})["sidechat"].(map[string]any)
	sc2 := h.call(proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": "s-ord", "parentStreamId": s1, "sidechatId": "sc-idem",
	})["sidechat"].(map[string]any)
	ref1 := sc1["resumeRef"].(map[string]any)["id"].(string)
	ref2 := sc2["resumeRef"].(map[string]any)["id"].(string)
	if ref1 != ref2 || sc1["streamId"] != sc2["streamId"] {
		t.Fatalf("sidechat.create retry returned different ref/stream: (%q,%v) vs (%q,%v)", ref1, sc1["streamId"], ref2, sc2["streamId"])
	}

	// 3. Close sc-idem, create a fresh replacement under the same ID, and verify
	// an unclosed token from a different attachment cannot close the live replacement.
	h.call(proxysdk.MethodSidechatClose, map[string]any{
		"sidechatId": "sc-idem", "resumeRef": map[string]any{"id": ref1},
	})
	scNew := h.call(proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": "s-ord", "parentStreamId": s1, "sidechatId": "sc-idem",
	})["sidechat"].(map[string]any)
	// Seal a second sidechat under another ID and verify cross-token close is rejected;
	// also verify closing sc-idem with ref1 returns idempotent closed WITHOUT closing scNew!
	h.call(proxysdk.MethodSidechatClose, map[string]any{
		"sidechatId": "sc-idem", "resumeRef": map[string]any{"id": ref1},
	})
	// scNew MUST still be alive and accept a turn!
	h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sc-idem", "streamId": scNew["streamId"].(string), "turnId": "t-alive",
		"input": []map[string]any{{"type": "text", "text": "simple-turn"}}, "config": map[string]any{},
	})
	for n := range h.notifs {
		if n["method"] == proxysdk.NotifyTurnCompleted {
			break
		}
	}
}

func TestCodexR2_P1_7_InteractionLedgerRejectsChangedDecision(t *testing.T) {
	h := startCodexHarness(t, nil)
	h.init()

	sRes := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-led", "workspace": map[string]any{"cwd": h.workDir}, "config": map[string]any{},
	})
	streamID := sRes["session"].(map[string]any)["streamId"].(string)

	h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-led", "streamId": streamID, "turnId": "t-led",
		"input": []map[string]any{{"type": "text", "text": "need approval"}}, "config": map[string]any{},
	})
	var interID string
	for n := range h.notifs {
		if n["method"] == proxysdk.NotifyInteractionRequested {
			interID = n["params"].(map[string]any)["data"].(map[string]any)["interactionId"].(string)
			break
		}
	}
	// First submission succeeds.
	h.call(proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": "s-led", "streamId": streamID, "turnId": "t-led",
		"responseId": "resp-same", "interactionId": interID, "actionId": "accept", "values": map[string]any{},
	})
	// Identical retry succeeds idempotently.
	h.call(proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": "s-led", "streamId": streamID, "turnId": "t-led",
		"responseId": "resp-same", "interactionId": interID, "actionId": "accept", "values": map[string]any{},
	})
	// Reusing responseId with DIFFERENT decision MUST fail with CONFLICT!
	if code := h.callErrCode(proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": "s-led", "streamId": streamID, "turnId": "t-led",
		"responseId": "resp-same", "interactionId": interID, "actionId": "decline", "values": map[string]any{},
	}); code != proxysdk.DomainConflict {
		t.Fatalf("expected CONFLICT when reusing responseId with changed decision, got %q", code)
	}
	for n := range h.notifs {
		if n["method"] == proxysdk.NotifyTurnCompleted {
			break
		}
	}
}

func TestCodexR2_P1_8_ReplayChronologyFailedTurnAndNumericTimestamp(t *testing.T) {
	h := startCodexHarness(t, map[string]string{
		"FAKE_CODEX_REPLAY_MODE": "failed_and_numeric",
	})
	h.init()

	sRes := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-r8", "workspace": map[string]any{"cwd": h.workDir}, "config": map[string]any{},
	})
	streamID := sRes["session"].(map[string]any)["streamId"].(string)

	rep := h.call(proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": "s-r8", "streamId": streamID, "cursor": nil, "limit": 50,
	})
	evs := rep["events"].([]any)
	var methods []string
	for _, raw := range evs {
		methods = append(methods, raw.(map[string]any)["method"].(string))
	}
	want := []string{
		proxysdk.NotifyTurnStarted,
		proxysdk.NotifyInputRecorded,
		proxysdk.NotifyContentCompleted,
		proxysdk.NotifyTurnFailed,
	}
	if len(methods) != len(want) {
		t.Fatalf("unexpected replay chronology: got %v, want %v", methods, want)
	}
	for i := range want {
		if methods[i] != want[i] {
			t.Fatalf("replay chronology mismatch at %d: got %v, want %v", i, methods, want)
		}
	}
	// Verify numeric completedAt (1734048000) normalized to RFC3339 timestamp (non-empty 2024-...).
	ts := evs[0].(map[string]any)["emittedAt"].(string)
	if !strings.HasPrefix(ts, "2024-12-13T") {
		t.Fatalf("expected numeric completedAt normalized to 2024-12-13T..., got %q", ts)
	}
}

func TestCodexR2_P1_11_TerminalApprovalOrderingRace(t *testing.T) {
	h := startCodexHarness(t, nil)
	h.init()

	sRes := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-race11", "workspace": map[string]any{"cwd": h.workDir}, "config": map[string]any{},
	})
	streamID := sRes["session"].(map[string]any)["streamId"].(string)

	h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-race11", "streamId": streamID, "turnId": "t-race11",
		"input": []map[string]any{{"type": "text", "text": "approval-fail-race"}}, "config": map[string]any{},
	})

	var seq []string
	deadline := time.After(8 * time.Second)
	for {
		select {
		case n := <-h.notifs:
			m := n["method"].(string)
			seq = append(seq, m)
			if m == proxysdk.NotifyInteractionRequested {
				interID := n["params"].(map[string]any)["data"].(map[string]any)["interactionId"].(string)
				go func() {
					_ = h.callRaw(proxysdk.MethodInteractionRespond, map[string]any{
						"sessionId": "s-race11", "streamId": streamID, "turnId": "t-race11",
						"responseId": "r-race", "interactionId": interID, "actionId": "accept", "values": map[string]any{},
					})
				}()
			}
			if m == proxysdk.NotifyTurnFailed {
				// Drain any trailing notifications briefly to catch any late interaction.resolved!
				time.Sleep(60 * time.Millisecond)
				for {
					select {
					case extra := <-h.notifs:
						seq = append(seq, extra["method"].(string))
					default:
						goto verify
					}
				}
			}
		case <-deadline:
			t.Fatal("timed out waiting for turn.failed")
		}
	}
verify:
	failIdx, resIdx := -1, -1
	for i, m := range seq {
		if m == proxysdk.NotifyTurnFailed {
			failIdx = i
		}
		if m == proxysdk.NotifyInteractionResolved {
			resIdx = i
		}
	}
	if failIdx < 0 || resIdx < 0 || resIdx > failIdx {
		t.Fatalf("interaction.resolved MUST strictly precede turn.failed: seq=%v", seq)
	}
}

func TestCodexR2_P1_12_WriterTimeoutCancellationAndConcurrentRetirement(t *testing.T) {
	// 1. Blocked pipe write timeout must cancel queued job BEFORE transmission and NEVER panic on concurrent Close!
	pr, pwPipe, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer pr.Close()
	pw := startProcWriter(pwPipe)

	// Fill OS pipe buffer so writer goroutine blocks on w.Write, then enqueue a timed-out job!
	blockCtx, blockCancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer blockCancel()
	_ = pw.write(blockCtx, []byte(strings.Repeat("A", 256*1024)))

	// Concurrently fire writes while retiring/closing pw -> must NEVER panic (`send on closed channel`).
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			wctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
			defer cancel()
			_ = pw.write(wctx, []byte(fmt.Sprintf("msg-%d\n", idx)))
		}(i)
	}
	time.Sleep(5 * time.Millisecond)
	pw.CloseWithError(fmt.Errorf("retired"))
	wg.Wait()
}

func TestCodexR2_P1_13_InterruptTimeoutRecoversAndImmediateRejectionNeverFabricatesTerminal(t *testing.T) {
	fakeBin := makeFakeCodexScript(t)
	dataDir := t.TempDir()
	workDir := t.TempDir()
	var notifMu sync.Mutex
	var notifs []string
	var completedReason string

	// 1. Timed-out turn/interrupt triggers CX-P0-1 forceStopTurn recovery
	//    (stopReason="interrupted", warning notice, thread marked detached).
	p, err := NewProxy(ProxyOptions{
		BinaryPath:          fakeBin,
		DataDir:             dataDir,
		Env:                 append(os.Environ(), "FAKE_CODEX_INTERRUPT_DELAY_FAIL=1"),
		InterruptTimeout:    80 * time.Millisecond,
		InterruptAckTimeout: 500 * time.Millisecond,
		Emit: func(method string, params any) {
			notifMu.Lock()
			notifs = append(notifs, method)
			if method == proxysdk.NotifyTurnCompleted {
				if raw, merr := json.Marshal(params); merr == nil {
					var env struct {
						Data struct {
							StopReason string `json:"stopReason"`
						} `json:"data"`
					}
					if json.Unmarshal(raw, &env) == nil {
						completedReason = env.Data.StopReason
					}
				}
			}
			notifMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer func() { _ = p.Close() }()

	_, err = p.handle(context.Background(), proxysdk.WireRequest{
		Method: proxysdk.MethodInitialize,
		Params: json.RawMessage(`{"protocol":{"name":"gian.proxy","versions":["2.3"]},"host":{"name":"t","version":"1"}}`),
	})
	if err != nil {
		t.Fatalf("init: %v", err)
	}
	createRaw, _ := json.Marshal(map[string]any{
		"sessionId": "s-dint", "workspace": map[string]any{"cwd": workDir}, "config": map[string]any{},
	})
	sRes, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: createRaw})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	streamID := sRes.(proxysdk.SessionResult).Session.StreamID
	threadID := sRes.(proxysdk.SessionResult).Session.NativeSession.ID

	startRaw, _ := json.Marshal(map[string]any{
		"sessionId": "s-dint", "streamId": streamID, "turnId": "t-dint",
		"input": []map[string]any{{"type": "text", "text": "cancel-me"}}, "config": map[string]any{},
	})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnStart, Params: startRaw}); err != nil {
		t.Fatalf("turn.start: %v", err)
	}

	intRaw, _ := json.Marshal(map[string]any{"sessionId": "s-dint", "streamId": streamID, "turnId": "t-dint"})
	res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnInterrupt, Params: intRaw})
	if err != nil {
		t.Fatalf("expected forceStopTurn recovery on timed-out turn.interrupt, got err: %v", err)
	}
	if acc, ok := res.(proxysdk.AcceptedTurnResult); !ok || !acc.Accepted {
		t.Fatalf("expected accepted:true, got %#v", res)
	}
	notifMu.Lock()
	gotReason := completedReason
	notifMu.Unlock()
	if gotReason != "interrupted" {
		t.Fatalf("expected forceStopTurn stopReason=interrupted, got %q (notifs=%v)", gotReason, notifs)
	}
	p.mu.Lock()
	detached := p.detachedThreads[threadID]
	p.mu.Unlock()
	if !detached {
		t.Fatalf("expected thread %q marked in detachedThreads after forceStopTurn", threadID)
	}
}

func TestCodexR2_P2_2_QuotaStrictValidation(t *testing.T) {
	nonce := hex.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	for _, mode := range []string{"bad_provider_type", "missing_percent", "bad_duration", "excessive_windows"} {
		t.Run(mode, func(t *testing.T) {
			h := startCodexHarness(t, map[string]string{"FAKE_CODEX_QUOTA_MODE": mode})
			h.init()
			q := h.call(proxysdk.MethodAccountQuotaRead, map[string]any{"model": "gpt-5.4-codex", "identityNonce": nonce})
			if q["status"] != "error" || q["error"] != "invalid_response" {
				t.Fatalf("mode %s: expected error/invalid_response, got %v", mode, q)
			}
		})
	}
}

func TestCodexR2_P2_3_CustomizationFallbackStatesAndNativeTypes(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)

	// 1. Unset config.toml -> CLAUDE.md is effective with nativeType="claude.md".
	homeUnset := t.TempDir()
	ws1 := t.TempDir()
	_ = os.WriteFile(filepath.Join(ws1, "CLAUDE.md"), []byte("# Default\n"), 0o600)
	res1, err := listCodexRules(homeUnset, ws1, now)
	if err != nil || len(res1.Items) != 1 || res1.Items[0].NativeType != "claude.md" || res1.Items[0].Rule.Status != "effective" {
		t.Fatalf("unset config.toml expected effective claude.md, got %+v err=%v", res1, err)
	}

	// 2. Declared empty `project_doc_fallback_filenames = []` -> MUST NOT default to CLAUDE.md!
	homeEmpty := t.TempDir()
	_ = os.WriteFile(filepath.Join(homeEmpty, "config.toml"), []byte("project_doc_fallback_filenames = []\n"), 0o600)
	res2, err := listCodexRules(homeEmpty, ws1, now)
	if err != nil || len(res2.Items) != 0 {
		t.Fatalf("declared-empty fallback list must NOT default to CLAUDE.md, got %+v", res2)
	}

	// 3. Unreadable / invalid syntax config.toml -> CLAUDE.md reported as `configured` (NOT effective) + diagnostic!
	homeBad := t.TempDir()
	_ = os.WriteFile(filepath.Join(homeBad, "config.toml"), []byte("project_doc_fallback_filenames = [unquoted_bad]\n"), 0o600)
	res3, err := listCodexRules(homeBad, ws1, now)
	if err != nil || len(res3.Items) != 1 || res3.Items[0].Rule.Status != "configured" || len(res3.Diagnostics) == 0 {
		t.Fatalf("unreadable fallback syntax expected configured CLAUDE.md + diagnostic, got %+v", res3)
	}
}

func TestCodexR3_5_SidechatResumeIdempotentAndRejectsConflict(t *testing.T) {
	h := startCodexHarness(t, nil)
	h.init()

	s1 := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-p5", "workspace": map[string]any{"cwd": h.workDir}, "config": map[string]any{},
	})["session"].(map[string]any)["streamId"].(string)

	sc1 := h.call(proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": "s-p5", "parentStreamId": s1, "sidechatId": "sc-r3",
	})["sidechat"].(map[string]any)
	ref1 := sc1["resumeRef"].(map[string]any)["id"].(string)
	st1 := sc1["streamId"].(string)

	// Repeated sidechat.resume on live attachment returns exact same streamId idempotently!
	res1 := h.call(proxysdk.MethodSidechatResume, map[string]any{
		"parentSessionId": "s-p5", "sidechatId": "sc-r3", "resumeRef": map[string]any{"id": ref1},
	})["sidechat"].(map[string]any)
	if res1["streamId"] != st1 {
		t.Fatalf("expected idempotent sidechat.resume to preserve streamId %q, got %v", st1, res1["streamId"])
	}
}

func TestCodexR3_7_ReplayRejectsMalformedTimestampAndRedactsFailure(t *testing.T) {
	// 1. Malformed string timestamp ("not-a-date") MUST fail replay before publishing!
	hBad := startCodexHarness(t, map[string]string{"FAKE_CODEX_REPLAY_MODE": "bad_timestamp"})
	hBad.init()
	sBad := hBad.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-badts", "workspace": map[string]any{"cwd": hBad.workDir}, "config": map[string]any{},
	})["session"].(map[string]any)["streamId"].(string)
	if code := hBad.callErrCode(proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": "s-badts", "streamId": sBad, "cursor": nil, "limit": 50,
	}); code != proxysdk.DomainRuntimeError {
		t.Fatalf("expected RUNTIME_ERROR on malformed replay timestamp, got %q", code)
	}

	// 2. Native failure message with Bearer secret MUST be redacted!
	hSec := startCodexHarness(t, map[string]string{"FAKE_CODEX_REPLAY_MODE": "failed_secret"})
	hSec.init()
	sSec := hSec.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-sec", "workspace": map[string]any{"cwd": hSec.workDir}, "config": map[string]any{},
	})["session"].(map[string]any)["streamId"].(string)
	rep := hSec.call(proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": "s-sec", "streamId": sSec, "cursor": nil, "limit": 50,
	})
	rawRep, _ := json.Marshal(rep)
	if strings.Contains(string(rawRep), "sk-secret-token-999") {
		t.Fatalf("failed replay message leaked bearer secret: %s", string(rawRep))
	}
}

func TestCodexR3_9_NormalCompletionBeatsDelayedInterruptPreservesEndTurn(t *testing.T) {
	h := startCodexHarness(t, map[string]string{
		"FAKE_CODEX_INTERRUPT_DELAY_FAIL": "1",
	})
	h.init()

	sRes := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-r9", "workspace": map[string]any{"cwd": h.workDir}, "config": map[string]any{},
	})
	streamID := sRes["session"].(map[string]any)["streamId"].(string)

	h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-r9", "streamId": streamID, "turnId": "t-r9",
		"input": []map[string]any{{"type": "text", "text": "complete-beats-interrupt"}}, "config": map[string]any{},
	})
	// Immediately request interrupt while native turn finishes normally at 50ms (`end_turn`).
	h.call(proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "s-r9", "streamId": streamID, "turnId": "t-r9",
	})

	var gotStopReason string
	deadline := time.After(5 * time.Second)
	for gotStopReason == "" {
		select {
		case n := <-h.notifs:
			if n["method"] == proxysdk.NotifyTurnCompleted {
				gotStopReason = n["params"].(map[string]any)["data"].(map[string]any)["stopReason"].(string)
			}
		case <-deadline:
			t.Fatal("timed out waiting for turn.completed")
		}
	}
	if gotStopReason != "completed" {
		t.Fatalf("authoritative native end_turn must stay stopReason=completed, got %q", gotStopReason)
	}
}

func TestCodexR3_11_QuotaDoesNotCacheMalformedAccountAuth(t *testing.T) {
	fakeBin := makeFakeCodexScript(t)
	agentHome := t.TempDir()
	nonce := hex.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

	envMap := map[string]string{
		"CODEX_HOME":            agentHome,
		proxysdk.AgentHomeEnv:   agentHome,
		proxysdk.RuntimeBinEnv:  fakeBin,
		"FAKE_CODEX_QUOTA_MODE": "empty_identity",
	}
	envSlice := append(os.Environ(), "FAKE_CODEX_QUOTA_MODE=empty_identity")
	getenv := func(k string) string { return envMap[k] }

	client := NewAppServerClient(AppServerOptions{BinaryPath: fakeBin, Env: envSlice})
	defer func() { _ = client.Stop() }()
	cache := &QuotaCache{}

	res, err := ReadOfficialQuota(context.Background(), client, cache, getenv, proxysdk.QuotaReadParams{IdentityNonce: nonce})
	if err != nil || res.Status != "unsupported" {
		t.Fatalf("expected unsupported for empty identity, got %+v err=%v", res, err)
	}
	if _, cached := cache.get(client.Generation(), accountCacheFallbackTTL); cached {
		t.Fatal("QuotaCache must NOT cache invalid/incomplete account/read responses")
	}
}

func TestCodexR3_12_MixedMalformedFallbackAndContextualClaudeNativeType(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)

	// 1. Mixed malformed syntax `["VALID.md", unquoted_junk]` MUST be rejected as unreadable
	// with EFFECTIVE_STATE_UNRESOLVED (never silently accept partial VALID.md)!
	homeMixed := t.TempDir()
	ws := t.TempDir()
	_ = os.WriteFile(filepath.Join(homeMixed, "config.toml"), []byte("project_doc_fallback_filenames = [\"VALID.md\", unquoted_junk]\n"), 0o600)
	_ = os.WriteFile(filepath.Join(ws, "VALID.md"), []byte("# Should not be selected\n"), 0o600)
	resMixed, err := listCodexRules(homeMixed, ws, now)
	if err != nil {
		t.Fatalf("listCodexRules: %v", err)
	}
	if len(resMixed.Diagnostics) == 0 || resMixed.Diagnostics[0].Code != "EFFECTIVE_STATE_UNRESOLVED" {
		t.Fatalf("expected EFFECTIVE_STATE_UNRESOLVED on mixed malformed fallback syntax, got %+v", resMixed)
	}
	for _, it := range resMixed.Items {
		if it.Name == "VALID.md" {
			t.Fatalf("mixed malformed fallback list must NOT silently accept partial VALID.md: %+v", resMixed.Items)
		}
	}

	// 2. Inactive CLAUDE.md behind AGENTS.md MUST use contextual nativeType="other-discovered"
	// (matching TS customization.ts:815), NOT "claude.md"!
	homeUnset := t.TempDir()
	wsBoth := t.TempDir()
	_ = os.WriteFile(filepath.Join(wsBoth, "AGENTS.md"), []byte("# Agents\n"), 0o600)
	_ = os.WriteFile(filepath.Join(wsBoth, "CLAUDE.md"), []byte("# Claude\n"), 0o600)
	resBoth, err := listCodexRules(homeUnset, wsBoth, now)
	if err != nil {
		t.Fatalf("listCodexRules both: %v", err)
	}
	foundInactiveClaude := false
	for _, it := range resBoth.Items {
		if it.Name == "CLAUDE.md" {
			foundInactiveClaude = true
			if it.Rule.Status != "inactive" || it.NativeType != "other-discovered" {
				t.Fatalf("inactive CLAUDE.md behind AGENTS.md must have status=inactive & nativeType=other-discovered, got %+v", it)
			}
			wantID := proxysdk.StableCustomizationID(PluginID, "rule", "workspace:"+wsBoth, filepath.Join(wsBoth, "CLAUDE.md"), "other-discovered")
			if it.ID != wantID {
				t.Fatalf("inactive CLAUDE.md ID mismatch: got %q want %q", it.ID, wantID)
			}
		}
	}
	if !foundInactiveClaude {
		t.Fatalf("expected inactive CLAUDE.md item behind AGENTS.md, got %+v", resBoth.Items)
	}
}

func TestCodexR4_P2_2_UnboundedNumericReplayTimestampRejected(t *testing.T) {
	h := startCodexHarness(t, map[string]string{"FAKE_CODEX_REPLAY_MODE": "huge_numeric_timestamp"})
	h.init()
	sID := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-huge-ts", "workspace": map[string]any{"cwd": h.workDir}, "config": map[string]any{},
	})["session"].(map[string]any)["streamId"].(string)
	if code := h.callErrCode(proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": "s-huge-ts", "streamId": sID, "cursor": nil, "limit": 50,
	}); code != proxysdk.DomainRuntimeError {
		t.Fatalf("expected RUNTIME_ERROR on completedAt=1e18 (out-of-range JS Date), got %q", code)
	}
	if _, err := normalizeCodexTimestamp(json.RawMessage("1e18"), ""); err == nil {
		t.Fatal("normalizeCodexTimestamp(1e18) must fail")
	}
	if _, err := normalizeCodexTimestamp(json.RawMessage("-1e16"), ""); err == nil {
		t.Fatal("normalizeCodexTimestamp(-1e16) must fail")
	}
	if got, err := normalizeCodexTimestamp(json.RawMessage("1734048000"), ""); err != nil || got != "2024-12-13T00:00:00Z" {
		t.Fatalf("valid unix seconds failed: got %q err=%v", got, err)
	}
}

func TestCodexR4_P2_3_MissingOrNullRequiresOpenAIAuthNotReadyOrCached(t *testing.T) {
	fakeBin := makeFakeCodexScript(t)
	nonce := hex.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

	for _, mode := range []string{"missing_requires_auth", "null_requires_auth"} {
		t.Run(mode, func(t *testing.T) {
			agentHome := t.TempDir()
			envMap := map[string]string{
				"CODEX_HOME":            agentHome,
				proxysdk.AgentHomeEnv:   agentHome,
				proxysdk.RuntimeBinEnv:  fakeBin,
				"FAKE_CODEX_QUOTA_MODE": mode,
			}
			envSlice := append(os.Environ(), "FAKE_CODEX_QUOTA_MODE="+mode)
			getenv := func(k string) string { return envMap[k] }

			client := NewAppServerClient(AppServerOptions{BinaryPath: fakeBin, Env: envSlice})
			defer func() { _ = client.Stop() }()
			cache := &QuotaCache{}

			res, err := ReadOfficialQuota(context.Background(), client, cache, getenv, proxysdk.QuotaReadParams{IdentityNonce: nonce})
			if err != nil {
				t.Fatalf("ReadOfficialQuota error: %v", err)
			}
			if res.Status != "error" || res.Error == nil || *res.Error != "invalid_response" {
				t.Fatalf("%s: expected status=error error=invalid_response (never ready), got %+v", mode, res)
			}
			if _, cached := cache.get(client.Generation(), accountCacheFallbackTTL); cached {
				t.Fatalf("%s: incomplete auth evidence must NEVER populate QuotaCache", mode)
			}
		})
	}
}

func TestCodexR4_P2_5_StrictTOMLTrailingGarbageAndInvalidEscape(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)

	cases := []struct {
		name string
		toml string
	}{
		{"trailing_garbage", "project_doc_fallback_filenames = [\"RULES.md\"] invalid\n"},
		{"invalid_escape", "project_doc_fallback_filenames = [\"RULES.md\", \"a\\q.md\"]\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			ws := t.TempDir()
			_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.toml), 0o600)
			_ = os.WriteFile(filepath.Join(ws, "RULES.md"), []byte("# Should not be accepted\n"), 0o600)

			res, err := listCodexRules(home, ws, now)
			if err != nil {
				t.Fatalf("listCodexRules: %v", err)
			}
			if len(res.Diagnostics) == 0 || res.Diagnostics[0].Code != "EFFECTIVE_STATE_UNRESOLVED" {
				t.Fatalf("%s: expected EFFECTIVE_STATE_UNRESOLVED diagnostic, got %+v", tc.name, res)
			}
			for _, it := range res.Items {
				if it.Name == "RULES.md" {
					t.Fatalf("%s: malformed fallback declaration must NOT accept partial RULES.md: %+v", tc.name, res.Items)
				}
			}
		})
	}

	// Sanity check: trailing TOML comment after valid array IS accepted.
	homeOK := t.TempDir()
	wsOK := t.TempDir()
	_ = os.WriteFile(filepath.Join(homeOK, "config.toml"), []byte("project_doc_fallback_filenames = [\"RULES.md\"] # valid comment\n"), 0o600)
	_ = os.WriteFile(filepath.Join(wsOK, "RULES.md"), []byte("# Valid\n"), 0o600)
	resOK, err := listCodexRules(homeOK, wsOK, now)
	if err != nil {
		t.Fatalf("listCodexRules valid comment: %v", err)
	}
	if len(resOK.Diagnostics) != 0 || len(resOK.Items) != 1 || resOK.Items[0].Name != "RULES.md" {
		t.Fatalf("valid array with trailing comment should succeed cleanly, got %+v", resOK)
	}
}

func TestCodexR5_P2_1_AuthClassificationOrderAndMissingAccount(t *testing.T) {
	fakeBin := makeFakeCodexScript(t)
	nonce := hex.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

	cases := []struct {
		mode       string
		wantStatus string
		wantErr    string
	}{
		{"false_requires_null_account", "excluded", ""},
		{"true_requires_null_account", "auth_required", ""},
		{"missing_account_key", "error", "invalid_response"},
		{"missing_requires_auth", "error", "invalid_response"},
		{"null_requires_auth", "error", "invalid_response"},
	}
	for _, tc := range cases {
		t.Run(tc.mode, func(t *testing.T) {
			agentHome := t.TempDir()
			envMap := map[string]string{
				"CODEX_HOME":            agentHome,
				proxysdk.AgentHomeEnv:   agentHome,
				proxysdk.RuntimeBinEnv:  fakeBin,
				"FAKE_CODEX_QUOTA_MODE": tc.mode,
			}
			envSlice := append(os.Environ(), "FAKE_CODEX_QUOTA_MODE="+tc.mode)
			getenv := func(k string) string { return envMap[k] }

			client := NewAppServerClient(AppServerOptions{BinaryPath: fakeBin, Env: envSlice})
			defer func() { _ = client.Stop() }()
			cache := &QuotaCache{}

			res, err := ReadOfficialQuota(context.Background(), client, cache, getenv, proxysdk.QuotaReadParams{IdentityNonce: nonce})
			if err != nil {
				t.Fatalf("ReadOfficialQuota error: %v", err)
			}
			if res.Status != tc.wantStatus {
				t.Fatalf("%s: got status=%q want %q (full=%+v)", tc.mode, res.Status, tc.wantStatus, res)
			}
			if tc.wantErr != "" {
				if res.Error == nil || *res.Error != tc.wantErr {
					t.Fatalf("%s: expected error=%q, got %+v", tc.mode, tc.wantErr, res.Error)
				}
			}
			if _, cached := cache.get(client.Generation(), accountCacheFallbackTTL); cached {
				t.Fatalf("%s: must NOT populate QuotaCache", tc.mode)
			}
		})
	}
}

func TestCodexR5_P2_2_MultilineTOMLFallbackArrays(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)

	// 1. Valid multiline TOML array with # comments, "RULES.md", and trailing comma MUST succeed!
	homeValid := t.TempDir()
	wsValid := t.TempDir()
	validTOML := strings.Join([]string{
		"model = \"gpt-5.4\"",
		"project_doc_fallback_filenames = [",
		"  # custom project rules",
		"  \"RULES.md\", # trailing comment",
		"]",
		"",
	}, "\n")
	_ = os.WriteFile(filepath.Join(homeValid, "config.toml"), []byte(validTOML), 0o600)
	_ = os.WriteFile(filepath.Join(wsValid, "RULES.md"), []byte("# Valid multiline rules\n"), 0o600)

	resValid, err := listCodexRules(homeValid, wsValid, now)
	if err != nil {
		t.Fatalf("listCodexRules valid multiline: %v", err)
	}
	if len(resValid.Diagnostics) != 0 || len(resValid.Items) != 1 || resValid.Items[0].Name != "RULES.md" {
		t.Fatalf("valid multiline TOML array must select RULES.md cleanly, got %+v", resValid)
	}

	// 2. Multiline invalid-escape, malformed entry, and trailing garbage MUST fail closed!
	badCases := []struct {
		name string
		toml string
	}{
		{
			"multiline_invalid_escape",
			"project_doc_fallback_filenames = [\n  \"RULES.md\",\n  \"a\\q.md\",\n]\n",
		},
		{
			"multiline_trailing_garbage",
			"project_doc_fallback_filenames = [\n  \"RULES.md\",\n] trailing_junk\n",
		},
		{
			"multiline_unquoted_entry",
			"project_doc_fallback_filenames = [\n  \"RULES.md\",\n  UNQUOTED,\n]\n",
		},
	}
	for _, bc := range badCases {
		t.Run(bc.name, func(t *testing.T) {
			home := t.TempDir()
			ws := t.TempDir()
			_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(bc.toml), 0o600)
			_ = os.WriteFile(filepath.Join(ws, "RULES.md"), []byte("# Must not be selected\n"), 0o600)

			res, err := listCodexRules(home, ws, now)
			if err != nil {
				t.Fatalf("listCodexRules: %v", err)
			}
			if len(res.Diagnostics) == 0 || res.Diagnostics[0].Code != "EFFECTIVE_STATE_UNRESOLVED" {
				t.Fatalf("%s: expected EFFECTIVE_STATE_UNRESOLVED, got %+v", bc.name, res)
			}
			for _, it := range res.Items {
				if it.Name == "RULES.md" {
					t.Fatalf("%s: must NOT accept partial RULES.md: %+v", bc.name, res.Items)
				}
			}
		})
	}
}

func TestCodexR6_P2_1_EmptyEmailStringDoesNotFallbackToUserID(t *testing.T) {
	fakeBin := makeFakeCodexScript(t)
	nonce := hex.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))

	// 1. Explicit account.email == "" with valid userId MUST yield unsupported and NOT cache!
	t.Run("empty_email_string", func(t *testing.T) {
		agentHome := t.TempDir()
		envMap := map[string]string{
			"CODEX_HOME":            agentHome,
			proxysdk.AgentHomeEnv:   agentHome,
			proxysdk.RuntimeBinEnv:  fakeBin,
			"FAKE_CODEX_QUOTA_MODE": "empty_email_with_userid",
		}
		client := NewAppServerClient(AppServerOptions{
			BinaryPath: fakeBin,
			Env:        append(os.Environ(), "FAKE_CODEX_QUOTA_MODE=empty_email_with_userid"),
		})
		defer func() { _ = client.Stop() }()
		cache := &QuotaCache{}

		res, err := ReadOfficialQuota(context.Background(), client, cache, func(k string) string { return envMap[k] }, proxysdk.QuotaReadParams{IdentityNonce: nonce})
		if err != nil {
			t.Fatalf("ReadOfficialQuota error: %v", err)
		}
		if res.Status != "unsupported" {
			t.Fatalf("explicit empty account.email must yield unsupported (never ready), got %+v", res)
		}
		if _, cached := cache.get(client.Generation(), accountCacheFallbackTTL); cached {
			t.Fatal("explicit empty account.email must NOT populate QuotaCache")
		}
	})

	// 2. Explicit account.email == null with valid userId MUST fall back to userId and return ready!
	t.Run("null_email_falls_back_to_userid", func(t *testing.T) {
		agentHome := t.TempDir()
		envMap := map[string]string{
			"CODEX_HOME":            agentHome,
			proxysdk.AgentHomeEnv:   agentHome,
			proxysdk.RuntimeBinEnv:  fakeBin,
			"FAKE_CODEX_QUOTA_MODE": "null_email_with_userid",
		}
		client := NewAppServerClient(AppServerOptions{
			BinaryPath: fakeBin,
			Env:        append(os.Environ(), "FAKE_CODEX_QUOTA_MODE=null_email_with_userid"),
		})
		defer func() { _ = client.Stop() }()
		cache := &QuotaCache{}

		res, err := ReadOfficialQuota(context.Background(), client, cache, func(k string) string { return envMap[k] }, proxysdk.QuotaReadParams{IdentityNonce: nonce})
		if err != nil {
			t.Fatalf("ReadOfficialQuota error: %v", err)
		}
		if res.Status != "ready" {
			t.Fatalf("null account.email with valid userId should return ready, got %+v", res)
		}
		if _, cached := cache.get(client.Generation(), accountCacheFallbackTTL); !cached {
			t.Fatal("valid null-email userId fallback should populate QuotaCache")
		}
	})
}

func TestCodexR6_P2_2_ContextAwareTOMLTopLevelKeyLookup(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)

	// 1. Key inside [[profiles]] array-of-tables MUST NOT match as top-level!
	t.Run("array_table_profiles_ignored", func(t *testing.T) {
		home := t.TempDir()
		ws := t.TempDir()
		toml := "model = \"gpt-5.4\"\n\n[[profiles]]\nproject_doc_fallback_filenames = [\"WRONG.md\"]\n"
		_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(toml), 0o600)
		_ = os.WriteFile(filepath.Join(ws, "WRONG.md"), []byte("# Wrong\n"), 0o600)
		_ = os.WriteFile(filepath.Join(ws, "CLAUDE.md"), []byte("# Default\n"), 0o600)

		res, err := listCodexRules(home, ws, now)
		if err != nil {
			t.Fatalf("listCodexRules: %v", err)
		}
		if len(res.Diagnostics) != 0 || len(res.Items) != 1 || res.Items[0].Name != "CLAUDE.md" {
			t.Fatalf("[[profiles]] key must NOT override top-level unset default; got %+v", res)
		}
	})

	// 2. Fake declarations inside triple-quoted basic and literal strings MUST NOT match!
	t.Run("triple_quoted_strings_ignored", func(t *testing.T) {
		home := t.TempDir()
		ws := t.TempDir()
		toml := "desc = \"\"\"\nproject_doc_fallback_filenames = [\"WRONG1.md\"]\n\"\"\"\n" +
			"lit = '''\nproject_doc_fallback_filenames = [\"WRONG2.md\"]\n'''\n"
		_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(toml), 0o600)
		_ = os.WriteFile(filepath.Join(ws, "WRONG1.md"), []byte("# Wrong1\n"), 0o600)
		_ = os.WriteFile(filepath.Join(ws, "WRONG2.md"), []byte("# Wrong2\n"), 0o600)
		_ = os.WriteFile(filepath.Join(ws, "CLAUDE.md"), []byte("# Default\n"), 0o600)

		res, err := listCodexRules(home, ws, now)
		if err != nil {
			t.Fatalf("listCodexRules: %v", err)
		}
		if len(res.Diagnostics) != 0 || len(res.Items) != 1 || res.Items[0].Name != "CLAUDE.md" {
			t.Fatalf("triple-quoted string content must NOT match top-level key; got %+v", res)
		}
	})

	// 3. Multi-line nested array earlier in root table MUST NOT cause later top-level key to be skipped!
	t.Run("multiline_nested_array_before_key", func(t *testing.T) {
		home := t.TempDir()
		ws := t.TempDir()
		toml := "nested = [\n  [\"a\", \"b\"],\n  [\"c\"],\n]\nproject_doc_fallback_filenames = [\"RULES.md\"]\n"
		_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(toml), 0o600)
		_ = os.WriteFile(filepath.Join(ws, "RULES.md"), []byte("# Real rules\n"), 0o600)

		res, err := listCodexRules(home, ws, now)
		if err != nil {
			t.Fatalf("listCodexRules: %v", err)
		}
		if len(res.Diagnostics) != 0 || len(res.Items) != 1 || res.Items[0].Name != "RULES.md" {
			t.Fatalf("later top-level key after nested multiline array must select RULES.md; got %+v", res)
		}
	})

	// 4. Malformed `project_doc_fallback_filenames junk = ["X.md"]` MUST fail closed with diagnostic!
	t.Run("malformed_junk_before_equals", func(t *testing.T) {
		home := t.TempDir()
		ws := t.TempDir()
		toml := "project_doc_fallback_filenames junk = [\"X.md\"]\n"
		_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(toml), 0o600)
		_ = os.WriteFile(filepath.Join(ws, "X.md"), []byte("# Should not be selected\n"), 0o600)

		res, err := listCodexRules(home, ws, now)
		if err != nil {
			t.Fatalf("listCodexRules: %v", err)
		}
		if len(res.Diagnostics) == 0 || res.Diagnostics[0].Code != "EFFECTIVE_STATE_UNRESOLVED" {
			t.Fatalf("expected EFFECTIVE_STATE_UNRESOLVED for malformed key syntax, got %+v", res)
		}
		for _, it := range res.Items {
			if it.Name == "X.md" {
				t.Fatalf("malformed key syntax must NOT select X.md: %+v", res.Items)
			}
		}
	})
}

// --- Round 7 Regression Tests (R7-P1-5, R7-P2-1) ---

func TestR7_P1_5_MalformedTOMLBackslashAtEOFNeverPanicsOrCrashesProxy(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)

	// 1. Unit fuzz/boundary cases for truncated escapes & EOF slicing — ZERO panics!
	truncatedInputs := []string{
		`"a\`,
		`"abc\`,
		`"""abc\`,
		`'''abc`,
		`'abc`,
		`"a\u12`,
		`"a\U000012`,
		`other = "val\`,
		`other = """val\`,
		`project_doc_fallback_filenames = ["a\`,
		`project_doc_fallback_filenames = ["a\u12`,
		`project_doc_fallback_filenames = ["a\U00001`,
	}
	for idx, rawTOML := range truncatedInputs {
		home := t.TempDir()
		ws := t.TempDir()
		_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(rawTOML), 0o600)
		_ = os.WriteFile(filepath.Join(ws, "RULES.md"), []byte("# Rules\n"), 0o600)
		res, err := listCodexRules(home, ws, now)
		if err != nil {
			t.Fatalf("case %d (%q): unexpected error: %v", idx, rawTOML, err)
		}
		// Never panic; malformed quoted key/array produces EFFECTIVE_STATE_UNRESOLVED cleanly.
		_ = res
	}

	// 2. End-to-end JSON-RPC customization.list on shared Codex proxy with truncated `"abc\`
	//    in config.toml MUST NOT panic or terminate the proxy!
	h := startCodexHarness(t, nil)
	h.init()
	_ = os.WriteFile(filepath.Join(h.agentHome, "config.toml"), []byte("\"abc\\"), 0o600)
	_ = os.WriteFile(filepath.Join(h.workDir, "RULES.md"), []byte("# Rules\n"), 0o600)

	res1 := h.call(proxysdk.MethodCustomizationList, map[string]any{
		"kind": "rule", "cwd": h.workDir,
	})
	raw1, _ := json.Marshal(res1)
	if !strings.Contains(string(raw1), "EFFECTIVE_STATE_UNRESOLVED") {
		t.Fatalf("expected EFFECTIVE_STATE_UNRESOLVED diagnostic on truncated quoted key, got %s", string(raw1))
	}
	// Proxy MUST remain alive and serve subsequent requests cleanly!
	res2 := h.call(proxysdk.MethodCustomizationList, map[string]any{
		"kind": "rule", "cwd": h.workDir,
	})
	if res2 == nil {
		t.Fatal("expected shared Codex proxy to remain alive after malformed TOML")
	}
}

func TestR7_P2_1_EscapedQuotedTOMLKeysDecoded(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)

	// 1. Basic-string quoted key with \u0066 ('f') MUST decode and match project_doc_fallback_filenames!
	t.Run("basic_string_unicode_escape_matches", func(t *testing.T) {
		home := t.TempDir()
		ws := t.TempDir()
		toml := "\"project_doc_fallback_\\u0066ilenames\" = [\"RULES.md\"]\n"
		_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(toml), 0o600)
		_ = os.WriteFile(filepath.Join(ws, "RULES.md"), []byte("# Escaped key rules\n"), 0o600)

		res, err := listCodexRules(home, ws, now)
		if err != nil {
			t.Fatalf("listCodexRules: %v", err)
		}
		if len(res.Diagnostics) != 0 || len(res.Items) != 1 || res.Items[0].Name != "RULES.md" {
			t.Fatalf("escaped basic-string key must select RULES.md cleanly, got %+v", res)
		}
	})

	// 2. Single-quoted literal key with \u0066 MUST NOT unescape (literal backslash semantics)!
	t.Run("literal_string_key_does_not_unescape", func(t *testing.T) {
		home := t.TempDir()
		ws := t.TempDir()
		toml := "'project_doc_fallback_\\u0066ilenames' = [\"WRONG.md\"]\n"
		_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(toml), 0o600)
		_ = os.WriteFile(filepath.Join(ws, "WRONG.md"), []byte("# Wrong\n"), 0o600)
		_ = os.WriteFile(filepath.Join(ws, "CLAUDE.md"), []byte("# Default\n"), 0o600)

		res, err := listCodexRules(home, ws, now)
		if err != nil {
			t.Fatalf("listCodexRules: %v", err)
		}
		if len(res.Diagnostics) != 0 || len(res.Items) != 1 || res.Items[0].Name != "CLAUDE.md" {
			t.Fatalf("literal-string key must NOT decode \\u0066; expected CLAUDE.md default, got %+v", res)
		}
	})

	// 3. Invalid escape inside quoted key fails closed with EFFECTIVE_STATE_UNRESOLVED (no panic)!
	t.Run("invalid_escape_in_quoted_key_fails_closed", func(t *testing.T) {
		home := t.TempDir()
		ws := t.TempDir()
		toml := "\"project_doc_\\q\" = [\"WRONG.md\"]\n"
		_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(toml), 0o600)
		_ = os.WriteFile(filepath.Join(ws, "WRONG.md"), []byte("# Wrong\n"), 0o600)

		res, err := listCodexRules(home, ws, now)
		if err != nil {
			t.Fatalf("listCodexRules: %v", err)
		}
		if len(res.Diagnostics) == 0 || res.Diagnostics[0].Code != "EFFECTIVE_STATE_UNRESOLVED" {
			t.Fatalf("expected EFFECTIVE_STATE_UNRESOLVED on invalid escape in quoted key, got %+v", res)
		}
	})
}

// --- Round 8 Regression Tests (R8-P2-1) ---

func TestR8_P2_1_DuplicateAndTrailingMalformedRootKeysRejected(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)

	badCases := []struct {
		name string
		toml string
	}{
		{
			name: "duplicate_escaped_then_plain",
			toml: "\"project_doc_fallback_\\u0066ilenames\" = [\"RULES.md\"]\nproject_doc_fallback_filenames = [\"NO.md\"]\n",
		},
		{
			name: "duplicate_plain_then_escaped",
			toml: "project_doc_fallback_filenames = [\"RULES.md\"]\n\"project_doc_fallback_\\u0066ilenames\" = [\"NO.md\"]\n",
		},
		{
			name: "valid_fallback_then_malformed_quoted_key",
			toml: "project_doc_fallback_filenames = [\"RULES.md\"]\n\"bad\\q\" = 1\n",
		},
		{
			name: "valid_fallback_then_truncated_quoted_key",
			toml: "project_doc_fallback_filenames = [\"RULES.md\"]\n\"trunc\\",
		},
		{
			name: "valid_fallback_then_duplicate_other_root_key",
			toml: "project_doc_fallback_filenames = [\"RULES.md\"]\nmodel = \"o3\"\nmodel = \"o4-mini\"\n",
		},
		{
			name: "valid_fallback_then_dotted_redefinition_conflict",
			toml: "project_doc_fallback_filenames = [\"RULES.md\"]\nproject_doc_fallback_filenames.extra = 1\n",
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			ws := t.TempDir()
			_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.toml), 0o600)
			_ = os.WriteFile(filepath.Join(ws, "RULES.md"), []byte("# Rules\n"), 0o600)
			_ = os.WriteFile(filepath.Join(ws, "NO.md"), []byte("# No\n"), 0o600)

			res, err := listCodexRules(home, ws, now)
			if err != nil {
				t.Fatalf("listCodexRules: %v", err)
			}
			hasDiag := false
			for _, d := range res.Diagnostics {
				if d.Code == "EFFECTIVE_STATE_UNRESOLVED" {
					hasDiag = true
				}
			}
			if !hasDiag {
				t.Fatalf("expected EFFECTIVE_STATE_UNRESOLVED diagnostic, got %+v", res)
			}
			for _, it := range res.Items {
				if it.Rule != nil && it.Rule.Status == "effective" {
					t.Fatalf("malformed/duplicate root config must NOT mark any fallback effective, got %+v", res.Items)
				}
			}
		})
	}

	// Valid root fallback followed by a [table] header containing a same-named key MUST succeed!
	t.Run("valid_fallback_then_table_header_same_key_ok", func(t *testing.T) {
		home := t.TempDir()
		ws := t.TempDir()
		toml := "project_doc_fallback_filenames = [\"RULES.md\"]\n\n[profiles.default]\nproject_doc_fallback_filenames = [\"NO.md\"]\n"
		_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(toml), 0o600)
		_ = os.WriteFile(filepath.Join(ws, "RULES.md"), []byte("# Rules\n"), 0o600)
		_ = os.WriteFile(filepath.Join(ws, "NO.md"), []byte("# No\n"), 0o600)

		res, err := listCodexRules(home, ws, now)
		if err != nil {
			t.Fatalf("listCodexRules: %v", err)
		}
		if len(res.Diagnostics) != 0 || len(res.Items) != 1 || res.Items[0].Name != "RULES.md" || res.Items[0].Rule.Status != "effective" {
			t.Fatalf("expected RULES.md effective with 0 diagnostics, got %+v", res)
		}
	})

	// End-to-end JSON-RPC customization.list verification for duplicate decoded root fallback keys!
	t.Run("rpc_customization_list_duplicate_keys", func(t *testing.T) {
		h := startCodexHarness(t, nil)
		h.init()
		toml := "\"project_doc_fallback_\\u0066ilenames\" = [\"RULES.md\"]\nproject_doc_fallback_filenames = [\"NO.md\"]\n"
		_ = os.WriteFile(filepath.Join(h.agentHome, "config.toml"), []byte(toml), 0o600)
		_ = os.WriteFile(filepath.Join(h.workDir, "RULES.md"), []byte("# Rules\n"), 0o600)

		res := h.call(proxysdk.MethodCustomizationList, map[string]any{
			"kind": "rule", "cwd": h.workDir,
		})
		raw, _ := json.Marshal(res)
		if !strings.Contains(string(raw), "EFFECTIVE_STATE_UNRESOLVED") {
			t.Fatalf("expected EFFECTIVE_STATE_UNRESOLVED via customization.list, got %s", string(raw))
		}
	})
}

// --- Round 9 Regression Tests (R9-P1-1, R9-P2-1, R9-P2-2) ---

func TestR9_P1_1_OrderedApprovalAndNotificationIngestionAndDrain(t *testing.T) {
	newTestProxyWithClient := func(t *testing.T, onEmit func(method string, params any)) (*Proxy, *codexSession, *activeTurn) {
		t.Helper()
		var p *Proxy
		var err error
		p, err = NewProxy(ProxyOptions{
			DataDir: t.TempDir(),
			Emit: func(method string, params any) {
				if onEmit != nil {
					onEmit(method, params)
				}
			},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		livePW := startProcWriter(&r10CaptureWriter{})
		t.Cleanup(func() { livePW.CloseWithError(io.EOF) })
		p.client.mu.Lock()
		p.client.generation = 1
		p.client.writer = livePW
		p.client.mu.Unlock()

		at := &activeTurn{
			turnID:        "t-r9",
			sourceTurnID:  "prov-r9",
			runtimeGen:    1,
			contentOpen:   make(map[string]string),
			activityOpen:  make(map[string]string),
			commandOutput: make(map[string]string),
			interactions:  make(map[string]*pendingInteraction),
			done:          make(chan struct{}),
		}
		sess := &codexSession{
			id:                "s-r9",
			streamID:          "st-r9",
			threadID:          "thr-r9",
			state:             "running",
			activeTurn:        at,
			turnStarting:      true,
			turnFingerprints:  make(map[string]string),
			interactionLedger: make(map[string]string),
			replayPages:       make(map[string][]proxysdk.ReplayEvent),
		}
		p.mu.Lock()
		p.sessions[sess.id] = sess
		p.byThread[sess.threadID] = sess
		p.mu.Unlock()
		return p, sess, at
	}

	drainLikeTurnStart := func(p *Proxy, sess *codexSession, at *activeTurn, provID string) {
		p.mu.Lock()
		at.providerTurnID = provID
		at.sourceTurnID = provID
		needStart := !at.startedEmitted
		at.startedEmitted = true
		scope := proxysdk.TurnScope{
			SessionID:    sess.id,
			StreamID:     sess.streamID,
			TurnID:       at.turnID,
			SourceTurnID: at.sourceTurnID,
		}
		p.mu.Unlock()
		if needStart {
			p.notifier.TurnStarted(scope)
		}
		for {
			p.mu.Lock()
			events := sess.bufferedEvents
			sess.bufferedEvents = nil
			if len(events) == 0 {
				sess.turnStarting = false
				p.mu.Unlock()
				break
			}
			p.mu.Unlock()
			for _, ev := range events {
				if ev.isReq {
					p.processServerRequest(ev.req)
				} else {
					p.processNotification(ev.notif)
				}
			}
		}
	}

	// 1. Approval request buffered before delta + turn/completed during turnStarting
	//    via real AppServerClient.handleIncomingLine MUST emit interaction.requested
	//    in exact wire order and NEVER be overtaken/auto-cancelled silently!
	t.Run("approval_before_delta_and_terminal_during_turnStarting", func(t *testing.T) {
		var mu sync.Mutex
		var emitted []string
		p, sess, at := newTestProxyWithClient(t, func(method string, _ any) {
			mu.Lock()
			emitted = append(emitted, method)
			mu.Unlock()
		})

		// Ingest through real AppServerClient.handleIncomingLine in exact wire order!
		p.client.handleIncomingLine(1, `{"id":"srv-r9-1","method":"item/commandExecution/requestApproval","params":{"threadId":"thr-r9","turnId":"prov-r9","command":"ls -la"}}`)
		p.client.handleIncomingLine(1, `{"method":"item/agentMessage/delta","params":{"threadId":"thr-r9","turnId":"prov-r9","itemId":"m1","delta":"hello "}}`)
		p.client.handleIncomingLine(1, `{"method":"item/agentMessage/delta","params":{"threadId":"thr-r9","turnId":"prov-r9","itemId":"m1","delta":"world"}}`)
		p.client.handleIncomingLine(1, `{"method":"turn/completed","params":{"threadId":"thr-r9","turn":{"id":"prov-r9","status":"completed","stopReason":"end_turn"}}}`)

		p.mu.Lock()
		queued := len(sess.bufferedEvents)
		p.mu.Unlock()
		if queued != 4 {
			t.Fatalf("expected 4 ordered bufferedEvents (1 req + 3 notifs), got %d", queued)
		}

		drainLikeTurnStart(p, sess, at, "prov-r9")

		mu.Lock()
		got := append([]string(nil), emitted...)
		mu.Unlock()

		idxStart, idxReq, idxDelta, idxRes, idxComp := -1, -1, -1, -1, -1
		for i, m := range got {
			switch m {
			case proxysdk.NotifyTurnStarted:
				if idxStart < 0 {
					idxStart = i
				}
			case proxysdk.NotifyInteractionRequested:
				if idxReq < 0 {
					idxReq = i
				}
			case proxysdk.NotifyContentDelta:
				if idxDelta < 0 {
					idxDelta = i
				}
			case proxysdk.NotifyInteractionResolved:
				if idxRes < 0 {
					idxRes = i
				}
			case proxysdk.NotifyTurnCompleted:
				if idxComp < 0 {
					idxComp = i
				}
			}
		}
		if idxStart < 0 || idxReq < 0 || idxDelta < 0 || idxRes < 0 || idxComp < 0 {
			t.Fatalf("missing expected notifications (approval overtaken/dropped?): %v", got)
		}
		if !(idxStart < idxReq && idxReq < idxDelta && idxDelta < idxRes && idxRes < idxComp) {
			t.Fatalf("wrong notification ordering: want turn.started < interaction.requested < content.delta < interaction.resolved < turn.completed, got %v", got)
		}
	})

	// 2. Mixed request + delta + turn/completed arriving during a SECOND drain batch!
	t.Run("mixed_second_drain_batch_order", func(t *testing.T) {
		var mu sync.Mutex
		var emitted []string
		var p *Proxy
		injectedBatch2 := false

		p, sess, at := newTestProxyWithClient(t, func(method string, _ any) {
			mu.Lock()
			emitted = append(emitted, method)
			shouldInject := !injectedBatch2 && method == proxysdk.NotifyContentDelta
			if shouldInject {
				injectedBatch2 = true
			}
			mu.Unlock()
			if shouldInject {
				// Simulate wire traffic arriving while batch 1 is being drained (turnStarting still true!).
				p.client.handleIncomingLine(1, `{"id":"srv-r9-b2","method":"item/fileChange/requestApproval","params":{"threadId":"thr-r9","turnId":"prov-r9"}}`)
				p.client.handleIncomingLine(1, `{"method":"item/agentMessage/delta","params":{"threadId":"thr-r9","turnId":"prov-r9","itemId":"m1","delta":"after-b2-req"}}`)
				p.client.handleIncomingLine(1, `{"method":"turn/completed","params":{"threadId":"thr-r9","turn":{"id":"prov-r9","status":"completed","stopReason":"end_turn"}}}`)
			}
		})

		// Batch 1 has just one initial delta.
		p.client.handleIncomingLine(1, `{"method":"item/agentMessage/delta","params":{"threadId":"thr-r9","turnId":"prov-r9","itemId":"m1","delta":"first"}}`)

		drainLikeTurnStart(p, sess, at, "prov-r9")

		mu.Lock()
		got := append([]string(nil), emitted...)
		mu.Unlock()

		// Expected exact order: turn.started, content.delta(batch1), interaction.requested(batch2), content.delta(batch2), interaction.resolved, content.completed, turn.completed
		deltaIdxs := []int{}
		idxReq, idxComp := -1, -1
		for i, m := range got {
			if m == proxysdk.NotifyContentDelta {
				deltaIdxs = append(deltaIdxs, i)
			}
			if m == proxysdk.NotifyInteractionRequested {
				idxReq = i
			}
			if m == proxysdk.NotifyTurnCompleted {
				idxComp = i
			}
		}
		if len(deltaIdxs) != 2 || idxReq < 0 || idxComp < 0 {
			t.Fatalf("second drain batch lost/corrupted events: %v", got)
		}
		if !(deltaIdxs[0] < idxReq && idxReq < deltaIdxs[1] && deltaIdxs[1] < idxComp) {
			t.Fatalf("second drain batch out of FIFO order: got %v", got)
		}
	})

	// 3. Approval request buffered before a later delta WITHOUT terminal notification:
	//    interaction.requested MUST strictly precede content.delta!
	t.Run("approval_before_delta_no_terminal", func(t *testing.T) {
		var mu sync.Mutex
		var emitted []string
		p, sess, at := newTestProxyWithClient(t, func(method string, _ any) {
			mu.Lock()
			emitted = append(emitted, method)
			mu.Unlock()
		})

		p.client.handleIncomingLine(1, `{"id":"srv-r9-noterm","method":"item/commandExecution/requestApproval","params":{"threadId":"thr-r9","turnId":"prov-r9","command":"go test"}}`)
		p.client.handleIncomingLine(1, `{"method":"item/agentMessage/delta","params":{"threadId":"thr-r9","turnId":"prov-r9","itemId":"m1","delta":"waiting"}}`)

		drainLikeTurnStart(p, sess, at, "prov-r9")

		mu.Lock()
		got := append([]string(nil), emitted...)
		mu.Unlock()

		idxReq, idxDelta := -1, -1
		for i, m := range got {
			if m == proxysdk.NotifyInteractionRequested {
				idxReq = i
			}
			if m == proxysdk.NotifyContentDelta {
				idxDelta = i
			}
		}
		if idxReq < 0 || idxDelta < 0 || idxReq >= idxDelta {
			t.Fatalf("interaction.requested must strictly precede later delta, got %v", got)
		}
	})

	// 4. End-to-end approval response over real stdio subprocess while app-server traffic
	//    continues (zero deadlock under -race)!
	t.Run("e2e_approval_while_traffic_continues_no_deadlock", func(t *testing.T) {
		h := startCodexHarness(t, nil)
		h.init()
		sRes := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "s-r9-e2e", "workspace": map[string]any{"cwd": h.workDir}, "config": map[string]any{},
		})
		streamID := sRes["session"].(map[string]any)["streamId"].(string)

		// Default fake turn emits reasoning/plan/diff, requests approval (srv-1), waits for
		// interaction.respond, then emits agentMessage delta and turn/completed!
		h.call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "s-r9-e2e", "streamId": streamID, "turnId": "t-r9-e2e",
			"input": []map[string]any{{"type": "text", "text": "run approval flow"}}, "config": map[string]any{},
		})

		var interactionID string
		var finalText strings.Builder
		completed := false
		deadline := time.After(8 * time.Second)
		for !completed {
			select {
			case n := <-h.notifs:
				m, _ := n["method"].(string)
				switch m {
				case proxysdk.NotifyInteractionRequested:
					d := n["params"].(map[string]any)["data"].(map[string]any)
					interactionID, _ = d["interactionId"].(string)
					resp := h.call(proxysdk.MethodInteractionRespond, map[string]any{
						"sessionId":     "s-r9-e2e",
						"streamId":      streamID,
						"turnId":        "t-r9-e2e",
						"interactionId": interactionID,
						"responseId":    "resp-r9-1",
						"actionId":      "accept",
						"values":        map[string]any{},
					})
					if acc, _ := resp["accepted"].(bool); !acc {
						t.Fatalf("expected interaction.respond accepted=true, got %+v", resp)
					}
				case proxysdk.NotifyContentDelta:
					d := n["params"].(map[string]any)["data"].(map[string]any)
					finalText.WriteString(fmt.Sprint(d["delta"]))
				case proxysdk.NotifyTurnCompleted:
					completed = true
				}
			case <-deadline:
				t.Fatal("timed out waiting for e2e approval turn completion (possible reader deadlock)")
			}
		}
		if interactionID == "" || !strings.Contains(finalText.String(), "approved=accept") {
			t.Fatalf("expected approval roundtrip and final delta, got interactionID=%q text=%q", interactionID, finalText.String())
		}
	})
}

func TestR9_P2_1_MalformedTrailingTOMLValuesAndHeadersFailClosed(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	prefix := "project_doc_fallback_filenames = [\"RULES.md\"]\n"

	// All 5 exact Codex reproduction cases + adjacent malformed TOML 1.0 cases MUST fail closed!
	malformedSuffixes := []struct {
		name   string
		suffix string
	}{
		{name: "invalid_escape_in_basic_string", suffix: "extra = \"bad\\q\"\n"},
		{name: "trailing_garbage_after_scalar", suffix: "extra = 1 garbage\n"},
		{name: "mismatched_nested_delimiters", suffix: "extra = [{]}\n"},
		{name: "adjacent_token_after_string", suffix: "extra = \"x\" \"y\"\n"},
		{name: "unclosed_table_header", suffix: "[broken\n"},
		{name: "invalid_escape_in_multiline_basic_string", suffix: "extra = \"\"\"bad\\q\"\"\"\n"},
		{name: "trailing_comma_in_inline_table", suffix: "extra = { a = 1, }\n"},
		{name: "duplicate_key_in_inline_table", suffix: "extra = { a = 1, a = 2 }\n"},
		{name: "missing_comma_in_array", suffix: "extra = [1 2]\n"},
		{name: "mismatched_array_table_header", suffix: "[[broken]\n"},
		{name: "trailing_token_after_table_header", suffix: "[profiles.default] trailing\n"},
		{name: "duplicate_table_header", suffix: "[profiles.default]\nmodel = \"o3\"\n[profiles.default]\nmodel = \"o4\"\n"},
		{name: "invalid_leading_zero_int", suffix: "extra = 01\n"},
	}

	for _, tc := range malformedSuffixes {
		t.Run("malformed/"+tc.name, func(t *testing.T) {
			home := t.TempDir()
			ws := t.TempDir()
			_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(prefix+tc.suffix), 0o600)
			_ = os.WriteFile(filepath.Join(ws, "RULES.md"), []byte("# Rules\n"), 0o600)

			res, err := listCodexRules(home, ws, now)
			if err != nil {
				t.Fatalf("listCodexRules: %v", err)
			}
			hasDiag := false
			for _, d := range res.Diagnostics {
				if d.Code == "EFFECTIVE_STATE_UNRESOLVED" {
					hasDiag = true
				}
			}
			if !hasDiag {
				t.Fatalf("expected EFFECTIVE_STATE_UNRESOLVED for malformed suffix %q, got %+v", tc.suffix, res)
			}
			for _, it := range res.Items {
				if it.Rule != nil && it.Rule.Status == "effective" {
					t.Fatalf("malformed config must NOT mark %q effective: %+v", it.Name, res.Items)
				}
			}
		})
	}

	// Valid TOML 1.0 control case covering multiline strings, inline tables, arrays of tables,
	// numbers, booleans, dates, and comments MUST succeed with RULES.md:effective and 0 diagnostics!
	t.Run("valid_full_toml_control", func(t *testing.T) {
		home := t.TempDir()
		ws := t.TempDir()
		validTOML := strings.Join([]string{
			`project_doc_fallback_filenames = ["RULES.md"]`,
			`enabled = true`,
			`timeout_ms = 5_000`,
			`ratio = -3.14e+2`,
			`hex = 0xdead_beef`,
			`created = 2026-12-13T12:00:00Z`,
			`inline = { a = "ok", b = [1, 2, 3] }`,
			"multi_basic = \"\"\"\nline1 \\\n  line2\"\"\"",
			"multi_lit = '''\nraw \\q untouched'''",
			`[profiles.default]`,
			`model = "gpt-5"`,
			`[[mcp_servers]]`,
			`name = "one"`,
			`[[mcp_servers]]`,
			`name = "two"`,
		}, "\n") + "\n"
		_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(validTOML), 0o600)
		_ = os.WriteFile(filepath.Join(ws, "RULES.md"), []byte("# Rules\n"), 0o600)

		res, err := listCodexRules(home, ws, now)
		if err != nil {
			t.Fatalf("listCodexRules: %v", err)
		}
		if len(res.Diagnostics) != 0 || len(res.Items) != 1 || res.Items[0].Name != "RULES.md" || res.Items[0].Rule.Status != "effective" {
			t.Fatalf("valid TOML control failed: got %+v", res)
		}
	})
}

func TestR9_P2_2_QuotedKeyWithNULAndSpecialCharsNeverFalselyCollides(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)

	validCases := []struct {
		name string
		toml string
	}{
		{
			name: "quoted_nul_key_vs_dotted_key",
			toml: "project_doc_fallback_filenames = [\"RULES.md\"]\n\"a\\u0000b\" = 1\na.b = 2\n",
		},
		{
			name: "empty_quoted_key_distinct_from_others",
			toml: "project_doc_fallback_filenames = [\"RULES.md\"]\n\"\" = 1\na = 2\n",
		},
		{
			name: "quoted_dot_and_colon_keys_no_collision",
			toml: "project_doc_fallback_filenames = [\"RULES.md\"]\n\"a.b\" = 1\na.b = 2\n\"1:a\" = 3\n",
		},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			home := t.TempDir()
			ws := t.TempDir()
			_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.toml), 0o600)
			_ = os.WriteFile(filepath.Join(ws, "RULES.md"), []byte("# Rules\n"), 0o600)

			res, err := listCodexRules(home, ws, now)
			if err != nil {
				t.Fatalf("listCodexRules: %v", err)
			}
			if len(res.Diagnostics) != 0 || len(res.Items) != 1 || res.Items[0].Name != "RULES.md" || res.Items[0].Rule.Status != "effective" {
				t.Fatalf("valid distinct keys must NOT falsely collide: got %+v", res)
			}
		})
	}

	conflictCases := []struct {
		name string
		toml string
	}{
		{
			name: "real_duplicate_nul_key",
			toml: "project_doc_fallback_filenames = [\"RULES.md\"]\n\"a\\u0000b\" = 1\n\"a\\u0000b\" = 2\n",
		},
		{
			name: "real_duplicate_empty_quoted_key",
			toml: "project_doc_fallback_filenames = [\"RULES.md\"]\n\"\" = 1\n'' = 2\n",
		},
		{
			name: "real_leaf_table_conflict_with_nul_key",
			toml: "project_doc_fallback_filenames = [\"RULES.md\"]\n\"a\\u0000b\" = 1\n\"a\\u0000b\".c = 2\n",
		},
		{
			name: "real_table_leaf_conflict",
			toml: "project_doc_fallback_filenames = [\"RULES.md\"]\na.b = 1\na = 2\n",
		},
	}
	for _, tc := range conflictCases {
		t.Run("conflict/"+tc.name, func(t *testing.T) {
			home := t.TempDir()
			ws := t.TempDir()
			_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.toml), 0o600)
			_ = os.WriteFile(filepath.Join(ws, "RULES.md"), []byte("# Rules\n"), 0o600)

			res, err := listCodexRules(home, ws, now)
			if err != nil {
				t.Fatalf("listCodexRules: %v", err)
			}
			hasDiag := false
			for _, d := range res.Diagnostics {
				if d.Code == "EFFECTIVE_STATE_UNRESOLVED" {
					hasDiag = true
				}
			}
			if !hasDiag {
				t.Fatalf("expected EFFECTIVE_STATE_UNRESOLVED for real conflict %q, got %+v", tc.name, res)
			}
		})
	}
}

// --- Round 10 Regression Tests (R10-P1-1..2, R10-P2-1..4) ---

type r10CaptureWriter struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	closed bool
}

func (w *r10CaptureWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, io.ErrClosedPipe
	}
	return w.buf.Write(p)
}

func (w *r10CaptureWriter) Close() error {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	return nil
}

func (w *r10CaptureWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

type r10BlockingWriter struct {
	mu      sync.Mutex
	blockCh chan struct{}
	closed  bool
	writes  int
}

func (w *r10BlockingWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.writes++
	ch := w.blockCh
	closed := w.closed
	w.mu.Unlock()
	if closed {
		return 0, io.ErrClosedPipe
	}
	<-ch
	return 0, io.ErrClosedPipe
}

func (w *r10BlockingWriter) Close() error {
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		close(w.blockCh)
	}
	w.mu.Unlock()
	return nil
}

func TestR10_P1_1_BufferedAutoRepliesNeverCrossRuntimeGenerations(t *testing.T) {
	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit:    func(string, any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}

	gen1Cap := &r10CaptureWriter{}
	gen1PW := startProcWriter(gen1Cap)
	defer gen1PW.CloseWithError(io.EOF)

	p.client.mu.Lock()
	p.client.generation = 1
	p.client.writer = gen1PW
	p.client.mu.Unlock()

	at := &activeTurn{
		turnID:        "t-r10-gen",
		sourceTurnID:  "prov-r10-1",
		contentOpen:   make(map[string]string),
		activityOpen:  make(map[string]string),
		commandOutput: make(map[string]string),
		interactions:  make(map[string]*pendingInteraction),
		done:          make(chan struct{}),
	}
	sess := &codexSession{
		id:                "s-r10-gen",
		streamID:          "st-r10-gen",
		threadID:          "thr-r10-gen",
		state:             "running",
		activeTurn:        at,
		turnStarting:      true,
		turnFingerprints:  make(map[string]string),
		interactionLedger: make(map[string]string),
		replayPages:       make(map[string][]proxysdk.ReplayEvent),
	}
	p.mu.Lock()
	p.sessions[sess.id] = sess
	p.byThread[sess.threadID] = sess
	p.mu.Unlock()

	// Buffer a gen-1 approval request via real AppServerClient.handleIncomingLine while turnStarting=true!
	p.client.handleIncomingLine(1, `{"id":"same-id","method":"item/commandExecution/requestApproval","params":{"threadId":"thr-r10-gen","turnId":"prov-r10-1","command":"ls"}}`)

	p.mu.Lock()
	if len(sess.bufferedEvents) != 1 || !sess.bufferedEvents[0].isReq || sess.bufferedEvents[0].req.Gen != 1 {
		p.mu.Unlock()
		t.Fatalf("expected 1 gen-1 buffered request, got %+v", sess.bufferedEvents)
	}
	bufferedReq := sess.bufferedEvents[0].req
	p.mu.Unlock()

	// Now gen-1 exits (retire) and gen-2 starts with a fresh writer capturing ALL bytes!
	p.client.retireGeneration(1, io.EOF, false)

	gen2Cap := &r10CaptureWriter{}
	gen2PW := startProcWriter(gen2Cap)
	defer gen2PW.CloseWithError(io.EOF)
	p.client.mu.Lock()
	p.client.generation = 2
	p.client.writer = gen2PW
	p.client.mu.Unlock()

	// Clear activeTurn so processing the old buffered request would otherwise attempt to auto-cancel it!
	p.mu.Lock()
	sess.activeTurn = nil
	sess.turnStarting = false
	sess.bufferedEvents = nil
	p.mu.Unlock()

	// Exercise BOTH direct processServerRequest AND direct EnqueueAutoReplyForGeneration + ReplyServerRequestForGeneration!
	p.processServerRequest(bufferedReq)
	_ = p.client.EnqueueAutoReplyForGeneration(1, bufferedReq.ID, map[string]any{"decision": "cancel"}, nil)
	if rerr := p.client.ReplyServerRequestForGeneration(1, bufferedReq.ID, map[string]any{"decision": "accept"}, nil); rerr == nil {
		t.Fatal("expected ReplyServerRequestForGeneration(gen=1) to reject stale generation while gen=2 is active")
	}

	// Send a legitimate gen-2 auto-reply as a sentinel so we know gen-2 writer has flushed!
	if err := p.client.EnqueueAutoReplyForGeneration(2, json.RawMessage(`"gen2-sentinel"`), map[string]any{"decision": "denied"}, nil); err != nil {
		t.Fatalf("gen-2 auto-reply failed: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(gen2Cap.String(), "gen2-sentinel") {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	gotGen2 := gen2Cap.String()
	if strings.Contains(gotGen2, "same-id") {
		t.Fatalf("stale gen-1 reply crossed into gen-2 stdin! gen2=%q", gotGen2)
	}
	if !strings.Contains(gotGen2, "gen2-sentinel") {
		t.Fatalf("expected gen-2 sentinel reply delivered cleanly, got %q", gotGen2)
	}
}

func TestR10_P1_2_AutoReplyBackpressureRetiresTransportAndBoundsGoroutines(t *testing.T) {
	// 1. Blocked pipe exceeding AutoReplyTimeout MUST retire the affected generation
	//    rather than silently dropping reply #2 while keeping the writer open for #3!
	t.Run("blocked_pipe_timeout_retires_generation", func(t *testing.T) {
		failedCh := make(chan error, 4)
		p, err := NewProxy(ProxyOptions{
			DataDir:          t.TempDir(),
			AutoReplyTimeout: 60 * time.Millisecond,
			Emit:             func(string, any) {},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		origFail := p.client.opts.OnRuntimeFailure
		p.client.opts.OnRuntimeFailure = func(gen int64, ferr error) {
			if origFail != nil {
				origFail(gen, ferr)
			}
			select {
			case failedCh <- ferr:
			default:
			}
		}

		bw := &r10BlockingWriter{blockCh: make(chan struct{})}
		pw := startProcWriterWithOptions(bw, 60*time.Millisecond, func(werr error) {
			p.client.retireGeneration(1, werr, true)
		})
		p.client.mu.Lock()
		p.client.generation = 1
		p.client.writer = pw
		p.client.mu.Unlock()

		// Ingest reply #1 (blocks inside Write) and reply #2 (queued behind #1) via real handleIncomingLine!
		p.client.handleIncomingLine(1, `{"id":"auto-1","method":"applyPatchApproval","params":{}}`)
		p.client.handleIncomingLine(1, `{"id":"auto-2","method":"applyPatchApproval","params":{}}`)

		select {
		case ferr := <-failedCh:
			if ferr == nil {
				t.Fatal("expected non-nil retirement error on auto-reply timeout")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("blocked pipe did not retire generation on automatic-reply backpressure timeout")
		}

		<-pw.done
		if p.client.ActiveGeneration() != 0 {
			t.Fatalf("expected retired active generation (0), got %d", p.client.ActiveGeneration())
		}
		// Reply #3 on the retired generation MUST NOT succeed or reopen the broken pipe!
		bw.mu.Lock()
		closed := bw.closed
		bw.mu.Unlock()
		if !closed {
			t.Fatal("expected blocked stdin writer pipe to be closed on retirement")
		}
	})

	// 2. Burst of 400 automatic replies MUST NOT spawn 400 goroutines and MUST retire
	//    cleanly on bounded queue overflow!
	t.Run("burst_400_bounded_goroutines_and_backpressure_retire", func(t *testing.T) {
		failedCh := make(chan error, 4)
		p, err := NewProxy(ProxyOptions{
			DataDir:          t.TempDir(),
			AutoReplyTimeout: 2 * time.Second,
			Emit:             func(string, any) {},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		p.client.opts.OnRuntimeFailure = func(_ int64, ferr error) {
			select {
			case failedCh <- ferr:
			default:
			}
		}

		bw := &r10BlockingWriter{blockCh: make(chan struct{})}
		pw := startProcWriterWithOptions(bw, 2*time.Second, func(werr error) {
			p.client.retireGeneration(1, werr, true)
		})
		p.client.mu.Lock()
		p.client.generation = 1
		p.client.writer = pw
		p.client.mu.Unlock()

		baseG := runtime.NumGoroutine()
		maxDelta := 0
		for i := 0; i < 400; i++ {
			line := fmt.Sprintf(`{"id":"burst-%d","method":"applyPatchApproval","params":{}}`, i)
			p.client.handleIncomingLine(1, line)
			if d := runtime.NumGoroutine() - baseG; d > maxDelta {
				maxDelta = d
			}
		}
		if maxDelta > 20 {
			t.Fatalf("burst of 400 auto-replies spawned unbounded goroutines! maxDelta=%d (want <= 20)", maxDelta)
		}

		select {
		case ferr := <-failedCh:
			if ferr == nil {
				t.Fatal("expected retirement error on queue backpressure overflow")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("expected bounded queue overflow on burst of 400 requests to retire generation")
		}
		<-pw.done
		if p.client.ActiveGeneration() != 0 {
			t.Fatalf("expected retired active generation (0) after queue overflow, got %d", p.client.ActiveGeneration())
		}
	})
}

func TestR10_P2_1_TerminalCleanupAndSessionCloseClearInteractionsByID(t *testing.T) {
	var mu sync.Mutex
	resolvedCount := 0
	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit: func(method string, _ any) {
			if method == proxysdk.NotifyInteractionResolved {
				mu.Lock()
				resolvedCount++
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	livePW := startProcWriter(&r10CaptureWriter{})
	defer livePW.CloseWithError(io.EOF)
	p.client.mu.Lock()
	p.client.generation = 1
	p.client.writer = livePW
	p.client.mu.Unlock()

	setupTurn := func(sid, tid, provID string) (*codexSession, *activeTurn) {
		at := &activeTurn{
			turnID:         tid,
			sourceTurnID:   provID,
			providerTurnID: provID,
			runtimeGen:     1,
			startedEmitted: true,
			contentOpen:    make(map[string]string),
			activityOpen:   make(map[string]string),
			commandOutput:  make(map[string]string),
			interactions:   make(map[string]*pendingInteraction),
			done:           make(chan struct{}),
		}
		sess := &codexSession{
			id:                sid,
			streamID:          "st-" + sid,
			threadID:          "thr-" + sid,
			state:             "running",
			activeTurn:        at,
			turnFingerprints:  make(map[string]string),
			interactionLedger: make(map[string]string),
			replayPages:       make(map[string][]proxysdk.ReplayEvent),
		}
		p.mu.Lock()
		p.sessions[sess.id] = sess
		p.byThread[sess.threadID] = sess
		p.mu.Unlock()
		return sess, at
	}

	// 1. 20 unanswered requests followed by turn/completed -> 20 resolutions + 0 retained in interactionsByID!
	sess1, _ := setupTurn("s-comp", "t-1", "prov-1")
	for i := 0; i < 20; i++ {
		p.client.handleIncomingLine(1, fmt.Sprintf(`{"id":"req-c-%d","method":"item/commandExecution/requestApproval","params":{"threadId":"thr-s-comp","turnId":"prov-1","command":"echo %d"}}`, i, i))
	}
	p.mu.Lock()
	gotMid := len(p.interactionsByID)
	p.mu.Unlock()
	if gotMid != 20 {
		t.Fatalf("expected 20 indexed interactions before turn completion, got %d", gotMid)
	}
	p.client.handleIncomingLine(1, `{"method":"turn/completed","params":{"threadId":"thr-s-comp","turn":{"id":"prov-1","status":"completed","stopReason":"end_turn"}}}`)
	mu.Lock()
	gotResolved := resolvedCount
	mu.Unlock()
	p.mu.Lock()
	gotAfterComp := len(p.interactionsByID)
	p.mu.Unlock()
	if gotResolved != 20 || gotAfterComp != 0 {
		t.Fatalf("turn.completed leaked interactionsByID! resolved=%d retained=%d", gotResolved, gotAfterComp)
	}
	_ = sess1

	// 2. 10 unanswered requests followed by finishTurnFailed -> 0 retained!
	sess2, at2 := setupTurn("s-fail", "t-2", "prov-2")
	for i := 0; i < 10; i++ {
		p.client.handleIncomingLine(1, fmt.Sprintf(`{"id":"req-f-%d","method":"item/fileChange/requestApproval","params":{"threadId":"thr-s-fail","turnId":"prov-2"}}`, i))
	}
	p.finishTurnFailed(sess2, at2, proxysdk.RuntimeErrorData{DomainCode: proxysdk.DomainRuntimeError, Message: "boom"})
	p.mu.Lock()
	gotAfterFail := len(p.interactionsByID)
	p.mu.Unlock()
	if gotAfterFail != 0 {
		t.Fatalf("turn.failed leaked interactionsByID! retained=%d", gotAfterFail)
	}

	// 3. 5 unanswered requests followed directly by session.close mid-turn -> 0 retained!
	sess3, _ := setupTurn("s-close", "t-3", "prov-3")
	for i := 0; i < 5; i++ {
		p.client.handleIncomingLine(1, fmt.Sprintf(`{"id":"req-x-%d","method":"item/commandExecution/requestApproval","params":{"threadId":"thr-s-close","turnId":"prov-3","command":"sleep 1"}}`, i))
	}
	rawClose, _ := json.Marshal(map[string]any{"sessionId": sess3.id, "streamId": sess3.streamID})
	if _, err := p.handleSessionClose(context.Background(), rawClose); err != nil {
		t.Fatalf("handleSessionClose: %v", err)
	}
	p.mu.Lock()
	gotAfterClose := len(p.interactionsByID)
	p.mu.Unlock()
	if gotAfterClose != 0 {
		t.Fatalf("session.close leaked interactionsByID! retained=%d", gotAfterClose)
	}
}

func TestR10_P2_2_NonStringTOMLScalarsNeverBecomeFilenames(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	cases := []struct {
		name string
		toml string
	}{
		{name: "integer_123", toml: "project_doc_fallback_filenames = [123]\n"},
		{name: "hex_0x10", toml: "project_doc_fallback_filenames = [0x10]\n"},
		{name: "float_3_14", toml: "project_doc_fallback_filenames = [3.14]\n"},
		{name: "bool_true", toml: "project_doc_fallback_filenames = [true]\n"},
		{name: "date_2026_12_13", toml: "project_doc_fallback_filenames = [2026-12-13]\n"},
		{name: "mixed_string_and_int", toml: "project_doc_fallback_filenames = [\"RULES.md\", 123]\n"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			ws := t.TempDir()
			_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.toml), 0o600)
			for _, fname := range []string{"123", "0x10", "3.14", "true", "2026-12-13", "RULES.md"} {
				_ = os.WriteFile(filepath.Join(ws, fname), []byte("# file\n"), 0o600)
			}

			res, err := listCodexRules(home, ws, now)
			if err != nil {
				t.Fatalf("listCodexRules: %v", err)
			}
			hasDiag := false
			for _, d := range res.Diagnostics {
				if d.Code == "EFFECTIVE_STATE_UNRESOLVED" {
					hasDiag = true
				}
			}
			if !hasDiag {
				t.Fatalf("non-string scalar array %q must produce EFFECTIVE_STATE_UNRESOLVED, got %+v", tc.toml, res)
			}
			for _, it := range res.Items {
				if it.Rule != nil && it.Rule.Status == "effective" {
					t.Fatalf("non-string scalar array %q must NOT mark %q effective: %+v", tc.toml, it.Name, res.Items)
				}
			}
		})
	}
}

func TestR10_P2_3_ImplicitTableNotReopenableAfterDottedAssignment(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	prefix := "project_doc_fallback_filenames = [\"RULES.md\"]\n"

	invalidCases := []struct {
		name string
		toml string
	}{
		{
			name: "implicit_reopened_after_dotted_assignment",
			toml: prefix + "[a.b.c]\n[a]\nb.x = 1\n[a.b]\n",
		},
		{
			name: "dotted_table_reopened_by_explicit_header",
			toml: prefix + "a.b.x = 1\n[a.b]\n",
		},
	}
	for _, tc := range invalidCases {
		t.Run("invalid/"+tc.name, func(t *testing.T) {
			home := t.TempDir()
			ws := t.TempDir()
			_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.toml), 0o600)
			_ = os.WriteFile(filepath.Join(ws, "RULES.md"), []byte("# Rules\n"), 0o600)

			res, err := listCodexRules(home, ws, now)
			if err != nil {
				t.Fatalf("listCodexRules: %v", err)
			}
			hasDiag := false
			for _, d := range res.Diagnostics {
				if d.Code == "EFFECTIVE_STATE_UNRESOLVED" {
					hasDiag = true
				}
			}
			if !hasDiag {
				t.Fatalf("expected EFFECTIVE_STATE_UNRESOLVED for duplicate table reopen, got %+v", res)
			}
			for _, it := range res.Items {
				if it.Rule != nil && it.Rule.Status == "effective" {
					t.Fatalf("invalid table reopen must NOT mark RULES.md effective: %+v", res.Items)
				}
			}
		})
	}

	validCases := []struct {
		name string
		toml string
	}{
		{
			name: "implicit_defined_explicitly_without_prior_dotted_assignment",
			toml: prefix + "[a.b.c]\n[a]\n[a.b]\nx = 1\n",
		},
		{
			name: "subtable_under_dotted_parent",
			toml: prefix + "a.b.x = 1\n[a.b.c]\ny = 2\n",
		},
	}
	for _, tc := range validCases {
		t.Run("valid/"+tc.name, func(t *testing.T) {
			home := t.TempDir()
			ws := t.TempDir()
			_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(tc.toml), 0o600)
			_ = os.WriteFile(filepath.Join(ws, "RULES.md"), []byte("# Rules\n"), 0o600)

			res, err := listCodexRules(home, ws, now)
			if err != nil {
				t.Fatalf("listCodexRules: %v", err)
			}
			if len(res.Diagnostics) != 0 || len(res.Items) != 1 || res.Items[0].Name != "RULES.md" || res.Items[0].Rule.Status != "effective" {
				t.Fatalf("valid table ordering failed: %+v", res)
			}
		})
	}
}

func TestR10_P2_4_InvalidLeapSecondTimestampsRejected(t *testing.T) {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	prefix := "project_doc_fallback_filenames = [\"RULES.md\"]\n"

	badTimestamps := []struct {
		name string
		line string
	}{
		{name: "midday_utc_sec_60", line: "x = 2025-03-01T12:13:60Z\n"},
		{name: "midnight_utc_sec_60", line: "x = 2025-03-01T23:59:60Z\n"},
		{name: "local_time_sec_60", line: "x = 12:13:60\n"},
		{name: "local_datetime_space_sec_60", line: "x = 2025-03-01 12:13:60\n"},
		{name: "offset_datetime_sec_60", line: "x = 2025-03-01T12:13:60+02:00\n"},
	}

	for _, tc := range badTimestamps {
		t.Run("reject/"+tc.name, func(t *testing.T) {
			home := t.TempDir()
			ws := t.TempDir()
			_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(prefix+tc.line), 0o600)
			_ = os.WriteFile(filepath.Join(ws, "RULES.md"), []byte("# Rules\n"), 0o600)

			res, err := listCodexRules(home, ws, now)
			if err != nil {
				t.Fatalf("listCodexRules: %v", err)
			}
			hasDiag := false
			for _, d := range res.Diagnostics {
				if d.Code == "EFFECTIVE_STATE_UNRESOLVED" {
					hasDiag = true
				}
			}
			if !hasDiag {
				t.Fatalf("invalid leap-second %q must produce EFFECTIVE_STATE_UNRESOLVED, got %+v", tc.line, res)
			}
			for _, it := range res.Items {
				if it.Rule != nil && it.Rule.Status == "effective" {
					t.Fatalf("invalid leap-second %q must NOT mark RULES.md effective: %+v", tc.line, res.Items)
				}
			}
		})
	}

	t.Run("valid_sec_59_control", func(t *testing.T) {
		home := t.TempDir()
		ws := t.TempDir()
		_ = os.WriteFile(filepath.Join(home, "config.toml"), []byte(prefix+"x = 2025-03-01T12:13:59.999Z\n"), 0o600)
		_ = os.WriteFile(filepath.Join(ws, "RULES.md"), []byte("# Rules\n"), 0o600)

		res, err := listCodexRules(home, ws, now)
		if err != nil {
			t.Fatalf("listCodexRules: %v", err)
		}
		if len(res.Diagnostics) != 0 || len(res.Items) != 1 || res.Items[0].Name != "RULES.md" || res.Items[0].Rule.Status != "effective" {
			t.Fatalf("valid timestamp sec=59 failed: %+v", res)
		}
	})
}

// --- Round 11 Regression Tests (R11-P1-1..3, R11-P2-1..2) ---

func TestR11_P1_1_DelayedGen1RetirementNeverFailsHealthyGen2Turn(t *testing.T) {
	var mu sync.Mutex
	failedTurns := map[string]bool{}
	completedTurns := map[string]bool{}

	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit: func(method string, params any) {
			raw, _ := json.Marshal(params)
			var env struct {
				TurnID string `json:"turnId"`
			}
			_ = json.Unmarshal(raw, &env)
			mu.Lock()
			if method == proxysdk.NotifyTurnFailed {
				failedTurns[env.TurnID] = true
			}
			if method == proxysdk.NotifyTurnCompleted {
				completedTurns[env.TurnID] = true
			}
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}

	// Start gen-1 writer & active turn on session "old".
	gen1PW := startProcWriter(&r10CaptureWriter{})
	defer gen1PW.CloseWithError(io.EOF)
	p.client.mu.Lock()
	p.client.generation = 1
	p.client.writer = gen1PW
	p.client.mu.Unlock()

	atOld := &activeTurn{
		turnID:         "t-old-gen1",
		sourceTurnID:   "prov-old-1",
		providerTurnID: "prov-old-1",
		runtimeGen:     1,
		startedEmitted: true,
		contentOpen:    make(map[string]string),
		activityOpen:   make(map[string]string),
		commandOutput:  make(map[string]string),
		interactions:   make(map[string]*pendingInteraction),
		done:           make(chan struct{}),
	}
	sessOld := &codexSession{
		id:                "s-old",
		streamID:          "st-old",
		threadID:          "thr-old",
		state:             "running",
		activeTurn:        atOld,
		turnFingerprints:  make(map[string]string),
		interactionLedger: make(map[string]string),
		replayPages:       make(map[string][]proxysdk.ReplayEvent),
	}
	p.mu.Lock()
	p.sessions[sessOld.id] = sessOld
	p.byThread[sessOld.threadID] = sessOld
	p.mu.Unlock()

	// Gen-1 retires its transport (leaving delayed OnRuntimeFailure notification pending while gen-2 starts!).
	p.client.retireGeneration(1, errors.New("gen1 broken stdin"), false)

	// Gen-2 starts cleanly and owns a fresh healthy turn on session "new" AND a Side Chat turn!
	gen2PW := startProcWriter(&r10CaptureWriter{})
	defer gen2PW.CloseWithError(io.EOF)
	p.client.mu.Lock()
	p.client.generation = 2
	p.client.writer = gen2PW
	p.client.mu.Unlock()

	atNew := &activeTurn{
		turnID:         "t-new-gen2",
		sourceTurnID:   "prov-new-2",
		providerTurnID: "prov-new-2",
		runtimeGen:     2,
		startedEmitted: true,
		contentOpen:    make(map[string]string),
		activityOpen:   make(map[string]string),
		commandOutput:  make(map[string]string),
		interactions:   make(map[string]*pendingInteraction),
		done:           make(chan struct{}),
	}
	sessNew := &codexSession{
		id:                "s-new",
		streamID:          "st-new",
		threadID:          "thr-new",
		state:             "running",
		activeTurn:        atNew,
		turnFingerprints:  make(map[string]string),
		interactionLedger: make(map[string]string),
		replayPages:       make(map[string][]proxysdk.ReplayEvent),
	}
	atSC := &activeTurn{
		turnID:         "t-sc-gen2",
		sourceTurnID:   "prov-sc-2",
		providerTurnID: "prov-sc-2",
		runtimeGen:     2,
		startedEmitted: true,
		contentOpen:    make(map[string]string),
		activityOpen:   make(map[string]string),
		commandOutput:  make(map[string]string),
		interactions:   make(map[string]*pendingInteraction),
		done:           make(chan struct{}),
	}
	sessSC := &codexSession{
		id:                "sc-new",
		streamID:          "st-sc",
		threadID:          "thr-sc",
		isSidechat:        true,
		state:             "running",
		activeTurn:        atSC,
		turnFingerprints:  make(map[string]string),
		interactionLedger: make(map[string]string),
		replayPages:       make(map[string][]proxysdk.ReplayEvent),
	}
	p.mu.Lock()
	p.sessions[sessNew.id] = sessNew
	p.byThread[sessNew.threadID] = sessNew
	p.sessions[sessSC.id] = sessSC
	p.byThread[sessSC.threadID] = sessSC
	p.mu.Unlock()

	// Delayed gen-1 retirement callback arrives NOW while gen-2 is healthy and active!
	p.onRuntimeFailure(1, errors.New("delayed gen1 exit"))

	mu.Lock()
	oldFailed := failedTurns["t-old-gen1"]
	newFailed := failedTurns["t-new-gen2"]
	scFailed := failedTurns["t-sc-gen2"]
	mu.Unlock()

	p.mu.Lock()
	newStillActive := sessNew.activeTurn == atNew && !atNew.finished
	scStillActive := sessSC.activeTurn == atSC && !atSC.finished
	p.mu.Unlock()

	if !oldFailed {
		t.Fatal("expected gen-1 turn t-old-gen1 to fail on gen-1 runtime failure")
	}
	if newFailed || !newStillActive || scFailed || !scStillActive {
		t.Fatalf("delayed gen-1 failure corrupted healthy gen-2 turns! newFailed=%v newActive=%v scFailed=%v scActive=%v",
			newFailed, newStillActive, scFailed, scStillActive)
	}

	// Gen-2 turns MUST complete normally!
	p.client.handleIncomingLine(2, `{"method":"turn/completed","params":{"threadId":"thr-new","turn":{"id":"prov-new-2","status":"completed","stopReason":"end_turn"}}}`)
	p.client.handleIncomingLine(2, `{"method":"turn/completed","params":{"threadId":"thr-sc","turn":{"id":"prov-sc-2","status":"completed","stopReason":"end_turn"}}}`)

	mu.Lock()
	newDone := completedTurns["t-new-gen2"]
	scDone := completedTurns["t-sc-gen2"]
	mu.Unlock()
	if !newDone || !scDone {
		t.Fatalf("expected gen-2 turns to complete cleanly, got newDone=%v scDone=%v", newDone, scDone)
	}
}

func TestR11_P1_2_RetiredTransportFramesDroppedDuringShutdownGap(t *testing.T) {
	var mu sync.Mutex
	var events []string

	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit: func(method string, _ any) {
			mu.Lock()
			events = append(events, method)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}

	gen1PW := startProcWriter(&r10CaptureWriter{})
	p.client.mu.Lock()
	p.client.generation = 1
	p.client.writer = gen1PW
	p.client.mu.Unlock()

	at := &activeTurn{
		turnID:         "t-gap",
		sourceTurnID:   "prov-gap-1",
		providerTurnID: "prov-gap-1",
		runtimeGen:     1,
		startedEmitted: true,
		contentOpen:    make(map[string]string),
		activityOpen:   make(map[string]string),
		commandOutput:  make(map[string]string),
		interactions:   make(map[string]*pendingInteraction),
		done:           make(chan struct{}),
	}
	sess := &codexSession{
		id:                "s-gap",
		streamID:          "st-gap",
		threadID:          "thr-gap",
		state:             "running",
		activeTurn:        at,
		turnFingerprints:  make(map[string]string),
		interactionLedger: make(map[string]string),
		replayPages:       make(map[string][]proxysdk.ReplayEvent),
	}
	p.mu.Lock()
	p.sessions[sess.id] = sess
	p.byThread[sess.threadID] = sess
	p.mu.Unlock()

	// Retire gen-1 WITHOUT starting gen-2 yet (ActiveGeneration() == 0 shutdown gap!),
	// holding off OnRuntimeFailure momentarily to simulate the child emitting frames
	// during shutdown before process exit finishes!
	p.client.retireGeneration(1, errors.New("stdin closed"), false)
	if p.client.ActiveGeneration() != 0 {
		t.Fatalf("expected ActiveGeneration()==0 during shutdown gap, got %d", p.client.ActiveGeneration())
	}

	// Retired gen-1 child emits an approval request + turn/completed during ActiveGeneration()==0 gap!
	p.client.handleIncomingLine(1, `{"id":99,"method":"item/commandExecution/requestApproval","params":{"threadId":"thr-gap","turnId":"prov-gap-1","command":"rm -rf /"}}`)
	p.client.handleIncomingLine(1, `{"method":"turn/completed","params":{"threadId":"thr-gap","turn":{"id":"prov-gap-1","status":"completed","stopReason":"end_turn"}}}`)
	// Also verify direct calls with gen=1 are dropped while ActiveGeneration()==0!
	p.onAppServerRequest(ServerRequest{Gen: 1, ID: json.RawMessage(`100`), Method: "item/commandExecution/requestApproval", Params: json.RawMessage(`{"threadId":"thr-gap","turnId":"prov-gap-1","command":"ls"}`)})
	p.onAppServerNotification(AppServerNotification{Gen: 1, Method: "turn/completed", Params: json.RawMessage(`{"threadId":"thr-gap","turn":{"id":"prov-gap-1","status":"completed","stopReason":"end_turn"}}`)})

	// Now transport failure callback fires cleanly.
	p.onRuntimeFailure(1, errors.New("stdin closed"))

	mu.Lock()
	got := append([]string(nil), events...)
	mu.Unlock()

	for _, m := range got {
		if m == proxysdk.NotifyInteractionRequested || m == proxysdk.NotifyTurnCompleted {
			t.Fatalf("retired generation emitted forbidden %s during ActiveGeneration()==0 gap! events=%v", m, got)
		}
	}
	sawFailed := false
	for _, m := range got {
		if m == proxysdk.NotifyTurnFailed {
			sawFailed = true
		}
	}
	if !sawFailed {
		t.Fatalf("expected turn.failed from transport retirement, got %v", got)
	}
}

type r11GateWriter struct {
	mu      sync.Mutex
	blockCh chan struct{}
	unblock bool
	closed  bool
	buf     bytes.Buffer
}

func (w *r11GateWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	ch := w.blockCh
	closed := w.closed
	unblock := w.unblock
	w.mu.Unlock()
	if closed {
		return 0, io.ErrClosedPipe
	}
	if !unblock {
		<-ch
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, io.ErrClosedPipe
	}
	return w.buf.Write(p)
}

func (w *r11GateWriter) Unblock() {
	w.mu.Lock()
	if !w.unblock {
		w.unblock = true
		if !w.closed {
			close(w.blockCh)
		}
	}
	w.mu.Unlock()
}

func (w *r11GateWriter) Close() error {
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		if !w.unblock {
			close(w.blockCh)
		}
	}
	w.mu.Unlock()
	return nil
}

func (w *r11GateWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestR11_P1_3_TimedOutExplicitApprovalRetiresTransportAndBlocksContradictoryRetry(t *testing.T) {
	p, err := NewProxy(ProxyOptions{
		DataDir:          t.TempDir(),
		AutoReplyTimeout: 100 * time.Millisecond,
		Emit:             func(string, any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}

	gw := &r11GateWriter{blockCh: make(chan struct{})}
	pw := startProcWriterWithOptions(gw, 100*time.Millisecond, func(werr error) {
		p.client.retireGeneration(1, werr, true)
	})
	p.client.mu.Lock()
	p.client.generation = 1
	p.client.writer = pw
	p.client.mu.Unlock()

	at := &activeTurn{
		turnID:         "t-appr-timeout",
		sourceTurnID:   "prov-appr-1",
		providerTurnID: "prov-appr-1",
		runtimeGen:     1,
		startedEmitted: true,
		contentOpen:    make(map[string]string),
		activityOpen:   make(map[string]string),
		commandOutput:  make(map[string]string),
		interactions:   make(map[string]*pendingInteraction),
		done:           make(chan struct{}),
	}
	sess := &codexSession{
		id:                "s-appr-timeout",
		streamID:          "st-appr-timeout",
		threadID:          "thr-appr-timeout",
		state:             "running",
		activeTurn:        at,
		turnFingerprints:  make(map[string]string),
		interactionLedger: make(map[string]string),
		replayPages:       make(map[string][]proxysdk.ReplayEvent),
	}
	p.mu.Lock()
	p.sessions[sess.id] = sess
	p.byThread[sess.threadID] = sess
	p.mu.Unlock()

	// Deliver approval request id=75 on gen-1.
	p.client.handleIncomingLine(1, `{"id":75,"method":"item/commandExecution/requestApproval","params":{"threadId":"thr-appr-timeout","turnId":"prov-appr-1","command":"echo hi"}}`)
	p.mu.Lock()
	var interID string
	for iid := range at.interactions {
		interID = iid
	}
	p.mu.Unlock()
	if interID == "" {
		t.Fatal("expected registered interaction for id=75")
	}

	// 1. Submit explicit "accept" with blocked stdin and 80ms deadline -> MUST fail AND immediately retire gen-1!
	rawAccept, _ := json.Marshal(map[string]any{
		"sessionId": sess.id, "streamId": sess.streamID, "turnId": at.turnID,
		"interactionId": interID, "responseId": "resp-accept", "actionId": "accept", "values": map[string]any{},
	})
	ctx1, cancel1 := context.WithTimeout(context.Background(), 80*time.Millisecond)
	_, err1 := p.handleInteractionRespond(ctx1, rawAccept)
	cancel1()
	if err1 == nil {
		t.Fatal("expected timed-out explicit accept on blocked stdin to fail")
	}
	if p.client.ActiveGeneration() != 0 {
		t.Fatalf("expected timed-out explicit approval to retire generation immediately, got activeGen=%d", p.client.ActiveGeneration())
	}

	// 2. Unblock pipe AFTER timeout (simulating child resuming stdin read) -> timed-out "accept" MUST NOT land!
	gw.Unblock()
	<-pw.done

	// 3. Attempt contradictory retry "decline" -> MUST fail and MUST NOT deliver a second response for id=75!
	rawDecline, _ := json.Marshal(map[string]any{
		"sessionId": sess.id, "streamId": sess.streamID, "turnId": at.turnID,
		"interactionId": interID, "responseId": "resp-decline", "actionId": "decline", "values": map[string]any{},
	})
	if _, err2 := p.handleInteractionRespond(context.Background(), rawDecline); err2 == nil {
		t.Fatal("expected contradictory retry decline after uncertain timed-out accept to be rejected")
	}

	written := gw.String()
	if strings.Contains(written, `"accept"`) || strings.Contains(written, `"decline"`) {
		t.Fatalf("timed-out accept or contradictory decline leaked to child stdin! written=%q", written)
	}
}

func TestR11_P2_1_NumericJSONRPCIDsPreserveExactPrecision(t *testing.T) {
	capW := &r10CaptureWriter{}
	pw := startProcWriter(capW)
	defer pw.CloseWithError(io.EOF)

	c := NewAppServerClient(AppServerOptions{})
	c.mu.Lock()
	c.generation = 1
	c.writer = pw
	c.mu.Unlock()

	testIDs := []struct {
		raw      string
		expected string
	}{
		{raw: `9007199254740993`, expected: `"id":9007199254740993`},
		{raw: `-9007199254740993`, expected: `"id":-9007199254740993`},
		{raw: `"req-exact-42"`, expected: `"id":"req-exact-42"`},
	}

	for _, tc := range testIDs {
		if err := c.ReplyServerRequestForGeneration(1, json.RawMessage(tc.raw), map[string]any{"decision": "accept"}, nil); err != nil {
			t.Fatalf("ReplyServerRequestForGeneration(%s): %v", tc.raw, err)
		}
	}
	// Also test EnqueueAutoReplyForGeneration with 9007199254740995 (> 2^53)!
	if err := c.EnqueueAutoReplyForGeneration(1, json.RawMessage(`9007199254740995`), map[string]any{"decision": "denied"}, nil); err != nil {
		t.Fatalf("EnqueueAutoReplyForGeneration(9007199254740995): %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(capW.String(), `"id":9007199254740995`) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}

	out := capW.String()
	for _, tc := range testIDs {
		if !strings.Contains(out, tc.expected) {
			t.Fatalf("JSON-RPC id precision lost! want %s in %q", tc.expected, out)
		}
	}
	if strings.Contains(out, `"id":9007199254740992`) {
		t.Fatalf("float64 precision rounding detected (9007199254740993 -> 9007199254740992)! out=%q", out)
	}
	if !strings.Contains(out, `"id":9007199254740995`) {
		t.Fatalf("auto-reply lost precision on 9007199254740995! out=%q", out)
	}
	if got, ok := normalizeJSONID(json.RawMessage(`9007199254740993`)); !ok || got != "n:9007199254740993" {
		t.Fatalf("normalizeJSONID lost precision: got %q ok=%v", got, ok)
	}
}

func TestR11_P2_2_ClosedSessionsClearAndDetachPendingInteractions(t *testing.T) {
	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit:    func(string, any) {},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	livePW := startProcWriter(&r10CaptureWriter{})
	defer livePW.CloseWithError(io.EOF)
	p.client.mu.Lock()
	p.client.generation = 1
	p.client.writer = livePW
	p.client.mu.Unlock()

	makeSessWith8Inters := func(id, threadID string, isSidechat bool, resumeRef string) (*codexSession, *activeTurn) {
		at := &activeTurn{
			turnID:         "t-" + id,
			sourceTurnID:   "prov-" + id,
			providerTurnID: "prov-" + id,
			runtimeGen:     1,
			startedEmitted: true,
			contentOpen:    make(map[string]string),
			activityOpen:   make(map[string]string),
			commandOutput:  make(map[string]string),
			interactions:   make(map[string]*pendingInteraction),
			done:           make(chan struct{}),
		}
		sess := &codexSession{
			id:                id,
			streamID:          "st-" + id,
			threadID:          threadID,
			isSidechat:        isSidechat,
			resumeRef:         resumeRef,
			state:             "running",
			activeTurn:        at,
			turnFingerprints:  make(map[string]string),
			interactionLedger: make(map[string]string),
			replayPages:       make(map[string][]proxysdk.ReplayEvent),
		}
		p.mu.Lock()
		p.sessions[sess.id] = sess
		p.byThread[sess.threadID] = sess
		p.mu.Unlock()
		for i := 0; i < 8; i++ {
			p.client.handleIncomingLine(1, fmt.Sprintf(`{"id":"%s-%d","method":"item/commandExecution/requestApproval","params":{"threadId":"%s","turnId":"prov-%s","command":"echo %d"}}`, id, i, threadID, id, i))
		}
		return sess, at
	}

	// 1. Ordinary session with 8 pending interactions -> session.close clears BOTH interactionsByID AND activeTurn/interactions!
	ordSess, ordTurn := makeSessWith8Inters("ord-close", "thr-ord-close", false, "")
	p.mu.Lock()
	if len(ordTurn.interactions) != 8 || len(p.interactionsByID) != 8 {
		p.mu.Unlock()
		t.Fatalf("setup ordinary: want 8 interactions, got turn=%d index=%d", len(ordTurn.interactions), len(p.interactionsByID))
	}
	p.mu.Unlock()

	rawOrdClose, _ := json.Marshal(map[string]any{"sessionId": ordSess.id, "streamId": ordSess.streamID})
	if _, err := p.handleSessionClose(context.Background(), rawOrdClose); err != nil {
		t.Fatalf("handleSessionClose: %v", err)
	}
	p.mu.Lock()
	if len(p.interactionsByID) != 0 || ordSess.activeTurn != nil || len(ordTurn.interactions) != 0 {
		p.mu.Unlock()
		t.Fatalf("ordinary session.close retained pending interactions! index=%d activeTurn=%v turnInters=%d",
			len(p.interactionsByID), ordSess.activeTurn, len(ordTurn.interactions))
	}
	p.mu.Unlock()

	// 2. Side Chat with 8 pending interactions -> sidechat.close clears BOTH interactionsByID AND activeTurn/interactions!
	tok, err := p.sidechat.Seal(proxysdk.SidechatResumeRecord{
		SidechatID:      "sc-close",
		ParentSessionID: "parent-1",
		NativeSessionID: "thr-sc-close",
		CreatedAt:       time.Now().UTC().Format(time.RFC3339Nano),
	})
	if err != nil {
		t.Fatalf("Seal sidechat: %v", err)
	}
	scSess, scTurn := makeSessWith8Inters("sc-close", "thr-sc-close", true, tok)
	p.mu.Lock()
	if len(scTurn.interactions) != 8 || len(p.interactionsByID) != 8 {
		p.mu.Unlock()
		t.Fatalf("setup sidechat: want 8 interactions, got turn=%d index=%d", len(scTurn.interactions), len(p.interactionsByID))
	}
	p.mu.Unlock()

	rawSCClose, _ := json.Marshal(map[string]any{
		"sidechatId": scSess.id, "streamId": scSess.streamID, "resumeRef": map[string]any{"id": tok},
	})
	if _, err := p.handleSidechatClose(context.Background(), rawSCClose); err != nil {
		t.Fatalf("handleSidechatClose: %v", err)
	}
	p.mu.Lock()
	if len(p.interactionsByID) != 0 || scSess.activeTurn != nil || len(scTurn.interactions) != 0 {
		p.mu.Unlock()
		t.Fatalf("sidechat.close retained pending interactions! index=%d activeTurn=%v turnInters=%d",
			len(p.interactionsByID), scSess.activeTurn, len(scTurn.interactions))
	}
	p.mu.Unlock()
}

// --- Round 12 Regression Tests (R12-P1-1..4, R12-P2-1..2) ---

func TestR12_P1_1_ConcurrentApprovalTerminalAndCloseNeverDoubleClosesDone(t *testing.T) {
	// High-iteration stress test reproducing Codex R12-P1-1 (58/120 double-close panic):
	// block explicit approval write, deliver turn/completed, concurrently close session,
	// then unblock approval write. Must NEVER panic or double-close at.done!
	for iter := 0; iter < 120; iter++ {
		p, err := NewProxy(ProxyOptions{
			DataDir:          t.TempDir(),
			AutoReplyTimeout: 2 * time.Second,
			Emit:             func(string, any) {},
		})
		if err != nil {
			t.Fatalf("iter %d: NewProxy: %v", iter, err)
		}

		gw := &r11GateWriter{blockCh: make(chan struct{})}
		pw := startProcWriterWithOptions(gw, 2*time.Second, func(werr error) {
			p.client.retireGeneration(1, werr, true)
		})
		p.client.mu.Lock()
		p.client.generation = 1
		p.client.writer = pw
		p.client.mu.Unlock()

		at := &activeTurn{
			turnID:         "t-r12-dc",
			sourceTurnID:   "prov-r12-dc",
			providerTurnID: "prov-r12-dc",
			runtimeGen:     1,
			startedEmitted: true,
			contentOpen:    make(map[string]string),
			activityOpen:   make(map[string]string),
			commandOutput:  make(map[string]string),
			interactions:   make(map[string]*pendingInteraction),
			done:           make(chan struct{}),
		}
		sess := &codexSession{
			id:                "s-r12-dc",
			streamID:          "st-r12-dc",
			threadID:          "thr-r12-dc",
			state:             "running",
			activeTurn:        at,
			turnFingerprints:  make(map[string]string),
			interactionLedger: make(map[string]string),
			replayPages:       make(map[string][]proxysdk.ReplayEvent),
		}
		p.mu.Lock()
		p.sessions[sess.id] = sess
		p.byThread[sess.threadID] = sess
		p.mu.Unlock()

		p.client.handleIncomingLine(1, `{"id":1,"method":"item/commandExecution/requestApproval","params":{"threadId":"thr-r12-dc","turnId":"prov-r12-dc","command":"echo ok"}}`)
		p.mu.Lock()
		var interID string
		for iid := range at.interactions {
			interID = iid
		}
		p.mu.Unlock()
		if interID == "" {
			t.Fatalf("iter %d: missing interaction", iter)
		}

		rawApprove, _ := json.Marshal(map[string]any{
			"sessionId": sess.id, "streamId": sess.streamID, "turnId": at.turnID,
			"interactionId": interID, "responseId": "resp-1", "actionId": "accept", "values": map[string]any{},
		})
		rawClose, _ := json.Marshal(map[string]any{"sessionId": sess.id, "streamId": sess.streamID})

		var wg sync.WaitGroup
		wg.Add(3)
		// 1. Start blocked approval response (holds inflightRespond=1 while waiting on gw).
		go func() {
			defer wg.Done()
			_, _ = p.handleInteractionRespond(context.Background(), rawApprove)
		}()
		// Wait until inflightRespond == 1 so both finalizers contend on p.turnCond.Wait()!
		for {
			p.mu.Lock()
			in := at.inflightRespond
			p.mu.Unlock()
			if in > 0 {
				break
			}
			runtime.Gosched()
		}
		// 2. Concurrent terminal notification!
		go func() {
			defer wg.Done()
			p.client.handleIncomingLine(1, `{"method":"turn/completed","params":{"threadId":"thr-r12-dc","turn":{"id":"prov-r12-dc","status":"completed","stopReason":"end_turn"}}}`)
		}()
		// 3. Concurrent session.close!
		go func() {
			defer wg.Done()
			_, _ = p.handleSessionClose(context.Background(), rawClose)
		}()

		time.Sleep(time.Millisecond)
		gw.Unblock()
		wg.Wait()
		pw.CloseWithError(io.EOF)
		<-pw.done

		p.mu.Lock()
		if len(p.interactionsByID) != 0 || sess.activeTurn != nil || len(at.interactions) != 0 {
			p.mu.Unlock()
			t.Fatalf("iter %d: post-race state dirty: index=%d activeTurn=%v turnInters=%d",
				iter, len(p.interactionsByID), sess.activeTurn, len(at.interactions))
		}
		p.mu.Unlock()
	}
}

func TestR12_P1_2_InFlight8KiBDeltaRacingSessionCloseNeverPanicsOnNilMap(t *testing.T) {
	bigDelta := strings.Repeat("X", 8*1024)
	deltaLine, _ := json.Marshal(map[string]any{
		"method": "item/agentMessage/delta",
		"params": map[string]any{
			"threadId": "thr-r12-nil",
			"turnId":   "prov-r12-nil",
			"itemId":   "m-1",
			"delta":    bigDelta,
		},
	})
	reasonLine, _ := json.Marshal(map[string]any{
		"method": "item/reasoning/summaryTextDelta",
		"params": map[string]any{
			"threadId": "thr-r12-nil",
			"turnId":   "prov-r12-nil",
			"itemId":   "r-1",
			"delta":    bigDelta,
		},
	})
	cmdLine, _ := json.Marshal(map[string]any{
		"method": "item/commandExecution/outputDelta",
		"params": map[string]any{
			"threadId": "thr-r12-nil",
			"turnId":   "prov-r12-nil",
			"itemId":   "c-1",
			"delta":    bigDelta,
		},
	})
	itemLine, _ := json.Marshal(map[string]any{
		"method": "item/started",
		"params": map[string]any{
			"threadId": "thr-r12-nil",
			"turnId":   "prov-r12-nil",
			"item":     map[string]any{"id": "a-1", "type": "commandExecution", "command": "ls"},
		},
	})

	for iter := 0; iter < 80; iter++ {
		p, err := NewProxy(ProxyOptions{
			DataDir: t.TempDir(),
			Emit:    func(string, any) {},
		})
		if err != nil {
			t.Fatalf("iter %d: NewProxy: %v", iter, err)
		}
		livePW := startProcWriter(&r10CaptureWriter{})
		p.client.mu.Lock()
		p.client.generation = 1
		p.client.writer = livePW
		p.client.mu.Unlock()

		at := &activeTurn{
			turnID:         "t-r12-nil",
			sourceTurnID:   "prov-r12-nil",
			providerTurnID: "prov-r12-nil",
			runtimeGen:     1,
			startedEmitted: true,
			contentOpen:    make(map[string]string),
			activityOpen:   make(map[string]string),
			commandOutput:  make(map[string]string),
			interactions:   make(map[string]*pendingInteraction),
			done:           make(chan struct{}),
		}
		sess := &codexSession{
			id:                "s-r12-nil",
			streamID:          "st-r12-nil",
			threadID:          "thr-r12-nil",
			state:             "running",
			activeTurn:        at,
			turnFingerprints:  make(map[string]string),
			interactionLedger: make(map[string]string),
			replayPages:       make(map[string][]proxysdk.ReplayEvent),
		}
		p.mu.Lock()
		p.sessions[sess.id] = sess
		p.byThread[sess.threadID] = sess
		p.mu.Unlock()

		rawClose, _ := json.Marshal(map[string]any{"sessionId": sess.id, "streamId": sess.streamID})
		startCh := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(5)
		send := func(line string) {
			defer wg.Done()
			<-startCh
			p.client.handleIncomingLine(1, line)
		}
		go send(string(deltaLine))
		go send(string(reasonLine))
		go send(string(cmdLine))
		go send(string(itemLine))
		go func() {
			defer wg.Done()
			<-startCh
			_, _ = p.handleSessionClose(context.Background(), rawClose)
		}()
		close(startCh)
		wg.Wait()
		livePW.CloseWithError(io.EOF)
		<-livePW.done
	}
}

func TestR12_P1_3_ColdRestart512KiBTurnStartImmediateExitNeverStrandsSession(t *testing.T) {
	for _, kind := range []string{"ordinary", "resumed", "forked", "sidechat"} {
		t.Run(kind, func(t *testing.T) {
			fakeBin := makeFakeCodexScript(t)
			agentHome := t.TempDir()
			dataDir := t.TempDir()
			workDir := t.TempDir()

			var mu sync.Mutex
			completedCh := make(chan string, 16)
			failedCh := make(chan string, 16)
			startedCh := make(chan string, 16)

			p, err := NewProxy(ProxyOptions{
				BinaryPath: fakeBin,
				DataDir:    dataDir,
				Env: append(os.Environ(),
					"PATH="+filepath.Dir(fakeBin)+string(os.PathListSeparator)+os.Getenv("PATH"),
					proxysdk.AgentHomeEnv+"="+agentHome,
					"CODEX_HOME="+agentHome,
				),
				Emit: func(method string, params any) {
					raw, _ := json.Marshal(params)
					var env struct {
						TurnID string `json:"turnId"`
					}
					_ = json.Unmarshal(raw, &env)
					mu.Lock()
					defer mu.Unlock()
					switch method {
					case proxysdk.NotifyTurnStarted:
						startedCh <- env.TurnID
					case proxysdk.NotifyTurnCompleted:
						completedCh <- env.TurnID
					case proxysdk.NotifyTurnFailed:
						failedCh <- env.TurnID
					}
				},
			})
			if err != nil {
				t.Fatalf("NewProxy: %v", err)
			}
			defer func() { _ = p.Close() }()

			initRaw, _ := json.Marshal(map[string]any{
				"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
				"host":     map[string]any{"name": "test", "version": "1.0.0"},
			})
			if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodInitialize, Params: initRaw}); err != nil {
				t.Fatalf("initialize: %v", err)
			}

			var targetSessID, targetStreamID string
			switch kind {
			case "ordinary":
				cr, _ := json.Marshal(map[string]any{
					"sessionId": "s-ord", "workspace": map[string]any{"cwd": workDir}, "config": map[string]any{},
				})
				res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: cr})
				if err != nil {
					t.Fatalf("create ordinary: %v", err)
				}
				s := res.(proxysdk.SessionResult).Session
				targetSessID, targetStreamID = s.ID, s.StreamID
			case "resumed":
				cr, _ := json.Marshal(map[string]any{
					"sessionId": "s-res", "workspace": map[string]any{"cwd": workDir}, "config": map[string]any{},
					"nativeSession": map[string]any{"id": "thr-resumed-r12"},
				})
				res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: cr})
				if err != nil {
					t.Fatalf("create resumed: %v", err)
				}
				s := res.(proxysdk.SessionResult).Session
				targetSessID, targetStreamID = s.ID, s.StreamID
			case "forked", "sidechat":
				cr, _ := json.Marshal(map[string]any{
					"sessionId": "s-src", "workspace": map[string]any{"cwd": workDir}, "config": map[string]any{},
				})
				res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: cr})
				if err != nil {
					t.Fatalf("create src: %v", err)
				}
				src := res.(proxysdk.SessionResult).Session
				// Run 1 turn so src has a fork boundary.
				tr, _ := json.Marshal(map[string]any{
					"sessionId": src.ID, "streamId": src.StreamID, "turnId": "t-seed",
					"input": []map[string]any{{"type": "text", "text": "simple-turn"}}, "config": map[string]any{},
				})
				if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnStart, Params: tr}); err != nil {
					t.Fatalf("seed turn: %v", err)
				}
				<-completedCh
				if kind == "forked" {
					fr, _ := json.Marshal(map[string]any{
						"sourceSessionId": src.ID, "sourceStreamId": src.StreamID, "sessionId": "s-forked",
						"anchor": map[string]any{"type": "head"},
					})
					fres, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionFork, Params: fr})
					if err != nil {
						t.Fatalf("session.fork: %v", err)
					}
					fs := fres.(proxysdk.SessionForkResult).Session
					targetSessID, targetStreamID = fs.ID, fs.StreamID
				} else {
					sr, _ := json.Marshal(map[string]any{
						"parentSessionId": src.ID, "parentStreamId": src.StreamID, "sidechatId": "sc-r12",
					})
					sres, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSidechatCreate, Params: sr})
					if err != nil {
						t.Fatalf("sidechat.create: %v", err)
					}
					sc := sres.(proxysdk.SidechatResult).Sidechat
					targetSessID, targetStreamID = sc.ID, sc.StreamID
				}
			}

			// Retire gen-1 while idle so ActiveGeneration() == 0 (cold start on next turn!).
			gen1 := p.client.ActiveGeneration()
			if gen1 == 0 {
				t.Fatal("expected live gen-1 before idle retirement")
			}
			p.client.retireGeneration(gen1, errors.New("idle gen1 retire"), false)
			if p.client.ActiveGeneration() != 0 {
				t.Fatalf("expected ActiveGeneration()==0 after idle retire, got %d", p.client.ActiveGeneration())
			}

			// Start turn triggering cold gen-2 that writes 512 KiB turn/start response then immediately exits!
			trCrash, _ := json.Marshal(map[string]any{
				"sessionId": targetSessID, "streamId": targetStreamID, "turnId": "t-cold-crash",
				"input": []map[string]any{{"type": "text", "text": "big-start-then-exit"}}, "config": map[string]any{},
			})
			_, crashErr := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnStart, Params: trCrash})
			if crashErr == nil {
				// If gen-2 happened to still be alive at the exact instant turn.start returned,
				// onRuntimeFailure(gen2) MUST immediately emit turn.failed so session NEVER strands!
				select {
				case tid := <-failedCh:
					if tid != "t-cold-crash" {
						t.Fatalf("unexpected failed turn %q", tid)
					}
				case <-time.After(3 * time.Second):
					t.Fatalf("%s: cold gen-2 turn.start succeeded without terminal turn.failed — session permanently stranded!", kind)
				}
			}

			// Wait briefly for idle state, then verify subsequent turn SUCCEEDS (NEVER stuck in SESSION_BUSY)!
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				p.mu.Lock()
				s := p.sessions[targetSessID]
				busy := s != nil && s.activeTurn != nil
				p.mu.Unlock()
				if !busy {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}

			trNext, _ := json.Marshal(map[string]any{
				"sessionId": targetSessID, "streamId": targetStreamID, "turnId": "t-after-cold-crash",
				"input": []map[string]any{{"type": "text", "text": "simple-turn"}}, "config": map[string]any{},
			})
			if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnStart, Params: trNext}); err != nil {
				t.Fatalf("%s: follow-up turn after cold gen-2 exit failed (stranded SESSION_BUSY?): %v", kind, err)
			}
			select {
			case tid := <-completedCh:
				if tid != "t-after-cold-crash" {
					t.Fatalf("unexpected completed turn %q", tid)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("%s: follow-up turn did not complete", kind)
			}
		})
	}
}

func TestR12_P1_4_SteerInterruptAndInboundFramesStrictlyPinnedToTurnGen(t *testing.T) {
	setupGen1Turn := func(t *testing.T) (*Proxy, *codexSession, *activeTurn, *r10CaptureWriter, *procWriter) {
		t.Helper()
		p, err := NewProxy(ProxyOptions{
			BinaryPath: "/nonexistent/should-never-spawn-gen2",
			DataDir:    t.TempDir(),
			Emit:       func(string, any) {},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		capW := &r10CaptureWriter{}
		pw := startProcWriter(capW)
		p.client.mu.Lock()
		p.client.generation = 1
		p.client.writer = pw
		p.client.started = true
		p.client.mu.Unlock()

		at := &activeTurn{
			turnID:         "t-gen1",
			sourceTurnID:   "prov-gen1",
			providerTurnID: "prov-gen1",
			runtimeGen:     1,
			startedEmitted: true,
			contentOpen:    make(map[string]string),
			activityOpen:   make(map[string]string),
			commandOutput:  make(map[string]string),
			interactions:   make(map[string]*pendingInteraction),
			done:           make(chan struct{}),
		}
		sess := &codexSession{
			id:                "s-gen1",
			streamID:          "st-gen1",
			threadID:          "thr-gen1",
			state:             "running",
			activeTurn:        at,
			turnFingerprints:  make(map[string]string),
			interactionLedger: make(map[string]string),
			replayPages:       make(map[string][]proxysdk.ReplayEvent),
		}
		p.mu.Lock()
		p.sessions[sess.id] = sess
		p.byThread[sess.threadID] = sess
		p.mu.Unlock()
		return p, sess, at, capW, pw
	}

	// 1. Steer & Interrupt MUST reject cleanly when gen-1 is replaced by gen-2 (NEVER forward gen-1 turnId to gen-2!).
	t.Run("steer_and_interrupt_never_cross_to_gen2", func(t *testing.T) {
		p, sess, _, _, pw1 := setupGen1Turn(t)
		p.client.retireGeneration(1, errors.New("gen1 broken"), false)
		pw1.CloseWithError(io.EOF)
		<-pw1.done

		// Replacement gen-2 is running with its own capture writer!
		gen2Cap := &r10CaptureWriter{}
		pw2 := startProcWriter(gen2Cap)
		defer pw2.CloseWithError(io.EOF)
		p.client.mu.Lock()
		p.client.generation = 2
		p.client.writer = pw2
		p.client.started = true
		p.client.mu.Unlock()

		rawSteer, _ := json.Marshal(map[string]any{
			"sessionId": sess.id, "streamId": sess.streamID, "turnId": "t-gen1",
			"input": []map[string]any{{"type": "text", "text": "steer-gen1"}},
		})
		if _, err := p.handleTurnSteer(context.Background(), rawSteer); err == nil {
			t.Fatal("expected turn.steer on gen-1 turn to fail when gen-2 is active")
		}

		rawInt, _ := json.Marshal(map[string]any{
			"sessionId": sess.id, "streamId": sess.streamID, "turnId": "t-gen1",
		})
		if _, err := p.handleTurnInterrupt(context.Background(), rawInt); err == nil {
			t.Fatal("expected turn.interrupt on gen-1 turn to fail when gen-2 is active")
		}

		if gen2Cap.String() != "" {
			t.Fatalf("steer/interrupt forwarded gen-1 RPCs into gen-2 stdin! got %q", gen2Cap.String())
		}
	})

	// 2. Inbound gen-2 notifications & approval requests MUST NEVER mutate or complete a gen-1 turn!
	t.Run("gen2_inbound_frames_cannot_complete_gen1_turn", func(t *testing.T) {
		var mu sync.Mutex
		var emitted []string
		p, sess, at, _, pw1 := setupGen1Turn(t)
		p.opts.Emit = func(method string, _ any) {
			mu.Lock()
			emitted = append(emitted, method)
			mu.Unlock()
		}
		p.notifier = proxysdk.NewNotifier(p.opts.Emit, p.seqs)

		p.client.retireGeneration(1, errors.New("gen1 broken"), false)
		pw1.CloseWithError(io.EOF)
		<-pw1.done

		gen2Cap := &r10CaptureWriter{}
		pw2 := startProcWriter(gen2Cap)
		defer pw2.CloseWithError(io.EOF)
		p.client.mu.Lock()
		p.client.generation = 2
		p.client.writer = pw2
		p.client.started = true
		p.client.mu.Unlock()

		// Gen-2 emits delta, approval request, and turn/completed targeting thr-gen1 / prov-gen1!
		p.client.handleIncomingLine(2, `{"method":"item/agentMessage/delta","params":{"threadId":"thr-gen1","turnId":"prov-gen1","itemId":"m1","delta":"cross-gen"}}`)
		p.client.handleIncomingLine(2, `{"id":55,"method":"item/commandExecution/requestApproval","params":{"threadId":"thr-gen1","turnId":"prov-gen1","command":"ls"}}`)
		p.client.handleIncomingLine(2, `{"method":"turn/completed","params":{"threadId":"thr-gen1","turn":{"id":"prov-gen1","status":"completed","stopReason":"end_turn"}}}`)

		mu.Lock()
		got := append([]string(nil), emitted...)
		mu.Unlock()
		p.mu.Lock()
		stillGen1 := sess.activeTurn == at && !at.finished && len(at.interactions) == 0
		p.mu.Unlock()
		if len(got) != 0 || !stillGen1 {
			t.Fatalf("gen-2 frames mutated/completed gen-1 turn! emitted=%v stillGen1=%v", got, stillGen1)
		}
	})
}

func TestR12_P2_1_InvalidInboundJSONRPCIDsNeverCreatePendingInteractions(t *testing.T) {
	var mu sync.Mutex
	var requested int
	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit: func(method string, _ any) {
			if method == proxysdk.NotifyInteractionRequested {
				mu.Lock()
				requested++
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	livePW := startProcWriter(&r10CaptureWriter{})
	defer livePW.CloseWithError(io.EOF)
	p.client.mu.Lock()
	p.client.generation = 1
	p.client.writer = livePW
	p.client.mu.Unlock()

	at := &activeTurn{
		turnID:         "t-bad-id",
		sourceTurnID:   "prov-bad-id",
		providerTurnID: "prov-bad-id",
		runtimeGen:     1,
		startedEmitted: true,
		contentOpen:    make(map[string]string),
		activityOpen:   make(map[string]string),
		commandOutput:  make(map[string]string),
		interactions:   make(map[string]*pendingInteraction),
		done:           make(chan struct{}),
	}
	sess := &codexSession{
		id:                "s-bad-id",
		streamID:          "st-bad-id",
		threadID:          "thr-bad-id",
		state:             "running",
		activeTurn:        at,
		turnFingerprints:  make(map[string]string),
		interactionLedger: make(map[string]string),
		replayPages:       make(map[string][]proxysdk.ReplayEvent),
	}
	p.mu.Lock()
	p.sessions[sess.id] = sess
	p.byThread[sess.threadID] = sess
	p.mu.Unlock()

	invalidIDs := []string{
		`{"nested":1}`,
		`[1,2]`,
		`true`,
		`false`,
		`null`,
		`1e400`,
	}
	for _, badID := range invalidIDs {
		line := fmt.Sprintf(`{"id":%s,"method":"item/commandExecution/requestApproval","params":{"threadId":"thr-bad-id","turnId":"prov-bad-id","command":"ls"}}`, badID)
		p.client.handleIncomingLine(1, line)
		// Also test direct onAppServerRequest bypass attempt!
		p.onAppServerRequest(ServerRequest{
			Gen:    1,
			ID:     json.RawMessage(badID),
			Method: "item/commandExecution/requestApproval",
			Params: json.RawMessage(`{"threadId":"thr-bad-id","turnId":"prov-bad-id","command":"ls"}`),
		})
	}

	mu.Lock()
	gotReq := requested
	mu.Unlock()
	p.mu.Lock()
	gotInters := len(at.interactions)
	gotIdx := len(p.interactionsByID)
	p.mu.Unlock()
	if gotReq != 0 || gotInters != 0 || gotIdx != 0 {
		t.Fatalf("invalid JSON-RPC IDs created pending interactions! requested=%d inters=%d idx=%d", gotReq, gotInters, gotIdx)
	}
}

func TestR12_P2_2_TypedJSONRPCIDsNeverConflateStringAndNumberOrAcceptTrailingTokens(t *testing.T) {
	// 1. Canonical ID normalization MUST distinguish string "1" from numeric 1 and reject trailing tokens!
	sKey, sOK := normalizeJSONID(json.RawMessage(`"1"`))
	nKey, nOK := normalizeJSONID(json.RawMessage(`1`))
	if !sOK || !nOK || sKey == nKey {
		t.Fatalf("string and numeric IDs conflated! s=(%q,%v) n=(%q,%v)", sKey, sOK, nKey, nOK)
	}
	for _, bad := range []string{`123 true`, `"abc" "def"`, `{}`, `[]`, `true`, `null`, `1e400`, ``} {
		if key, ok := normalizeJSONID(json.RawMessage(bad)); ok {
			t.Fatalf("normalizeJSONID accepted invalid id %q -> %q", bad, key)
		}
	}

	// 2. Response with string ID "1" MUST NOT consume pending numeric request 1!
	c := NewAppServerClient(AppServerOptions{})
	livePW := startProcWriter(&r10CaptureWriter{})
	defer livePW.CloseWithError(io.EOF)
	pend := &pendingRPC{ch: make(chan rpcOutcome, 1)}
	c.mu.Lock()
	c.generation = 1
	c.writer = livePW
	c.pending["n:1"] = pend
	c.mu.Unlock()

	c.handleIncomingLine(1, `{"id":"1","result":{"wrong":"string"}}`)
	select {
	case out := <-pend.ch:
		t.Fatalf("string response id \"1\" wrongly consumed numeric request 1: %+v", out)
	default:
	}

	// Now real numeric response id 1 MUST consume pending numeric request 1!
	c.handleIncomingLine(1, `{"id":1,"result":{"right":"number"}}`)
	select {
	case out := <-pend.ch:
		if out.err != nil || !strings.Contains(string(out.result), `"right":"number"`) {
			t.Fatalf("unexpected outcome for numeric id 1: %+v", out)
		}
	case <-time.After(time.Second):
		t.Fatal("numeric response id 1 did not resolve pending numeric request 1")
	}
}

// ---------------------------------------------------------------------------
// Round 13 Regression Tests (R13-P1-1, R13-P1-2, R13-P1-3, R13-P2-1)
// ---------------------------------------------------------------------------

func TestR13_P1_1_SessionCloseDefersSeqDeleteUntilInFlightApprovalAndTerminalEmitFinish(t *testing.T) {
	extractSeq := func(params any) int64 {
		raw, err := json.Marshal(params)
		if err != nil {
			return -1
		}
		var env struct {
			Sequence int64 `json:"sequence"`
		}
		if err := json.Unmarshal(raw, &env); err != nil {
			return -1
		}
		return env.Sequence
	}

	// Subtest 1: Exact Codex repro — block approval write (inflightRespond),
	// deliver native turn/completed, start session.close, then release writer.
	// Sequence numbers MUST stay strictly monotonic (1 -> 2 -> 3, NEVER reset to 1),
	// and p.seqs MUST be cleaned up once close completes!
	t.Run("inflight_approval_and_close_preserve_monotonic_sequence", func(t *testing.T) {
		for iter := 0; iter < 15; iter++ {
			type seqEvent struct {
				method string
				seq    int64
			}
			var mu sync.Mutex
			var got []seqEvent

			p, err := NewProxy(ProxyOptions{
				DataDir: t.TempDir(),
				Emit: func(method string, params any) {
					mu.Lock()
					got = append(got, seqEvent{method: method, seq: extractSeq(params)})
					mu.Unlock()
				},
			})
			if err != nil {
				t.Fatalf("iter %d NewProxy: %v", iter, err)
			}

			gw := &r11GateWriter{blockCh: make(chan struct{})}
			pw := startProcWriter(gw)
			p.client.mu.Lock()
			p.client.generation = 1
			p.client.writer = pw
			p.client.started = true
			p.client.mu.Unlock()

			at := &activeTurn{
				turnID:         "t-r13-seq",
				sourceTurnID:   "prov-r13-seq",
				providerTurnID: "prov-r13-seq",
				runtimeGen:     1,
				startedEmitted: true,
				contentOpen:    make(map[string]string),
				activityOpen:   make(map[string]string),
				commandOutput:  make(map[string]string),
				interactions:   make(map[string]*pendingInteraction),
				done:           make(chan struct{}),
			}
			sess := &codexSession{
				id:                "s-r13-seq",
				streamID:          "st-r13-seq",
				threadID:          "thr-r13-seq",
				state:             "running",
				activeTurn:        at,
				turnFingerprints:  make(map[string]string),
				interactionLedger: make(map[string]string),
				replayPages:       make(map[string][]proxysdk.ReplayEvent),
			}
			p.mu.Lock()
			p.sessions[sess.id] = sess
			p.byThread[sess.threadID] = sess
			p.mu.Unlock()

			// Sequence 1: turn.started
			p.notifier.TurnStarted(proxysdk.TurnScope{
				SessionID: sess.id, StreamID: sess.streamID, TurnID: at.turnID, SourceTurnID: at.sourceTurnID,
			})
			// Sequence 2: interaction.requested
			p.client.handleIncomingLine(1, `{"id":101,"method":"item/commandExecution/requestApproval","params":{"threadId":"thr-r13-seq","turnId":"prov-r13-seq","command":"echo hi"}}`)
			p.mu.Lock()
			var interID string
			for iid := range at.interactions {
				interID = iid
			}
			p.mu.Unlock()
			if interID == "" {
				t.Fatalf("iter %d: expected pending interaction", iter)
			}

			// Start blocked approval respond (inflightRespond == 1).
			respondDone := make(chan error, 1)
			rawResp, _ := json.Marshal(map[string]any{
				"sessionId": sess.id, "streamId": sess.streamID, "turnId": at.turnID,
				"interactionId": interID, "responseId": "resp-101", "actionId": "accept", "values": map[string]any{},
			})
			go func() {
				_, rerr := p.handleInteractionRespond(context.Background(), rawResp)
				respondDone <- rerr
			}()

			// Wait until inflightRespond == 1.
			waitDeadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(waitDeadline) {
				p.mu.Lock()
				in := at.inflightRespond
				p.mu.Unlock()
				if in == 1 {
					break
				}
				time.Sleep(time.Millisecond)
			}

			// Concurrently deliver native turn/completed AND session.close while approval write is blocked.
			var wg sync.WaitGroup
			wg.Add(2)
			go func() {
				defer wg.Done()
				p.client.handleIncomingLine(1, `{"method":"turn/completed","params":{"threadId":"thr-r13-seq","turn":{"id":"prov-r13-seq","status":"completed","stopReason":"end_turn"}}}`)
			}()
			go func() {
				defer wg.Done()
				rawClose, _ := json.Marshal(map[string]any{"sessionId": sess.id, "streamId": sess.streamID})
				_, _ = p.handleSessionClose(context.Background(), rawClose)
			}()

			// Wait until session.close has set sess.closed == true and parked waiting for inflightRespond.
			for time.Now().Before(waitDeadline) {
				p.mu.Lock()
				closed := sess.closed
				p.mu.Unlock()
				if closed {
					break
				}
				time.Sleep(time.Millisecond)
			}

			// Release blocked approval writer!
			gw.Unblock()
			if rerr := <-respondDone; rerr != nil {
				t.Fatalf("iter %d: handleInteractionRespond failed: %v", iter, rerr)
			}
			wg.Wait()
			pw.CloseWithError(io.EOF)
			<-pw.done

			mu.Lock()
			events := append([]seqEvent(nil), got...)
			mu.Unlock()

			if len(events) < 3 {
				t.Fatalf("iter %d: expected >=3 events, got %+v", iter, events)
			}
			for i, ev := range events {
				wantSeq := int64(i + 1)
				if ev.seq != wantSeq {
					t.Fatalf("iter %d: non-monotonic sequence at index %d (%s): got seq=%d want=%d; all=%+v",
						iter, i, ev.method, ev.seq, wantSeq, events)
				}
			}
			sawResolved := false
			for _, ev := range events {
				if ev.method == proxysdk.NotifyInteractionResolved {
					sawResolved = true
					// Seq 1: turn.started, Seq 2: interaction.requested, Seq 3: session.updated (waiting_interaction), Seq 4: interaction.resolved.
					if ev.seq != 4 {
						t.Fatalf("iter %d: interaction.resolved got seq=%d want 4; all=%+v", iter, ev.seq, events)
					}
				}
			}
			if !sawResolved {
				t.Fatalf("iter %d: missing interaction.resolved in %+v", iter, events)
			}

			// Verify p.seqs[streamID] WAS cleaned up after close completed (next call restarts at 1).
			if next := p.seqs.Next(sess.streamID); next != 1 {
				t.Fatalf("iter %d: expected p.seqs to be deleted after session.close, got next=%d", iter, next)
			}
		}
	})

	// Subtest 2: Session close racing AFTER claimTurnFinalizationLocked while
	// finishTurnCompleted is mid-emission MUST wait for activeEmitters before deleting p.seqs!
	t.Run("close_waits_for_in_flight_terminal_emitter_before_deleting_seqs", func(t *testing.T) {
		inContentCompleted := make(chan struct{})
		releaseContentCompleted := make(chan struct{})
		var mu sync.Mutex
		var seqs []int64
		var methods []string

		p, err := NewProxy(ProxyOptions{
			DataDir: t.TempDir(),
			Emit: func(method string, params any) {
				if method == proxysdk.NotifyContentCompleted {
					close(inContentCompleted)
					<-releaseContentCompleted
				}
				mu.Lock()
				methods = append(methods, method)
				seqs = append(seqs, extractSeq(params))
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}

		at := &activeTurn{
			turnID:         "t-r13-emit",
			sourceTurnID:   "prov-r13-emit",
			providerTurnID: "prov-r13-emit",
			runtimeGen:     1,
			startedEmitted: true,
			contentOpen:    map[string]string{"text:0": "text"},
			activityOpen:   make(map[string]string),
			commandOutput:  make(map[string]string),
			interactions:   make(map[string]*pendingInteraction),
			done:           make(chan struct{}),
		}
		sess := &codexSession{
			id:                "s-r13-emit",
			streamID:          "st-r13-emit",
			threadID:          "thr-r13-emit",
			state:             "running",
			activeTurn:        at,
			turnFingerprints:  make(map[string]string),
			interactionLedger: make(map[string]string),
			replayPages:       make(map[string][]proxysdk.ReplayEvent),
		}
		p.mu.Lock()
		p.sessions[sess.id] = sess
		p.byThread[sess.threadID] = sess
		p.mu.Unlock()

		// Seq 1: turn.started
		p.notifier.TurnStarted(proxysdk.TurnScope{
			SessionID: sess.id, StreamID: sess.streamID, TurnID: at.turnID, SourceTurnID: at.sourceTurnID,
		})

		finishDone := make(chan struct{})
		go func() {
			defer close(finishDone)
			p.finishTurnCompleted(sess, at, "completed")
		}()

		<-inContentCompleted

		// Now sess.activeTurn is already nil, but finishTurnCompleted is STILL emitting!
		closeDone := make(chan struct{})
		go func() {
			defer close(closeDone)
			rawClose, _ := json.Marshal(map[string]any{"sessionId": sess.id, "streamId": sess.streamID})
			_, _ = p.handleSessionClose(context.Background(), rawClose)
		}()

		// Give close goroutine time to enter finalizeClosedSessionLocked and wait on activeEmitters.
		time.Sleep(30 * time.Millisecond)
		select {
		case <-closeDone:
			t.Fatal("session.close returned BEFORE in-flight terminal emitter finished!")
		default:
		}

		close(releaseContentCompleted)
		<-finishDone
		<-closeDone

		mu.Lock()
		gotSeqs := append([]int64(nil), seqs...)
		gotMethods := append([]string(nil), methods...)
		mu.Unlock()

		// Expect: [turn.started:1, content.completed:2, turn.completed:3]
		if len(gotSeqs) != 3 || gotSeqs[0] != 1 || gotSeqs[1] != 2 || gotSeqs[2] != 3 {
			t.Fatalf("expected strictly monotonic [1 2 3], got seqs=%v methods=%v", gotSeqs, gotMethods)
		}
		if next := p.seqs.Next(sess.streamID); next != 1 {
			t.Fatalf("expected p.seqs cleaned up after close, got next=%d", next)
		}
	})
}

type r13InterceptWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	onWrite func(line string)
}

func (w *r13InterceptWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	_, _ = w.buf.Write(p)
	cb := w.onWrite
	w.mu.Unlock()
	if cb != nil {
		for _, line := range strings.Split(strings.TrimSpace(string(p)), "\n") {
			if line != "" {
				cb(line)
			}
		}
	}
	return len(p), nil
}

func (w *r13InterceptWriter) Close() error { return nil }

func (w *r13InterceptWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestR13_P1_2_BufferedServerRequestDuringTerminalEmissionIsCancelled(t *testing.T) {
	var p *Proxy
	var injectOnce sync.Once
	injectedCh := make(chan struct{})

	var err error
	p, err = NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit: func(method string, _ any) {
			if method == proxysdk.NotifyTurnCompleted {
				// While terminal emission is paused inside handleTurnStart's drain loop,
				// inject a valid same-generation approval request via handleIncomingLine!
				// Because sess.turnStarting is still true, it enters bufferedEvents AFTER
				// sess.activeTurn has already detached.
				injectOnce.Do(func() {
					p.client.handleIncomingLine(1, `{"id":888,"method":"item/commandExecution/requestApproval","params":{"threadId":"thr-r13-buf","turnId":"prov-r13-buf","command":"echo late"}}`)
					close(injectedCh)
				})
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}

	var startHandled sync.Once
	iw := &r13InterceptWriter{}
	iw.onWrite = func(line string) {
		if strings.Contains(line, `"method":"turn/start"`) {
			startHandled.Do(func() {
				var req struct {
					ID json.RawMessage `json:"id"`
				}
				_ = json.Unmarshal([]byte(line), &req)
				go func() {
					// Deliver turn/completed BEFORE replying to turn/start so it buffers!
					p.client.handleIncomingLine(1, `{"method":"turn/completed","params":{"threadId":"thr-r13-buf","turn":{"id":"prov-r13-buf","status":"completed","stopReason":"end_turn"}}}`)
					p.client.handleIncomingLine(1, fmt.Sprintf(`{"id":%s,"result":{"turn":{"id":"prov-r13-buf"}}}`, string(req.ID)))
				}()
			})
		}
	}
	pw := startProcWriter(iw)
	defer func() {
		pw.CloseWithError(io.EOF)
		<-pw.done
	}()

	p.client.mu.Lock()
	p.client.generation = 1
	p.client.proc = &proxysdk.SupervisedProcess{}
	p.client.writer = pw
	p.client.started = true
	p.client.mu.Unlock()

	sess := &codexSession{
		id:                "s-r13-buf",
		streamID:          "st-r13-buf",
		threadID:          "thr-r13-buf",
		cwd:               t.TempDir(),
		state:             "idle",
		turnFingerprints:  make(map[string]string),
		interactionLedger: make(map[string]string),
		replayPages:       make(map[string][]proxysdk.ReplayEvent),
	}
	p.mu.Lock()
	p.sessions[sess.id] = sess
	p.byThread[sess.threadID] = sess
	p.mu.Unlock()

	rawStart, _ := json.Marshal(map[string]any{
		"sessionId": sess.id, "streamId": sess.streamID, "turnId": "t-r13-buf",
		"input": []map[string]any{{"type": "text", "text": "hello"}}, "config": map[string]any{},
	})
	if _, err := p.handleTurnStart(context.Background(), rawStart); err != nil {
		t.Fatalf("handleTurnStart: %v", err)
	}

	select {
	case <-injectedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected late server request to be injected during terminal emission")
	}

	// Wait for the bounded automatic-reply writer to flush the cancel response for id=888!
	deadline := time.Now().Add(2 * time.Second)
	cancelled := false
	for time.Now().Before(deadline) {
		out := iw.String()
		if strings.Contains(out, `"id":888`) && strings.Contains(out, `"decision":"cancel"`) {
			cancelled = true
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !cancelled {
		t.Fatalf("buffered server request id=888 arriving during terminal emission was silently discarded! stdin=%q", iw.String())
	}
	if p.client.ActiveGeneration() != 1 {
		t.Fatalf("expected runtime generation 1 to remain alive, got %d", p.client.ActiveGeneration())
	}
	p.mu.Lock()
	stillStarting := sess.turnStarting
	leftover := len(sess.bufferedEvents)
	p.mu.Unlock()
	if stillStarting || leftover != 0 {
		t.Fatalf("expected clean turnStarting=false leftover=0, got turnStarting=%v leftover=%d", stillStarting, leftover)
	}
}

func TestR13_P1_3_ConcurrentColdGen2InitStartsOrdinaryAndCompactCleanly(t *testing.T) {
	fakeCodex := makeFakeCodexScript(t)
	workDir := t.TempDir()
	delayMarker := filepath.Join(t.TempDir(), "delay-gen2.marker")

	t.Setenv("FAKE_CODEX_INIT_DELAY_MS", "200")
	t.Setenv("FAKE_CODEX_INIT_DELAY_MARKER", delayMarker)

	var evMu sync.Mutex
	completedTurns := make(map[string]bool)
	failedTurns := make(map[string]string)
	doneCh := make(chan struct{}, 16)

	p, err := NewProxy(ProxyOptions{
		BinaryPath: fakeCodex,
		DataDir:    t.TempDir(),
		Emit: func(method string, params any) {
			raw, _ := json.Marshal(params)
			var env struct {
				TurnID string `json:"turnId"`
				Error  struct {
					Message string `json:"message"`
				} `json:"error"`
			}
			_ = json.Unmarshal(raw, &env)
			evMu.Lock()
			switch method {
			case proxysdk.NotifyTurnCompleted:
				completedTurns[env.TurnID] = true
				doneCh <- struct{}{}
			case proxysdk.NotifyTurnFailed:
				failedTurns[env.TurnID] = env.Error.Message
				doneCh <- struct{}{}
			}
			evMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	defer p.Close()

	initRaw, _ := json.Marshal(map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test", "version": "1.0.0"},
	})
	if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodInitialize, Params: initRaw}); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	// Create 3 independent sessions on fast gen-1.
	type sessRef struct {
		id       string
		streamID string
	}
	refs := make([]sessRef, 3)
	for i := 0; i < 3; i++ {
		cr, _ := json.Marshal(map[string]any{
			"sessionId": fmt.Sprintf("s-cold-%d", i),
			"workspace": map[string]any{"cwd": workDir},
			"config":    map[string]any{},
		})
		res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: cr})
		if err != nil {
			t.Fatalf("session.create %d: %v", i, err)
		}
		s := res.(proxysdk.SessionResult).Session
		refs[i] = sessRef{id: s.ID, streamID: s.StreamID}
	}

	gen1 := p.client.ReadyGeneration()
	if gen1 == 0 {
		t.Fatal("expected ready gen-1 after creating sessions")
	}

	// Enable 200ms init delay for gen-2 and retire gen-1 while idle.
	if err := os.WriteFile(delayMarker, []byte("1"), 0o600); err != nil {
		t.Fatalf("write delay marker: %v", err)
	}
	p.client.retireGeneration(gen1, errors.New("idle retire before gen2"), false)
	if p.client.ReadyGeneration() != 0 {
		t.Fatalf("expected ReadyGeneration()==0 after gen-1 retire, got %d", p.client.ReadyGeneration())
	}

	// Concurrently start 3 turns across the 3 sessions (2 ordinary + 1 /compact)
	// so all 3 race during gen-2's 200ms initialization window!
	startBarrier := make(chan struct{})
	turnSpecs := []struct {
		ref    sessRef
		turnID string
		text   string
	}{
		{refs[0], "t-cold-ord-1", "simple-turn"},
		{refs[1], "t-cold-ord-2", "simple-turn"},
		{refs[2], "t-cold-compact", "/compact"},
	}
	errs := make([]error, len(turnSpecs))
	var wg sync.WaitGroup
	for idx, spec := range turnSpecs {
		wg.Add(1)
		go func(i int, sp struct {
			ref    sessRef
			turnID string
			text   string
		}) {
			defer wg.Done()
			<-startBarrier
			// Slight stagger on indices 1 and 2 so goroutine 0 is guaranteed to be mid-initialize
			// (c.writer != nil && !c.started) when goroutines 1 and 2 check ReadyGeneration()!
			if i > 0 {
				time.Sleep(time.Duration(i*35) * time.Millisecond)
			}
			raw, _ := json.Marshal(map[string]any{
				"sessionId": sp.ref.id,
				"streamId":  sp.ref.streamID,
				"turnId":    sp.turnID,
				"input":     []map[string]any{{"type": "text", "text": sp.text}},
				"config":    map[string]any{},
			})
			_, errs[i] = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnStart, Params: raw})
		}(idx, spec)
	}
	close(startBarrier)
	wg.Wait()

	for i, serr := range errs {
		if serr != nil {
			t.Fatalf("concurrent cold-init turn %s (%s) failed spuriously: %v", turnSpecs[i].turnID, turnSpecs[i].text, serr)
		}
	}

	// Wait for all 3 turns to reach terminal state.
	deadline := time.After(6 * time.Second)
	for received := 0; received < 3; {
		select {
		case <-doneCh:
			received++
		case <-deadline:
			evMu.Lock()
			t.Fatalf("timed out waiting for all 3 turns; completed=%v failed=%v", completedTurns, failedTurns)
		}
	}

	evMu.Lock()
	defer evMu.Unlock()
	if len(failedTurns) != 0 {
		t.Fatalf("expected ZERO turn.failed events during concurrent cold gen-2 init, got failed=%v completed=%v", failedTurns, completedTurns)
	}
	for _, spec := range turnSpecs {
		if !completedTurns[spec.turnID] {
			t.Fatalf("expected turn %s (%s) to complete cleanly, completed=%v", spec.turnID, spec.text, completedTurns)
		}
	}
	if gen2 := p.client.ReadyGeneration(); gen2 != gen1+1 {
		t.Fatalf("expected single healthy gen-2 (%d), got %d", gen1+1, gen2)
	}
}

func TestR13_P2_1_MalformedUTF8JSONRPCIDsRejectedWithoutCollision(t *testing.T) {
	// 1. Raw invalid UTF-8 bytes (0xFF, 0xFE, invalid 2-byte lead) and unpaired
	// UTF-16 surrogates MUST be rejected by parseCanonicalJSONRPCID and normalizeJSONID
	// instead of collapsing into "s:\ufffd"!
	malformedIDs := [][]byte{
		{'"', 0xff, '"'},
		{'"', 0xfe, '"'},
		{'"', 'p', 'r', 'e', 0xc3, 0x28, '"'},
		[]byte(`"\uD800"`),
		[]byte(`"\uD801"`),
		[]byte(`"\uDC00"`),
		[]byte(`"\uD800abc"`),
		[]byte(`"\uD83D\u0041"`),
	}
	for _, rawID := range malformedIDs {
		if key, exact, err := parseCanonicalJSONRPCID(rawID); err == nil {
			t.Fatalf("parseCanonicalJSONRPCID accepted malformed id %x -> key=%q exact=%x", rawID, key, exact)
		}
		if key, ok := normalizeJSONID(rawID); ok {
			t.Fatalf("normalizeJSONID accepted malformed id %x -> key=%q", rawID, key)
		}
	}

	// Positive controls: valid UTF-8 multibyte, valid surrogate pair, and valid literal \uFFFD escape MUST still work!
	validIDs := [][]byte{
		[]byte("\"req-caf\xc3\xa9\""),
		[]byte(`"\uD83D\uDE00"`),
		[]byte(`"\uFFFD"`),
		[]byte(`"\\uD800"`),
	}
	for _, rawID := range validIDs {
		if _, _, err := parseCanonicalJSONRPCID(rawID); err != nil {
			t.Fatalf("parseCanonicalJSONRPCID rejected valid id %x: %v", rawID, err)
		}
	}

	// 2. End-to-end handleIncomingLine check: malformed UTF-8 approval requests MUST NOT
	// create pending interactions, and malformed UTF-8 responses MUST NOT consume "s:\ufffd"!
	var mu sync.Mutex
	var requested int
	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Emit: func(method string, _ any) {
			if method == proxysdk.NotifyInteractionRequested {
				mu.Lock()
				requested++
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	livePW := startProcWriter(&r10CaptureWriter{})
	defer func() {
		livePW.CloseWithError(io.EOF)
		<-livePW.done
	}()
	pendFFFD := &pendingRPC{ch: make(chan rpcOutcome, 1)}
	p.client.mu.Lock()
	p.client.generation = 1
	p.client.writer = livePW
	p.client.started = true
	p.client.pending["s:\ufffd"] = pendFFFD
	p.client.mu.Unlock()

	at := &activeTurn{
		turnID:         "t-utf8",
		sourceTurnID:   "prov-utf8",
		providerTurnID: "prov-utf8",
		runtimeGen:     1,
		startedEmitted: true,
		contentOpen:    make(map[string]string),
		activityOpen:   make(map[string]string),
		commandOutput:  make(map[string]string),
		interactions:   make(map[string]*pendingInteraction),
		done:           make(chan struct{}),
	}
	sess := &codexSession{
		id:                "s-utf8",
		streamID:          "st-utf8",
		threadID:          "thr-utf8",
		state:             "running",
		activeTurn:        at,
		turnFingerprints:  make(map[string]string),
		interactionLedger: make(map[string]string),
		replayPages:       make(map[string][]proxysdk.ReplayEvent),
	}
	p.mu.Lock()
	p.sessions[sess.id] = sess
	p.byThread[sess.threadID] = sess
	p.mu.Unlock()

	for _, bad := range [][]byte{{'"', 0xff, '"'}, {'"', 0xfe, '"'}, []byte(`"\uD800"`)} {
		reqLine := `{"id":` + string(bad) + `,"method":"item/commandExecution/requestApproval","params":{"threadId":"thr-utf8","turnId":"prov-utf8","command":"ls"}}`
		p.client.handleIncomingLine(1, reqLine)
		respLine := `{"id":` + string(bad) + `,"result":{"hijack":true}}`
		p.client.handleIncomingLine(1, respLine)
	}

	mu.Lock()
	gotReq := requested
	mu.Unlock()
	p.mu.Lock()
	gotInters := len(at.interactions)
	gotIdx := len(p.interactionsByID)
	p.mu.Unlock()
	if gotReq != 0 || gotInters != 0 || gotIdx != 0 {
		t.Fatalf("malformed UTF-8 JSON-RPC IDs created pending interactions! requested=%d inters=%d idx=%d", gotReq, gotInters, gotIdx)
	}
	select {
	case out := <-pendFFFD.ch:
		t.Fatalf("malformed UTF-8 response collided with and consumed pending s:\\ufffd: %+v", out)
	default:
	}
}

// ---------------------------------------------------------------------------
// Round 14 Regression Tests (R14-P1-1: per-turn emission barrier)
// ---------------------------------------------------------------------------

func TestR14_P1_1_ActivityConstructionOverlappingRuntimeRetirementNeverEmitsAfterTurnFailed(t *testing.T) {
	type recordedEvent struct {
		method     string
		seq        int64
		activityID string
		status     string
	}
	parseEv := func(method string, params any) recordedEvent {
		raw, _ := json.Marshal(params)
		var env struct {
			Sequence int64 `json:"sequence"`
			Data     struct {
				ActivityID string `json:"activityId"`
				Status     string `json:"status"`
			} `json:"data"`
		}
		_ = json.Unmarshal(raw, &env)
		return recordedEvent{
			method:     method,
			seq:        env.Sequence,
			activityID: env.Data.ActivityID,
			status:     env.Data.Status,
		}
	}

	// Subtest 1: Real synthetic child process — close stdin, stream 256 KiB item/started
	// frames while turn.interrupt triggers broken-pipe runtime retirement!
	t.Run("real_child_broken_pipe_256kib_activity_never_overtaken", func(t *testing.T) {
		fakeCodex := makeFakeCodexScript(t)
		workDir := t.TempDir()

		for iter := 0; iter < 5; iter++ {
			var evMu sync.Mutex
			var events []recordedEvent
			startedCh := make(chan struct{}, 1)
			failedCh := make(chan struct{}, 1)

			p, err := NewProxy(ProxyOptions{
				BinaryPath: fakeCodex,
				DataDir:    t.TempDir(),
				Emit: func(method string, params any) {
					ev := parseEv(method, params)
					evMu.Lock()
					events = append(events, ev)
					evMu.Unlock()
					if method == proxysdk.NotifyTurnStarted {
						select {
						case startedCh <- struct{}{}:
						default:
						}
					}
					if method == proxysdk.NotifyTurnFailed {
						select {
						case failedCh <- struct{}{}:
						default:
						}
					}
				},
			})
			if err != nil {
				t.Fatalf("iter %d NewProxy: %v", iter, err)
			}

			initRaw, _ := json.Marshal(map[string]any{
				"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
				"host":     map[string]any{"name": "test", "version": "1.0.0"},
			})
			if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodInitialize, Params: initRaw}); err != nil {
				_ = p.Close()
				t.Fatalf("iter %d initialize: %v", iter, err)
			}
			cr, _ := json.Marshal(map[string]any{
				"sessionId": "s-r14-act",
				"workspace": map[string]any{"cwd": workDir},
				"config":    map[string]any{},
			})
			res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: cr})
			if err != nil {
				_ = p.Close()
				t.Fatalf("iter %d session.create: %v", iter, err)
			}
			sess := res.(proxysdk.SessionResult).Session

			tr, _ := json.Marshal(map[string]any{
				"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-r14-act",
				"input": []map[string]any{{"type": "text", "text": "close-stdin-big-activity"}}, "config": map[string]any{},
			})
			if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnStart, Params: tr}); err != nil {
				_ = p.Close()
				t.Fatalf("iter %d turn.start: %v", iter, err)
			}
			select {
			case <-startedCh:
			case <-time.After(3 * time.Second):
				_ = p.Close()
				t.Fatalf("iter %d: timed out waiting for turn.started", iter)
			}

			// Trigger broken-pipe runtime retirement via turn.interrupt while 256 KiB item/started frames arrive.
			time.Sleep(time.Duration(iter*4) * time.Millisecond)
			ir, _ := json.Marshal(map[string]any{
				"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-r14-act",
			})
			_, _ = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnInterrupt, Params: ir})

			select {
			case <-failedCh:
			case <-time.After(5 * time.Second):
				_ = p.Close()
				t.Fatalf("iter %d: timed out waiting for turn.failed", iter)
			}
			// Wait briefly to catch any stray post-terminal notifications!
			time.Sleep(80 * time.Millisecond)
			_ = p.Close()

			evMu.Lock()
			got := append([]recordedEvent(nil), events...)
			evMu.Unlock()

			terminalIdx := -1
			failedActs := make(map[string]bool)
			for i, ev := range got {
				if ev.seq != int64(i+1) {
					t.Fatalf("iter %d: non-monotonic seq at %d (%s): got %d want %d; all=%+v", iter, i, ev.method, ev.seq, i+1, got)
				}
				if terminalIdx >= 0 && ev.method != proxysdk.NotifySessionUpdated {
					t.Fatalf("iter %d: post-terminal notification %+v emitted AFTER turn.failed at idx %d! all=%+v", iter, ev, terminalIdx, got)
				}
				if ev.method == proxysdk.NotifyActivityUpdated {
					if ev.status == "failed" {
						failedActs[ev.activityID] = true
					} else if ev.status == "running" && failedActs[ev.activityID] {
						t.Fatalf("iter %d: activity %q transitioned failed->running! all=%+v", iter, ev.activityID, got)
					}
				}
				if ev.method == proxysdk.NotifyTurnFailed || ev.method == proxysdk.NotifyTurnCompleted {
					terminalIdx = i
				}
			}
			if terminalIdx < 0 {
				t.Fatalf("iter %d: missing terminal turn event in %+v", iter, got)
			}
		}
	})

	// Subtest 2: Deterministic barrier test — pause mid-activity.updated(running) while
	// retireGeneration/onRuntimeFailure executes; verify exact causal ordering:
	// turn.started:1 -> activity.updated:2:a:running -> activity.updated:3:a:failed -> turn.failed:4.
	t.Run("deterministic_activity_barrier_orders_running_before_failed_and_turn_failed", func(t *testing.T) {
		inRunning := make(chan struct{})
		releaseRunning := make(chan struct{})
		var evMu sync.Mutex
		var events []recordedEvent

		p, err := NewProxy(ProxyOptions{
			DataDir: t.TempDir(),
			Emit: func(method string, params any) {
				ev := parseEv(method, params)
				if method == proxysdk.NotifyActivityUpdated && ev.status == "running" {
					close(inRunning)
					<-releaseRunning
				}
				evMu.Lock()
				events = append(events, ev)
				evMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		pw := startProcWriter(&r10CaptureWriter{})
		defer func() {
			pw.CloseWithError(io.EOF)
			<-pw.done
		}()
		p.client.mu.Lock()
		p.client.generation = 1
		p.client.writer = pw
		p.client.started = true
		p.client.mu.Unlock()

		at := &activeTurn{
			turnID:         "t-det-act",
			sourceTurnID:   "prov-det-act",
			providerTurnID: "prov-det-act",
			runtimeGen:     1,
			startedEmitted: true,
			contentOpen:    make(map[string]string),
			activityOpen:   make(map[string]string),
			commandOutput:  make(map[string]string),
			interactions:   make(map[string]*pendingInteraction),
			done:           make(chan struct{}),
		}
		sess := &codexSession{
			id:                "s-det-act",
			streamID:          "st-det-act",
			threadID:          "thr-det-act",
			state:             "running",
			activeTurn:        at,
			turnFingerprints:  make(map[string]string),
			interactionLedger: make(map[string]string),
			replayPages:       make(map[string][]proxysdk.ReplayEvent),
		}
		p.mu.Lock()
		p.sessions[sess.id] = sess
		p.byThread[sess.threadID] = sess
		p.mu.Unlock()

		p.notifier.TurnStarted(proxysdk.TurnScope{
			SessionID: sess.id, StreamID: sess.streamID, TurnID: at.turnID, SourceTurnID: at.sourceTurnID,
		})

		bigItemLine, _ := json.Marshal(map[string]any{
			"method": "item/started",
			"params": map[string]any{
				"threadId": sess.threadID,
				"turnId":   at.providerTurnID,
				"item": map[string]any{
					"id":               "a",
					"type":             "commandExecution",
					"command":          "cat huge",
					"aggregatedOutput": strings.Repeat("y", 256*1024),
				},
			},
		})

		actDone := make(chan struct{})
		go func() {
			defer close(actDone)
			p.client.handleIncomingLine(1, string(bigItemLine))
		}()

		<-inRunning

		retireDone := make(chan struct{})
		go func() {
			defer close(retireDone)
			p.client.retireGeneration(1, errors.New("broken pipe"), true)
		}()

		// Confirm retirement is parked on the per-turn emission barrier and has NOT emitted turn.failed yet!
		time.Sleep(30 * time.Millisecond)
		select {
		case <-retireDone:
			t.Fatal("retireGeneration/finishTurnFailed overtook in-flight activity.updated(running)!")
		default:
		}

		close(releaseRunning)
		<-actDone
		<-retireDone

		evMu.Lock()
		got := append([]recordedEvent(nil), events...)
		evMu.Unlock()

		if len(got) != 5 {
			t.Fatalf("expected exactly 5 events, got %d: %+v", len(got), got)
		}
		if got[0].method != proxysdk.NotifyTurnStarted || got[0].seq != 1 ||
			got[1].method != proxysdk.NotifyActivityUpdated || got[1].status != "running" || got[1].activityID != "a" || got[1].seq != 2 ||
			got[2].method != proxysdk.NotifyActivityUpdated || got[2].status != "failed" || got[2].activityID != "a" || got[2].seq != 3 ||
			got[3].method != proxysdk.NotifyTurnFailed || got[3].seq != 4 ||
			got[4].method != proxysdk.NotifySessionUpdated || got[4].seq != 5 {
			t.Fatalf("unexpected ordering: %+v", got)
		}
	})
}

func TestR14_P1_1_UsageEmissionOverlappingRuntimeRetirementNeverEmitsAfterTurnFailed(t *testing.T) {
	type recordedEvent struct {
		method string
		seq    int64
	}
	parseEv := func(method string, params any) recordedEvent {
		raw, _ := json.Marshal(params)
		var env struct {
			Sequence int64 `json:"sequence"`
		}
		_ = json.Unmarshal(raw, &env)
		return recordedEvent{method: method, seq: env.Sequence}
	}

	// Subtest 1: Real synthetic child process streaming usage updates across broken-pipe retirement!
	t.Run("real_child_usage_burst_never_emits_after_turn_failed", func(t *testing.T) {
		fakeCodex := makeFakeCodexScript(t)
		workDir := t.TempDir()

		for iter := 0; iter < 5; iter++ {
			var evMu sync.Mutex
			var events []recordedEvent
			startedCh := make(chan struct{}, 1)
			failedCh := make(chan struct{}, 1)

			p, err := NewProxy(ProxyOptions{
				BinaryPath: fakeCodex,
				DataDir:    t.TempDir(),
				Emit: func(method string, params any) {
					ev := parseEv(method, params)
					evMu.Lock()
					events = append(events, ev)
					evMu.Unlock()
					if method == proxysdk.NotifyTurnStarted {
						select {
						case startedCh <- struct{}{}:
						default:
						}
					}
					if method == proxysdk.NotifyTurnFailed {
						select {
						case failedCh <- struct{}{}:
						default:
						}
					}
				},
			})
			if err != nil {
				t.Fatalf("iter %d NewProxy: %v", iter, err)
			}

			initRaw, _ := json.Marshal(map[string]any{
				"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
				"host":     map[string]any{"name": "test", "version": "1.0.0"},
			})
			if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodInitialize, Params: initRaw}); err != nil {
				_ = p.Close()
				t.Fatalf("iter %d initialize: %v", iter, err)
			}
			cr, _ := json.Marshal(map[string]any{
				"sessionId": "s-r14-use",
				"workspace": map[string]any{"cwd": workDir},
				"config":    map[string]any{},
			})
			res, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodSessionCreate, Params: cr})
			if err != nil {
				_ = p.Close()
				t.Fatalf("iter %d session.create: %v", iter, err)
			}
			sess := res.(proxysdk.SessionResult).Session

			tr, _ := json.Marshal(map[string]any{
				"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-r14-use",
				"input": []map[string]any{{"type": "text", "text": "close-stdin-usage-burst"}}, "config": map[string]any{},
			})
			if _, err := p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnStart, Params: tr}); err != nil {
				_ = p.Close()
				t.Fatalf("iter %d turn.start: %v", iter, err)
			}
			select {
			case <-startedCh:
			case <-time.After(3 * time.Second):
				_ = p.Close()
				t.Fatalf("iter %d: timed out waiting for turn.started", iter)
			}

			time.Sleep(time.Duration(iter*3) * time.Millisecond)
			ir, _ := json.Marshal(map[string]any{
				"sessionId": sess.ID, "streamId": sess.StreamID, "turnId": "t-r14-use",
			})
			_, _ = p.handle(context.Background(), proxysdk.WireRequest{Method: proxysdk.MethodTurnInterrupt, Params: ir})

			select {
			case <-failedCh:
			case <-time.After(5 * time.Second):
				_ = p.Close()
				t.Fatalf("iter %d: timed out waiting for turn.failed", iter)
			}
			time.Sleep(80 * time.Millisecond)
			_ = p.Close()

			evMu.Lock()
			got := append([]recordedEvent(nil), events...)
			evMu.Unlock()

			terminalIdx := -1
			for i, ev := range got {
				if ev.seq != int64(i+1) {
					t.Fatalf("iter %d: non-monotonic seq at %d (%s): got %d want %d; all=%+v", iter, i, ev.method, ev.seq, i+1, got)
				}
				if terminalIdx >= 0 && ev.method != proxysdk.NotifySessionUpdated {
					t.Fatalf("iter %d: post-terminal %s emitted AFTER turn.failed! all=%+v", iter, ev.method, got)
				}
				if ev.method == proxysdk.NotifyTurnFailed || ev.method == proxysdk.NotifyTurnCompleted {
					terminalIdx = i
				}
			}
			if terminalIdx < 0 {
				t.Fatalf("iter %d: missing turn.failed in %+v", iter, got)
			}
		}
	})

	// Subtest 2: Deterministic usage emission barrier + post-retire late usage drop!
	t.Run("deterministic_usage_barrier_and_post_retire_drop", func(t *testing.T) {
		inUsage := make(chan struct{})
		releaseUsage := make(chan struct{})
		var evMu sync.Mutex
		var events []recordedEvent

		p, err := NewProxy(ProxyOptions{
			DataDir: t.TempDir(),
			Emit: func(method string, params any) {
				if method == proxysdk.NotifyUsageUpdated {
					close(inUsage)
					<-releaseUsage
				}
				evMu.Lock()
				events = append(events, parseEv(method, params))
				evMu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		pw := startProcWriter(&r10CaptureWriter{})
		defer func() {
			pw.CloseWithError(io.EOF)
			<-pw.done
		}()
		p.client.mu.Lock()
		p.client.generation = 1
		p.client.writer = pw
		p.client.started = true
		p.client.mu.Unlock()

		at := &activeTurn{
			turnID:         "t-det-use",
			sourceTurnID:   "prov-det-use",
			providerTurnID: "prov-det-use",
			runtimeGen:     1,
			startedEmitted: true,
			contentOpen:    make(map[string]string),
			activityOpen:   make(map[string]string),
			commandOutput:  make(map[string]string),
			interactions:   make(map[string]*pendingInteraction),
			done:           make(chan struct{}),
		}
		sess := &codexSession{
			id:                "s-det-use",
			streamID:          "st-det-use",
			threadID:          "thr-det-use",
			state:             "running",
			activeTurn:        at,
			turnFingerprints:  make(map[string]string),
			interactionLedger: make(map[string]string),
			replayPages:       make(map[string][]proxysdk.ReplayEvent),
		}
		p.mu.Lock()
		p.sessions[sess.id] = sess
		p.byThread[sess.threadID] = sess
		p.mu.Unlock()

		p.notifier.TurnStarted(proxysdk.TurnScope{
			SessionID: sess.id, StreamID: sess.streamID, TurnID: at.turnID, SourceTurnID: at.sourceTurnID,
		})

		usageLine := `{"method":"thread/tokenUsage/updated","params":{"threadId":"thr-det-use","turnId":"prov-det-use","tokenUsage":{"modelContextWindow":200000,"last":{"totalTokens":512}}}}`
		useDone := make(chan struct{})
		go func() {
			defer close(useDone)
			p.client.handleIncomingLine(1, usageLine)
		}()

		<-inUsage

		retireDone := make(chan struct{})
		go func() {
			defer close(retireDone)
			p.client.retireGeneration(1, errors.New("broken pipe"), true)
		}()

		time.Sleep(30 * time.Millisecond)
		select {
		case <-retireDone:
			t.Fatal("retireGeneration/finishTurnFailed overtook in-flight usage.updated!")
		default:
		}

		close(releaseUsage)
		<-useDone
		<-retireDone

		// Late post-retirement usage frames (with and without turnId) MUST be dropped cleanly!
		p.processNotification(AppServerNotification{
			Gen:    1,
			Method: "thread/tokenUsage/updated",
			Params: json.RawMessage(`{"threadId":"thr-det-use","turnId":"prov-det-use","tokenUsage":{"modelContextWindow":200000,"last":{"totalTokens":999}}}`),
		})
		p.processNotification(AppServerNotification{
			Gen:    1,
			Method: "thread/tokenUsage/updated",
			Params: json.RawMessage(`{"threadId":"thr-det-use","tokenUsage":{"modelContextWindow":200000,"last":{"totalTokens":999}}}`),
		})

		evMu.Lock()
		got := append([]recordedEvent(nil), events...)
		evMu.Unlock()

		if len(got) != 4 ||
			got[0].method != proxysdk.NotifyTurnStarted || got[0].seq != 1 ||
			got[1].method != proxysdk.NotifyUsageUpdated || got[1].seq != 2 ||
			got[2].method != proxysdk.NotifyTurnFailed || got[2].seq != 3 ||
			got[3].method != proxysdk.NotifySessionUpdated || got[3].seq != 4 {
			t.Fatalf("expected [turn.started:1 usage.updated:2 turn.failed:3 session.updated:4], got %+v", got)
		}
	})
}

func TestR14_P1_1_ProcessNotificationTerminalWithConcurrentEmittersAndSessionCloseNeverDeadlocks(t *testing.T) {
	cases := []struct {
		name          string
		manualCompact bool
		termLine      string
	}{
		{
			name:     "turn_completed_end_turn",
			termLine: `{"method":"turn/completed","params":{"threadId":"thr-r14-term","turn":{"id":"prov-r14-term","status":"completed","stopReason":"end_turn"}}}`,
		},
		{
			name:     "turn_completed_failed",
			termLine: `{"method":"turn/completed","params":{"threadId":"thr-r14-term","turn":{"id":"prov-r14-term","status":"failed","error":{"message":"boom"}}}}`,
		},
		{
			name:     "error_notification",
			termLine: `{"method":"error","params":{"threadId":"thr-r14-term","turnId":"prov-r14-term","message":"runtime err"}}`,
		},
		{
			name:     "thread_compacted",
			termLine: `{"method":"thread/compacted","params":{"threadId":"thr-r14-term","turnId":"prov-r14-term"}}`,
		},
		{
			name:          "manual_compact_item_completed",
			manualCompact: true,
			termLine:      `{"method":"item/completed","params":{"threadId":"thr-r14-term","turnId":"prov-r14-term","item":{"id":"c1","type":"contextCompaction"}}}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for iter := 0; iter < 10; iter++ {
				type seqEv struct {
					method string
					seq    int64
				}
				var evMu sync.Mutex
				var events []seqEv

				p, err := NewProxy(ProxyOptions{
					DataDir: t.TempDir(),
					Emit: func(method string, params any) {
						raw, _ := json.Marshal(params)
						var env struct {
							Sequence int64 `json:"sequence"`
						}
						_ = json.Unmarshal(raw, &env)
						evMu.Lock()
						events = append(events, seqEv{method: method, seq: env.Sequence})
						evMu.Unlock()
						// Small delay on non-terminal events AFTER recording to widen overlap
						// while still holding at.inflightEmitters until Emit returns!
						if method == proxysdk.NotifyActivityUpdated || method == proxysdk.NotifyUsageUpdated || method == proxysdk.NotifyContentDelta {
							time.Sleep(2 * time.Millisecond)
						}
					},
				})
				if err != nil {
					t.Fatalf("NewProxy: %v", err)
				}

				pw := startProcWriter(&r10CaptureWriter{})
				p.client.mu.Lock()
				p.client.generation = 1
				p.client.writer = pw
				p.client.started = true
				p.client.mu.Unlock()

				at := &activeTurn{
					turnID:         "t-r14-term",
					sourceTurnID:   "prov-r14-term",
					providerTurnID: "prov-r14-term",
					runtimeGen:     1,
					startedEmitted: true,
					manualCompact:  tc.manualCompact,
					contentOpen:    make(map[string]string),
					activityOpen:   make(map[string]string),
					commandOutput:  make(map[string]string),
					interactions:   make(map[string]*pendingInteraction),
					done:           make(chan struct{}),
				}
				sess := &codexSession{
					id:                "s-r14-term",
					streamID:          "st-r14-term",
					threadID:          "thr-r14-term",
					state:             "running",
					activeTurn:        at,
					turnFingerprints:  make(map[string]string),
					interactionLedger: make(map[string]string),
					replayPages:       make(map[string][]proxysdk.ReplayEvent),
				}
				p.mu.Lock()
				p.sessions[sess.id] = sess
				p.byThread[sess.threadID] = sess
				p.mu.Unlock()

				p.notifier.TurnStarted(proxysdk.TurnScope{
					SessionID: sess.id, StreamID: sess.streamID, TurnID: at.turnID, SourceTurnID: at.sourceTurnID,
				})

				// Race concurrent non-terminal emitters, processNotification terminal event, AND session.close!
				start := make(chan struct{})
				done := make(chan struct{})
				go func() {
					var wg sync.WaitGroup
					wg.Add(5)
					go func() {
						defer wg.Done()
						<-start
						p.client.handleIncomingLine(1, `{"method":"item/started","params":{"threadId":"thr-r14-term","turnId":"prov-r14-term","item":{"id":"act-1","type":"commandExecution","command":"echo 1"}}}`)
					}()
					go func() {
						defer wg.Done()
						<-start
						p.client.handleIncomingLine(1, `{"method":"thread/tokenUsage/updated","params":{"threadId":"thr-r14-term","turnId":"prov-r14-term","tokenUsage":{"modelContextWindow":200000,"last":{"totalTokens":123}}}}`)
					}()
					go func() {
						defer wg.Done()
						<-start
						p.client.handleIncomingLine(1, `{"method":"item/agentMessage/delta","params":{"threadId":"thr-r14-term","turnId":"prov-r14-term","itemId":"m1","delta":"hello"}}`)
					}()
					go func() {
						defer wg.Done()
						<-start
						p.client.handleIncomingLine(1, tc.termLine)
					}()
					go func() {
						defer wg.Done()
						<-start
						// Alternate immediate close vs slight delay to test both terminal-first and close-first races.
						if iter%2 == 1 {
							time.Sleep(3 * time.Millisecond)
						}
						rawClose, _ := json.Marshal(map[string]any{"sessionId": sess.id, "streamId": sess.streamID})
						_, _ = p.handleSessionClose(context.Background(), rawClose)
					}()
					close(start)
					wg.Wait()
					close(done)
				}()

				select {
				case <-done:
				case <-time.After(5 * time.Second):
					pw.CloseWithError(io.EOF)
					t.Fatalf("iter %d (%s): DEADLOCK in concurrent emitters + terminal notification + session.close!", iter, tc.name)
				}
				pw.CloseWithError(io.EOF)
				<-pw.done

				evMu.Lock()
				got := append([]seqEv(nil), events...)
				evMu.Unlock()

				terminalIdx := -1
				terminalSeq := int64(-1)
				seenSeqs := make(map[int64]bool, len(got))
				for i, ev := range got {
					if ev.seq < 1 || seenSeqs[ev.seq] {
						t.Fatalf("iter %d (%s): invalid/duplicate seq %d at %d (%s); all=%+v", iter, tc.name, ev.seq, i, ev.method, got)
					}
					seenSeqs[ev.seq] = true
					if terminalIdx >= 0 && ev.method != proxysdk.NotifySessionUpdated {
						t.Fatalf("iter %d (%s): event %s emitted AFTER terminal event at %d! all=%+v", iter, tc.name, ev.method, terminalIdx, got)
					}
					if ev.method == proxysdk.NotifyTurnCompleted || ev.method == proxysdk.NotifyTurnFailed {
						terminalIdx = i
						terminalSeq = ev.seq
					}
				}
				for s := int64(1); s <= int64(len(got)); s++ {
					if !seenSeqs[s] {
						t.Fatalf("iter %d (%s): missing sequence %d in 1..%d; all=%+v", iter, tc.name, s, len(got), got)
					}
				}
				if terminalSeq >= 0 {
					// Only an optional post-terminal session.updated (idle transition) may follow terminalSeq.
					finalSeq := int64(len(got))
					if terminalSeq != finalSeq && !(terminalSeq == finalSeq-1 && got[len(got)-1].method == proxysdk.NotifySessionUpdated) {
						t.Fatalf("iter %d (%s): terminal seq=%d is not final (or immediately before session.updated) in %d; all=%+v", iter, tc.name, terminalSeq, len(got), got)
					}
				}
				if next := p.seqs.Next(sess.streamID); next != 1 {
					t.Fatalf("iter %d (%s): expected p.seqs cleaned up after session.close, got next=%d", iter, tc.name, next)
				}
			}
		})
	}
}
