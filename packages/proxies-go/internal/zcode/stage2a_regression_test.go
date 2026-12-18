package zcode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestZCD_P1_1_MCPElicitationPropertyOrderDeterministic(t *testing.T) {
	t.Run("wire_envelope_preserves_exact_json_property_order", func(t *testing.T) {
		rawLine := `{"id":"srv-elic-1","method":"interaction/requestUserInput","params":{"sessionId":"ns1","requestId":"req-elic-1","turnId":"nt1","toolName":"mcp_tool","questions":[{"question":"Zeta field","options":[{"value":"__zcode_free_text__","label":"Text"}]},{"question":"Alpha field","options":[{"value":"__zcode_free_text__","label":"Text"}]},{"question":"Mu field","options":[{"value":"__zcode_free_text__","label":"Text"}]},{"question":"Beta field","options":[{"value":"__zcode_free_text__","label":"Text"}]}],"schema":{"interaction":"mcp_elicitation","requestedSchema":{"type":"object","properties":{"zeta":{"type":"string"},"alpha":{"type":"string"},"mu":{"type":"integer"},"beta":{"type":"boolean"}},"required":["zeta","mu"]}}}}`

		want := []bool{true, false, true, false}
		for iter := 0; iter < 50; iter++ {
			var emitted []OuterNotification
			seq := 0
			proj := NewSessionProjector(ProjectorServices{
				GianSessionID:   "gs1",
				NativeSessionID: "ns1",
				NextSequence:    func() int { seq++; return seq },
				Emit:            func(n OuterNotification) { emitted = append(emitted, n) },
			})
			proj.SetStreamID("stream-1")
			proj.BindTurn("t1", "nt1")

			tr := NewZCodeTransport(TransportOptions{})
			tr.RegisterReverseHandler("interaction/requestUserInput", func(params map[string]any, _ string) ReverseAnswer {
				proj.HandleUserInputRequest(params, nil)
				return ReverseAnswer{Defer: true}
			})

			var rec map[string]any
			if err := json.Unmarshal([]byte(rawLine), &rec); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			tr.handleEnvelopeWithRaw(rec, []byte(rawLine))

			var reqNotif *OuterNotification
			for i := range emitted {
				if emitted[i].Method == proxysdk.NotifyInteractionRequested {
					reqNotif = &emitted[i]
					break
				}
			}
			if reqNotif == nil {
				t.Fatalf("iter %d: expected interaction.requested notification", iter)
			}
			data := reqNotif.Params["data"].(map[string]any)
			inputs := data["inputs"].([]map[string]any)
			if len(inputs) != 4 {
				t.Fatalf("iter %d: expected 4 inputs, got %d", iter, len(inputs))
			}
			got := make([]bool, len(inputs))
			for i, inp := range inputs {
				got[i], _ = inp["required"].(bool)
			}
			if !slices.Equal(got, want) {
				t.Fatalf("ZCD-P1-1 violation on iter %d: got required flags %v, want %v", iter, got, want)
			}
		}
	})

	t.Run("raw_json_requestedSchema_preserves_order", func(t *testing.T) {
		rawReq := json.RawMessage(`{"type":"object","properties":{"zeta":{"type":"string"},"alpha":{"type":"string"},"mu":{"type":"number"},"beta":{"type":"boolean"}},"required":["zeta","mu"]}`)
		want := []bool{true, false, true, false}
		for iter := 0; iter < 50; iter++ {
			got := mcpElicitationRequiredFields(map[string]any{
				"interaction":     "mcp_elicitation",
				"requestedSchema": rawReq,
			})
			if !slices.Equal(got, want) {
				t.Fatalf("iter %d: got %v, want %v", iter, got, want)
			}
		}
	})

	t.Run("plain_map_without_raw_json_is_deterministic", func(t *testing.T) {
		schema := map[string]any{
			"interaction": "mcp_elicitation",
			"requestedSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"zeta":  map[string]any{"type": "string"},
					"alpha": map[string]any{"type": "string"},
					"mu":    map[string]any{"type": "integer"},
					"beta":  map[string]any{"type": "boolean"},
				},
				"required": []any{"zeta", "mu"},
			},
		}
		// Sorted keys: alpha(false), beta(false), mu(true), zeta(true).
		want := []bool{false, false, true, true}
		for iter := 0; iter < 50; iter++ {
			got := mcpElicitationRequiredFields(schema)
			if !slices.Equal(got, want) {
				t.Fatalf("ZCD-P1-1 violation: non-deterministic map ordering on iter %d: got %v, want %v", iter, got, want)
			}
		}
	})
}

