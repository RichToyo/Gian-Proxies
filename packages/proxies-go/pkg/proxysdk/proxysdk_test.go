package proxysdk

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestFrameReaderArbitraryLengthAndLimits(t *testing.T) {
	// Test >256 KiB line (well past bufio.Scanner's 64 KiB default) + CRLF.
	bigText := strings.Repeat("a", 300*1024)
	input := bigText + "\r\nsecond-line\nthird-no-newline"
	fr := NewFrameReader(strings.NewReader(input), MaxNDJSONLineBytes)

	l1, err := fr.ReadLine()
	if err != nil {
		t.Fatalf("read line 1: %v", err)
	}
	if l1 != bigText {
		t.Fatalf("line 1 len=%d, want %d", len(l1), len(bigText))
	}
	l2, err := fr.ReadLine()
	if err != nil || l2 != "second-line" {
		t.Fatalf("line 2 = %q, err=%v", l2, err)
	}
	l3, err := fr.ReadLine()
	if err != nil || l3 != "third-no-newline" {
		t.Fatalf("line 3 = %q, err=%v", l3, err)
	}
	_, err = fr.ReadLine()
	if !errors.Is(err, io.EOF) {
		t.Fatalf("expected EOF, got %v", err)
	}

	// Exact max limit with trailing \r\n succeeds.
	exact := strings.Repeat("x", 64)
	frExact := NewFrameReader(strings.NewReader(exact+"\r\n"), 64)
	got, err := frExact.ReadLine()
	if err != nil || got != exact {
		t.Fatalf("exact limit failed: got=%q err=%v", got, err)
	}

	// Exceeding maxBytes fails closed with ParseError.
	frOver := NewFrameReader(strings.NewReader(strings.Repeat("x", 65)+"\n"), 64)
	_, err = frOver.ReadLine()
	var werr *WireRequestError
	if !errors.As(err, &werr) || werr.Code != CodeParseError || !werr.Fatal {
		t.Fatalf("expected fatal parse error, got %v", err)
	}

	// Invalid UTF-8 fails closed with ParseError.
	frBadUTF8 := NewFrameReader(bytes.NewReader([]byte{0xff, 0xfe, '\n'}), 1024)
	_, err = frBadUTF8.ReadLine()
	if !errors.As(err, &werr) || werr.Code != CodeParseError || !werr.Fatal {
		t.Fatalf("expected fatal UTF-8 error, got %v", err)
	}
}

func TestFrameWriterConcurrentSafety(t *testing.T) {
	var buf bytes.Buffer
	fw := NewFrameWriter(&buf, MaxNDJSONLineBytes, DefaultErrorMapper)

	const workers = 32
	const msgsPerWorker = 40
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(id int) {
			defer wg.Done()
			for j := 0; j < msgsPerWorker; j++ {
				if j%2 == 0 {
					_ = fw.WriteNotification(NotifyContentDelta, map[string]any{
						"worker": id,
						"seq":    j,
						"delta":  strings.Repeat("z", 128),
					})
				} else {
					_ = fw.WriteResult(fmt.Sprintf("req-%d-%d", id, j), OKResult{OK: true})
				}
			}
		}(i)
	}
	wg.Wait()

	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != workers*msgsPerWorker {
		t.Fatalf("got %d lines, want %d", len(lines), workers*msgsPerWorker)
	}
	for idx, line := range lines {
		var obj map[string]any
		if err := json.Unmarshal([]byte(line), &obj); err != nil {
			t.Fatalf("line %d corrupted/interleaved: %v (%q)", idx, err, line)
		}
		if obj["jsonrpc"] != JSONRPCVersion {
			t.Fatalf("line %d missing jsonrpc 2.0", idx)
		}
	}
}

func TestAll24DomainErrorCodes(t *testing.T) {
	if len(AllDomainCodes) != 24 {
		t.Fatalf("expected 24 domain codes, got %d", len(AllDomainCodes))
	}
	seen := make(map[DomainCode]bool)
	for _, code := range AllDomainCodes {
		if seen[code] {
			t.Fatalf("duplicate domain code %s", code)
		}
		seen[code] = true
		obj := NewDomainError(code, "boom", true, map[string]any{"k": "v"}).ToJSONRPC()
		if obj.Code != CodeDomainError {
			t.Fatalf("domain code %s mapped to %d, want %d", code, obj.Code, CodeDomainError)
		}
		data, ok := obj.Data.(JSONRPCErrorData)
		if !ok || data.DomainCode != code || !data.Retryable {
			t.Fatalf("unexpected error data for %s: %#v", code, obj.Data)
		}
	}
}

