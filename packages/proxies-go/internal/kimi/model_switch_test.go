package kimi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/eventorder"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

type kimiRecordedConfigCall struct {
	ConfigID string `json:"configId"`
	Value    string `json:"value"`
}

func TestModelSwitchHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_KIMI_MODEL_SWITCH_HELPER") != "1" {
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
		fmt.Println("2.10.2")
		return
	}

	scenario := os.Getenv("KIMI_SWITCH_SCENARIO")
	recordPath := os.Getenv("KIMI_SWITCH_RECORD_FILE")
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
		b, _ := json.Marshal(kimiRecordedConfigCall{ConfigID: cfgID, Value: val})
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
				{"value": "model-a", "name": "Model A"},
				{"value": "model-b", "name": "Model B"},
			},
		}
	}
	thinkingOpt := func(cur string, vals ...string) map[string]any {
		opts := make([]map[string]any, 0, len(vals))
		for _, v := range vals {
			opts = append(opts, map[string]any{"value": v, "name": v})
		}
		return map[string]any{
			"id":           "thinking",
			"name":         "Thinking",
			"category":     "thought_level",
			"type":         "select",
			"currentValue": cur,
			"options":      opts,
		}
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
					"agentInfo":       map[string]any{"name": "kimi-code", "version": "2.10.2"},
					"agentCapabilities": map[string]any{
						"loadSession":         true,
						"mcpCapabilities":     map[string]any{"http": true},
						"sessionCapabilities": map[string]any{"resume": map[string]any{}, "close": map[string]any{}},
					},
				},
			})
		case "session/set_config_option":
			cfgID, _ := req.Params["configId"].(string)
			val, _ := req.Params["value"].(string)
			record(cfgID, val)
			if cfgID == "model" && val == "model-b" {
				switch scenario {
				case "default_differs":
					writeOut(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result":  map[string]any{"configOptions": []any{modelOpt("model-b"), thinkingOpt("medium", "low", "medium", "high")}},
					})
				case "default_matches":
					writeOut(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result":  map[string]any{"configOptions": []any{modelOpt("model-b"), thinkingOpt("high", "low", "medium", "high")}},
					})
				case "drops_thinking":
					writeOut(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result":  map[string]any{"configOptions": []any{modelOpt("model-b")}},
					})
				case "changes_choices":
					writeOut(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result":  map[string]any{"configOptions": []any{modelOpt("model-b"), thinkingOpt("medium", "low", "medium")}},
					})
				case "no_options_returned":
					writeOut(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result":  map[string]any{"ok": true},
					})
				default:
					writeOut(map[string]any{
						"jsonrpc": "2.0",
						"id":      req.ID,
						"result":  map[string]any{"ok": true},
					})
				}
				continue
			}
			if cfgID == "thinking" {
				writeOut(map[string]any{
					"jsonrpc": "2.0",
					"id":      req.ID,
					"result":  map[string]any{"configOptions": []any{modelOpt("model-b"), thinkingOpt(val, "low", "medium", "high")}},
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
		case "session/close":
			writeOut(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"ok": true}})
		default:
			writeOut(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": map[string]any{"ok": true}})
		}
	}
}

