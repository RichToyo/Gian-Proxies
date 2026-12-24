package claude

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestUsageSeparatesCacheCreation(t *testing.T) {
	fields := map[string]any{"input_tokens": float64(3), "output_tokens": float64(7),
		"cache_read_input_tokens": float64(100), "cache_creation_input_tokens": float64(4)}
	for _, result := range []map[string]any{
		{"usage": fields}, {"modelUsage": map[string]any{"model": fields}},
	} {
		u := parseResultUsage(result, nil, "model")
		if u == nil || u.Conversation == nil {
			t.Fatal("missing usage")
		}
		c := u.Conversation
		if *c.InputTokens != 107 || *c.CachedInputTokens != 100 || *c.CacheWriteTokens != 4 || *c.TotalTokens != 114 {
			t.Fatal(c)
		}
	}
}

func TestCC_P0_1_NoDuplicateConversationDeltaOnSteeredTurn(t *testing.T) {
	t.Run("stream_process_steered_turn_emits_single_delta", func(t *testing.T) {
		var (
			mu        sync.Mutex
			usages    []proxysdk.UsageUpdatedData
			completed int
		)
		sp := NewStreamProcess("claude", t.TempDir(), nil, nil, StreamCallbacks{
			OnUsage: func(u proxysdk.UsageUpdatedData) {
				mu.Lock()
				usages = append(usages, u)
				mu.Unlock()
			},
			OnTurnCompleted: func(string) {
				mu.Lock()
				completed++
				mu.Unlock()
			},
		})

		ctx1 := int64(150)
		sp.mu.Lock()
		sp.turn = &activeStreamTurn{
			openingUUID:      "u-open",
			live:             true,
			unconsumed:       map[string]bool{"u-steer": true},
			streamedMessages: make(map[string]bool),
			contextUsed:      &ctx1,
		}
		sp.mu.Unlock()

		// Run 1 finishes while the steer message is still unconsumed.
		sp.handleResult(map[string]any{
			"type":    "result",
			"subtype": "success",
			"result":  "partial",
			"modelUsage": map[string]any{
				"claude-opus": map[string]any{
					"inputTokens":          float64(100),
					"outputTokens":         float64(50),
					"cacheReadInputTokens": float64(20),
					"contextWindow":        float64(200000),
				},
			},
		})

		// Steer message is consumed and run 2 updates context and finishes.
		sp.handleEcho(map[string]any{"type": "user", "isReplay": true, "uuid": "u-steer"})
		ctx2 := int64(260)
		sp.mu.Lock()
		sp.turn.contextUsed = &ctx2
		sp.mu.Unlock()

		sp.handleResult(map[string]any{
			"type":    "result",
			"subtype": "success",
			"result":  "final",
			"modelUsage": map[string]any{
				"claude-opus": map[string]any{
					"inputTokens":          float64(220),
					"outputTokens":         float64(110),
					"cacheReadInputTokens": float64(40),
					"contextWindow":        float64(200000),
				},
			},
		})

		mu.Lock()
		defer mu.Unlock()
		if completed != 1 {
			t.Fatalf("expected 1 turn completion, got %d", completed)
		}
		deltaCount := 0
		for _, u := range usages {
			if u.Conversation != nil && u.Conversation.Mode == "delta" {
				deltaCount++
			}
		}
		if deltaCount != 1 {
			t.Fatalf("CC-P0-1 violation: expected exactly 1 conversation delta on steered turn, got %d (usages=%+v)", deltaCount, usages)
		}
		if len(usages) != 2 {
			t.Fatalf("expected 2 usage callbacks (first delta+context, second context-only), got %d: %+v", len(usages), usages)
		}
		if usages[1].Conversation != nil {
			t.Fatalf("expected second usage callback to have nil Conversation, got %+v", usages[1].Conversation)
		}
		if usages[1].Context == nil || usages[1].Context.Used != 260 {
			t.Fatalf("expected second usage callback to forward context used=260, got %+v", usages[1].Context)
		}
	})

	t.Run("proxy_onUsage_suppresses_duplicate_delta_per_turn", func(t *testing.T) {
		var (
			mu     sync.Mutex
			events []proxysdk.UsageUpdatedData
		)
		p, err := NewProxy(ProxyOptions{
			Emit: func(method string, params any) {
				if method != proxysdk.NotifyUsageUpdated {
					return
				}
				tp, ok := params.(proxysdk.TurnNotificationParams)
				if !ok {
					return
				}
				if u, ok := tp.Data.(proxysdk.UsageUpdatedData); ok {
					mu.Lock()
					events = append(events, u)
					mu.Unlock()
				}
			},
		})
		if err != nil {
			t.Fatalf("NewProxy: %v", err)
		}
		turn1 := &activeTurn{
			turnID:       "t-1",
			sourceTurnID: "src-1",
			contentOpen:  make(map[string]string),
			contentText:  make(map[string]string),
			toolOpen:     make(map[string]string),
			interactions: make(map[string]*pendingInteraction),
		}
		s := &claudeSession{id: "s-usage", streamID: "st-usage", state: "running", activeTurn: turn1}

		in1, out1, tot1 := int64(100), int64(40), int64(140)
		in2, out2, tot2 := int64(80), int64(30), int64(110)

		// First delta: emitted in full.
		p.onUsage(s, proxysdk.UsageUpdatedData{
			HasContext: true,
			Context:    &proxysdk.ContextUsage{Used: 100},
			Conversation: &proxysdk.ConversationUsage{
				Mode: "delta", InputTokens: &in1, OutputTokens: &out1, TotalTokens: &tot1,
			},
		})
		// Second delta with context: conversation stripped, context forwarded.
		p.onUsage(s, proxysdk.UsageUpdatedData{
			HasContext: true,
			Context:    &proxysdk.ContextUsage{Used: 200},
			Conversation: &proxysdk.ConversationUsage{
				Mode: "delta", InputTokens: &in2, OutputTokens: &out2, TotalTokens: &tot2,
			},
		})
		// Third delta without context: dropped completely.
		p.onUsage(s, proxysdk.UsageUpdatedData{
			Conversation: &proxysdk.ConversationUsage{
				Mode: "delta", InputTokens: &in2, OutputTokens: &out2, TotalTokens: &tot2,
			},
		})

		// New turn gets a fresh delta slot.
		p.mu.Lock()
		s.activeTurn = &activeTurn{
			turnID:       "t-2",
			sourceTurnID: "src-2",
			contentOpen:  make(map[string]string),
			contentText:  make(map[string]string),
			toolOpen:     make(map[string]string),
			interactions: make(map[string]*pendingInteraction),
		}
		p.mu.Unlock()
		p.onUsage(s, proxysdk.UsageUpdatedData{
			Conversation: &proxysdk.ConversationUsage{
				Mode: "delta", InputTokens: &in2, OutputTokens: &out2, TotalTokens: &tot2,
			},
		})

		mu.Lock()
		defer mu.Unlock()
		if len(events) != 3 {
			t.Fatalf("expected 3 emitted usage events (t1 delta, t1 context-only, t2 delta), got %d: %+v", len(events), events)
		}
		if events[0].Conversation == nil || events[0].Conversation.Mode != "delta" {
			t.Fatalf("expected event 0 to carry conversation delta, got %+v", events[0])
		}
		if events[1].Conversation != nil || events[1].Context == nil || events[1].Context.Used != 200 {
			t.Fatalf("expected event 1 to be context-only (used=200), got %+v", events[1])
		}
		if events[2].Conversation == nil || events[2].Conversation.Mode != "delta" {
			t.Fatalf("expected event 2 (turn 2) to carry conversation delta, got %+v", events[2])
		}
	})
}

