package kimi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/customscan"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// TestKimiP0_1_WebLaneLocalFileImageSkillAndMetadata verifies that Web-lane
// localImage, localFile, and skill inputs serialize as authentic Kimi content
// parts, structured skills objects, and gian.input.v1 metadata (never flattened
// to "[Attached ...]" text or plain []string skills).
func TestKimiP0_1_WebLaneLocalFileImageSkillAndMetadata(t *testing.T) {
	tmpDir := t.TempDir()
	imgPath := filepath.Join(tmpDir, "diagram.png")
	filePath := filepath.Join(tmpDir, "spec.txt")
	skillPath := filepath.Join(tmpDir, "SKILL.md")
	if err := os.WriteFile(imgPath, []byte("fake-png-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filePath, []byte("hello spec"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillPath, []byte("---\nname: review\n---\nbody"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Reject invalid local paths BEFORE any HTTP request.
	if _, _, err := buildKimiWebPromptParts([]kimiInputItem{{Type: "localImage", Path: "relative/img.png"}}); err == nil {
		t.Fatalf("expected relative localImage path to fail validation")
	}
	if _, _, err := buildKimiWebPromptParts([]kimiInputItem{{Type: "localFile", Path: filepath.Join(tmpDir, "..", "escape.txt")}}); err == nil {
		t.Fatalf("expected parent traversal localFile path to fail validation")
	}
	if _, _, err := buildKimiWebPromptParts([]kimiInputItem{{Type: "localFile", Path: filepath.Join(tmpDir, "does-not-exist.txt")}}); err == nil {
		t.Fatalf("expected missing localFile path to fail validation")
	}
	if _, _, err := buildKimiWebPromptParts([]kimiInputItem{{Type: "localImage", Path: tmpDir}}); err == nil {
		t.Fatalf("expected directory path for localImage to fail validation")
	}

	var mu sync.Mutex
	var capturedBodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/prompts") {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			mu.Lock()
			capturedBodies = append(capturedBodies, body)
			callIdx := len(capturedBodies)
			mu.Unlock()
			status := "running"
			if callIdx == 2 {
				status = "queued"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"prompt_id": body["prompt_id"], "status": status},
			})
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/prompts:steer") {
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"steered": true}})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
	}))
	defer srv.Close()

	p, sess := setupKimiStubProxy(t, srv, func(string, any) {})

	// Text with BMP + astral UTF-8 escapes (\u20ac\u2603 = 2 UTF-16 units, \U0001f680 = 2 UTF-16 units -> total 4 + 3 = 7).
	utf8Text := "hi \u20ac\u2603\U0001f680"
	fileSize := int64(10)
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.id,
		"streamId":  sess.streamID,
		"turnId":    "t-p0-1",
		"input": []map[string]any{
			{"type": "text", "text": utf8Text},
			{"type": "localImage", "path": imgPath, "name": "diagram.png"},
			{"type": "localFile", "path": filePath, "name": "spec.txt", "mimeType": "text/plain", "size": fileSize},
			{"type": "skill", "name": "review", "path": skillPath, "args": "--strict"},
		},
		"config": map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start with attachments and skill failed: %v", err)
	}

	// Also verify skill-only turn.steer sends empty text content part + structured skill + metadata.
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnSteer, map[string]any{
		"sessionId": sess.id,
		"streamId":  sess.streamID,
		"turnId":    "t-p0-1",
		"input": []map[string]any{
			{"type": "skill", "name": "lint", "args": "--fix"},
		},
	}, nil); err != nil {
		t.Fatalf("turn.steer skill-only failed: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(capturedBodies) != 2 {
		t.Fatalf("expected 2 prompt POSTs (start + steer), got %d", len(capturedBodies))
	}

	// Verify turn.start payload.
	startBody := capturedBodies[0]
	rawStart, _ := json.Marshal(startBody)
	if strings.Contains(string(rawStart), "[Attached ") {
		t.Fatalf("KIMI-P0-1 violation: attachments flattened to bracketed text: %s", string(rawStart))
	}
	content, _ := startBody["content"].([]any)
	if len(content) != 3 {
		t.Fatalf("expected 3 content parts (text, image, file), got %d: %s", len(content), string(rawStart))
	}
	imgPart, _ := content[1].(map[string]any)
	imgSrc, _ := imgPart["source"].(map[string]any)
	if imgPart["type"] != "image" || imgPart["name"] != "diagram.png" || imgSrc["kind"] != "path" || imgSrc["path"] != imgPath {
		t.Fatalf("unexpected image content part: %+v", imgPart)
	}
	filePart, _ := content[2].(map[string]any)
	if filePart["type"] != "file" || filePart["path"] != filePath || filePart["name"] != "spec.txt" || filePart["media_type"] != "text/plain" {
		t.Fatalf("unexpected file content part: %+v", filePart)
	}
	skills, _ := startBody["skills"].([]any)
	if len(skills) != 1 {
		t.Fatalf("expected 1 structured skill, got %+v", startBody["skills"])
	}
	sk0, ok := skills[0].(map[string]any)
	if !ok || sk0["name"] != "review" || sk0["path"] != skillPath || sk0["args"] != "--strict" {
		t.Fatalf("expected structured skill {name,path,args}, got %#v", skills[0])
	}
	meta, _ := startBody["metadata"].(map[string]any)
	gianMeta, _ := meta["gian.input.v1"].(map[string]any)
	if gianMeta == nil || gianMeta["promptId"] != startBody["prompt_id"] {
		t.Fatalf("expected gian.input.v1 metadata with matching promptId, got %+v", meta)
	}
	metaItems, _ := gianMeta["input"].([]any)
	if len(metaItems) != 4 {
		t.Fatalf("expected 4 metadata items, got %+v", metaItems)
	}
	textMeta, _ := metaItems[0].(map[string]any)
	if textMeta["type"] != "text" || textMeta["length"] != float64(7) {
		t.Fatalf("expected UTF-16 length 7 in metadata, got %+v", textMeta)
	}

	// Verify skill-only steer payload.
	steerBody := capturedBodies[1]
	steerContent, _ := steerBody["content"].([]any)
	if len(steerContent) != 1 {
		t.Fatalf("expected 1 empty text part for skill-only steer, got %+v", steerContent)
	}
	if sc0, _ := steerContent[0].(map[string]any); sc0["type"] != "text" || sc0["text"] != "" {
		t.Fatalf("unexpected skill-only steer content part: %+v", steerContent[0])
	}
	steerSkills, _ := steerBody["skills"].([]any)
	if len(steerSkills) != 1 {
		t.Fatalf("expected 1 structured steer skill, got %+v", steerSkills)
	}
	if ssk, _ := steerSkills[0].(map[string]any); ssk["name"] != "lint" || ssk["args"] != "--fix" {
		t.Fatalf("unexpected structured steer skill: %+v", steerSkills[0])
	}
	if steerMeta, _ := steerBody["metadata"].(map[string]any); steerMeta == nil || steerMeta["gian.input.v1"] == nil {
		t.Fatalf("expected gian.input.v1 metadata on steer body, got %+v", steerBody)
	}
}