func makeKimiModelSwitchLane(t *testing.T, scenario string) (*ACPLane, *acpSession, string, <-chan string) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	recFile := filepath.Join(dir, "calls.jsonl")
	bin := filepath.Join(dir, "kimi")
	script := fmt.Sprintf(
		"#!/bin/sh\nexport GO_WANT_KIMI_MODEL_SWITCH_HELPER=1\nexport KIMI_SWITCH_SCENARIO=%q\nexport KIMI_SWITCH_RECORD_FILE=%q\nexec %q -test.run=^TestModelSwitchHelperProcess$ -- \"$@\"\n",
		scenario, recFile, exe,
	)
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write wrapper: %v", err)
	}

	doneCh := make(chan string, 16)
	seqs := proxysdk.NewStreamSequencer()
	sink := eventorder.NewOrderedStreamSink(func(method string, params any) {
		if method == proxysdk.NotifyTurnCompleted {
			raw, _ := json.Marshal(params)
			doneCh <- string(raw)
		}
	})
	notifier := proxysdk.NewNotifier(sink.Emit, seqs)
	home := t.TempDir()
	env := proxysdk.EnvSlice(os.Environ(), map[string]*string{
		"HOME":                proxysdk.StrPtr(home),
		"KIMI_CODE_HOME":      proxysdk.StrPtr(home),
		proxysdk.AgentHomeEnv: proxysdk.StrPtr(home),
	})
	lane := NewACPLane(bin, "0.8.0", env, func(k string) string {
		if k == "HOME" || k == "KIMI_CODE_HOME" || k == proxysdk.AgentHomeEnv {
			return home
		}
		return os.Getenv(k)
	}, notifier, sink)
	t.Cleanup(func() { _ = lane.Stop() })

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cli, gen, err := lane.ensureClient(ctx)
	if err != nil {
		t.Fatalf("ensureClient: %v", err)
	}
	sess := &acpSession{
		id:              "s-1",
		nativeSessionID: "nat-1",
		streamID:        "stream-1",
		cwd:             dir,
		client:          cli,
		clientGen:       gen,
		state:           "idle",
		model:           "model-a",
		thinking:        "high",
	}
	lane.mu.Lock()
	lane.sessions[sess.id] = sess
	lane.byNative[sess.nativeSessionID] = sess
	lane.mu.Unlock()
	return lane, sess, recFile, doneCh
}

func readKimiRecordedCalls(t *testing.T, recFile string) []kimiRecordedConfigCall {
	t.Helper()
	b, err := os.ReadFile(recFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatalf("read record file: %v", err)
	}
	var out []kimiRecordedConfigCall
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		if line == "" {
			continue
		}
		var c kimiRecordedConfigCall
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			t.Fatalf("unmarshal record line %q: %v", line, err)
		}
		out = append(out, c)
	}
	return out
}