func TestZCD_P1_2_ApplyTurnConfigNonReasoningModel(t *testing.T) {
	// Spawn a fake ZCode process that answers gian/modelCatalog and session/setModel,
	// recording every session/setModel payload so we can assert no reasoningLevel leaks.
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	fakeNode := filepath.Join(dir, "fake-node.sh")
	script := fmt.Sprintf("#!/bin/sh\nGO_WANT_ZCD_CONFIG_HELPER=1 exec %q -test.run=^TestZCD_P1_2_ConfigHelper$ -- \"$@\"\n", selfExe)
	if err := os.WriteFile(fakeNode, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake node: %v", err)
	}
	fakeBin := filepath.Join(dir, "zcode.cjs")
	if err := os.WriteFile(fakeBin, []byte("// fake\n"), 0o644); err != nil {
		t.Fatalf("write fake bin: %v", err)
	}

	facts := NewModelFactStore()
	tr := NewZCodeTransport(TransportOptions{
		RuntimeBin: fakeBin,
		NodeBin:    fakeNode,
		CWD:        dir,
	})
	if err := tr.Start(); err != nil {
		t.Fatalf("transport start: %v", err)
	}
	defer func() { _ = tr.Stop() }()

	adapter := NewZcodeAdapter(tr, AdapterOptions{
		CatalogWorkspace: dir,
		RuntimeBin:       fakeBin,
		ModelFacts:       facts,
	})
	ctx := context.Background()

	// Seed catalogModelState via readModelCatalog.
	catState, err := adapter.readModelCatalog(ctx)
	if err != nil {
		t.Fatalf("readModelCatalog: %v", err)
	}
	adapter.mu.Lock()
	adapter.catalogModelState = catState
	adapter.mu.Unlock()
	// Also verify ModelFactStore preserves empty levels slice through cloneSettings.
	facts.Update(catState.Settings)

	rec := &SessionRecord{
		SessionID:       "s1",
		NativeSessionID: "ns1",
		ConfirmedNativeSettings: ConfirmedNativeSettings{
			Model:        &ConfirmedModelRef{ProviderID: "bigmodel", ModelID: "GLM-5.3-Flash", ReasoningLevel: "max"},
			ThoughtLevel: "max",
		},
	}

	// 1. Explicit thinking on a known non-reasoning model (enabled:false, levels:[]) MUST fail with CONFIG_VALUE_INVALID.
	plainVal := EncodeModelValue("bigmodel", "GLM-Plain")
	_, err = adapter.applyTurnConfig(ctx, rec, map[string]any{
		"model":    plainVal,
		"thinking": "max",
	})
	var se *ServiceError
	if !errors.As(err, &se) || se.DomainCode != string(proxysdk.DomainConfigValueInvalid) {
		t.Fatalf("ZCD-P1-2 violation: expected CONFIG_VALUE_INVALID for thinking on GLM-Plain, got %v", err)
	}

	// 2. Explicit thinking on a model with levels:[] (no enabled flag, read via ModelFacts) MUST also fail.
	adapter.mu.Lock()
	adapter.catalogModelState = nil
	adapter.mu.Unlock()
	emptyVal := EncodeModelValue("bigmodel", "GLM-EmptyLevels")
	_, err = adapter.applyTurnConfig(ctx, rec, map[string]any{
		"model":    emptyVal,
		"thinking": "low",
	})
	if !errors.As(err, &se) || se.DomainCode != string(proxysdk.DomainConfigValueInvalid) {
		t.Fatalf("ZCD-P1-2 violation: expected CONFIG_VALUE_INVALID for thinking on GLM-EmptyLevels via ModelFacts, got %v", err)
	}

	// 3. Switching from reasoning model (ThoughtLevel="max") to non-reasoning model (GLM-Plain)
	// MUST succeed without sending reasoningLevel AND MUST clear confirmed.ThoughtLevel.
	confirmed, err := adapter.applyTurnConfig(ctx, rec, map[string]any{
		"model": plainVal,
	})
	if err != nil {
		t.Fatalf("ZCD-P1-2 violation: switch to non-reasoning model failed: %v", err)
	}
	if confirmed.ThoughtLevel != "" {
		t.Fatalf("ZCD-P1-2 violation: switching to non-reasoning model leaked ThoughtLevel=%q", confirmed.ThoughtLevel)
	}
	if confirmed.Model == nil || confirmed.Model.ModelID != "GLM-Plain" || confirmed.Model.ReasoningLevel != "" {
		t.Fatalf("ZCD-P1-2 violation: unexpected confirmed model after switch: %+v", confirmed.Model)
	}
	rec.ConfirmedNativeSettings = confirmed

	// 4. Subsequent explicit thinking on the now-current non-reasoning model MUST fail with CONFIG_VALUE_INVALID.
	_, err = adapter.applyTurnConfig(ctx, rec, map[string]any{
		"thinking": "high",
	})
	if !errors.As(err, &se) || se.DomainCode != string(proxysdk.DomainConfigValueInvalid) {
		t.Fatalf("ZCD-P1-2 violation: expected CONFIG_VALUE_INVALID for explicit thinking on current non-reasoning model, got %v", err)
	}
}