// TestKimiP0_2_WebLaneHostReattachAbandonsStuckTurnMutesAndRefreshesStream
// verifies that re-attaching an existing Web-lane session with a stuck turn
// abandons the active turn (:abort), mutes stale stream notifications, waits
// for native idle, refreshes streamId, and allows subsequent turns cleanly.
func TestKimiP0_2_WebLaneHostReattachAbandonsStuckTurnMutesAndRefreshesStream(t *testing.T) {
	wsDir := t.TempDir()
	var mu sync.Mutex
	var abortedPrompts []string
	var sessionActivity = "turn"
	var getSessionCalls int
	var staleEmitted atomic.Int64
	var oldStreamID string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, ":abort"):
			parts := strings.Split(strings.TrimSuffix(r.URL.Path, ":abort"), "/")
			pid := parts[len(parts)-1]
			mu.Lock()
			abortedPrompts = append(abortedPrompts, pid)
			// Simulate native Kimi settling right after abort.
			sessionActivity = "idle"
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"aborted": true}})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/sessions/"):
			mu.Lock()
			getSessionCalls++
			act := sessionActivity
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"id": "ns-reattach", "cwd": wsDir, "activity": act},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
		}
	}))
	defer srv.Close()

	// Spin up a tiny loopback WebSocket endpoint using our existing fake kimi web binary
	// or test re-attach directly via real fake kimi web so subscribe succeeds end-to-end.
	// Use httptest for REST + inject subscribe via a real fake kimi web server?
	// Even better: use a real fake kimi web process via makeFakeKimiWrapper OR verify
	// both unit-level mute/abandon AND full fake-kimi-web re-attach!
	var noteMu sync.Mutex
	var notes []map[string]any
	p, err := NewProxy(ProxyOptions{
		DataDir:        t.TempDir(),
		RebindIdleWait: 2 * time.Second,
		Emit: func(method string, params any) {
			raw, _ := json.Marshal(params)
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			m["_method"] = method
			noteMu.Lock()
			notes = append(notes, m)
			if oldStreamID != "" && m["streamId"] == oldStreamID {
				staleEmitted.Add(1)
			}
			noteMu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		p.web.mu.Lock()
		p.web.ws = nil
		p.web.mu.Unlock()
		_ = p.Close()
	})
	if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatal(err)
	}

	// Build a minimal real WS server alongside REST on srv? Let's use the real fake kimi wrapper
	// for full WebSocket subscribe parity! First verify mismatched nativeSession returns CONFLICT.
	fpBytes, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"cwd":          wsDir,
		"roots":        []string{wsDir},
		"config":       proxysdk.ConfigMap{},
		"hostServices": []map[string]any{},
	})
	sess := &kimiSession{
		id:                "web-reattach-1",
		nativeSessionID:   "ns-reattach",
		streamID:          "stream-old-stuck",
		cwd:               wsDir,
		state:             "running",
		createFingerprint: string(fpBytes),
		activeTurn:        newStubActiveTurn("t-stuck", "prompt-stuck-1"),
	}
	sess.activeTurn.interactions["int-1"] = &kimiPendingInteraction{interactionID: "int-1", nativeID: "nint-1", kind: "approval"}
	noteMu.Lock()
	oldStreamID = sess.streamID
	noteMu.Unlock()

	p.mu.Lock()
	p.sessions[sess.id] = sess
	p.byNative[sess.nativeSessionID] = sess
	p.mu.Unlock()

	// Mismatched nativeSession.id MUST fail with CONFLICT.
	if _, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     sess.id,
		"nativeSession": map[string]any{"id": "ns-different", "history": "none"},
		"workspace":     map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":        map[string]any{},
	}, nil); err == nil || !strings.Contains(err.Error(), "CONFLICT") {
		t.Fatalf("expected CONFLICT for mismatched nativeSession.id, got: %v", err)
	}

	// Now exercise full end-to-end Web-lane Host re-attach against the real fake kimi web server.
	kimiHome := t.TempDir()
	bin := makeFakeKimiWrapper(t)
	var e2eMu sync.Mutex
	var e2eOldStream string
	var e2eOldStreamAfterReattach int
	reattachStarted := atomic.Bool{}
	noteCh := make(chan string, 128)

	envMap := map[string]string{
		"HOME":                 wsDir,
		"KIMI_CODE_HOME":       kimiHome,
		proxysdk.AgentHomeEnv:  kimiHome,
		proxysdk.RuntimeBinEnv: bin,
	}
	p2, err := NewProxy(ProxyOptions{
		BinaryPath:     bin,
		DataDir:        t.TempDir(),
		RebindIdleWait: 2 * time.Second,
		Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
			"HOME":                 proxysdk.StrPtr(wsDir),
			"KIMI_CODE_HOME":       proxysdk.StrPtr(kimiHome),
			proxysdk.AgentHomeEnv:  proxysdk.StrPtr(kimiHome),
			proxysdk.RuntimeBinEnv: proxysdk.StrPtr(bin),
		}),
		Getenv: func(k string) string {
			if v, ok := envMap[k]; ok {
				return v
			}
			return os.Getenv(k)
		},
		Emit: func(method string, params any) {
			raw, _ := json.Marshal(params)
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			e2eMu.Lock()
			if reattachStarted.Load() && e2eOldStream != "" && m["streamId"] == e2eOldStream {
				e2eOldStreamAfterReattach++
			}
			e2eMu.Unlock()
			select {
			case noteCh <- method:
			default:
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p2.Close() }()

	if _, err := dispatchKimi(t, p2, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	res1Any, err := dispatchKimi(t, p2, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "reattach-e2e",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("initial session.create: %v", err)
	}
	sess1 := res1Any.(proxysdk.SessionResult).Session
	e2eMu.Lock()
	e2eOldStream = sess1.StreamID
	e2eMu.Unlock()

	// Start a turn that pauses waiting for approval (stuck active turn).
	if _, err := dispatchKimi(t, p2, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess1.ID,
		"streamId":  sess1.StreamID,
		"turnId":    "t-stuck-approval",
		"input":     []map[string]any{{"type": "text", "text": "need-approval"}},
		"config":    map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start need-approval: %v", err)
	}
	deadline := time.After(5 * time.Second)
	sawInt := false
	for {
		select {
		case m := <-noteCh:
			if m == proxysdk.NotifyInteractionRequested {
				sawInt = true
			}
			if sawInt && m == proxysdk.NotifySessionUpdated {
				goto stuckReady
			}
		case <-deadline:
			t.Fatal("timed out waiting for stuck approval interaction")
		}
	}
stuckReady:

	// Re-attach with same sessionId + matching nativeSession.id while stuck!
	// Also inject a concurrent late WS frame on the old turn to prove mute suppresses it.
	reattachStarted.Store(true)
	res2Any, err := dispatchKimi(t, p2, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     sess1.ID,
		"nativeSession": map[string]any{"id": sess1.NativeSession.ID, "history": "none"},
		"workspace":     map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":        map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("Host re-attach session.create failed: %v", err)
	}
	sess2 := res2Any.(proxysdk.SessionResult).Session
	if sess2.StreamID == sess1.StreamID {
		t.Fatalf("KIMI-P0-2 violation: re-attach returned stale streamId %q instead of refreshing it", sess2.StreamID)
	}
	if sess2.State != "idle" {
		t.Fatalf("KIMI-P0-2 violation: expected idle state after re-attach, got %q", sess2.State)
	}
	e2eMu.Lock()
	leaked := e2eOldStreamAfterReattach
	e2eMu.Unlock()
	if leaked != 0 {
		t.Fatalf("KIMI-P0-2 violation: %d stale notifications leaked on old stream during/after re-attach", leaked)
	}

	// Verify a fresh turn on the refreshed stream succeeds cleanly!
	if _, err := dispatchKimi(t, p2, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess2.ID,
		"streamId":  sess2.StreamID,
		"turnId":    "t-after-reattach",
		"input":     []map[string]any{{"type": "text", "text": "hello"}},
		"config":    map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start after re-attach failed: %v", err)
	}
	deadline = time.After(5 * time.Second)
	for {
		select {
		case m := <-noteCh:
			if m == proxysdk.NotifyTurnCompleted {
				goto reattachDone
			}
		case <-deadline:
			t.Fatal("timed out waiting for turn.completed after re-attach")
		}
	}
reattachDone:

	// Also verify abort + mute unit path directly on the httptest server.
	p.web.mu.Lock()
	p.web.endpoint = &WebEndpoint{BaseURL: srv.URL, Token: "tok"}
	p.web.ws = &wsClient{}
	p.web.mu.Unlock()
	p.mu.Lock()
	sess.muted = true
	p.mu.Unlock()
	p.onWebFrame(map[string]any{
		"session_id": "ns-reattach",
		"type":       "item.delta",
		"turn_id":    "nt-1",
		"item_id":    "it-1",
		"field":      "text",
		"delta":      "muted-stale-text",
	})
	p.abandonWebActiveTurn(context.Background(), sess)
	info, err := p.waitForNativeIdle(context.Background(), "ns-reattach")
	if err != nil || kimiNativeBusy(info.Activity, info.PendingInteraction) {
		t.Fatalf("expected native idle after abandonWebActiveTurn, got info=%+v err=%v", info, err)
	}
	mu.Lock()
	gotAborts := append([]string(nil), abortedPrompts...)
	gotGets := getSessionCalls
	mu.Unlock()
	if len(gotAborts) != 1 || gotAborts[0] != "prompt-stuck-1" {
		t.Fatalf("expected prompt-stuck-1 to be aborted, got %+v", gotAborts)
	}
	if gotGets == 0 {
		t.Fatalf("expected GET session poll during waitForNativeIdle")
	}
	if staleEmitted.Load() != 0 {
		t.Fatalf("expected 0 stale notifications while muted, got %d", staleEmitted.Load())
	}
}

// TestKimiP0_2_ACPLaneTokenRotationReattachAndStuckTurnRecovery verifies that
// rotating hostServices Authorization headers on ACP-lane re-attach succeeds
// cleanly (NO CONFLICT), refreshes credentials and streamId, abandons any stuck
// turn, and still returns CONFLICT when the MCP server URL changes.
func TestKimiP0_2_ACPLaneTokenRotationReattachAndStuckTurnRecovery(t *testing.T) {
	wsDir := t.TempDir()
	kimiHome := t.TempDir()
	bin := makeFakeKimiWrapper(t)
	rpcLog := filepath.Join(t.TempDir(), "acp-rpc.log")
	noteCh := make(chan string, 128)

	envMap := map[string]string{
		"HOME":                  wsDir,
		"KIMI_CODE_HOME":        kimiHome,
		proxysdk.AgentHomeEnv:   kimiHome,
		proxysdk.RuntimeBinEnv:  bin,
		"FAKE_KIMI_ACP_RPC_LOG": rpcLog,
	}
	p, err := NewProxy(ProxyOptions{
		BinaryPath: bin,
		DataDir:    t.TempDir(),
		Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
			"HOME":                  proxysdk.StrPtr(wsDir),
			"KIMI_CODE_HOME":        proxysdk.StrPtr(kimiHome),
			proxysdk.AgentHomeEnv:   proxysdk.StrPtr(kimiHome),
			proxysdk.RuntimeBinEnv:  proxysdk.StrPtr(bin),
			"FAKE_KIMI_ACP_RPC_LOG": proxysdk.StrPtr(rpcLog),
		}),
		Getenv: func(k string) string {
			if v, ok := envMap[k]; ok {
				return v
			}
			return os.Getenv(k)
		},
		Emit: func(method string, _ any) {
			select {
			case noteCh <- method:
			default:
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()

	if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatal(err)
	}

	// 1. Initial ACP session.create with Bearer token-v1.
	res1Any, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "acp-rotate-1",
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
		"hostServices": []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{
				"type":    "streamable-http",
				"url":     "http://127.0.0.1:8888/mcp",
				"headers": map[string]string{"Authorization": "Bearer token-v1"},
			},
		}},
	}, nil)
	if err != nil {
		t.Fatalf("initial ACP session.create: %v", err)
	}
	sess1 := res1Any.(proxysdk.SessionResult).Session

	// Start a stuck turn ("wait-cancel") so we also verify stuck-turn abandonment on ACP re-attach.
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess1.ID,
		"streamId":  sess1.StreamID,
		"turnId":    "t-acp-stuck",
		"input":     []map[string]any{{"type": "text", "text": "wait-cancel"}},
		"config":    map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start wait-cancel: %v", err)
	}

	// 2. Re-attach with rotated Bearer token-v2 and matching nativeSession.id.
	res2Any, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     sess1.ID,
		"nativeSession": map[string]any{"id": sess1.NativeSession.ID, "history": "none"},
		"workspace":     map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":        map[string]any{},
		"hostServices": []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{
				"type":    "streamable-http",
				"url":     "http://127.0.0.1:8888/mcp",
				"headers": map[string]string{"Authorization": "Bearer token-v2"},
			},
		}},
	}, nil)
	if err != nil {
		t.Fatalf("KIMI-P0-2 violation: ACP token rotation re-attach failed: %v", err)
	}
	sess2 := res2Any.(proxysdk.SessionResult).Session
	if sess2.StreamID == sess1.StreamID {
		t.Fatalf("expected refreshed streamId on ACP credential rotation, got same %q", sess2.StreamID)
	}
	if sess2.NativeSession == nil || sess2.NativeSession.ID != sess1.NativeSession.ID {
		t.Fatalf("expected same native session ID after rebind, got %+v vs %+v", sess2.NativeSession, sess1.NativeSession)
	}

	// Verify stored credentials were refreshed to Bearer token-v2.
	p.acp.mu.Lock()
	acpSess := p.acp.sessions[sess2.ID]
	var gotAuth string
	if acpSess != nil && len(acpSess.servers) == 1 && len(acpSess.servers[0].Headers) == 1 {
		gotAuth = acpSess.servers[0].Headers[0].Value
	}
	p.acp.mu.Unlock()
	if gotAuth != "Bearer token-v2" {
		t.Fatalf("expected refreshed header 'Bearer token-v2', got %q", gotAuth)
	}

	// Verify session/close + session/resume happened on the child.
	rawLog, _ := os.ReadFile(rpcLog)
	logText := string(rawLog)
	if !strings.Contains(logText, ":session/close\n") || !strings.Contains(logText, ":session/resume\n") {
		t.Fatalf("expected session/close and session/resume on credential rotation, got:\n%s", logText)
	}

	// 3. Changing MCP URL with same sessionId MUST still return CONFLICT.
	if _, err := dispatchKimi(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": sess2.ID,
		"workspace": map[string]any{"cwd": wsDir, "roots": []string{wsDir}},
		"config":    map[string]any{},
		"hostServices": []map[string]any{{
			"id": "gian", "protocol": "mcp",
			"transport": map[string]any{
				"type":    "streamable-http",
				"url":     "http://127.0.0.1:9999/mcp",
				"headers": map[string]string{"Authorization": "Bearer token-v2"},
			},
		}},
	}, nil); err == nil || !strings.Contains(err.Error(), "CONFLICT") {
		t.Fatalf("expected CONFLICT when MCP URL changes, got: %v", err)
	}

	// 4. Subsequent turn on the refreshed ACP session succeeds cleanly.
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess2.ID,
		"streamId":  sess2.StreamID,
		"turnId":    "t-after-rotate",
		"input":     []map[string]any{{"type": "text", "text": "hello after rotate"}},
		"config":    map[string]any{},
	}, nil); err != nil {
		t.Fatalf("turn.start after ACP token rotation failed: %v", err)
	}
	deadline := time.After(5 * time.Second)
	for {
		select {
		case m := <-noteCh:
			if m == proxysdk.NotifyTurnCompleted {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for turn.completed after ACP token rotation")
		}
	}
}

