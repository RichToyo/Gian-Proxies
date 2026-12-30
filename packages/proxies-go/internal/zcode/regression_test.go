package zcode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// P1-01: Concurrent interaction.respond with distinct responseIds must resolve
// the pending approval exactly once with zero data races.
func TestRegressionP101ConcurrentInteractionRespond(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tmp := t.TempDir()
	fakeEntry := filepath.Join(tmp, "zcode.cjs")
	if err := os.WriteFile(fakeEntry, []byte("// fake zcode\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	wsDir := t.TempDir()
	env := BuildAppServerEnvironment(os.Environ(), tmp, tmp)
	env["GO_WANT_FAKE_ZCODE"] = "1"
	env["ZCODE_FAKE_MODE"] = "interaction"

	var (
		notifMu sync.Mutex
		notifs  []map[string]any
		notifCh = make(chan map[string]any, 128)
	)
	svc := NewSharedService(SharedServiceOptions{
		RuntimeBin:         fakeEntry,
		NodeBin:            exe,
		ExtraArgs:          []string{"-test.run=^TestHelperProcess$", "--"},
		DataDir:            filepath.Join(tmp, "data"),
		CatalogWorkspace:   filepath.Join(tmp, "catalog"),
		InteractionEnabled: true,
		Env:                env,
		DisableIdleParking: true,
		Emit: func(method string, params any) {
			ev := map[string]any{"method": method, "params": params}
			notifMu.Lock()
			notifs = append(notifs, ev)
			notifMu.Unlock()
			select {
			case notifCh <- ev:
			default:
			}
		},
	})
	t.Cleanup(func() { _ = svc.Close() })

	call := func(method string, params map[string]any) (map[string]any, error) {
		rawP, _ := proxysdk.MarshalCompactJSON(params)
		var res any
		var rerr error
		_ = svc.Dispatch(context.Background(), proxysdk.WireRequest{
			ID:     "req-" + method,
			Method: method,
			Params: rawP,
		}, func(r any, e error) {
			res = r
			rerr = e
		})
		if rerr != nil {
			return nil, rerr
		}
		b, _ := proxysdk.MarshalCompactJSON(res)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return m, nil
	}

	waitNotif := func(timeout time.Duration, pred func(map[string]any) bool) bool {
		deadline := time.After(timeout)
		notifMu.Lock()
		for _, n := range notifs {
			if pred(n) {
				notifMu.Unlock()
				return true
			}
		}
		notifMu.Unlock()
		for {
			select {
			case n := <-notifCh:
				if pred(n) {
					return true
				}
			case <-deadline:
				return false
			}
		}
	}

	if _, err := call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}); err != nil {
		t.Fatalf("initialize failed: %v", err)
	}

	sRes, err := call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "zr-p101",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	})
	if err != nil {
		t.Fatalf("session.create failed: %v", err)
	}
	streamID := sRes["session"].(map[string]any)["streamId"].(string)

	if _, err := call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "zr-p101",
		"streamId":  streamID,
		"turnId":    "tr-p101",
		"input":     []map[string]any{{"type": "text", "text": "trigger approval"}},
		"config":    map[string]any{},
	}); err != nil {
		t.Fatalf("turn.start failed: %v", err)
	}

	if !waitNotif(5*time.Second, func(n map[string]any) bool {
		if n["method"] != proxysdk.NotifyInteractionRequested {
			return false
		}
		p, _ := n["params"].(map[string]any)
		d, _ := p["data"].(map[string]any)
		return d != nil && d["interactionId"] == "int:perm-1"
	}) {
		t.Fatalf("expected interaction.requested for int:perm-1")
	}

	// Fire 5 concurrent interaction.respond calls with distinct responseIds.
	const workers = 5
	var (
		wg        sync.WaitGroup
		startGate = make(chan struct{})
		okCount   atomic.Int32
		nfCount   atomic.Int32
		otherErr  atomic.Int32
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate
			rawParams, _ := proxysdk.MarshalCompactJSON(map[string]any{
				"sessionId":     "zr-p101",
				"streamId":      streamID,
				"turnId":        "tr-p101",
				"responseId":    fmt.Sprintf("resp-race-%d", idx),
				"interactionId": "int:perm-1",
				"actionId":      "allow_once",
				"values":        map[string]any{},
			})
			var gotErr error
			var gotRes any
			_ = svc.Dispatch(context.Background(), proxysdk.WireRequest{
				ID:     fmt.Sprintf("req-race-%d", idx),
				Method: proxysdk.MethodInteractionRespond,
				Params: rawParams,
			}, func(res any, err error) {
				gotRes = res
				gotErr = err
			})
			if gotErr == nil && gotRes != nil {
				okCount.Add(1)
				return
			}
			var svcErr *ServiceError
			if errors.As(gotErr, &svcErr) && svcErr.DomainCode == string(proxysdk.DomainInteractionNotFound) {
				nfCount.Add(1)
				return
			}
			otherErr.Add(1)
		}(i)
	}
	close(startGate)
	wg.Wait()

	if okCount.Load() != 1 || nfCount.Load() != workers-1 || otherErr.Load() != 0 {
		t.Fatalf("expected exactly 1 success and %d INTERACTION_NOT_FOUND, got ok=%d nf=%d other=%d",
			workers-1, okCount.Load(), nfCount.Load(), otherErr.Load())
	}

	// Wait for the follow-up user input request and answer it so the turn finishes cleanly.
	if !waitNotif(5*time.Second, func(n map[string]any) bool {
		if n["method"] != proxysdk.NotifyInteractionRequested {
			return false
		}
		p, _ := n["params"].(map[string]any)
		d, _ := p["data"].(map[string]any)
		return d != nil && d["interactionId"] == "int:ask-1"
	}) {
		t.Fatalf("expected follow-up interaction.requested for int:ask-1")
	}
	if _, err := call(proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": "zr-p101", "streamId": streamID, "turnId": "tr-p101",
		"responseId": "r-ask-final", "interactionId": "int:ask-1", "actionId": "accept",
		"values": map[string]any{"q0": "fast"},
	}); err != nil {
		t.Fatalf("user input respond failed: %v", err)
	}
	if !waitNotif(5*time.Second, func(n map[string]any) bool {
		return n["method"] == proxysdk.NotifyTurnCompleted
	}) {
		t.Fatalf("expected turn.completed")
	}

	// Verify exactly one interaction.resolved for int:perm-1 was emitted.
	resolvedPerm := 0
	notifMu.Lock()
	for _, n := range notifs {
		if n["method"] != proxysdk.NotifyInteractionResolved {
			continue
		}
		p, _ := n["params"].(map[string]any)
		d, _ := p["data"].(map[string]any)
		if d != nil && d["interactionId"] == "int:perm-1" {
			resolvedPerm++
		}
	}
	notifMu.Unlock()
	if resolvedPerm != 1 {
		t.Fatalf("expected exactly 1 interaction.resolved for int:perm-1, got %d", resolvedPerm)
	}
}

func dumpConformanceFixture(name string, payload any) {
	dir := os.Getenv("GIAN_CONFORMANCE_DUMP")
	if dir == "" {
		return
	}
	raw, err := proxysdk.MarshalCompactJSON(payload)
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, name+".json"), raw, 0o600)
}

// P1-02: Managed runtime.install.plan must serialize `"candidates":[]` as a JSON array.
func TestRegressionP102ManagedInstallPlanCandidates(t *testing.T) {
	plan, err := PlanInstall(context.Background(), proxysdk.RuntimeInstallPlanParams{
		InstallerVersion: 1,
		RuntimeID:        RuntimeID,
		Version:          CertifiedSource.CLIVersion,
		ArtifactSHA256:   strings.Repeat("a", 64),
		Platform:         CertifiedSource.Platform,
		Distribution: proxysdk.RuntimeDistribution{
			Kind:              "managed",
			Format:            "tar.gz",
			EntryRelativePath: CertifiedSource.EntryRelativePath,
		},
	})
	if err != nil {
		t.Fatalf("PlanInstall failed: %v", err)
	}
	dumpConformanceFixture("zcode_install_plan", plan)
	raw, err := proxysdk.MarshalCompactJSON(plan)
	if err != nil {
		t.Fatalf("marshal failed: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}
	op, _ := decoded["operation"].(map[string]any)
	cands, exists := op["candidates"]
	if !exists {
		t.Fatalf("managed operation.candidates must be present as [], got %s", string(raw))
	}
	arr, ok := cands.([]any)
	if !ok || len(arr) != 0 {
		t.Fatalf("expected empty JSON array for candidates, got %#v (%s)", cands, string(raw))
	}
}

// P1-03: Attach with existing history emits ZERO unsolicited live turn notifications
// (Host loads history via session.replay which passes ReplayPageValidator) and
// a subsequent live turn passes HostProtocolValidator cleanly.
func TestRegressionP103ReplayAndHistoryAttachEnvelopes(t *testing.T) {
	h := startZcodeServer(t, "normal", 0, 0)
	wsDir := t.TempDir()

	initRes, errObj := h.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	if errObj != nil {
		t.Fatalf("initialize failed: %#v", errObj)
	}

	// Attach existing native session with history="replay": must NOT emit unsolicited
	// live turn.started / input.recorded notifications on the live stream.
	sRes, errObj := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "zr-attach-hist",
		"workspace":     map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":        map[string]any{},
		"nativeSession": map[string]any{"id": "sess_existing_1", "history": "replay"},
	})
	if errObj != nil {
		t.Fatalf("session.create with history=replay failed: %#v", errObj)
	}
	streamID := sRes["session"].(map[string]any)["streamId"].(string)

	// Call session.replay and verify every event carries replayStreamId (never streamId/turnId).
	repRes, errObj := h.call(proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": "zr-attach-hist",
		"streamId":  streamID,
		"limit":     50,
	})
	if errObj != nil {
		t.Fatalf("session.replay failed: %#v", errObj)
	}
	dumpConformanceFixture("zcode_replay_page", repRes)
	repStreamID, _ := repRes["replayStreamId"].(string)
	if repStreamID == "" {
		t.Fatalf("expected non-empty replayStreamId")
	}
	events, _ := repRes["events"].([]any)
	if len(events) == 0 {
		t.Fatalf("expected non-empty replay events")
	}
	for i, rawEv := range events {
		ev, _ := rawEv.(map[string]any)
		if ev["replayStreamId"] != repStreamID {
			t.Fatalf("replay event[%d] expected replayStreamId=%q, got %#v", i, repStreamID, ev)
		}
		if _, hasStream := ev["streamId"]; hasStream {
			t.Fatalf("replay event[%d] must NOT carry streamId: %#v", i, ev)
		}
		if _, hasTurnID := ev["turnId"]; hasTurnID {
			t.Fatalf("replay event[%d] must NOT carry turnId: %#v", i, ev)
		}
		if int(ev["sequence"].(float64)) != i+1 {
			t.Fatalf("replay event[%d] expected contiguous sequence %d, got %v", i, i+1, ev["sequence"])
		}
	}

	// Confirm zero unsolicited live notifications arrived prior to turn.start.
	h.mu.Lock()
	preTurnNotifs := append([]map[string]any(nil), h.notifs...)
	h.mu.Unlock()
	if len(preTurnNotifs) != 0 {
		t.Fatalf("expected 0 unsolicited live notifications on attach-with-history, got %d: %#v", len(preTurnNotifs), preTurnNotifs)
	}

	// Now start a new live turn on the attached session and verify clean completion.
	turnRes, errObj := h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "zr-attach-hist",
		"streamId":  streamID,
		"turnId":    "live-turn-after-attach",
		"input":     []map[string]any{{"type": "text", "text": "hello after attach"}},
		"config":    map[string]any{},
	})
	if errObj != nil {
		t.Fatalf("turn.start after attach failed: %#v", errObj)
	}
	if got := h.readNotifUntil(func(n map[string]any) bool {
		return n["method"] == proxysdk.NotifyTurnCompleted
	}, 5*time.Second); got == nil {
		t.Fatalf("expected turn.completed for live turn after attach")
	}

	h.mu.Lock()
	liveNotifs := append([]map[string]any(nil), h.notifs...)
	h.mu.Unlock()
	dumpConformanceFixture("zcode_attach_then_live_turn", map[string]any{
		"cwd":           wsDir,
		"initResult":    initRes,
		"createResult":  sRes,
		"replayResult":  repRes,
		"turnResult":    turnRes,
		"notifications": liveNotifs,
	})
}

// P1-05: Turn-anchored session.fork must preserve requested Gian turnId separately from sourceTurnId.
func TestRegressionP105TurnAnchoredForkOriginTurnID(t *testing.T) {
	h := startZcodeServer(t, "normal", 0, 0)
	wsDir := t.TempDir()

	initRes, errObj := h.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	if errObj != nil {
		t.Fatalf("initialize failed: %#v", errObj)
	}
	sRes, errObj := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "zr-fork-src",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	})
	if errObj != nil {
		t.Fatalf("session.create failed: %#v", errObj)
	}
	streamID := sRes["session"].(map[string]any)["streamId"].(string)

	forkRes, errObj := h.call(proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "zr-fork-src",
		"sourceStreamId":  streamID,
		"sessionId":       "zr-fork-child",
		"anchor": map[string]any{
			"type":         "turn",
			"turnId":       "gian-turn-1",
			"sourceTurnId": "nturn-1",
		},
	})
	if errObj != nil {
		t.Fatalf("session.fork failed: %#v", errObj)
	}
	dumpConformanceFixture("zcode_turn_fork", map[string]any{
		"initResult":    initRes,
		"sourceSession": sRes["session"],
		"result":        forkRes,
	})
	origin, _ := forkRes["origin"].(map[string]any)
	if origin["turnId"] != "gian-turn-1" {
		t.Fatalf("expected origin.turnId=gian-turn-1, got %#v", origin)
	}
	if origin["sourceTurnId"] != "nturn-1" {
		t.Fatalf("expected origin.sourceTurnId=nturn-1, got %#v", origin)
	}
}

// P1-06: session.fork must enforce global target child sessionId conflict checks
// across different workspaces before mutating native state.
func TestRegressionP106GlobalForkConflictAcrossWorkspaces(t *testing.T) {
	h := startZcodeServer(t, "normal", 0, 0)
	wsA := t.TempDir()
	wsB := t.TempDir()

	_, _ = h.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	resA, errObj := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "sess_ws_a",
		"workspace": map[string]any{"cwd": wsA, "roots": []string{wsA}},
		"config":    map[string]any{},
	})
	if errObj != nil {
		t.Fatalf("create wsA failed: %#v", errObj)
	}
	streamA := resA["session"].(map[string]any)["streamId"].(string)

	resB, errObj := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "sess_ws_b",
		"workspace": map[string]any{"cwd": wsB, "roots": []string{wsB}},
		"config":    map[string]any{},
	})
	if errObj != nil {
		t.Fatalf("create wsB failed: %#v", errObj)
	}
	nativeB := resB["session"].(map[string]any)["nativeSession"].(map[string]any)["id"].(string)

	// Attempt to fork from wsA into sess_ws_b (already owned in wsB).
	_, conflictErr := h.call(proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "sess_ws_a",
		"sourceStreamId":  streamA,
		"sessionId":       "sess_ws_b",
		"anchor":          map[string]any{"type": "head"},
	})
	if conflictErr == nil || conflictErr["data"].(map[string]any)["domainCode"] != string(proxysdk.DomainConflict) {
		t.Fatalf("expected CONFLICT for cross-workspace fork target reuse, got %#v", conflictErr)
	}

	// Verify sess_ws_b still belongs to wsB with its original nativeSession id.
	getB, errObj := h.call(proxysdk.MethodSessionGet, map[string]any{"sessionId": "sess_ws_b"})
	if errObj != nil {
		t.Fatalf("session.get sess_ws_b failed after rejected fork: %#v", errObj)
	}
	gotNativeB := getB["session"].(map[string]any)["nativeSession"].(map[string]any)["id"].(string)
	if gotNativeB != nativeB {
		t.Fatalf("sess_ws_b was overwritten! want %s got %s", nativeB, gotNativeB)
	}
}

// P1-07: Unexpected leader exit must reap surviving process-group descendants (-pgid).
func TestRegressionP107UnexpectedLeaderExitReapsDescendants(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX PGID reaping test")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	var (
		pidMu         sync.Mutex
		grandchildPID int
		exitCh        = make(chan struct{}, 1)
	)
	env := BuildAppServerEnvironment(os.Environ(), t.TempDir(), os.TempDir())
	env["GO_WANT_FAKE_ZCODE"] = "1"
	env["ZCODE_FAKE_MODE"] = "unexpected_exit_with_grandchild"

	tr := NewZCodeTransport(TransportOptions{
		RuntimeBin: exe,
		ExtraArgs:  []string{"-test.run=TestHelperProcess", "--"},
		CWD:        t.TempDir(),
		Env:        env,
		OnStderr: func(line string) {
			if idx := strings.Index(line, "GRANDCHILD_PID:"); idx >= 0 {
				raw := strings.TrimSpace(line[idx+len("GRANDCHILD_PID:"):])
				if p, perr := strconv.Atoi(raw); perr == nil && p > 0 {
					pidMu.Lock()
					grandchildPID = p
					pidMu.Unlock()
				}
			}
		},
		OnExit: func(_ *int, _ *string) {
			select {
			case exitCh <- struct{}{}:
			default:
			}
		},
	})
	if err := tr.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = tr.Stop() }()

	select {
	case <-exitCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for OnExit (grandchild likely held pipes open and was not reaped)")
	}

	pidMu.Lock()
	gcpid := grandchildPID
	pidMu.Unlock()
	if gcpid <= 0 {
		t.Fatalf("did not capture grandchild PID from stderr (tail=%q)", tr.StderrTail())
	}

	// Verify the grandchild process was reaped (ESRCH).
	deadline := time.Now().Add(2 * time.Second)
	for {
		err := syscall.Kill(gcpid, 0)
		if errors.Is(err, syscall.ESRCH) {
			break
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(gcpid, syscall.SIGKILL)
			t.Fatalf("grandchild pid %d survived unexpected leader exit (kill err=%v)", gcpid, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// P1-08: Eliminate lock inversion between adapter.mu and SessionProjector.mu.
func TestRegressionP108NoLockInversionProjectorAndAdapter(t *testing.T) {
	tr := NewZCodeTransport(TransportOptions{RuntimeBin: "/bin/false", CWD: t.TempDir()})
	adapter := NewZcodeAdapter(tr, AdapterOptions{InteractionEnabled: true})
	rec, err := adapter.registry.BeginAttach("s-lock", "nat-lock", "rk")
	if err != nil {
		t.Fatalf("BeginAttach failed: %v", err)
	}
	proj := NewSessionProjector(ProjectorServices{
		GianSessionID:   rec.SessionID,
		NativeSessionID: rec.NativeSessionID,
		NextSequence:    func() int { return adapter.nextSequence(rec.SessionID) },
		Emit:            func(OuterNotification) {},
		OnTerminal:      func(TerminalOutcome) {},
	})
	proj.SetStreamID(rec.StreamID)
	proj.BindTurn("t-lock", "nt-lock")

	adapter.mu.Lock()
	adapter.projectors[rec.NativeSessionID] = proj
	adapter.mu.Unlock()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			adapter.HandleInnerNotification(InnerNotification{
				Method: "session/event",
				Params: map[string]any{
					"sessionId": rec.NativeSessionID,
					"seq":       i + 1,
					"eventId":   fmt.Sprintf("ev-%d", i),
					"payload": map[string]any{
						"kind":               "text_delta",
						"assistantMessageId": "m1",
						"delta":              "x",
					},
				},
			})
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 200; i++ {
			_ = adapter.deferInteraction(&PendingInteractionEntry{
				InteractionID: fmt.Sprintf("int-%d", i),
				Respond:       func(string, map[string]any) (map[string]any, error) { return map[string]any{}, nil },
			}, rec.NativeSessionID, proj, fmt.Sprintf("srv-%d", i))
		}
	}()

	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("deadlock detected between adapter.mu and SessionProjector.mu")
	}
	_, _ = adapter.shutdown()
}

// P1-09: Pre-cancelled writes never write, and timed-out writes invalidate ambiguous generations.
func TestRegressionP109CancelledWriteNeverExecutesLate(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	env := BuildAppServerEnvironment(os.Environ(), t.TempDir(), os.TempDir())
	env["GO_WANT_FAKE_ZCODE"] = "1"
	env["ZCODE_FAKE_MODE"] = "wedged_stdin"

	tr := NewZCodeTransport(TransportOptions{
		RuntimeBin: exe,
		ExtraArgs:  []string{"-test.run=TestHelperProcess", "--"},
		CWD:        t.TempDir(),
		Env:        env,
	})
	if err := tr.Start(); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = tr.Stop() }()

	// Pre-cancelled context must fail immediately without touching stdin.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := tr.writeEnvelopeCtx(cancelledCtx, map[string]any{"id": "c1", "method": "session/list", "params": map[string]any{}}, time.Second); err == nil {
		t.Fatalf("expected error for pre-cancelled context write")
	}

	// Trigger wedged_stdin after liveness probe.
	if _, err := tr.Request(context.Background(), "session/list", map[string]any{"limit": 1}, 2*time.Second); err != nil {
		t.Fatalf("initial session/list failed: %v", err)
	}
	time.Sleep(50 * time.Millisecond)

	// Fill the OS pipe buffer with a large frame so stdin.Write blocks, then let it time out.
	bigPayload := strings.Repeat("A", 512*1024)
	werr := tr.writeEnvelopeCtx(context.Background(), map[string]any{
		"id":     "wedged-1",
		"method": "v4/command",
		"params": map[string]any{"text": bigPayload},
	}, 150*time.Millisecond)
	if werr == nil {
		t.Fatalf("expected timeout on wedged stdin write")
	}
	// Once stdin write timed out mid-write, the generation must be invalidated so
	// subsequent writes cannot enqueue onto the ambiguous pipe.
	deadline := time.Now().Add(2 * time.Second)
	for !tr.IsExited() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !tr.IsExited() {
		t.Fatalf("expected ambiguous transport generation to be invalidated after blocked stdin timeout")
	}
}

// P1-12: Notification holds must remain active throughout FIFO drain so concurrent
// notifications arriving mid-flush cannot overtake earlier buffered notifications.
func TestRegressionP112NotificationHoldFlushSerialization(t *testing.T) {
	svc := NewSharedService(SharedServiceOptions{DisableIdleParking: true})
	var (
		mu             sync.Mutex
		order          []string
		firstFlushedCh = make(chan struct{})
		unblockFirstCh = make(chan struct{})
		injectedOnce   sync.Once
	)
	svc.SetEmitSink(func(_ string, params any) {
		pm, _ := params.(map[string]any)
		tag, _ := pm["tag"].(string)
		if tag == "n1" {
			injectedOnce.Do(func() {
				close(firstFlushedCh)
				<-unblockFirstCh
			})
		}
		mu.Lock()
		order = append(order, tag)
		mu.Unlock()
	})

	// Acquire hold for session:s1 and buffer n1, n2.
	svc.holdMu.Lock()
	svc.holds["session:s1"] = &notificationHold{depth: 1}
	svc.holdMu.Unlock()

	svc.routeNotification(OuterNotification{Method: proxysdk.NotifyContentDelta, Params: map[string]any{"sessionId": "s1", "tag": "n1"}})
	svc.routeNotification(OuterNotification{Method: proxysdk.NotifyContentDelta, Params: map[string]any{"sessionId": "s1", "tag": "n2"}})

	releaseDone := make(chan struct{})
	go func() {
		svc.releaseHoldKeys([]string{"session:s1"})
		close(releaseDone)
	}()

	// Wait until n1 is mid-flush, then concurrently emit n3.
	<-firstFlushedCh
	svc.routeNotification(OuterNotification{Method: proxysdk.NotifyContentDelta, Params: map[string]any{"sessionId": "s1", "tag": "n3"}})
	close(unblockFirstCh)
	<-releaseDone

	mu.Lock()
	got := append([]string(nil), order...)
	mu.Unlock()
	if strings.Join(got, ",") != "n1,n2,n3" {
		t.Fatalf("expected strict FIFO n1,n2,n3 without overtaking, got %v", got)
	}
}

// P2-01: gian.translation=true must be rejected unconditionally (even without nativeSession/hostServices).
func TestRegressionP201TranslationRejectedUnconditionally(t *testing.T) {
	h := startZcodeServer(t, "normal", 0, 0)
	wsDir := t.TempDir()

	_, _ = h.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})

	// extensions gian.translation=true with NO nativeSession and NO hostServices.
	_, errExt := h.callRaw(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "zr-tr-ext",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	}, map[string]any{"gian": map[string]any{"translation": true}})
	if errExt == nil || errExt["data"].(map[string]any)["domainCode"] != string(proxysdk.DomainConfigValueInvalid) {
		t.Fatalf("expected CONFIG_VALUE_INVALID for extensions gian.translation=true, got %#v", errExt)
	}

	// config gian.translation=true returns CONFIG_BINDING_INVALID (matching TS zcode-proxy).
	_, errCfg := h.callRaw(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "zr-tr-cfg",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{"gian.translation": true},
	}, nil)
	if errCfg == nil || errCfg["data"].(map[string]any)["domainCode"] != string(proxysdk.DomainConfigBindingInvalid) {
		t.Fatalf("expected CONFIG_BINDING_INVALID for config gian.translation=true, got %#v", errCfg)
	}
}

// P2-04: Ownership persistence uses exclusive temp files, enforces 0600 permissions,
// propagates write errors with rollback, and recovers cleanly from corrupt files.
func TestRegressionP204OwnershipPersistenceAtomic0600AndRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file mode check")
	}

	// 1. Atomic write with exact 0600 permissions and no leftover .tmp files.
	dir := t.TempDir()
	reg := NewSessionRegistry(dir)
	if _, err := reg.BeginAttach("s1", "nat-1", "rk-1"); err != nil {
		t.Fatalf("BeginAttach failed: %v", err)
	}
	fp := filepath.Join(dir, "zcode-ownership.json")
	info, err := os.Stat(fp)
	if err != nil {
		t.Fatalf("stat ownership file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions, got %o", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Fatalf("unexpected leftover temp file %s", e.Name())
		}
	}

	// 2. Corrupt file fails closed (never overwrites corrupt disk blindly) and recovers once removed.
	if err := os.WriteFile(fp, []byte("{corrupt json"), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	recovered := NewSessionRegistry(dir)
	if recovered.LastLoadError() == nil {
		t.Fatalf("expected LastLoadError to record corrupt file parse error")
	}
	if len(recovered.Records()) != 0 {
		t.Fatalf("expected empty in-memory registry on corrupt file load failure")
	}
	if _, err := recovered.BeginAttach("s2", "nat-2", "rk-2"); err == nil {
		t.Fatalf("expected failed-load registry to fail closed while corrupt file remains on disk")
	}
	if rawStill, err := os.ReadFile(fp); err != nil || string(rawStill) != "{corrupt json" {
		t.Fatalf("corrupt file should remain untouched on fail-closed write refusal, got %q err=%v", string(rawStill), err)
	}
	if err := os.Remove(fp); err != nil {
		t.Fatalf("remove corrupt file: %v", err)
	}
	if _, err := recovered.BeginAttach("s2", "nat-2", "rk-2"); err != nil {
		t.Fatalf("recovered registry should reconcile and succeed once corrupt file is removed: %v", err)
	}

	// 3. Unwritable directory (file blocking dataDir path) propagates error and rolls back state.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatalf("write blocker: %v", err)
	}
	badReg := NewSessionRegistry(filepath.Join(blocker, "nested"))
	var notified atomic.Bool
	badReg.SetPersistErrorHandler(func(err error) {
		if err != nil {
			notified.Store(true)
		}
	})
	if _, err := badReg.BeginAttach("s-fail", "nat-fail", "rk-fail"); err == nil {
		t.Fatalf("expected BeginAttach to propagate persistence failure")
	}
	if badReg.LastPersistError() == nil || !notified.Load() {
		t.Fatalf("expected LastPersistError and callback to record persistence failure")
	}
	if badReg.Get("s-fail") != nil || badReg.ByNativeSession("nat-fail") != nil {
		t.Fatalf("expected failed BeginAttach to roll back in-memory registry state")
	}
}

// P1-01a: An identical concurrent retry of a failing interaction.respond must NOT
// return accepted:true, and failed attempts must never be cached as committed.
func TestRegressionP101aConcurrentInvalidInteractionRetryNotAccepted(t *testing.T) {
	tr := NewZCodeTransport(TransportOptions{RuntimeBin: "/bin/false", CWD: t.TempDir()})
	adapter := NewZcodeAdapter(tr, AdapterOptions{InteractionEnabled: true})
	rec, err := adapter.registry.BeginAttach("s-retry", "nat-retry", "rk")
	if err != nil {
		t.Fatalf("BeginAttach: %v", err)
	}
	adapter.registry.MarkRunning(rec, "t-retry", "nt-retry")

	enteredValidate := make(chan struct{}, 1)
	releaseValidate := make(chan struct{})
	key := pendingInteractionKey(rec.SessionID, rec.StreamID, "int:perm-1")
	adapter.mu.Lock()
	adapter.pendingInteractions[key] = &pendingInteraction{
		gianSessionID:   rec.SessionID,
		gianStreamID:    rec.StreamID,
		gianTurnID:      "t-retry",
		serverRequestID: "srv-1",
		respond: func(actionID string, _ map[string]any) (map[string]any, error) {
			if actionID == "invalid_action" {
				select {
				case enteredValidate <- struct{}{}:
				default:
				}
				<-releaseValidate
				return nil, &InteractionActionError{Message: "unknown action invalid_action"}
			}
			return map[string]any{"decision": "allow_once"}, nil
		},
	}
	adapter.mu.Unlock()

	params := map[string]any{
		"sessionId":     rec.SessionID,
		"streamId":      rec.StreamID,
		"turnId":        "t-retry",
		"responseId":    "resp-same-id",
		"interactionId": "int:perm-1",
		"actionId":      "invalid_action",
		"values":        map[string]any{},
	}

	var (
		res1, res2 any
		err1, err2 error
		wg         sync.WaitGroup
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		res1, err1 = adapter.interactionRespond(params)
	}()

	// Wait until the first attempt is in-flight inside validation, then send identical concurrent retry.
	<-enteredValidate
	go func() {
		defer wg.Done()
		res2, err2 = adapter.interactionRespond(params)
	}()
	time.Sleep(25 * time.Millisecond)
	close(releaseValidate)
	wg.Wait()

	var svc1, svc2 *ServiceError
	if res1 != nil || !errors.As(err1, &svc1) || svc1.DomainCode != string(proxysdk.DomainInteractionActionNotFound) {
		t.Fatalf("expected original attempt to fail INTERACTION_ACTION_NOT_FOUND, got res=%#v err=%v", res1, err1)
	}
	if res2 != nil || !errors.As(err2, &svc2) || svc2.DomainCode != string(proxysdk.DomainInteractionActionNotFound) {
		t.Fatalf("expected concurrent retry to fail INTERACTION_ACTION_NOT_FOUND (never accepted:true), got res=%#v err=%v", res2, err2)
	}

	// Verify the failed attempt was NOT committed to the ledger: a subsequent retry
	// with a corrected action must not hit CONFLICT.
	adapter.mu.Lock()
	pend := adapter.pendingInteractions[key]
	adapter.mu.Unlock()
	if pend == nil || pend.resolved || pend.inFlight {
		t.Fatalf("expected pending interaction to remain cleanly retryable after failed validation")
	}
	status, _, berr := adapter.responses.Begin(rec.SessionID+"\x00"+rec.StreamID+"\x00resp-same-id", "different-fp-after-abort")
	if berr != nil || status != "new" {
		t.Fatalf("failed attempt should not remain committed in ledger, got status=%q err=%v", status, berr)
	}
	adapter.responses.Abort(rec.SessionID+"\x00"+rec.StreamID+"\x00resp-same-id", errors.New("cleanup"))
}

// P1-01b: Two concurrent sessions sharing one workspace/adapter both receiving
// identical interactionId `int:perm-1` must not overwrite each other; 2/2 turns complete.
func TestRegressionP101bConcurrentSessionsIdenticalInteractionID(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tmp := t.TempDir()
	fakeEntry := filepath.Join(tmp, "zcode.cjs")
	if err := os.WriteFile(fakeEntry, []byte("// fake zcode\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	sharedWS := t.TempDir()
	env := BuildAppServerEnvironment(os.Environ(), tmp, tmp)
	env["GO_WANT_FAKE_ZCODE"] = "1"
	env["ZCODE_FAKE_MODE"] = "interaction"

	var (
		notifMu sync.Mutex
		notifs  []map[string]any
		notifCh = make(chan map[string]any, 256)
	)
	svc := NewSharedService(SharedServiceOptions{
		RuntimeBin:         fakeEntry,
		NodeBin:            exe,
		ExtraArgs:          []string{"-test.run=^TestHelperProcess$", "--"},
		DataDir:            filepath.Join(tmp, "data"),
		CatalogWorkspace:   filepath.Join(tmp, "catalog"),
		InteractionEnabled: true,
		Env:                env,
		DisableIdleParking: true,
		Emit: func(method string, params any) {
			ev := map[string]any{"method": method, "params": params}
			notifMu.Lock()
			notifs = append(notifs, ev)
			notifMu.Unlock()
			select {
			case notifCh <- ev:
			default:
			}
		},
	})
	t.Cleanup(func() { _ = svc.Close() })

	call := func(method string, params map[string]any) (map[string]any, error) {
		rawP, _ := proxysdk.MarshalCompactJSON(params)
		var res any
		var rerr error
		_ = svc.Dispatch(context.Background(), proxysdk.WireRequest{
			ID:     "req-" + method + "-" + RandomID(),
			Method: method,
			Params: rawP,
		}, func(r any, e error) {
			res = r
			rerr = e
		})
		if rerr != nil {
			return nil, rerr
		}
		b, _ := proxysdk.MarshalCompactJSON(res)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return m, nil
	}

	waitForSessionNotif := func(sid, method, interactionID string, timeout time.Duration) bool {
		match := func(n map[string]any) bool {
			if n["method"] != method {
				return false
			}
			p, _ := n["params"].(map[string]any)
			if p["sessionId"] != sid {
				return false
			}
			if interactionID == "" {
				return true
			}
			d, _ := p["data"].(map[string]any)
			return d != nil && d["interactionId"] == interactionID
		}
		deadline := time.After(timeout)
		notifMu.Lock()
		for _, n := range notifs {
			if match(n) {
				notifMu.Unlock()
				return true
			}
		}
		notifMu.Unlock()
		for {
			select {
			case n := <-notifCh:
				if match(n) {
					return true
				}
			case <-deadline:
				return false
			}
		}
	}

	if _, err := call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	// Create TWO sessions in the SAME workspace so they share ONE ZcodeAdapter.
	sA, err := call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "sess-conc-A", "workspace": map[string]any{"cwd": sharedWS, "roots": []string{sharedWS}}, "config": map[string]any{},
	})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	streamA := sA["session"].(map[string]any)["streamId"].(string)

	sB, err := call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "sess-conc-B", "workspace": map[string]any{"cwd": sharedWS, "roots": []string{sharedWS}}, "config": map[string]any{},
	})
	if err != nil {
		t.Fatalf("create B: %v", err)
	}
	streamB := sB["session"].(map[string]any)["streamId"].(string)

	// Start turns concurrently on both sessions; both will emit int:perm-1 simultaneously.
	if _, err := call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sess-conc-A", "streamId": streamA, "turnId": "tA-1",
		"input": []map[string]any{{"type": "text", "text": "go A"}}, "config": map[string]any{},
	}); err != nil {
		t.Fatalf("turn.start A: %v", err)
	}
	if _, err := call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sess-conc-B", "streamId": streamB, "turnId": "tB-1",
		"input": []map[string]any{{"type": "text", "text": "go B"}}, "config": map[string]any{},
	}); err != nil {
		t.Fatalf("turn.start B: %v", err)
	}

	// Wait until BOTH sessions have pending int:perm-1 simultaneously (reproducing collision).
	if !waitForSessionNotif("sess-conc-A", proxysdk.NotifyInteractionRequested, "int:perm-1", 5*time.Second) {
		t.Fatalf("missing int:perm-1 for sess-conc-A")
	}
	if !waitForSessionNotif("sess-conc-B", proxysdk.NotifyInteractionRequested, "int:perm-1", 5*time.Second) {
		t.Fatalf("missing int:perm-1 for sess-conc-B")
	}

	// Resolve BOTH approvals concurrently; neither may get INTERACTION_NOT_FOUND.
	var wg sync.WaitGroup
	var errA, errB error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errA = call(proxysdk.MethodInteractionRespond, map[string]any{
			"sessionId": "sess-conc-A", "streamId": streamA, "turnId": "tA-1",
			"responseId": "r-perm-A", "interactionId": "int:perm-1", "actionId": "allow_once", "values": map[string]any{},
		})
	}()
	go func() {
		defer wg.Done()
		_, errB = call(proxysdk.MethodInteractionRespond, map[string]any{
			"sessionId": "sess-conc-B", "streamId": streamB, "turnId": "tB-1",
			"responseId": "r-perm-B", "interactionId": "int:perm-1", "actionId": "allow_once", "values": map[string]any{},
		})
	}()
	wg.Wait()
	if errA != nil || errB != nil {
		t.Fatalf("concurrent identical interactionId resolution failed: errA=%v errB=%v", errA, errB)
	}

	// Resolve follow-up int:ask-1 on both sessions and confirm 2/2 turns complete.
	if !waitForSessionNotif("sess-conc-A", proxysdk.NotifyInteractionRequested, "int:ask-1", 5*time.Second) ||
		!waitForSessionNotif("sess-conc-B", proxysdk.NotifyInteractionRequested, "int:ask-1", 5*time.Second) {
		t.Fatalf("missing int:ask-1 for concurrent sessions")
	}
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errA = call(proxysdk.MethodInteractionRespond, map[string]any{
			"sessionId": "sess-conc-A", "streamId": streamA, "turnId": "tA-1",
			"responseId": "r-ask-A", "interactionId": "int:ask-1", "actionId": "accept", "values": map[string]any{"q0": "fast"},
		})
	}()
	go func() {
		defer wg.Done()
		_, errB = call(proxysdk.MethodInteractionRespond, map[string]any{
			"sessionId": "sess-conc-B", "streamId": streamB, "turnId": "tB-1",
			"responseId": "r-ask-B", "interactionId": "int:ask-1", "actionId": "accept", "values": map[string]any{"q0": "fast"},
		})
	}()
	wg.Wait()
	if errA != nil || errB != nil {
		t.Fatalf("concurrent ask-1 resolution failed: errA=%v errB=%v", errA, errB)
	}

	if !waitForSessionNotif("sess-conc-A", proxysdk.NotifyTurnCompleted, "", 5*time.Second) ||
		!waitForSessionNotif("sess-conc-B", proxysdk.NotifyTurnCompleted, "", 5*time.Second) {
		t.Fatalf("expected 2/2 concurrent turns to complete cleanly")
	}
}

// P2-04: Failed detach rollback must preserve exact original record insertion order [a, b].
func TestRegressionP204DetachRollbackPreservesExactOrder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX directory permission check")
	}
	dir := t.TempDir()
	reg := NewSessionRegistry(dir)
	recA, err := reg.BeginAttach("a", "nat-a", "rk")
	if err != nil {
		t.Fatalf("attach a: %v", err)
	}
	reg.MarkOwned(recA)
	recB, err := reg.BeginAttach("b", "nat-b", "rk")
	if err != nil {
		t.Fatalf("attach b: %v", err)
	}
	reg.MarkOwned(recB)

	// Make directory read-only so Detach("a") fails on exclusive temp file creation.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatalf("chmod 0500: %v", err)
	}
	defer func() { _ = os.Chmod(dir, 0o700) }()

	if _, err := reg.Detach("a", recA.StreamID); err == nil {
		t.Fatalf("expected Detach('a') to fail persistence in read-only dir")
	}
	recs := reg.Records()
	if len(recs) != 2 || recs[0].SessionID != "a" || recs[1].SessionID != "b" {
		ids := make([]string, len(recs))
		for i, r := range recs {
			ids[i] = r.SessionID
		}
		t.Fatalf("expected detach rollback to preserve exact order [a b], got %v", ids)
	}
}

func countOpenFDs(t *testing.T) int {
	t.Helper()
	var lastErr error
	for _, fdDir := range []string{"/dev/fd", "/proc/self/fd"} {
		dir, err := os.Open(fdDir)
		if err != nil {
			lastErr = err
			continue
		}
		names, readErr := dir.Readdirnames(-1)
		_ = dir.Close()
		if readErr == nil {
			// Exclude the directory FD opened by this helper.
			if len(names) > 0 {
				return len(names) - 1
			}
			return 0
		}
		lastErr = readErr
	}
	t.Skipf("unable to enumerate open FDs via /dev/fd or /proc/self/fd: %v", lastErr)
	return 0
}

// P2-05: Repeated ZCode transport create/close cycles with GC disabled must not leak pipe FDs.
func TestRegressionP205TransportCloseNoFDLeak(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX FD count test")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tmp := t.TempDir()
	env := BuildAppServerEnvironment(os.Environ(), tmp, tmp)
	env["GO_WANT_FAKE_ZCODE"] = "1"
	env["ZCODE_FAKE_MODE"] = "normal"

	runCycle := func() {
		tr := NewZCodeTransport(TransportOptions{
			RuntimeBin: exe,
			ExtraArgs:  []string{"-test.run=^TestHelperProcess$", "--"},
			CWD:        tmp,
			Env:        env,
		})
		if err := tr.Start(); err != nil {
			t.Fatalf("Start: %v", err)
		}
		if _, err := tr.Request(context.Background(), "session/list", map[string]any{"limit": 1}, 5*time.Second); err != nil {
			_ = tr.Stop()
			t.Fatalf("session/list: %v", err)
		}
		if err := tr.Stop(); err != nil {
			t.Fatalf("Stop: %v", err)
		}
	}

	// Warm up one cycle before disabling GC so runtime state is steady.
	runCycle()

	prevGC := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(prevGC)

	before := countOpenFDs(t)
	for i := 0; i < 8; i++ {
		runCycle()
	}
	after := countOpenFDs(t)
	if after-before > 2 {
		t.Fatalf("pipe FD leak detected across 8 ZCode cycles with GC disabled: before=%d after=%d (delta=%d)", before, after, after-before)
	}
}

// P1-R3-01: Blocked 512 KiB permission response racing with native turn cancellation
// must never emit a second interaction.resolved after turn.completed or commit a stale success.
func TestRegressionP1R301NoDuplicateInteractionResolvedAfterTerminal(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tmp := t.TempDir()
	fakeEntry := filepath.Join(tmp, "zcode.cjs")
	if err := os.WriteFile(fakeEntry, []byte("// fake zcode\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	wsDir := t.TempDir()
	env := BuildAppServerEnvironment(os.Environ(), tmp, tmp)
	env["GO_WANT_FAKE_ZCODE"] = "1"
	env["ZCODE_FAKE_MODE"] = "pause_stdin_perm_cancel"

	var (
		notifMu sync.Mutex
		notifs  []map[string]any
		notifCh = make(chan map[string]any, 128)
	)
	svc := NewSharedService(SharedServiceOptions{
		RuntimeBin:         fakeEntry,
		NodeBin:            exe,
		ExtraArgs:          []string{"-test.run=^TestHelperProcess$", "--"},
		DataDir:            filepath.Join(tmp, "data"),
		CatalogWorkspace:   filepath.Join(tmp, "catalog"),
		InteractionEnabled: true,
		Env:                env,
		DisableIdleParking: true,
		Emit: func(method string, params any) {
			ev := map[string]any{"method": method, "params": params}
			notifMu.Lock()
			notifs = append(notifs, ev)
			notifMu.Unlock()
			select {
			case notifCh <- ev:
			default:
			}
		},
	})
	t.Cleanup(func() { _ = svc.Close() })

	call := func(method string, params map[string]any) (map[string]any, error) {
		rawP, _ := proxysdk.MarshalCompactJSON(params)
		var res any
		var rerr error
		_ = svc.Dispatch(context.Background(), proxysdk.WireRequest{
			ID:     "req-" + method + "-" + RandomID(),
			Method: method,
			Params: rawP,
		}, func(r any, e error) {
			res = r
			rerr = e
		})
		if rerr != nil {
			return nil, rerr
		}
		b, _ := proxysdk.MarshalCompactJSON(res)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return m, nil
	}

	waitForMethod := func(method string, timeout time.Duration) bool {
		deadline := time.After(timeout)
		notifMu.Lock()
		for _, n := range notifs {
			if n["method"] == method {
				notifMu.Unlock()
				return true
			}
		}
		notifMu.Unlock()
		for {
			select {
			case n := <-notifCh:
				if n["method"] == method {
					return true
				}
			case <-deadline:
				return false
			}
		}
	}

	initRes, err := call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	if err != nil {
		t.Fatalf("initialize: %v", err)
	}
	createRes, err := call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-r3-01",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	})
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	streamID := createRes["session"].(map[string]any)["streamId"].(string)

	turnRes, err := call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-r3-01",
		"streamId":  streamID,
		"turnId":    "t-r3-01",
		"input":     []map[string]any{{"type": "text", "text": "trigger perm cancel race"}},
		"config":    map[string]any{},
	})
	if err != nil {
		t.Fatalf("turn.start: %v", err)
	}

	if !waitForMethod(proxysdk.NotifyInteractionRequested, 5*time.Second) {
		t.Fatalf("timed out waiting for interaction.requested")
	}

	// Send interaction.respond with allow_once (which writes 512 KiB to paused child stdin,
	// blocking until after the child emits native cancellation and resumes reading stdin).
	respRes, respErr := call(proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId":     "s-r3-01",
		"streamId":      streamID,
		"turnId":        "t-r3-01",
		"responseId":    "resp-r3-01",
		"interactionId": "int:perm-1",
		"actionId":      "allow_once",
		"values":        map[string]any{},
	})

	if !waitForMethod(proxysdk.NotifyTurnCompleted, 5*time.Second) {
		t.Fatalf("timed out waiting for turn.completed")
	}
	// Give any stray post-terminal notifications a brief window to surface.
	time.Sleep(60 * time.Millisecond)

	var svcErr *ServiceError
	if respRes != nil || !errors.As(respErr, &svcErr) || svcErr.DomainCode != string(proxysdk.DomainInteractionNotFound) {
		t.Fatalf("expected stale interaction.respond after terminalization to fail INTERACTION_NOT_FOUND, got res=%#v err=%v", respRes, respErr)
	}

	notifMu.Lock()
	snapshot := append([]map[string]any(nil), notifs...)
	notifMu.Unlock()

	resolvedCount := 0
	completedIdx := -1
	resolvedIdx := -1
	for i, n := range snapshot {
		method, _ := n["method"].(string)
		params, _ := n["params"].(map[string]any)
		switch method {
		case proxysdk.NotifyInteractionResolved:
			resolvedCount++
			resolvedIdx = i
			srcTurn, _ := params["sourceTurnId"].(string)
			if srcTurn == "" {
				t.Fatalf("interaction.resolved #%d has empty sourceTurnId: %#v", resolvedCount, params)
			}
			data, _ := params["data"].(map[string]any)
			if data["outcome"] != "turn_ended" {
				t.Fatalf("expected interaction.resolved outcome=turn_ended, got %#v", data)
			}
		case proxysdk.NotifyTurnCompleted:
			completedIdx = i
		}
	}
	if resolvedCount != 1 {
		t.Fatalf("expected exactly 1 interaction.resolved notification, got %d (events=%#v)", resolvedCount, snapshot)
	}
	if completedIdx < 0 || resolvedIdx > completedIdx {
		t.Fatalf("expected interaction.resolved (idx=%d) strictly before turn.completed (idx=%d)", resolvedIdx, completedIdx)
	}

	// Dump full transcript for real @gian/proxy-protocol HostProtocolValidator check.
	dumpConformanceFixture("zcode_p1r301_terminal_interaction_race", map[string]any{
		"cwd":           wsDir,
		"initResult":    initRes,
		"createResult":  createRes,
		"turnResult":    turnRes,
		"respondError":  ErrorMapper(respErr),
		"notifications": snapshot,
	})
}

// P2-R3-01: Back-to-back Park() -> ensureRunning() cycles must never fail with
// a transient "ZCode transport is still running" race.
func TestRegressionP2R301BackToBackParkAndEnsureRunning(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tmp := t.TempDir()
	env := BuildAppServerEnvironment(os.Environ(), tmp, tmp)
	env["GO_WANT_FAKE_ZCODE"] = "1"
	env["ZCODE_FAKE_MODE"] = "normal"

	tr := NewZCodeTransport(TransportOptions{
		RuntimeBin: exe,
		ExtraArgs:  []string{"-test.run=^TestHelperProcess$", "--"},
		CWD:        tmp,
		Env:        env,
	})
	adapter := NewZcodeAdapter(tr, AdapterOptions{
		DataDir: filepath.Join(tmp, "data"),
	})
	t.Cleanup(func() { _ = tr.Stop() })

	if err := tr.Start(); err != nil {
		t.Fatalf("initial tr.Start failed: %v", err)
	}
	if _, err := tr.Request(context.Background(), "session/list", map[string]any{"limit": 1}, 5*time.Second); err != nil {
		t.Fatalf("initial liveness session/list failed: %v", err)
	}

	for i := 0; i < 12; i++ {
		if err := adapter.Park(); err != nil {
			t.Fatalf("cycle %d: Park failed: %v", i, err)
		}
		if err := adapter.ensureRunning(context.Background()); err != nil {
			t.Fatalf("cycle %d: ensureRunning failed after Park: %v", i, err)
		}
		if _, err := tr.Request(context.Background(), "session/list", map[string]any{"limit": 1}, 5*time.Second); err != nil {
			t.Fatalf("cycle %d: liveness session/list failed: %v", i, err)
		}
	}
}

// P1-R4-01: Every SessionProjector emission (including permission registration and
// reentrant terminalization during Emit) must route through ONE serialized FIFO queue
// so wire sequences are strictly monotonic (1,2,3,4...) under concurrency and reentrancy.
func TestRegressionP1R401FIFOEmissionPermissionRaceAndReentrantTerminal(t *testing.T) {
	permParams := map[string]any{
		"sessionId":  "nat-fifo",
		"turnId":     "nturn-fifo",
		"requestId":  "perm-fifo",
		"toolCallId": "tc-fifo",
		"toolName":   "Bash",
		"reason":     "Run command",
		"riskLevel":  "medium",
		"input":      map[string]any{"command": "echo ok"},
		"options": []any{
			map[string]any{"optionId": "allow_once", "kind": "allow_once", "name": "Allow", "response": map[string]any{"decision": "allow"}},
		},
	}

	t.Run("permission_registration_racing_terminalization", func(t *testing.T) {
		var (
			seqVal  atomic.Int64
			mu      sync.Mutex
			emitted []OuterNotification
			inHook  = make(chan struct{})
			unblock = make(chan struct{})
		)
		proj := NewSessionProjector(ProjectorServices{
			GianSessionID:   "s-fifo-race",
			NativeSessionID: "nat-fifo",
			NextSequence: func() int {
				return int(seqVal.Add(1))
			},
			Emit: func(n OuterNotification) {
				mu.Lock()
				emitted = append(emitted, n)
				mu.Unlock()
			},
		})
		proj.SetStreamID("stream-fifo-race")
		proj.BindTurn("t-fifo-race", "nturn-fifo")

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			proj.HandlePermissionRequest(permParams, func(_ *PendingInteractionEntry) {
				close(inHook)
				<-unblock
			})
		}()

		<-inHook
		// Terminalize concurrently while permission registration is paused inside beforeEmit!
		termDone := make(chan struct{})
		go func() {
			proj.FinalizeTurn("cancelled", map[string]any{})
			close(termDone)
		}()
		// FinalizeTurn must return immediately after enqueuing behind sequences 1,2 (no deadlock).
		select {
		case <-termDone:
		case <-time.After(2 * time.Second):
			t.Fatalf("FinalizeTurn deadlocked while permission hook held FIFO drain")
		}
		close(unblock)
		wg.Wait()

		mu.Lock()
		got := append([]OuterNotification(nil), emitted...)
		mu.Unlock()
		if len(got) != 4 {
			t.Fatalf("expected 4 strictly ordered notifications, got %d: %#v", len(got), got)
		}
		wantMethods := []string{
			proxysdk.NotifyTurnStarted,
			proxysdk.NotifyInteractionRequested,
			proxysdk.NotifyInteractionResolved,
			proxysdk.NotifyTurnCompleted,
		}
		for i, n := range got {
			seq, _ := n.Params["sequence"].(int)
			if seq != i+1 || n.Method != wantMethods[i] {
				t.Fatalf("index %d: expected seq=%d method=%s, got seq=%d method=%s", i, i+1, wantMethods[i], seq, n.Method)
			}
		}
		dumpConformanceFixture("zcode_p1r401_fifo_permission_race", map[string]any{
			"sessionId":     "s-fifo-race",
			"streamId":      "stream-fifo-race",
			"turnId":        "t-fifo-race",
			"notifications": got,
		})
	})

	t.Run("reentrant_terminal_callback_during_emission", func(t *testing.T) {
		var (
			seqVal  atomic.Int64
			mu      sync.Mutex
			emitted []OuterNotification
			proj    *SessionProjector
		)
		proj = NewSessionProjector(ProjectorServices{
			GianSessionID:   "s-fifo-reent",
			NativeSessionID: "nat-fifo",
			NextSequence: func() int {
				return int(seqVal.Add(1))
			},
			Emit: func(n OuterNotification) {
				mu.Lock()
				emitted = append(emitted, n)
				mu.Unlock()
				// Reentrantly terminalize during emission of turn.started (seq 1) while
				// interaction.requested (seq 2) is still queued in the active batch!
				if n.Method == proxysdk.NotifyTurnStarted {
					proj.FinalizeTurn("cancelled", map[string]any{})
				}
			},
		})
		proj.SetStreamID("stream-fifo-reent")
		proj.BindTurn("t-fifo-reent", "nturn-fifo")

		proj.HandlePermissionRequest(permParams, nil)

		mu.Lock()
		got := append([]OuterNotification(nil), emitted...)
		mu.Unlock()
		if len(got) != 4 {
			t.Fatalf("expected 4 strictly ordered notifications, got %d: %#v", len(got), got)
		}
		wantMethods := []string{
			proxysdk.NotifyTurnStarted,
			proxysdk.NotifyInteractionRequested,
			proxysdk.NotifyInteractionResolved,
			proxysdk.NotifyTurnCompleted,
		}
		for i, n := range got {
			seq, _ := n.Params["sequence"].(int)
			if seq != i+1 || n.Method != wantMethods[i] {
				t.Fatalf("index %d: expected seq=%d method=%s, got seq=%d method=%s", i, i+1, wantMethods[i], seq, n.Method)
			}
		}
		dumpConformanceFixture("zcode_p1r401_fifo_reentrant_terminal", map[string]any{
			"sessionId":     "s-fifo-reent",
			"streamId":      "stream-fifo-reent",
			"turnId":        "t-fifo-reent",
			"notifications": got,
		})
	})
}

// P1-R4-02: Stalling generation 1's exit callback on the service mutex across
// Park() -> ensureRunning() (generation 2) must NEVER evict generation 2's routes or runtime.
func TestRegressionP1R402StaleGen1ExitCallbackDoesNotEvictResumedGen2(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tmp := t.TempDir()
	fakeEntry := filepath.Join(tmp, "zcode.cjs")
	if err := os.WriteFile(fakeEntry, []byte("// fake zcode\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	wsDir := t.TempDir()
	env := BuildAppServerEnvironment(os.Environ(), tmp, tmp)
	env["GO_WANT_FAKE_ZCODE"] = "1"
	env["ZCODE_FAKE_MODE"] = "normal"

	svc := NewSharedService(SharedServiceOptions{
		RuntimeBin:         fakeEntry,
		NodeBin:            exe,
		ExtraArgs:          []string{"-test.run=^TestHelperProcess$", "--"},
		DataDir:            filepath.Join(tmp, "data"),
		CatalogWorkspace:   filepath.Join(tmp, "catalog"),
		Env:                env,
		DisableIdleParking: true,
		Emit:               func(string, any) {},
	})
	t.Cleanup(func() { _ = svc.Close() })

	call := func(method string, params map[string]any) (map[string]any, error) {
		rawP, _ := proxysdk.MarshalCompactJSON(params)
		var res any
		var rerr error
		_ = svc.Dispatch(context.Background(), proxysdk.WireRequest{
			ID:     "req-" + method + "-" + RandomID(),
			Method: method,
			Params: rawP,
		}, func(r any, e error) {
			res = r
			rerr = e
		})
		if rerr != nil {
			return nil, rerr
		}
		b, _ := proxysdk.MarshalCompactJSON(res)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return m, nil
	}

	if _, err := call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	cRes, err := call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-gen-fence",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	})
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	_ = cRes

	svc.mu.Lock()
	route := svc.sessionRoutes["s-gen-fence"]
	svc.mu.Unlock()
	if route == nil || route.runtime == nil {
		t.Fatalf("expected active route for s-gen-fence")
	}
	rt := route.runtime

	// Repeat 5 cycles where the old generation's exit callback is stalled on svc.mu
	// across Park() -> ensureRunning() until AFTER the resumed generation is active!
	for cycle := 0; cycle < 5; cycle++ {
		prevGen := rt.transport.Generation()

		// Hold svc.mu while Park() stops prevGen and ensureRunning() spawns prevGen+1,
		// stalling prevGen's OnExitGen -> handleRuntimeExited callback on svc.mu!
		svc.mu.Lock()
		if err := rt.adapter.Park(); err != nil {
			svc.mu.Unlock()
			t.Fatalf("cycle %d: Park failed: %v", cycle, err)
		}
		if err := rt.adapter.ensureRunning(context.Background()); err != nil {
			svc.mu.Unlock()
			t.Fatalf("cycle %d: ensureRunning failed: %v", cycle, err)
		}
		curGen := rt.transport.Generation()
		if curGen <= prevGen {
			svc.mu.Unlock()
			t.Fatalf("cycle %d: expected generation advance > %d, got %d", cycle, prevGen, curGen)
		}
		if _, err := rt.transport.Request(context.Background(), "session/list", map[string]any{"limit": 1}, 5*time.Second); err != nil {
			svc.mu.Unlock()
			t.Fatalf("cycle %d: resumed gen %d liveness failed: %v", cycle, curGen, err)
		}
		// Release svc.mu so prevGen's stalled exit callback now runs against active curGen!
		svc.mu.Unlock()

		// Also fire an explicit late handleRuntimeExited for prevGen to guarantee coverage.
		svc.handleRuntimeExited(rt.key, rt, rt.adapter, prevGen)
		time.Sleep(30 * time.Millisecond)

		svc.mu.Lock()
		gotRT := svc.workspaceRuntimes[rt.key]
		gotRoute := svc.sessionRoutes["s-gen-fence"]
		svc.mu.Unlock()
		if gotRT != rt || gotRoute == nil || gotRoute.runtime != rt {
			t.Fatalf("cycle %d: stale gen %d exit callback evicted resumed gen %d runtime/route (rt=%v route=%v)", cycle, prevGen, curGen, gotRT, gotRoute)
		}
		if _, err := call(proxysdk.MethodSessionGet, map[string]any{"sessionId": "s-gen-fence"}); err != nil {
			t.Fatalf("cycle %d: session.get failed after gen %d exit callback: %v", cycle, prevGen, err)
		}
	}
}

// P1-R6-01: Fork A -> B, close B, ordinarily recreate B in the same workspace,
// then retry the original fork A -> B -> MUST return CONFLICT rather than
// returning the unrelated recreated B stream with the old fork lineage.
func TestR6_P1R601_ZcodeStaleForkMetadataReturnsConflictAfterCloseRecreate(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tmp := t.TempDir()
	fakeEntry := filepath.Join(tmp, "zcode.cjs")
	if err := os.WriteFile(fakeEntry, []byte("// fake zcode\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	wsDir := t.TempDir()
	env := BuildAppServerEnvironment(os.Environ(), tmp, tmp)
	env["GO_WANT_FAKE_ZCODE"] = "1"
	env["ZCODE_FAKE_MODE"] = "normal"

	var (
		notifMu sync.Mutex
		notifs  []map[string]any
		notifCh = make(chan map[string]any, 128)
	)
	svc := NewSharedService(SharedServiceOptions{
		RuntimeBin:         fakeEntry,
		NodeBin:            exe,
		ExtraArgs:          []string{"-test.run=^TestHelperProcess$", "--"},
		DataDir:            filepath.Join(tmp, "data"),
		CatalogWorkspace:   filepath.Join(tmp, "catalog"),
		Env:                env,
		DisableIdleParking: true,
		Emit: func(method string, params any) {
			ev := map[string]any{"method": method, "params": params}
			notifMu.Lock()
			notifs = append(notifs, ev)
			notifMu.Unlock()
			select {
			case notifCh <- ev:
			default:
			}
		},
	})
	t.Cleanup(func() { _ = svc.Close() })

	call := func(method string, params map[string]any) (map[string]any, error) {
		rawP, _ := proxysdk.MarshalCompactJSON(params)
		var res any
		var rerr error
		_ = svc.Dispatch(context.Background(), proxysdk.WireRequest{
			ID:     "req-" + method + "-" + RandomID(),
			Method: method,
			Params: rawP,
		}, func(r any, e error) {
			res = r
			rerr = e
		})
		if rerr != nil {
			return nil, rerr
		}
		b, _ := proxysdk.MarshalCompactJSON(res)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return m, nil
	}

	waitForTurnDone := func(sid string) bool {
		deadline := time.After(5 * time.Second)
		notifMu.Lock()
		for _, n := range notifs {
			if n["method"] == proxysdk.NotifyTurnCompleted && n["params"].(map[string]any)["sessionId"] == sid {
				notifMu.Unlock()
				return true
			}
		}
		notifMu.Unlock()
		for {
			select {
			case n := <-notifCh:
				if n["method"] == proxysdk.NotifyTurnCompleted && n["params"].(map[string]any)["sessionId"] == sid {
					return true
				}
			case <-deadline:
				return false
			}
		}
	}

	if _, err := call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	// 1. Create A and run a completed turn so fork anchor exists.
	resA, err := call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r6-sess-A",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	streamA := resA["session"].(map[string]any)["streamId"].(string)
	if _, err := call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "r6-sess-A", "streamId": streamA, "turnId": "tA-1",
		"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
	}); err != nil {
		t.Fatalf("turn.start A: %v", err)
	}
	if !waitForTurnDone("r6-sess-A") {
		t.Fatalf("timed out waiting for A turn.completed")
	}

	// 2. Fork A -> B.
	forkParams := map[string]any{
		"sourceSessionId": "r6-sess-A",
		"sourceStreamId":  streamA,
		"sessionId":       "r6-sess-B",
		"anchor":          map[string]any{"type": "head"},
	}
	forkRes, err := call(proxysdk.MethodSessionFork, forkParams)
	if err != nil {
		t.Fatalf("fork A -> B: %v", err)
	}
	forkBStream := forkRes["session"].(map[string]any)["streamId"].(string)

	// Duplicate session.fork while B is still open MUST return CONFLICT without mutating B.
	dupRes, dupErr := call(proxysdk.MethodSessionFork, forkParams)
	var svcErr *ServiceError
	if dupRes != nil || !errors.As(dupErr, &svcErr) || svcErr.DomainCode != string(proxysdk.DomainConflict) {
		t.Fatalf("expected CONFLICT on duplicate live session.fork, got res=%#v err=%v", dupRes, dupErr)
	}

	// 3. Close B, then ordinarily recreate B in the same workspace.
	if _, err := call(proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "r6-sess-B", "streamId": forkBStream,
	}); err != nil {
		t.Fatalf("close forked B: %v", err)
	}
	ordB, err := call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r6-sess-B",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	})
	if err != nil {
		t.Fatalf("recreate ordinary B: %v", err)
	}
	if ordB["session"].(map[string]any)["streamId"] == forkBStream {
		t.Fatalf("expected distinct streamId for ordinary recreated B")
	}

	// 4. Retry the original fork A -> B: MUST fail with CONFLICT, NEVER return ordB!
	staleRes, staleErr := call(proxysdk.MethodSessionFork, forkParams)
	if staleRes != nil || !errors.As(staleErr, &svcErr) || svcErr.DomainCode != string(proxysdk.DomainConflict) {
		t.Fatalf("expected CONFLICT when retrying original fork against recreated ordinary B, got res=%#v err=%v", staleRes, staleErr)
	}
}

// P1-R7-01: Pausing an idempotent fork retry (or create retry) immediately before
// route publication while child B is closed and recreated in another workspace
// must NEVER overwrite the replacement route or break session.get(B).
func TestR7_P1R701_ZcodePausedForkAndCreateRetryDoNotOverwriteReplacementRoute(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tmp := t.TempDir()
	fakeEntry := filepath.Join(tmp, "zcode.cjs")
	if err := os.WriteFile(fakeEntry, []byte("// fake zcode\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	ws1 := t.TempDir()
	ws2 := t.TempDir()
	env := BuildAppServerEnvironment(os.Environ(), tmp, tmp)
	env["GO_WANT_FAKE_ZCODE"] = "1"
	env["ZCODE_FAKE_MODE"] = "normal"

	var (
		notifMu sync.Mutex
		notifs  []map[string]any
		notifCh = make(chan map[string]any, 128)
	)
	svc := NewSharedService(SharedServiceOptions{
		RuntimeBin:         fakeEntry,
		NodeBin:            exe,
		ExtraArgs:          []string{"-test.run=^TestHelperProcess$", "--"},
		DataDir:            filepath.Join(tmp, "data"),
		CatalogWorkspace:   filepath.Join(tmp, "catalog"),
		Env:                env,
		DisableIdleParking: true,
		Emit: func(method string, params any) {
			ev := map[string]any{"method": method, "params": params}
			notifMu.Lock()
			notifs = append(notifs, ev)
			notifMu.Unlock()
			select {
			case notifCh <- ev:
			default:
			}
		},
	})
	t.Cleanup(func() { _ = svc.Close() })

	call := func(method string, params map[string]any) (map[string]any, error) {
		rawP, _ := proxysdk.MarshalCompactJSON(params)
		var res any
		var rerr error
		_ = svc.Dispatch(context.Background(), proxysdk.WireRequest{
			ID:     "req-" + method + "-" + RandomID(),
			Method: method,
			Params: rawP,
		}, func(r any, e error) {
			res = r
			rerr = e
		})
		if rerr != nil {
			return nil, rerr
		}
		b, _ := proxysdk.MarshalCompactJSON(res)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return m, nil
	}

	waitForTurnDone := func(sid string) bool {
		deadline := time.After(5 * time.Second)
		notifMu.Lock()
		for _, n := range notifs {
			if n["method"] == proxysdk.NotifyTurnCompleted && n["params"].(map[string]any)["sessionId"] == sid {
				notifMu.Unlock()
				return true
			}
		}
		notifMu.Unlock()
		for {
			select {
			case n := <-notifCh:
				if n["method"] == proxysdk.NotifyTurnCompleted && n["params"].(map[string]any)["sessionId"] == sid {
					return true
				}
			case <-deadline:
				return false
			}
		}
	}

	if _, err := call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}); err != nil {
		t.Fatalf("initialize: %v", err)
	}

	// 1. Create A in ws1, finish one turn, and fork A -> B in ws1.
	resA, err := call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r7-sess-A", "workspace": map[string]any{"cwd": ws1, "roots": []string{ws1}}, "config": map[string]any{},
	})
	if err != nil {
		t.Fatalf("create A: %v", err)
	}
	streamA := resA["session"].(map[string]any)["streamId"].(string)
	if _, err := call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "r7-sess-A", "streamId": streamA, "turnId": "tA-1",
		"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
	}); err != nil {
		t.Fatalf("turn.start A: %v", err)
	}
	if !waitForTurnDone("r7-sess-A") {
		t.Fatalf("timed out waiting for A turn.completed")
	}

	forkParams := map[string]any{
		"sourceSessionId": "r7-sess-A",
		"sourceStreamId":  streamA,
		"sessionId":       "r7-sess-B",
		"anchor":          map[string]any{"type": "head"},
	}
	forkRes, err := call(proxysdk.MethodSessionFork, forkParams)
	if err != nil {
		t.Fatalf("fork A -> B: %v", err)
	}
	forkBStream := forkRes["session"].(map[string]any)["streamId"].(string)

	// Duplicate fork into live B MUST immediately fail with CONFLICT without mutating B.
	if _, err := call(proxysdk.MethodSessionFork, forkParams); err == nil {
		t.Fatalf("expected duplicate session.fork into live B to fail CONFLICT")
	}

	// Close B in ws1 and recreate B in ws2, then pause an idempotent session.create
	// retry in ws2 before publication while B is closed and recreated in ws1!
	if _, err := call(proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "r7-sess-B", "streamId": forkBStream,
	}); err != nil {
		t.Fatalf("close B in ws1: %v", err)
	}
	recreatedB, err := call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r7-sess-B", "workspace": map[string]any{"cwd": ws2, "roots": []string{ws2}}, "config": map[string]any{},
	})
	if err != nil {
		t.Fatalf("recreate B in ws2: %v", err)
	}
	ws2Stream := recreatedB["session"].(map[string]any)["streamId"].(string)

	// Pause an idempotent session.create retry in ws2 before publication,
	// close B in ws2 and recreate B in ws1, release ws2 retry, verify ws1 route stays intact!
	var (
		hookMu         sync.Mutex
		pauseCreate    = true
		createPausedCh = make(chan struct{})
		releaseCreate  = make(chan struct{})
	)
	svc.mu.Lock()
	svc.beforePublishRoute = func(method, sid string) {
		hookMu.Lock()
		shouldPause := pauseCreate && method == proxysdk.MethodSessionCreate && sid == "r7-sess-B"
		if shouldPause {
			pauseCreate = false
		}
		hookMu.Unlock()
		if shouldPause {
			close(createPausedCh)
			<-releaseCreate
		}
	}
	svc.mu.Unlock()

	createRetryDone := make(chan error, 1)
	go func() {
		_, rerr := call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r7-sess-B", "workspace": map[string]any{"cwd": ws2, "roots": []string{ws2}}, "config": map[string]any{},
		})
		createRetryDone <- rerr
	}()
	<-createPausedCh

	if _, err := call(proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "r7-sess-B", "streamId": ws2Stream,
	}); err != nil {
		t.Fatalf("close B in ws2: %v", err)
	}
	ws1Recreated, err := call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r7-sess-B", "workspace": map[string]any{"cwd": ws1, "roots": []string{ws1}}, "config": map[string]any{},
	})
	if err != nil {
		t.Fatalf("recreate B in ws1: %v", err)
	}
	ws1Stream := ws1Recreated["session"].(map[string]any)["streamId"].(string)

	close(releaseCreate)
	if rerr := <-createRetryDone; rerr == nil {
		t.Fatalf("expected superseded idempotent create retry to return CONFLICT, got nil")
	}

	gotB2, err := call(proxysdk.MethodSessionGet, map[string]any{"sessionId": "r7-sess-B"})
	if err != nil {
		t.Fatalf("session.get(B) failed after paused create retry released: %v", err)
	}
	if gotB2["session"].(map[string]any)["streamId"] != ws1Stream {
		t.Fatalf("expected session.get(B) to preserve ws1 stream %s, got %#v", ws1Stream, gotB2)
	}
}

// P1-R8-01: When publishSessionRoute declines publication (because the session
// was closed or replaced by another stream/workspace), neither session.fork nor
// session.create may return a stale success response with the old attachment.
// Emits a full wire transcript fixture verified against real TS HostProtocolValidator.
func TestR8_P1R801_ZcodeDeclinedPublicationReturnsErrorAndPreservesHostConformance(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tmp := t.TempDir()
	ws1 := filepath.Join(tmp, "ws1")
	ws2 := filepath.Join(tmp, "ws2")
	_ = os.MkdirAll(ws1, 0o755)
	_ = os.MkdirAll(ws2, 0o755)
	fakeEntry := filepath.Join(tmp, "fake-zcode.cjs")
	_ = os.WriteFile(fakeEntry, []byte("// fake\n"), 0o644)

	env := BuildAppServerEnvironment(os.Environ(), tmp, tmp)
	env["GO_WANT_FAKE_ZCODE"] = "1"
	env["ZCODE_FAKE_MODE"] = "normal"
	var (
		notifMu   sync.Mutex
		notifs    []map[string]any
		notifCh   = make(chan map[string]any, 128)
		eventsMu  sync.Mutex
		wireTrace []map[string]any
		reqSeq    int
	)
	recordWire := func(kind string, payload map[string]any) {
		eventsMu.Lock()
		wireTrace = append(wireTrace, map[string]any{"kind": kind, "frame": payload})
		eventsMu.Unlock()
	}

	svc := NewSharedService(SharedServiceOptions{
		RuntimeBin:         fakeEntry,
		NodeBin:            exe,
		ExtraArgs:          []string{"-test.run=^TestHelperProcess$", "--"},
		DataDir:            filepath.Join(tmp, "data"),
		CatalogWorkspace:   filepath.Join(tmp, "catalog"),
		Env:                env,
		DisableIdleParking: true,
		Emit: func(method string, params any) {
			b, _ := proxysdk.MarshalCompactJSON(params)
			var pm map[string]any
			_ = json.Unmarshal(b, &pm)
			ev := map[string]any{"jsonrpc": "2.0", "method": method, "params": pm}
			notifMu.Lock()
			notifs = append(notifs, ev)
			notifMu.Unlock()
			recordWire("notification", ev)
			select {
			case notifCh <- ev:
			default:
			}
		},
	})
	t.Cleanup(func() { _ = svc.Close() })

	call := func(method string, params map[string]any) (map[string]any, *proxysdk.JSONRPCErrorObject) {
		eventsMu.Lock()
		reqSeq++
		id := fmt.Sprintf("r8-01-%d", reqSeq)
		eventsMu.Unlock()
		rawP, _ := proxysdk.MarshalCompactJSON(params)
		recordWire("request", map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  method,
			"params":  params,
		})
		var res any
		var rerr error
		_ = svc.Dispatch(context.Background(), proxysdk.WireRequest{
			ID:     id,
			Method: method,
			Params: rawP,
		}, func(r any, e error) {
			res = r
			rerr = e
		})
		if rerr != nil {
			rpcErr := ErrorMapper(rerr)
			eb, _ := proxysdk.MarshalCompactJSON(rpcErr)
			var em map[string]any
			_ = json.Unmarshal(eb, &em)
			recordWire("response", map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"error":   em,
			})
			return nil, &rpcErr
		}
		b, _ := proxysdk.MarshalCompactJSON(res)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		recordWire("response", map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result":  m,
		})
		return m, nil
	}

	waitForTurnDone := func(sid string) bool {
		deadline := time.After(5 * time.Second)
		notifMu.Lock()
		for _, n := range notifs {
			if n["method"] == proxysdk.NotifyTurnCompleted && n["params"].(map[string]any)["sessionId"] == sid {
				notifMu.Unlock()
				return true
			}
		}
		notifMu.Unlock()
		for {
			select {
			case n := <-notifCh:
				if n["method"] == proxysdk.NotifyTurnCompleted && n["params"].(map[string]any)["sessionId"] == sid {
					return true
				}
			case <-deadline:
				return false
			}
		}
	}

	if _, errObj := call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}); errObj != nil {
		t.Fatalf("initialize: %#v", errObj)
	}
	resA, errObj := call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r8-sess-A", "workspace": map[string]any{"cwd": ws1, "roots": []string{ws1}}, "config": map[string]any{},
	})
	if errObj != nil {
		t.Fatalf("create A: %#v", errObj)
	}
	streamA := resA["session"].(map[string]any)["streamId"].(string)
	if _, errObj := call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "r8-sess-A", "streamId": streamA, "turnId": "tA-1",
		"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
	}); errObj != nil {
		t.Fatalf("turn.start A: %#v", errObj)
	}
	if !waitForTurnDone("r8-sess-A") {
		t.Fatalf("timed out waiting for A turn.completed")
	}

	forkParams := map[string]any{
		"sourceSessionId": "r8-sess-A",
		"sourceStreamId":  streamA,
		"sessionId":       "r8-sess-B",
		"anchor":          map[string]any{"type": "head"},
	}
	forkRes, errObj := call(proxysdk.MethodSessionFork, forkParams)
	if errObj != nil {
		t.Fatalf("fork A -> B: %#v", errObj)
	}
	forkBStream := forkRes["session"].(map[string]any)["streamId"].(string)

	// Duplicate fork into live B MUST immediately return CONFLICT (never stale success).
	_, forkDupErr := call(proxysdk.MethodSessionFork, forkParams)
	if forkDupErr == nil {
		t.Fatalf("expected CONFLICT on duplicate session.fork into live B")
	}
	if data, ok := forkDupErr.Data.(proxysdk.JSONRPCErrorData); !ok || data.DomainCode != proxysdk.DomainConflict {
		t.Fatalf("expected CONFLICT on duplicate session.fork, got %#v", forkDupErr)
	}

	// Close B in ws1 and recreate B in ws2, then verify session.get(B).
	if _, errObj := call(proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "r8-sess-B", "streamId": forkBStream,
	}); errObj != nil {
		t.Fatalf("close B in ws1: %#v", errObj)
	}
	recreatedB, errObj := call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r8-sess-B", "workspace": map[string]any{"cwd": ws2, "roots": []string{ws2}}, "config": map[string]any{},
	})
	if errObj != nil {
		t.Fatalf("recreate B in ws2: %#v", errObj)
	}
	ws2Stream := recreatedB["session"].(map[string]any)["streamId"].(string)

	gotB, errObj := call(proxysdk.MethodSessionGet, map[string]any{"sessionId": "r8-sess-B"})
	if errObj != nil {
		t.Fatalf("session.get(B) failed: %#v", errObj)
	}
	if gotB["session"].(map[string]any)["streamId"] != ws2Stream {
		t.Fatalf("expected session.get(B) stream=%s, got %#v", ws2Stream, gotB)
	}

	// Pause session.create retry before publication while B is closed + replaced in ws1.
	type callOutcome struct {
		res    map[string]any
		errObj *proxysdk.JSONRPCErrorObject
	}
	var (
		hookMu         sync.Mutex
		pauseCreate    = true
		createPausedCh = make(chan struct{})
		releaseCreate  = make(chan struct{})
	)
	svc.mu.Lock()
	svc.beforePublishRoute = func(method, sid string) {
		hookMu.Lock()
		shouldPause := pauseCreate && method == proxysdk.MethodSessionCreate && sid == "r8-sess-B"
		if shouldPause {
			pauseCreate = false
		}
		hookMu.Unlock()
		if shouldPause {
			close(createPausedCh)
			<-releaseCreate
		}
	}
	svc.mu.Unlock()

	createRetryCh := make(chan callOutcome, 1)
	go func() {
		r, e := call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r8-sess-B", "workspace": map[string]any{"cwd": ws2, "roots": []string{ws2}}, "config": map[string]any{},
		})
		createRetryCh <- callOutcome{res: r, errObj: e}
	}()
	<-createPausedCh

	if _, errObj := call(proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "r8-sess-B", "streamId": ws2Stream,
	}); errObj != nil {
		t.Fatalf("close B in ws2: %#v", errObj)
	}
	ws1Recreated, errObj := call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r8-sess-B", "workspace": map[string]any{"cwd": ws1, "roots": []string{ws1}}, "config": map[string]any{},
	})
	if errObj != nil {
		t.Fatalf("recreate B in ws1: %#v", errObj)
	}
	ws1Stream := ws1Recreated["session"].(map[string]any)["streamId"].(string)

	close(releaseCreate)
	createOutcome := <-createRetryCh
	if createOutcome.errObj == nil {
		t.Fatalf("expected paused create retry after close+recreate to return error, got stale success: %#v", createOutcome.res)
	}
	if data, ok := createOutcome.errObj.Data.(proxysdk.JSONRPCErrorData); !ok || data.DomainCode != proxysdk.DomainConflict {
		t.Fatalf("expected CONFLICT on superseded create retry, got %#v", createOutcome.errObj)
	}
	gotB2, errObj := call(proxysdk.MethodSessionGet, map[string]any{"sessionId": "r8-sess-B"})
	if errObj != nil {
		t.Fatalf("session.get(B) after create retry failed: %#v", errObj)
	}
	if gotB2["session"].(map[string]any)["streamId"] != ws1Stream {
		t.Fatalf("expected session.get(B) stream=%s, got %#v", ws1Stream, gotB2)
	}

	eventsMu.Lock()
	traceSnap := append([]map[string]any(nil), wireTrace...)
	eventsMu.Unlock()
	dumpConformanceFixture("zcode_r8_p1r801_fork_replace_conformance", map[string]any{
		"trace": traceSnap,
	})
}

// P1-R8-02: Pausing a session.fork (or session.create) retry after capturing
// existingForkChild / existing route and BEFORE adapter.Handle while the session
// is closed (or closed and replaced) must NEVER create an orphaned adapter
// registry entry and must return an explicit domain error consistent with
// session.get under HostProtocolValidator.
func TestR8_P1R802_ZcodePreHandleCloseLeavesNoOrphanRegistryEntryAndPassesConformance(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tmp := t.TempDir()
	ws1 := filepath.Join(tmp, "ws1")
	ws2 := filepath.Join(tmp, "ws2")
	_ = os.MkdirAll(ws1, 0o755)
	_ = os.MkdirAll(ws2, 0o755)
	fakeEntry := filepath.Join(tmp, "fake-zcode.cjs")
	_ = os.WriteFile(fakeEntry, []byte("// fake\n"), 0o644)

	env := BuildAppServerEnvironment(os.Environ(), tmp, tmp)
	env["GO_WANT_FAKE_ZCODE"] = "1"
	env["ZCODE_FAKE_MODE"] = "normal"
	var (
		notifMu   sync.Mutex
		notifs    []map[string]any
		notifCh   = make(chan map[string]any, 128)
		eventsMu  sync.Mutex
		wireTrace []map[string]any
		reqSeq    int
	)
	recordWire := func(kind string, payload map[string]any) {
		eventsMu.Lock()
		wireTrace = append(wireTrace, map[string]any{"kind": kind, "frame": payload})
		eventsMu.Unlock()
	}

	svc := NewSharedService(SharedServiceOptions{
		RuntimeBin:         fakeEntry,
		NodeBin:            exe,
		ExtraArgs:          []string{"-test.run=^TestHelperProcess$", "--"},
		DataDir:            filepath.Join(tmp, "data"),
		CatalogWorkspace:   filepath.Join(tmp, "catalog"),
		Env:                env,
		DisableIdleParking: true,
		Emit: func(method string, params any) {
			b, _ := proxysdk.MarshalCompactJSON(params)
			var pm map[string]any
			_ = json.Unmarshal(b, &pm)
			ev := map[string]any{"jsonrpc": "2.0", "method": method, "params": pm}
			notifMu.Lock()
			notifs = append(notifs, ev)
			notifMu.Unlock()
			recordWire("notification", ev)
			select {
			case notifCh <- ev:
			default:
			}
		},
	})
	t.Cleanup(func() { _ = svc.Close() })

	call := func(method string, params map[string]any) (map[string]any, *proxysdk.JSONRPCErrorObject) {
		eventsMu.Lock()
		reqSeq++
		id := fmt.Sprintf("r8-02-%d", reqSeq)
		eventsMu.Unlock()
		rawP, _ := proxysdk.MarshalCompactJSON(params)
		recordWire("request", map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"method":  method,
			"params":  params,
		})
		var res any
		var rerr error
		_ = svc.Dispatch(context.Background(), proxysdk.WireRequest{
			ID:     id,
			Method: method,
			Params: rawP,
		}, func(r any, e error) {
			res = r
			rerr = e
		})
		if rerr != nil {
			rpcErr := ErrorMapper(rerr)
			eb, _ := proxysdk.MarshalCompactJSON(rpcErr)
			var em map[string]any
			_ = json.Unmarshal(eb, &em)
			recordWire("response", map[string]any{
				"jsonrpc": "2.0",
				"id":      id,
				"error":   em,
			})
			return nil, &rpcErr
		}
		b, _ := proxysdk.MarshalCompactJSON(res)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		recordWire("response", map[string]any{
			"jsonrpc": "2.0",
			"id":      id,
			"result":  m,
		})
		return m, nil
	}

	waitForTurnDone := func(sid string) bool {
		deadline := time.After(5 * time.Second)
		notifMu.Lock()
		for _, n := range notifs {
			if n["method"] == proxysdk.NotifyTurnCompleted && n["params"].(map[string]any)["sessionId"] == sid {
				notifMu.Unlock()
				return true
			}
		}
		notifMu.Unlock()
		for {
			select {
			case n := <-notifCh:
				if n["method"] == proxysdk.NotifyTurnCompleted && n["params"].(map[string]any)["sessionId"] == sid {
					return true
				}
			case <-deadline:
				return false
			}
		}
	}

	if _, errObj := call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}); errObj != nil {
		t.Fatalf("initialize: %#v", errObj)
	}
	resA, errObj := call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r8-02-A", "workspace": map[string]any{"cwd": ws1, "roots": []string{ws1}}, "config": map[string]any{},
	})
	if errObj != nil {
		t.Fatalf("create A: %#v", errObj)
	}
	streamA := resA["session"].(map[string]any)["streamId"].(string)
	if _, errObj := call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "r8-02-A", "streamId": streamA, "turnId": "tA-1",
		"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
	}); errObj != nil {
		t.Fatalf("turn.start A: %#v", errObj)
	}
	if !waitForTurnDone("r8-02-A") {
		t.Fatalf("timed out waiting for A turn.completed")
	}

	// Case 1: Create B in ws1, pause session.create retry AFTER capturing existing route
	// and BEFORE adapter.Handle, close B in ws1, then release retry.
	bCreateWs1Params := map[string]any{
		"sessionId": "r8-02-B", "workspace": map[string]any{"cwd": ws1, "roots": []string{ws1}}, "config": map[string]any{},
	}
	bRes, errObj := call(proxysdk.MethodSessionCreate, bCreateWs1Params)
	if errObj != nil {
		t.Fatalf("create B: %#v", errObj)
	}
	bStream := bRes["session"].(map[string]any)["streamId"].(string)

	svc.mu.Lock()
	ws1RT := svc.sessionRoutes["r8-02-A"].runtime
	svc.mu.Unlock()

	var (
		hookMu    sync.Mutex
		pauseB    = true
		bPausedCh = make(chan struct{})
		releaseB  = make(chan struct{})
	)
	svc.mu.Lock()
	svc.beforeAdapterHandle = func(method, sid string) {
		hookMu.Lock()
		shouldPause := pauseB && method == proxysdk.MethodSessionCreate && sid == "r8-02-B"
		if shouldPause {
			pauseB = false
		}
		hookMu.Unlock()
		if shouldPause {
			close(bPausedCh)
			<-releaseB
		}
	}
	svc.mu.Unlock()

	type callOutcome struct {
		res    map[string]any
		errObj *proxysdk.JSONRPCErrorObject
	}
	retryCh := make(chan callOutcome, 1)
	go func() {
		r, e := call(proxysdk.MethodSessionCreate, bCreateWs1Params)
		retryCh <- callOutcome{res: r, errObj: e}
	}()
	<-bPausedCh

	if _, errObj := call(proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "r8-02-B", "streamId": bStream,
	}); errObj != nil {
		t.Fatalf("close B: %#v", errObj)
	}

	close(releaseB)
	out := <-retryCh
	if out.errObj == nil {
		t.Fatalf("expected create retry after pre-handle close to return error, got nil (res=%#v)", out.res)
	}
	if regEntry := ws1RT.adapter.registry.Get("r8-02-B"); regEntry != nil {
		t.Fatalf("expected zero orphaned registry entry for closed r8-02-B, got %#v", regEntry)
	}
	svc.mu.Lock()
	_, hasRoute := svc.sessionRoutes["r8-02-B"]
	svc.mu.Unlock()
	if hasRoute {
		t.Fatalf("expected no sessionRoutes entry for closed r8-02-B")
	}
	if _, getErr := call(proxysdk.MethodSessionGet, map[string]any{"sessionId": "r8-02-B"}); getErr == nil {
		t.Fatalf("expected session.get(r8-02-B) to return SESSION_NOT_FOUND")
	}

	// Case 2: Pause session.create retry BEFORE adapter.Handle while B is closed and recreated in ws2.
	bCreateParams := map[string]any{
		"sessionId": "r8-02-C", "workspace": map[string]any{"cwd": ws1, "roots": []string{ws1}}, "config": map[string]any{},
	}
	cRes, errObj := call(proxysdk.MethodSessionCreate, bCreateParams)
	if errObj != nil {
		t.Fatalf("create C: %#v", errObj)
	}
	cStream := cRes["session"].(map[string]any)["streamId"].(string)

	var (
		pauseCreate    = true
		createPausedCh = make(chan struct{})
		releaseCreate  = make(chan struct{})
	)
	svc.mu.Lock()
	svc.beforeAdapterHandle = func(method, sid string) {
		hookMu.Lock()
		shouldPause := pauseCreate && method == proxysdk.MethodSessionCreate && sid == "r8-02-C"
		if shouldPause {
			pauseCreate = false
		}
		hookMu.Unlock()
		if shouldPause {
			close(createPausedCh)
			<-releaseCreate
		}
	}
	svc.mu.Unlock()

	createRetryCh := make(chan callOutcome, 1)
	go func() {
		r, e := call(proxysdk.MethodSessionCreate, bCreateParams)
		createRetryCh <- callOutcome{res: r, errObj: e}
	}()
	<-createPausedCh

	if _, errObj := call(proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "r8-02-C", "streamId": cStream,
	}); errObj != nil {
		t.Fatalf("close C: %#v", errObj)
	}
	cWs2Res, errObj := call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r8-02-C", "workspace": map[string]any{"cwd": ws2, "roots": []string{ws2}}, "config": map[string]any{},
	})
	if errObj != nil {
		t.Fatalf("recreate C in ws2: %#v", errObj)
	}
	cWs2Stream := cWs2Res["session"].(map[string]any)["streamId"].(string)

	close(releaseCreate)
	cOut := <-createRetryCh
	if cOut.errObj == nil {
		t.Fatalf("expected create retry after pre-handle close+recreate to return error, got nil (res=%#v)", cOut.res)
	}
	if regEntry := ws1RT.adapter.registry.Get("r8-02-C"); regEntry != nil {
		t.Fatalf("expected zero orphaned ws1 registry entry for r8-02-C, got %#v", regEntry)
	}
	gotC, errObj := call(proxysdk.MethodSessionGet, map[string]any{"sessionId": "r8-02-C"})
	if errObj != nil {
		t.Fatalf("session.get(C) failed: %#v", errObj)
	}
	if gotC["session"].(map[string]any)["streamId"] != cWs2Stream {
		t.Fatalf("expected session.get(C) stream=%s, got %#v", cWs2Stream, gotC)
	}

	eventsMu.Lock()
	traceSnap := append([]map[string]any(nil), wireTrace...)
	eventsMu.Unlock()
	dumpConformanceFixture("zcode_r8_p1r802_prehandle_close_conformance", map[string]any{
		"trace": traceSnap,
	})
}

// P1-R9-01: Issuing a conflicting ordinary session.create on an existing live
// forked session must return CONFLICT cleanly without rotating StreamID,
// mutating state, or removing its registry entry/route; subsequent session.get
// and session.close must succeed on the original live fork attachment.
func TestR9_P1R901_ZcodeConflictingCreateDoesNotDestroyLiveForkAttachment(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tmp := t.TempDir()
	ws1 := filepath.Join(tmp, "ws1")
	ws2 := filepath.Join(tmp, "ws2")
	_ = os.MkdirAll(ws1, 0o755)
	_ = os.MkdirAll(ws2, 0o755)
	fakeEntry := filepath.Join(tmp, "fake-zcode.cjs")
	_ = os.WriteFile(fakeEntry, []byte("// fake\n"), 0o644)

	env := BuildAppServerEnvironment(os.Environ(), tmp, tmp)
	env["GO_WANT_FAKE_ZCODE"] = "1"
	env["ZCODE_FAKE_MODE"] = "normal"

	var (
		notifMu   sync.Mutex
		notifs    []map[string]any
		notifCh   = make(chan map[string]any, 128)
		eventsMu  sync.Mutex
		wireTrace []map[string]any
		reqSeq    int
	)
	recordWire := func(kind string, frame map[string]any) {
		eventsMu.Lock()
		wireTrace = append(wireTrace, map[string]any{"kind": kind, "frame": frame})
		eventsMu.Unlock()
	}

	svc := NewSharedService(SharedServiceOptions{
		RuntimeBin:         fakeEntry,
		NodeBin:            exe,
		ExtraArgs:          []string{"-test.run=^TestHelperProcess$", "--"},
		DataDir:            filepath.Join(tmp, "data"),
		CatalogWorkspace:   filepath.Join(tmp, "catalog"),
		Env:                env,
		DisableIdleParking: true,
		Emit: func(method string, params any) {
			b, _ := proxysdk.MarshalCompactJSON(params)
			var pm map[string]any
			_ = json.Unmarshal(b, &pm)
			ev := map[string]any{"jsonrpc": "2.0", "method": method, "params": pm}
			notifMu.Lock()
			notifs = append(notifs, ev)
			notifMu.Unlock()
			recordWire("notification", ev)
			select {
			case notifCh <- ev:
			default:
			}
		},
	})
	t.Cleanup(func() { _ = svc.Close() })

	call := func(method string, params map[string]any) (map[string]any, *proxysdk.JSONRPCErrorObject) {
		eventsMu.Lock()
		reqSeq++
		id := fmt.Sprintf("r9-01-%d", reqSeq)
		eventsMu.Unlock()
		rawP, _ := proxysdk.MarshalCompactJSON(params)
		recordWire("request", map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		var res any
		var rerr error
		_ = svc.Dispatch(context.Background(), proxysdk.WireRequest{
			ID:     id,
			Method: method,
			Params: rawP,
		}, func(r any, e error) {
			res = r
			rerr = e
		})
		if rerr != nil {
			rpcErr := ErrorMapper(rerr)
			eb, _ := proxysdk.MarshalCompactJSON(rpcErr)
			var em map[string]any
			_ = json.Unmarshal(eb, &em)
			recordWire("response", map[string]any{"jsonrpc": "2.0", "id": id, "error": em})
			return nil, &rpcErr
		}
		b, _ := proxysdk.MarshalCompactJSON(res)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		recordWire("response", map[string]any{"jsonrpc": "2.0", "id": id, "result": m})
		return m, nil
	}

	waitForTurnDone := func(sid string) bool {
		deadline := time.After(5 * time.Second)
		notifMu.Lock()
		for _, n := range notifs {
			if n["method"] == proxysdk.NotifyTurnCompleted && n["params"].(map[string]any)["sessionId"] == sid {
				notifMu.Unlock()
				return true
			}
		}
		notifMu.Unlock()
		for {
			select {
			case n := <-notifCh:
				if n["method"] == proxysdk.NotifyTurnCompleted && n["params"].(map[string]any)["sessionId"] == sid {
					return true
				}
			case <-deadline:
				return false
			}
		}
	}

	if _, errObj := call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}); errObj != nil {
		t.Fatalf("initialize: %#v", errObj)
	}
	resA, errObj := call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r9-01-A", "workspace": map[string]any{"cwd": ws1, "roots": []string{ws1}}, "config": map[string]any{},
	})
	if errObj != nil {
		t.Fatalf("create A: %#v", errObj)
	}
	streamA := resA["session"].(map[string]any)["streamId"].(string)
	if _, errObj := call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "r9-01-A", "streamId": streamA, "turnId": "tA-1",
		"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
	}); errObj != nil {
		t.Fatalf("turn.start A: %#v", errObj)
	}
	if !waitForTurnDone("r9-01-A") {
		t.Fatalf("timed out waiting for A turn.completed")
	}

	// Fork A -> B in ws1.
	forkRes, errObj := call(proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "r9-01-A",
		"sourceStreamId":  streamA,
		"sessionId":       "r9-01-B",
		"anchor":          map[string]any{"type": "head"},
	})
	if errObj != nil {
		t.Fatalf("fork A -> B: %#v", errObj)
	}
	forkBSess := forkRes["session"].(map[string]any)
	forkBStream := forkBSess["streamId"].(string)
	forkBNative := forkBSess["nativeSession"].(map[string]any)["id"].(string)

	svc.mu.Lock()
	ws1RT := svc.sessionRoutes["r9-01-B"].runtime
	svc.mu.Unlock()

	// Conflicting ordinary session.create(B) in same workspace, other workspace,
	// and with explicit nativeSession ID must all return CONFLICT without
	// mutating StreamID or destroying the live fork attachment!
	for _, tc := range []struct {
		name   string
		params map[string]any
	}{
		{
			name: "same_workspace_ordinary",
			params: map[string]any{
				"sessionId": "r9-01-B", "workspace": map[string]any{"cwd": ws1, "roots": []string{ws1}}, "config": map[string]any{},
			},
		},
		{
			name: "other_workspace_ordinary",
			params: map[string]any{
				"sessionId": "r9-01-B", "workspace": map[string]any{"cwd": ws2, "roots": []string{ws2}}, "config": map[string]any{},
			},
		},
		{
			name: "same_workspace_with_native_id",
			params: map[string]any{
				"sessionId":     "r9-01-B",
				"workspace":     map[string]any{"cwd": ws1, "roots": []string{ws1}},
				"nativeSession": map[string]any{"id": forkBNative},
				"config":        map[string]any{},
			},
		},
	} {
		_, cErr := call(proxysdk.MethodSessionCreate, tc.params)
		if cErr == nil {
			t.Fatalf("%s: expected CONFLICT for session.create on live forked session, got nil", tc.name)
		}
		if data, ok := cErr.Data.(proxysdk.JSONRPCErrorData); !ok || data.DomainCode != proxysdk.DomainConflict {
			t.Fatalf("%s: expected CONFLICT, got %#v", tc.name, cErr)
		}
		rec := ws1RT.adapter.registry.Get("r9-01-B")
		if rec == nil || rec.StreamID != forkBStream || rec.NativeSessionID != forkBNative {
			t.Fatalf("%s: registry entry mutated/destroyed: got %#v, want stream=%s native=%s", tc.name, rec, forkBStream, forkBNative)
		}
		svc.mu.Lock()
		rtEntry := svc.sessionRoutes["r9-01-B"]
		svc.mu.Unlock()
		if rtEntry == nil || rtEntry.streamID != forkBStream {
			t.Fatalf("%s: sessionRoutes entry mutated/destroyed: got %#v", tc.name, rtEntry)
		}
	}

	// session.get(B) MUST succeed with original fork stream and native ID.
	gotB, errObj := call(proxysdk.MethodSessionGet, map[string]any{"sessionId": "r9-01-B"})
	if errObj != nil {
		t.Fatalf("session.get(B) failed after conflicting creates: %#v", errObj)
	}
	if gotB["session"].(map[string]any)["streamId"] != forkBStream {
		t.Fatalf("session.get(B) stream=%v, want %s", gotB["session"].(map[string]any)["streamId"], forkBStream)
	}

	// session.close(B) MUST succeed on original fork stream.
	if _, errObj := call(proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "r9-01-B", "streamId": forkBStream,
	}); errObj != nil {
		t.Fatalf("session.close(B) failed on original fork stream: %#v", errObj)
	}

	// After clean close, ordinary session.create(B) succeeds with a new stream.
	recreatedB, errObj := call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r9-01-B", "workspace": map[string]any{"cwd": ws1, "roots": []string{ws1}}, "config": map[string]any{},
	})
	if errObj != nil {
		t.Fatalf("ordinary session.create(B) after close failed: %#v", errObj)
	}
	if recreatedB["session"].(map[string]any)["streamId"] == forkBStream {
		t.Fatalf("expected distinct streamId after close+create")
	}

	eventsMu.Lock()
	traceSnap := append([]map[string]any(nil), wireTrace...)
	eventsMu.Unlock()
	dumpConformanceFixture("zcode_r9_p1r901_conflict_create_live_fork", map[string]any{
		"trace": traceSnap,
	})
}

// P1-R9-02: Buffered notifications for a closed session/stream must be purged
// before session.close responds and NEVER flushed to the wire when an in-flight
// fork retry holding the child's notification hold later unwinds.
func TestR9_P1R902_ZcodeBufferedChildNotificationsDroppedAfterClose(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tmp := t.TempDir()
	ws1 := filepath.Join(tmp, "ws1")
	_ = os.MkdirAll(ws1, 0o755)
	fakeEntry := filepath.Join(tmp, "fake-zcode.cjs")
	_ = os.WriteFile(fakeEntry, []byte("// fake\n"), 0o644)

	env := BuildAppServerEnvironment(os.Environ(), tmp, tmp)
	env["GO_WANT_FAKE_ZCODE"] = "1"
	env["ZCODE_FAKE_MODE"] = "normal"

	var (
		notifMu   sync.Mutex
		notifs    []map[string]any
		notifCh   = make(chan map[string]any, 128)
		eventsMu  sync.Mutex
		wireTrace []map[string]any
		reqSeq    int
	)
	recordWire := func(kind string, frame map[string]any) {
		eventsMu.Lock()
		wireTrace = append(wireTrace, map[string]any{"kind": kind, "frame": frame})
		eventsMu.Unlock()
	}

	svc := NewSharedService(SharedServiceOptions{
		RuntimeBin:         fakeEntry,
		NodeBin:            exe,
		ExtraArgs:          []string{"-test.run=^TestHelperProcess$", "--"},
		DataDir:            filepath.Join(tmp, "data"),
		CatalogWorkspace:   filepath.Join(tmp, "catalog"),
		Env:                env,
		DisableIdleParking: true,
		Emit: func(method string, params any) {
			b, _ := proxysdk.MarshalCompactJSON(params)
			var pm map[string]any
			_ = json.Unmarshal(b, &pm)
			ev := map[string]any{"jsonrpc": "2.0", "method": method, "params": pm}
			notifMu.Lock()
			notifs = append(notifs, ev)
			notifMu.Unlock()
			recordWire("notification", ev)
			select {
			case notifCh <- ev:
			default:
			}
		},
	})
	t.Cleanup(func() { _ = svc.Close() })

	call := func(method string, params map[string]any) (map[string]any, *proxysdk.JSONRPCErrorObject) {
		eventsMu.Lock()
		reqSeq++
		id := fmt.Sprintf("r9-02-%d", reqSeq)
		eventsMu.Unlock()
		rawP, _ := proxysdk.MarshalCompactJSON(params)
		recordWire("request", map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
		var res any
		var rerr error
		_ = svc.Dispatch(context.Background(), proxysdk.WireRequest{
			ID:     id,
			Method: method,
			Params: rawP,
		}, func(r any, e error) {
			res = r
			rerr = e
			if e != nil {
				rpcErr := ErrorMapper(e)
				eb, _ := proxysdk.MarshalCompactJSON(rpcErr)
				var em map[string]any
				_ = json.Unmarshal(eb, &em)
				recordWire("response", map[string]any{"jsonrpc": "2.0", "id": id, "error": em})
				return
			}
			b, _ := proxysdk.MarshalCompactJSON(r)
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			recordWire("response", map[string]any{"jsonrpc": "2.0", "id": id, "result": m})
		})
		if rerr != nil {
			rpcErr := ErrorMapper(rerr)
			return nil, &rpcErr
		}
		b, _ := proxysdk.MarshalCompactJSON(res)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		return m, nil
	}

	waitForTurnDone := func(sid string) bool {
		deadline := time.After(5 * time.Second)
		notifMu.Lock()
		for _, n := range notifs {
			if n["method"] == proxysdk.NotifyTurnCompleted && n["params"].(map[string]any)["sessionId"] == sid {
				notifMu.Unlock()
				return true
			}
		}
		notifMu.Unlock()
		for {
			select {
			case n := <-notifCh:
				if n["method"] == proxysdk.NotifyTurnCompleted && n["params"].(map[string]any)["sessionId"] == sid {
					return true
				}
			case <-deadline:
				return false
			}
		}
	}

	if _, errObj := call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}); errObj != nil {
		t.Fatalf("initialize: %#v", errObj)
	}
	resA, errObj := call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r9-02-A", "workspace": map[string]any{"cwd": ws1, "roots": []string{ws1}}, "config": map[string]any{},
	})
	if errObj != nil {
		t.Fatalf("create A: %#v", errObj)
	}
	streamA := resA["session"].(map[string]any)["streamId"].(string)
	if _, errObj := call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "r9-02-A", "streamId": streamA, "turnId": "tA-1",
		"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
	}); errObj != nil {
		t.Fatalf("turn.start A: %#v", errObj)
	}
	if !waitForTurnDone("r9-02-A") {
		t.Fatalf("timed out waiting for A turn.completed")
	}

	bCreateParams := map[string]any{
		"sessionId": "r9-02-B", "workspace": map[string]any{"cwd": ws1, "roots": []string{ws1}}, "config": map[string]any{},
	}
	bRes, errObj := call(proxysdk.MethodSessionCreate, bCreateParams)
	if errObj != nil {
		t.Fatalf("create B: %#v", errObj)
	}
	bStream := bRes["session"].(map[string]any)["streamId"].(string)

	svc.mu.Lock()
	ws1RT := svc.sessionRoutes["r9-02-B"].runtime
	svc.mu.Unlock()

	// 1. Pause an idempotent session.create retry before publication so it holds session:r9-02-B!
	var (
		hookMu         sync.Mutex
		pauseCreate    = true
		createPausedCh = make(chan struct{})
		releaseCreate  = make(chan struct{})
	)
	svc.mu.Lock()
	svc.beforePublishRoute = func(method, sid string) {
		hookMu.Lock()
		shouldPause := pauseCreate && method == proxysdk.MethodSessionCreate && sid == "r9-02-B"
		if shouldPause {
			pauseCreate = false
		}
		hookMu.Unlock()
		if shouldPause {
			close(createPausedCh)
			<-releaseCreate
		}
	}
	svc.mu.Unlock()

	createRetryErrCh := make(chan *proxysdk.JSONRPCErrorObject, 1)
	go func() {
		_, e := call(proxysdk.MethodSessionCreate, bCreateParams)
		createRetryErrCh <- e
	}()
	<-createPausedCh

	// 2. Start and complete a turn on B while its notifications remain buffered under the hold!
	if _, errObj := call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "r9-02-B", "streamId": bStream, "turnId": "tB-1",
		"input": []map[string]any{{"type": "text", "text": "buffered turn on B"}}, "config": map[string]any{},
	}); errObj != nil {
		t.Fatalf("turn.start B: %#v", errObj)
	}
	// Wait until B completes internally (StateIdleOwned) and notifications are buffered.
	deadline := time.Now().Add(5 * time.Second)
	bufferedCount := 0
	for time.Now().Before(deadline) {
		rec := ws1RT.adapter.registry.Get("r9-02-B")
		svc.holdMu.Lock()
		if h := svc.holds["session:r9-02-B"]; h != nil {
			bufferedCount = len(h.buffer)
		}
		svc.holdMu.Unlock()
		if rec != nil && rec.State == StateIdleOwned && bufferedCount > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if bufferedCount == 0 {
		t.Fatalf("expected notifications for r9-02-B to be buffered while retry held session:r9-02-B")
	}

	// 3. Close B successfully!
	if _, errObj := call(proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "r9-02-B", "streamId": bStream,
	}); errObj != nil {
		t.Fatalf("session.close(B) failed: %#v", errObj)
	}

	eventsMu.Lock()
	traceIdxAtClose := len(wireTrace)
	eventsMu.Unlock()

	// 4. Release the paused create retry -> MUST return SESSION_STALE and flush ZERO B notifications!
	close(releaseCreate)
	retryErr := <-createRetryErrCh
	if retryErr == nil {
		t.Fatalf("expected SESSION_STALE from released create retry, got nil")
	}
	if data, ok := retryErr.Data.(proxysdk.JSONRPCErrorData); !ok || data.DomainCode != proxysdk.DomainSessionStale {
		t.Fatalf("expected SESSION_STALE, got %#v", retryErr)
	}

	eventsMu.Lock()
	traceSnap := append([]map[string]any(nil), wireTrace...)
	eventsMu.Unlock()
	for i := traceIdxAtClose; i < len(traceSnap); i++ {
		if traceSnap[i]["kind"] == "notification" {
			frame := traceSnap[i]["frame"].(map[string]any)
			pm, _ := frame["params"].(map[string]any)
			if pm["sessionId"] == "r9-02-B" {
				t.Fatalf("post-close notification escaped for closed session r9-02-B: %#v", frame)
			}
		}
	}

	dumpConformanceFixture("zcode_r9_p1r902_buffered_notifs_after_close", map[string]any{
		"trace": traceSnap,
	})
}

// P1-R9-03: Publication validation and wire response emission are atomically
// fenced per session across session.create, session.fork, session.get, and
// session.close so a delayed response can NEVER emit stale success after
// close+recreate (verified both via delayed respond fencing and via a full
// proxysdk.RunServer NDJSON round-trip under real TS HostProtocolValidator).
func TestR9_P1R903_ZcodeWireCommitFencePreventsStaleResponseAfterCloseAndRecreate(t *testing.T) {
	t.Run("delayed_respond_fences_close_and_recreate", func(t *testing.T) {
		exe, err := os.Executable()
		if err != nil {
			t.Fatalf("os.Executable: %v", err)
		}
		tmp := t.TempDir()
		ws1 := filepath.Join(tmp, "ws1")
		ws2 := filepath.Join(tmp, "ws2")
		_ = os.MkdirAll(ws1, 0o755)
		_ = os.MkdirAll(ws2, 0o755)
		fakeEntry := filepath.Join(tmp, "fake-zcode.cjs")
		_ = os.WriteFile(fakeEntry, []byte("// fake\n"), 0o644)

		env := BuildAppServerEnvironment(os.Environ(), tmp, tmp)
		env["GO_WANT_FAKE_ZCODE"] = "1"
		env["ZCODE_FAKE_MODE"] = "normal"

		var (
			notifMu   sync.Mutex
			notifs    []map[string]any
			notifCh   = make(chan map[string]any, 128)
			eventsMu  sync.Mutex
			wireTrace []map[string]any
			reqSeq    int
		)
		recordWire := func(kind string, frame map[string]any) {
			eventsMu.Lock()
			wireTrace = append(wireTrace, map[string]any{"kind": kind, "frame": frame})
			eventsMu.Unlock()
		}

		svc := NewSharedService(SharedServiceOptions{
			RuntimeBin:         fakeEntry,
			NodeBin:            exe,
			ExtraArgs:          []string{"-test.run=^TestHelperProcess$", "--"},
			DataDir:            filepath.Join(tmp, "data"),
			CatalogWorkspace:   filepath.Join(tmp, "catalog"),
			Env:                env,
			DisableIdleParking: true,
			Emit: func(method string, params any) {
				b, _ := proxysdk.MarshalCompactJSON(params)
				var pm map[string]any
				_ = json.Unmarshal(b, &pm)
				ev := map[string]any{"jsonrpc": "2.0", "method": method, "params": pm}
				notifMu.Lock()
				notifs = append(notifs, ev)
				notifMu.Unlock()
				recordWire("notification", ev)
				select {
				case notifCh <- ev:
				default:
				}
			},
		})
		t.Cleanup(func() { _ = svc.Close() })

		callWithRespondHook := func(method string, params map[string]any, onBeforeWrite func()) (map[string]any, *proxysdk.JSONRPCErrorObject) {
			eventsMu.Lock()
			reqSeq++
			id := fmt.Sprintf("r9-03a-%d", reqSeq)
			eventsMu.Unlock()
			rawP, _ := proxysdk.MarshalCompactJSON(params)
			recordWire("request", map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
			var res any
			var rerr error
			_ = svc.Dispatch(context.Background(), proxysdk.WireRequest{
				ID:     id,
				Method: method,
				Params: rawP,
			}, func(r any, e error) {
				if onBeforeWrite != nil {
					onBeforeWrite()
				}
				res = r
				rerr = e
				if e != nil {
					rpcErr := ErrorMapper(e)
					eb, _ := proxysdk.MarshalCompactJSON(rpcErr)
					var em map[string]any
					_ = json.Unmarshal(eb, &em)
					recordWire("response", map[string]any{"jsonrpc": "2.0", "id": id, "error": em})
					return
				}
				b, _ := proxysdk.MarshalCompactJSON(r)
				var m map[string]any
				_ = json.Unmarshal(b, &m)
				recordWire("response", map[string]any{"jsonrpc": "2.0", "id": id, "result": m})
			})
			if rerr != nil {
				rpcErr := ErrorMapper(rerr)
				return nil, &rpcErr
			}
			b, _ := proxysdk.MarshalCompactJSON(res)
			var m map[string]any
			_ = json.Unmarshal(b, &m)
			return m, nil
		}
		call := func(method string, params map[string]any) (map[string]any, *proxysdk.JSONRPCErrorObject) {
			return callWithRespondHook(method, params, nil)
		}

		waitForTurnDone := func(sid string) bool {
			deadline := time.After(5 * time.Second)
			notifMu.Lock()
			for _, n := range notifs {
				if n["method"] == proxysdk.NotifyTurnCompleted && n["params"].(map[string]any)["sessionId"] == sid {
					notifMu.Unlock()
					return true
				}
			}
			notifMu.Unlock()
			for {
				select {
				case n := <-notifCh:
					if n["method"] == proxysdk.NotifyTurnCompleted && n["params"].(map[string]any)["sessionId"] == sid {
						return true
					}
				case <-deadline:
					return false
				}
			}
		}

		if _, errObj := call(proxysdk.MethodInitialize, map[string]any{
			"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
			"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
		}); errObj != nil {
			t.Fatalf("initialize: %#v", errObj)
		}
		resA, errObj := call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r9-03-A", "workspace": map[string]any{"cwd": ws1, "roots": []string{ws1}}, "config": map[string]any{},
		})
		if errObj != nil {
			t.Fatalf("create A: %#v", errObj)
		}
		streamA := resA["session"].(map[string]any)["streamId"].(string)
		if _, errObj := call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "r9-03-A", "streamId": streamA, "turnId": "tA-1",
			"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
		}); errObj != nil {
			t.Fatalf("turn.start A: %#v", errObj)
		}
		if !waitForTurnDone("r9-03-A") {
			t.Fatalf("timed out waiting for A turn.completed")
		}

		forkParams := map[string]any{
			"sourceSessionId": "r9-03-A",
			"sourceStreamId":  streamA,
			"sessionId":       "r9-03-B",
			"anchor":          map[string]any{"type": "head"},
		}
		// Pause initial session.fork AFTER publication validation succeeds, INSIDE respond!
		respPaused := make(chan struct{})
		releaseResp := make(chan struct{})
		type forkResult struct {
			res map[string]any
			err *proxysdk.JSONRPCErrorObject
		}
		forkDone := make(chan forkResult, 1)
		go func() {
			r, e := callWithRespondHook(proxysdk.MethodSessionFork, forkParams, func() {
				close(respPaused)
				<-releaseResp
			})
			forkDone <- forkResult{res: r, err: e}
		}()
		<-respPaused

		// Attempt session.get(B) concurrently: MUST block behind sessionCommitLock(B)
		// until fork writes its response to the wire!
		getDone := make(chan *proxysdk.JSONRPCErrorObject, 1)
		go func() {
			_, e := call(proxysdk.MethodSessionGet, map[string]any{
				"sessionId": "r9-03-B",
			})
			getDone <- e
		}()
		select {
		case gerr := <-getDone:
			t.Fatalf("session.get(B) overtook paused in-flight fork respond! err=%#v", gerr)
		case <-time.After(60 * time.Millisecond):
		}

		// Release paused fork respond -> fork response writes FIRST, then get writes SECOND!
		close(releaseResp)
		fr := <-forkDone
		if fr.err != nil {
			t.Fatalf("fork A -> B failed: %#v", fr.err)
		}
		forkBStream := fr.res["session"].(map[string]any)["streamId"].(string)
		if gerr := <-getDone; gerr != nil {
			t.Fatalf("session.get(B) failed: %#v", gerr)
		}
		if _, cerr := call(proxysdk.MethodSessionClose, map[string]any{
			"sessionId": "r9-03-B", "streamId": forkBStream,
		}); cerr != nil {
			t.Fatalf("session.close(B) failed: %#v", cerr)
		}

		// Recreate B in ws2 and verify session.get(B) matches ws2 cleanly!
		recreatedB, errObj := call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r9-03-B", "workspace": map[string]any{"cwd": ws2, "roots": []string{ws2}}, "config": map[string]any{},
		})
		if errObj != nil {
			t.Fatalf("recreate B in ws2: %#v", errObj)
		}
		ws2Stream := recreatedB["session"].(map[string]any)["streamId"].(string)

		// Same delayed-respond fence check for session.create retry!
		createRespPaused := make(chan struct{})
		createReleaseResp := make(chan struct{})
		createRetryDone := make(chan *proxysdk.JSONRPCErrorObject, 1)
		go func() {
			_, e := callWithRespondHook(proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": "r9-03-B", "workspace": map[string]any{"cwd": ws2, "roots": []string{ws2}}, "config": map[string]any{},
			}, func() {
				close(createRespPaused)
				<-createReleaseResp
			})
			createRetryDone <- e
		}()
		<-createRespPaused

		close2Done := make(chan *proxysdk.JSONRPCErrorObject, 1)
		go func() {
			_, e := call(proxysdk.MethodSessionClose, map[string]any{
				"sessionId": "r9-03-B", "streamId": ws2Stream,
			})
			close2Done <- e
		}()
		select {
		case cerr := <-close2Done:
			t.Fatalf("session.close(B) overtook paused in-flight create respond! err=%#v", cerr)
		case <-time.After(60 * time.Millisecond):
		}

		close(createReleaseResp)
		if cerr := <-createRetryDone; cerr != nil {
			t.Fatalf("create retry failed: %#v", cerr)
		}
		if cerr := <-close2Done; cerr != nil {
			t.Fatalf("second session.close(B) failed: %#v", cerr)
		}

		ws1B, errObj := call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r9-03-B", "workspace": map[string]any{"cwd": ws1, "roots": []string{ws1}}, "config": map[string]any{},
		})
		if errObj != nil {
			t.Fatalf("recreate B in ws1: %#v", errObj)
		}
		ws1Stream := ws1B["session"].(map[string]any)["streamId"].(string)
		gotB, errObj := call(proxysdk.MethodSessionGet, map[string]any{"sessionId": "r9-03-B"})
		if errObj != nil || gotB["session"].(map[string]any)["streamId"] != ws1Stream {
			t.Fatalf("expected session.get(B) stream=%s, got %#v err=%#v", ws1Stream, gotB, errObj)
		}

		eventsMu.Lock()
		traceSnap := append([]map[string]any(nil), wireTrace...)
		eventsMu.Unlock()
		dumpConformanceFixture("zcode_r9_p1r903_wire_fence_delayed_respond", map[string]any{
			"trace": traceSnap,
		})
	})

	t.Run("runserver_ndjson_full_roundtrip", func(t *testing.T) {
		exe, err := os.Executable()
		if err != nil {
			t.Fatalf("os.Executable: %v", err)
		}
		tmp := t.TempDir()
		ws1 := filepath.Join(tmp, "ws1")
		ws2 := filepath.Join(tmp, "ws2")
		_ = os.MkdirAll(ws1, 0o755)
		_ = os.MkdirAll(ws2, 0o755)
		fakeEntry := filepath.Join(tmp, "fake-zcode.cjs")
		_ = os.WriteFile(fakeEntry, []byte("// fake\n"), 0o644)

		env := BuildAppServerEnvironment(os.Environ(), tmp, tmp)
		env["GO_WANT_FAKE_ZCODE"] = "1"
		env["ZCODE_FAKE_MODE"] = "normal"

		inR, inW := io.Pipe()
		outR, outW := io.Pipe()

		svcReady := make(chan struct{})
		serverDone := make(chan int, 1)
		go func() {
			code := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
				Tag:             "zcode-r9-test",
				ErrorMapper:     ErrorMapper,
				BarrierMethods:  BarrierMethods,
				OvertakeMethods: OvertakeMethods,
				LaneKey:         LaneKey,
				Input:           inR,
				Output:          outW,
				Stderr:          io.Discard,
				CreateHandler: func(_ proxysdk.NotificationSink, emitImmediate proxysdk.NotificationSink) (proxysdk.Handler, error) {
					svc := NewSharedService(SharedServiceOptions{
						RuntimeBin:         fakeEntry,
						NodeBin:            exe,
						ExtraArgs:          []string{"-test.run=^TestHelperProcess$", "--"},
						DataDir:            filepath.Join(tmp, "data"),
						CatalogWorkspace:   filepath.Join(tmp, "catalog"),
						Env:                env,
						DisableIdleParking: true,
						Emit:               emitImmediate,
					})
					close(svcReady)
					return svc, nil
				},
			})
			_ = outW.Close()
			serverDone <- code
		}()
		<-svcReady

		var (
			wireMu    sync.Mutex
			wireTrace []map[string]any
			respChans = make(map[string]chan map[string]any)
			notifCh   = make(chan map[string]any, 128)
			writeMu   sync.Mutex
			reqSeq    int
		)

		readerDone := make(chan struct{})
		go func() {
			defer close(readerDone)
			sc := bufio.NewScanner(outR)
			sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
			for sc.Scan() {
				line := sc.Text()
				var msg map[string]any
				if err := json.Unmarshal([]byte(line), &msg); err != nil {
					continue
				}
				if id, hasID := msg["id"].(string); hasID && id != "" {
					wireMu.Lock()
					wireTrace = append(wireTrace, map[string]any{"kind": "response", "frame": msg})
					ch := respChans[id]
					wireMu.Unlock()
					if ch != nil {
						ch <- msg
					}
				} else {
					wireMu.Lock()
					wireTrace = append(wireTrace, map[string]any{"kind": "notification", "frame": msg})
					wireMu.Unlock()
					select {
					case notifCh <- msg:
					default:
					}
				}
			}
		}()

		sendReq := func(method string, params map[string]any) (string, chan map[string]any) {
			wireMu.Lock()
			reqSeq++
			id := fmt.Sprintf("r9-ndjson-%d", reqSeq)
			ch := make(chan map[string]any, 1)
			respChans[id] = ch
			reqFrame := map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
			wireTrace = append(wireTrace, map[string]any{"kind": "request", "frame": reqFrame})
			wireMu.Unlock()

			raw, _ := proxysdk.MarshalCompactJSON(reqFrame)
			writeMu.Lock()
			_, _ = inW.Write(append(raw, '\n'))
			writeMu.Unlock()
			return id, ch
		}
		call := func(method string, params map[string]any) map[string]any {
			_, ch := sendReq(method, params)
			select {
			case resp := <-ch:
				return resp
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for %s response", method)
				return nil
			}
		}

		if r := call(proxysdk.MethodInitialize, map[string]any{
			"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
			"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
		}); r["error"] != nil {
			t.Fatalf("initialize failed: %#v", r)
		}
		resA := call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "nd-A", "workspace": map[string]any{"cwd": ws1, "roots": []string{ws1}}, "config": map[string]any{},
		})
		if resA["error"] != nil {
			t.Fatalf("create A failed: %#v", resA)
		}
		streamA := resA["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
		if r := call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "nd-A", "streamId": streamA, "turnId": "tA-1",
			"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
		}); r["error"] != nil {
			t.Fatalf("turn.start A failed: %#v", r)
		}
		turnDone := false
		deadline := time.After(5 * time.Second)
		for !turnDone {
			select {
			case n := <-notifCh:
				if n["method"] == proxysdk.NotifyTurnCompleted {
					turnDone = true
				}
			case <-deadline:
				t.Fatalf("timed out waiting for nd-A turn.completed")
			}
		}

		forkParams := map[string]any{
			"sourceSessionId": "nd-A",
			"sourceStreamId":  streamA,
			"sessionId":       "nd-B",
			"anchor":          map[string]any{"type": "head"},
		}
		forkRes := call(proxysdk.MethodSessionFork, forkParams)
		if forkRes["error"] != nil {
			t.Fatalf("fork nd-A -> nd-B failed: %#v", forkRes)
		}
		forkBStream := forkRes["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)

		// Duplicate fork targeting live nd-B MUST immediately return CONFLICT over NDJSON.
		dupForkResp := call(proxysdk.MethodSessionFork, forkParams)
		if dupForkResp["error"] == nil {
			t.Fatalf("expected CONFLICT error from duplicate NDJSON fork, got %#v", dupForkResp)
		}

		// Close nd-B and recreate nd-B in ws2, then verify session.get(nd-B).
		if r := call(proxysdk.MethodSessionClose, map[string]any{
			"sessionId": "nd-B", "streamId": forkBStream,
		}); r["error"] != nil {
			t.Fatalf("session.close(nd-B) failed: %#v", r)
		}
		ws2Res := call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "nd-B", "workspace": map[string]any{"cwd": ws2, "roots": []string{ws2}}, "config": map[string]any{},
		})
		if ws2Res["error"] != nil {
			t.Fatalf("recreate nd-B in ws2 failed: %#v", ws2Res)
		}
		ws2Stream := ws2Res["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)

		// session.get(nd-B) MUST return ws2Stream cleanly.
		gotB := call(proxysdk.MethodSessionGet, map[string]any{"sessionId": "nd-B"})
		if gotB["error"] != nil || gotB["result"].(map[string]any)["session"].(map[string]any)["streamId"] != ws2Stream {
			t.Fatalf("expected session.get(nd-B) stream=%s, got %#v", ws2Stream, gotB)
		}

		// Shutdown cleanly via NDJSON (zero deadlock!).
		if r := call(proxysdk.MethodShutdown, map[string]any{}); r["error"] != nil {
			t.Fatalf("shutdown failed: %#v", r)
		}
		_ = inW.Close()
		<-readerDone
		if code := <-serverDone; code != 0 {
			t.Fatalf("RunServer exited with code %d", code)
		}

		wireMu.Lock()
		traceSnap := append([]map[string]any(nil), wireTrace...)
		wireMu.Unlock()
		dumpConformanceFixture("zcode_r9_p1r903_runserver_ndjson_trace", map[string]any{
			"trace": traceSnap,
		})
	})
}

// P1-R10-01: Duplicate session.fork targeting an already-attached/live session B
// MUST return CONFLICT without resetting Host lifecycle/sequence tracking, both
// when overlapping an accepted child turn and when issued between two turns on B
// (with distinct native turn IDs), verified through real proxysdk.RunServer NDJSON
// and unmodified TS HostProtocolValidator.
func TestR10_P1_01_ZcodeDuplicateForkIntoLiveTargetPreservesHostLifecycle(t *testing.T) {
	runNDJSONScenario := func(t *testing.T, overlapActiveTurn bool, fixtureName string) {
		exe, err := os.Executable()
		if err != nil {
			t.Fatalf("os.Executable: %v", err)
		}
		tmp := t.TempDir()
		ws1 := filepath.Join(tmp, "ws1")
		_ = os.MkdirAll(ws1, 0o755)
		fakeEntry := filepath.Join(tmp, "fake-zcode.cjs")
		_ = os.WriteFile(fakeEntry, []byte("// fake\n"), 0o644)

		env := BuildAppServerEnvironment(os.Environ(), tmp, tmp)
		env["GO_WANT_FAKE_ZCODE"] = "1"
		env["ZCODE_FAKE_MODE"] = "normal"

		inR, inW := io.Pipe()
		outR, outW := io.Pipe()

		serverDone := make(chan int, 1)
		go func() {
			code := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
				Tag:             "zcode-r10-01",
				ErrorMapper:     ErrorMapper,
				BarrierMethods:  BarrierMethods,
				OvertakeMethods: OvertakeMethods,
				LaneKey:         LaneKey,
				Input:           inR,
				Output:          outW,
				Stderr:          io.Discard,
				CreateHandler: func(_ proxysdk.NotificationSink, emitImmediate proxysdk.NotificationSink) (proxysdk.Handler, error) {
					return NewSharedService(SharedServiceOptions{
						RuntimeBin:         fakeEntry,
						NodeBin:            exe,
						ExtraArgs:          []string{"-test.run=^TestHelperProcess$", "--"},
						DataDir:            filepath.Join(tmp, "data"),
						CatalogWorkspace:   filepath.Join(tmp, "catalog"),
						Env:                env,
						DisableIdleParking: true,
						Emit:               emitImmediate,
					}), nil
				},
			})
			_ = outW.Close()
			serverDone <- code
		}()

		var (
			wireMu    sync.Mutex
			wireTrace []map[string]any
			respChans = make(map[string]chan map[string]any)
			notifCh   = make(chan map[string]any, 256)
			writeMu   sync.Mutex
			reqSeq    int
		)
		readerDone := make(chan struct{})
		go func() {
			defer close(readerDone)
			sc := bufio.NewScanner(outR)
			sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
			for sc.Scan() {
				var msg map[string]any
				if err := json.Unmarshal([]byte(sc.Text()), &msg); err != nil {
					continue
				}
				if id, hasID := msg["id"].(string); hasID && id != "" {
					wireMu.Lock()
					wireTrace = append(wireTrace, map[string]any{"kind": "response", "frame": msg})
					ch := respChans[id]
					wireMu.Unlock()
					if ch != nil {
						ch <- msg
					}
				} else {
					wireMu.Lock()
					wireTrace = append(wireTrace, map[string]any{"kind": "notification", "frame": msg})
					wireMu.Unlock()
					select {
					case notifCh <- msg:
					default:
					}
				}
			}
		}()

		sendReq := func(method string, params map[string]any) chan map[string]any {
			wireMu.Lock()
			reqSeq++
			id := fmt.Sprintf("r10-01-%d", reqSeq)
			ch := make(chan map[string]any, 1)
			respChans[id] = ch
			reqFrame := map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
			wireTrace = append(wireTrace, map[string]any{"kind": "request", "frame": reqFrame})
			wireMu.Unlock()

			raw, _ := proxysdk.MarshalCompactJSON(reqFrame)
			writeMu.Lock()
			_, _ = inW.Write(append(raw, '\n'))
			writeMu.Unlock()
			return ch
		}
		call := func(method string, params map[string]any) map[string]any {
			ch := sendReq(method, params)
			select {
			case resp := <-ch:
				return resp
			case <-time.After(10 * time.Second):
				t.Fatalf("timed out waiting for %s response", method)
				return nil
			}
		}
		waitTurnDone := func(sid, turnID string) {
			deadline := time.After(5 * time.Second)
			for {
				select {
				case n := <-notifCh:
					pm, _ := n["params"].(map[string]any)
					if n["method"] == proxysdk.NotifyTurnCompleted && pm["sessionId"] == sid && pm["turnId"] == turnID {
						return
					}
				case <-deadline:
					t.Fatalf("timed out waiting for turn.completed on %s/%s", sid, turnID)
				}
			}
		}

		if r := call(proxysdk.MethodInitialize, map[string]any{
			"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
			"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
		}); r["error"] != nil {
			t.Fatalf("initialize: %#v", r)
		}
		resA := call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r10-A", "workspace": map[string]any{"cwd": ws1, "roots": []string{ws1}}, "config": map[string]any{},
		})
		if resA["error"] != nil {
			t.Fatalf("create A: %#v", resA)
		}
		streamA := resA["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
		if r := call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "r10-A", "streamId": streamA, "turnId": "tA-1",
			"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
		}); r["error"] != nil {
			t.Fatalf("turn.start A: %#v", r)
		}
		waitTurnDone("r10-A", "tA-1")

		forkParams := map[string]any{
			"sourceSessionId": "r10-A",
			"sourceStreamId":  streamA,
			"sessionId":       "r10-B",
			"anchor":          map[string]any{"type": "head"},
		}
		forkRes := call(proxysdk.MethodSessionFork, forkParams)
		if forkRes["error"] != nil {
			t.Fatalf("fork A -> B: %#v", forkRes)
		}
		streamB := forkRes["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)

		if overlapActiveTurn {
			// Trace 1: Duplicate fork overlapping an accepted active child turn on B.
			turnCh := sendReq(proxysdk.MethodTurnStart, map[string]any{
				"sessionId": "r10-B", "streamId": streamB, "turnId": "tB-1",
				"input": []map[string]any{{"type": "text", "text": "overlap turn"}}, "config": map[string]any{},
			})
			dupCh := sendReq(proxysdk.MethodSessionFork, forkParams)
			turnResp := <-turnCh
			if turnResp["error"] != nil {
				t.Fatalf("turn.start B failed: %#v", turnResp)
			}
			dupResp := <-dupCh
			errMap, _ := dupResp["error"].(map[string]any)
			dataMap, _ := errMap["data"].(map[string]any)
			if errMap == nil || dataMap["domainCode"] != string(proxysdk.DomainConflict) {
				t.Fatalf("expected CONFLICT for overlapping duplicate fork, got %#v", dupResp)
			}
			waitTurnDone("r10-B", "tB-1")
		} else {
			// Trace 2: Turn 1 on B completes, duplicate fork runs without closing B, then Turn 2 runs on B.
			if r := call(proxysdk.MethodTurnStart, map[string]any{
				"sessionId": "r10-B", "streamId": streamB, "turnId": "tB-1",
				"input": []map[string]any{{"type": "text", "text": "first turn on B"}}, "config": map[string]any{},
			}); r["error"] != nil {
				t.Fatalf("turn 1 on B failed: %#v", r)
			}
			waitTurnDone("r10-B", "tB-1")

			dupResp := call(proxysdk.MethodSessionFork, forkParams)
			errMap, _ := dupResp["error"].(map[string]any)
			dataMap, _ := errMap["data"].(map[string]any)
			if errMap == nil || dataMap["domainCode"] != string(proxysdk.DomainConflict) {
				t.Fatalf("expected CONFLICT for post-turn duplicate fork, got %#v", dupResp)
			}

			// Verify B is still live with its original streamId and runs Turn 2 with monotonic sequences!
			gotB := call(proxysdk.MethodSessionGet, map[string]any{"sessionId": "r10-B"})
			if gotB["error"] != nil || gotB["result"].(map[string]any)["session"].(map[string]any)["streamId"] != streamB {
				t.Fatalf("expected session.get(B) to preserve live stream %s, got %#v", streamB, gotB)
			}
			if r := call(proxysdk.MethodTurnStart, map[string]any{
				"sessionId": "r10-B", "streamId": streamB, "turnId": "tB-2",
				"input": []map[string]any{{"type": "text", "text": "second turn on B"}}, "config": map[string]any{},
			}); r["error"] != nil {
				t.Fatalf("turn 2 on B failed: %#v", r)
			}
			waitTurnDone("r10-B", "tB-2")
		}

		// Close B and verify sequence continuity on B across all emitted notifications.
		if r := call(proxysdk.MethodSessionClose, map[string]any{
			"sessionId": "r10-B", "streamId": streamB,
		}); r["error"] != nil {
			t.Fatalf("session.close(B) failed: %#v", r)
		}
		if r := call(proxysdk.MethodShutdown, map[string]any{}); r["error"] != nil {
			t.Fatalf("shutdown failed: %#v", r)
		}
		_ = inW.Close()
		<-readerDone
		if code := <-serverDone; code != 0 {
			t.Fatalf("RunServer exited with code %d", code)
		}

		wireMu.Lock()
		traceSnap := append([]map[string]any(nil), wireTrace...)
		wireMu.Unlock()

		expectedSeq := 1
		for _, item := range traceSnap {
			if item["kind"] != "notification" {
				continue
			}
			pm, _ := item["frame"].(map[string]any)["params"].(map[string]any)
			if pm["sessionId"] != "r10-B" {
				continue
			}
			seq := int(pm["sequence"].(float64))
			if seq != expectedSeq {
				t.Fatalf("r10-B sequence discontinuity: got %d, want %d", seq, expectedSeq)
			}
			expectedSeq++
		}
		if expectedSeq <= 2 {
			t.Fatalf("expected multiple live notifications on r10-B, got %d", expectedSeq-1)
		}
		dumpConformanceFixture(fixtureName, map[string]any{"trace": traceSnap})
	}

	t.Run("overlapping_accepted_child_turn", func(t *testing.T) {
		runNDJSONScenario(t, true, "zcode_r10_p1_01_overlap_turn")
	})
	t.Run("post_turn_then_second_turn_distinct_native_ids", func(t *testing.T) {
		runNDJSONScenario(t, false, "zcode_r10_p1_01_post_turn_second_turn")
	})
}

// P1-R10-02: If a workspace runtime crashes and is evicted while a new session C
// is paused before route publication, session.create(C) MUST reject publication
// with RUNTIME_ERROR, clean up the unpublished/quarantined attachment and any
// buffered crash notifications for C, and allow a subsequent session.create(C)
// + turn.start(C) to succeed cleanly on a fresh runtime.
func TestR10_P1_02_ZcodeExitedRuntimeCannotPublishSessionAndRecoversCleanly(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tmp := t.TempDir()
	ws1 := filepath.Join(tmp, "ws1")
	_ = os.MkdirAll(ws1, 0o755)
	fakeEntry := filepath.Join(tmp, "fake-zcode.cjs")
	_ = os.WriteFile(fakeEntry, []byte("// fake\n"), 0o644)
	crashOnceFile := filepath.Join(tmp, "crash-once.marker")

	env := BuildAppServerEnvironment(os.Environ(), tmp, tmp)
	env["GO_WANT_FAKE_ZCODE"] = "1"
	env["ZCODE_FAKE_MODE"] = "crash_mid_turn"
	env["ZCODE_FAKE_CRASH_ONCE_FILE"] = crashOnceFile
	env["ZCODE_FAKE_UNIQUE_NATIVE_IDS"] = "1"

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	var (
		svcPtr   *ZcodeSharedService
		svcReady = make(chan struct{})
	)
	serverDone := make(chan int, 1)
	go func() {
		code := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
			Tag:             "zcode-r10-02",
			ErrorMapper:     ErrorMapper,
			BarrierMethods:  BarrierMethods,
			OvertakeMethods: OvertakeMethods,
			LaneKey:         LaneKey,
			Input:           inR,
			Output:          outW,
			Stderr:          io.Discard,
			CreateHandler: func(_ proxysdk.NotificationSink, emitImmediate proxysdk.NotificationSink) (proxysdk.Handler, error) {
				svc := NewSharedService(SharedServiceOptions{
					RuntimeBin:         fakeEntry,
					NodeBin:            exe,
					ExtraArgs:          []string{"-test.run=^TestHelperProcess$", "--"},
					DataDir:            filepath.Join(tmp, "data"),
					CatalogWorkspace:   filepath.Join(tmp, "catalog"),
					Env:                env,
					DisableIdleParking: true,
					Emit:               emitImmediate,
				})
				svcPtr = svc
				close(svcReady)
				return svc, nil
			},
		})
		_ = outW.Close()
		serverDone <- code
	}()
	<-svcReady

	var (
		wireMu    sync.Mutex
		wireTrace []map[string]any
		respChans = make(map[string]chan map[string]any)
		notifCh   = make(chan map[string]any, 256)
		writeMu   sync.Mutex
		reqSeq    int
	)
	readerDone := make(chan struct{})
	go func() {
		defer close(readerDone)
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var msg map[string]any
			if err := json.Unmarshal([]byte(sc.Text()), &msg); err != nil {
				continue
			}
			if id, hasID := msg["id"].(string); hasID && id != "" {
				wireMu.Lock()
				wireTrace = append(wireTrace, map[string]any{"kind": "response", "frame": msg})
				ch := respChans[id]
				wireMu.Unlock()
				if ch != nil {
					ch <- msg
				}
			} else {
				wireMu.Lock()
				wireTrace = append(wireTrace, map[string]any{"kind": "notification", "frame": msg})
				wireMu.Unlock()
				select {
				case notifCh <- msg:
				default:
				}
			}
		}
	}()

	sendReq := func(method string, params map[string]any) chan map[string]any {
		wireMu.Lock()
		reqSeq++
		id := fmt.Sprintf("r10-02-%d", reqSeq)
		ch := make(chan map[string]any, 1)
		respChans[id] = ch
		reqFrame := map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
		wireTrace = append(wireTrace, map[string]any{"kind": "request", "frame": reqFrame})
		wireMu.Unlock()

		raw, _ := proxysdk.MarshalCompactJSON(reqFrame)
		writeMu.Lock()
		_, _ = inW.Write(append(raw, '\n'))
		writeMu.Unlock()
		return ch
	}
	call := func(method string, params map[string]any) map[string]any {
		ch := sendReq(method, params)
		select {
		case resp := <-ch:
			return resp
		case <-time.After(10 * time.Second):
			t.Fatalf("timed out waiting for %s response", method)
			return nil
		}
	}

	if r := call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}); r["error"] != nil {
		t.Fatalf("initialize: %#v", r)
	}

	// 1. Create session A in ws1.
	resA := call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r10-02-A", "workspace": map[string]any{"cwd": ws1, "roots": []string{ws1}}, "config": map[string]any{},
	})
	if resA["error"] != nil {
		t.Fatalf("create A: %#v", resA)
	}
	streamA := resA["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)

	svcPtr.mu.Lock()
	deadRT := svcPtr.sessionRoutes["r10-02-A"].runtime
	wsKey := deadRT.key
	svcPtr.mu.Unlock()

	// 2. Arm hook to pause session.create(C) immediately before route publication!
	var (
		hookMu    sync.Mutex
		pauseC    = true
		cPausedCh = make(chan struct{})
		releaseC  = make(chan struct{})
	)
	svcPtr.mu.Lock()
	svcPtr.beforePublishRoute = func(method, sid string) {
		hookMu.Lock()
		shouldPause := pauseC && method == proxysdk.MethodSessionCreate && sid == "r10-02-C"
		if shouldPause {
			pauseC = false
		}
		hookMu.Unlock()
		if shouldPause {
			close(cPausedCh)
			<-releaseC
		}
	}
	svcPtr.mu.Unlock()

	cCreateParams := map[string]any{
		"sessionId": "r10-02-C", "workspace": map[string]any{"cwd": ws1, "roots": []string{ws1}}, "config": map[string]any{},
	}
	cCh := sendReq(proxysdk.MethodSessionCreate, cCreateParams)
	<-cPausedCh

	// 3. Trigger crash_mid_turn on A in the same workspace and wait for runtime eviction!
	if r := call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "r10-02-A", "streamId": streamA, "turnId": "tA-crash",
		"input": []map[string]any{{"type": "text", "text": "crash runtime"}}, "config": map[string]any{},
	}); r["error"] != nil {
		t.Fatalf("turn.start A crash trigger: %#v", r)
	}

	// Wait for turn.failed on A AND workspace runtime eviction.
	turnFailed := false
	evicted := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && (!turnFailed || !evicted) {
		select {
		case n := <-notifCh:
			pm, _ := n["params"].(map[string]any)
			if n["method"] == proxysdk.NotifyTurnFailed && pm["sessionId"] == "r10-02-A" {
				turnFailed = true
			}
		case <-time.After(15 * time.Millisecond):
		}
		svcPtr.mu.Lock()
		_, stillPresent := svcPtr.workspaceRuntimes[wsKey]
		evicted = !stillPresent && deadRT.exited
		svcPtr.mu.Unlock()
	}
	if !turnFailed || !evicted {
		t.Fatalf("expected crash turn.failed (%v) and runtime eviction (%v)", turnFailed, evicted)
	}

	// 4. Release C's paused publication -> MUST fail with RUNTIME_ERROR (NOT idle!)
	//    and leave ZERO route, ZERO quarantined registry entry, and ZERO leaked notifications!
	close(releaseC)
	cResp1 := <-cCh
	errMap, _ := cResp1["error"].(map[string]any)
	dataMap, _ := errMap["data"].(map[string]any)
	if errMap == nil || dataMap["domainCode"] != string(proxysdk.DomainRuntimeError) {
		t.Fatalf("expected RUNTIME_ERROR for C publication on exited runtime, got %#v", cResp1)
	}
	svcPtr.mu.Lock()
	cRoute := svcPtr.sessionRoutes["r10-02-C"]
	svcPtr.mu.Unlock()
	if cRoute != nil {
		t.Fatalf("expected zero route for failed C publication, got %#v", cRoute)
	}
	if rec := deadRT.adapter.registry.Get("r10-02-C"); rec != nil {
		t.Fatalf("expected zero lingering quarantined entry for C on dead runtime, got %#v", rec)
	}

	// 5. Subsequent session.create(C) MUST succeed cleanly as idle on a fresh runtime and run a turn!
	cResp2 := call(proxysdk.MethodSessionCreate, cCreateParams)
	if cResp2["error"] != nil {
		t.Fatalf("recovery session.create(C) failed: %#v", cResp2)
	}
	cSess := cResp2["result"].(map[string]any)["session"].(map[string]any)
	if cSess["state"] != "idle" {
		t.Fatalf("expected fresh C state=idle, got %#v", cSess)
	}
	streamC := cSess["streamId"].(string)

	svcPtr.mu.Lock()
	freshRT := svcPtr.sessionRoutes["r10-02-C"].runtime
	svcPtr.mu.Unlock()
	if freshRT == deadRT {
		t.Fatalf("expected C to attach to a fresh workspace runtime, not the exited runtime")
	}

	if r := call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "r10-02-C", "streamId": streamC, "turnId": "tC-1",
		"input": []map[string]any{{"type": "text", "text": "healthy turn on fresh runtime"}}, "config": map[string]any{},
	}); r["error"] != nil {
		t.Fatalf("turn.start(C) on fresh runtime failed: %#v", r)
	}
	cCompleted := false
	tDeadline := time.After(5 * time.Second)
	for !cCompleted {
		select {
		case n := <-notifCh:
			pm, _ := n["params"].(map[string]any)
			if n["method"] == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r10-02-C" && pm["turnId"] == "tC-1" {
				cCompleted = true
			}
		case <-tDeadline:
			t.Fatalf("timed out waiting for turn.completed on recovered r10-02-C")
		}
	}

	if r := call(proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "r10-02-C", "streamId": streamC,
	}); r["error"] != nil {
		t.Fatalf("session.close(C) failed: %#v", r)
	}
	if r := call(proxysdk.MethodShutdown, map[string]any{}); r["error"] != nil {
		t.Fatalf("shutdown failed: %#v", r)
	}
	_ = inW.Close()
	<-readerDone
	if code := <-serverDone; code != 0 {
		t.Fatalf("RunServer exited with code %d", code)
	}

	wireMu.Lock()
	traceSnap := append([]map[string]any(nil), wireTrace...)
	wireMu.Unlock()
	dumpConformanceFixture("zcode_r10_p1_02_exited_runtime_publish", map[string]any{
		"trace": traceSnap,
	})
}

// Helper for Round 11 RunServer NDJSON tests.
type r11NDJSONHarness struct {
	t          *testing.T
	svc        *ZcodeSharedService
	inW        *io.PipeWriter
	readerDone chan struct{}
	serverDone chan int
	wireMu     sync.Mutex
	wireTrace  []map[string]any
	respChans  map[string]chan map[string]any
	notifCh    chan map[string]any
	writeMu    sync.Mutex
	reqSeq     int
	ws1        string
	dataDir    string
}

func startR11NDJSONServer(t *testing.T, mode string, extraEnv map[string]string) *r11NDJSONHarness {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tmp := t.TempDir()
	ws1 := filepath.Join(tmp, "ws1")
	dataDir := filepath.Join(tmp, "data")
	_ = os.MkdirAll(ws1, 0o755)
	fakeEntry := filepath.Join(tmp, "fake-zcode.cjs")
	_ = os.WriteFile(fakeEntry, []byte("// fake\n"), 0o644)

	env := BuildAppServerEnvironment(os.Environ(), tmp, tmp)
	env["GO_WANT_FAKE_ZCODE"] = "1"
	env["ZCODE_FAKE_MODE"] = mode
	env["ZCODE_FAKE_UNIQUE_NATIVE_IDS"] = "1"
	for k, v := range extraEnv {
		env[k] = v
	}

	inR, inW := io.Pipe()
	outR, outW := io.Pipe()

	h := &r11NDJSONHarness{
		t:          t,
		inW:        inW,
		readerDone: make(chan struct{}),
		serverDone: make(chan int, 1),
		respChans:  make(map[string]chan map[string]any),
		notifCh:    make(chan map[string]any, 256),
		ws1:        ws1,
		dataDir:    dataDir,
	}

	svcReady := make(chan struct{})
	go func() {
		code := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
			Tag:             "zcode-r11-test",
			ErrorMapper:     ErrorMapper,
			BarrierMethods:  BarrierMethods,
			OvertakeMethods: OvertakeMethods,
			LaneKey:         LaneKey,
			Input:           inR,
			Output:          outW,
			Stderr:          io.Discard,
			CreateHandler: func(_ proxysdk.NotificationSink, emitImmediate proxysdk.NotificationSink) (proxysdk.Handler, error) {
				svc := NewSharedService(SharedServiceOptions{
					RuntimeBin:         fakeEntry,
					NodeBin:            exe,
					ExtraArgs:          []string{"-test.run=^TestHelperProcess$", "--"},
					DataDir:            dataDir,
					CatalogWorkspace:   filepath.Join(tmp, "catalog"),
					Env:                env,
					DisableIdleParking: true,
					Emit:               emitImmediate,
				})
				h.svc = svc
				close(svcReady)
				return svc, nil
			},
		})
		_ = outW.Close()
		h.serverDone <- code
	}()
	<-svcReady

	go func() {
		defer close(h.readerDone)
		sc := bufio.NewScanner(outR)
		sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var msg map[string]any
			if err := json.Unmarshal([]byte(sc.Text()), &msg); err != nil {
				continue
			}
			if id, hasID := msg["id"].(string); hasID && id != "" {
				h.wireMu.Lock()
				h.wireTrace = append(h.wireTrace, map[string]any{"kind": "response", "frame": msg})
				ch := h.respChans[id]
				h.wireMu.Unlock()
				if ch != nil {
					ch <- msg
				}
			} else {
				h.wireMu.Lock()
				h.wireTrace = append(h.wireTrace, map[string]any{"kind": "notification", "frame": msg})
				h.wireMu.Unlock()
				select {
				case h.notifCh <- msg:
				default:
				}
			}
		}
	}()

	if r := h.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}); r["error"] != nil {
		t.Fatalf("initialize: %#v", r)
	}
	return h
}

func (h *r11NDJSONHarness) sendReq(method string, params map[string]any) chan map[string]any {
	h.wireMu.Lock()
	h.reqSeq++
	id := fmt.Sprintf("r11-%d", h.reqSeq)
	ch := make(chan map[string]any, 1)
	h.respChans[id] = ch
	reqFrame := map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
	h.wireTrace = append(h.wireTrace, map[string]any{"kind": "request", "frame": reqFrame})
	h.wireMu.Unlock()

	raw, _ := proxysdk.MarshalCompactJSON(reqFrame)
	h.writeMu.Lock()
	_, _ = h.inW.Write(append(raw, '\n'))
	h.writeMu.Unlock()
	return ch
}

func (h *r11NDJSONHarness) call(method string, params map[string]any) map[string]any {
	ch := h.sendReq(method, params)
	select {
	case resp := <-ch:
		return resp
	case <-time.After(10 * time.Second):
		h.t.Fatalf("timed out waiting for %s response", method)
		return nil
	}
}

func (h *r11NDJSONHarness) waitNotif(match func(method string, pm map[string]any) bool, desc string) map[string]any {
	deadline := time.After(5 * time.Second)
	for {
		select {
		case n := <-h.notifCh:
			m, _ := n["method"].(string)
			pm, _ := n["params"].(map[string]any)
			if match(m, pm) {
				return n
			}
		case <-deadline:
			h.t.Fatalf("timed out waiting for notification: %s", desc)
			return nil
		}
	}
}

func (h *r11NDJSONHarness) shutdownAndTrace() []map[string]any {
	if r := h.call(proxysdk.MethodShutdown, map[string]any{}); r["error"] != nil {
		h.t.Fatalf("shutdown failed: %#v", r)
	}
	_ = h.inW.Close()
	<-h.readerDone
	if code := <-h.serverDone; code != 0 {
		h.t.Fatalf("RunServer exited with code %d", code)
	}
	h.wireMu.Lock()
	defer h.wireMu.Unlock()
	return append([]map[string]any(nil), h.wireTrace...)
}

// P1-R11-01: Crashing the workspace runtime while C is paused in adoption
// (before native session/resume) must NEVER leak a buffered runtime.error
// notification to the Host across ordinary create, native resume, and fork.
func TestR11_P1_01_ZcodeRuntimeExitDuringAdoptionNeverLeaksUnpublishedNotifications(t *testing.T) {
	runPath := func(t *testing.T, kind, fixtureName string) {
		crashOnce := filepath.Join(t.TempDir(), "crash-once.marker")
		mode := "crash_mid_turn"
		if kind == "fork" {
			// For fork, complete 1 normal turn on A first, then crash runtime by stopping transport.
			mode = "normal"
		}
		h := startR11NDJSONServer(t, mode, map[string]string{
			"ZCODE_FAKE_CRASH_ONCE_FILE": crashOnce,
		})

		resA := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r11-01-A", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resA["error"] != nil {
			t.Fatalf("create A: %#v", resA)
		}
		streamA := resA["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)

		if kind == "fork" {
			if r := h.call(proxysdk.MethodTurnStart, map[string]any{
				"sessionId": "r11-01-A", "streamId": streamA, "turnId": "tA-seed",
				"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
			}); r["error"] != nil {
				t.Fatalf("seed turn A: %#v", r)
			}
			h.waitNotif(func(m string, pm map[string]any) bool {
				return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r11-01-A"
			}, "A seed turn.completed")
		}

		h.svc.mu.Lock()
		deadRT := h.svc.sessionRoutes["r11-01-A"].runtime
		wsKey := deadRT.key
		h.svc.mu.Unlock()

		// Pause C immediately before native session/resume inside adoptNativeSession!
		var (
			hookMu    sync.Mutex
			paused    = true
			pausedCh  = make(chan struct{})
			releaseCh = make(chan struct{})
		)
		deadRT.adapter.mu.Lock()
		deadRT.adapter.beforeAdoptResume = func(sid string) {
			hookMu.Lock()
			shouldPause := paused && sid == "r11-01-C"
			if shouldPause {
				paused = false
			}
			hookMu.Unlock()
			if shouldPause {
				close(pausedCh)
				<-releaseCh
			}
		}
		deadRT.adapter.mu.Unlock()

		var cCh chan map[string]any
		switch kind {
		case "ordinary_create":
			cCh = h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": "r11-01-C", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
			})
		case "native_resume":
			cCh = h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
				"sessionId":     "r11-01-C",
				"workspace":     map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}},
				"nativeSession": map[string]any{"id": "native-existing-c", "history": "replay"},
				"config":        map[string]any{},
			})
		case "fork":
			cCh = h.sendReq(proxysdk.MethodSessionFork, map[string]any{
				"sourceSessionId": "r11-01-A",
				"sourceStreamId":  streamA,
				"sessionId":       "r11-01-C",
				"anchor":          map[string]any{"type": "head"},
			})
		}
		<-pausedCh

		// Crash workspace runtime while C is paused in adoption!
		if kind == "fork" {
			_ = deadRT.transport.Stop()
		} else {
			if r := h.call(proxysdk.MethodTurnStart, map[string]any{
				"sessionId": "r11-01-A", "streamId": streamA, "turnId": "tA-crash",
				"input": []map[string]any{{"type": "text", "text": "crash"}}, "config": map[string]any{},
			}); r["error"] != nil {
				t.Fatalf("turn.start A crash: %#v", r)
			}
			h.waitNotif(func(m string, pm map[string]any) bool {
				return m == proxysdk.NotifyTurnFailed && pm["sessionId"] == "r11-01-A"
			}, "A crash turn.failed")
		}
		deadline := time.Now().Add(5 * time.Second)
		evicted := false
		for time.Now().Before(deadline) {
			h.svc.mu.Lock()
			_, stillPresent := h.svc.workspaceRuntimes[wsKey]
			evicted = !stillPresent && deadRT.exited
			h.svc.mu.Unlock()
			if evicted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if !evicted {
			t.Fatalf("expected runtime eviction before releasing C adoption")
		}

		// Release C adoption -> must fail cleanly AND emit ZERO notifications for C!
		close(releaseCh)
		cResp := <-cCh
		if cResp["error"] == nil {
			t.Fatalf("%s: expected C adoption failure after runtime crash, got %#v", kind, cResp)
		}

		// Verify zero notifications for unattached C appeared on the wire.
		h.wireMu.Lock()
		for _, item := range h.wireTrace {
			if item["kind"] == "notification" {
				pm, _ := item["frame"].(map[string]any)["params"].(map[string]any)
				if pm["sessionId"] == "r11-01-C" {
					h.wireMu.Unlock()
					t.Fatalf("%s: leaked unpublished notification for r11-01-C: %#v", kind, item["frame"])
				}
			}
		}
		h.wireMu.Unlock()

		// Verify clean recovery on a fresh runtime.
		recov := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r11-01-C", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if recov["error"] != nil {
			t.Fatalf("%s: recovery create C failed: %#v", kind, recov)
		}
		streamC := recov["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
		if r := h.call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "r11-01-C", "streamId": streamC, "turnId": "tC-ok",
			"input": []map[string]any{{"type": "text", "text": "healthy after crash"}}, "config": map[string]any{},
		}); r["error"] != nil {
			t.Fatalf("%s: turn.start C failed: %#v", kind, r)
		}
		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r11-01-C"
		}, "C recovery turn.completed")
		if r := h.call(proxysdk.MethodSessionClose, map[string]any{
			"sessionId": "r11-01-C", "streamId": streamC,
		}); r["error"] != nil {
			t.Fatalf("%s: close C failed: %#v", kind, r)
		}

		trace := h.shutdownAndTrace()
		dumpConformanceFixture(fixtureName, map[string]any{"trace": trace})
	}

	t.Run("ordinary_create", func(t *testing.T) {
		runPath(t, "ordinary_create", "zcode_r11_p1_01_adopt_crash_create")
	})
	t.Run("native_resume", func(t *testing.T) {
		runPath(t, "native_resume", "zcode_r11_p1_01_adopt_crash_resume")
	})
	t.Run("fork", func(t *testing.T) {
		runPath(t, "fork", "zcode_r11_p1_01_adopt_crash_fork")
	})
}

// P1-R11-02: Pausing cleanupFailedReservedPublication on a dead runtime while a
// replacement runtime in the same workspace creates session D must NEVER allow
// the dead runtime to overwrite zcode-ownership.json on disk or leave C on newer.
func TestR11_P1_02_ZcodeFailedPublicationCleanupNeverOverwritesReplacementOwnership(t *testing.T) {
	crashOnce := filepath.Join(t.TempDir(), "crash-once.marker")
	h := startR11NDJSONServer(t, "crash_mid_turn", map[string]string{
		"ZCODE_FAKE_CRASH_ONCE_FILE": crashOnce,
	})

	resA := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r11-02-A", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
	})
	if resA["error"] != nil {
		t.Fatalf("create A: %#v", resA)
	}
	streamA := resA["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)

	h.svc.mu.Lock()
	deadRT := h.svc.sessionRoutes["r11-02-A"].runtime
	wsKey := deadRT.key
	h.svc.mu.Unlock()

	// Pause C right before publish AND again inside cleanupFailedReservedPublication!
	var (
		hookMu           sync.Mutex
		pausePub         = true
		pubPausedCh      = make(chan struct{})
		releasePub       = make(chan struct{})
		pauseCleanup     = true
		cleanupPausedCh  = make(chan struct{})
		releaseCleanupCh = make(chan struct{})
	)
	h.svc.mu.Lock()
	h.svc.beforePublishRoute = func(method, sid string) {
		hookMu.Lock()
		goPause := pausePub && sid == "r11-02-C"
		if goPause {
			pausePub = false
		}
		hookMu.Unlock()
		if goPause {
			close(pubPausedCh)
			<-releasePub
		}
	}
	h.svc.beforeCleanupFailedPublish = func(sid string) {
		hookMu.Lock()
		goPause := pauseCleanup && sid == "r11-02-C"
		if goPause {
			pauseCleanup = false
		}
		hookMu.Unlock()
		if goPause {
			close(cleanupPausedCh)
			<-releaseCleanupCh
		}
	}
	h.svc.mu.Unlock()

	cCh := h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r11-02-C", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
	})
	<-pubPausedCh

	// Crash workspace runtime via A and wait for eviction.
	if r := h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "r11-02-A", "streamId": streamA, "turnId": "tA-crash",
		"input": []map[string]any{{"type": "text", "text": "crash"}}, "config": map[string]any{},
	}); r["error"] != nil {
		t.Fatalf("turn.start A crash: %#v", r)
	}
	h.waitNotif(func(m string, pm map[string]any) bool {
		return m == proxysdk.NotifyTurnFailed && pm["sessionId"] == "r11-02-A"
	}, "A turn.failed")
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		h.svc.mu.Lock()
		_, present := h.svc.workspaceRuntimes[wsKey]
		done := !present && deadRT.exited
		h.svc.mu.Unlock()
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Release publish -> enters cleanupFailedReservedPublication and pauses!
	close(releasePub)
	<-cleanupPausedCh

	// While old cleanup is paused, create D through a brand-new replacement runtime in ws1!
	resD := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r11-02-D", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
	})
	if resD["error"] != nil {
		t.Fatalf("create D on replacement runtime failed: %#v", resD)
	}
	h.svc.mu.Lock()
	newRT := h.svc.sessionRoutes["r11-02-D"].runtime
	h.svc.mu.Unlock()
	if newRT == deadRT {
		t.Fatalf("expected D on replacement runtime")
	}

	// Release old cleanup on deadRT! It MUST NOT overwrite D on disk and MUST remove stale C from newer!
	close(releaseCleanupCh)
	cResp := <-cCh
	if cResp["error"] == nil {
		t.Fatalf("expected C create error after runtime exit, got %#v", cResp)
	}

	// Verify D is live, D is present in zcode-ownership.json on disk, and C is absent from both newer registry and disk!
	gotD := h.call(proxysdk.MethodSessionGet, map[string]any{"sessionId": "r11-02-D"})
	if gotD["error"] != nil {
		t.Fatalf("session.get(D) failed: %#v", gotD)
	}
	if recC := newRT.adapter.registry.Get("r11-02-C"); recC != nil {
		t.Fatalf("expected C absent from replacement runtime registry, got %#v", recC)
	}
	ownershipPath := filepath.Join(h.dataDir, "workspaces", runtimeHashID(wsKey), "zcode-ownership.json")
	raw, err := os.ReadFile(ownershipPath)
	if err != nil {
		t.Fatalf("read ownership file %s: %v", ownershipPath, err)
	}
	var doc persistedOwnershipFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal ownership file: %v", err)
	}
	hasDOnDisk := false
	hasCOnDisk := false
	for _, e := range doc.Sessions {
		if e.SessionID == "r11-02-D" {
			hasDOnDisk = true
		}
		if e.SessionID == "r11-02-C" {
			hasCOnDisk = true
		}
	}
	if !hasDOnDisk || hasCOnDisk {
		t.Fatalf("ownership file corrupted by dead cleanup: D_on_disk=%v C_on_disk=%v raw=%s", hasDOnDisk, hasCOnDisk, string(raw))
	}

	_ = h.shutdownAndTrace()
}

// P1-R11-03: Runtime exit interleaving after isRuntimeAliveLocked (before
// registry check) OR after publishSessionRoute (before response emission) must
// roll back cleanly and fail with RUNTIME_ERROR rather than emitting stale idle.
func TestR11_P1_03_ZcodeRuntimeLivenessCheckAtomicAcrossPublicationAndRespond(t *testing.T) {
	runSub := func(t *testing.T, pauseAt, fixtureName string) {
		h := startR11NDJSONServer(t, "normal", nil)

		resA := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r11-03-A", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resA["error"] != nil {
			t.Fatalf("create A: %#v", resA)
		}
		h.svc.mu.Lock()
		deadRT := h.svc.sessionRoutes["r11-03-A"].runtime
		h.svc.mu.Unlock()

		var (
			hookMu    sync.Mutex
			armed     = true
			pausedCh  = make(chan struct{})
			releaseCh = make(chan struct{})
		)
		h.svc.mu.Lock()
		if pauseAt == "after_alive" {
			h.svc.afterAliveBeforeRegistry = func(method, sid string) {
				hookMu.Lock()
				goPause := armed && sid == "r11-03-C"
				if goPause {
					armed = false
				}
				hookMu.Unlock()
				if goPause {
					close(pausedCh)
					<-releaseCh
				}
			}
		} else {
			h.svc.afterPublishBeforeRespond = func(method, sid string) {
				hookMu.Lock()
				goPause := armed && sid == "r11-03-C"
				if goPause {
					armed = false
				}
				hookMu.Unlock()
				if goPause {
					close(pausedCh)
					<-releaseCh
				}
			}
		}
		h.svc.mu.Unlock()

		cCreateParams := map[string]any{
			"sessionId": "r11-03-C", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		}
		cCh := h.sendReq(proxysdk.MethodSessionCreate, cCreateParams)
		<-pausedCh

		// Kill the runtime process while C is paused inside publication/pre-respond!
		// With ExitFence gating handleExit (P1-R12-03), transport.IsExited() MUST
		// remain false while C holds rt.exitMu.RLock(), whereas IsProcessDead()
		// becomes true immediately when the OS process exits.
		deadRT.transport.mu.Lock()
		proc := deadRT.transport.proc
		deadRT.transport.mu.Unlock()
		if proc != nil && proc.PID() > 0 {
			_ = syscall.Kill(-proc.PID(), syscall.SIGKILL)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && !deadRT.transport.IsProcessDead() {
			time.Sleep(5 * time.Millisecond)
		}
		if !deadRT.transport.IsProcessDead() {
			t.Fatalf("expected deadRT.transport.IsProcessDead() == true")
		}
		if deadRT.transport.IsExited() {
			t.Fatalf("%s: expected deadRT.transport.IsExited() == false while rt.exitMu.RLock() is held", pauseAt)
		}

		// Release C -> MUST fail with RUNTIME_ERROR (NOT idle!) and roll back cleanly!
		close(releaseCh)
		cResp := <-cCh
		errMap, _ := cResp["error"].(map[string]any)
		dataMap, _ := errMap["data"].(map[string]any)
		if errMap == nil || dataMap["domainCode"] != string(proxysdk.DomainRuntimeError) {
			t.Fatalf("%s: expected RUNTIME_ERROR on exited runtime, got %#v", pauseAt, cResp)
		}
		h.svc.mu.Lock()
		cRoute := h.svc.sessionRoutes["r11-03-C"]
		h.svc.mu.Unlock()
		if cRoute != nil {
			t.Fatalf("%s: expected nil route after rollback, got %#v", pauseAt, cRoute)
		}
		if rec := deadRT.adapter.registry.Get("r11-03-C"); rec != nil {
			t.Fatalf("%s: expected dead registry entry cleaned up, got %#v", pauseAt, rec)
		}

		// Wait briefly for OnExitGen to finish evicting deadRT, then recover C cleanly!
		evictDeadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(evictDeadline) {
			h.svc.mu.Lock()
			evicted := deadRT.exited
			h.svc.mu.Unlock()
			if evicted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		cResp2 := h.call(proxysdk.MethodSessionCreate, cCreateParams)
		if cResp2["error"] != nil {
			t.Fatalf("%s: recovery create C failed: %#v", pauseAt, cResp2)
		}
		streamC := cResp2["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
		if r := h.call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "r11-03-C", "streamId": streamC, "turnId": "tC-1",
			"input": []map[string]any{{"type": "text", "text": "post rollback"}}, "config": map[string]any{},
		}); r["error"] != nil {
			t.Fatalf("%s: turn.start C failed: %#v", pauseAt, r)
		}
		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r11-03-C"
		}, "C turn.completed")
		if r := h.call(proxysdk.MethodSessionClose, map[string]any{
			"sessionId": "r11-03-C", "streamId": streamC,
		}); r["error"] != nil {
			t.Fatalf("%s: close C failed: %#v", pauseAt, r)
		}

		trace := h.shutdownAndTrace()
		dumpConformanceFixture(fixtureName, map[string]any{"trace": trace})
	}

	t.Run("exit_after_alive_before_registry", func(t *testing.T) {
		runSub(t, "after_alive", "zcode_r11_p1_03_exit_after_alive")
	})
	t.Run("exit_after_publish_before_respond", func(t *testing.T) {
		runSub(t, "before_respond", "zcode_r11_p1_03_exit_before_respond")
	})
}

// P1-R11-04: A delayed deferred reservation release from an earlier completed
// session.fork must NEVER delete a newer reservation token for the same sessionId.
func TestR11_P1_04_ZcodeOldForkDeferNeverDeletesNewerReservation(t *testing.T) {
	h := startR11NDJSONServer(t, "normal", nil)

	resA := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r11-04-A", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
	})
	if resA["error"] != nil {
		t.Fatalf("create A: %#v", resA)
	}
	streamA := resA["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
	if r := h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "r11-04-A", "streamId": streamA, "turnId": "tA-1",
		"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
	}); r["error"] != nil {
		t.Fatalf("turn.start A: %#v", r)
	}
	h.waitNotif(func(m string, pm map[string]any) bool {
		return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r11-04-A"
	}, "A turn.completed")

	// Pause old fork's deferred releaseReservation AFTER fork writes its response & unlocks commit lock!
	var (
		hookMu            sync.Mutex
		pauseOldDefer     = true
		oldDeferPausedCh  = make(chan struct{})
		releaseOldDeferCh = make(chan struct{})
		oldDeferDoneCh    = make(chan struct{})
		pauseNewPub       = true
		newPubPausedCh    = make(chan struct{})
		releaseNewPubCh   = make(chan struct{})
	)
	h.svc.mu.Lock()
	h.svc.beforeReleaseReservationDef = func(method, sid string) {
		hookMu.Lock()
		goPause := pauseOldDefer && method == proxysdk.MethodSessionFork && sid == "r11-04-C"
		if goPause {
			pauseOldDefer = false
		}
		hookMu.Unlock()
		if goPause {
			close(oldDeferPausedCh)
			<-releaseOldDeferCh
			close(oldDeferDoneCh)
		}
	}
	h.svc.beforePublishRoute = func(method, sid string) {
		hookMu.Lock()
		goPause := pauseNewPub && method == proxysdk.MethodSessionCreate && sid == "r11-04-C"
		if goPause {
			pauseNewPub = false
		}
		hookMu.Unlock()
		if goPause {
			close(newPubPausedCh)
			<-releaseNewPubCh
		}
	}
	h.svc.mu.Unlock()

	forkCh := h.sendReq(proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "r11-04-A",
		"sourceStreamId":  streamA,
		"sessionId":       "r11-04-C",
		"anchor":          map[string]any{"type": "head"},
	})
	forkResp := <-forkCh
	if forkResp["error"] != nil {
		t.Fatalf("fork A -> C failed: %#v", forkResp)
	}
	streamC1 := forkResp["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
	<-oldDeferPausedCh

	// Close C while old fork's defer is paused!
	if r := h.call(proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "r11-04-C", "streamId": streamC1,
	}); r["error"] != nil {
		t.Fatalf("close C failed: %#v", r)
	}

	// Start ordinary recreation of C and pause before publication!
	recreateCh := h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r11-04-C", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
	})
	<-newPubPausedCh

	h.svc.mu.Lock()
	newTokBefore := h.svc.reservedSessions["r11-04-C"]
	h.svc.mu.Unlock()
	if newTokBefore == 0 {
		t.Fatalf("expected active reservation token for recreating r11-04-C")
	}

	// Release old fork's defer -> MUST NOT delete newTokBefore!
	close(releaseOldDeferCh)
	<-oldDeferDoneCh
	time.Sleep(15 * time.Millisecond)

	h.svc.mu.Lock()
	newTokAfter := h.svc.reservedSessions["r11-04-C"]
	h.svc.mu.Unlock()
	if newTokAfter != newTokBefore {
		t.Fatalf("old fork defer deleted/mutated newer reservation token: before=%d after=%d", newTokBefore, newTokAfter)
	}

	// Release recreation -> MUST SUCCEED and session.get(C) MUST return the recreated stream!
	close(releaseNewPubCh)
	recreateResp := <-recreateCh
	if recreateResp["error"] != nil {
		t.Fatalf("recreation of C failed after old fork defer released: %#v", recreateResp)
	}
	streamC2 := recreateResp["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
	gotC := h.call(proxysdk.MethodSessionGet, map[string]any{"sessionId": "r11-04-C"})
	if gotC["error"] != nil || gotC["result"].(map[string]any)["session"].(map[string]any)["streamId"] != streamC2 {
		t.Fatalf("session.get(C) expected %s, got %#v", streamC2, gotC)
	}
	_ = h.shutdownAndTrace()
}

// P2-R11-01: A turn must NEVER transition to idle (allowing session.close to
// succeed and suppress the terminal) before turn.completed / turn.failed is
// emitted to the Host. Verified across both completion and failure under real
// proxysdk.RunServer NDJSON and unmodified TS HostProtocolValidator.
func TestR11_P2_01_ZcodeTurnTerminalNeverSuppressedByConcurrentClose(t *testing.T) {
	runTerminalCase := func(t *testing.T, mode, expectedTerminalMethod, fixtureName string) {
		h := startR11NDJSONServer(t, mode, nil)

		resB := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r11-p2-B", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resB["error"] != nil {
			t.Fatalf("create B: %#v", resB)
		}
		streamB := resB["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)

		// Pause projector right before emitting the terminal notification!
		h.svc.mu.Lock()
		rt := h.svc.sessionRoutes["r11-p2-B"].runtime
		nativeB := h.svc.sessionRoutes["r11-p2-B"].nativeSessionID
		h.svc.mu.Unlock()

		var (
			emitMu    sync.Mutex
			paused    = true
			pausedCh  = make(chan struct{})
			releaseCh = make(chan struct{})
		)
		rt.adapter.mu.Lock()
		proj := rt.adapter.projectors[nativeB]
		origEmit := proj.services.Emit
		proj.services.Emit = func(n OuterNotification) {
			if n.Method == expectedTerminalMethod {
				emitMu.Lock()
				goPause := paused
				if goPause {
					paused = false
				}
				emitMu.Unlock()
				if goPause {
					close(pausedCh)
					<-releaseCh
				}
			}
			origEmit(n)
		}
		rt.adapter.mu.Unlock()

		if r := h.call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "r11-p2-B", "streamId": streamB, "turnId": "tB-1",
			"input": []map[string]any{{"type": "text", "text": "terminal ordering"}}, "config": map[string]any{},
		}); r["error"] != nil {
			t.Fatalf("turn.start B: %#v", r)
		}

		// Wait until turn.started arrived on wire AND projector paused right before terminal!
		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == proxysdk.NotifyTurnStarted && pm["sessionId"] == "r11-p2-B"
		}, "B turn.started")
		<-pausedCh

		// Concurrent session.close BEFORE terminal is emitted MUST return SESSION_BUSY
		// (NEVER succeed early and suppress turn.completed/turn.failed!).
		closeEarly := h.call(proxysdk.MethodSessionClose, map[string]any{
			"sessionId": "r11-p2-B", "streamId": streamB,
		})
		errMap, _ := closeEarly["error"].(map[string]any)
		dataMap, _ := errMap["data"].(map[string]any)
		if errMap == nil || dataMap["domainCode"] != string(proxysdk.DomainSessionBusy) {
			t.Fatalf("expected SESSION_BUSY for close before %s emission, got %#v", expectedTerminalMethod, closeEarly)
		}

		// Release terminal emission -> terminal notification MUST reach wire!
		close(releaseCh)
		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == expectedTerminalMethod && pm["sessionId"] == "r11-p2-B"
		}, "B "+expectedTerminalMethod)

		// Now session.close MUST succeed immediately!
		if r := h.call(proxysdk.MethodSessionClose, map[string]any{
			"sessionId": "r11-p2-B", "streamId": streamB,
		}); r["error"] != nil {
			t.Fatalf("session.close(B) after %s failed: %#v", expectedTerminalMethod, r)
		}

		trace := h.shutdownAndTrace()
		// Verify terminal appeared strictly BEFORE session.close OK response on the wire!
		termIdx, closeOKIdx := -1, -1
		for i, item := range trace {
			if item["kind"] == "notification" {
				fr := item["frame"].(map[string]any)
				pm, _ := fr["params"].(map[string]any)
				if fr["method"] == expectedTerminalMethod && pm["sessionId"] == "r11-p2-B" {
					termIdx = i
				}
			}
			if item["kind"] == "response" {
				fr := item["frame"].(map[string]any)
				if res, ok := fr["result"].(map[string]any); ok && res["ok"] == true && termIdx >= 0 && closeOKIdx < 0 {
					closeOKIdx = i
				}
			}
		}
		if termIdx < 0 || closeOKIdx < 0 || termIdx >= closeOKIdx {
			t.Fatalf("expected %s (idx=%d) strictly before session.close OK (idx=%d)", expectedTerminalMethod, termIdx, closeOKIdx)
		}
		dumpConformanceFixture(fixtureName, map[string]any{"trace": trace})
	}

	t.Run("turn_completed", func(t *testing.T) {
		runTerminalCase(t, "normal", proxysdk.NotifyTurnCompleted, "zcode_r11_p2_01_terminal_completed_before_close")
	})
	t.Run("turn_failed", func(t *testing.T) {
		runTerminalCase(t, "fail_after_delta", proxysdk.NotifyTurnFailed, "zcode_r11_p2_01_terminal_failed_before_close")
	})
}

// P1-R12-01: Live session notification eligibility must NEVER depend on bounded
// historical publication order. Keeping session A attached across >= 4,200
// create/close cycles of session B must leave session A delivering all live
// turn notifications and terminal cleanly.
func TestR12_P1_01_ZcodeLiveSessionSurvivesHighChurn(t *testing.T) {
	h := startR11NDJSONServer(t, "normal", nil)

	resA := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r12-01-A", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
	})
	if resA["error"] != nil {
		t.Fatalf("create A: %#v", resA)
	}
	streamA := resA["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)

	// Perform 4,200 create/close cycles of session B in the same workspace (> 4,096
	// previous bounded ring capacity) while session A stays continuously attached.
	const churnCycles = 4200
	// Disable disk persistence on the live registry for this in-memory churn loop
	// ONLY? No — keep production path intact if fast, or verify speed. With APFS
	// temp dir in-process JSON-RPC, let's keep the real RunServer path intact and
	// only avoid persisting on every single churn cycle? No, let's test the real
	// service.go closedStreams / sessionRoutes churn with real RunServer!
	h.svc.mu.Lock()
	rt := h.svc.sessionRoutes["r12-01-A"].runtime
	h.svc.mu.Unlock()
	// Avoid 8,400 fsyncs in unit test while exercising 100% of RunServer +
	// ZcodeSharedService + ZcodeAdapter + SessionRegistry in-memory churn.
	rt.adapter.registry.mu.Lock()
	rt.adapter.registry.dataDir = ""
	rt.adapter.registry.mu.Unlock()

	for i := 0; i < churnCycles; i++ {
		resB := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r12-01-B", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resB["error"] != nil {
			t.Fatalf("churn cycle %d create B failed: %#v", i, resB)
		}
		streamB := resB["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
		if r := h.call(proxysdk.MethodSessionClose, map[string]any{
			"sessionId": "r12-01-B", "streamId": streamB,
		}); r["error"] != nil {
			t.Fatalf("churn cycle %d close B failed: %#v", i, r)
		}
	}

	// Now run a full turn on session A: A MUST still deliver ALL live turn
	// notifications (turn.started, content, turn.completed) with zero drops!
	if r := h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "r12-01-A", "streamId": streamA, "turnId": "tA-post-churn",
		"input": []map[string]any{{"type": "text", "text": "still alive after 4200 churn cycles"}}, "config": map[string]any{},
	}); r["error"] != nil {
		t.Fatalf("turn.start A post-churn: %#v", r)
	}
	h.waitNotif(func(m string, pm map[string]any) bool {
		return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r12-01-A"
	}, "A turn.completed after 4200 churn cycles")

	if r := h.call(proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "r12-01-A", "streamId": streamA,
	}); r["error"] != nil {
		t.Fatalf("close A post-churn: %#v", r)
	}

	trace := h.shutdownAndTrace()
	var aNotifCount int
	var sawStarted, sawCompleted bool
	for _, item := range trace {
		if item["kind"] != "notification" {
			continue
		}
		fr := item["frame"].(map[string]any)
		pm, _ := fr["params"].(map[string]any)
		if pm["sessionId"] != "r12-01-A" {
			continue
		}
		aNotifCount++
		if fr["method"] == proxysdk.NotifyTurnStarted {
			sawStarted = true
		}
		if fr["method"] == proxysdk.NotifyTurnCompleted {
			sawCompleted = true
		}
	}
	if !sawStarted || !sawCompleted || aNotifCount < 4 {
		t.Fatalf("expected live A notifications after %d churn cycles (started=%v completed=%v count=%d)",
			churnCycles, sawStarted, sawCompleted, aNotifCount)
	}
}

// P1-R12-02: Workspace ownership generation handoff must NEVER lose quarantined
// cleanup when replacement runtime initialization pauses after claiming the new
// generation and before installing its registry. Verified across ordinary
// create, native resume, and fork, plus direct DetachForce during failed adoption.
func TestR12_P1_02_ZcodeWorkspaceHandoffClearsStaleQuarantined(t *testing.T) {
	runPubHandoff := func(t *testing.T, mode string) {
		h := startR11NDJSONServer(t, "normal", nil)

		// Establish workspace runtime 1 with session A.
		resA := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r12-02-A", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resA["error"] != nil {
			t.Fatalf("%s create A: %#v", mode, resA)
		}
		streamA := resA["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
		if r := h.call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "r12-02-A", "streamId": streamA, "turnId": "tA-1",
			"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
		}); r["error"] != nil {
			t.Fatalf("%s turn A: %#v", mode, r)
		}
		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r12-02-A"
		}, mode+" A turn.completed")

		var resumeNativeID string
		if mode == "native_resume" {
			resSeed := h.call(proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": "r12-02-seed", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
			})
			if resSeed["error"] != nil {
				t.Fatalf("seed create: %#v", resSeed)
			}
			seedSess := resSeed["result"].(map[string]any)["session"].(map[string]any)
			resumeNativeID = seedSess["nativeSession"].(map[string]any)["id"].(string)
			if r := h.call(proxysdk.MethodSessionClose, map[string]any{
				"sessionId": "r12-02-seed", "streamId": seedSess["streamId"].(string),
			}); r["error"] != nil {
				t.Fatalf("seed close: %#v", r)
			}
		}

		h.svc.mu.Lock()
		rt1 := h.svc.sessionRoutes["r12-02-A"].runtime
		wsKey := rt1.key
		wsGuard := rt1.wsGuard
		h.svc.mu.Unlock()
		ownershipFile := rt1.adapter.registry.filePath()

		var (
			hookMu           sync.Mutex
			pausePub         = true
			pubPausedCh      = make(chan struct{})
			releasePubCh     = make(chan struct{})
			pauseCleanup     = true
			cleanupPausedCh  = make(chan struct{})
			releaseCleanupCh = make(chan struct{})
			pauseHandoff     = true
			handoffPausedCh  = make(chan struct{})
			releaseHandoffCh = make(chan struct{})
		)
		h.svc.mu.Lock()
		h.svc.beforePublishRoute = func(method, sid string) {
			hookMu.Lock()
			goPause := pausePub && sid == "r12-02-C"
			if goPause {
				pausePub = false
			}
			hookMu.Unlock()
			if goPause {
				close(pubPausedCh)
				<-releasePubCh
			}
		}
		h.svc.beforeCleanupFailedPublish = func(sid string) {
			hookMu.Lock()
			goPause := pauseCleanup && sid == "r12-02-C"
			if goPause {
				pauseCleanup = false
			}
			hookMu.Unlock()
			if goPause {
				close(cleanupPausedCh)
				<-releaseCleanupCh
			}
		}
		h.svc.mu.Unlock()

		var cCh <-chan map[string]any
		switch mode {
		case "ordinary_create":
			cCh = h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": "r12-02-C", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
			})
		case "native_resume":
			cCh = h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
				"sessionId":     "r12-02-C",
				"workspace":     map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}},
				"nativeSession": map[string]any{"id": resumeNativeID, "history": "replay"},
				"config":        map[string]any{},
			})
		case "fork":
			cCh = h.sendReq(proxysdk.MethodSessionFork, map[string]any{
				"sourceSessionId": "r12-02-A", "sourceStreamId": streamA, "sessionId": "r12-02-C",
				"anchor": map[string]any{"type": "head"},
			})
		}
		<-pubPausedCh

		// Crash runtime 1 and wait for full eviction (C is now quarantined on disk!).
		rt1.transport.mu.Lock()
		proc := rt1.transport.proc
		rt1.transport.mu.Unlock()
		if proc != nil && proc.PID() > 0 {
			_ = syscall.Kill(-proc.PID(), syscall.SIGKILL)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			h.svc.mu.Lock()
			evicted := rt1.exited && h.svc.workspaceRuntimes[wsKey] == nil
			h.svc.mu.Unlock()
			if evicted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Release C publication -> fails -> pauses inside cleanupFailedReservedPublication!
		close(releasePubCh)
		<-cleanupPausedCh

		// Arm wsGuard.afterClaimBeforeInstall so replacement runtime 2 pauses right
		// AFTER claiming activeGen++ and BEFORE installing activeRegistry!
		wsGuard.mu.Lock()
		wsGuard.afterClaimBeforeInstall = func() {
			hookMu.Lock()
			goPause := pauseHandoff
			if goPause {
				pauseHandoff = false
			}
			hookMu.Unlock()
			if goPause {
				close(handoffPausedCh)
				<-releaseHandoffCh
			}
		}
		wsGuard.mu.Unlock()

		// Start creating D on replacement runtime 2 -> pauses mid-handoff!
		dCh := h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r12-02-D", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		<-handoffPausedCh

		// Release old runtime 1's failed publication cleanup WHILE replacement
		// runtime 2 is mid-handoff (activeGen incremented, activeRegistry still rt1)!
		close(releaseCleanupCh)
		cResp := <-cCh
		if cResp["error"] == nil {
			t.Fatalf("%s: expected C to fail on evicted runtime, got %#v", mode, cResp)
		}

		// Finish replacement runtime 2 initialization and D creation!
		close(releaseHandoffCh)
		dResp := <-dCh
		if dResp["error"] != nil {
			t.Fatalf("%s: create D on replacement runtime failed: %#v", mode, dResp)
		}
		streamD := dResp["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)

		// Verify C is ABSENT from replacement runtime's in-memory registry AND disk,
		// while D is present in both!
		h.svc.mu.Lock()
		rt2 := h.svc.workspaceRuntimes[wsKey]
		h.svc.mu.Unlock()
		if rt2 == nil || rt2 == rt1 {
			t.Fatalf("%s: expected distinct replacement runtime rt2", mode)
		}
		if recC := rt2.adapter.registry.Get("r12-02-C"); recC != nil {
			t.Fatalf("%s: stale quarantined C leaked into replacement runtime registry: %#v", mode, recC)
		}
		if recD := rt2.adapter.registry.Get("r12-02-D"); recD == nil {
			t.Fatalf("%s: expected D present in replacement runtime registry", mode)
		}
		rawDisk, err := os.ReadFile(ownershipFile)
		if err != nil {
			t.Fatalf("%s: read ownership file: %v", mode, err)
		}
		var doc persistedOwnershipFile
		if err := json.Unmarshal(rawDisk, &doc); err != nil {
			t.Fatalf("%s: parse ownership file: %v", mode, err)
		}
		var diskHasC, diskHasD bool
		for _, e := range doc.Sessions {
			if e.SessionID == "r12-02-C" {
				diskHasC = true
			}
			if e.SessionID == "r12-02-D" {
				diskHasD = true
			}
		}
		if diskHasC || !diskHasD {
			t.Fatalf("%s: expected diskHasC=false diskHasD=true, got diskHasC=%v diskHasD=%v (%s)",
				mode, diskHasC, diskHasD, string(rawDisk))
		}

		// Verify retrying fork into C on replacement runtime 2 SUCCEEDS (no CONFLICT)!
		if r := h.call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "r12-02-D", "streamId": streamD, "turnId": "tD-1",
			"input": []map[string]any{{"type": "text", "text": "seed D"}}, "config": map[string]any{},
		}); r["error"] != nil {
			t.Fatalf("%s: turn D failed: %#v", mode, r)
		}
		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r12-02-D"
		}, mode+" D turn.completed")

		forkRetry := h.call(proxysdk.MethodSessionFork, map[string]any{
			"sourceSessionId": "r12-02-D", "sourceStreamId": streamD, "sessionId": "r12-02-C",
			"anchor": map[string]any{"type": "head"},
		})
		if forkRetry["error"] != nil {
			t.Fatalf("%s: retry fork into C on replacement runtime failed (stale quarantined conflict?): %#v", mode, forkRetry)
		}
		gotC := h.call(proxysdk.MethodSessionGet, map[string]any{"sessionId": "r12-02-C"})
		if gotC["error"] != nil {
			t.Fatalf("%s: session.get(C) after retry fork failed: %#v", mode, gotC)
		}

		_ = h.shutdownAndTrace()
	}

	t.Run("failed_publish_ordinary_create", func(t *testing.T) { runPubHandoff(t, "ordinary_create") })
	t.Run("failed_publish_native_resume", func(t *testing.T) { runPubHandoff(t, "native_resume") })
	t.Run("failed_publish_fork", func(t *testing.T) { runPubHandoff(t, "fork") })

	t.Run("detach_force_during_handoff", func(t *testing.T) {
		dataDir := t.TempDir()
		guard := &workspaceOwnershipGuard{}
		r1, _ := NewSessionRegistryForWorkspace(dataDir, guard)
		recD, err := r1.BeginAttach("r12-df-D", "native-D", "ws")
		if err != nil {
			t.Fatalf("BeginAttach D: %v", err)
		}
		r1.MarkIdle(recD)
		recC, err := r1.BeginAttach("r12-df-C", "native-C", "ws")
		if err != nil {
			t.Fatalf("BeginAttach C: %v", err)
		}
		// Simulate crash/quarantine persisted on disk before replacement starts.
		r1.Quarantine(recC)

		handoffPaused := make(chan struct{})
		releaseHandoff := make(chan struct{})
		guard.mu.Lock()
		guard.afterClaimBeforeInstall = func() {
			close(handoffPaused)
			<-releaseHandoff
		}
		guard.mu.Unlock()

		var r2 *SessionRegistry
		r2Done := make(chan struct{})
		go func() {
			r2, _ = NewSessionRegistryForWorkspace(dataDir, guard)
			close(r2Done)
		}()
		<-handoffPaused

		// Old runtime runs DetachForce while r2 has claimed activeGen but not installed yet!
		r1.DetachForce(recC)

		close(releaseHandoff)
		<-r2Done

		if got := r2.Get("r12-df-C"); got != nil {
			t.Fatalf("expected DetachForce during handoff to purge r12-df-C from r2, got %#v", got)
		}
		if got := r2.Get("r12-df-D"); got == nil {
			t.Fatalf("expected r12-df-D preserved in r2")
		}
		rawDisk, err := os.ReadFile(r2.filePath())
		if err != nil {
			t.Fatalf("read ownership file: %v", err)
		}
		var doc persistedOwnershipFile
		if err := json.Unmarshal(rawDisk, &doc); err != nil {
			t.Fatalf("parse ownership file: %v", err)
		}
		for _, e := range doc.Sessions {
			if e.SessionID == "r12-df-C" {
				t.Fatalf("expected r12-df-C purged from disk after handoff, got %s", string(rawDisk))
			}
		}
	})
}

// P1-R12-03: Runtime exit (transport.exited=true and runtime.error emission)
// must NEVER precede a committed wire response across ordinary create, native
// resume, and fork. If the process dies while paused after final isRuntimeAlive
// and before emitResp, ExitFence strictly blocks exited=true, runtime.error,
// and route eviction until AFTER the wire response is written, producing a
// 100% HostProtocolValidator-conformant trace.
func TestR12_P1_03_ZcodeRuntimeExitCannotPrecedeWireResponse(t *testing.T) {
	runCase := func(t *testing.T, mode, fixtureName string) {
		h := startR11NDJSONServer(t, "normal", nil)

		resA := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r12-03-A", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resA["error"] != nil {
			t.Fatalf("%s create A: %#v", mode, resA)
		}
		streamA := resA["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
		if mode == "fork" {
			if r := h.call(proxysdk.MethodTurnStart, map[string]any{
				"sessionId": "r12-03-A", "streamId": streamA, "turnId": "tA-1",
				"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
			}); r["error"] != nil {
				t.Fatalf("%s turn A: %#v", mode, r)
			}
			h.waitNotif(func(m string, pm map[string]any) bool {
				return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r12-03-A"
			}, mode+" A turn.completed")
		}

		var resumeNativeID string
		if mode == "native_resume" {
			resSeed := h.call(proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": "r12-03-seed", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
			})
			if resSeed["error"] != nil {
				t.Fatalf("seed create: %#v", resSeed)
			}
			seedSess := resSeed["result"].(map[string]any)["session"].(map[string]any)
			resumeNativeID = seedSess["nativeSession"].(map[string]any)["id"].(string)
			if r := h.call(proxysdk.MethodSessionClose, map[string]any{
				"sessionId": "r12-03-seed", "streamId": seedSess["streamId"].(string),
			}); r["error"] != nil {
				t.Fatalf("seed close: %#v", r)
			}
		}

		h.svc.mu.Lock()
		rt1 := h.svc.sessionRoutes["r12-03-A"].runtime
		h.svc.mu.Unlock()

		var (
			hookMu    sync.Mutex
			paused    = true
			pausedCh  = make(chan struct{})
			releaseCh = make(chan struct{})
		)
		h.svc.mu.Lock()
		h.svc.afterAliveBeforeEmitResp = func(method, sid string) {
			hookMu.Lock()
			goPause := paused && sid == "r12-03-C"
			if goPause {
				paused = false
			}
			hookMu.Unlock()
			if goPause {
				close(pausedCh)
				<-releaseCh
			}
		}
		h.svc.mu.Unlock()

		var cCh <-chan map[string]any
		switch mode {
		case "ordinary_create":
			cCh = h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": "r12-03-C", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
			})
		case "native_resume":
			cCh = h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
				"sessionId":     "r12-03-C",
				"workspace":     map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}},
				"nativeSession": map[string]any{"id": resumeNativeID, "history": "replay"},
				"config":        map[string]any{},
			})
		case "fork":
			cCh = h.sendReq(proxysdk.MethodSessionFork, map[string]any{
				"sourceSessionId": "r12-03-A", "sourceStreamId": streamA, "sessionId": "r12-03-C",
				"anchor": map[string]any{"type": "head"},
			})
		}
		<-pausedCh

		// Kill the child process AFTER the final isRuntimeAlive check and BEFORE emitResp!
		rt1.transport.mu.Lock()
		proc := rt1.transport.proc
		rt1.transport.mu.Unlock()
		if proc != nil && proc.PID() > 0 {
			_ = syscall.Kill(-proc.PID(), syscall.SIGKILL)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && !rt1.transport.IsProcessDead() {
			time.Sleep(5 * time.Millisecond)
		}
		if !rt1.transport.IsProcessDead() {
			t.Fatalf("%s: expected OS process dead", mode)
		}
		// Give handleExit plenty of time to race; ExitFence MUST keep IsExited()==false,
		// live route intact, and zero runtime.error emitted before emitResp!
		time.Sleep(40 * time.Millisecond)
		if rt1.transport.IsExited() {
			t.Fatalf("%s: transport.IsExited() became true BEFORE wire emitResp!", mode)
		}
		h.svc.mu.Lock()
		liveBeforeEmit := h.svc.sessionRoutes["r12-03-C"] != nil
		h.svc.mu.Unlock()
		if !liveBeforeEmit {
			t.Fatalf("%s: route evicted BEFORE wire emitResp!", mode)
		}
		h.wireMu.Lock()
		for _, item := range h.wireTrace {
			if item["kind"] == "notification" {
				fr := item["frame"].(map[string]any)
				pm, _ := fr["params"].(map[string]any)
				if fr["method"] == proxysdk.NotifyRuntimeError && pm["sessionId"] == "r12-03-C" {
					h.wireMu.Unlock()
					t.Fatalf("%s: runtime.error for C emitted BEFORE wire emitResp!", mode)
				}
			}
		}
		h.wireMu.Unlock()

		// Release emitResp -> wire response writes FIRST, then ExitFence releases
		// handleExit which sets IsExited()=true and emits runtime.error STRICTLY AFTER!
		close(releaseCh)
		cResp := <-cCh
		if cResp["error"] != nil {
			t.Fatalf("%s: expected fenced emitResp success, got %#v", mode, cResp)
		}
		cReqID := cResp["id"]

		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == proxysdk.NotifyRuntimeError && pm["sessionId"] == "r12-03-C"
		}, mode+" C runtime.error after wire response")

		// Wait for eviction, then recover C cleanly on a fresh runtime.
		evictDeadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(evictDeadline) {
			h.svc.mu.Lock()
			evicted := rt1.exited && h.svc.sessionRoutes["r12-03-C"] == nil
			h.svc.mu.Unlock()
			if evicted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		cRecover := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r12-03-C", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if cRecover["error"] != nil {
			t.Fatalf("%s: recovery create C failed: %#v", mode, cRecover)
		}
		streamC2 := cRecover["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
		if r := h.call(proxysdk.MethodSessionClose, map[string]any{
			"sessionId": "r12-03-C", "streamId": streamC2,
		}); r["error"] != nil {
			t.Fatalf("%s: close recovered C failed: %#v", mode, r)
		}

		trace := h.shutdownAndTrace()
		respIdx, errNotifIdx := -1, -1
		for i, item := range trace {
			if item["kind"] == "response" {
				fr := item["frame"].(map[string]any)
				if fmt.Sprintf("%v", fr["id"]) == fmt.Sprintf("%v", cReqID) {
					respIdx = i
				}
			}
			if item["kind"] == "notification" {
				fr := item["frame"].(map[string]any)
				pm, _ := fr["params"].(map[string]any)
				if fr["method"] == proxysdk.NotifyRuntimeError && pm["sessionId"] == "r12-03-C" && errNotifIdx < 0 {
					errNotifIdx = i
				}
			}
		}
		if respIdx < 0 || errNotifIdx < 0 || respIdx >= errNotifIdx {
			t.Fatalf("%s: expected C wire response (idx=%d) strictly before runtime.error (idx=%d)", mode, respIdx, errNotifIdx)
		}
		dumpConformanceFixture(fixtureName, map[string]any{"trace": trace})
	}

	t.Run("ordinary_create", func(t *testing.T) { runCase(t, "ordinary_create", "zcode_r12_p1_03_exit_fence_create") })
	t.Run("native_resume", func(t *testing.T) { runCase(t, "native_resume", "zcode_r12_p1_03_exit_fence_resume") })
	t.Run("fork", func(t *testing.T) { runCase(t, "fork", "zcode_r12_p1_03_exit_fence_fork") })
}

// P2-R12-01: Buffered terminal notifications (turn.completed / turn.failed)
// drained from a hold MUST run BeforeDirectSink so immediate Host reactions
// (session.close or next turn.start) wait cleanly for OnTerminal idle transition
// instead of failing with spurious SESSION_BUSY — while still waking cleanly
// without hanging if the runtime exits mid-finalization.
func TestR12_P2_01_ZcodeBufferedTerminalFinalizationBarrier(t *testing.T) {
	runCombo := func(t *testing.T, fakeMode, expectedTermMethod, followUp, fixtureName string) {
		h := startR11NDJSONServer(t, fakeMode, nil)

		createParams := map[string]any{
			"sessionId": "r12-p2-B", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		}
		resB := h.call(proxysdk.MethodSessionCreate, createParams)
		if resB["error"] != nil {
			t.Fatalf("create B: %#v", resB)
		}
		streamB := resB["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)

		h.svc.mu.Lock()
		rt := h.svc.sessionRoutes["r12-p2-B"].runtime
		nativeB := h.svc.sessionRoutes["r12-p2-B"].nativeSessionID
		h.svc.mu.Unlock()

		var (
			hookMu          sync.Mutex
			pauseEmit       = true
			emitPausedCh    = make(chan struct{})
			releaseEmitCh   = make(chan struct{})
			pauseRetry      = true
			retryPausedCh   = make(chan struct{})
			releaseRetryCh  = make(chan struct{})
			pauseOnTerm     = true
			onTermPausedCh  = make(chan struct{})
			releaseOnTermCh = make(chan struct{})
		)
		h.svc.mu.Lock()
		h.svc.beforeAdapterHandle = func(method, sid string) {
			hookMu.Lock()
			goPause := pauseRetry && method == proxysdk.MethodSessionCreate && sid == "r12-p2-B"
			if goPause {
				pauseRetry = false
			}
			hookMu.Unlock()
			if goPause {
				close(retryPausedCh)
				<-releaseRetryCh
			}
		}
		h.svc.mu.Unlock()

		// Wrap projector Emit (to pause right before buffering the terminal) and
		// OnTerminal (to pause right before MarkIdleIfActive runs).
		rt.adapter.mu.Lock()
		proj := rt.adapter.projectors[nativeB]
		origEmit := proj.services.Emit
		proj.services.Emit = func(n OuterNotification) {
			if n.Method == expectedTermMethod {
				hookMu.Lock()
				goPause := pauseEmit
				if goPause {
					pauseEmit = false
				}
				hookMu.Unlock()
				if goPause {
					close(emitPausedCh)
					<-releaseEmitCh
				}
			}
			origEmit(n)
		}
		origOnTerm := proj.services.OnTerminal
		proj.services.OnTerminal = func(outcome TerminalOutcome) {
			hookMu.Lock()
			goPause := pauseOnTerm
			if goPause {
				pauseOnTerm = false
			}
			hookMu.Unlock()
			if goPause {
				close(onTermPausedCh)
				<-releaseOnTermCh
			}
			origOnTerm(outcome)
		}
		rt.adapter.mu.Unlock()

		// Start turn 1 and wait until projector pauses right before emitting terminal.
		if r := h.call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "r12-p2-B", "streamId": streamB, "turnId": "tB-1",
			"input": []map[string]any{{"type": "text", "text": "buffered terminal test"}}, "config": map[string]any{},
		}); r["error"] != nil {
			t.Fatalf("turn.start B: %#v", r)
		}
		<-emitPausedCh

		// Start concurrent idempotent create retry -> acquires hold on session:r12-p2-B.
		retryCh := h.sendReq(proxysdk.MethodSessionCreate, createParams)
		<-retryPausedCh

		// Release Emit -> terminal buffers behind the create retry hold, and OnTerminal
		// pauses before MarkIdleIfActive!
		close(releaseEmitCh)
		<-onTermPausedCh

		// Release the create retry hold -> drainHoldLocked MUST invoke BeforeDirectSink
		// (setting TerminalFinalizing=true!) BEFORE emitting turn.completed/turn.failed!
		close(releaseRetryCh)
		retryResp := <-retryCh
		if retryResp["error"] != nil {
			t.Fatalf("create retry failed: %#v", retryResp)
		}

		// Wait until the Host observes the buffered terminal on stdout while OnTerminal
		// is STILL paused!
		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == expectedTermMethod && pm["sessionId"] == "r12-p2-B"
		}, "buffered "+expectedTermMethod)

		// Immediately react with session.close or next turn.start while OnTerminal is
		// STILL paused: it MUST block on TerminalFinalizing (NEVER return SESSION_BUSY)!
		var followCh <-chan map[string]any
		switch followUp {
		case "close":
			followCh = h.sendReq(proxysdk.MethodSessionClose, map[string]any{
				"sessionId": "r12-p2-B", "streamId": streamB,
			})
		case "next_turn":
			followCh = h.sendReq(proxysdk.MethodTurnStart, map[string]any{
				"sessionId": "r12-p2-B", "streamId": streamB, "turnId": "tB-2",
				"input": []map[string]any{{"type": "text", "text": "immediate second turn"}}, "config": map[string]any{},
			})
		}

		// Verify follow-up does NOT return early with SESSION_BUSY while OnTerminal is paused.
		select {
		case early := <-followCh:
			t.Fatalf("expected %s to wait for OnTerminal finalization, got early response %#v", followUp, early)
		case <-time.After(35 * time.Millisecond):
		}

		// Release OnTerminal -> MarkIdleIfActive wakes follow-up -> MUST succeed!
		close(releaseOnTermCh)
		followResp := <-followCh
		if followResp["error"] != nil {
			t.Fatalf("immediate %s after buffered %s failed (spurious SESSION_BUSY?): %#v",
				followUp, expectedTermMethod, followResp)
		}

		if followUp == "next_turn" {
			h.waitNotif(func(m string, pm map[string]any) bool {
				return m == expectedTermMethod && pm["sessionId"] == "r12-p2-B" && pm["turnId"] == "tB-2"
			}, "second turn "+expectedTermMethod)
			if r := h.call(proxysdk.MethodSessionClose, map[string]any{
				"sessionId": "r12-p2-B", "streamId": streamB,
			}); r["error"] != nil {
				t.Fatalf("final close B failed: %#v", r)
			}
		}

		trace := h.shutdownAndTrace()
		dumpConformanceFixture(fixtureName, map[string]any{"trace": trace})
	}

	t.Run("completed_then_close", func(t *testing.T) {
		runCombo(t, "normal", proxysdk.NotifyTurnCompleted, "close", "zcode_r12_p2_01_completed_close")
	})
	t.Run("completed_then_next_turn", func(t *testing.T) {
		runCombo(t, "normal", proxysdk.NotifyTurnCompleted, "next_turn", "zcode_r12_p2_01_completed_next_turn")
	})
	t.Run("failed_then_close", func(t *testing.T) {
		runCombo(t, "fail_after_delta", proxysdk.NotifyTurnFailed, "close", "zcode_r12_p2_01_failed_close")
	})
	t.Run("failed_then_next_turn", func(t *testing.T) {
		runCombo(t, "fail_after_delta", proxysdk.NotifyTurnFailed, "next_turn", "zcode_r12_p2_01_failed_next_turn")
	})

	t.Run("runtime_exit_mid_finalization_no_hang", func(t *testing.T) {
		// Verify Quarantine and ClearAllTerminalFinalizing immediately wake
		// callers blocked inside WaitIfTerminalFinalizing without hanging, even
		// if OnTerminal never runs because the runtime crashed or shut down.
		reg := NewSessionRegistry(t.TempDir())
		rec, err := reg.BeginAttach("r12-p2-exit", "native-exit", "ws")
		if err != nil {
			t.Fatalf("BeginAttach: %v", err)
		}
		reg.MarkRunning(rec, "tExit-1", "ntExit-1")
		reg.SetTerminalFinalizingIfActive("r12-p2-exit", "tExit-1")

		wokeQuarantine := make(chan struct{})
		go func() {
			reg.WaitIfTerminalFinalizing("r12-p2-exit")
			close(wokeQuarantine)
		}()
		time.Sleep(20 * time.Millisecond)
		reg.Quarantine(rec)
		select {
		case <-wokeQuarantine:
		case <-time.After(3 * time.Second):
			t.Fatalf("WaitIfTerminalFinalizing hung after Quarantine!")
		}

		// Also verify ClearAllTerminalFinalizing wakes waiters during shutdown.
		rec2, err := reg.BeginAttach("r12-p2-exit2", "native-exit2", "ws")
		if err != nil {
			t.Fatalf("BeginAttach 2: %v", err)
		}
		reg.MarkRunning(rec2, "tExit-2", "ntExit-2")
		reg.SetTerminalFinalizingIfActive("r12-p2-exit2", "tExit-2")

		wokeShutdown := make(chan struct{})
		go func() {
			reg.WaitIfTerminalFinalizing("r12-p2-exit2")
			close(wokeShutdown)
		}()
		time.Sleep(20 * time.Millisecond)
		reg.ClearAllTerminalFinalizing()
		select {
		case <-wokeShutdown:
		case <-time.After(3 * time.Second):
			t.Fatalf("WaitIfTerminalFinalizing hung after ClearAllTerminalFinalizing!")
		}

		// Also verify SetTerminalFinalizingIfActive is a no-op once OnTerminal
		// already transitioned the session to idle (preventing hangs when
		// buffered drain runs after OnTerminal).
		rec3, err := reg.BeginAttach("r12-p2-exit3", "native-exit3", "ws")
		if err != nil {
			t.Fatalf("BeginAttach 3: %v", err)
		}
		reg.MarkRunning(rec3, "tExit-3", "ntExit-3")
		reg.MarkIdleIfActive("r12-p2-exit3")
		reg.SetTerminalFinalizingIfActive("r12-p2-exit3", "tExit-3")
		wokeIdle := make(chan struct{})
		go func() {
			reg.WaitIfTerminalFinalizing("r12-p2-exit3")
			close(wokeIdle)
		}()
		select {
		case <-wokeIdle:
		case <-time.After(3 * time.Second):
			t.Fatalf("SetTerminalFinalizingIfActive on already-idle session caused hang!")
		}
	})
}

// P1-R13-01: A superseded stream's buffered runtime.error (from an earlier
// crashed runtime whose fork hold remained paused) must NEVER escape to the
// wire after a replacement attachment for the same sessionId stays attached,
// closes, crashes, or the service shuts down. All wire traces are validated
// against the unmodified TS HostProtocolValidator.
func TestR13_P1_01_ZcodeSupersededCrashNotificationNeverEscapes(t *testing.T) {
	runScenario := func(t *testing.T, scenario, fixtureName string) {
		h := startR11NDJSONServer(t, "normal", nil)

		// 1. Create A and run a turn so A can fork -> B.
		resA := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r13-01-A", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resA["error"] != nil {
			t.Fatalf("%s create A: %#v", scenario, resA)
		}
		streamA := resA["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
		if r := h.call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "r13-01-A", "streamId": streamA, "turnId": "tA-1",
			"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
		}); r["error"] != nil {
			t.Fatalf("%s turn A: %#v", scenario, r)
		}
		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r13-01-A"
		}, scenario+" A turn.completed")

		h.svc.mu.Lock()
		rt1 := h.svc.sessionRoutes["r13-01-A"].runtime
		wsKey := rt1.key
		h.svc.mu.Unlock()

		// 2. Pause old fork A -> B inside deferred releaseReservation AFTER its
		// successful response, keeping the old fork's session:r13-01-B hold active!
		var (
			hookMu           sync.Mutex
			pauseOldFork     = true
			forkPausedCh     = make(chan struct{})
			releaseOldForkCh = make(chan struct{})
			oldForkDoneCh    = make(chan struct{})
		)
		h.svc.mu.Lock()
		h.svc.beforeReleaseReservationDef = func(method, sid string) {
			hookMu.Lock()
			goPause := pauseOldFork && method == proxysdk.MethodSessionFork && sid == "r13-01-B"
			if goPause {
				pauseOldFork = false
			}
			hookMu.Unlock()
			if goPause {
				close(forkPausedCh)
				<-releaseOldForkCh
				close(oldForkDoneCh)
			}
		}
		h.svc.mu.Unlock()

		forkCh := h.sendReq(proxysdk.MethodSessionFork, map[string]any{
			"sourceSessionId": "r13-01-A",
			"sourceStreamId":  streamA,
			"sessionId":       "r13-01-B",
			"anchor":          map[string]any{"type": "head"},
		})
		forkResp := <-forkCh
		if forkResp["error"] != nil {
			t.Fatalf("%s fork A -> B failed: %#v", scenario, forkResp)
		}
		streamB1 := forkResp["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
		<-forkPausedCh

		// 3. Crash runtime 1 so streamB1's runtime.error is emitted and buffered
		// under the paused fork hold on session:r13-01-B.
		rt1.transport.mu.Lock()
		proc1 := rt1.transport.proc
		rt1.transport.mu.Unlock()
		if proc1 != nil && proc1.PID() > 0 {
			_ = syscall.Kill(-proc1.PID(), syscall.SIGKILL)
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			h.svc.mu.Lock()
			evicted := rt1.exited && h.svc.workspaceRuntimes[wsKey] == nil && h.svc.sessionRoutes["r13-01-B"] == nil
			h.svc.mu.Unlock()
			if evicted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		// 4. Reattach B with replacement stream streamB2 on a fresh runtime.
		resB2 := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r13-01-B", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resB2["error"] != nil {
			t.Fatalf("%s replacement create B failed: %#v", scenario, resB2)
		}
		streamB2 := resB2["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
		if streamB2 == streamB1 {
			t.Fatalf("%s expected distinct replacement streamId, got %s", scenario, streamB2)
		}

		switch scenario {
		case "replacement_stays_attached":
			// Release old fork hold while replacement B2 remains attached -> streamB1
			// MUST NOT escape, and B2 MUST continue working normally!
			close(releaseOldForkCh)
			<-oldForkDoneCh
			time.Sleep(30 * time.Millisecond)

			if r := h.call(proxysdk.MethodTurnStart, map[string]any{
				"sessionId": "r13-01-B", "streamId": streamB2, "turnId": "tB2-1",
				"input": []map[string]any{{"type": "text", "text": "replacement turn"}}, "config": map[string]any{},
			}); r["error"] != nil {
				t.Fatalf("%s turn.start B2 failed: %#v", scenario, r)
			}
			h.waitNotif(func(m string, pm map[string]any) bool {
				return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r13-01-B" && pm["streamId"] == streamB2
			}, scenario+" B2 turn.completed")
			if r := h.call(proxysdk.MethodSessionClose, map[string]any{
				"sessionId": "r13-01-B", "streamId": streamB2,
			}); r["error"] != nil {
				t.Fatalf("%s close B2 failed: %#v", scenario, r)
			}

		case "replacement_closes":
			// Close replacement B2 FIRST, THEN release old fork hold -> superseded
			// streamB1 runtime.error MUST NOT escape after B2's closure!
			if r := h.call(proxysdk.MethodSessionClose, map[string]any{
				"sessionId": "r13-01-B", "streamId": streamB2,
			}); r["error"] != nil {
				t.Fatalf("%s close B2 failed: %#v", scenario, r)
			}
			close(releaseOldForkCh)
			<-oldForkDoneCh
			time.Sleep(40 * time.Millisecond)

		case "replacement_crashes":
			// Crash replacement runtime 2 FIRST, THEN release old fork hold ->
			// streamB2's runtime.error MUST arrive, and streamB1's MUST NOT!
			h.svc.mu.Lock()
			rt2 := h.svc.sessionRoutes["r13-01-B"].runtime
			h.svc.mu.Unlock()
			rt2.transport.mu.Lock()
			proc2 := rt2.transport.proc
			rt2.transport.mu.Unlock()
			if proc2 != nil && proc2.PID() > 0 {
				_ = syscall.Kill(-proc2.PID(), syscall.SIGKILL)
			}
			d2 := time.Now().Add(5 * time.Second)
			for time.Now().Before(d2) {
				h.svc.mu.Lock()
				evicted := rt2.exited && h.svc.sessionRoutes["r13-01-B"] == nil
				h.svc.mu.Unlock()
				if evicted {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			close(releaseOldForkCh)
			<-oldForkDoneCh
			h.waitNotif(func(m string, pm map[string]any) bool {
				return m == proxysdk.NotifyRuntimeError && pm["sessionId"] == "r13-01-B" && pm["streamId"] == streamB2
			}, scenario+" B2 runtime.error")
			time.Sleep(30 * time.Millisecond)

		case "service_shutdown":
			// Close the shared service while old fork hold is still held, then
			// release old fork hold -> zero streamB1 notification may escape!
			_ = h.svc.Close()
			close(releaseOldForkCh)
			<-oldForkDoneCh
			time.Sleep(40 * time.Millisecond)
		}

		var trace []map[string]any
		if scenario == "service_shutdown" {
			// Service is already closed; close stdin pipe cleanly to drain RunServer.
			_ = h.inW.Close()
			<-h.serverDone
			<-h.readerDone
			h.wireMu.Lock()
			trace = append([]map[string]any(nil), h.wireTrace...)
			h.wireMu.Unlock()
		} else {
			trace = h.shutdownAndTrace()
		}

		// Assert ZERO notifications for superseded streamB1 ever reached the wire!
		for _, item := range trace {
			if item["kind"] != "notification" {
				continue
			}
			fr := item["frame"].(map[string]any)
			pm, _ := fr["params"].(map[string]any)
			if pm["sessionId"] == "r13-01-B" && pm["streamId"] == streamB1 {
				t.Fatalf("%s: superseded streamB1 (%s) notification escaped to wire: %#v", scenario, streamB1, fr)
			}
		}
		dumpConformanceFixture(fixtureName, map[string]any{"trace": trace})
	}

	t.Run("replacement_stays_attached", func(t *testing.T) {
		runScenario(t, "replacement_stays_attached", "zcode_r13_p1_01_replacement_attached")
	})
	t.Run("replacement_closes", func(t *testing.T) {
		runScenario(t, "replacement_closes", "zcode_r13_p1_01_replacement_closes")
	})
	t.Run("replacement_crashes", func(t *testing.T) {
		runScenario(t, "replacement_crashes", "zcode_r13_p1_01_replacement_crashes")
	})
	t.Run("service_shutdown", func(t *testing.T) {
		runScenario(t, "service_shutdown", "zcode_r13_p1_01_shutdown")
	})
}

// P1-R13-02: Double (and triple) workspace generation handoffs must NEVER lose
// quarantined ownership cleanup when generation 1's failed attachment cleanup
// releases while generation 3 has claimed ownership (claimedGen==3) but has
// not yet installed its registry (activeRegistry still generation 2).
func TestR13_P1_02_ZcodeDoubleHandoffPreservesQuarantinedCleanup(t *testing.T) {
	runDoubleHandoff := func(t *testing.T, mode string) {
		h := startR11NDJSONServer(t, "normal", nil)

		// 1. Establish generation 1 runtime with session A (plus seed for native_resume).
		resA := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r13-02-A", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resA["error"] != nil {
			t.Fatalf("%s create A: %#v", mode, resA)
		}
		streamA := resA["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
		if r := h.call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "r13-02-A", "streamId": streamA, "turnId": "tA-1",
			"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
		}); r["error"] != nil {
			t.Fatalf("%s turn A: %#v", mode, r)
		}
		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r13-02-A"
		}, mode+" A turn.completed")

		var resumeNativeID string
		if mode == "native_resume" {
			resSeed := h.call(proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": "r13-02-seed", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
			})
			if resSeed["error"] != nil {
				t.Fatalf("seed create: %#v", resSeed)
			}
			seedSess := resSeed["result"].(map[string]any)["session"].(map[string]any)
			resumeNativeID = seedSess["nativeSession"].(map[string]any)["id"].(string)
			if r := h.call(proxysdk.MethodSessionClose, map[string]any{
				"sessionId": "r13-02-seed", "streamId": seedSess["streamId"].(string),
			}); r["error"] != nil {
				t.Fatalf("seed close: %#v", r)
			}
		}

		h.svc.mu.Lock()
		rt1 := h.svc.sessionRoutes["r13-02-A"].runtime
		wsKey := rt1.key
		wsGuard := rt1.wsGuard
		h.svc.mu.Unlock()
		ownershipFile := rt1.adapter.registry.filePath()

		var (
			hookMu           sync.Mutex
			pausePub         = true
			pubPausedCh      = make(chan struct{})
			releasePubCh     = make(chan struct{})
			pauseCleanup     = true
			cleanupPausedCh  = make(chan struct{})
			releaseCleanupCh = make(chan struct{})
			pauseGen3        = false
			gen3PausedCh     = make(chan struct{})
			releaseGen3Ch    = make(chan struct{})
		)
		h.svc.mu.Lock()
		h.svc.beforePublishRoute = func(method, sid string) {
			hookMu.Lock()
			goPause := pausePub && sid == "r13-02-C"
			if goPause {
				pausePub = false
			}
			hookMu.Unlock()
			if goPause {
				close(pubPausedCh)
				<-releasePubCh
			}
		}
		h.svc.beforeCleanupFailedPublish = func(sid string) {
			hookMu.Lock()
			goPause := pauseCleanup && sid == "r13-02-C"
			if goPause {
				pauseCleanup = false
			}
			hookMu.Unlock()
			if goPause {
				close(cleanupPausedCh)
				<-releaseCleanupCh
			}
		}
		h.svc.mu.Unlock()

		// 2. Start failed C attachment on generation 1 and pause before publication.
		var cCh <-chan map[string]any
		switch mode {
		case "ordinary_create":
			cCh = h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": "r13-02-C", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
			})
		case "native_resume":
			cCh = h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
				"sessionId":     "r13-02-C",
				"workspace":     map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}},
				"nativeSession": map[string]any{"id": resumeNativeID, "history": "replay"},
				"config":        map[string]any{},
			})
		case "fork":
			cCh = h.sendReq(proxysdk.MethodSessionFork, map[string]any{
				"sourceSessionId": "r13-02-A", "sourceStreamId": streamA, "sessionId": "r13-02-C",
				"anchor": map[string]any{"type": "head"},
			})
		}
		<-pubPausedCh

		// 3. Crash generation 1 and wait for eviction (C is quarantined on disk!).
		rt1.transport.mu.Lock()
		proc1 := rt1.transport.proc
		rt1.transport.mu.Unlock()
		if proc1 != nil && proc1.PID() > 0 {
			_ = syscall.Kill(-proc1.PID(), syscall.SIGKILL)
		}
		d1 := time.Now().Add(5 * time.Second)
		for time.Now().Before(d1) {
			h.svc.mu.Lock()
			evicted := rt1.exited && h.svc.workspaceRuntimes[wsKey] == nil
			h.svc.mu.Unlock()
			if evicted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Release C publication -> fails -> pauses inside gen 1's cleanup!
		close(releasePubCh)
		<-cleanupPausedCh

		// 4. Install generation 2 (creating a session), then crash generation 2!
		resGen2 := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r13-02-G2", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resGen2["error"] != nil {
			t.Fatalf("%s create gen2 session failed: %#v", mode, resGen2)
		}
		h.svc.mu.Lock()
		rt2 := h.svc.workspaceRuntimes[wsKey]
		h.svc.mu.Unlock()
		if rt2 == nil || rt2 == rt1 {
			t.Fatalf("%s expected distinct gen 2 runtime", mode)
		}
		rt2.transport.mu.Lock()
		proc2 := rt2.transport.proc
		rt2.transport.mu.Unlock()
		if proc2 != nil && proc2.PID() > 0 {
			_ = syscall.Kill(-proc2.PID(), syscall.SIGKILL)
		}
		d2 := time.Now().Add(5 * time.Second)
		for time.Now().Before(d2) {
			h.svc.mu.Lock()
			evicted := rt2.exited && h.svc.workspaceRuntimes[wsKey] == nil
			h.svc.mu.Unlock()
			if evicted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		// 5. Arm wsGuard.afterClaimBeforeInstall so generation 3 pauses AFTER
		// claiming claimedGen==3 and BEFORE installing rt3 (activeRegistry is
		// still rt2 with activeGen==2!).
		wsGuard.mu.Lock()
		pauseGen3 = true
		wsGuard.afterClaimBeforeInstall = func() {
			hookMu.Lock()
			goPause := pauseGen3
			if goPause {
				pauseGen3 = false
			}
			hookMu.Unlock()
			if goPause {
				close(gen3PausedCh)
				<-releaseGen3Ch
			}
		}
		wsGuard.mu.Unlock()

		// Start creating live session D on generation 3 -> pauses mid-handoff!
		dCh := h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r13-02-D", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		<-gen3PausedCh

		// Verify double-handoff precondition: claimedGen > activeGen and activeRegistry == rt2!
		wsGuard.mu.Lock()
		claimed := wsGuard.claimedGen
		active := wsGuard.activeGen
		activeReg := wsGuard.activeRegistry
		wsGuard.mu.Unlock()
		if activeReg != rt2.adapter.registry || claimed <= active {
			t.Fatalf("%s expected double-handoff precondition (activeReg==rt2, claimed(%d)>active(%d))", mode, claimed, active)
		}

		// 6. Release gen 1 cleanup WHILE gen 3 is paused mid-handoff!
		close(releaseCleanupCh)
		cResp := <-cCh
		if cResp["error"] == nil {
			t.Fatalf("%s expected gen 1 C attachment to fail, got %#v", mode, cResp)
		}

		// 7. Finish generation 3 installation and D creation!
		close(releaseGen3Ch)
		dResp := <-dCh
		if dResp["error"] != nil {
			t.Fatalf("%s create D on gen 3 failed: %#v", mode, dResp)
		}
		streamD := dResp["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)

		// 8. Verify C is ABSENT from gen 3 registry & disk while live D survives!
		h.svc.mu.Lock()
		rt3 := h.svc.workspaceRuntimes[wsKey]
		h.svc.mu.Unlock()
		if rt3 == nil || rt3 == rt2 || rt3 == rt1 {
			t.Fatalf("%s expected distinct gen 3 runtime", mode)
		}
		if recC := rt3.adapter.registry.Get("r13-02-C"); recC != nil {
			t.Fatalf("%s stale quarantined C leaked into gen 3 registry after double handoff: %#v", mode, recC)
		}
		if recD := rt3.adapter.registry.Get("r13-02-D"); recD == nil {
			t.Fatalf("%s expected live D present in gen 3 registry", mode)
		}
		rawDisk, err := os.ReadFile(ownershipFile)
		if err != nil {
			t.Fatalf("%s read ownership file: %v", mode, err)
		}
		var doc persistedOwnershipFile
		if err := json.Unmarshal(rawDisk, &doc); err != nil {
			t.Fatalf("%s parse ownership file: %v", mode, err)
		}
		var diskHasC, diskHasD bool
		for _, e := range doc.Sessions {
			if e.SessionID == "r13-02-C" {
				diskHasC = true
			}
			if e.SessionID == "r13-02-D" {
				diskHasD = true
			}
		}
		if diskHasC || !diskHasD {
			t.Fatalf("%s expected diskHasC=false diskHasD=true, got diskHasC=%v diskHasD=%v (%s)",
				mode, diskHasC, diskHasD, string(rawDisk))
		}

		// 9. Verify retrying fork into C on gen 3 succeeds (no CONFLICT!) and session.get(C) succeeds!
		if r := h.call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "r13-02-D", "streamId": streamD, "turnId": "tD-1",
			"input": []map[string]any{{"type": "text", "text": "seed D"}}, "config": map[string]any{},
		}); r["error"] != nil {
			t.Fatalf("%s turn D failed: %#v", mode, r)
		}
		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r13-02-D"
		}, mode+" D turn.completed")

		forkRetry := h.call(proxysdk.MethodSessionFork, map[string]any{
			"sourceSessionId": "r13-02-D", "sourceStreamId": streamD, "sessionId": "r13-02-C",
			"anchor": map[string]any{"type": "head"},
		})
		if forkRetry["error"] != nil {
			t.Fatalf("%s retry fork into C on gen 3 failed: %#v", mode, forkRetry)
		}
		gotC := h.call(proxysdk.MethodSessionGet, map[string]any{"sessionId": "r13-02-C"})
		if gotC["error"] != nil {
			t.Fatalf("%s session.get(C) after retry fork failed: %#v", mode, gotC)
		}
		_ = h.shutdownAndTrace()
	}

	t.Run("ordinary_create", func(t *testing.T) { runDoubleHandoff(t, "ordinary_create") })
	t.Run("native_resume", func(t *testing.T) { runDoubleHandoff(t, "native_resume") })
	t.Run("fork", func(t *testing.T) { runDoubleHandoff(t, "fork") })

	t.Run("detach_force_double_and_triple_handoff", func(t *testing.T) {
		dataDir := t.TempDir()
		guard := &workspaceOwnershipGuard{}

		// Gen 1 attaches D (idle) and C (quarantined).
		r1, gen1 := NewSessionRegistryForWorkspace(dataDir, guard)
		recD, err := r1.BeginAttach("r13-df-D", "native-D", "ws")
		if err != nil {
			t.Fatalf("BeginAttach D: %v", err)
		}
		r1.MarkIdle(recD)
		recC, err := r1.BeginAttach("r13-df-C", "native-C", "ws")
		if err != nil {
			t.Fatalf("BeginAttach C: %v", err)
		}
		r1.Quarantine(recC)

		// Gen 2 installs and becomes activeRegistry (activeGen==2, claimedGen==2).
		r2, gen2 := NewSessionRegistryForWorkspace(dataDir, guard)
		if gen1 != 1 || gen2 != 2 || r2.Get("r13-df-C") == nil {
			t.Fatalf("expected gen1=1 gen2=2 and C loaded in r2")
		}

		// Gen 3 claims (claimedGen==3) and pauses before installing; activeRegistry is still r2!
		gen3Paused := make(chan struct{})
		releaseGen3 := make(chan struct{})
		gen4Paused := make(chan struct{})
		releaseGen4 := make(chan struct{})
		var hookCalls atomic.Int32
		guard.mu.Lock()
		guard.afterClaimBeforeInstall = func() {
			n := hookCalls.Add(1)
			if n == 1 {
				close(gen3Paused)
				<-releaseGen3
			} else if n == 2 {
				close(gen4Paused)
				<-releaseGen4
			}
		}
		guard.mu.Unlock()

		var r3, r4 *SessionRegistry
		r3Done := make(chan struct{})
		go func() {
			r3, _ = NewSessionRegistryForWorkspace(dataDir, guard)
			close(r3Done)
		}()
		<-gen3Paused

		// Gen 1 runs DetachForce during double handoff (activeRegistry==r2, activeGen==2, claimedGen==3)!
		r1.DetachForce(recC)

		// Also start Gen 4 (triple handoff: claimedGen==4 before Gen 3 installs!).
		r4Done := make(chan struct{})
		go func() {
			r4, _ = NewSessionRegistryForWorkspace(dataDir, guard)
			close(r4Done)
		}()
		<-gen4Paused

		// Release superseded Gen 3 first -> must NOT wipe pendingDetaches needed by Gen 4!
		close(releaseGen3)
		<-r3Done

		// Release Gen 4 -> must replay pendingDetaches, purge C from r4 & disk, and preserve D!
		close(releaseGen4)
		<-r4Done
		_ = r3

		if got := r4.Get("r13-df-C"); got != nil {
			t.Fatalf("expected r13-df-C purged from gen 4 registry after double/triple handoff, got %#v", got)
		}
		if got := r4.Get("r13-df-D"); got == nil {
			t.Fatalf("expected r13-df-D preserved in gen 4 registry")
		}
		rawDisk, err := os.ReadFile(r4.filePath())
		if err != nil {
			t.Fatalf("read ownership file: %v", err)
		}
		var doc persistedOwnershipFile
		if err := json.Unmarshal(rawDisk, &doc); err != nil {
			t.Fatalf("parse ownership file: %v", err)
		}
		var hasC, hasD bool
		for _, e := range doc.Sessions {
			if e.SessionID == "r13-df-C" {
				hasC = true
			}
			if e.SessionID == "r13-df-D" {
				hasD = true
			}
		}
		if hasC || !hasD {
			t.Fatalf("expected disk hasC=false hasD=true, got hasC=%v hasD=%v (%s)", hasC, hasD, string(rawDisk))
		}
	})
}

// P1-R14-01: A failed replacement attempt (CONFLICT or RUNTIME_ERROR rollback)
// after an earlier stream crashed with buffered turn output MUST NEVER discard
// the original stream's buffered notifications or prematurely retire its
// crashed-stream eligibility. All buffered frames + terminal must still reach
// the wire once the original hold releases, passing unmodified TS HostProtocolValidator.
func TestR14_P1_01_ZcodeFailedReplacementPreservesOriginalBufferedOutput(t *testing.T) {
	runCase := func(t *testing.T, failureKind, fixtureName string) {
		h := startR11NDJSONServer(t, "normal", nil)

		// 1. Create A and run a turn so A can fork -> B.
		resA := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r14-01-A", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resA["error"] != nil {
			t.Fatalf("%s create A: %#v", failureKind, resA)
		}
		streamA := resA["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
		if r := h.call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "r14-01-A", "streamId": streamA, "turnId": "tA-1",
			"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
		}); r["error"] != nil {
			t.Fatalf("%s turn A: %#v", failureKind, r)
		}
		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r14-01-A"
		}, failureKind+" A turn.completed")

		h.svc.mu.Lock()
		rt1 := h.svc.sessionRoutes["r14-01-A"].runtime
		wsKey := rt1.key
		h.svc.mu.Unlock()

		// 2. Fork A -> B and pause old fork's deferred releaseReservation AFTER
		// its successful response, keeping s.holds["session:r14-01-B"] active!
		var (
			hookMu           sync.Mutex
			pauseOldFork     = true
			forkPausedCh     = make(chan struct{})
			releaseOldForkCh = make(chan struct{})
			oldForkDoneCh    = make(chan struct{})
		)
		h.svc.mu.Lock()
		h.svc.beforeReleaseReservationDef = func(method, sid string) {
			hookMu.Lock()
			goPause := pauseOldFork && method == proxysdk.MethodSessionFork && sid == "r14-01-B"
			if goPause {
				pauseOldFork = false
			}
			hookMu.Unlock()
			if goPause {
				close(forkPausedCh)
				<-releaseOldForkCh
				close(oldForkDoneCh)
			}
		}
		h.svc.mu.Unlock()

		forkCh := h.sendReq(proxysdk.MethodSessionFork, map[string]any{
			"sourceSessionId": "r14-01-A",
			"sourceStreamId":  streamA,
			"sessionId":       "r14-01-B",
			"anchor":          map[string]any{"type": "head"},
		})
		forkResp := <-forkCh
		if forkResp["error"] != nil {
			t.Fatalf("%s fork A -> B failed: %#v", failureKind, forkResp)
		}
		streamB1 := forkResp["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
		<-forkPausedCh

		// 3. Accept and complete a turn on B while its notifications remain buffered
		// under the paused fork hold!
		if r := h.call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "r14-01-B", "streamId": streamB1, "turnId": "tB-1",
			"input": []map[string]any{{"type": "text", "text": "buffered turn on B"}}, "config": map[string]any{},
		}); r["error"] != nil {
			t.Fatalf("%s turn.start B failed: %#v", failureKind, r)
		}
		// Wait until B's turn has finished internally (all turn frames buffered in hold).
		turnDoneDeadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(turnDoneDeadline) {
			rec := rt1.adapter.registry.Get("r14-01-B")
			if rec != nil && rec.State == StateIdleOwned && rec.ActiveTurnID == "" {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		if rec := rt1.adapter.registry.Get("r14-01-B"); rec == nil || rec.State != StateIdleOwned {
			t.Fatalf("%s expected B turn completed internally before crash, got %#v", failureKind, rec)
		}

		// 4. Crash runtime 1 and wait for eviction (runtime.error also buffers behind hold).
		rt1.transport.mu.Lock()
		proc1 := rt1.transport.proc
		rt1.transport.mu.Unlock()
		if proc1 != nil && proc1.PID() > 0 {
			_ = syscall.Kill(-proc1.PID(), syscall.SIGKILL)
		}
		d1 := time.Now().Add(5 * time.Second)
		for time.Now().Before(d1) {
			h.svc.mu.Lock()
			evicted := rt1.exited && h.svc.workspaceRuntimes[wsKey] == nil && h.svc.sessionRoutes["r14-01-B"] == nil
			h.svc.mu.Unlock()
			if evicted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		// 5. Attempt a FAILED replacement for B!
		switch failureKind {
		case "conflict":
			// Create another live session in the same workspace to own nativeOtherID,
			// then attempt to create replacement B claiming that owned native session -> CONFLICT!
			resOther := h.call(proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": "r14-01-other", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
			})
			if resOther["error"] != nil {
				t.Fatalf("create other failed: %#v", resOther)
			}
			otherSess := resOther["result"].(map[string]any)["session"].(map[string]any)
			nativeOtherID := otherSess["nativeSession"].(map[string]any)["id"].(string)

			replResp := h.call(proxysdk.MethodSessionCreate, map[string]any{
				"sessionId":     "r14-01-B",
				"workspace":     map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}},
				"nativeSession": map[string]any{"id": nativeOtherID, "history": "replay"},
				"config":        map[string]any{},
			})
			errMap, _ := replResp["error"].(map[string]any)
			dataMap, _ := errMap["data"].(map[string]any)
			if errMap == nil || dataMap["domainCode"] != string(proxysdk.DomainConflict) {
				t.Fatalf("expected CONFLICT on conflicting replacement B, got %#v", replResp)
			}

		case "runtime_error_rollback":
			// Pause replacement B after provisional publication, BEFORE final isRuntimeAlive,
			// kill replacement runtime rt2 so rollbackUnemittedPublication runs -> RUNTIME_ERROR!
			var (
				pauseRollback     = true
				rollbackPausedCh  = make(chan struct{})
				releaseRollbackCh = make(chan struct{})
			)
			h.svc.mu.Lock()
			h.svc.afterPublishBeforeRespond = func(method, sid string) {
				hookMu.Lock()
				goPause := pauseRollback && method == proxysdk.MethodSessionCreate && sid == "r14-01-B"
				if goPause {
					pauseRollback = false
				}
				hookMu.Unlock()
				if goPause {
					close(rollbackPausedCh)
					<-releaseRollbackCh
				}
			}
			h.svc.mu.Unlock()

			replCh := h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": "r14-01-B", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
			})
			<-rollbackPausedCh

			h.svc.mu.Lock()
			rt2 := h.svc.workspaceRuntimes[wsKey]
			h.svc.mu.Unlock()
			if rt2 == nil || rt2 == rt1 {
				t.Fatalf("expected replacement runtime rt2 during rollback pause")
			}
			rt2.transport.mu.Lock()
			proc2 := rt2.transport.proc
			rt2.transport.mu.Unlock()
			if proc2 != nil && proc2.PID() > 0 {
				_ = syscall.Kill(-proc2.PID(), syscall.SIGKILL)
			}
			deadDeadline := time.Now().Add(5 * time.Second)
			for time.Now().Before(deadDeadline) && !rt2.transport.IsProcessDead() {
				time.Sleep(5 * time.Millisecond)
			}
			close(releaseRollbackCh)

			replResp := <-replCh
			errMap, _ := replResp["error"].(map[string]any)
			dataMap, _ := errMap["data"].(map[string]any)
			if errMap == nil || dataMap["domainCode"] != string(proxysdk.DomainRuntimeError) {
				t.Fatalf("expected RUNTIME_ERROR rollback on replacement B, got %#v", replResp)
			}
		}

		// 6. Release the original fork hold -> ALL buffered streamB1 frames (including
		// turn.started, turn.completed, and runtime.error) MUST reach the wire intact!
		close(releaseOldForkCh)
		<-oldForkDoneCh

		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r14-01-B" && pm["streamId"] == streamB1
		}, failureKind+" B1 turn.completed after failed replacement")
		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == proxysdk.NotifyRuntimeError && pm["sessionId"] == "r14-01-B" && pm["streamId"] == streamB1
		}, failureKind+" B1 runtime.error after failed replacement")

		trace := h.shutdownAndTrace()
		var b1Count int
		var sawStarted, sawCompleted, sawRuntimeErr bool
		for _, item := range trace {
			if item["kind"] != "notification" {
				continue
			}
			fr := item["frame"].(map[string]any)
			pm, _ := fr["params"].(map[string]any)
			if pm["sessionId"] != "r14-01-B" || pm["streamId"] != streamB1 {
				continue
			}
			b1Count++
			switch fr["method"] {
			case proxysdk.NotifyTurnStarted:
				sawStarted = true
			case proxysdk.NotifyTurnCompleted:
				sawCompleted = true
			case proxysdk.NotifyRuntimeError:
				sawRuntimeErr = true
			}
		}
		if !sawStarted || !sawCompleted || !sawRuntimeErr || b1Count < 4 {
			t.Fatalf("%s: expected original streamB1 buffered output preserved (started=%v completed=%v runtimeErr=%v count=%d)",
				failureKind, sawStarted, sawCompleted, sawRuntimeErr, b1Count)
		}
		dumpConformanceFixture(fixtureName, map[string]any{"trace": trace})
	}

	t.Run("conflict_replacement", func(t *testing.T) {
		runCase(t, "conflict", "zcode_r14_p1_01_conflict_preserves_output")
	})
	t.Run("runtime_error_rollback_replacement", func(t *testing.T) {
		runCase(t, "runtime_error_rollback", "zcode_r14_p1_01_rollback_preserves_output")
	})
}

// P2-R14-01: Temporary ownership-directory write failures during either
// generation installation or direct quarantined cleanup MUST retain pending
// cleanup intent so restoring writability (via next reload or explicit Persist)
// replays and persists cleanup without resurrecting quarantined entries.
func TestR14_P2_01_ZcodePersistFailureRetainsPendingOwnershipCleanup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("skipping chmod 0500 persistence failure test under root")
	}

	readDiskIDs := func(t *testing.T, fp string) map[string]OwnershipState {
		t.Helper()
		raw, err := os.ReadFile(fp)
		if err != nil {
			t.Fatalf("read %s: %v", fp, err)
		}
		var doc persistedOwnershipFile
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("unmarshal %s: %v", fp, err)
		}
		out := make(map[string]OwnershipState, len(doc.Sessions))
		for _, e := range doc.Sessions {
			out[e.SessionID] = e.State
		}
		return out
	}

	t.Run("generation_install_persist_failure", func(t *testing.T) {
		dataDir := t.TempDir()
		defer os.Chmod(dataDir, 0o700)
		guard := &workspaceOwnershipGuard{}

		r1, _ := NewSessionRegistryForWorkspace(dataDir, guard)
		recD, err := r1.BeginAttach("r14-p2-D", "native-D", "ws")
		if err != nil {
			t.Fatalf("BeginAttach D: %v", err)
		}
		r1.MarkIdle(recD)
		recC, err := r1.BeginAttach("r14-p2-C", "native-C", "ws")
		if err != nil {
			t.Fatalf("BeginAttach C: %v", err)
		}
		r1.Quarantine(recC)

		// Gen 2 installs cleanly.
		_, _ = NewSessionRegistryForWorkspace(dataDir, guard)

		// Pause Gen 3 mid-handoff so r1.DetachForce queues into pendingDetaches.
		gen3Paused := make(chan struct{})
		releaseGen3 := make(chan struct{})
		guard.mu.Lock()
		guard.afterClaimBeforeInstall = func() {
			close(gen3Paused)
			<-releaseGen3
		}
		guard.mu.Unlock()

		var r3 *SessionRegistry
		r3Done := make(chan struct{})
		go func() {
			r3, _ = NewSessionRegistryForWorkspace(dataDir, guard)
			close(r3Done)
		}()
		<-gen3Paused
		r1.DetachForce(recC)

		// Inject temporary write failure on dataDir before Gen 3 installs & persists!
		if err := os.Chmod(dataDir, 0o500); err != nil {
			t.Fatalf("chmod 0500: %v", err)
		}
		close(releaseGen3)
		<-r3Done

		if r3.LastPersistError() == nil {
			t.Fatalf("expected non-nil LastPersistError on unwritable dataDir during gen 3 install")
		}
		if r3.Get("r14-p2-C") != nil {
			t.Fatalf("expected C absent from r3 memory")
		}
		guard.mu.Lock()
		pendingLen := len(guard.pendingDetaches)
		guard.afterClaimBeforeInstall = nil
		guard.mu.Unlock()
		if pendingLen == 0 {
			t.Fatalf("expected pendingDetaches retained after failed persist during gen 3 install")
		}

		// Restore writability and reload Gen 4 -> C MUST NOT resurrect!
		if err := os.Chmod(dataDir, 0o700); err != nil {
			t.Fatalf("chmod 0700: %v", err)
		}
		r4, _ := NewSessionRegistryForWorkspace(dataDir, guard)
		if r4.LastPersistError() != nil {
			t.Fatalf("expected gen 4 persist success after restoring writability, got %v", r4.LastPersistError())
		}
		if r4.Get("r14-p2-C") != nil {
			t.Fatalf("C resurrected in gen 4 registry after reload: %#v", r4.Get("r14-p2-C"))
		}
		if r4.Get("r14-p2-D") == nil {
			t.Fatalf("expected D preserved in gen 4 registry")
		}
		guard.mu.Lock()
		pendingAfter := len(guard.pendingDetaches)
		guard.mu.Unlock()
		if pendingAfter != 0 {
			t.Fatalf("expected pendingDetaches cleared after successful gen 4 persist, got %d", pendingAfter)
		}
		disk := readDiskIDs(t, r4.filePath())
		if _, hasC := disk["r14-p2-C"]; hasC {
			t.Fatalf("C still present on disk after gen 4 recovery: %#v", disk)
		}
		if _, hasD := disk["r14-p2-D"]; !hasD {
			t.Fatalf("D missing from disk after gen 4 recovery: %#v", disk)
		}
	})

	t.Run("direct_quarantined_cleanup_persist_failure_reload_and_persist_recovery", func(t *testing.T) {
		for _, recoveryMode := range []string{"reload", "explicit_persist"} {
			t.Run(recoveryMode, func(t *testing.T) {
				dataDir := t.TempDir()
				defer os.Chmod(dataDir, 0o700)
				guard := &workspaceOwnershipGuard{}

				r1, _ := NewSessionRegistryForWorkspace(dataDir, guard)
				recD, err := r1.BeginAttach("r14-dir-D", "native-dir-D", "ws")
				if err != nil {
					t.Fatalf("BeginAttach D: %v", err)
				}
				r1.MarkIdle(recD)
				recC, err := r1.BeginAttach("r14-dir-C", "native-dir-C", "ws")
				if err != nil {
					t.Fatalf("BeginAttach C: %v", err)
				}
				r1.Quarantine(recC)

				// Gen 2 installs as active disk owner.
				r2, _ := NewSessionRegistryForWorkspace(dataDir, guard)
				if r2.Get("r14-dir-C") == nil {
					t.Fatalf("expected quarantined C loaded in r2")
				}

				// Inject write failure on dataDir, then run direct quarantined cleanup on r2!
				if err := os.Chmod(dataDir, 0o500); err != nil {
					t.Fatalf("chmod 0500: %v", err)
				}
				guard.recordOrDetachQuarantined(r1, "r14-dir-C", "native-dir-C")

				if r2.LastPersistError() == nil {
					t.Fatalf("expected non-nil LastPersistError on direct quarantined cleanup")
				}
				if r2.Get("r14-dir-C") != nil {
					t.Fatalf("expected C absent from r2 memory")
				}
				guard.mu.Lock()
				pendingLen := len(guard.pendingDetaches)
				guard.mu.Unlock()
				if pendingLen == 0 {
					t.Fatalf("expected pendingDetaches retained after direct cleanup persist failure")
				}

				// Restore writability!
				if err := os.Chmod(dataDir, 0o700); err != nil {
					t.Fatalf("chmod 0700: %v", err)
				}
				if recoveryMode == "explicit_persist" {
					if err := r2.Persist(); err != nil {
						t.Fatalf("r2.Persist() after restoring writability failed: %v", err)
					}
					guard.mu.Lock()
					pAfter := len(guard.pendingDetaches)
					guard.mu.Unlock()
					if pAfter != 0 {
						t.Fatalf("expected pendingDetaches cleared after r2.Persist(), got %d", pAfter)
					}
				}

				// Reload Gen 3 -> C MUST NOT resurrect in either recovery mode!
				r3, _ := NewSessionRegistryForWorkspace(dataDir, guard)
				if r3.Get("r14-dir-C") != nil {
					t.Fatalf("%s: C resurrected on gen 3 reload: %#v", recoveryMode, r3.Get("r14-dir-C"))
				}
				if r3.Get("r14-dir-D") == nil {
					t.Fatalf("%s: expected D preserved on gen 3 reload", recoveryMode)
				}
				guard.mu.Lock()
				pFinal := len(guard.pendingDetaches)
				guard.mu.Unlock()
				if pFinal != 0 {
					t.Fatalf("%s: expected pendingDetaches==0 after recovery, got %d", recoveryMode, pFinal)
				}
				disk := readDiskIDs(t, r3.filePath())
				if _, hasC := disk["r14-dir-C"]; hasC {
					t.Fatalf("%s: C still present on disk: %#v", recoveryMode, disk)
				}
				if _, hasD := disk["r14-dir-D"]; !hasD {
					t.Fatalf("%s: D missing from disk: %#v", recoveryMode, disk)
				}
			})
		}
	})
}

// P2-R14-02: crashedSessionStream must stay strictly bounded (<= maxTrackedClosedStreams)
// even after 10,000 distinct crashed session identities, retiring evicted stream IDs
// cleanly into bounded closedStreams and cleaning up on explicit retirement and shutdown.
func TestR14_P2_02_ZcodeCrashedSessionStreamHistoryBounded(t *testing.T) {
	svc := NewSharedService(SharedServiceOptions{DisableIdleParking: true})

	const totalCrashed = 10000
	svc.mu.Lock()
	for i := 0; i < totalCrashed; i++ {
		sid := fmt.Sprintf("r14-crashed-sess-%d", i)
		streamID := fmt.Sprintf("r14-crashed-stream-%d", i)
		svc.markCrashedSessionStreamLocked(sid, streamID)
	}
	crashedMapLen := len(svc.crashedSessionStream)
	crashedOrderLen := len(svc.crashedSessionStreamOrder)
	closedMapLen := len(svc.closedStreams)
	closedOrderLen := len(svc.closedStreamOrder)
	_, hasOldest := svc.crashedSessionStream["r14-crashed-sess-0"]
	newestStream := svc.crashedSessionStream[fmt.Sprintf("r14-crashed-sess-%d", totalCrashed-1)]
	svc.mu.Unlock()

	if crashedMapLen > maxTrackedClosedStreams || crashedOrderLen > maxTrackedClosedStreams {
		t.Fatalf("expected crashedSessionStream bounded <= %d, got map=%d order=%d",
			maxTrackedClosedStreams, crashedMapLen, crashedOrderLen)
	}
	if crashedMapLen != maxTrackedClosedStreams || crashedOrderLen != maxTrackedClosedStreams {
		t.Fatalf("expected exactly %d retained crashed entries, got map=%d order=%d",
			maxTrackedClosedStreams, crashedMapLen, crashedOrderLen)
	}
	if closedMapLen > maxTrackedClosedStreams || closedOrderLen > maxTrackedClosedStreams {
		t.Fatalf("expected closedStreams bounded <= %d, got map=%d order=%d",
			maxTrackedClosedStreams, closedMapLen, closedOrderLen)
	}
	if hasOldest {
		t.Fatalf("expected oldest crashed session r14-crashed-sess-0 to be evicted")
	}
	expectedNewest := fmt.Sprintf("r14-crashed-stream-%d", totalCrashed-1)
	if newestStream != expectedNewest {
		t.Fatalf("expected newest crashed stream %s retained, got %q", expectedNewest, newestStream)
	}

	// Verify explicit retirement removes from both map and order slice.
	svc.mu.Lock()
	retired := svc.retireCrashedSessionLocked(fmt.Sprintf("r14-crashed-sess-%d", totalCrashed-1), "")
	afterRetireMap := len(svc.crashedSessionStream)
	afterRetireOrder := len(svc.crashedSessionStreamOrder)
	svc.mu.Unlock()
	if retired != expectedNewest || afterRetireMap != maxTrackedClosedStreams-1 || afterRetireOrder != maxTrackedClosedStreams-1 {
		t.Fatalf("unexpected retire state: retired=%q map=%d order=%d", retired, afterRetireMap, afterRetireOrder)
	}

	// Verify shutdown clears both completely.
	_ = svc.Close()
	svc.mu.Lock()
	afterCloseMap := len(svc.crashedSessionStream)
	afterCloseOrder := len(svc.crashedSessionStreamOrder)
	svc.mu.Unlock()
	if afterCloseMap != 0 || afterCloseOrder != 0 {
		t.Fatalf("expected shutdown to clear crashedSessionStream (map=%d order=%d)", afterCloseMap, afterCloseOrder)
	}
}

// P1-R15-01: An uncommitted provisional replacement route MUST NOT preempt or
// truncate an in-flight notification drain of the outgoing crashed stream; if
// the provisional replacement rolls back, all frames of the outgoing stream
// reach the wire intact. Conversely, once a replacement commits, zero ghost
// frames from the superseded stream may appear after the committed response.
func TestR15_P1_01_ZcodeProvisionalReplacementDoesNotTruncateInFlightDrain(t *testing.T) {
	t.Run("provisional_rollback_preserves_inflight_drain", func(t *testing.T) {
		h := startR11NDJSONServer(t, "normal", nil)

		resA := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r15-01-A", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resA["error"] != nil {
			t.Fatalf("create A: %#v", resA)
		}
		streamA := resA["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
		if r := h.call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "r15-01-A", "streamId": streamA, "turnId": "tA-1",
			"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
		}); r["error"] != nil {
			t.Fatalf("turn A: %#v", r)
		}
		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r15-01-A"
		}, "A turn.completed")

		h.svc.mu.Lock()
		rt1 := h.svc.sessionRoutes["r15-01-A"].runtime
		wsKey := rt1.key
		h.svc.mu.Unlock()

		var (
			hookMu            sync.Mutex
			pauseOldFork      = true
			forkPausedCh      = make(chan struct{})
			releaseOldForkCh  = make(chan struct{})
			oldForkDoneCh     = make(chan struct{})
			pauseAfterStart   = true
			drainPausedCh     = make(chan struct{})
			releaseDrainCh    = make(chan struct{})
			pauseProvRollback = true
			provPausedCh      = make(chan struct{})
			releaseProvCh     = make(chan struct{})
		)
		h.svc.mu.Lock()
		h.svc.beforeReleaseReservationDef = func(method, sid string) {
			hookMu.Lock()
			goPause := pauseOldFork && method == proxysdk.MethodSessionFork && sid == "r15-01-B"
			if goPause {
				pauseOldFork = false
			}
			hookMu.Unlock()
			if goPause {
				close(forkPausedCh)
				<-releaseOldForkCh
				close(oldForkDoneCh)
			}
		}
		h.svc.afterPublishBeforeRespond = func(method, sid string) {
			hookMu.Lock()
			goPause := pauseProvRollback && method == proxysdk.MethodSessionCreate && sid == "r15-01-B"
			if goPause {
				pauseProvRollback = false
			}
			hookMu.Unlock()
			if goPause {
				close(provPausedCh)
				<-releaseProvCh
			}
		}
		h.svc.mu.Unlock()

		forkCh := h.sendReq(proxysdk.MethodSessionFork, map[string]any{
			"sourceSessionId": "r15-01-A", "sourceStreamId": streamA, "sessionId": "r15-01-B",
			"anchor": map[string]any{"type": "head"},
		})
		forkResp := <-forkCh
		if forkResp["error"] != nil {
			t.Fatalf("fork A -> B: %#v", forkResp)
		}
		streamB1 := forkResp["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
		<-forkPausedCh

		// Run & complete a turn on B while notifications stay buffered under fork hold.
		if r := h.call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "r15-01-B", "streamId": streamB1, "turnId": "tB-1",
			"input": []map[string]any{{"type": "text", "text": "buffered drain turn"}}, "config": map[string]any{},
		}); r["error"] != nil {
			t.Fatalf("turn.start B: %#v", r)
		}
		dTurn := time.Now().Add(5 * time.Second)
		for time.Now().Before(dTurn) {
			if rec := rt1.adapter.registry.Get("r15-01-B"); rec != nil && rec.State == StateIdleOwned && rec.ActiveTurnID == "" {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Crash runtime 1 so runtime.error also buffers behind hold.
		rt1.transport.mu.Lock()
		proc1 := rt1.transport.proc
		rt1.transport.mu.Unlock()
		if proc1 != nil && proc1.PID() > 0 {
			_ = syscall.Kill(-proc1.PID(), syscall.SIGKILL)
		}
		dEvict := time.Now().Add(5 * time.Second)
		for time.Now().Before(dEvict) {
			h.svc.mu.Lock()
			evicted := rt1.exited && h.svc.workspaceRuntimes[wsKey] == nil && h.svc.sessionRoutes["r15-01-B"] == nil
			h.svc.mu.Unlock()
			if evicted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Wrap emitSink to pause drainHoldLocked right AFTER delivering turn.started!
		h.svc.holdMu.Lock()
		origSink := h.svc.emitSink
		h.svc.emitSink = func(method string, params any) {
			origSink(method, params)
			if method == proxysdk.NotifyTurnStarted {
				if pm, ok := params.(map[string]any); ok && pm["sessionId"] == "r15-01-B" && pm["streamId"] == streamB1 {
					hookMu.Lock()
					goPause := pauseAfterStart
					if goPause {
						pauseAfterStart = false
					}
					hookMu.Unlock()
					if goPause {
						close(drainPausedCh)
						<-releaseDrainCh
					}
				}
			}
		}
		h.svc.holdMu.Unlock()

		// Release fork hold -> drain delivers turn.started and pauses mid-batch!
		close(releaseOldForkCh)
		<-drainPausedCh

		// Provisionally publish replacement B while original drain is paused mid-batch!
		replCh := h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r15-01-B", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		<-provPausedCh

		// Resume original drain WHILE provisional replacement route exists ->
		// remaining frames (including turn.completed + runtime.error) MUST NOT be dropped!
		close(releaseDrainCh)
		<-oldForkDoneCh
		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r15-01-B" && pm["streamId"] == streamB1
		}, "B1 turn.completed during provisional replacement")
		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == proxysdk.NotifyRuntimeError && pm["sessionId"] == "r15-01-B" && pm["streamId"] == streamB1
		}, "B1 runtime.error during provisional replacement")

		// Force provisional replacement to roll back with RUNTIME_ERROR!
		h.svc.mu.Lock()
		rt2 := h.svc.workspaceRuntimes[wsKey]
		h.svc.mu.Unlock()
		rt2.transport.mu.Lock()
		proc2 := rt2.transport.proc
		rt2.transport.mu.Unlock()
		if proc2 != nil && proc2.PID() > 0 {
			_ = syscall.Kill(-proc2.PID(), syscall.SIGKILL)
		}
		dDead := time.Now().Add(5 * time.Second)
		for time.Now().Before(dDead) && !rt2.transport.IsProcessDead() {
			time.Sleep(5 * time.Millisecond)
		}
		close(releaseProvCh)
		replResp := <-replCh
		errMap, _ := replResp["error"].(map[string]any)
		dataMap, _ := errMap["data"].(map[string]any)
		if errMap == nil || dataMap["domainCode"] != string(proxysdk.DomainRuntimeError) {
			t.Fatalf("expected RUNTIME_ERROR rollback, got %#v", replResp)
		}

		trace := h.shutdownAndTrace()
		var b1Count int
		var sawStarted, sawCompleted, sawErr bool
		for _, item := range trace {
			if item["kind"] != "notification" {
				continue
			}
			fr := item["frame"].(map[string]any)
			pm, _ := fr["params"].(map[string]any)
			if pm["sessionId"] != "r15-01-B" || pm["streamId"] != streamB1 {
				continue
			}
			b1Count++
			switch fr["method"] {
			case proxysdk.NotifyTurnStarted:
				sawStarted = true
			case proxysdk.NotifyTurnCompleted:
				sawCompleted = true
			case proxysdk.NotifyRuntimeError:
				sawErr = true
			}
		}
		if !sawStarted || !sawCompleted || !sawErr || b1Count < 4 {
			t.Fatalf("provisional replacement truncated in-flight drain: started=%v completed=%v err=%v count=%d",
				sawStarted, sawCompleted, sawErr, b1Count)
		}
		dumpConformanceFixture("zcode_r15_p1_01_provisional_rollback_drain", map[string]any{"trace": trace})
	})

	t.Run("committed_replacement_blocks_post_commit_ghosts", func(t *testing.T) {
		h := startR11NDJSONServer(t, "normal", nil)

		resA := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r15-01c-A", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resA["error"] != nil {
			t.Fatalf("create A: %#v", resA)
		}
		streamA := resA["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
		if r := h.call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "r15-01c-A", "streamId": streamA, "turnId": "tA-1",
			"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
		}); r["error"] != nil {
			t.Fatalf("turn A: %#v", r)
		}
		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r15-01c-A"
		}, "A turn.completed")

		h.svc.mu.Lock()
		rt1 := h.svc.sessionRoutes["r15-01c-A"].runtime
		wsKey := rt1.key
		h.svc.mu.Unlock()

		var (
			hookMu           sync.Mutex
			pauseOldFork     = true
			forkPausedCh     = make(chan struct{})
			releaseOldForkCh = make(chan struct{})
			oldForkDoneCh    = make(chan struct{})
			pauseAfterStart  = true
			drainPausedCh    = make(chan struct{})
			releaseDrainCh   = make(chan struct{})
		)
		h.svc.mu.Lock()
		h.svc.beforeReleaseReservationDef = func(method, sid string) {
			hookMu.Lock()
			goPause := pauseOldFork && method == proxysdk.MethodSessionFork && sid == "r15-01c-B"
			if goPause {
				pauseOldFork = false
			}
			hookMu.Unlock()
			if goPause {
				close(forkPausedCh)
				<-releaseOldForkCh
				close(oldForkDoneCh)
			}
		}
		h.svc.mu.Unlock()

		forkCh := h.sendReq(proxysdk.MethodSessionFork, map[string]any{
			"sourceSessionId": "r15-01c-A", "sourceStreamId": streamA, "sessionId": "r15-01c-B",
			"anchor": map[string]any{"type": "head"},
		})
		forkResp := <-forkCh
		if forkResp["error"] != nil {
			t.Fatalf("fork A -> B: %#v", forkResp)
		}
		streamB1 := forkResp["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
		<-forkPausedCh

		if r := h.call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "r15-01c-B", "streamId": streamB1, "turnId": "tB-1",
			"input": []map[string]any{{"type": "text", "text": "buffered turn"}}, "config": map[string]any{},
		}); r["error"] != nil {
			t.Fatalf("turn.start B: %#v", r)
		}
		dTurn := time.Now().Add(5 * time.Second)
		for time.Now().Before(dTurn) {
			if rec := rt1.adapter.registry.Get("r15-01c-B"); rec != nil && rec.State == StateIdleOwned && rec.ActiveTurnID == "" {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		rt1.transport.mu.Lock()
		proc1 := rt1.transport.proc
		rt1.transport.mu.Unlock()
		if proc1 != nil && proc1.PID() > 0 {
			_ = syscall.Kill(-proc1.PID(), syscall.SIGKILL)
		}
		dEvict := time.Now().Add(5 * time.Second)
		for time.Now().Before(dEvict) {
			h.svc.mu.Lock()
			evicted := rt1.exited && h.svc.workspaceRuntimes[wsKey] == nil && h.svc.sessionRoutes["r15-01c-B"] == nil
			h.svc.mu.Unlock()
			if evicted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		h.svc.holdMu.Lock()
		origSink := h.svc.emitSink
		h.svc.emitSink = func(method string, params any) {
			origSink(method, params)
			if method == proxysdk.NotifyTurnStarted {
				if pm, ok := params.(map[string]any); ok && pm["sessionId"] == "r15-01c-B" && pm["streamId"] == streamB1 {
					hookMu.Lock()
					goPause := pauseAfterStart
					if goPause {
						pauseAfterStart = false
					}
					hookMu.Unlock()
					if goPause {
						close(drainPausedCh)
						<-releaseDrainCh
					}
				}
			}
		}
		h.svc.holdMu.Unlock()

		close(releaseOldForkCh)
		<-drainPausedCh

		// Start live replacement B2 -> commits and waits in commitSupersedeCrashedStream
		// for in-flight drain to unwind before emitting replacement success response!
		replCh := h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r15-01c-B", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		// Wait until B2 has retired streamB1 and is waiting on drain completion, then release drain.
		dRetire := time.Now().Add(5 * time.Second)
		for time.Now().Before(dRetire) {
			h.svc.mu.Lock()
			retired := h.svc.closedStreams[streamB1]
			h.svc.mu.Unlock()
			if retired {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		close(releaseDrainCh)
		<-oldForkDoneCh

		replResp := <-replCh
		if replResp["error"] != nil {
			t.Fatalf("committed replacement B2 failed: %#v", replResp)
		}
		replReqID := replResp["id"]
		streamB2 := replResp["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)

		if r := h.call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "r15-01c-B", "streamId": streamB2, "turnId": "tB2-1",
			"input": []map[string]any{{"type": "text", "text": "post commit turn"}}, "config": map[string]any{},
		}); r["error"] != nil {
			t.Fatalf("turn.start B2: %#v", r)
		}
		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r15-01c-B" && pm["streamId"] == streamB2
		}, "B2 turn.completed")
		if r := h.call(proxysdk.MethodSessionClose, map[string]any{
			"sessionId": "r15-01c-B", "streamId": streamB2,
		}); r["error"] != nil {
			t.Fatalf("close B2: %#v", r)
		}

		trace := h.shutdownAndTrace()
		replRespIdx := -1
		for i, item := range trace {
			if item["kind"] == "response" {
				fr := item["frame"].(map[string]any)
				if fmt.Sprintf("%v", fr["id"]) == fmt.Sprintf("%v", replReqID) {
					replRespIdx = i
				}
			}
			if replRespIdx >= 0 && i > replRespIdx && item["kind"] == "notification" {
				fr := item["frame"].(map[string]any)
				pm, _ := fr["params"].(map[string]any)
				if pm["sessionId"] == "r15-01c-B" && pm["streamId"] == streamB1 {
					t.Fatalf("ghost frame from superseded streamB1 appeared AFTER committed replacement response: %#v", fr)
				}
			}
		}
		if replRespIdx < 0 {
			t.Fatalf("replacement response not found in trace")
		}
		dumpConformanceFixture("zcode_r15_p1_01_committed_no_ghosts", map[string]any{"trace": trace})
	})
}

// P1-R15-02: FIFO eviction of quiescent crashed-stream history MUST NEVER evict
// a crashed stream that still has held/undelivered buffered notifications (even
// after 4,096+ other sessions crash), while still enforcing the 4,096 cap once
// held notifications finish draining.
func TestR15_P1_02_ZcodeBulkCrashEvictionNeverDiscardsHeldTurnOutput(t *testing.T) {
	h := startR11NDJSONServer(t, "normal", nil)

	resA := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r15-02-A", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
	})
	if resA["error"] != nil {
		t.Fatalf("create A: %#v", resA)
	}
	streamA := resA["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
	if r := h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "r15-02-A", "streamId": streamA, "turnId": "tA-1",
		"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
	}); r["error"] != nil {
		t.Fatalf("turn A: %#v", r)
	}
	h.waitNotif(func(m string, pm map[string]any) bool {
		return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r15-02-A"
	}, "A turn.completed")

	h.svc.mu.Lock()
	rt1 := h.svc.sessionRoutes["r15-02-A"].runtime
	wsKey := rt1.key
	h.svc.mu.Unlock()

	var (
		hookMu           sync.Mutex
		pauseOldFork     = true
		forkPausedCh     = make(chan struct{})
		releaseOldForkCh = make(chan struct{})
		oldForkDoneCh    = make(chan struct{})
	)
	h.svc.mu.Lock()
	h.svc.beforeReleaseReservationDef = func(method, sid string) {
		hookMu.Lock()
		goPause := pauseOldFork && method == proxysdk.MethodSessionFork && sid == "r15-02-B"
		if goPause {
			pauseOldFork = false
		}
		hookMu.Unlock()
		if goPause {
			close(forkPausedCh)
			<-releaseOldForkCh
			close(oldForkDoneCh)
		}
	}
	h.svc.mu.Unlock()

	forkCh := h.sendReq(proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "r15-02-A", "sourceStreamId": streamA, "sessionId": "r15-02-B",
		"anchor": map[string]any{"type": "head"},
	})
	forkResp := <-forkCh
	if forkResp["error"] != nil {
		t.Fatalf("fork A -> B: %#v", forkResp)
	}
	streamB1 := forkResp["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
	<-forkPausedCh

	if r := h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "r15-02-B", "streamId": streamB1, "turnId": "tB-1",
		"input": []map[string]any{{"type": "text", "text": "held across 5000 crashes"}}, "config": map[string]any{},
	}); r["error"] != nil {
		t.Fatalf("turn.start B: %#v", r)
	}
	dTurn := time.Now().Add(5 * time.Second)
	for time.Now().Before(dTurn) {
		if rec := rt1.adapter.registry.Get("r15-02-B"); rec != nil && rec.State == StateIdleOwned && rec.ActiveTurnID == "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	rt1.transport.mu.Lock()
	proc1 := rt1.transport.proc
	rt1.transport.mu.Unlock()
	if proc1 != nil && proc1.PID() > 0 {
		_ = syscall.Kill(-proc1.PID(), syscall.SIGKILL)
	}
	dEvict := time.Now().Add(5 * time.Second)
	for time.Now().Before(dEvict) {
		h.svc.mu.Lock()
		evicted := rt1.exited && h.svc.workspaceRuntimes[wsKey] == nil && h.svc.sessionRoutes["r15-02-B"] == nil
		h.svc.mu.Unlock()
		if evicted {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if !h.svc.isStreamPinned(streamB1) {
		t.Fatalf("expected streamB1 to be pinned while notifications are buffered in hold")
	}

	// Crash 5,000 (> maxTrackedClosedStreams=4096) other distinct sessions while B is held!
	h.svc.mu.Lock()
	for i := 0; i < 5000; i++ {
		h.svc.markCrashedSessionStreamLocked(fmt.Sprintf("r15-bulk-other-%d", i), fmt.Sprintf("r15-bulk-stream-%d", i))
	}
	stillTracked := h.svc.crashedSessionStream["r15-02-B"] == streamB1
	notClosed := !h.svc.closedStreams[streamB1]
	quiescentDuringPin := 0
	for _, st := range h.svc.crashedSessionStream {
		if !h.svc.isStreamPinned(st) {
			quiescentDuringPin++
		}
	}
	h.svc.mu.Unlock()
	if !stillTracked || !notClosed {
		t.Fatalf("bulk crash eviction dropped pinned held streamB1: stillTracked=%v notClosed=%v", stillTracked, notClosed)
	}
	if quiescentDuringPin != maxTrackedClosedStreams {
		t.Fatalf("expected exactly %d quiescent crashed entries while held streams are pinned, got %d",
			maxTrackedClosedStreams, quiescentDuringPin)
	}

	// Release B's hold -> ALL held notifications (including turn.completed + runtime.error) MUST deliver!
	close(releaseOldForkCh)
	<-oldForkDoneCh
	h.waitNotif(func(m string, pm map[string]any) bool {
		return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r15-02-B" && pm["streamId"] == streamB1
	}, "B1 turn.completed after 5000 bulk crashes")
	h.waitNotif(func(m string, pm map[string]any) bool {
		return m == proxysdk.NotifyRuntimeError && pm["sessionId"] == "r15-02-B" && pm["streamId"] == streamB1
	}, "B1 runtime.error after 5000 bulk crashes")

	// Once both held streams finish draining and unpin, quiescent cap (<= 4096) MUST be enforced immediately!
	dCap := time.Now().Add(3 * time.Second)
	for time.Now().Before(dCap) && (h.svc.isStreamPinned(streamB1) || h.svc.isStreamPinned(streamA)) {
		time.Sleep(5 * time.Millisecond)
	}
	h.svc.mu.Lock()
	afterDrainLen := len(h.svc.crashedSessionStream)
	afterDrainOrderLen := len(h.svc.crashedSessionStreamOrder)
	h.svc.mu.Unlock()
	if h.svc.isStreamPinned(streamB1) || h.svc.isStreamPinned(streamA) {
		t.Fatalf("expected streamB1 and streamA unpinned after drain")
	}
	if afterDrainLen > maxTrackedClosedStreams || afterDrainOrderLen > maxTrackedClosedStreams {
		t.Fatalf("expected crashedSessionStream bounded <= %d after drain, got map=%d order=%d",
			maxTrackedClosedStreams, afterDrainLen, afterDrainOrderLen)
	}

	trace := h.shutdownAndTrace()
	var b1Count int
	var sawStarted, sawCompleted, sawErr bool
	for _, item := range trace {
		if item["kind"] != "notification" {
			continue
		}
		fr := item["frame"].(map[string]any)
		pm, _ := fr["params"].(map[string]any)
		if pm["sessionId"] != "r15-02-B" || pm["streamId"] != streamB1 {
			continue
		}
		b1Count++
		switch fr["method"] {
		case proxysdk.NotifyTurnStarted:
			sawStarted = true
		case proxysdk.NotifyTurnCompleted:
			sawCompleted = true
		case proxysdk.NotifyRuntimeError:
			sawErr = true
		}
	}
	if !sawStarted || !sawCompleted || !sawErr || b1Count < 4 {
		t.Fatalf("expected all held B1 frames delivered after 5000 bulk crashes: started=%v completed=%v err=%v count=%d",
			sawStarted, sawCompleted, sawErr, b1Count)
	}
	dumpConformanceFixture("zcode_r15_p1_02_bulk_crash_preserves_held_output", map[string]any{"trace": trace})
}

// P2-R15-01: When zcode-ownership.json is temporarily unreadable during a new
// generation's initialization (LastLoadError != nil), pendingDetaches MUST NOT
// be discarded, so the subsequent readable reload replays and persists cleanup
// without resurrecting quarantined sessions.
func TestR15_P2_01_ZcodeUnreadableReloadPreservesPendingCleanup(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("skipping chmod 0000 unreadable file test under root")
	}
	dataDir := t.TempDir()
	defer os.Chmod(dataDir, 0o700)
	guard := &workspaceOwnershipGuard{}

	r1, _ := NewSessionRegistryForWorkspace(dataDir, guard)
	recD, err := r1.BeginAttach("r15-unr-D", "native-unr-D", "ws")
	if err != nil {
		t.Fatalf("BeginAttach D: %v", err)
	}
	r1.MarkIdle(recD)
	recC, err := r1.BeginAttach("r15-unr-C", "native-unr-C", "ws")
	if err != nil {
		t.Fatalf("BeginAttach C: %v", err)
	}
	r1.Quarantine(recC)

	// Gen 2 installs; fail direct detach persist to queue pendingDetaches.
	r2, _ := NewSessionRegistryForWorkspace(dataDir, guard)
	fp := r2.filePath()
	defer os.Chmod(fp, 0o600)

	if err := os.Chmod(dataDir, 0o500); err != nil {
		t.Fatalf("chmod dir 0500: %v", err)
	}
	guard.recordOrDetachQuarantined(r1, "r15-unr-C", "native-unr-C")
	if err := os.Chmod(dataDir, 0o700); err != nil {
		t.Fatalf("chmod dir 0700: %v", err)
	}

	// Make zcode-ownership.json temporarily unreadable before Gen 3 initializes!
	if err := os.Chmod(fp, 0o000); err != nil {
		t.Fatalf("chmod file 0000: %v", err)
	}
	r3, _ := NewSessionRegistryForWorkspace(dataDir, guard)
	if r3.LastLoadError() == nil {
		t.Fatalf("expected LastLoadError != nil on unreadable ownership file")
	}
	guard.mu.Lock()
	pendingAfterUnreadable := len(guard.pendingDetaches)
	guard.mu.Unlock()
	if pendingAfterUnreadable == 0 {
		t.Fatalf("unreadable reload discarded pendingDetaches!")
	}

	// Even if r3 calls Persist while loadSucceeded==false, pendingDetaches stays protected;
	// restore readability and initialize Gen 4 -> C MUST NOT resurrect!
	if err := os.Chmod(fp, 0o600); err != nil {
		t.Fatalf("chmod file 0600: %v", err)
	}
	r4, _ := NewSessionRegistryForWorkspace(dataDir, guard)
	if r4.LastLoadError() != nil || r4.LastPersistError() != nil {
		t.Fatalf("gen 4 expected clean load+persist, loadErr=%v persistErr=%v", r4.LastLoadError(), r4.LastPersistError())
	}
	if r4.Get("r15-unr-C") != nil {
		t.Fatalf("quarantined C resurrected after unreadable reload recovery: %#v", r4.Get("r15-unr-C"))
	}
	if r4.Get("r15-unr-D") == nil {
		t.Fatalf("expected D preserved in gen 4")
	}
	guard.mu.Lock()
	pendingFinal := len(guard.pendingDetaches)
	guard.mu.Unlock()
	if pendingFinal != 0 {
		t.Fatalf("expected pendingDetaches==0 after readable recovery, got %d", pendingFinal)
	}
	raw, err := os.ReadFile(fp)
	if err != nil {
		t.Fatalf("read ownership file: %v", err)
	}
	var doc persistedOwnershipFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal ownership file: %v", err)
	}
	for _, e := range doc.Sessions {
		if e.SessionID == "r15-unr-C" {
			t.Fatalf("quarantined C remained on disk after recovery: %s", string(raw))
		}
	}
}

// P2-R15-02: Failed persistence and pending-detach registration MUST be atomic
// under guard.mu across generation handoffs, and Persist() on any active owner
// MUST reconcile pendingDetaches before writing disk so C can never be written
// back to disk and resurrected.
func TestR15_P2_02_ZcodeAtomicPendingRegistrationAcrossFailedPersistHandoff(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("skipping chmod 0500 persistence handoff test under root")
	}
	dataDir := t.TempDir()
	defer os.Chmod(dataDir, 0o700)
	guard := &workspaceOwnershipGuard{}

	r1, _ := NewSessionRegistryForWorkspace(dataDir, guard)
	recD, err := r1.BeginAttach("r15-atom-D", "native-atom-D", "ws")
	if err != nil {
		t.Fatalf("BeginAttach D: %v", err)
	}
	r1.MarkIdle(recD)
	recC, err := r1.BeginAttach("r15-atom-C", "native-atom-C", "ws")
	if err != nil {
		t.Fatalf("BeginAttach C: %v", err)
	}
	r1.Quarantine(recC)

	r2, _ := NewSessionRegistryForWorkspace(dataDir, guard)

	// 1. Fail direct detach persistence on r2 -> pendingDetaches MUST already be
	// registered atomically inside guard.mu BEFORE DetachQuarantinedByNative returns!
	if err := os.Chmod(dataDir, 0o500); err != nil {
		t.Fatalf("chmod 0500: %v", err)
	}
	r2.DetachQuarantinedByNative("r15-atom-C", "native-atom-C")
	if r2.LastPersistError() == nil {
		t.Fatalf("expected persist error on 0500 dataDir")
	}
	guard.mu.Lock()
	hasPendingImmediately := len(guard.pendingDetaches) > 0
	guard.mu.Unlock()
	if !hasPendingImmediately {
		t.Fatalf("expected pendingDetaches registered atomically inside guard.mu on failed persist")
	}

	// 2. Install Gen 3 immediately while still 0500 -> Gen 3 sees pendingDetaches,
	// strips C in memory, fails persist, and retains pendingDetaches!
	r3, _ := NewSessionRegistryForWorkspace(dataDir, guard)
	if r3.Get("r15-atom-C") != nil {
		t.Fatalf("expected gen 3 to strip quarantined C using atomically registered pendingDetaches")
	}
	if r3.LastPersistError() == nil {
		t.Fatalf("expected gen 3 persist error on 0500 dataDir")
	}

	// 3. Restore writability, call r3.Persist() -> writes clean disk without C & clears pendingDetaches.
	if err := os.Chmod(dataDir, 0o700); err != nil {
		t.Fatalf("chmod 0700: %v", err)
	}
	if err := r3.Persist(); err != nil {
		t.Fatalf("r3.Persist() failed: %v", err)
	}

	// 4. Defensive reconciliation check: even if a newer registry has stale C in memory
	// and a pending detach is added concurrently before Persist(), Persist() reconciles
	// pendingDetaches BEFORE serializing to disk so C is never written back!
	r4, _ := NewSessionRegistryForWorkspace(dataDir, guard)
	if r4.Get("r15-atom-C") != nil || r4.Get("r15-atom-D") == nil {
		t.Fatalf("expected gen 4 clean (C=nil, D!=nil), got C=%#v D=%#v", r4.Get("r15-atom-C"), r4.Get("r15-atom-D"))
	}
	r4.mu.Lock()
	r4.sessions["r15-late-C"] = &SessionRecord{
		SessionID: "r15-late-C", StreamID: "stale-r15-late-C", NativeSessionID: "native-late-C", State: StateQuarantined,
	}
	r4.order = append(r4.order, "r15-late-C")
	r4.byNative["native-late-C"] = "r15-late-C"
	r4.mu.Unlock()
	guard.mu.Lock()
	guard.addPendingDetachLocked("r15-late-C", "native-late-C")
	guard.mu.Unlock()

	if err := r4.Persist(); err != nil {
		t.Fatalf("r4.Persist() reconciliation failed: %v", err)
	}
	if r4.Get("r15-late-C") != nil {
		t.Fatalf("expected r4.Persist() to reconcile and delete stale r15-late-C from memory")
	}
	r5, _ := NewSessionRegistryForWorkspace(dataDir, guard)
	if r5.Get("r15-late-C") != nil {
		t.Fatalf("stale r15-late-C resurrected on gen 5 reload after r4.Persist()!")
	}
	if r5.Get("r15-atom-D") == nil {
		t.Fatalf("expected D preserved on gen 5 reload")
	}
}

// P1-R16-01: A registry whose initial disk load failed (temporarily unreadable
// or truncated JSON) MUST NEVER overwrite unrelated on-disk sessions (such as D)
// with incomplete in-memory state. Once valid disk contents return, creating E
// reconciles D from disk, persists both D and E, and reattaching D retains its
// original nativeSessionId. While disk remains unreadable/corrupt, Persist()
// and BeginAttach() fail closed without modifying disk.
func TestR16_P1_01_ZcodeFailedLoadNeverOverwritesUnrelatedOwnership(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("skipping chmod 0000 ownership load failure test under root")
	}

	runNDJSON := func(t *testing.T, corruptMode, fixtureName string) {
		h := startR11NDJSONServer(t, "normal", nil)

		// 1. Create session D on runtime 1 and record its original nativeSessionId.
		resD := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r16-D", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resD["error"] != nil {
			t.Fatalf("%s create D: %#v", corruptMode, resD)
		}
		origNativeD := resD["result"].(map[string]any)["session"].(map[string]any)["nativeSession"].(map[string]any)["id"].(string)

		h.svc.mu.Lock()
		rt1 := h.svc.sessionRoutes["r16-D"].runtime
		wsKey := rt1.key
		h.svc.mu.Unlock()
		fp := rt1.adapter.registry.filePath()
		defer os.Chmod(fp, 0o600)

		// Crash runtime 1 so D's ownership is preserved on disk as quarantined.
		rt1.transport.mu.Lock()
		proc1 := rt1.transport.proc
		rt1.transport.mu.Unlock()
		if proc1 != nil && proc1.PID() > 0 {
			_ = syscall.Kill(-proc1.PID(), syscall.SIGKILL)
		}
		dEvict := time.Now().Add(5 * time.Second)
		for time.Now().Before(dEvict) {
			h.svc.mu.Lock()
			evicted := rt1.exited && h.svc.workspaceRuntimes[wsKey] == nil
			h.svc.mu.Unlock()
			if evicted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		validBytes, err := os.ReadFile(fp)
		if err != nil {
			t.Fatalf("%s read valid ownership file: %v", corruptMode, err)
		}

		// 2. Make zcode-ownership.json temporarily unreadable or truncated BEFORE
		// replacement runtime 2 initializes, and pause E right after runtime 2 init
		// (before adapter.Handle) so we can restore valid disk before E creates!
		switch corruptMode {
		case "unreadable":
			if err := os.Chmod(fp, 0o000); err != nil {
				t.Fatalf("chmod 0000: %v", err)
			}
		case "truncated":
			if err := os.WriteFile(fp, []byte(`{"schemaVersion":1,"sessions":[{"sessionId":"r16-D"`), 0o600); err != nil {
				t.Fatalf("write truncated: %v", err)
			}
		}

		var (
			hookMu    sync.Mutex
			pauseE    = true
			ePausedCh = make(chan struct{})
			eResumeCh = make(chan struct{})
		)
		h.svc.mu.Lock()
		h.svc.beforeAdapterHandle = func(method, sid string) {
			hookMu.Lock()
			goPause := pauseE && method == proxysdk.MethodSessionCreate && sid == "r16-E"
			if goPause {
				pauseE = false
			}
			hookMu.Unlock()
			if goPause {
				close(ePausedCh)
				<-eResumeCh
			}
		}
		h.svc.mu.Unlock()

		eCh := h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r16-E", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		<-ePausedCh

		// Confirm replacement runtime 2 initialized with LastLoadError != nil!
		h.svc.mu.Lock()
		rt2 := h.svc.workspaceRuntimes[wsKey]
		h.svc.mu.Unlock()
		if rt2 == nil || rt2 == rt1 {
			t.Fatalf("%s expected replacement runtime rt2", corruptMode)
		}
		if rt2.adapter.registry.LastLoadError() == nil {
			t.Fatalf("%s expected rt2 initial LastLoadError != nil", corruptMode)
		}

		// 3. Restore valid disk contents BEFORE creating E!
		switch corruptMode {
		case "unreadable":
			if err := os.Chmod(fp, 0o600); err != nil {
				t.Fatalf("chmod 0600: %v", err)
			}
		case "truncated":
			if err := os.WriteFile(fp, validBytes, 0o600); err != nil {
				t.Fatalf("restore valid bytes: %v", err)
			}
		}

		// 4. Release E -> MUST reconcile D from disk, succeed, and persist BOTH D & E!
		close(eResumeCh)
		eResp := <-eCh
		if eResp["error"] != nil {
			t.Fatalf("%s create E failed after restoring disk: %#v", corruptMode, eResp)
		}

		rawAfterE, err := os.ReadFile(fp)
		if err != nil {
			t.Fatalf("%s read ownership after E: %v", corruptMode, err)
		}
		var doc persistedOwnershipFile
		if err := json.Unmarshal(rawAfterE, &doc); err != nil {
			t.Fatalf("%s unmarshal after E: %v", corruptMode, err)
		}
		var diskNativeD string
		var diskHasE bool
		for _, entry := range doc.Sessions {
			if entry.SessionID == "r16-D" {
				diskNativeD = entry.NativeSessionID
			}
			if entry.SessionID == "r16-E" {
				diskHasE = true
			}
		}
		if diskNativeD != origNativeD || !diskHasE {
			t.Fatalf("%s expected D(%s) and E on disk after creating E, got diskNativeD=%q diskHasE=%v (%s)",
				corruptMode, origNativeD, diskNativeD, diskHasE, string(rawAfterE))
		}

		// 5. Reattach D -> MUST retain its original nativeSessionId!
		reattachD := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r16-D", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if reattachD["error"] != nil {
			t.Fatalf("%s reattach D failed: %#v", corruptMode, reattachD)
		}
		gotNativeD := reattachD["result"].(map[string]any)["session"].(map[string]any)["nativeSession"].(map[string]any)["id"].(string)
		if gotNativeD != origNativeD {
			t.Fatalf("%s reattach D lost original nativeSessionId: want %s got %s", corruptMode, origNativeD, gotNativeD)
		}

		trace := h.shutdownAndTrace()
		dumpConformanceFixture(fixtureName, map[string]any{"trace": trace})
	}

	t.Run("ndjson_temporarily_unreadable_restores_D_and_persists_E", func(t *testing.T) {
		runNDJSON(t, "unreadable", "zcode_r16_p1_01_unreadable_reconcile")
	})
	t.Run("ndjson_temporarily_truncated_json_restores_D_and_persists_E", func(t *testing.T) {
		runNDJSON(t, "truncated", "zcode_r16_p1_01_truncated_reconcile")
	})

	t.Run("persistent_unreadable_and_truncated_fail_closed", func(t *testing.T) {
		for _, mode := range []string{"unreadable", "truncated"} {
			t.Run(mode, func(t *testing.T) {
				dataDir := t.TempDir()
				guard := &workspaceOwnershipGuard{}
				r1, _ := NewSessionRegistryForWorkspace(dataDir, guard)
				recD, err := r1.BeginAttach("r16-fc-D", "nat-fc-D", "ws")
				if err != nil {
					t.Fatalf("BeginAttach D: %v", err)
				}
				r1.MarkIdle(recD)
				fp := r1.filePath()
				defer os.Chmod(fp, 0o600)
				validBytes, err := os.ReadFile(fp)
				if err != nil {
					t.Fatalf("read valid bytes: %v", err)
				}

				guard.mu.Lock()
				guard.addPendingDetachLocked("r16-fc-C", "nat-fc-C")
				guard.mu.Unlock()

				const truncPayload = `{"schemaVersion":1,"sessions":[`
				if mode == "unreadable" {
					if err := os.Chmod(fp, 0o000); err != nil {
						t.Fatalf("chmod 0000: %v", err)
					}
				} else {
					if err := os.WriteFile(fp, []byte(truncPayload), 0o600); err != nil {
						t.Fatalf("write truncated: %v", err)
					}
				}

				r2, _ := NewSessionRegistryForWorkspace(dataDir, guard)
				if r2.LastLoadError() == nil || r2.loadSucceeded {
					t.Fatalf("%s expected failed initial load", mode)
				}

				// Explicit Persist() MUST fail closed (non-nil error) and leave disk untouched!
				if err := r2.Persist(); err == nil {
					t.Fatalf("%s expected Persist() to fail closed on failed-load registry, got nil", mode)
				}
				// BeginAttach() MUST fail closed without mutating in-memory registry or disk!
				if _, err := r2.BeginAttach("r16-fc-E", "nat-fc-E", "ws"); err == nil {
					t.Fatalf("%s expected BeginAttach() to fail closed while disk remains invalid", mode)
				}
				if r2.Get("r16-fc-E") != nil {
					t.Fatalf("%s expected E absent after failed BeginAttach", mode)
				}
				guard.mu.Lock()
				pendingStill := len(guard.pendingDetaches)
				guard.mu.Unlock()
				if pendingStill == 0 {
					t.Fatalf("%s expected pendingDetaches retained on fail-closed writes", mode)
				}

				// Verify disk file was NOT clobbered/overwritten!
				if mode == "unreadable" {
					if err := os.Chmod(fp, 0o600); err != nil {
						t.Fatalf("chmod 0600: %v", err)
					}
					afterBytes, err := os.ReadFile(fp)
					if err != nil || string(afterBytes) != string(validBytes) {
						t.Fatalf("unreadable file was modified during fail-closed writes!")
					}
				} else {
					afterBytes, err := os.ReadFile(fp)
					if err != nil || string(afterBytes) != truncPayload {
						t.Fatalf("truncated file was overwritten during fail-closed writes: %q", string(afterBytes))
					}
					if err := os.WriteFile(fp, validBytes, 0o600); err != nil {
						t.Fatalf("restore valid bytes: %v", err)
					}
				}

				// Once valid disk is restored, Persist() reconciles D and succeeds without removing D!
				if err := r2.Persist(); err != nil {
					t.Fatalf("%s expected Persist() to succeed after disk restored: %v", mode, err)
				}
				gotD := r2.Get("r16-fc-D")
				if gotD == nil || gotD.NativeSessionID != "nat-fc-D" {
					t.Fatalf("%s expected D reconciled with nat-fc-D, got %#v", mode, gotD)
				}
				r3, _ := NewSessionRegistryForWorkspace(dataDir, guard)
				if r3.Get("r16-fc-D") == nil || r3.Get("r16-fc-D").NativeSessionID != "nat-fc-D" {
					t.Fatalf("%s expected D preserved on disk after Persist()", mode)
				}
			})
		}
	})
}

// P2-R16-01: Structurally incomplete or malformed ownership documents (such as
// {"schemaVersion":1} without sessions, null sessions, non-object roots,
// invalid schemaVersion, trailing tokens, or malformed session elements) MUST
// fail load validation (LastLoadError != nil, loadSucceeded == false), retain
// pendingDetaches, refuse authoritative writes, and recover cleanly once a
// valid ownership file returns.
func TestR16_P2_01_ZcodeStructurallyIncompleteOwnershipRejected(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("skipping chmod 0500 ownership test under root")
	}

	invalidDocs := []struct {
		name string
		raw  string
	}{
		{"missing_sessions", `{"schemaVersion":1}`},
		{"null_sessions", `{"schemaVersion":1,"sessions":null}`},
		{"object_sessions", `{"schemaVersion":1,"sessions":{}}`},
		{"empty_object", `{}`},
		{"root_null", `null`},
		{"root_array", `[]`},
		{"root_primitive", `"hello"`},
		{"unsupported_schema_version", `{"schemaVersion":2,"sessions":[]}`},
		{"string_schema_version", `{"schemaVersion":"1","sessions":[]}`},
		{"float_schema_version", `{"schemaVersion":1.5,"sessions":[]}`},
		{"null_schema_version", `{"schemaVersion":null,"sessions":[]}`},
		{"trailing_garbage", `{"schemaVersion":1,"sessions":[]} trailing`},
		{"trailing_second_object", `{"schemaVersion":1,"sessions":[]}{}`},
		{"null_session_element", `{"schemaVersion":1,"sessions":[null]}`},
		{"missing_session_id", `{"schemaVersion":1,"sessions":[{"nativeSessionId":"n1","state":"quarantined"}]}`},
		{"empty_native_session_id", `{"schemaVersion":1,"sessions":[{"sessionId":"s1","nativeSessionId":"","state":"quarantined"}]}`},
		{"non_string_session_id", `{"schemaVersion":1,"sessions":[{"sessionId":123,"nativeSessionId":"n1","state":"quarantined"}]}`},
		{"invalid_state", `{"schemaVersion":1,"sessions":[{"sessionId":"s1","nativeSessionId":"n1","state":"bogus"}]}`},
		{"empty_state", `{"schemaVersion":1,"sessions":[{"sessionId":"s1","nativeSessionId":"n1","state":""}]}`},
	}

	for _, tc := range invalidDocs {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			defer os.Chmod(dataDir, 0o700)
			guard := &workspaceOwnershipGuard{}

			r1, _ := NewSessionRegistryForWorkspace(dataDir, guard)
			recD, err := r1.BeginAttach("r16-inv-D", "nat-inv-D", "ws")
			if err != nil {
				t.Fatalf("BeginAttach D: %v", err)
			}
			r1.MarkIdle(recD)
			recC, err := r1.BeginAttach("r16-inv-C", "nat-inv-C", "ws")
			if err != nil {
				t.Fatalf("BeginAttach C: %v", err)
			}
			r1.Quarantine(recC)

			// Gen 2 fails direct detach persist so pendingDetaches queues cleanup for C.
			r2, _ := NewSessionRegistryForWorkspace(dataDir, guard)
			fp := r2.filePath()
			if err := os.Chmod(dataDir, 0o500); err != nil {
				t.Fatalf("chmod 0500: %v", err)
			}
			guard.recordOrDetachQuarantined(r1, "r16-inv-C", "nat-inv-C")
			if err := os.Chmod(dataDir, 0o700); err != nil {
				t.Fatalf("chmod 0700: %v", err)
			}
			validBytes, err := os.ReadFile(fp)
			if err != nil {
				t.Fatalf("read valid bytes: %v", err)
			}

			// Temporarily replace disk with structurally invalid document!
			if err := os.WriteFile(fp, []byte(tc.raw), 0o600); err != nil {
				t.Fatalf("write invalid doc: %v", err)
			}
			r3, _ := NewSessionRegistryForWorkspace(dataDir, guard)
			if r3.LastLoadError() == nil {
				t.Fatalf("%s: expected LastLoadError != nil for %q", tc.name, tc.raw)
			}
			if r3.loadSucceeded {
				t.Fatalf("%s: expected loadSucceeded == false", tc.name)
			}
			guard.mu.Lock()
			pendingAfterInvalid := len(guard.pendingDetaches)
			guard.mu.Unlock()
			if pendingAfterInvalid == 0 {
				t.Fatalf("%s: structurally invalid document discarded pendingDetaches!", tc.name)
			}
			if err := r3.Persist(); err == nil {
				t.Fatalf("%s: expected Persist() to refuse overwriting invalid document", tc.name)
			}
			if diskNow, err := os.ReadFile(fp); err != nil || string(diskNow) != tc.raw {
				t.Fatalf("%s: invalid document was overwritten during Persist() refusal", tc.name)
			}

			// Restore valid disk -> Gen 4 MUST load cleanly, purge C, preserve D, and clear pendingDetaches!
			if err := os.WriteFile(fp, validBytes, 0o600); err != nil {
				t.Fatalf("restore valid bytes: %v", err)
			}
			r4, _ := NewSessionRegistryForWorkspace(dataDir, guard)
			if r4.LastLoadError() != nil || r4.LastPersistError() != nil || !r4.loadSucceeded {
				t.Fatalf("%s: gen 4 recovery failed: loadErr=%v persistErr=%v loadSucceeded=%v",
					tc.name, r4.LastLoadError(), r4.LastPersistError(), r4.loadSucceeded)
			}
			if r4.Get("r16-inv-C") != nil {
				t.Fatalf("%s: C resurrected after recovery from structurally invalid doc: %#v", tc.name, r4.Get("r16-inv-C"))
			}
			if r4.Get("r16-inv-D") == nil {
				t.Fatalf("%s: expected D preserved after recovery", tc.name)
			}
			guard.mu.Lock()
			pendingFinal := len(guard.pendingDetaches)
			guard.mu.Unlock()
			if pendingFinal != 0 {
				t.Fatalf("%s: expected pendingDetaches==0 after recovery, got %d", tc.name, pendingFinal)
			}
		})
	}

	t.Run("valid_empty_sessions_array_accepted", func(t *testing.T) {
		dataDir := t.TempDir()
		fp := filepath.Join(dataDir, "zcode-ownership.json")
		if err := os.WriteFile(fp, []byte(`{"schemaVersion":1,"sessions":[]}`), 0o600); err != nil {
			t.Fatalf("write empty valid doc: %v", err)
		}
		reg := NewSessionRegistry(dataDir)
		if reg.LastLoadError() != nil || !reg.loadSucceeded {
			t.Fatalf("expected valid empty sessions array accepted, err=%v", reg.LastLoadError())
		}
		if err := reg.Persist(); err != nil {
			t.Fatalf("Persist() on valid empty registry failed: %v", err)
		}
	})
}

// P1-R17-01: Ownership parsing, recovery-merge, and runtime attach/reattach
// MUST enforce a strict 1-to-1 bijection (hostSessionId <-> nativeSessionId).
// Duplicate nativeSessionId or duplicate sessionId fail closed on load/merge,
// and attachProjector refuses cross-session native collisions.
func TestR17_P1_01_ZcodeDuplicateOwnershipIdentitiesRejected(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("skipping chmod 0500 ownership test under root")
	}

	t.Run("duplicate_native_and_host_ids_rejected_on_load", func(t *testing.T) {
		cases := []struct {
			name string
			raw  string
		}{
			{
				name: "duplicate_native_session_id",
				raw:  `{"schemaVersion":1,"sessions":[{"sessionId":"r17-D","nativeSessionId":"nat-shared","state":"quarantined","updatedAt":"2026-12-13T10:00:00Z"},{"sessionId":"r17-X","nativeSessionId":"nat-shared","state":"quarantined","updatedAt":"2026-12-13T10:00:01Z"}]}`,
			},
			{
				name: "duplicate_host_session_id",
				raw:  `{"schemaVersion":1,"sessions":[{"sessionId":"r17-D","nativeSessionId":"nat-1","state":"quarantined","updatedAt":"2026-12-13T10:00:00Z"},{"sessionId":"r17-D","nativeSessionId":"nat-2","state":"quarantined","updatedAt":"2026-12-13T10:00:01Z"}]}`,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dataDir := t.TempDir()
				guard := &workspaceOwnershipGuard{}
				guard.mu.Lock()
				guard.addPendingDetachLocked("r17-pending-C", "nat-pending-C")
				guard.mu.Unlock()

				fp := filepath.Join(dataDir, "zcode-ownership.json")
				if err := os.WriteFile(fp, []byte(tc.raw), 0o600); err != nil {
					t.Fatalf("write invalid bijection file: %v", err)
				}
				r1, _ := NewSessionRegistryForWorkspace(dataDir, guard)
				if r1.LastLoadError() == nil || r1.loadSucceeded {
					t.Fatalf("%s expected load rejection, err=%v loadSucceeded=%v", tc.name, r1.LastLoadError(), r1.loadSucceeded)
				}
				if err := r1.EnsureReady(); err == nil {
					t.Fatalf("%s expected EnsureReady error", tc.name)
				}
				if err := r1.Persist(); err == nil {
					t.Fatalf("%s expected Persist fail-closed error", tc.name)
				}
				if diskNow, err := os.ReadFile(fp); err != nil || string(diskNow) != tc.raw {
					t.Fatalf("%s expected disk file untouched on fail-closed refusal", tc.name)
				}
				guard.mu.Lock()
				pLen := len(guard.pendingDetaches)
				guard.mu.Unlock()
				if pLen == 0 {
					t.Fatalf("%s expected pendingDetaches retained", tc.name)
				}
			})
		}
	})

	t.Run("recovery_merge_conflict_fails_closed", func(t *testing.T) {
		for _, kind := range []string{"host_id_conflict", "native_id_conflict"} {
			t.Run(kind, func(t *testing.T) {
				dataDir := t.TempDir()
				guard := &workspaceOwnershipGuard{}
				fp := filepath.Join(dataDir, "zcode-ownership.json")
				if err := os.WriteFile(fp, []byte(`{corrupt`), 0o600); err != nil {
					t.Fatalf("write corrupt: %v", err)
				}
				r, _ := NewSessionRegistryForWorkspace(dataDir, guard)
				if r.loadSucceeded {
					t.Fatalf("expected failed initial load")
				}
				// Seed an in-memory binding D -> nat-1 while loadSucceeded is false.
				r.mu.Lock()
				r.sessions["D"] = &SessionRecord{
					SessionID: "D", StreamID: "stream-D", NativeSessionID: "nat-1",
					State: StateIdleOwned, CreatedAt: NowISO(), UpdatedAt: NowISO(),
				}
				r.order = []string{"D"}
				r.byNative["nat-1"] = "D"
				r.mu.Unlock()

				var conflictDoc string
				if kind == "host_id_conflict" {
					conflictDoc = `{"schemaVersion":1,"sessions":[{"sessionId":"D","nativeSessionId":"nat-2","state":"quarantined","updatedAt":"2026-12-13T10:00:00Z"}]}`
				} else {
					conflictDoc = `{"schemaVersion":1,"sessions":[{"sessionId":"X","nativeSessionId":"nat-1","state":"quarantined","updatedAt":"2026-12-13T10:00:00Z"}]}`
				}
				if err := os.WriteFile(fp, []byte(conflictDoc), 0o600); err != nil {
					t.Fatalf("write conflict doc: %v", err)
				}
				if err := r.EnsureReady(); err == nil {
					t.Fatalf("%s expected EnsureReady to reject merge conflict", kind)
				}
				if err := r.Persist(); err == nil {
					t.Fatalf("%s expected Persist to reject merge conflict", kind)
				}
				if r.loadSucceeded {
					t.Fatalf("%s expected loadSucceeded to remain false after merge conflict", kind)
				}
				if diskNow, err := os.ReadFile(fp); err != nil || string(diskNow) != conflictDoc {
					t.Fatalf("%s expected disk untouched after merge conflict", kind)
				}
			})
		}
	})

	t.Run("ndjson_duplicate_native_cannot_cross_route_turns", func(t *testing.T) {
		h := startR11NDJSONServer(t, "normal", nil)

		resD := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r17-01-D", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resD["error"] != nil {
			t.Fatalf("create D: %#v", resD)
		}
		origNativeD := resD["result"].(map[string]any)["session"].(map[string]any)["nativeSession"].(map[string]any)["id"].(string)

		h.svc.mu.Lock()
		rt1 := h.svc.sessionRoutes["r17-01-D"].runtime
		wsKey := rt1.key
		h.svc.mu.Unlock()
		fp := rt1.adapter.registry.filePath()

		rt1.transport.mu.Lock()
		proc1 := rt1.transport.proc
		rt1.transport.mu.Unlock()
		if proc1 != nil && proc1.PID() > 0 {
			_ = syscall.Kill(-proc1.PID(), syscall.SIGKILL)
		}
		dEvict := time.Now().Add(5 * time.Second)
		for time.Now().Before(dEvict) {
			h.svc.mu.Lock()
			evicted := rt1.exited && h.svc.workspaceRuntimes[wsKey] == nil
			h.svc.mu.Unlock()
			if evicted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		validBytes, err := os.ReadFile(fp)
		if err != nil {
			t.Fatalf("read valid ownership: %v", err)
		}
		// Inject duplicate nativeSessionId across distinct Host sessions D and X!
		dupDoc := fmt.Sprintf(
			`{"schemaVersion":1,"sessions":[{"sessionId":"r17-01-D","nativeSessionId":%q,"state":"quarantined","updatedAt":"2026-12-13T10:00:00Z"},{"sessionId":"r17-01-X","nativeSessionId":%q,"state":"quarantined","updatedAt":"2026-12-13T10:00:01Z"}]}`,
			origNativeD, origNativeD,
		)
		if err := os.WriteFile(fp, []byte(dupDoc), 0o600); err != nil {
			t.Fatalf("write dupDoc: %v", err)
		}

		// Both D and X MUST fail closed with RUNTIME_ERROR (never attach both!).
		for _, sid := range []string{"r17-01-D", "r17-01-X"} {
			resp := h.call(proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": sid, "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
			})
			errMap, _ := resp["error"].(map[string]any)
			dataMap, _ := errMap["data"].(map[string]any)
			if errMap == nil || dataMap["domainCode"] != string(proxysdk.DomainRuntimeError) {
				t.Fatalf("expected RUNTIME_ERROR for duplicate-native session %s, got %#v", sid, resp)
			}
		}

		// Restore valid single-owner document -> D reattaches cleanly and turns route ONLY to D!
		if err := os.WriteFile(fp, validBytes, 0o600); err != nil {
			t.Fatalf("restore validBytes: %v", err)
		}
		reD := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r17-01-D", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if reD["error"] != nil {
			t.Fatalf("reattach D after restoring valid file: %#v", reD)
		}
		sessD := reD["result"].(map[string]any)["session"].(map[string]any)
		if sessD["nativeSession"].(map[string]any)["id"] != origNativeD {
			t.Fatalf("expected D nativeSessionId=%s, got %#v", origNativeD, sessD)
		}
		streamD := sessD["streamId"].(string)
		if r := h.call(proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "r17-01-D", "streamId": streamD, "turnId": "tD-1",
			"input": []map[string]any{{"type": "text", "text": "no cross-routing"}}, "config": map[string]any{},
		}); r["error"] != nil {
			t.Fatalf("turn.start D: %#v", r)
		}
		h.waitNotif(func(m string, pm map[string]any) bool {
			return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r17-01-D" && pm["turnId"] == "tD-1"
		}, "D turn.completed")
		if r := h.call(proxysdk.MethodSessionClose, map[string]any{
			"sessionId": "r17-01-D", "streamId": streamD,
		}); r["error"] != nil {
			t.Fatalf("close D: %#v", r)
		}

		trace := h.shutdownAndTrace()
		dumpConformanceFixture("zcode_r17_p1_01_duplicate_native_rejected", map[string]any{"trace": trace})
	})

	t.Run("adapter_attach_projector_rejects_cross_session_native_collision", func(t *testing.T) {
		a := NewZcodeAdapter(NewZCodeTransport(TransportOptions{}), AdapterOptions{})
		a.mu.Lock()
		a.projectors["nat-shared"] = NewSessionProjector(ProjectorServices{
			GianSessionID:   "D",
			NativeSessionID: "nat-shared",
		})
		a.mu.Unlock()
		err := a.attachProjector(context.Background(), &SessionRecord{
			SessionID:       "X",
			StreamID:        "stream-X",
			NativeSessionID: "nat-shared",
		})
		var se *ServiceError
		if !errors.As(err, &se) || se.DomainCode != string(proxysdk.DomainSessionBusy) {
			t.Fatalf("expected SESSION_BUSY on cross-session attachProjector, got %v", err)
		}
	})
}

// P1-R17-02: Duplicate JSON keys at any object level (including Unicode-escaped
// equivalent keys such as \u0073essions vs sessions) MUST be rejected during
// ownership load, preserving pendingDetaches and recovering D's original native
// identity once valid disk contents return.
func TestR17_P1_02_ZcodeDuplicateJSONKeysRejected(t *testing.T) {
	dupDocs := []struct {
		name string
		raw  string
	}{
		{"dup_root_schemaVersion", `{"schemaVersion":2,"schemaVersion":1,"sessions":[]}`},
		{"dup_root_escaped_schemaVersion", `{"schemaVersion":1,"\u0073chemaVersion":1,"sessions":[]}`},
		{"dup_root_sessions", `{"schemaVersion":1,"sessions":[{"sessionId":"D","nativeSessionId":"n1","state":"quarantined","updatedAt":"2026-12-13T10:00:00Z"}],"sessions":[]}`},
		{"dup_root_escaped_sessions", `{"schemaVersion":1,"sessions":[{"sessionId":"D","nativeSessionId":"n1","state":"quarantined","updatedAt":"2026-12-13T10:00:00Z"}],"\u0073essions":[]}`},
		{"dup_entry_sessionId", `{"schemaVersion":1,"sessions":[{"sessionId":"D","sessionId":"X","nativeSessionId":"n1","state":"quarantined","updatedAt":"2026-12-13T10:00:00Z"}]}`},
		{"dup_entry_escaped_sessionId", `{"schemaVersion":1,"sessions":[{"sessionId":"D","\u0073essionId":"X","nativeSessionId":"n1","state":"quarantined","updatedAt":"2026-12-13T10:00:00Z"}]}`},
		{"dup_entry_nativeSessionId", `{"schemaVersion":1,"sessions":[{"sessionId":"D","nativeSessionId":"n1","nativeSessionId":"n2","state":"quarantined","updatedAt":"2026-12-13T10:00:00Z"}]}`},
		{"dup_entry_updatedAt", `{"schemaVersion":1,"sessions":[{"sessionId":"D","nativeSessionId":"n1","state":"quarantined","updatedAt":"2026-12-13T10:00:00Z","updatedAt":"2026-12-13T10:01:00Z"}]}`},
	}

	for _, tc := range dupDocs {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			guard := &workspaceOwnershipGuard{}
			guard.mu.Lock()
			guard.addPendingDetachLocked("r17-dup-C", "nat-dup-C")
			guard.mu.Unlock()

			fp := filepath.Join(dataDir, "zcode-ownership.json")
			if err := os.WriteFile(fp, []byte(tc.raw), 0o600); err != nil {
				t.Fatalf("write dup key doc: %v", err)
			}
			r, _ := NewSessionRegistryForWorkspace(dataDir, guard)
			if r.LastLoadError() == nil || r.loadSucceeded {
				t.Fatalf("%s: expected duplicate-key load rejection, err=%v loadSucceeded=%v", tc.name, r.LastLoadError(), r.loadSucceeded)
			}
			if err := r.Persist(); err == nil {
				t.Fatalf("%s: expected Persist() to fail closed", tc.name)
			}
			if diskNow, err := os.ReadFile(fp); err != nil || string(diskNow) != tc.raw {
				t.Fatalf("%s: disk overwritten on fail-closed refusal", tc.name)
			}
			guard.mu.Lock()
			pLen := len(guard.pendingDetaches)
			guard.mu.Unlock()
			if pLen == 0 {
				t.Fatalf("%s: duplicate-key load discarded pendingDetaches", tc.name)
			}
		})
	}

	t.Run("ndjson_escaped_dup_key_recovers_D_on_restore", func(t *testing.T) {
		h := startR11NDJSONServer(t, "normal", nil)

		resD := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r17-02-D", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resD["error"] != nil {
			t.Fatalf("create D: %#v", resD)
		}
		origNativeD := resD["result"].(map[string]any)["session"].(map[string]any)["nativeSession"].(map[string]any)["id"].(string)

		h.svc.mu.Lock()
		rt1 := h.svc.sessionRoutes["r17-02-D"].runtime
		wsKey := rt1.key
		h.svc.mu.Unlock()
		fp := rt1.adapter.registry.filePath()

		rt1.transport.mu.Lock()
		proc1 := rt1.transport.proc
		rt1.transport.mu.Unlock()
		if proc1 != nil && proc1.PID() > 0 {
			_ = syscall.Kill(-proc1.PID(), syscall.SIGKILL)
		}
		dEvict := time.Now().Add(5 * time.Second)
		for time.Now().Before(dEvict) {
			h.svc.mu.Lock()
			evicted := rt1.exited && h.svc.workspaceRuntimes[wsKey] == nil
			h.svc.mu.Unlock()
			if evicted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		validBytes, err := os.ReadFile(fp)
		if err != nil {
			t.Fatalf("read valid ownership: %v", err)
		}
		escapedDupDoc := fmt.Sprintf(
			`{"schemaVersion":1,"sessions":[{"sessionId":"r17-02-D","nativeSessionId":%q,"state":"quarantined","updatedAt":"2026-12-13T10:00:00Z"}],"\u0073essions":[]}`,
			origNativeD,
		)
		if err := os.WriteFile(fp, []byte(escapedDupDoc), 0o600); err != nil {
			t.Fatalf("write escaped dup key doc: %v", err)
		}

		var (
			hookMu    sync.Mutex
			pauseE    = true
			ePausedCh = make(chan struct{})
			eResumeCh = make(chan struct{})
		)
		h.svc.mu.Lock()
		h.svc.beforeAdapterHandle = func(method, sid string) {
			hookMu.Lock()
			goPause := pauseE && method == proxysdk.MethodSessionCreate && sid == "r17-02-E"
			if goPause {
				pauseE = false
			}
			hookMu.Unlock()
			if goPause {
				close(ePausedCh)
				<-eResumeCh
			}
		}
		h.svc.mu.Unlock()

		eCh := h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r17-02-E", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		<-ePausedCh

		h.svc.mu.Lock()
		rt2 := h.svc.workspaceRuntimes[wsKey]
		h.svc.mu.Unlock()
		if rt2.adapter.registry.LastLoadError() == nil {
			t.Fatalf("expected rt2 to reject escaped duplicate sessions key")
		}

		// Restore valid disk before creating E -> E succeeds AND D keeps origNativeD!
		if err := os.WriteFile(fp, validBytes, 0o600); err != nil {
			t.Fatalf("restore validBytes: %v", err)
		}
		close(eResumeCh)
		eResp := <-eCh
		if eResp["error"] != nil {
			t.Fatalf("create E after restore failed: %#v", eResp)
		}

		reD := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r17-02-D", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if reD["error"] != nil {
			t.Fatalf("reattach D failed: %#v", reD)
		}
		gotNativeD := reD["result"].(map[string]any)["session"].(map[string]any)["nativeSession"].(map[string]any)["id"].(string)
		if gotNativeD != origNativeD {
			t.Fatalf("reattach D lost original nativeSessionId after escaped-dup-key recovery: want %s got %s", origNativeD, gotNativeD)
		}

		trace := h.shutdownAndTrace()
		dumpConformanceFixture("zcode_r17_p1_02_dup_key_recovery", map[string]any{"trace": trace})
	})
}

// P1-R17-03: Persistent ownership load failure (permission denied or truncated
// JSON) MUST fail closed BEFORE calling native v4/command createSession, creating
// ZERO orphan native sessions across repeated and concurrent session.create calls,
// and recover cleanly once the file becomes readable/valid.
func TestR17_P1_03_ZcodePersistentLoadFailureCreatesZeroOrphanNativeSessions(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("skipping chmod 0000 ownership load failure test under root")
	}

	countLines := func(path string) int {
		raw, err := os.ReadFile(path)
		if err != nil {
			return 0
		}
		trimmed := strings.TrimSpace(string(raw))
		if trimmed == "" {
			return 0
		}
		return len(strings.Split(trimmed, "\n"))
	}

	runMode := func(t *testing.T, mode, fixtureName string) {
		createLog := filepath.Join(t.TempDir(), "native-creates.log")
		h := startR11NDJSONServer(t, "normal", map[string]string{
			"ZCODE_FAKE_CREATE_LOG_FILE": createLog,
		})

		// 1. Create D -> records 1 native createSession call; crash runtime 1.
		resD := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r17-03-D", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resD["error"] != nil {
			t.Fatalf("%s create D: %#v", mode, resD)
		}
		origNativeD := resD["result"].(map[string]any)["session"].(map[string]any)["nativeSession"].(map[string]any)["id"].(string)
		if n := countLines(createLog); n != 1 {
			t.Fatalf("%s expected 1 native createSession for D, got %d", mode, n)
		}

		h.svc.mu.Lock()
		rt1 := h.svc.sessionRoutes["r17-03-D"].runtime
		wsKey := rt1.key
		h.svc.mu.Unlock()
		fp := rt1.adapter.registry.filePath()
		defer os.Chmod(fp, 0o600)

		rt1.transport.mu.Lock()
		proc1 := rt1.transport.proc
		rt1.transport.mu.Unlock()
		if proc1 != nil && proc1.PID() > 0 {
			_ = syscall.Kill(-proc1.PID(), syscall.SIGKILL)
		}
		dEvict := time.Now().Add(5 * time.Second)
		for time.Now().Before(dEvict) {
			h.svc.mu.Lock()
			evicted := rt1.exited && h.svc.workspaceRuntimes[wsKey] == nil
			h.svc.mu.Unlock()
			if evicted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		validBytes, err := os.ReadFile(fp)
		if err != nil {
			t.Fatalf("%s read validBytes: %v", mode, err)
		}
		const truncPayload = `{"schemaVersion":1,"sessions":[{"sessionId":"r17-03-D"`
		if mode == "unreadable" {
			if err := os.Chmod(fp, 0o000); err != nil {
				t.Fatalf("chmod 0000: %v", err)
			}
		} else {
			if err := os.WriteFile(fp, []byte(truncPayload), 0o600); err != nil {
				t.Fatalf("write truncated: %v", err)
			}
		}

		// 2. Repeated sequential + concurrent session.create attempts while baseline is broken!
		for _, sid := range []string{"r17-03-E1", "r17-03-E2"} {
			resp := h.call(proxysdk.MethodSessionCreate, map[string]any{
				"sessionId": sid, "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
			})
			errMap, _ := resp["error"].(map[string]any)
			dataMap, _ := errMap["data"].(map[string]any)
			if errMap == nil || dataMap["domainCode"] != string(proxysdk.DomainRuntimeError) {
				t.Fatalf("%s expected RUNTIME_ERROR for %s, got %#v", mode, sid, resp)
			}
		}
		c1 := h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r17-03-E3", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		c2 := h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r17-03-E4", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		for _, ch := range []<-chan map[string]any{c1, c2} {
			resp := <-ch
			errMap, _ := resp["error"].(map[string]any)
			dataMap, _ := errMap["data"].(map[string]any)
			if errMap == nil || dataMap["domainCode"] != string(proxysdk.DomainRuntimeError) {
				t.Fatalf("%s expected RUNTIME_ERROR for concurrent create, got %#v", mode, resp)
			}
		}

		// Assert ZERO orphan native createSession commands were issued!
		if n := countLines(createLog); n != 1 {
			rawLog, _ := os.ReadFile(createLog)
			t.Fatalf("%s persistent load failure created %d orphan native sessions! log:\n%s", mode, n-1, string(rawLog))
		}

		// Restore valid disk and verify disk was untouched, E5 succeeds, and D keeps origNativeD!
		if mode == "unreadable" {
			if err := os.Chmod(fp, 0o600); err != nil {
				t.Fatalf("chmod 0600: %v", err)
			}
			if rawNow, err := os.ReadFile(fp); err != nil || string(rawNow) != string(validBytes) {
				t.Fatalf("%s unreadable ownership file was modified!", mode)
			}
		} else {
			if rawNow, err := os.ReadFile(fp); err != nil || string(rawNow) != truncPayload {
				t.Fatalf("%s truncated ownership file was modified: %q", mode, string(rawNow))
			}
			if err := os.WriteFile(fp, validBytes, 0o600); err != nil {
				t.Fatalf("restore validBytes: %v", err)
			}
		}

		resE5 := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r17-03-E5", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resE5["error"] != nil {
			t.Fatalf("%s create E5 after restore failed: %#v", mode, resE5)
		}
		if n := countLines(createLog); n != 2 {
			t.Fatalf("%s expected exactly 2 total native creates (D + E5), got %d", mode, n)
		}
		reD := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r17-03-D", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if reD["error"] != nil {
			t.Fatalf("%s reattach D after restore failed: %#v", mode, reD)
		}
		if reD["result"].(map[string]any)["session"].(map[string]any)["nativeSession"].(map[string]any)["id"] != origNativeD {
			t.Fatalf("%s reattach D lost original nativeSessionId %s", mode, origNativeD)
		}

		trace := h.shutdownAndTrace()
		dumpConformanceFixture(fixtureName, map[string]any{"trace": trace})
	}

	t.Run("unreadable_0000", func(t *testing.T) {
		runMode(t, "unreadable", "zcode_r17_p1_03_unreadable_zero_orphans")
	})
	t.Run("truncated_json", func(t *testing.T) {
		runMode(t, "truncated", "zcode_r17_p1_03_truncated_zero_orphans")
	})
}

// P2-R17-01: Missing, empty, null, non-string, or non-ISO-8601 timestamps in
// zcode-ownership.json MUST be rejected on load (preserving pendingDetaches and
// refusing authoritative writes), while valid RFC3339 / RFC3339Nano reattach
// responses pass the unmodified @gian/proxy-protocol TS HostProtocolValidator.
func TestR17_P2_01_ZcodeInvalidPersistedTimestampsRejectedAndValidReattachConforms(t *testing.T) {
	badTimestamps := []struct {
		name string
		raw  string
	}{
		{"missing_updatedAt", `{"schemaVersion":1,"sessions":[{"sessionId":"s1","nativeSessionId":"n1","state":"quarantined"}]}`},
		{"empty_updatedAt", `{"schemaVersion":1,"sessions":[{"sessionId":"s1","nativeSessionId":"n1","state":"quarantined","updatedAt":""}]}`},
		{"whitespace_updatedAt", `{"schemaVersion":1,"sessions":[{"sessionId":"s1","nativeSessionId":"n1","state":"quarantined","updatedAt":"   "}]}`},
		{"null_updatedAt", `{"schemaVersion":1,"sessions":[{"sessionId":"s1","nativeSessionId":"n1","state":"quarantined","updatedAt":null}]}`},
		{"non_string_updatedAt", `{"schemaVersion":1,"sessions":[{"sessionId":"s1","nativeSessionId":"n1","state":"quarantined","updatedAt":1700000000}]}`},
		{"not_a_time", `{"schemaVersion":1,"sessions":[{"sessionId":"s1","nativeSessionId":"n1","state":"quarantined","updatedAt":"not-a-time"}]}`},
		{"out_of_range_offset", `{"schemaVersion":1,"sessions":[{"sessionId":"s1","nativeSessionId":"n1","state":"quarantined","updatedAt":"2026-12-13T10:00:00+24:00"}]}`},
		{"invalid_optional_createdAt", `{"schemaVersion":1,"sessions":[{"sessionId":"s1","nativeSessionId":"n1","state":"quarantined","updatedAt":"2026-12-13T10:00:00Z","createdAt":"bad-ts"}]}`},
	}

	for _, tc := range badTimestamps {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			guard := &workspaceOwnershipGuard{}
			guard.mu.Lock()
			guard.addPendingDetachLocked("r17-ts-C", "nat-ts-C")
			guard.mu.Unlock()

			fp := filepath.Join(dataDir, "zcode-ownership.json")
			if err := os.WriteFile(fp, []byte(tc.raw), 0o600); err != nil {
				t.Fatalf("write bad timestamp doc: %v", err)
			}
			r, _ := NewSessionRegistryForWorkspace(dataDir, guard)
			if r.LastLoadError() == nil || r.loadSucceeded {
				t.Fatalf("%s: expected invalid timestamp rejection, err=%v loadSucceeded=%v", tc.name, r.LastLoadError(), r.loadSucceeded)
			}
			if err := r.Persist(); err == nil {
				t.Fatalf("%s: expected Persist() fail-closed error", tc.name)
			}
			guard.mu.Lock()
			pLen := len(guard.pendingDetaches)
			guard.mu.Unlock()
			if pLen == 0 {
				t.Fatalf("%s: invalid timestamp load discarded pendingDetaches", tc.name)
			}
		})
	}

	t.Run("valid_rfc3339_and_rfc3339nano_reattach_conforms", func(t *testing.T) {
		h := startR11NDJSONServer(t, "normal", nil)

		resD := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r17-ts-D", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resD["error"] != nil {
			t.Fatalf("create D: %#v", resD)
		}
		origNativeD := resD["result"].(map[string]any)["session"].(map[string]any)["nativeSession"].(map[string]any)["id"].(string)

		h.svc.mu.Lock()
		rt1 := h.svc.sessionRoutes["r17-ts-D"].runtime
		wsKey := rt1.key
		h.svc.mu.Unlock()
		fp := rt1.adapter.registry.filePath()

		rt1.transport.mu.Lock()
		proc1 := rt1.transport.proc
		rt1.transport.mu.Unlock()
		if proc1 != nil && proc1.PID() > 0 {
			_ = syscall.Kill(-proc1.PID(), syscall.SIGKILL)
		}
		dEvict := time.Now().Add(5 * time.Second)
		for time.Now().Before(dEvict) {
			h.svc.mu.Lock()
			evicted := rt1.exited && h.svc.workspaceRuntimes[wsKey] == nil
			h.svc.mu.Unlock()
			if evicted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		// Write valid RFC3339Nano timestamp with +08:00 offset and verify clean reattach!
		validNanoDoc := fmt.Sprintf(
			`{"schemaVersion":1,"sessions":[{"sessionId":"r17-ts-D","nativeSessionId":%q,"state":"quarantined","updatedAt":"2026-12-13T10:00:00.123456789+08:00"}]}`,
			origNativeD,
		)
		if err := os.WriteFile(fp, []byte(validNanoDoc), 0o600); err != nil {
			t.Fatalf("write validNanoDoc: %v", err)
		}

		reD := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r17-ts-D", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if reD["error"] != nil {
			t.Fatalf("reattach D with RFC3339Nano timestamp failed: %#v", reD)
		}
		sess := reD["result"].(map[string]any)["session"].(map[string]any)
		if !isValidISO8601Timestamp(strField(sess, "createdAt")) || !isValidISO8601Timestamp(strField(sess, "updatedAt")) {
			t.Fatalf("expected valid ISO-8601 timestamps on reattach response, got %#v", sess)
		}

		trace := h.shutdownAndTrace()
		dumpConformanceFixture("zcode_r17_p2_01_valid_timestamp_reattach", map[string]any{"trace": trace})
	})
}

// P1-R18-01: Native session ownership MUST be exclusive process-wide across ALL
// workspace runtimes. Attaching X to D's nativeSessionId in a different
// workspace must return SESSION_BUSY, keep D intact, keep the native session
// excluded from unowned native listing, and pass unmodified TS HostProtocolValidator.
func TestR18_P1_01_ZcodeCrossWorkspaceNativeOwnershipExclusive(t *testing.T) {
	h := startR11NDJSONServer(t, "normal", nil)
	ws2 := t.TempDir()

	// 1. Attach D to sess_existing_1 in workspace 1.
	resD := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "r18-01-D",
		"workspace":     map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}},
		"nativeSession": map[string]any{"id": "sess_existing_1", "history": "replay"},
		"config":        map[string]any{},
	})
	if resD["error"] != nil {
		t.Fatalf("attach D in ws1 failed: %#v", resD)
	}
	streamD := resD["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)

	// 2. Same-workspace attach of X to sess_existing_1 -> SESSION_BUSY.
	resXSame := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "r18-01-X",
		"workspace":     map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}},
		"nativeSession": map[string]any{"id": "sess_existing_1", "history": "replay"},
		"config":        map[string]any{},
	})
	if errMap, _ := resXSame["error"].(map[string]any); errMap == nil || errMap["data"].(map[string]any)["domainCode"] != string(proxysdk.DomainSessionBusy) {
		t.Fatalf("expected SESSION_BUSY on same-workspace attach X, got %#v", resXSame)
	}

	// 3. Cross-workspace attach of X to sess_existing_1 in ws2 -> MUST return SESSION_BUSY!
	resXCross := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "r18-01-X",
		"workspace":     map[string]any{"cwd": ws2, "roots": []string{ws2}},
		"nativeSession": map[string]any{"id": "sess_existing_1", "history": "replay"},
		"config":        map[string]any{},
	})
	if errMap, _ := resXCross["error"].(map[string]any); errMap == nil || errMap["data"].(map[string]any)["domainCode"] != string(proxysdk.DomainSessionBusy) {
		t.Fatalf("expected SESSION_BUSY on cross-workspace attach X, got %#v", resXCross)
	}

	// 4. Verify D stays attached, X is unattached, and native.list excludes sess_existing_1!
	gotD := h.call(proxysdk.MethodSessionGet, map[string]any{"sessionId": "r18-01-D"})
	if gotD["error"] != nil || gotD["result"].(map[string]any)["session"].(map[string]any)["streamId"] != streamD {
		t.Fatalf("expected D still attached with %s, got %#v", streamD, gotD)
	}
	gotX := h.call(proxysdk.MethodSessionGet, map[string]any{"sessionId": "r18-01-X"})
	if errMap, _ := gotX["error"].(map[string]any); errMap == nil || errMap["data"].(map[string]any)["domainCode"] != string(proxysdk.DomainSessionNotFound) {
		t.Fatalf("expected X SESSION_NOT_FOUND, got %#v", gotX)
	}
	nlWhileOwned := h.call(proxysdk.MethodSessionNativeList, map[string]any{})
	if nlWhileOwned["error"] != nil {
		t.Fatalf("native.list while owned failed: %#v", nlWhileOwned)
	}
	for _, raw := range nlWhileOwned["result"].(map[string]any)["sessions"].([]any) {
		if raw.(map[string]any)["id"] == "sess_existing_1" {
			t.Fatalf("sess_existing_1 falsely listed as unowned while D is attached: %#v", nlWhileOwned)
		}
	}

	// 5. Run a turn on D, close D, and confirm sess_existing_1 becomes unowned again.
	if r := h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "r18-01-D", "streamId": streamD, "turnId": "tD-1",
		"input": []map[string]any{{"type": "text", "text": "still exclusively owned"}}, "config": map[string]any{},
	}); r["error"] != nil {
		t.Fatalf("turn.start D: %#v", r)
	}
	h.waitNotif(func(m string, pm map[string]any) bool {
		return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r18-01-D"
	}, "D turn.completed")
	if r := h.call(proxysdk.MethodSessionClose, map[string]any{
		"sessionId": "r18-01-D", "streamId": streamD,
	}); r["error"] != nil {
		t.Fatalf("close D: %#v", r)
	}
	nlAfterClose := h.call(proxysdk.MethodSessionNativeList, map[string]any{})
	if nlAfterClose["error"] != nil {
		t.Fatalf("native.list after close failed: %#v", nlAfterClose)
	}
	foundAfterClose := false
	for _, raw := range nlAfterClose["result"].(map[string]any)["sessions"].([]any) {
		if raw.(map[string]any)["id"] == "sess_existing_1" {
			foundAfterClose = true
		}
	}
	if !foundAfterClose {
		t.Fatalf("expected sess_existing_1 listed as unowned after D closed, got %#v", nlAfterClose)
	}

	trace := h.shutdownAndTrace()
	dumpConformanceFixture("zcode_r18_p1_01_cross_workspace_native_exclusive", map[string]any{"trace": trace})
}

// P1-R18-02: A read-only ownership directory (chmod 0500) on an already-loaded
// registry MUST fail preflight writability BEFORE issuing native createSession
// or forkAssistant commands (0 orphan creates, 0 orphan forks), and recover
// cleanly once chmod 0700 restores writability.
func TestR18_P1_02_ZcodeReadOnlyDirCreatesZeroOrphanNativeSessions(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("skipping chmod 0500 ownership writability test under root")
	}

	countLines := func(path string) int {
		raw, err := os.ReadFile(path)
		if err != nil {
			return 0
		}
		trimmed := strings.TrimSpace(string(raw))
		if trimmed == "" {
			return 0
		}
		return len(strings.Split(trimmed, "\n"))
	}

	logDir := t.TempDir()
	createLog := filepath.Join(logDir, "creates.log")
	forkLog := filepath.Join(logDir, "forks.log")
	h := startR11NDJSONServer(t, "normal", map[string]string{
		"ZCODE_FAKE_CREATE_LOG_FILE": createLog,
		"ZCODE_FAKE_FORK_LOG_FILE":   forkLog,
	})

	// 1. Create A and seed a turn so A is ready to fork (createLog=1, forkLog=0).
	resA := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r18-02-A", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
	})
	if resA["error"] != nil {
		t.Fatalf("create A: %#v", resA)
	}
	streamA := resA["result"].(map[string]any)["session"].(map[string]any)["streamId"].(string)
	if r := h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "r18-02-A", "streamId": streamA, "turnId": "tA-1",
		"input": []map[string]any{{"type": "text", "text": "seed A"}}, "config": map[string]any{},
	}); r["error"] != nil {
		t.Fatalf("turn A: %#v", r)
	}
	h.waitNotif(func(m string, pm map[string]any) bool {
		return m == proxysdk.NotifyTurnCompleted && pm["sessionId"] == "r18-02-A"
	}, "A turn.completed")

	h.svc.mu.Lock()
	rt := h.svc.sessionRoutes["r18-02-A"].runtime
	h.svc.mu.Unlock()
	ownDir := filepath.Dir(rt.adapter.registry.filePath())
	defer os.Chmod(ownDir, 0o700)

	if countLines(createLog) != 1 || countLines(forkLog) != 0 {
		t.Fatalf("unexpected baseline logs: creates=%d forks=%d", countLines(createLog), countLines(forkLog))
	}

	// 2. Make ownership directory read-only (0500)!
	if err := os.Chmod(ownDir, 0o500); err != nil {
		t.Fatalf("chmod 0500: %v", err)
	}

	// 3. Issue 2 session.create and 2 session.fork calls -> ALL 4 MUST return RUNTIME_ERROR!
	for _, sid := range []string{"r18-02-C1", "r18-02-C2"} {
		resp := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": sid, "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if errMap, _ := resp["error"].(map[string]any); errMap == nil || errMap["data"].(map[string]any)["domainCode"] != string(proxysdk.DomainRuntimeError) {
			t.Fatalf("expected RUNTIME_ERROR on read-only create %s, got %#v", sid, resp)
		}
	}
	for _, sid := range []string{"r18-02-F1", "r18-02-F2"} {
		resp := h.call(proxysdk.MethodSessionFork, map[string]any{
			"sourceSessionId": "r18-02-A", "sourceStreamId": streamA, "sessionId": sid,
			"anchor": map[string]any{"type": "head"},
		})
		if errMap, _ := resp["error"].(map[string]any); errMap == nil || errMap["data"].(map[string]any)["domainCode"] != string(proxysdk.DomainRuntimeError) {
			t.Fatalf("expected RUNTIME_ERROR on read-only fork %s, got %#v", sid, resp)
		}
	}

	// 4. Assert ZERO orphan native creates AND ZERO orphan native forks!
	if cCount, fCount := countLines(createLog), countLines(forkLog); cCount != 1 || fCount != 0 {
		t.Fatalf("read-only ownership dir leaked orphan native sessions! creates=%d (want 1) forks=%d (want 0)", cCount, fCount)
	}
	for _, sid := range []string{"r18-02-C1", "r18-02-C2", "r18-02-F1", "r18-02-F2"} {
		if g := h.call(proxysdk.MethodSessionGet, map[string]any{"sessionId": sid}); g["error"] == nil {
			t.Fatalf("expected %s unattached after read-only failure, got %#v", sid, g)
		}
	}

	// 5. Restore writability (chmod 0700) -> subsequent create & fork succeed cleanly!
	if err := os.Chmod(ownDir, 0o700); err != nil {
		t.Fatalf("chmod 0700: %v", err)
	}
	if r := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "r18-02-C3", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
	}); r["error"] != nil {
		t.Fatalf("recovery create C3 failed: %#v", r)
	}
	if r := h.call(proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "r18-02-A", "sourceStreamId": streamA, "sessionId": "r18-02-F3",
		"anchor": map[string]any{"type": "head"},
	}); r["error"] != nil {
		t.Fatalf("recovery fork F3 failed: %#v", r)
	}

	trace := h.shutdownAndTrace()
	dumpConformanceFixture("zcode_r18_p1_02_readonly_dir_zero_orphans", map[string]any{"trace": trace})
}

// P1-R18-03: Invalid UTF-8 bytes and unpaired UTF-16 surrogates (\uD800..\uDFFF)
// in persisted ownership JSON MUST fail closed (never silently substituting
// U+FFFD or clearing pendingDetaches), while valid surrogate pairs are accepted
// and valid disk restoration recovers D's exact original nativeSessionId.
func TestR18_P1_03_ZcodeInvalidUTF8AndUnpairedSurrogatesRejected(t *testing.T) {
	badCases := []struct {
		name string
		raw  []byte
	}{
		{
			name: "invalid_utf8_in_native_id",
			raw:  append(append([]byte(`{"schemaVersion":1,"sessions":[{"sessionId":"D","nativeSessionId":"nat`), 0xff), []byte(`","state":"quarantined","updatedAt":"2026-12-13T10:00:00Z"}]}`)...),
		},
		{
			name: "invalid_utf8_in_session_id",
			raw:  append(append([]byte(`{"schemaVersion":1,"sessions":[{"sessionId":"s`), 0xfe, 0x80), []byte(`","nativeSessionId":"nat-1","state":"quarantined","updatedAt":"2026-12-13T10:00:00Z"}]}`)...),
		},
		{
			name: "unpaired_high_surrogate_uD800",
			raw:  []byte(`{"schemaVersion":1,"sessions":[{"sessionId":"D","nativeSessionId":"nat\uD800","state":"quarantined","updatedAt":"2026-12-13T10:00:00Z"}]}`),
		},
		{
			name: "unpaired_high_surrogate_followed_by_bmp",
			raw:  []byte(`{"schemaVersion":1,"sessions":[{"sessionId":"D","nativeSessionId":"nat\uD800\u0041","state":"quarantined","updatedAt":"2026-12-13T10:00:00Z"}]}`),
		},
		{
			name: "unpaired_low_surrogate_uDC00",
			raw:  []byte(`{"schemaVersion":1,"sessions":[{"sessionId":"D","nativeSessionId":"nat\uDC00","state":"quarantined","updatedAt":"2026-12-13T10:00:00Z"}]}`),
		},
		{
			name: "unpaired_surrogate_in_session_id",
			raw:  []byte(`{"schemaVersion":1,"sessions":[{"sessionId":"s\uDBFF","nativeSessionId":"nat-1","state":"quarantined","updatedAt":"2026-12-13T10:00:00Z"}]}`),
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			guard := &workspaceOwnershipGuard{}
			guard.mu.Lock()
			guard.addPendingDetachLocked("r18-u-C", "nat-u-C")
			guard.mu.Unlock()

			fp := filepath.Join(dataDir, "zcode-ownership.json")
			if err := os.WriteFile(fp, tc.raw, 0o600); err != nil {
				t.Fatalf("write invalid unicode doc: %v", err)
			}
			r, _ := NewSessionRegistryForWorkspace(dataDir, guard)
			if r.LastLoadError() == nil || r.loadSucceeded {
				t.Fatalf("%s expected fail-closed load error, err=%v loadSucceeded=%v", tc.name, r.LastLoadError(), r.loadSucceeded)
			}
			if err := r.Persist(); err == nil {
				t.Fatalf("%s expected Persist() fail-closed error", tc.name)
			}
			if diskNow, err := os.ReadFile(fp); err != nil || !strings.EqualFold(string(diskNow), string(tc.raw)) {
				if !bytes.Equal(diskNow, tc.raw) {
					t.Fatalf("%s expected disk file untouched on fail-closed refusal", tc.name)
				}
			}
			guard.mu.Lock()
			pLen := len(guard.pendingDetaches)
			guard.mu.Unlock()
			if pLen == 0 {
				t.Fatalf("%s invalid unicode load discarded pendingDetaches", tc.name)
			}
		})
	}

	t.Run("valid_surrogate_pair_accepted", func(t *testing.T) {
		dataDir := t.TempDir()
		fp := filepath.Join(dataDir, "zcode-ownership.json")
		validPair := `{"schemaVersion":1,"sessions":[{"sessionId":"s-\uD83D\uDE00","nativeSessionId":"nat-ok","state":"quarantined","updatedAt":"2026-12-13T10:00:00Z"}]}`
		if err := os.WriteFile(fp, []byte(validPair), 0o600); err != nil {
			t.Fatalf("write valid surrogate pair: %v", err)
		}
		reg := NewSessionRegistry(dataDir)
		if reg.LastLoadError() != nil || !reg.loadSucceeded {
			t.Fatalf("expected valid UTF-16 surrogate pair accepted, err=%v", reg.LastLoadError())
		}
		if rec := reg.Get("s-\U0001F600"); rec == nil || rec.NativeSessionID != "nat-ok" {
			t.Fatalf("expected decoded supplementary rune session, got %#v", rec)
		}
	})

	t.Run("ndjson_unpaired_surrogate_recovers_D_on_restore", func(t *testing.T) {
		h := startR11NDJSONServer(t, "normal", nil)

		resD := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r18-03-D", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resD["error"] != nil {
			t.Fatalf("create D: %#v", resD)
		}
		origNativeD := resD["result"].(map[string]any)["session"].(map[string]any)["nativeSession"].(map[string]any)["id"].(string)

		h.svc.mu.Lock()
		rt1 := h.svc.sessionRoutes["r18-03-D"].runtime
		wsKey := rt1.key
		h.svc.mu.Unlock()
		fp := rt1.adapter.registry.filePath()

		rt1.transport.mu.Lock()
		proc1 := rt1.transport.proc
		rt1.transport.mu.Unlock()
		if proc1 != nil && proc1.PID() > 0 {
			_ = syscall.Kill(-proc1.PID(), syscall.SIGKILL)
		}
		dEvict := time.Now().Add(5 * time.Second)
		for time.Now().Before(dEvict) {
			h.svc.mu.Lock()
			evicted := rt1.exited && h.svc.workspaceRuntimes[wsKey] == nil
			h.svc.mu.Unlock()
			if evicted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		validBytes, err := os.ReadFile(fp)
		if err != nil {
			t.Fatalf("read validBytes: %v", err)
		}
		corruptSurrogate := `{"schemaVersion":1,"sessions":[{"sessionId":"r18-03-D","nativeSessionId":"nat\uD800","state":"quarantined","updatedAt":"2026-12-13T10:00:00Z"}]}`
		if err := os.WriteFile(fp, []byte(corruptSurrogate), 0o600); err != nil {
			t.Fatalf("write corrupt surrogate: %v", err)
		}

		var (
			hookMu    sync.Mutex
			pauseE    = true
			ePausedCh = make(chan struct{})
			eResumeCh = make(chan struct{})
		)
		h.svc.mu.Lock()
		h.svc.beforeAdapterHandle = func(method, sid string) {
			hookMu.Lock()
			goPause := pauseE && method == proxysdk.MethodSessionCreate && sid == "r18-03-E"
			if goPause {
				pauseE = false
			}
			hookMu.Unlock()
			if goPause {
				close(ePausedCh)
				<-eResumeCh
			}
		}
		h.svc.mu.Unlock()

		eCh := h.sendReq(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r18-03-E", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		<-ePausedCh

		h.svc.mu.Lock()
		rt2 := h.svc.workspaceRuntimes[wsKey]
		h.svc.mu.Unlock()
		if rt2.adapter.registry.LastLoadError() == nil {
			t.Fatalf("expected rt2 to reject unpaired surrogate on load")
		}

		if err := os.WriteFile(fp, validBytes, 0o600); err != nil {
			t.Fatalf("restore validBytes: %v", err)
		}
		close(eResumeCh)
		if eResp := <-eCh; eResp["error"] != nil {
			t.Fatalf("create E after restore failed: %#v", eResp)
		}

		reD := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r18-03-D", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if reD["error"] != nil {
			t.Fatalf("reattach D failed: %#v", reD)
		}
		gotNativeD := reD["result"].(map[string]any)["session"].(map[string]any)["nativeSession"].(map[string]any)["id"].(string)
		if gotNativeD != origNativeD {
			t.Fatalf("reattach D lost original nativeSessionId after surrogate recovery: want %s got %s", origNativeD, gotNativeD)
		}

		trace := h.shutdownAndTrace()
		dumpConformanceFixture("zcode_r18_p1_03_invalid_unicode_recovery", map[string]any{"trace": trace})
	})
}

// P2-R18-01: Oversized ownership documents (> maxPersistedSessions = 500) MUST
// be rejected cleanly without silently truncating entry 501, bypassing entry 501
// conflicts, or silently losing session D at entry 501.
func TestR18_P2_01_ZcodeOversizedOwnershipRejectedWithoutSilentTruncation(t *testing.T) {
	buildEntriesDoc := func(entries []persistedSessionEntry) []byte {
		raw, err := proxysdk.MarshalCompactJSON(persistedOwnershipFile{
			SchemaVersion: 1,
			Sessions:      entries,
		})
		if err != nil {
			t.Fatalf("marshal entries: %v", err)
		}
		return raw
	}

	makeFiller := func(n int) []persistedSessionEntry {
		out := make([]persistedSessionEntry, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, persistedSessionEntry{
				SessionID:       fmt.Sprintf("filler-s-%d", i),
				NativeSessionID: fmt.Sprintf("filler-n-%d", i),
				State:           StateQuarantined,
				UpdatedAt:       "2026-12-13T10:00:00Z",
			})
		}
		return out
	}

	t.Run("exact_500_accepted_and_501_rejected_with_or_without_conflict", func(t *testing.T) {
		// Exactly 500 entries MUST be accepted cleanly.
		dir500 := t.TempDir()
		fp500 := filepath.Join(dir500, "zcode-ownership.json")
		if err := os.WriteFile(fp500, buildEntriesDoc(makeFiller(maxPersistedSessions)), 0o600); err != nil {
			t.Fatalf("write 500 doc: %v", err)
		}
		r500 := NewSessionRegistry(dir500)
		if r500.LastLoadError() != nil || !r500.loadSucceeded || len(r500.Records()) != maxPersistedSessions {
			t.Fatalf("expected 500-entry doc accepted, err=%v loadSucceeded=%v count=%d", r500.LastLoadError(), r500.loadSucceeded, len(r500.Records()))
		}

		// 501 entries with distinct entry 501 OR conflicting entry 501 MUST BOTH fail closed!
		for _, kind := range []string{"distinct_501", "conflict_501"} {
			t.Run(kind, func(t *testing.T) {
				dir := t.TempDir()
				guard := &workspaceOwnershipGuard{}
				guard.mu.Lock()
				guard.addPendingDetachLocked("r18-501-C", "nat-501-C")
				guard.mu.Unlock()

				entries := makeFiller(maxPersistedSessions)
				if kind == "distinct_501" {
					entries = append(entries, persistedSessionEntry{
						SessionID: "r18-501-D", NativeSessionID: "nat-501-D",
						State: StateQuarantined, UpdatedAt: "2026-12-13T10:00:00Z",
					})
				} else {
					entries = append(entries, persistedSessionEntry{
						SessionID: "filler-s-0", NativeSessionID: "nat-conflict-501",
						State: StateQuarantined, UpdatedAt: "2026-12-13T10:00:00Z",
					})
				}
				raw501 := buildEntriesDoc(entries)
				fp := filepath.Join(dir, "zcode-ownership.json")
				if err := os.WriteFile(fp, raw501, 0o600); err != nil {
					t.Fatalf("write 501 doc: %v", err)
				}
				r, _ := NewSessionRegistryForWorkspace(dir, guard)
				if r.LastLoadError() == nil || r.loadSucceeded {
					t.Fatalf("%s expected oversized 501-entry doc rejected, err=%v loadSucceeded=%v", kind, r.LastLoadError(), r.loadSucceeded)
				}
				if err := r.EnsureReady(); err == nil {
					t.Fatalf("%s expected EnsureReady fail-closed error", kind)
				}
				if err := r.Persist(); err == nil {
					t.Fatalf("%s expected Persist fail-closed error", kind)
				}
				if diskNow, err := os.ReadFile(fp); err != nil || !bytes.Equal(diskNow, raw501) {
					t.Fatalf("%s oversized file was overwritten on fail-closed refusal", kind)
				}
				guard.mu.Lock()
				pLen := len(guard.pendingDetaches)
				guard.mu.Unlock()
				if pLen == 0 {
					t.Fatalf("%s oversized load discarded pendingDetaches", kind)
				}
			})
		}
	})

	t.Run("ndjson_oversized_501_with_D_never_silently_drops_D", func(t *testing.T) {
		h := startR11NDJSONServer(t, "normal", nil)

		resD := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r18-501-D", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if resD["error"] != nil {
			t.Fatalf("create D: %#v", resD)
		}
		origNativeD := resD["result"].(map[string]any)["session"].(map[string]any)["nativeSession"].(map[string]any)["id"].(string)

		h.svc.mu.Lock()
		rt1 := h.svc.sessionRoutes["r18-501-D"].runtime
		wsKey := rt1.key
		h.svc.mu.Unlock()
		fp := rt1.adapter.registry.filePath()

		rt1.transport.mu.Lock()
		proc1 := rt1.transport.proc
		rt1.transport.mu.Unlock()
		if proc1 != nil && proc1.PID() > 0 {
			_ = syscall.Kill(-proc1.PID(), syscall.SIGKILL)
		}
		dEvict := time.Now().Add(5 * time.Second)
		for time.Now().Before(dEvict) {
			h.svc.mu.Lock()
			evicted := rt1.exited && h.svc.workspaceRuntimes[wsKey] == nil
			h.svc.mu.Unlock()
			if evicted {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}

		validBytes, err := os.ReadFile(fp)
		if err != nil {
			t.Fatalf("read validBytes: %v", err)
		}
		oversized := append(makeFiller(maxPersistedSessions), persistedSessionEntry{
			SessionID: "r18-501-D", NativeSessionID: origNativeD,
			State: StateQuarantined, UpdatedAt: "2026-12-13T10:00:00Z",
		})
		if err := os.WriteFile(fp, buildEntriesDoc(oversized), 0o600); err != nil {
			t.Fatalf("write oversized 501 file: %v", err)
		}

		// Attempting to create E while oversized 501-entry file is on disk MUST fail closed!
		failE := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r18-501-E", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if errMap, _ := failE["error"].(map[string]any); errMap == nil || errMap["data"].(map[string]any)["domainCode"] != string(proxysdk.DomainRuntimeError) {
			t.Fatalf("expected RUNTIME_ERROR on oversized 501-entry file, got %#v", failE)
		}

		// Restore valid file -> E succeeds AND reattaching D preserves origNativeD!
		if err := os.WriteFile(fp, validBytes, 0o600); err != nil {
			t.Fatalf("restore validBytes: %v", err)
		}
		okE := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r18-501-E", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if okE["error"] != nil {
			t.Fatalf("create E after restore failed: %#v", okE)
		}
		reD := h.call(proxysdk.MethodSessionCreate, map[string]any{
			"sessionId": "r18-501-D", "workspace": map[string]any{"cwd": h.ws1, "roots": []string{h.ws1}}, "config": map[string]any{},
		})
		if reD["error"] != nil {
			t.Fatalf("reattach D failed: %#v", reD)
		}
		gotNativeD := reD["result"].(map[string]any)["session"].(map[string]any)["nativeSession"].(map[string]any)["id"].(string)
		if gotNativeD != origNativeD {
			t.Fatalf("reattach D lost original nativeSessionId: want %s got %s", origNativeD, gotNativeD)
		}

		trace := h.shutdownAndTrace()
		dumpConformanceFixture("zcode_r18_p2_01_oversized_501_recovery", map[string]any{"trace": trace})
	})
}

func TestPermissionDisplayTargets(t *testing.T) {
	for _, tc := range []struct{ tool, key, canonical, value string }{
		{"Bash", "command", "command", "echo hello"}, {"Edit", "file_path", "filePath", "src/main.go"},
	} {
		var target any
		seq := 0
		proj := NewSessionProjector(ProjectorServices{GianSessionID: "s", NativeSessionID: "native", NextSequence: func() int { seq++; return seq }, Emit: func(n OuterNotification) {
			if n.Method == proxysdk.NotifyInteractionRequested {
				target = n.Params["data"].(map[string]any)["context"].(map[string]any)[tc.canonical]
			}
		}})
		proj.SetStreamID("stream")
		proj.BindTurn("turn", "native-turn")
		proj.HandlePermissionRequest(map[string]any{"sessionId": "native", "turnId": "native-turn", "requestId": "req", "toolCallId": "call", "toolName": tc.tool, "input": map[string]any{tc.key: tc.value}, "options": []any{map[string]any{"optionId": "allow", "response": map[string]any{"decision": "allow"}}}}, nil)
		if target != tc.value {
			t.Errorf("%s target: %v", tc.tool, target)
		}
	}
}

func TestToolRedactionLiveAndReplay(t *testing.T) {
	const command = "true --password hunter2-secret; OPENAI_API_KEY=sk-proj-0123456789abcdef; Bearer ghp_example123"
	const want = "true --password [REDACTED]; OPENAI_API_KEY=[REDACTED]; Bearer [REDACTED]"
	input := map[string]any{"command": command}
	check := func(t *testing.T, event map[string]any, completed bool) {
		t.Helper()
		data := event["data"].(map[string]any)
		presentation := data["presentation"].(map[string]any)
		fields := presentation["data"].(map[string]any)
		if fields["input"].(map[string]any)["command"] != want {
			t.Errorf("unexpected tool input: %v", fields["input"])
		}
		if completed && fields["output"] != want {
			t.Errorf("unexpected tool output: %v", fields["output"])
		}
	}

	t.Run("live", func(t *testing.T) {
		var activities []map[string]any
		seq := 0
		p := NewSessionProjector(ProjectorServices{
			GianSessionID: "s", NativeSessionID: "native",
			NextSequence: func() int { seq++; return seq },
			Emit: func(n OuterNotification) {
				if n.Method == proxysdk.NotifyActivityUpdated {
					activities = append(activities, n.Params)
				}
			},
		})
		p.SetStreamID("stream")
		p.BindTurn("turn", "native-turn")
		for i, payload := range []map[string]any{
			{"kind": "tool_call", "toolCallId": "call", "toolName": "Bash", "input": input},
			{"kind": "result", "toolCallId": "call", "result": command},
		} {
			p.HandleNotification("session/event", map[string]any{
				"sessionId": "native", "turnId": "native-turn", "seq": i + 1,
				"eventId": payload["kind"], "payload": payload,
			})
		}
		if len(activities) != 2 {
			t.Fatalf("got %d live activities, want 2", len(activities))
		}
		check(t, activities[0], false)
		check(t, activities[1], true)
	})

	t.Run("replay", func(t *testing.T) {
		messages := []any{map[string]any{
			"info": map[string]any{"role": "assistant", "id": "message"},
			"parts": []any{map[string]any{
				"type": "tool", "tool": "Bash", "callID": "call",
				"state": map[string]any{"status": "completed", "input": input, "output": command},
			}},
		}}
		for _, event := range BuildReplayEvents("s", "stream", "native", messages, "") {
			if event["method"] == proxysdk.NotifyActivityUpdated {
				check(t, event, true)
				return
			}
		}
		t.Fatal("missing replay activity")
	})
}

func TestToolRedactionPreservesZCodeTruncation(t *testing.T) {
	output := "true --password hunter2-secret " + strings.Repeat("x", maxActivityBytes)
	value, truncated := boundedValue(proxysdk.RedactToolValue(output))
	marker, ok := value.(map[string]any)
	if !truncated || !ok || marker["originalBytes"] == nil || !strings.HasPrefix(marker["preview"].(string), "true --password [REDACTED] ") {
		t.Fatal("expected a redacted preview with ZCode truncation metadata")
	}
}
