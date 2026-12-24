package grok

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

type grokRecordedConfigCall struct {
	ConfigID string `json:"configId"`
	Value    string `json:"value"`
}

func TestGrokModelSwitchHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_GROK_MODEL_SWITCH_HELPER") != "1" {
		return
	}
	defer os.Exit(0)

	args := []string{}
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	if len(args) > 0 && args[0] == "--version" {
		fmt.Println("grok 1.0.116")
		return
	}

	scenario := os.Getenv("GROK_SWITCH_SCENARIO")
	recordPath := os.Getenv("GROK_SWITCH_RECORD_FILE")
	writeOut := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = os.Stdout.Write(append(b, '\n'))
	}
	record := func(cfgID, val string) {
		if recordPath == "" {
			return
		}
		f, err := os.OpenFile(recordPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return
		}
		b, _ := json.Marshal(grokRecordedConfigCall{ConfigID: cfgID, Value: val})
		_, _ = f.Write(append(b, '\n'))
		_ = f.Close()
	}

	modelOpt := func(cur string) map[string]any {
		return map[string]any{
			"id":           "model",
			"name":         "Model",
			"category":     "model",
			"type":         "select",
			"currentValue": cur,
			"options": []map[string]any{
				{"value": "grok-a", "name": "Grok A"},
				{"value": "grok-b", "name": "Grok B"},
			},
		}
	}
	effortOpt := func(cur string, vals ...string) map[string]any {
		opts := make([]map[string]any, 0, len(vals))
		for _, v := range vals {
			opts = append(opts, map[string]any{"value": v, "name": v})
		}
		return map[string]any{
			"id":           "reasoning_effort",
			"name":         "Reasoning Effort",
			"category":     "thought_level",
			"type":         "select",
			"currentValue": cur,
			"options":      opts,
		}
	}
	extractVal := func(raw any) string {
		if s, ok := raw.(string); ok {
			return s
		}
		if m, ok := raw.(map[string]any); ok {
			if s, ok := m["value"].(string); ok {
				return s
			}
		}
		return ""
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		if json.Unmarshal([]byte(line), &req) != nil || len(req.ID) == 0 {
			continue
		}
		switch req.Method {
		case "initialize":
			writeOut(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"protocolVersion": 1,
					"agentCapabilities": map[string]any{
						"loadSession":     true,
						"mcpCapabilities": map[string]any{"http": true},
					},
				},
			})
		case "_x.ai/mcp/list":
			writeOut(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"sessionMcpResolved": true, "servers": []any{}},
			})
		case "session/new":
			writeOut(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result": map[string]any{
					"sessionId":     "nat-1",
					"configOptions": []any{modelOpt("grok-a"), effortOpt("high", "low", "medium", "high")},
				},
			})
		case "session/set_config_option":
			cfgID, _ := req.Params["configId"].(string)
			val := extractVal(req.Params["value"])
			record(cfgID, val)
			if cfgID == "model" && val == "grok-b" {
				switch scenario {
				case "default_differs":
					writeOut(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result":  map[string]any{"configOptions": []any{modelOpt("grok-b"), effortOpt("medium", "low", "medium", "high")}},
					})
				case "default_matches":
					writeOut(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result":  map[string]any{"configOptions": []any{modelOpt("grok-b"), effortOpt("high", "low", "medium", "high")}},
					})
				case "drops_effort":
					writeOut(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result":  map[string]any{"configOptions": []any{modelOpt("grok-b")}},
					})
				case "changes_choices":
					writeOut(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result":  map[string]any{"configOptions": []any{modelOpt("grok-b"), effortOpt("medium", "low", "medium")}},
					})
				case "no_options_returned":
					writeOut(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result":  map[string]any{"ok": true},
					})
				default:
					writeOut(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"ok": true}})
				}
				continue
			}
			if cfgID == "reasoning_effort" {
				writeOut(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  map[string]any{"configOptions": []any{modelOpt("grok-b"), effortOpt(val, "low", "medium", "high")}},
				})
				continue
			}
			writeOut(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"ok": true}})
		case "session/prompt":
			writeOut(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"stopReason": "end_turn"},
			})
		default:
			writeOut(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"ok": true}})
		}
	}
}