func TestAll19TypedNotifications(t *testing.T) {
	var emitted []struct {
		method string
		params any
	}
	var mu sync.Mutex
	n := NewNotifier(func(method string, params any) {
		mu.Lock()
		emitted = append(emitted, struct {
			method string
			params any
		}{method, params})
		mu.Unlock()
	}, nil)

	turn := TurnScope{SessionID: "s1", StreamID: "st1", TurnID: "t1", SourceTurnID: "t1"}
	sess := SessionScope{SessionID: "s1", StreamID: "st1"}

	n.TurnStarted(turn)
	n.InputRecorded(turn, InputRecordedData{Input: []InputItem{{Type: "text", Text: "hi"}}})
	n.ContentDelta(turn, ContentDeltaData{ContentID: "c1", Kind: "text", Format: "plain", Delta: "hello"})
	n.ContentCompleted(turn, ContentCompletedData{ContentID: "c1", Kind: "text", Format: "plain", Content: "hello"})
	n.SessionUpdated(sess, SessionUpdatedData{State: "running"})
	n.ActivityUpdated(turn, ActivityUpdatedData{ActivityID: "a1", Kind: "command", Title: "ls", Status: "succeeded", Presentation: ActivityPresentation{Type: "command", Data: map[string]any{"command": "ls"}}})
	n.StepUpdated(turn, StepUpdatedData{StepID: "step1", Index: 0, Status: "completed"})
	n.RequestUpdated(turn, RequestUpdatedData{RequestID: "r1", Reason: "initial"})
	n.InteractionRequested(turn, InteractionRequestedData{InteractionID: "i1", Presentation: InteractionPresentation{Kind: "permission"}, Actions: []InteractionAction{{ID: "allow", Label: "Allow", Style: "primary"}}})
	n.InteractionResolved(turn, InteractionResolvedData{InteractionID: "i1", Outcome: "submitted", ActionID: "allow"})
	n.PlanUpdated(turn, PlanUpdatedData{PlanID: "p1", Title: "Plan", Steps: []PlanStep{{ID: "1", Text: "step", Status: "completed"}}})
	n.DiffUpdated(turn, DiffUpdatedData{DiffID: "d1", Diff: "--- a\n+++ b\n", Truncated: false})
	n.TurnUsageUpdated(turn, UsageUpdatedData{HasContext: true, Context: &ContextUsage{Used: 100}})
	n.SessionUsageUpdated(sess, UsageUpdatedData{HasContext: true, Context: nil})
	n.TurnCompleted(turn, "completed")
	n.TurnFailed(turn, RuntimeErrorData{DomainCode: DomainRuntimeError, Message: "err"})
	n.SessionRuntimeError(sess, RuntimeErrorData{DomainCode: DomainRuntimeError, Message: "serr"})
	n.ProcessRuntimeError(RuntimeErrorData{DomainCode: DomainRuntimeError, Message: "perr"})
	n.CatalogChanged("updated", "rev1")
	n.HistoryChanged(sess, "changed", "rev2")

	if len(emitted) != 20 {
		t.Fatalf("expected 20 emitted notifications (19 schemas + both usage scopes), got %d", len(emitted))
	}
	// Verify SessionUsageUpdated encodes explicit "context": null.
	rawUsage, err := MarshalCompactJSON(emitted[13].params)
	if err != nil {
		t.Fatalf("marshal usage: %v", err)
	}
	if !strings.Contains(string(rawUsage), `"context":null`) {
		t.Fatalf("expected explicit context:null in %s", string(rawUsage))
	}
}