func TestCC_P0_2_InteractionRequestedParity(t *testing.T) {
	var (
		mu   sync.Mutex
		reqs []proxysdk.InteractionRequestedData
	)
	p, err := NewProxy(ProxyOptions{
		Emit: func(method string, params any) {
			if method != proxysdk.NotifyInteractionRequested {
				return
			}
			tp, ok := params.(proxysdk.TurnNotificationParams)
			if !ok {
				return
			}
			if d, ok := tp.Data.(proxysdk.InteractionRequestedData); ok {
				mu.Lock()
				reqs = append(reqs, d)
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}

	turn := &activeTurn{
		turnID:       "t-perm",
		sourceTurnID: "src-perm",
		contentOpen:  make(map[string]string),
		contentText:  make(map[string]string),
		toolOpen:     make(map[string]string),
		interactions: make(map[string]*pendingInteraction),
	}
	s := &claudeSession{id: "s-perm", streamID: "st-perm", state: "running", activeTurn: turn}
	p.mu.Lock()
	p.initialized = true
	p.sessions[s.id] = s
	p.mu.Unlock()

	p.onPermissionRequest(s, "req-bash", "Bash", "Tool Bash requires permission.", map[string]any{
		"command":     "npm test",
		"description": "run unit tests",
	})
	p.onPermissionRequest(s, "req-plan", "ExitPlanMode", "Tool ExitPlanMode requires permission.", map[string]any{
		"plan": "## Ship it\n- step one",
	})
	p.onPermissionRequest(s, "req-ask", "AskUserQuestion", "Question prompt", map[string]any{
		"questions": []any{
			map[string]any{
				"question": "Select mode",
				"options":  []any{map[string]any{"label": "Fast"}, map[string]any{"label": "Safe"}},
			},
		},
	})

	mu.Lock()
	defer mu.Unlock()
	if len(reqs) != 3 {
		t.Fatalf("expected 3 interaction.requested events, got %d", len(reqs))
	}

	// 1. Bash permission
	bash := reqs[0]
	if bash.Presentation.Kind != "permission" || bash.Presentation.Tone != "warning" {
		t.Fatalf("CC-P0-2 violation on Bash presentation: got %+v, want kind=permission tone=warning", bash.Presentation)
	}
	if bash.Title != "Bash requires approval" {
		t.Fatalf("unexpected Bash title: %q", bash.Title)
	}
	bashSubj, ok := bash.Context["subject"].(map[string]any)
	if !ok {
		t.Fatalf("CC-P0-2 violation: expected Bash context.subject map, got %#v", bash.Context)
	}
	if bashSubj["toolName"] != "Bash" {
		t.Fatalf("expected Bash context.subject.toolName=Bash, got %#v", bashSubj["toolName"])
	}
	var bashPreview map[string]any
	if err := json.Unmarshal([]byte(fmt.Sprint(bashSubj["inputPreview"])), &bashPreview); err != nil {
		t.Fatalf("expected valid JSON in Bash inputPreview, got %#v (%v)", bashSubj["inputPreview"], err)
	}
	if bashPreview["command"] != "npm test" {
		t.Fatalf("unexpected Bash inputPreview command: %#v", bashPreview)
	}

	// 2. ExitPlanMode permission
	plan := reqs[1]
	if plan.Presentation.Kind != "permission" || plan.Presentation.Tone != "warning" {
		t.Fatalf("CC-P0-2 violation on ExitPlanMode presentation: got %+v", plan.Presentation)
	}
	if plan.Title != "ExitPlanMode requires approval" {
		t.Fatalf("unexpected ExitPlanMode title: %q", plan.Title)
	}
	planSubj, ok := plan.Context["subject"].(map[string]any)
	if !ok || planSubj["toolName"] != "ExitPlanMode" {
		t.Fatalf("CC-P0-2 violation: expected ExitPlanMode context.subject, got %#v", plan.Context)
	}
	var planPreview map[string]any
	if err := json.Unmarshal([]byte(fmt.Sprint(planSubj["inputPreview"])), &planPreview); err != nil {
		t.Fatalf("expected valid JSON in ExitPlanMode inputPreview: %v", err)
	}
	if planPreview["plan"] != "## Ship it\n- step one" {
		t.Fatalf("unexpected ExitPlanMode plan preview: %#v", planPreview)
	}

	// 3. AskUserQuestion
	ask := reqs[2]
	if ask.Presentation.Kind != "question" || ask.Presentation.Tone != "neutral" {
		t.Fatalf("CC-P0-2 violation on AskUserQuestion presentation: got %+v", ask.Presentation)
	}
	askSubj, ok := ask.Context["subject"].(map[string]any)
	if !ok || askSubj["toolName"] != "AskUserQuestion" {
		t.Fatalf("expected AskUserQuestion context.subject, got %#v", ask.Context)
	}
}

func TestCC_P1_1_CumulativeModelUsageBaselineSubtraction(t *testing.T) {
	var (
		mu     sync.Mutex
		usages []proxysdk.UsageUpdatedData
	)
	sp := NewStreamProcess("claude", t.TempDir(), nil, nil, StreamCallbacks{
		OnUsage: func(u proxysdk.UsageUpdatedData) {
			mu.Lock()
			usages = append(usages, u)
			mu.Unlock()
		},
	})

	startTurn := func(ctxUsed int64) {
		c := ctxUsed
		sp.mu.Lock()
		sp.turn = &activeStreamTurn{
			openingUUID:      proxysdk.NewUUID(),
			live:             true,
			unconsumed:       map[string]bool{},
			streamedMessages: make(map[string]bool),
			contextUsed:      &c,
		}
		sp.mu.Unlock()
	}

	// Turn 1: cumulative total = (100 in, 40 out, 20 cacheRead) -> delta (120 in, 40 out, 20 cached, 160 total).
	startTurn(120)
	sp.handleResult(map[string]any{
		"type":    "result",
		"subtype": "success",
		"result":  "one",
		"modelUsage": map[string]any{
			"claude-sonnet": map[string]any{
				"inputTokens":          float64(100),
				"outputTokens":         float64(40),
				"cacheReadInputTokens": float64(20),
				"contextWindow":        float64(200000),
			},
		},
	})

	// Turn 2: cumulative total = (250 in, 110 out, 50 cacheRead) -> delta (150+30=180 in, 70 out, 30 cached, 250 total).
	startTurn(260)
	sp.handleResult(map[string]any{
		"type":    "result",
		"subtype": "success",
		"result":  "two",
		"modelUsage": map[string]any{
			"claude-sonnet": map[string]any{
				"inputTokens":          float64(250),
				"outputTokens":         float64(110),
				"cacheReadInputTokens": float64(50),
				"contextWindow":        float64(200000),
			},
		},
	})

	// Out-of-turn background result advances baseline without emitting turn usage.
	sp.handleResult(map[string]any{
		"type":    "result",
		"subtype": "success",
		"result":  "bg",
		"modelUsage": map[string]any{
			"claude-sonnet": map[string]any{
				"inputTokens":          float64(300),
				"outputTokens":         float64(130),
				"cacheReadInputTokens": float64(50),
				"contextWindow":        float64(200000),
			},
		},
	})

	// Turn 3: cumulative total = (360 in, 160 out, 60 cacheRead) -> delta (60+10=70 in, 30 out, 10 cached, 100 total).
	startTurn(310)
	sp.handleResult(map[string]any{
		"type":    "result",
		"subtype": "success",
		"result":  "three",
		"modelUsage": map[string]any{
			"claude-sonnet": map[string]any{
				"inputTokens":          float64(360),
				"outputTokens":         float64(160),
				"cacheReadInputTokens": float64(60),
				"contextWindow":        float64(200000),
			},
		},
	})

	// Turn 4: counters decrease (e.g. /clear or process restart) -> baseline resets cleanly.
	startTurn(35)
	sp.handleResult(map[string]any{
		"type":    "result",
		"subtype": "success",
		"result":  "four",
		"modelUsage": map[string]any{
			"claude-sonnet": map[string]any{
				"inputTokens":          float64(25),
				"outputTokens":         float64(10),
				"cacheReadInputTokens": float64(0),
				"contextWindow":        float64(200000),
			},
		},
	})

	mu.Lock()
	defer mu.Unlock()
	if len(usages) != 4 {
		t.Fatalf("expected 4 usage updates, got %d: %+v", len(usages), usages)
	}
	want := [][4]int64{
		{120, 40, 20, 160},
		{180, 70, 30, 250},
		{70, 30, 10, 100},
		{25, 10, 0, 35},
	}
	for i, w := range want {
		c := usages[i].Conversation
		if c == nil || c.Mode != "delta" {
			t.Fatalf("turn %d: expected delta conversation usage, got %+v", i+1, c)
		}
		if *c.InputTokens != w[0] || *c.OutputTokens != w[1] || *c.CachedInputTokens != w[2] || *c.TotalTokens != w[3] {
			t.Fatalf("CC-P1-1 violation on turn %d: got in=%d out=%d cached=%d tot=%d, want %v",
				i+1, *c.InputTokens, *c.OutputTokens, *c.CachedInputTokens, *c.TotalTokens, w)
		}
		if usages[i].Context == nil || usages[i].Context.Window == nil || *usages[i].Context.Window != 200000 {
			t.Fatalf("turn %d: expected contextWindow=200000 preserved, got %+v", i+1, usages[i].Context)
		}
	}

	// Verify ReadSavedModelUsage reads the last cost-state record from a transcript.
	cfgDir := t.TempDir()
	workDir := t.TempDir()
	getenv := func(k string) string {
		if k == "CLAUDE_CONFIG_DIR" {
			return cfgDir
		}
		return ""
	}
	tp := sessionTranscriptPath("native-saved-1", workDir, getenv)
	if err := os.MkdirAll(filepath.Dir(tp), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	lines := strings.Join([]string{
		`{"type":"user","message":{"role":"user","content":"hi"}}`,
		`{"type":"cost-state","modelUsage":{"claude-sonnet":{"inputTokens":50,"outputTokens":10}}}`,
		`{"type":"cost-state","modelUsage":{"claude-sonnet":{"inputTokens":120,"outputTokens":35,"cacheReadInputTokens":15}}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(tp, []byte(lines), 0o600); err != nil {
		t.Fatalf("write transcript: %v", err)
	}
	saved := ReadSavedModelUsage("native-saved-1", workDir, getenv)
	totals := claudeModelUsageTotals(saved)
	if totals["claude-sonnet"]["inputTokens"] != 120 || totals["claude-sonnet"]["outputTokens"] != 35 || totals["claude-sonnet"]["cacheReadInputTokens"] != 15 {
		t.Fatalf("unexpected saved model usage totals: %+v", totals)
	}
}

func TestCC_P1_12_StderrFloodHelper(t *testing.T) {
	if os.Getenv("GO_WANT_CC_STDERR_FLOOD") != "1" {
		return
	}
	defer os.Exit(0)

	// Write >256 KiB to stderr (exceeds the 64 KiB pipe buffer by 4x) BEFORE
	// responding on stdout. If stderr is not drained, this blocks forever.
	chunk := strings.Repeat("verbose-stderr-diagnostic-line\n", 1024) // ~31 KiB
	for i := 0; i < 10; i++ {
		_, _ = os.Stderr.WriteString(chunk)
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for sc.Scan() {
		var frame map[string]any
		if json.Unmarshal(sc.Bytes(), &frame) != nil {
			continue
		}
		if frame["type"] != "control_request" {
			continue
		}
		reqID, _ := frame["request_id"].(string)
		req, _ := frame["request"].(map[string]any)
		subtype, _ := req["subtype"].(string)
		var body map[string]any
		switch subtype {
		case "initialize":
			body = map[string]any{
				"account": map[string]any{
					"apiProvider":      "firstParty",
					"subscriptionType": "max",
					"email":            "dev@example.com",
				},
				"models": []map[string]any{
					{
						"value":                 "default",
						"displayName":           "Default",
						"description":           "Default model",
						"supportsEffort":        true,
						"supportedEffortLevels": []string{"low", "medium", "high"},
					},
					{
						"value":                 "claude-sonnet-4-6",
						"displayName":           "Sonnet 4.6",
						"description":           "Fast model",
						"supportsEffort":        true,
						"supportedEffortLevels": []string{"low", "medium", "high"},
					},
				},
			}
		case "get_usage":
			body = map[string]any{
				"subscription_type":     "max",
				"rate_limits_available": true,
				"rate_limits": map[string]any{
					"five_hour": map[string]any{
						"utilization": 25.0,
						"resets_at":   time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339),
					},
				},
			}
		default:
			body = map[string]any{}
		}
		resp, _ := json.Marshal(map[string]any{
			"type": "control_response",
			"response": map[string]any{
				"subtype":    "success",
				"request_id": reqID,
				"response":   body,
			},
		})
		_, _ = os.Stdout.Write(append(resp, '\n'))
	}
}

func TestCC_P1_12_EphemeralQuotaAndCatalogDrainLargeStderr(t *testing.T) {
	selfExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	wrapper := filepath.Join(dir, "fake-claude-stderr.sh")
	script := fmt.Sprintf("#!/bin/sh\nGO_WANT_CC_STDERR_FLOOD=1 exec %q -test.run=^TestCC_P1_12_StderrFloodHelper$ -- \"$@\"\n", selfExe)
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatalf("write wrapper: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. probeNativeModels (catalog.go) must not deadlock when stderr exceeds 64 KiB.
	models := probeNativeModels(ctx, wrapper, os.Environ())
	if len(models) != 2 {
		t.Fatalf("CC-P1-12 violation: probeNativeModels failed under large stderr output, got %+v", models)
	}

	// 2. ReadOfficialQuota (quota.go) must not deadlock when stderr exceeds 64 KiB.
	agentHome := t.TempDir()
	getenv := func(k string) string {
		switch k {
		case proxysdk.RuntimeBinEnv:
			return wrapper
		case proxysdk.AgentHomeEnv:
			return agentHome
		case "CLAUDE_CONFIG_DIR":
			return agentHome
		default:
			return os.Getenv(k)
		}
	}
	res := ReadOfficialQuota(ctx, wrapper, os.Environ(), getenv, proxysdk.QuotaReadParams{
		IdentityNonce: strings.Repeat("a", 64),
	})
	if res.Status != "ready" {
		t.Fatalf("CC-P1-12 violation: ReadOfficialQuota failed under large stderr output, got %+v", res)
	}
}