func makeGrokModelSwitchProxy(t *testing.T, scenario string) (*Proxy, string, string, <-chan string, *[]proxysdk.SessionUpdatedData, *sync.Mutex) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	recFile := filepath.Join(dir, "calls.jsonl")
	bin := filepath.Join(dir, "grok")
	script := fmt.Sprintf(
		"#!/bin/sh\nexport GO_WANT_GROK_MODEL_SWITCH_HELPER=1\nexport GROK_SWITCH_SCENARIO=%q\nexport GROK_SWITCH_RECORD_FILE=%q\nexec %q -test.run=^TestGrokModelSwitchHelperProcess$ -- \"$@\"\n",
		scenario, recFile, exe,
	)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write wrapper: %v", err)
	}

	workDir := t.TempDir()
	grokHome := t.TempDir()
	doneCh := make(chan string, 16)
	var mu sync.Mutex
	var updates []proxysdk.SessionUpdatedData

	p, err := NewProxy(ProxyOptions{
		BinaryPath: bin,
		DataDir:    t.TempDir(),
		Env: proxysdk.EnvSlice(os.Environ(), map[string]*string{
			"HOME":                 proxysdk.StrPtr(workDir),
			"GROK_HOME":            proxysdk.StrPtr(grokHome),
			proxysdk.AgentHomeEnv:  proxysdk.StrPtr(grokHome),
			proxysdk.RuntimeBinEnv: proxysdk.StrPtr(bin),
		}),
		Getenv: func(k string) string {
			if k == "GROK_HOME" || k == proxysdk.AgentHomeEnv {
				return grokHome
			}
			if k == "HOME" {
				return workDir
			}
			return os.Getenv(k)
		},
		Emit: func(method string, params any) {
			raw, _ := json.Marshal(params)
			if method == proxysdk.NotifyTurnCompleted {
				doneCh <- string(raw)
			}
			if method == proxysdk.NotifySessionUpdated {
				var env struct {
					Data proxysdk.SessionUpdatedData `json:"data"`
				}
				if json.Unmarshal(raw, &env) == nil {
					mu.Lock()
					updates = append(updates, env.Data)
					mu.Unlock()
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("NewProxy: %v", err)
	}
	t.Cleanup(func() { _ = p.Close() })

	if _, err := dispatchGrok(t, p, proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": proxysdk.ProtocolName, "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test", "version": "0.8.2"},
	}, nil); err != nil {
		t.Fatalf("initialize: %v", err)
	}
	sessRaw, err := dispatchGrok(t, p, proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-1",
		"workspace": map[string]any{"cwd": workDir, "roots": []string{workDir}},
		"config":    map[string]any{},
	}, nil)
	if err != nil {
		t.Fatalf("session.create: %v", err)
	}
	var sessRes proxysdk.SessionResult
	if err := json.Unmarshal(sessRaw, &sessRes); err != nil {
		t.Fatalf("unmarshal session.create: %v", err)
	}
	return p, sessRes.Session.StreamID, recFile, doneCh, &updates, &mu
}

func readGrokRecordedCalls(t *testing.T, recFile string) []grokRecordedConfigCall {
	t.Helper()
	b, err := os.ReadFile(recFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read record file: %v", err)
	}
	var out []grokRecordedConfigCall
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var c grokRecordedConfigCall
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatalf("unmarshal record line %q: %v", line, err)
		}
		out = append(out, c)
	}
	return out
}