func TestHostBindingAndQuotaIdentity(t *testing.T) {
	key := base64.RawURLEncoding.EncodeToString([]byte("01234567890123456789012345678901"))
	binding := NativeSessionHostBinding{
		PluginID:        "ai.deepseek.harness",
		SessionID:       "sess-1",
		NativeSessionID: "nat-1",
		CWD:             "/tmp/a<b&c>d",
	}
	proof := SignHostBinding(key, binding)
	if len(proof) != 43 {
		t.Fatalf("expected 43-char base64url proof, got len=%d (%q)", len(proof), proof)
	}
	// Cross-check against manual JS JSON.stringify payload (no HTML escaping,
	// literal U+2028 / U+2029 preserved).
	bindingSep := NativeSessionHostBinding{
		PluginID:        "ai.deepseek.harness",
		SessionID:       "sess-1",
		NativeSessionID: "nat-1",
		CWD:             "/tmp/a<b&c>d\u2028line\u2029para",
	}
	proofSep := SignHostBinding(key, bindingSep)
	rawPayloadSep := "[\"gian.proxy/2.1/session.create/host-binding/v1\",\"ai.deepseek.harness\",\"sess-1\",\"nat-1\",\"/tmp/a<b&c>d\u2028line\u2029para\"]"
	macSep := hmac.New(sha256.New, []byte(key))
	macSep.Write([]byte(rawPayloadSep))
	wantSep := base64.RawURLEncoding.EncodeToString(macSep.Sum(nil))
	if proofSep != wantSep {
		t.Fatalf("U+2028/U+2029 host-binding mismatch: got %s, want %s", proofSep, wantSep)
	}
	if !VerifyHostBinding(key, bindingSep, proofSep) {
		t.Fatal("VerifyHostBinding rejected valid U+2028/U+2029 proof")
	}

	rawPayload := `["gian.proxy/2.1/session.create/host-binding/v1","ai.deepseek.harness","sess-1","nat-1","/tmp/a<b&c>d"]`
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(rawPayload))
	want := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if proof != want {
		t.Fatalf("proof mismatch: got %s, want %s", proof, want)
	}
	if !VerifyHostBinding(key, binding, proof) {
		t.Fatal("VerifyHostBinding rejected valid proof")
	}
	if VerifyHostBinding(key, binding, proof[:42]+"A") {
		t.Fatal("VerifyHostBinding accepted tampered proof")
	}

	nonce := hex.EncodeToString([]byte("abcdefghijklmnopqrstuvwxyz012345"))
	id, err := QuotaIdentity([]any{"codex", "/home/u/.codex\u2028", "u@example.com", "plus"}, nonce)
	if err != nil || len(id) != 64 {
		t.Fatalf("QuotaIdentity failed: id=%q err=%v", id, err)
	}
	// Verify QuotaIdentity uses literal U+2028 matching JS JSON.stringify.
	qKey, _ := hex.DecodeString(nonce)
	qMac := hmac.New(sha256.New, qKey)
	qMac.Write([]byte("[\"codex\",\"/home/u/.codex\u2028\",\"u@example.com\",\"plus\"]"))
	if id != hex.EncodeToString(qMac.Sum(nil)) {
		t.Fatalf("QuotaIdentity U+2028 mismatch: got %s", id)
	}
}

func TestRedactionAndStableID(t *testing.T) {
	redacted := RedactSensitiveText(`{"authorization":"Bearer secret123456","ok":"yes","resumeRef":{"id":"tok"}}`)
	if strings.Contains(redacted, "secret123456") || strings.Contains(redacted, `"tok"`) {
		t.Fatalf("failed to redact JSON secrets: %s", redacted)
	}
	target := RedactCustomizationTarget("https://user:pass@example.com:8443/mcp?token=abc#frag")
	if target != "https://[REDACTED]@example.com:8443/mcp" {
		t.Fatalf("unexpected redacted target: %s", target)
	}
	id := StableCustomizationID("codex", "skill", "user", "/home/.codex/skills/a", "a")
	if !IsCustomizationStableID(id) {
		t.Fatalf("invalid stable id: %s", id)
	}
}