// TestKimiP1_1_OrphanLockReclamationAnd40931BoundedRetry verifies both
// ReclaimOrphanedKimiServers (dead lock cleanup, orphaned ppid=1 kimi-code kill,
// non-interference with live non-orphan processes) and Web-lane 40931 bounded retry.
func TestKimiP1_1_OrphanLockReclamationAnd40931BoundedRetry(t *testing.T) {
	kimiHome := t.TempDir()
	lockDir := filepath.Join(kimiHome, "locks", "sessions")
	if err := os.MkdirAll(lockDir, 0o700); err != nil {
		t.Fatal(err)
	}
	host, _ := os.Hostname()
	writeLock := func(sessionID string, pid int, displayName, lockHost string) string {
		p := filepath.Join(lockDir, sessionID+".lock")
		raw, _ := json.Marshal(map[string]any{
			"clientDisplayName": displayName,
			"hostname":          lockHost,
			"pid":               pid,
		})
		if err := os.WriteFile(p, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	deadLock := writeLock("sess-dead", 90001, kimiWebClientDisplayName, host)
	orphanLock := writeLock("sess-orphan", 90002, kimiWebClientDisplayName, host)
	liveParentLock := writeLock("sess-live-parent", 90003, kimiWebClientDisplayName, host)
	otherCmdLock := writeLock("sess-other-cmd", 90004, kimiWebClientDisplayName, host)
	otherHostLock := writeLock("sess-other-host", 90005, kimiWebClientDisplayName, "other-host.local")
	keepLock := writeLock("sess-keep", 90006, kimiWebClientDisplayName, host)

	aliveMap := map[int]bool{
		90001: false,
		90002: true,
		90003: true,
		90004: true,
		90005: true,
		90006: true,
	}
	var killed []int
	reclaimed := ReclaimOrphanedKimiServers(kimiHome, OrphanReclaimOptions{
		KeepPIDs:  []int{90006},
		Hostname:  host,
		StopGrace: 50 * time.Millisecond,
		IsAlive:   func(pid int) bool { return aliveMap[pid] },
		ParentAndCommand: func(pid int) (int, string, bool) {
			switch pid {
			case 90002:
				return 1, "/usr/local/bin/kimi-code", true
			case 90003:
				return 4242, "kimi-code", true
			case 90004:
				return 1, "bash", true
			default:
				return 1, "kimi-code", true
			}
		},
		Kill: func(pid int, sig syscall.Signal) error {
			killed = append(killed, pid)
			if sig == syscall.SIGTERM {
				aliveMap[pid] = false
			}
			return nil
		},
	})
	if len(reclaimed) != 2 || reclaimed[0] != 90001 || reclaimed[1] != 90002 {
		t.Fatalf("expected reclaimed [90001 90002], got %+v", reclaimed)
	}
	if len(killed) != 1 || killed[0] != 90002 {
		t.Fatalf("expected only orphaned PID 90002 killed, got %+v", killed)
	}
	if _, err := os.Stat(deadLock); !os.IsNotExist(err) {
		t.Fatalf("expected dead lock file to be removed")
	}
	if _, err := os.Stat(orphanLock); !os.IsNotExist(err) {
		t.Fatalf("expected orphan lock file to be removed")
	}
	for _, untouched := range []string{liveParentLock, otherCmdLock, otherHostLock, keepLock} {
		if _, err := os.Stat(untouched); err != nil {
			t.Fatalf("expected non-orphan/kept lock %s to remain untouched: %v", untouched, err)
		}
	}

	// End-to-end Web-lane turn.start 40931 bounded retry:
	// 1st POST returns 40931 while a stale dead lock file exists for "ns-40931";
	// Proxy reclaims the stale lock and retries ONCE -> 2nd POST succeeds!
	var postCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/prompts") {
			raw, _ := io.ReadAll(r.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			n := postCount.Add(1)
			if n == 1 {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"code": 40931,
					"msg":  "This session is in use by another Kimi Code Web instance",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{"prompt_id": body["prompt_id"], "status": "running"},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{}})
	}))
	defer srv.Close()

	// Write a dead lock file (PID 999999 is not alive) for ns-40931.
	staleLock := writeLock("ns-40931", 999999, kimiWebClientDisplayName, host)

	p, err := NewProxy(ProxyOptions{
		DataDir: t.TempDir(),
		Getenv: func(k string) string {
			if k == "KIMI_CODE_HOME" || k == proxysdk.AgentHomeEnv {
				return kimiHome
			}
			return os.Getenv(k)
		},
		Emit: func(string, any) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		p.web.mu.Lock()
		p.web.ws = nil
		p.web.mu.Unlock()
		_ = p.Close()
	})
	if _, err := dispatchKimi(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "gian-test", "version": "0.8.0"},
	}, nil); err != nil {
		t.Fatal(err)
	}
	p.web.mu.Lock()
	p.web.endpoint = &WebEndpoint{BaseURL: srv.URL, Token: "tok"}
	p.web.ws = &wsClient{}
	p.web.mu.Unlock()

	sess := &kimiSession{
		id:              "s-40931",
		nativeSessionID: "ns-40931",
		streamID:        "stream-40931",
		cwd:             t.TempDir(),
		state:           "idle",
	}
	p.mu.Lock()
	p.sessions[sess.id] = sess
	p.byNative[sess.nativeSessionID] = sess
	p.mu.Unlock()

	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.id,
		"streamId":  sess.streamID,
		"turnId":    "t-40931-ok",
		"input":     []map[string]any{{"type": "text", "text": "retry me"}},
		"config":    map[string]any{},
	}, nil); err != nil {
		t.Fatalf("KIMI-P1-1 violation: expected 40931 retry to succeed after lock reclaim, got: %v", err)
	}
	if postCount.Load() != 2 {
		t.Fatalf("expected exactly 2 POST attempts (initial 40931 + 1 retry), got %d", postCount.Load())
	}
	if _, err := os.Stat(staleLock); !os.IsNotExist(err) {
		t.Fatalf("expected stale lock file %s to be reclaimed", staleLock)
	}

	// Verify bounded behavior: when NO orphan lock exists, 40931 fails immediately without retrying.
	postCount.Store(0)
	p.mu.Lock()
	sess.activeTurn = nil
	sess.state = "idle"
	p.mu.Unlock()
	if _, err := dispatchKimi(t, p, proxysdk.MethodTurnStart, map[string]any{
		"sessionId": sess.id,
		"streamId":  sess.streamID,
		"turnId":    "t-40931-fail",
		"input":     []map[string]any{{"type": "text", "text": "no orphan lock"}},
		"config":    map[string]any{},
	}, nil); err == nil || !strings.Contains(err.Error(), "SESSION_BUSY") {
		t.Fatalf("expected SESSION_BUSY when no orphan lock can be reclaimed, got: %v", err)
	}
	if postCount.Load() != 1 {
		t.Fatalf("expected exactly 1 POST attempt when nothing was reclaimed, got %d", postCount.Load())
	}
}