func TestGrokModelSwitchReasoningEffortOptions(t *testing.T) {
	t.Run("reapplies_same_effort_when_destination_default_differs", func(t *testing.T) {
		p, streamID, recFile, doneCh, _, _ := makeGrokModelSwitchProxy(t, "default_differs")
		_, err := dispatchGrok(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "s-1",
			"streamId":  streamID,
			"turnId":    "t-1",
			"input":     []any{map[string]any{"type": "text", "text": "hi"}},
			"config":    map[string]any{"model": "grok-b", "reasoning_effort": "high"},
		}, nil)
		if err != nil {
			t.Fatalf("turn.start: %v", err)
		}
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for turn completion")
		}
		want := []grokRecordedConfigCall{
			{ConfigID: "model", Value: "grok-b"},
			{ConfigID: "reasoning_effort", Value: "high"},
		}
		if got := readGrokRecordedCalls(t, recFile); !reflect.DeepEqual(got, want) {
			t.Fatalf("config calls = %+v, want %+v", got, want)
		}
		p.mu.Lock()
		gotModel, gotEffort := p.sessions["s-1"].model, p.sessions["s-1"].effort
		p.mu.Unlock()
		if gotModel != "grok-b" || gotEffort != "high" {
			t.Fatalf("session state = (%q, %q), want (grok-b, high)", gotModel, gotEffort)
		}
	})

	t.Run("skips_redundant_effort_when_destination_default_matches", func(t *testing.T) {
		p, streamID, recFile, doneCh, _, _ := makeGrokModelSwitchProxy(t, "default_matches")
		_, err := dispatchGrok(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "s-1",
			"streamId":  streamID,
			"turnId":    "t-1",
			"input":     []any{map[string]any{"type": "text", "text": "hi"}},
			"config":    map[string]any{"model": "grok-b", "reasoning_effort": "high"},
		}, nil)
		if err != nil {
			t.Fatalf("turn.start: %v", err)
		}
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for turn completion")
		}
		want := []grokRecordedConfigCall{{ConfigID: "model", Value: "grok-b"}}
		if got := readGrokRecordedCalls(t, recFile); !reflect.DeepEqual(got, want) {
			t.Fatalf("config calls = %+v, want %+v", got, want)
		}
	})

	t.Run("clears_cached_effort_and_rejects_request_when_destination_drops_effort", func(t *testing.T) {
		p, streamID, recFile, _, updates, mu := makeGrokModelSwitchProxy(t, "drops_effort")
		_, err := dispatchGrok(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "s-1",
			"streamId":  streamID,
			"turnId":    "t-1",
			"input":     []any{map[string]any{"type": "text", "text": "hi"}},
			"config":    map[string]any{"model": "grok-b", "reasoning_effort": "high"},
		}, nil)
		var derr *proxysdk.DomainError
		if !errors.As(err, &derr) || derr.Code != proxysdk.DomainConfigValueInvalid {
			t.Fatalf("expected CONFIG_VALUE_INVALID, got %v", err)
		}
		want := []grokRecordedConfigCall{{ConfigID: "model", Value: "grok-b"}}
		if got := readGrokRecordedCalls(t, recFile); !reflect.DeepEqual(got, want) {
			t.Fatalf("config calls = %+v, want %+v", got, want)
		}
		p.mu.Lock()
		gotModel, gotEffort := p.sessions["s-1"].model, p.sessions["s-1"].effort
		_, hasFP := p.turnFingerpr["s-1\x00"+streamID+"\x00t-1"]
		p.mu.Unlock()
		if gotModel != "grok-b" || gotEffort != "" {
			t.Fatalf("session state = (%q, %q), want (grok-b, \"\")", gotModel, gotEffort)
		}
		if hasFP {
			t.Fatal("expected turn fingerprint to be cleared after CONFIG_VALUE_INVALID")
		}
		mu.Lock()
		sawUpdated := len(*updates) > 0
		mu.Unlock()
		if !sawUpdated {
			t.Fatal("expected session.updated notification with destination model configOptions")
		}
	})

	t.Run("rejects_dropped_choice_when_destination_changes_choices", func(t *testing.T) {
		p, streamID, recFile, _, _, _ := makeGrokModelSwitchProxy(t, "changes_choices")
		_, err := dispatchGrok(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "s-1",
			"streamId":  streamID,
			"turnId":    "t-1",
			"input":     []any{map[string]any{"type": "text", "text": "hi"}},
			"config":    map[string]any{"model": "grok-b", "reasoning_effort": "high"},
		}, nil)
		var derr *proxysdk.DomainError
		if !errors.As(err, &derr) || derr.Code != proxysdk.DomainConfigValueInvalid {
			t.Fatalf("expected CONFIG_VALUE_INVALID, got %v", err)
		}
		want := []grokRecordedConfigCall{{ConfigID: "model", Value: "grok-b"}}
		if got := readGrokRecordedCalls(t, recFile); !reflect.DeepEqual(got, want) {
			t.Fatalf("config calls = %+v, want %+v", got, want)
		}
		p.mu.Lock()
		gotEffort := p.sessions["s-1"].effort
		p.mu.Unlock()
		if gotEffort != "medium" {
			t.Fatalf("cached effort = %q, want medium", gotEffort)
		}
	})

	t.Run("reapplies_effort_when_model_set_omits_configOptions", func(t *testing.T) {
		p, streamID, recFile, doneCh, _, _ := makeGrokModelSwitchProxy(t, "no_options_returned")
		_, err := dispatchGrok(t, p, proxysdk.MethodTurnStart, map[string]any{
			"sessionId": "s-1",
			"streamId":  streamID,
			"turnId":    "t-1",
			"input":     []any{map[string]any{"type": "text", "text": "hi"}},
			"config":    map[string]any{"model": "grok-b", "reasoning_effort": "high"},
		}, nil)
		if err != nil {
			t.Fatalf("turn.start: %v", err)
		}
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for turn completion")
		}
		want := []grokRecordedConfigCall{
			{ConfigID: "model", Value: "grok-b"},
			{ConfigID: "reasoning_effort", Value: "high"},
		}
		if got := readGrokRecordedCalls(t, recFile); !reflect.DeepEqual(got, want) {
			t.Fatalf("config calls = %+v, want %+v", got, want)
		}
	})
}