func TestServerOrderingOvertakeAndShutdown(t *testing.T) {
	pr, pw := io.Pipe()
	var outBuf bytes.Buffer
	var outMu sync.Mutex
	safeOut := &lockedWriter{w: &outBuf, mu: &outMu}

	turnBlocked := make(chan struct{})
	turnReleased := make(chan struct{})

	done := make(chan int, 1)
	go func() {
		code := RunServer(context.Background(), ServerOptions{
			Tag:              "test-proxy",
			BarrierMethods:   map[string]bool{MethodInitialize: true},
			PipelinedMethods: map[string]bool{MethodCatalogList: true},
			OvertakeMethods:  map[string]bool{MethodInteractionRespond: true, MethodTurnInterrupt: true, MethodShutdown: true},
			LaneKey:          ExtractSessionLaneKey,
			Input:            pr,
			Output:           safeOut,
			CreateHandler: func(emit NotificationSink, _ NotificationSink) (Handler, error) {
				r := NewRouter(nil)
				r.Handle(MethodInitialize, func(_ context.Context, _ WireRequest) (any, error) {
					return InitializeResult{
						Protocol:     ProtocolNegotiated{Name: ProtocolName, Version: ProtocolV23},
						Plugin:       PluginIdentity{ID: "codex", Name: "Codex", Version: "0.4.4"},
						Process:      ProcessDescriptor{Scope: ProcessScopeShared},
						Capabilities: map[string]int{CapInteraction: 1, CapSidechat: 1},
					}, nil
				})
				r.Handle(MethodTurnStart, func(_ context.Context, req WireRequest) (any, error) {
					// Emit notification while request is still in flight; it MUST appear AFTER response.
					emit(NotifyTurnStarted, map[string]any{"sessionId": "s1", "marker": "after-response"})
					close(turnBlocked)
					<-turnReleased
					return AcceptedTurnResult{Accepted: true, TurnID: "t1"}, nil
				})
				r.Handle(MethodInteractionRespond, func(_ context.Context, _ WireRequest) (any, error) {
					close(turnReleased)
					return InteractionRespondResult{Accepted: true, InteractionID: "i1", ResponseID: "r1"}, nil
				})
				r.Handle(MethodSidechatClose, func(_ context.Context, _ WireRequest) (any, error) {
					// Contract §10.5.4: held notification MUST flush BEFORE sidechat.close response.
					emit(NotifySessionUpdated, map[string]any{"sessionId": "sc1", "marker": "before-sidechat-close-response"})
					return SidechatCloseResult{OK: true, SidechatID: "sc1", ProviderDataDeleted: false}, nil
				})
				r.Handle(MethodShutdown, func(_ context.Context, _ WireRequest) (any, error) {
					return OKResult{OK: true}, nil
				})
				return r, nil
			},
		})
		done <- code
	}()

	writeReq := func(id, method string, params any) {
		b, _ := MarshalCompactJSON(map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  method,
			"params":  params,
		})
		_, _ = pw.Write(append(b, '\n'))
	}

	writeReq("1", MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": ProtocolName, "versions": []string{ProtocolV23}},
		"host":     map[string]any{"name": "test", "version": "1.0.0"},
	})
	writeReq("2", MethodTurnStart, map[string]any{"sessionId": "s1", "streamId": "st1", "turnId": "t1", "input": []any{}, "config": map[string]any{}})
	<-turnBlocked
	// Overtake method unblocks stalled session lane.
	writeReq("3", MethodInteractionRespond, map[string]any{"sessionId": "s1", "streamId": "st1", "turnId": "t1", "responseId": "r1", "interactionId": "i1", "actionId": "allow", "values": map[string]any{}})
	// Wait briefly for responses 2 & 3 before sidechat.close.
	time.Sleep(40 * time.Millisecond)
	writeReq("4", MethodSidechatClose, map[string]any{"sidechatId": "sc1", "resumeRef": map[string]any{"id": "ref"}})
	writeReq("5", MethodShutdown, map[string]any{})
	_ = pw.Close()

	if code := <-done; code != 0 {
		t.Fatalf("expected clean exit 0, got %d", code)
	}

	outMu.Lock()
	raw := outBuf.String()
	outMu.Unlock()
	lines := strings.Split(strings.TrimSuffix(raw, "\n"), "\n")

	// Verify Response-before-Notification for turn.start ("2") and
	// Notification-before-Response for sidechat.close ("4").
	idxResp2, idxTurnNotif := -1, -1
	idxResp4, idxSidechatNotif := -1, -1
	for i, line := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil {
			t.Fatalf("bad json line %d: %v", i, err)
		}
		if m["id"] == "2" {
			idxResp2 = i
		}
		if m["method"] == NotifyTurnStarted {
			idxTurnNotif = i
		}
		if m["id"] == "4" {
			idxResp4 = i
		}
		if m["method"] == NotifySessionUpdated {
			idxSidechatNotif = i
		}
	}
	if idxResp2 < 0 || idxTurnNotif < 0 || idxResp2 >= idxTurnNotif {
		t.Fatalf("Response-before-Notification violated: resp2=%d notif=%d\n%s", idxResp2, idxTurnNotif, raw)
	}
	if idxResp4 < 0 || idxSidechatNotif < 0 || idxSidechatNotif >= idxResp4 {
		t.Fatalf("sidechat.close Notification-before-Response violated: notif=%d resp4=%d\n%s", idxSidechatNotif, idxResp4, raw)
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (lw *lockedWriter) Write(p []byte) (int, error) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	return lw.w.Write(p)
}