func TestZCD_P1_2_ConfigHelper(t *testing.T) {
	if os.Getenv("GO_WANT_ZCD_CONFIG_HELPER") != "1" {
		return
	}
	defer os.Exit(0)

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var req map[string]any
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		id, _ := req["id"].(string)
		method, _ := req["method"].(string)
		params, _ := req["params"].(map[string]any)
		var resp map[string]any
		switch method {
		case "gian/modelCatalog":
			resp = map[string]any{
				"id": id,
				"result": map[string]any{
					"schemaVersion": 1,
					"models": []map[string]any{
						{
							"ref":   map[string]any{"providerId": "bigmodel", "modelId": "GLM-5.3-Flash"},
							"label": "GLM-5.3-Flash",
							"reasoning": map[string]any{
								"enabled":      true,
								"levels":       []map[string]any{{"value": "low"}, {"value": "max"}},
								"defaultLevel": "max",
							},
						},
						{
							"ref":   map[string]any{"providerId": "bigmodel", "modelId": "GLM-Plain"},
							"label": "GLM-Plain",
							"reasoning": map[string]any{
								"enabled":      false,
								"levels":       []map[string]any{},
								"defaultLevel": "",
							},
						},
						{
							"ref":   map[string]any{"providerId": "bigmodel", "modelId": "GLM-EmptyLevels"},
							"label": "GLM-EmptyLevels",
							"reasoning": map[string]any{
								"levels": []map[string]any{},
							},
						},
					},
				},
			}
		case "session/setModel":
			modelObj, _ := params["model"].(map[string]any)
			modelID, _ := modelObj["modelId"].(string)
			opts, _ := modelObj["options"].(map[string]any)
			if (modelID == "GLM-Plain" || modelID == "GLM-EmptyLevels") && opts != nil && opts["reasoningLevel"] != nil {
				resp = map[string]any{
					"id": id,
					"error": map[string]any{
						"code":    -32602,
						"message": "reasoningLevel must not be sent for non-reasoning model",
					},
				}
			} else {
				resp = map[string]any{"id": id, "result": map[string]any{}}
			}
		default:
			resp = map[string]any{"id": id, "result": map[string]any{}}
		}
		raw, _ := json.Marshal(resp)
		_, _ = os.Stdout.Write(append(raw, '\n'))
	}
}