// TestKimiP1_5_SkillScannerPathsFormatsAndModelInvocable verifies that the Kimi
// skill scanner scans $cwd/.kimi-code/skills (NOT $cwd/.kimi/skills),
// ~/.agents/skills, flat .md and nested subdirs, user and project
// extra_skill_dirs, and sets ModelInvocable accurately for flow / disabled skills.
func TestKimiP1_5_SkillScannerPathsFormatsAndModelInvocable(t *testing.T) {
	userHome := t.TempDir()
	kimiHome := filepath.Join(userHome, ".kimi-code-home")
	cwd := t.TempDir()
	userExtraRel := filepath.Join(kimiHome, "extra-user")
	projExtraRel := filepath.Join(cwd, ".kimi-code", "extra-proj")

	mustWrite := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. User home skill (normal prompt -> ModelInvocable=true).
	mustWrite(filepath.Join(kimiHome, "skills", "user-dir", "SKILL.md"), "---\nname: user-dir\ndescription: User dir skill\n---\nBody")
	// 2. ~/.agents/skills flat .md skill (type: flow -> ModelInvocable=false).
	mustWrite(filepath.Join(userHome, ".agents", "skills", "agent-flow.md"), "---\nname: agent-flow\ntype: flow\ndescription: Flow skill\n---\nBody")
	// 3. $cwd/.kimi-code/skills nested subdir SKILL.md (disableModelInvocation: true -> ModelInvocable=false).
	mustWrite(filepath.Join(cwd, ".kimi-code", "skills", "group", "nested-skill", "SKILL.md"), "---\nname: nested-disabled\ndisableModelInvocation: true\ndescription: Disabled model skill\n---\nBody")
	// 4. $cwd/.kimi-code/skills flat .md skill.
	mustWrite(filepath.Join(cwd, ".kimi-code", "skills", "ws-flat.md"), "---\ndescription: Flat workspace skill\n---\nBody")
	// 5. $cwd/.kimi/skills legacy dir MUST NOT be scanned!
	mustWrite(filepath.Join(cwd, ".kimi", "skills", "legacy-wrong", "SKILL.md"), "---\nname: legacy-wrong\n---\nShould not be found")
	// 6. User & project extra_skill_dirs (relative paths resolved against declaring config dir).
	mustWrite(filepath.Join(kimiHome, "config.toml"), "extra_skill_dirs = [\"extra-user\"]\n")
	mustWrite(filepath.Join(userExtraRel, "extra-u.md"), "---\nname: extra-user-skill\n---\nBody")
	mustWrite(filepath.Join(cwd, ".kimi-code", "config.toml"), "extra_skill_dirs = [\"extra-proj\"]\n")
	mustWrite(filepath.Join(projExtraRel, "extra-p", "SKILL.md"), "---\nname: extra-proj-skill\n---\nBody")
	// 7. Installed plugin directory triggers SOURCE_NOT_ENUMERABLE diagnostic.
	mustWrite(filepath.Join(kimiHome, "plugins", "my-plugin", "manifest.json"), "{}")

	scanner := NewCustomizationScanner(func(k string) string {
		switch k {
		case "HOME":
			return userHome
		case "KIMI_CODE_HOME", proxysdk.AgentHomeEnv:
			return kimiHome
		default:
			return ""
		}
	}, customscan.DefaultLimits())

	res := scanner.List(context.Background(), proxysdk.CustomizationListParams{Kind: "skill", CWD: cwd})
	if res.Status != "ok" {
		t.Fatalf("expected status ok, got %+v", res)
	}

	byName := make(map[string]proxysdk.CustomizationItem, len(res.Items))
	for _, it := range res.Items {
		byName[it.Name] = it
	}

	if _, foundLegacy := byName["legacy-wrong"]; foundLegacy {
		t.Fatalf("KIMI-P1-5 violation: $cwd/.kimi/skills MUST NOT be scanned")
	}
	wantSpecs := []struct {
		name           string
		scope          string
		modelInvocable bool
	}{
		{"user-dir", "user", true},
		{"agent-flow", "user", false},
		{"extra-user-skill", "user", true},
		{"nested-disabled", "workspace", false},
		{"ws-flat", "workspace", true},
		{"extra-proj-skill", "workspace", true},
	}
	for _, want := range wantSpecs {
		it, ok := byName[want.name]
		if !ok {
			t.Fatalf("KIMI-P1-5: missing expected skill %q in %+v", want.name, byName)
		}
		if it.Scope.Level != want.scope {
			t.Fatalf("skill %q: expected scope %q, got %q", want.name, want.scope, it.Scope.Level)
		}
		if it.Skill == nil || it.Skill.ModelInvocable == nil || *it.Skill.ModelInvocable != want.modelInvocable {
			t.Fatalf("skill %q: expected ModelInvocable=%v, got %+v", want.name, want.modelInvocable, it.Skill)
		}
		if it.Skill.UserInvocable == nil || !*it.Skill.UserInvocable {
			t.Fatalf("skill %q: expected UserInvocable=true, got %+v", want.name, it.Skill)
		}
	}
	sawPluginDiag := false
	for _, d := range res.Diagnostics {
		if d.Code == "SOURCE_NOT_ENUMERABLE" && strings.Contains(d.Message, "Plugin") {
			sawPluginDiag = true
		}
	}
	if !sawPluginDiag {
		t.Fatalf("expected SOURCE_NOT_ENUMERABLE plugin diagnostic, got %+v", res.Diagnostics)
	}
}