func TestBootstrapSelfTestAndSidechatStore(t *testing.T) {
	var selfBuf bytes.Buffer
	if !RunSelfTest([]string{"proxy", "--self-test"}, "codex", "0.4.4", &selfBuf) {
		t.Fatal("RunSelfTest did not trigger")
	}
	if !strings.Contains(selfBuf.String(), `"schemaVersion":4,"id":"codex","pluginVersion":"0.4.4","ok":true`) {
		t.Fatalf("unexpected self-test output: %s", selfBuf.String())
	}

	// Test bootstrap server.
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":"1","method":"initialize","params":{"protocol":{"name":"gian.proxy","versions":["2.2"]},"host":{"name":"h","version":"1.0"}}}`,
		`{"jsonrpc":"2.0","id":"2","method":"catalog.list","params":{}}`,
		`{"jsonrpc":"2.0","id":"3","method":"runtime.discover","params":{}}`,
		`{"jsonrpc":"2.0","id":"4","method":"runtime.install.plan","params":{"installerVersion":1,"runtimeId":"codex","version":"0.177.1","artifactSha256":"` + strings.Repeat("a", 64) + `","platform":"darwin-arm64","distribution":{"kind":"managed","format":"tar.gz","entryRelativePath":"bin/codex"}}}`,
		`{"jsonrpc":"2.0","id":"5","method":"shutdown","params":{}}`,
	}, "\n") + "\n"
	var out bytes.Buffer
	err := ServeRuntimeBootstrap(context.Background(), RuntimeBootstrapConfig{
		PluginID:      "codex",
		PluginName:    "Codex",
		PluginVersion: "0.4.4",
		ProcessScope:  ProcessScopeShared,
		Input:         strings.NewReader(in),
		Output:        &out,
		Discover: func(context.Context) (RuntimeDiscoverResult, error) {
			return RuntimeDiscoverResult{Candidates: []RuntimeCandidate{}, SetupActions: []RuntimeSetupAction{}}, nil
		},
		Probe: func(_ context.Context, path string) (RuntimeProbeResult, error) {
			return RuntimeProbeResult{RuntimeID: "codex", DisplayName: "Codex CLI", Path: path, Version: "0.177.1", ContentRoots: []RuntimeContentRoot{{Path: path, Mode: "file"}}}, nil
		},
		InstallPlan: func(_ context.Context, p RuntimeInstallPlanParams) (RuntimeInstallPlanResult, error) {
			return PlanRuntimeInstall(RuntimeInstallRecipe{
				RuntimeID: "codex", Kind: "managed", Format: "tar.gz", EntryRelativePath: "bin/codex",
			}, p)
		},
	})
	if err != nil {
		t.Fatalf("ServeRuntimeBootstrap failed: %v", err)
	}
	if !strings.Contains(out.String(), `"catalogRevision":"runtime-bootstrap"`) ||
		!strings.Contains(out.String(), `"directory":"codex/0.177.1/`+strings.Repeat("a", 64)+`"`) ||
		!strings.Contains(out.String(), `"candidates":[]`) {
		t.Fatalf("unexpected bootstrap output (missing managed candidates:[]): %s", out.String())
	}

	// Test OpaqueSidechatResumeStore.
	dir := t.TempDir()
	store, err := NewOpaqueSidechatResumeStore(dir)
	if err != nil {
		t.Fatalf("NewOpaqueSidechatResumeStore: %v", err)
	}
	tok, err := store.Seal(SidechatResumeRecord{
		SidechatID:      "sc-1",
		ParentSessionID: "s-1",
		NativeSessionID: "n-1",
		Anchor:          SidechatAnchor{Type: "empty"},
		SessionConfig:   ConfigMap{},
		CreatedAt:       nowISO(),
	})
	if err != nil || !strings.HasPrefix(tok, "v1.") {
		t.Fatalf("Seal failed: tok=%q err=%v", tok, err)
	}
	// Reload from disk to verify key persistence.
	store2, err := NewOpaqueSidechatResumeStore(dir)
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	rec, closed, err := store2.Unseal(tok)
	if err != nil || closed || rec.SidechatID != "sc-1" {
		t.Fatalf("Unseal failed: rec=%+v closed=%v err=%v", rec, closed, err)
	}
	// Non-canonical base64 (adding trailing '=') must be rejected.
	if _, _, err := store2.Unseal(tok + "="); err == nil {
		t.Fatal("expected non-canonical token rejection")
	}
	if err := store2.MarkClosed(tok, "sc-1", false); err != nil {
		t.Fatalf("MarkClosed: %v", err)
	}
	_, closed, err = store2.Unseal(tok)
	if !closed || err == nil {
		t.Fatalf("expected closed tombstone error, got closed=%v err=%v", closed, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sidechat-resume.key")); err != nil {
		t.Fatalf("expected persisted key file: %v", err)
	}
	// Fail-closed key persistence when dataDir is a regular file.
	badDir := filepath.Join(t.TempDir(), "not-a-dir")
	_ = os.WriteFile(badDir, []byte("x"), 0o600)
	if _, err := NewOpaqueSidechatResumeStore(badDir); err == nil {
		t.Fatal("expected fail-closed error when sidechat dataDir is not writable directory")
	}
}