func TestKimiACPModelSwitchThinkingOptions(t *testing.T) {
	t.Run("reapplies_same_effort_when_destination_default_differs", func(t *testing.T) {
		lane, sess, recFile, doneCh := makeKimiModelSwitchLane(t, "default_differs")
		err := lane.StartTurn(context.Background(), proxysdk.TurnStartParams{
			SessionID: "s-1",
			StreamID:  "stream-1",
			TurnID:    "t-1",
			Input:     []proxysdk.InputItem{{Type: "text", Text: "hi"}},
			Config:    proxysdk.ConfigMap{"model": "model-b", "thinking": "high"},
		})
		if err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for turn completion")
		}
		want := []kimiRecordedConfigCall{
			{ConfigID: "model", Value: "model-b"},
			{ConfigID: "thinking", Value: "high"},
		}
		if got := readKimiRecordedCalls(t, recFile); !reflect.DeepEqual(got, want) {
			t.Fatalf("config calls = %+v, want %+v", got, want)
		}
		lane.mu.Lock()
		gotModel, gotThinking := sess.model, sess.thinking
		lane.mu.Unlock()
		if gotModel != "model-b" || gotThinking != "high" {
			t.Fatalf("session state = (%q, %q), want (model-b, high)", gotModel, gotThinking)
		}
	})

	t.Run("skips_redundant_effort_when_destination_default_matches", func(t *testing.T) {
		lane, _, recFile, doneCh := makeKimiModelSwitchLane(t, "default_matches")
		err := lane.StartTurn(context.Background(), proxysdk.TurnStartParams{
			SessionID: "s-1",
			StreamID:  "stream-1",
			TurnID:    "t-1",
			Input:     []proxysdk.InputItem{{Type: "text", Text: "hi"}},
			Config:    proxysdk.ConfigMap{"model": "model-b", "thinking": "high"},
		})
		if err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for turn completion")
		}
		want := []kimiRecordedConfigCall{
			{ConfigID: "model", Value: "model-b"},
		}
		if got := readKimiRecordedCalls(t, recFile); !reflect.DeepEqual(got, want) {
			t.Fatalf("config calls = %+v, want %+v", got, want)
		}
	})

	t.Run("clears_cached_thinking_and_rejects_request_when_destination_drops_thinking", func(t *testing.T) {
		lane, sess, recFile, _ := makeKimiModelSwitchLane(t, "drops_thinking")
		err := lane.StartTurn(context.Background(), proxysdk.TurnStartParams{
			SessionID: "s-1",
			StreamID:  "stream-1",
			TurnID:    "t-1",
			Input:     []proxysdk.InputItem{{Type: "text", Text: "hi"}},
			Config:    proxysdk.ConfigMap{"model": "model-b", "thinking": "high"},
		})
		var derr *proxysdk.DomainError
		if !errors.As(err, &derr) || derr.Code != proxysdk.DomainConfigValueInvalid {
			t.Fatalf("expected CONFIG_VALUE_INVALID, got %v", err)
		}
		want := []kimiRecordedConfigCall{{ConfigID: "model", Value: "model-b"}}
		if got := readKimiRecordedCalls(t, recFile); !reflect.DeepEqual(got, want) {
			t.Fatalf("config calls = %+v, want %+v", got, want)
		}
		lane.mu.Lock()
		gotModel, gotThinking := sess.model, sess.thinking
		lane.mu.Unlock()
		if gotModel != "model-b" || gotThinking != "" {
			t.Fatalf("session state = (%q, %q), want (model-b, \"\")", gotModel, gotThinking)
		}
	})

	t.Run("rejects_dropped_choice_when_destination_changes_choices", func(t *testing.T) {
		lane, sess, recFile, _ := makeKimiModelSwitchLane(t, "changes_choices")
		err := lane.StartTurn(context.Background(), proxysdk.TurnStartParams{
			SessionID: "s-1",
			StreamID:  "stream-1",
			TurnID:    "t-1",
			Input:     []proxysdk.InputItem{{Type: "text", Text: "hi"}},
			Config:    proxysdk.ConfigMap{"model": "model-b", "thinking": "high"},
		})
		var derr *proxysdk.DomainError
		if !errors.As(err, &derr) || derr.Code != proxysdk.DomainConfigValueInvalid {
			t.Fatalf("expected CONFIG_VALUE_INVALID, got %v", err)
		}
		want := []kimiRecordedConfigCall{{ConfigID: "model", Value: "model-b"}}
		if got := readKimiRecordedCalls(t, recFile); !reflect.DeepEqual(got, want) {
			t.Fatalf("config calls = %+v, want %+v", got, want)
		}
		lane.mu.Lock()
		gotThinking := sess.thinking
		lane.mu.Unlock()
		if gotThinking != "medium" {
			t.Fatalf("cached thinking = %q, want medium", gotThinking)
		}
	})

	t.Run("reapplies_effort_when_model_set_omits_configOptions", func(t *testing.T) {
		lane, _, recFile, doneCh := makeKimiModelSwitchLane(t, "no_options_returned")
		err := lane.StartTurn(context.Background(), proxysdk.TurnStartParams{
			SessionID: "s-1",
			StreamID:  "stream-1",
			TurnID:    "t-1",
			Input:     []proxysdk.InputItem{{Type: "text", Text: "hi"}},
			Config:    proxysdk.ConfigMap{"model": "model-b", "thinking": "high"},
		})
		if err != nil {
			t.Fatalf("StartTurn: %v", err)
		}
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for turn completion")
		}
		want := []kimiRecordedConfigCall{
			{ConfigID: "model", Value: "model-b"},
			{ConfigID: "thinking", Value: "high"},
		}
		if got := readKimiRecordedCalls(t, recFile); !reflect.DeepEqual(got, want) {
			t.Fatalf("config calls = %+v, want %+v", got, want)
		}
	})
}