func TestZCD_P1_3_UTF8SafeTruncation(t *testing.T) {
	t.Run("boundedValue_utf8", func(t *testing.T) {
		s := strings.Repeat("a", 1999) + "\u20ac\u2603\U0001f680" + strings.Repeat("b", maxActivityBytes+1024)
		out, trunc := boundedValue(s)
		if !trunc {
			t.Fatal("expected truncation")
		}
		preview := out.(map[string]any)["preview"].(string)
		if len(preview) > 2000 || !utf8.ValidString(preview) {
			t.Fatalf("ZCD-P1-3 violation in boundedValue: len=%d valid=%v", len(preview), utf8.ValidString(preview))
		}
	})

	t.Run("cleanTextField_utf8", func(t *testing.T) {
		s := strings.Repeat("a", 99) + "\u20ac\u2603\U0001f680"
		out := cleanTextField(s, 100)
		if len(out) > 100 || !utf8.ValidString(out) {
			t.Fatalf("ZCD-P1-3 violation in cleanTextField: len=%d valid=%v", len(out), utf8.ValidString(out))
		}
	})

	t.Run("emitDiffUpdatedLocked_utf8", func(t *testing.T) {
		seq := 0
		proj := NewSessionProjector(ProjectorServices{
			GianSessionID:   "gs1",
			NativeSessionID: "ns1",
			NextSequence:    func() int { seq++; return seq },
		})
		proj.SetStreamID("st1")
		proj.BindTurn("t1", "nt1")
		// Build a diff > 64 KiB with multi-byte UTF-8 runes straddling byte 16000.
		line := strings.Repeat("\u20ac\u2603\U0001f680", 2000)
		hunks := []any{
			map[string]any{
				"oldStart": float64(1),
				"oldLines": float64(1),
				"newStart": float64(1),
				"newLines": float64(5),
				"lines":    []any{"+" + line, "+" + line, "+" + line, "+" + line, "+" + line},
			},
		}
		proj.mu.Lock()
		proj.activeTurn.startedEmitted = true
		notifs := proj.emitDiffUpdatedLocked("tc-1", "foo.txt", hunks, map[string]any{})
		proj.mu.Unlock()
		if len(notifs) != 1 {
			t.Fatalf("expected 1 diff notification, got %d", len(notifs))
		}
		diffStr := notifs[0].Params["data"].(map[string]any)["diff"].(string)
		if len(diffStr) > 16000 || !utf8.ValidString(diffStr) {
			t.Fatalf("ZCD-P1-3 violation in emitDiffUpdatedLocked: len=%d valid=%v", len(diffStr), utf8.ValidString(diffStr))
		}
	})

	t.Run("transport_stderr_utf8", func(t *testing.T) {
		var (
			mu       sync.Mutex
			callback string
		)
		tr := NewZCodeTransport(TransportOptions{
			OnStderr: func(line string) {
				mu.Lock()
				callback = line
				mu.Unlock()
			},
		})
		// >4000 bytes with multi-byte runes straddling 400 and 4000.
		longLine := strings.Repeat("x", 399) + "\u20ac\u2603\U0001f680" + strings.Repeat("y", 3592) + "\u20ac\u2603\U0001f680" + "zzz"
		tr.handleStderrLine(longLine)

		mu.Lock()
		cb := callback
		mu.Unlock()
		if len(cb) > 4000 || !utf8.ValidString(cb) {
			t.Fatalf("ZCD-P1-3 violation in handleStderrLine clipped: len=%d valid=%v", len(cb), utf8.ValidString(cb))
		}

		// Feed several lines to exceed stderrTailMaxChars (1200) and check StderrTail.
		for i := 0; i < 6; i++ {
			tr.handleStderrLine(strings.Repeat("\u20ac\u2603\U0001f680", 35))
		}
		tail := tr.StderrTail()
		if !utf8.ValidString(tail) {
			t.Fatalf("ZCD-P1-3 violation in StderrTail: invalid UTF-8")
		}
	})

	t.Run("customizationDetail_utf8", func(t *testing.T) {
		// Verify TruncateUTF8Bytes on a 16000+ byte JSON skill payload straddling multi-byte UTF-8.
		bigDesc := strings.Repeat("a", 15950) + strings.Repeat("\u20ac\u2603\U0001f680", 200)
		item := proxysdk.CustomizationItem{
			ID:          "skill-utf8",
			Name:        "utf8-skill",
			Description: bigDesc,
		}
		raw, _ := proxysdk.MarshalCompactJSON(item)
		text := string(raw)
		if len(text) <= 16000 {
			t.Fatalf("expected JSON > 16000 bytes, got %d", len(text))
		}
		truncated := proxysdk.TruncateUTF8Bytes(text, 16000)
		if len(truncated) > 16000 || !utf8.ValidString(truncated) {
			t.Fatalf("ZCD-P1-3 violation in customizationDetail truncation: len=%d valid=%v", len(truncated), utf8.ValidString(truncated))
		}
	})
}

func TestZCD_P1_4_SlowInitHelper(t *testing.T) {
	if os.Getenv("GO_WANT_ZCD_SLOW_INIT") != "1" {
		return
	}
	defer os.Exit(0)

	pidFile := os.Getenv("ZCD_HELPER_PID_FILE")
	if pidFile != "" {
		_ = os.WriteFile(pidFile, []byte(strconv.Itoa(os.Getpid())), 0o600)
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var req map[string]any
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		id, _ := req["id"].(string)
		resp, _ := json.Marshal(map[string]any{
			"id":     id,
			"result": map[string]any{"ok": true},
		})
		_, _ = os.Stdout.Write(append(resp, '\n'))
	}
}