func TestSupervisedProcessPGIDCleanup(t *testing.T) {
	// Spawn a shell that starts a background sleep child, then stop the PGID cleanly.
	sp, err := StartProcess(ProcessSpec{
		Binary: "/bin/sh",
		Args:   []string{"-c", "sleep 30 & wait"},
		Stdout: true,
		Stderr: true,
	})
	if err != nil {
		t.Fatalf("StartProcess: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	if err := sp.Stop(time.Second); err != nil {
		t.Fatalf("Stop failed: %v", err)
	}
	if groupHasMembers(sp.PID()) {
		t.Fatalf("process group %d still has surviving members", sp.PID())
	}
}

func TestPerSessionNotificationGateAndOversizedResult(t *testing.T) {
	// P1-6: slow request on session s1 must NOT hold notifications for session s2,
	// and sidechat.close on sc1 flushes sc1 before response even while s1 is held.
	var outBuf bytes.Buffer
	var outMu sync.Mutex
	safeOut := &lockedWriter{w: &outBuf, mu: &outMu}

	fw := NewFrameWriter(safeOut, 512, DefaultErrorMapper)
	gate := newNotificationGate(fw)

	gate.acquire("s1")
	gate.emit(NotifyContentDelta, TurnNotificationParams{SessionID: "s1", StreamID: "st1", Sequence: 1, TurnID: "t1", SourceTurnID: "t1", Data: "held-s1"})
	// Unrelated session s2 emits immediately despite s1 holder.
	gate.emit(NotifyContentDelta, TurnNotificationParams{SessionID: "s2", StreamID: "st2", Sequence: 1, TurnID: "t2", SourceTurnID: "t2", Data: "immediate-s2"})

	outMu.Lock()
	mid := outBuf.String()
	outMu.Unlock()
	if !strings.Contains(mid, "immediate-s2") || strings.Contains(mid, "held-s1") {
		t.Fatalf("per-session gate violated: %s", mid)
	}
	gate.release("s1")

	outMu.Lock()
	after := outBuf.String()
	outMu.Unlock()
	if !strings.Contains(after, "held-s1") {
		t.Fatalf("expected held-s1 after release: %s", after)
	}

	// P1-7: oversized RPC result emits bounded JSON-RPC error response instead of silent drop.
	var errOut bytes.Buffer
	smallWriter := NewFrameWriter(&errOut, 256, DefaultErrorMapper)
	if err := smallWriter.WriteResult("req-big", map[string]any{"blob": strings.Repeat("A", 1024)}); err != nil {
		t.Fatalf("WriteResult oversized fallback failed: %v", err)
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(strings.TrimSpace(errOut.String())), &resp); err != nil {
		t.Fatalf("invalid error fallback JSON: %v", err)
	}
	if resp["id"] != "req-big" || resp["error"] == nil {
		t.Fatalf("expected bounded error response for req-big, got %v", resp)
	}

	// P1-7: ActivityUpdated clamps >1 MiB details cleanly.
	var actEmitted map[string]any
	n := NewNotifier(func(_ string, params any) {
		raw, _ := MarshalCompactJSON(params)
		_ = json.Unmarshal(raw, &actEmitted)
	}, nil)
	n.ActivityUpdated(TurnScope{SessionID: "s1", StreamID: "st1", TurnID: "t1"}, ActivityUpdatedData{
		ActivityID:   "a1",
		Kind:         "tool",
		Title:        "big",
		Status:       "succeeded",
		Presentation: ActivityPresentation{Type: "tool", Data: map[string]any{"name": "big"}},
		Details:      map[string]any{"output": strings.Repeat("X", MaxActivityJSONBytes+1024)},
	})
	details := actEmitted["data"].(map[string]any)["details"].(map[string]any)
	if details["truncated"] != true {
		t.Fatalf("expected truncated details, got %v", details)
	}
}

func TestJSONArrayInvalidRequestBarrierPipelinedAndPipeEOF(t *testing.T) {
	// P2-1: JSON array -> INVALID_REQUEST (-32600), not PARSE_ERROR (-32700).
	_, err := ParseWireRequest(`[1, 2, 3]`)
	var werr *WireRequestError
	if !errors.As(err, &werr) || werr.Code != CodeInvalidRequest {
		t.Fatalf("expected INVALID_REQUEST (-32600) for JSON array, got %v", err)
	}

	// P2-1: barrier waits for earlier pipelined task + real os.Pipe EOF teardown.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer pr.Close()

	var outBuf bytes.Buffer
	var outMu sync.Mutex
	safeOut := &lockedWriter{w: &outBuf, mu: &outMu}

	var orderMu sync.Mutex
	var order []string
	pipeStarted := make(chan struct{})

	done := make(chan int, 1)
	go func() {
		done <- RunServer(context.Background(), ServerOptions{
			Tag:              "barrier-test",
			BarrierMethods:   map[string]bool{MethodInitialize: true},
			PipelinedMethods: map[string]bool{MethodCatalogList: true},
			Input:            pr,
			Output:           safeOut,
			CreateHandler: func(_ NotificationSink, _ NotificationSink) (Handler, error) {
				r := NewRouter(nil)
				r.Handle(MethodCatalogList, func(_ context.Context, _ WireRequest) (any, error) {
					close(pipeStarted)
					time.Sleep(60 * time.Millisecond)
					orderMu.Lock()
					order = append(order, "pipelined-done")
					orderMu.Unlock()
					return OKResult{OK: true}, nil
				})
				r.Handle(MethodInitialize, func(_ context.Context, _ WireRequest) (any, error) {
					orderMu.Lock()
					order = append(order, "barrier-start")
					orderMu.Unlock()
					return OKResult{OK: true}, nil
				})
				return r, nil
			},
		})
	}()

	_, _ = pw.WriteString(`{"jsonrpc":"2.0","id":"1","method":"catalog.list","params":{}}` + "\n")
	<-pipeStarted
	_, _ = pw.WriteString(`{"jsonrpc":"2.0","id":"2","method":"initialize","params":{}}` + "\n")
	// Close OS pipe write end to verify real POSIX pipe EOF teardown.
	_ = pw.Close()

	if code := <-done; code != 0 {
		t.Fatalf("expected clean exit 0 on pipe EOF, got %d", code)
	}
	orderMu.Lock()
	defer orderMu.Unlock()
	if len(order) != 2 || order[0] != "pipelined-done" || order[1] != "barrier-start" {
		t.Fatalf("barrier did not wait for pipelined task: %v", order)
	}
}

func TestR2_P1_5_SidechatCloseFlushWithConcurrentHolderAndAtomicSequence(t *testing.T) {
	// 1. Concurrent holder on same session key: sidechat.close MUST STILL flush its
	// held notifications BEFORE emitting the sidechat.close JSON-RPC response!
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer pr.Close()

	var outBuf bytes.Buffer
	var outMu sync.Mutex
	safeOut := &lockedWriter{w: &outBuf, mu: &outMu}

	holderStarted := make(chan struct{})
	releaseHolder := make(chan struct{})
	closeDone := make(chan struct{})

	serverDone := make(chan int, 1)
	go func() {
		serverDone <- RunServer(context.Background(), ServerOptions{
			Tag:             "r2-p1-5",
			OvertakeMethods: map[string]bool{MethodTurnInterrupt: true},
			LaneKey:         ExtractSessionLaneKey,
			Input:           pr,
			Output:          safeOut,
			CreateHandler: func(emit NotificationSink, _ NotificationSink) (Handler, error) {
				notifier := NewNotifier(emit, NewStreamSequencer())
				r := NewRouter(nil)
				r.Handle(MethodTurnInterrupt, func(_ context.Context, _ WireRequest) (any, error) {
					// Holds a second concurrent reference on key "sc-1" while sidechat.close runs!
					close(holderStarted)
					<-releaseHolder
					return OKResult{OK: true}, nil
				})
				r.Handle(MethodSidechatClose, func(_ context.Context, _ WireRequest) (any, error) {
					notifier.SessionUpdated(SessionScope{SessionID: "sc-1", StreamID: "st-1"}, SessionUpdatedData{State: "closed"})
					defer close(closeDone)
					return SidechatCloseResult{OK: true, SidechatID: "sc-1"}, nil
				})
				return r, nil
			},
		})
	}()

	// Launch concurrent overtake holder on key "sc-1".
	_, _ = pw.WriteString(`{"jsonrpc":"2.0","id":"hold-1","method":"turn.interrupt","params":{"sessionId":"sc-1","turnId":"t1"}}` + "\n")
	<-holderStarted
	// Now run sidechat.close on the SAME key "sc-1" while holder-1 is still active!
	_, _ = pw.WriteString(`{"jsonrpc":"2.0","id":"close-1","method":"sidechat.close","params":{"sidechatId":"sc-1","resumeRef":{"id":"ref"}}}` + "\n")
	<-closeDone
	// Give writer a tiny beat, then release holder and close pipe.
	time.Sleep(30 * time.Millisecond)
	close(releaseHolder)
	_ = pw.Close()
	if code := <-serverDone; code != 0 {
		t.Fatalf("expected clean exit 0, got %d", code)
	}

	outMu.Lock()
	lines := strings.Split(strings.TrimSpace(outBuf.String()), "\n")
	outMu.Unlock()
	notifIdx, respIdx := -1, -1
	for i, ln := range lines {
		if strings.Contains(ln, `"method":"session.updated"`) {
			notifIdx = i
		}
		if strings.Contains(ln, `"id":"close-1"`) {
			respIdx = i
		}
	}
	if notifIdx < 0 || respIdx < 0 || notifIdx > respIdx {
		t.Fatalf("sidechat.close MUST flush held notification BEFORE response even with concurrent holder: notifIdx=%d respIdx=%d lines=%v", notifIdx, respIdx, lines)
	}

	// 2. Concurrent emits on the same stream must produce strictly monotonic sequences on the sink.
	var seqMu sync.Mutex
	var gotSeqs []int
	n := NewNotifier(func(_ string, params any) {
		var seq int
		switch p := params.(type) {
		case SessionNotificationParams:
			seq = p.Sequence
		case TurnNotificationParams:
			seq = p.Sequence
		}
		// Small yield to maximize chance of interleaving if not locked atomically.
		time.Sleep(time.Microsecond)
		seqMu.Lock()
		gotSeqs = append(gotSeqs, seq)
		seqMu.Unlock()
	}, NewStreamSequencer())

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n.ContentDelta(TurnScope{SessionID: "s1", StreamID: "st-mono", TurnID: "t1"}, ContentDeltaData{ContentID: "c1", Kind: "text", Delta: "x"})
		}()
	}
	wg.Wait()
	for i, s := range gotSeqs {
		if s != i+1 {
			t.Fatalf("out-of-order stream sequence at index %d: got %d, want %d", i, s, i+1)
		}
	}
}