func TestZCD_P1_4_ShutdownAwaitsInFlightStartupNoOrphan(t *testing.T) {
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	runCase := func(t *testing.T, name string, useCatalog bool) {
		t.Helper()
		dir := t.TempDir()
		wsDir := filepath.Join(dir, "ws")
		if err := os.MkdirAll(wsDir, 0o755); err != nil {
			t.Fatalf("%s: mkdir ws: %v", name, err)
		}
		pidFile := filepath.Join(dir, "child.pid")
		fakeNode := filepath.Join(dir, "fake-node.sh")
		script := fmt.Sprintf("#!/bin/sh\nGO_WANT_ZCD_SLOW_INIT=1 ZCD_HELPER_PID_FILE=%q exec %q -test.run=^TestZCD_P1_4_SlowInitHelper$ -- \"$@\"\n",
			pidFile, selfExe)
		if err := os.WriteFile(fakeNode, []byte(script), 0o755); err != nil {
			t.Fatalf("%s: write fake node: %v", name, err)
		}
		fakeBin := filepath.Join(dir, "zcode.cjs")
		if err := os.WriteFile(fakeBin, []byte("// fake\n"), 0o644); err != nil {
			t.Fatalf("%s: write fake bin: %v", name, err)
		}

		createdCh := make(chan struct{})
		proceedCh := make(chan struct{})

		svc := NewSharedService(SharedServiceOptions{
			RuntimeBin:         fakeBin,
			NodeBin:            fakeNode,
			CatalogWorkspace:   filepath.Join(dir, "cat"),
			DataDir:            filepath.Join(dir, "data"),
			DisableIdleParking: true,
		})
		svc.afterCreateBeforeInstall = func(string) {
			close(createdCh)
			<-proceedCh
		}
		svc.mu.Lock()
		svc.initParams = map[string]any{
			"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []any{proxysdk.ProtocolV23}},
			"host":     map[string]any{"name": "test", "version": "1.0.0"},
		}
		svc.mu.Unlock()

		startDone := make(chan error, 1)
		go func() {
			var rerr error
			if useCatalog {
				_, rerr = svc.getOrCreateCatalogRuntime(context.Background())
			} else {
				_, rerr = svc.getOrCreateWorkspaceRuntime(context.Background(), wsDir)
			}
			startDone <- rerr
		}()

		select {
		case <-createdCh:
		case err := <-startDone:
			t.Fatalf("%s: startup returned early before hook: %v", name, err)
		case <-time.After(4 * time.Second):
			t.Fatalf("%s: timed out waiting for runtime creation", name)
		}

		// Wait for the spawned child process to record its PID.
		var childPID int
		deadline := time.Now().Add(4 * time.Second)
		for time.Now().Before(deadline) {
			if raw, rerr := os.ReadFile(pidFile); rerr == nil && len(strings.TrimSpace(string(raw))) > 0 {
				if p, perr := strconv.Atoi(strings.TrimSpace(string(raw))); perr == nil && p > 0 {
					childPID = p
					break
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		if childPID == 0 {
			close(proceedCh)
			t.Fatalf("%s: timed out waiting for child PID", name)
		}

		// Start shutdown while startup is still in-flight (pendingCh open).
		shutDone := make(chan error, 1)
		go func() {
			shutCtx, shutCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer shutCancel()
			_, serr := svc.shutdown(shutCtx)
			shutDone <- serr
		}()

		// Shutdown MUST await the in-flight startup rather than returning early.
		select {
		case err := <-shutDone:
			close(proceedCh)
			t.Fatalf("%s: ZCD-P1-4 violation: shutdown returned (err=%v) before in-flight startup finished", name, err)
		case <-time.After(80 * time.Millisecond):
		}

		// Release the in-flight startup; it MUST see s.closed==true and stop the child.
		close(proceedCh)

		select {
		case serr := <-shutDone:
			if serr != nil {
				t.Fatalf("%s: shutdown failed: %v", name, serr)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: timed out waiting for shutdown to finish", name)
		}

		select {
		case serr := <-startDone:
			if serr == nil {
				t.Fatalf("%s: ZCD-P1-4 violation: startup succeeded after shutdown", name)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: startup goroutine did not finish after shutdown", name)
		}

		// Verify no runtime leaked into service maps.
		svc.mu.Lock()
		catRT := svc.catalogRuntime
		wsCount := len(svc.workspaceRuntimes)
		svc.mu.Unlock()
		if catRT != nil || wsCount != 0 {
			t.Fatalf("%s: ZCD-P1-4 violation: leaked runtime after shutdown (catalog=%v workspaces=%d)", name, catRT != nil, wsCount)
		}

		// Verify child PID is completely gone (no orphan process).
		aliveDeadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(aliveDeadline) {
			err := syscall.Kill(childPID, 0)
			if errors.Is(err, syscall.ESRCH) {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		_ = syscall.Kill(childPID, syscall.SIGKILL)
		t.Fatalf("%s: ZCD-P1-4 violation: child pid %d is still alive after shutdown (orphan leak)", name, childPID)
	}

	t.Run("workspace_inflight_shutdown_no_orphan", func(t *testing.T) {
		runCase(t, "workspace_inflight", false)
	})
	t.Run("catalog_inflight_shutdown_no_orphan", func(t *testing.T) {
		runCase(t, "catalog_inflight", true)
	})
}
