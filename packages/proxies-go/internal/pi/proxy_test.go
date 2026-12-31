package pi

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// Re-exec the race-instrumented test binary instead of a shell emulator.
func TestMain(m *testing.M) {
	// A readiness probe deliberately strips inherited environment variables.
	if os.Getenv("PI_FAKE_RPC") == "1" || slices.Equal(os.Args[1:], []string{"--mode", "rpc"}) {
		if slices.Equal(os.Args[1:], []string{"--version"}) {
			fmt.Println(os.Getenv("PI_FAKE_VERSION"))
			return
		}
		if len(os.Args) < 3 || os.Args[1] != "--mode" || os.Args[2] != "rpc" {
			panic("unexpected Pi flags")
		}
		fakeCLI()
		return
	}
	os.Exit(m.Run())
}

func fakeCLI() {
	cwd, _ := os.Getwd()
	if cwd != os.Getenv("HOME") || os.Getenv(sdk.HostBindingKeyEnv) != "" {
		panic("wrong child environment")
	}
	if os.Getenv("PI_FAKE_RPC") == "" && os.Getenv("PI_CODING_AGENT_DIR") != filepath.Join(cwd, "agent") {
		panic("unisolated compatibility probe")
	}
	id := fmt.Sprint(os.Getpid())
	file := filepath.Join(cwd, id+".jsonl")
	send := func(v object) {
		if err := json.NewEncoder(os.Stdout).Encode(v); err != nil {
			panic(err)
		}
	}
	emit := func(kind string) { send(object{"type": kind}) }
	answer := func(id, kind string, data object) {
		send(object{"type": "response", "id": id, "command": kind, "success": true, "data": data})
	}
	end := func(stop string) {
		send(object{"type": "agent_end", "willRetry": false, "messages": []object{{"role": "assistant", "stopReason": stop}}})
	}
	delta := func(kind string) {
		send(object{"type": "message_update", "assistantMessageEvent": object{"type": kind + "_delta", "delta": "value"}})
	}
	model := object{"provider": "local", "id": "family/model"}
	if os.Getenv("PI_FAKE_CONTEXT_WINDOW") == "1" {
		model["contextWindow"] = 200000
	}
	authGated := os.Getenv("PI_FAKE_AUTH_GATE") == "1"
	signedInAtStart := true
	if authGated {
		signedInAtStart = detectPiAuthState(piConfigHome(os.Getenv), os.Getenv) == piAuthSignedIn
		if !signedInAtStart {
			model = object{}
		}
	}
	if pidLog := os.Getenv("PI_FAKE_PID_LOG"); pidLog != "" {
		if f, err := os.OpenFile(pidLog, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600); err == nil {
			_, _ = fmt.Fprintf(f, "%d\n", os.Getpid())
			_ = f.Close()
		}
	}
	var held string
	var prompts []object
	var queue []string
	var sessionName string
	configured := false
	if dumpPath := os.Getenv("PI_FAKE_ARGS_DUMP"); dumpPath != "" {
		rawArgs, _ := json.Marshal(os.Args[1:])
		_ = os.WriteFile(dumpPath, rawArgs, 0600)
	}
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		var req object
		if json.Unmarshal(scanner.Bytes(), &req) != nil || req["jsonrpc"] != nil {
			panic("not Pi JSONL")
		}
		rid := req["id"].(string)
		kind := req["type"].(string)
		data := object{}
		switch kind {
		case "get_state":
			send(object{"type": "fork.ready", "id": 42, "data": []int{1, 2}})
			data = object{"model": model, "sessionFile": file, "sessionId": id, "thinkingLevel": "off"}
			if sessionName != "" {
				data["sessionName"] = sessionName
			}
		case "set_session_name":
			name, _ := req["name"].(string)
			if strings.TrimSpace(name) == "" {
				send(object{"type": "response", "id": rid, "command": kind, "success": false, "error": "empty name"})
				continue
			}
			sessionName = name
			if dumpPath := os.Getenv("PI_FAKE_RENAME_DUMP"); dumpPath != "" {
				_ = os.WriteFile(dumpPath, []byte(name), 0600)
			}
		case "get_available_models":
			if !signedInAtStart {
				data["models"] = []object{}
			} else {
				data["models"] = []object{model, {"provider": "other", "id": "family/model"}}
			}
		case "get_available_thinking_levels":
			data["levels"] = []string{"off", "high"}
		case "get_commands":
			data["commands"] = []object{{"name": "skill:demo", "sourceInfo": object{"scope": "project"}}}
		case "set_model":
			if !signedInAtStart {
				send(object{"type": "response", "id": rid, "command": kind, "success": false, "error": "not authenticated"})
				continue
			}
			if req["provider"] != "other" || req["modelId"] != "family/model" {
				panic("lost provider")
			}
			configured = true
		case "set_thinking_level":
			if !configured || req["level"] != "high" {
				panic("lost level")
			}
		case "new_session":
			if parent, ok := req["parentSession"]; ok && !strings.HasSuffix(parent.(string), ".jsonl") {
				panic("bad parent")
			}
			if os.Getenv("PI_FAKE_LAZY") == "1" {
				break
			}
			if err := os.WriteFile(file, nil, 0600); err != nil {
				panic(err)
			}
		case "switch_session":
			file = req["sessionPath"].(string)
			id = strings.TrimSuffix(filepath.Base(file), ".jsonl")
		case "fork", "clone":
			if kind == "fork" && req["entryId"] != "e2" {
				panic("wrong fork entry")
			}
			id = fmt.Sprint(os.Getpid())
			file = filepath.Join(cwd, id+".jsonl")
			if err := os.WriteFile(file, nil, 0600); err != nil {
				panic(err)
			}
		case "get_fork_messages":
			data["messages"] = prompts
		case "get_messages":
			data["messages"] = []object{
				{"role": "user", "content": "question", "timestamp": 1},
				{"role": "assistant", "content": []object{{"type": "text", "text": "answer"}}, "timestamp": 2, "stopReason": "stop"},
			}
		case "get_session_stats":
			data = object{"totalMessages": 1, "sessionId": id}
			if os.Getenv("PI_FAKE_STATS") == "1" {
				data["tokens"] = object{"input": 500, "output": 120, "cacheRead": 200, "cacheWrite": 50, "total": 870}
				data["contextUsage"] = object{"tokens": 750, "contextWindow": 200000, "percent": 0.375}
			} else if os.Getenv("PI_FAKE_STATS") == "null_context" {
				data["tokens"] = object{"input": 100, "output": 20, "cacheRead": 0, "cacheWrite": 0, "total": 120}
				data["contextUsage"] = object{"tokens": nil, "contextWindow": 200000, "percent": nil}
			}
		case "prompt":
			prompts = append(prompts, object{"entryId": fmt.Sprintf("e%d", len(prompts)+1)})
			data["disposition"] = "started"
			switch msg := req["message"].(string); msg {
			case "handled":
				data["disposition"] = "handled"
			case "legacy":
				send(object{"type": "response", "id": rid, "command": kind, "success": true})
				emit("agent_start")
				delta("thinking")
				send(object{"type": "fork.telemetry", "id": 17, "command": false, "success": "custom"})
				delta("text")
				end("stop")
				continue
			case "persist":
				if err := os.WriteFile(file, nil, 0600); err != nil {
					panic(err)
				}
				end("stop")
				emit("agent_settled")
			case "expire":
				held = rid
				send(object{"type": "extension_ui_request", "id": msg, "method": "input", "timeout": 15})
				continue
			case "confirm", "input", "editor", "select":
				held = rid
				send(object{"type": "extension_ui_request", "id": msg, "method": msg, "title": "Test", "options": []string{"one", "two"}})
				continue // No prompt reply until the Host round trip.
			case "retry":
				if !configured || req["streamingBehavior"] != "steer" || req["images"].([]any)[0].(object)["mimeType"] != "image/png" {
					panic("missing prompt fields")
				}
				emit("agent_start")
				delta("thinking")
				end("error")
				emit("auto_retry_start")
				emit("compaction_start")
				emit("compaction_end")
				emit("agent_start")
				delta("text")
				for _, phase := range []string{"start", "update", "end"} {
					ev := object{"type": "tool_execution_" + phase, "toolCallId": "call", "toolName": "bash"}
					switch phase {
					case "start":
						ev["args"] = object{"command": "echo hello", "apiKey": "secret-value"}
					case "update":
						ev["partialResult"] = "partial"
					case "end":
						ev["result"] = object{"text": "hello" + strings.Repeat("a", 40000), "password": "secret-value"}
					}
					send(ev)
				}
				for _, notice := range []string{"notify", "setStatus", "setWidget"} {
					send(object{"type": "extension_ui_request", "method": notice, "message": "test", "widgetLines": []string{"test"}, "statusText": "test"})
				}
				end("stop")
				emit("agent_settled")
			case "error":
				end("error")
				emit("agent_settled")
			case "abort":
				held = rid
				emit("agent_start")
				continue
			case "usage_and_diffs":
				emit("agent_start")
				emit("turn_start")
				emit("message_start")
				send(object{
					"type":  "message_update",
					"usage": object{"input": 100, "output": 10, "cacheRead": 40, "cacheWrite": 20, "totalTokens": 170},
					"assistantMessageEvent": object{"type": "text_delta", "delta": "part1 "},
				})
				send(object{
					"type":  "message_update",
					"usage": object{"input": 100, "output": 25, "cacheRead": 40, "cacheWrite": 20, "totalTokens": 185},
					"assistantMessageEvent": object{"type": "text_delta", "delta": "part2"},
				})
				send(object{
					"type": "message_end",
					"message": object{
						"role":       "assistant",
						"stopReason": "toolUse",
						"usage":      object{"input": 100, "output": 25, "cacheRead": 40, "cacheWrite": 20, "totalTokens": 185},
					},
				})
				// Edit tool with result.details.patch containing a secret.
				send(object{"type": "tool_execution_start", "toolCallId": "tc-edit", "toolName": "edit", "args": object{"path": "config.go", "edits": []object{{"oldText": "a", "newText": "b"}}}})
				send(object{
					"type":       "tool_execution_end",
					"toolCallId": "tc-edit",
					"toolName":   "edit",
					"isError":    false,
					"result": object{
						"content": []object{{"type": "text", "text": "Successfully replaced 1 block(s) in config.go."}},
						"details": object{
							"patch": "--- config.go\n+++ config.go\n@@ -1,1 +1,1 @@\n-old\n+Authorization: Bearer pi_diff_secret_12345678\n",
							"diff":  "- 1 old\n+ 1 Authorization: Bearer pi_diff_secret_12345678",
						},
					},
				})
				// Write tool (details is null in Pi) containing a secret.
				send(object{"type": "tool_execution_start", "toolCallId": "tc-write", "toolName": "write", "args": object{"path": "env.txt", "content": "TOKEN=sk-pisecret1234567890abcdef\nOK=1\n"}})
				send(object{
					"type":       "tool_execution_end",
					"toolCallId": "tc-write",
					"toolName":   "write",
					"isError":    false,
					"result":     object{"content": []object{{"type": "text", "text": "Successfully wrote to env.txt"}}},
				})
				// Failed edit must NOT emit diff.updated.
				send(object{"type": "tool_execution_start", "toolCallId": "tc-edit-err", "toolName": "edit", "args": object{"path": "bad.go", "edits": []object{{"oldText": "x", "newText": "y"}}}})
				send(object{
					"type":       "tool_execution_end",
					"toolCallId": "tc-edit-err",
					"toolName":   "edit",
					"isError":    true,
					"result":     object{"content": []object{{"type": "text", "text": "not found"}}},
				})
				end("stop")
				emit("agent_settled")
			case "exit":
				return
			default:
				delta("text")
				end("stop")
				emit("agent_settled")
			}
		case "extension_ui_response":
			if rid == "expire" {
				if req["cancelled"] != true {
					panic("timeout must cancel")
				}
			} else if rid == "confirm" {
				if req["confirmed"] != true {
					panic("no confirmation")
				}
			} else if req["value"] != "two" {
				panic("incorrect UI value")
			}
			answer(held, "prompt", object{"disposition": "handled"})
			continue
		case "steer", "follow_up", "clear_queue", "abort":
			queue = append(queue, kind)
			if kind == "abort" {
				if !slices.Equal(queue, []string{"steer", "follow_up", "clear_queue", "abort"}) {
					panic("incorrect queue order")
				}
				answer(held, "prompt", object{"disposition": "started"})
				end("aborted")
				send(object{"type": "agent_settled", "aborted": true})
			}
		default:
			panic(kind)
		}
		answer(rid, kind, data)
	}
}

type notification struct {
	method string
	data   sdk.TurnNotificationParams
}
type fixture struct {
	*testing.T
	p      *Proxy
	events chan notification
	info   sdk.Session
	cwd    string
}

func (f *fixture) request(method string, args any, options ...object) (any, error) {
	f.Helper()
	params, err := json.Marshal(args)
	if err != nil {
		f.Fatal(err)
	}
	req := sdk.WireRequest{Method: method, Params: params}
	if len(options) > 0 {
		req.Extensions, _ = json.Marshal(object{PluginID: object{"schemaVersion": 1, "payload": options[0]}})
	}
	ctx, cancel := context.WithTimeout(f.Context(), 8*time.Second)
	defer cancel()
	return f.p.handle(ctx, req)
}

func (f *fixture) call(method string, args any, options ...object) any {
	f.Helper()
	v, err := f.request(method, args, options...)
	if err != nil {
		f.Fatal(method, err)
	}
	return v
}

func setup(t *testing.T) *fixture {
	t.Helper()
	return setupVersion(t, "pi 1.12.0")
}

func setupVersion(t *testing.T, version string) *fixture {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", dir)
	t.Setenv("PI_FAKE_RPC", "1")
	t.Setenv("PI_FAKE_VERSION", version)
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Setenv(sdk.HostBindingKeyEnv, "test-only")
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{T: t, events: make(chan notification, 128), cwd: dir}
	rt, err := ResolveBinary(t.Context(), bin)
	if err != nil || rt.Path != bin {
		t.Fatalf("resolve %q: %+v, %v", version, rt, err)
	}
	f.p = NewProxy(rt, func(method string, params any) {
		if update, ok := params.(sdk.SessionNotificationParams); ok {
			f.events <- notification{method, sdk.TurnNotificationParams{SessionID: update.SessionID, Data: update.Data}}
			return
		}
		f.events <- notification{method, params.(sdk.TurnNotificationParams)}
	})
	t.Cleanup(func() {
		if err := f.p.Close(); err != nil {
			t.Error(err)
		}
	})
	init := f.call("initialize", object{"protocol": object{"name": "gian.proxy", "versions": []string{"2.2"}}}).(sdk.InitializeResult)
	if init.Capabilities[sdk.CapIntegrationMCPStreamable] != 1 || init.Capabilities[sdk.CapEventUsage] != 1 ||
		init.Capabilities[sdk.CapEventDiff] != 1 || init.Capabilities[sdk.CapSessionRename] != 1 ||
		init.Process.Scope != "session" ||
		init.Capabilities[sdk.CapSessionFork] != 1 || init.Capabilities[sdk.CapSessionReplay] != 1 {
		t.Fatal(init)
	}
	f.info = f.call("session.create", sdk.SessionCreateParams{SessionID: "s", Workspace: sdk.WorkspaceDescriptor{CWD: dir}}).(sdk.SessionResult).Session
	return f
}

func (f *fixture) turn(id string) sdk.TurnStartParams {
	return sdk.TurnStartParams{SessionID: "s", StreamID: f.info.StreamID, TurnID: id, Input: []sdk.InputItem{{Type: "text", Text: id}}}
}

func (f *fixture) next(id, method string) any {
	f.Helper()
	select {
	case e := <-f.events:
		if e.method != method || e.data.TurnID != id {
			f.Fatalf("want %s on %s, got %+v", method, id, e)
		}
		return e.data.Data
	case <-time.After(5 * time.Second):
		f.Fatal("missing " + method)
	}
	return nil
}

func TestRetryAndOrdering(t *testing.T) {
	f := setup(t)
	cat := f.call("catalog.list", object{}).(sdk.CatalogResult)
	if len(cat.ConfigOptions) != 2 || cat.SpecialCatalogs.ApprovalMode != "" || cat.ConfigOptions[0].Choices[1].Value != "other/family/model" || cat.SlashCommands[0].Name != "/skill:demo" {
		t.Fatal(cat)
	}
	args := f.turn("retry")
	file := filepath.Join(f.cwd, "example.png")
	if err := os.WriteFile(file, []byte("\x89PNG\r\n\x1a\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args.Input = append(args.Input, sdk.InputItem{Type: "localImage", Path: file})
	args.Config = sdk.ConfigMap{"model": "other/family/model", "thinking": "high"}
	f.call("turn.start", args, object{"streamingBehavior": "steer"})
	f.next("retry", "turn.started")
	for _, kind := range []string{"reasoning", "text"} {
		if data := f.next("retry", "content.delta").(sdk.ContentDeltaData); data.Kind != kind {
			t.Fatal(data)
		}
		f.next("retry", "content.completed")
		if kind == "reasoning" {
			f.next("retry", "activity.updated")
			f.next("retry", "activity.updated")
		}
	}
	for _, want := range []string{"running", "running", "succeeded", "succeeded", "succeeded", "succeeded"} {
		a := f.next("retry", "activity.updated").(sdk.ActivityUpdatedData)
		if a.ActivityID == "call" {
			data := a.Presentation.Data.(object)
			raw, _ := json.Marshal(data)
			if data["input"].(object)["command"] != "echo hello" || strings.Contains(string(raw), "secret-value") || (want == "succeeded" && (data["output"].(object)["truncated"] != true || !strings.Contains(data["output"].(object)["preview"].(string), "hello"))) {
				t.Fatal("bad tool presentation")
			}
		}
		if a.Status != want {
			t.Fatal(a)
		}
	}
	f.next("retry", "turn.completed")
	for i := range 25 {
		id := fmt.Sprint(i)
		f.call("turn.start", f.turn(id))
		for _, method := range []string{"turn.started", "content.delta", "content.completed", "turn.completed"} {
			f.next(id, method)
		}
	}
}

func TestExtensionUI(t *testing.T) {
	f := setup(t)
	for _, id := range []string{"confirm", "select", "input", "editor"} {
		f.call("turn.start", f.turn(id))
		f.next(id, "turn.started")
		req := f.next(id, "interaction.requested").(sdk.InteractionRequestedData)
		args := sdk.InteractionRespondParams{SessionID: "s", StreamID: f.info.StreamID, TurnID: id, InteractionID: req.InteractionID, ResponseID: "r", ActionID: "submit", Values: object{"value": "two"}}
		if id == "confirm" {
			args.ActionID = "confirm"
			args.Values = object{}
		}
		if id == "select" {
			args.Values["value"] = "invalid"
			if _, err := f.request("interaction.respond", args); err == nil {
				t.Fatal("invalid selection accepted")
			}
			args.Values["value"] = "two"
		}
		f.call("interaction.respond", args)
		f.next(id, "interaction.resolved")
		f.next(id, "turn.completed")
		if _, err := f.request("interaction.respond", args); err == nil {
			t.Fatal("duplicate response")
		}
	}
}

func TestQueueAndTerminal(t *testing.T) {
	f := setup(t)
	args := f.turn("abort")
	f.call("turn.start", args)
	f.next("abort", "turn.started")
	f.call("turn.steer", args)
	f.call("turn.steer", args, object{"streamingBehavior": "followUp"})
	f.call("turn.interrupt", args)
	if got := f.next("abort", "turn.completed").(sdk.TurnCompletedData); got.StopReason != "interrupted" {
		t.Fatal(got)
	}
	for _, id := range []string{"handled", "error", "exit"} {
		f.call("turn.start", f.turn(id))
		f.next(id, "turn.started")
		if id == "handled" {
			f.next(id, "turn.completed")
		} else {
			f.next(id, "turn.failed")
		}
	}
}

func TestForkAndResume(t *testing.T) {
	f := setup(t)
	for _, id := range []string{"a", "b"} {
		f.call("turn.start", f.turn(id))
		for _, method := range []string{"turn.started", "content.delta", "content.completed", "turn.completed"} {
			f.next(id, method)
		}
	}
	for _, anchor := range []sdk.ForkAnchor{{Type: "head"}, {Type: "turn", TurnID: "a", SourceTurnID: "a"}} {
		child := f.call("session.fork", sdk.SessionForkParams{SourceSessionID: "s", SourceStreamID: f.info.StreamID, SessionID: anchor.Type, Anchor: anchor}).(sdk.SessionForkResult)
		if child.Session.NativeSession.ID == f.info.NativeSession.ID {
			t.Fatal("fork mutated source")
		}
	}
	create := sdk.SessionCreateParams{SessionID: "parented", Workspace: sdk.WorkspaceDescriptor{CWD: f.cwd}}
	f.call("session.create", create, object{"parentSession": f.info.NativeSession.ID})
	f.call("session.close", sdk.SessionCloseParams{SessionID: "s", StreamID: f.info.StreamID})
	create.SessionID = "resume"
	create.NativeSession = &sdk.NativeSessionRef{ID: f.info.NativeSession.ID, History: "replay"}
	resumed := f.call("session.create", create).(sdk.SessionResult).Session
	req := sdk.SessionReplayParams{SessionID: resumed.ID, StreamID: resumed.StreamID, Limit: 2}
	first := f.call("session.replay", req).(sdk.SessionReplayResult)
	req.Cursor = first.NextCursor
	second := f.call("session.replay", req).(sdk.SessionReplayResult)
	if first.NextCursor == nil || second.NextCursor != nil || first.ReplayStreamID != second.ReplayStreamID {
		t.Fatal("invalid replay cursor")
	}
	for i, ev := range append(first.Events, second.Events...) {
		if ev.Sequence != i+1 || ev.Method != []string{"turn.started", "input.recorded", "content.completed", "turn.completed"}[i] {
			t.Fatal(ev)
		}
	}
	create.SessionID = "bad"
	create.Workspace.CWD = t.TempDir()
	if _, err := f.request("session.create", create); err == nil {
		t.Fatal("cross-workspace resume")
	}
}

func TestLazyPersistence(t *testing.T) {
	t.Setenv("PI_FAKE_LAZY", "1")
	f := setup(t)
	if f.info.NativeSession != nil {
		t.Fatal("empty session is not durable")
	}
	f.call("turn.start", f.turn("persist"))
	f.next("persist", "turn.started")
	if f.next("", "session.updated").(sdk.SessionUpdatedData).NativeSession == nil {
		t.Fatal("missing resume handle")
	}
	f.next("persist", "turn.completed")
}

func TestDialogTimeout(t *testing.T) {
	f := setup(t)
	f.call("turn.start", f.turn("expire"))
	f.next("expire", "turn.started")
	f.next("expire", "interaction.requested")
	if d := f.next("expire", "interaction.resolved").(sdk.InteractionResolvedData); d.Outcome != "expired" {
		t.Fatal(d)
	}
	f.next("expire", "turn.completed")
}

func TestSystemVersionFloor(t *testing.T) {
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_FAKE_RPC", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	for _, v := range []string{"1.9.9", "1.10.0", "1.12.0"} {
		t.Setenv("PI_FAKE_VERSION", v)
		_, err := probe(t.Context(), bin, false)
		if (err == nil) != (v == "1.10.0" || v == "1.12.0") {
			t.Fatal(v, err)
		}
	}
}

func TestForkHandshakeAndAgentEndOnly(t *testing.T) {
	for _, banner := range []string{"oh-my-pi nightly (custom build)", "0.55.2"} {
		t.Run(banner, func(t *testing.T) {
			f := setupVersion(t, banner)
			f.call("turn.start", f.turn("legacy"))
			f.next("legacy", "turn.started")
			for _, kind := range []string{"reasoning", "text"} {
				if got := f.next("legacy", "content.delta").(sdk.ContentDeltaData).Kind; got != kind {
					t.Fatal(got)
				}
				f.next("legacy", "content.completed")
			}
			if got := f.next("legacy", "turn.completed").(sdk.TurnCompletedData).StopReason; got != "completed" {
				t.Fatal(got)
			}
			if got := f.p.sessions["s"].snapshot().State; got != "idle" {
				t.Fatal(got)
			}
		})
	}
}

func TestProbeRejectsVersionOnlyExecutable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "omp")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n[ \"$1\" = --version ] || exit 1\necho 'pi 1.12.0'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := Probe(t.Context(), path); err == nil {
		t.Fatal("accepted a banner without a get_state handshake")
	}
}

func TestEndGraceAndSettlement(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		events := make(chan string, 16)
		s := &session{notify: sdk.NewNotifier(func(method string, _ any) { events <- method }, nil)}
		start := func() { s.active = &turn{cancel: func() {}} }
		emit := func(kind string) { s.event(nil, event{Type: kind}) }
		waitActive := func() {
			t.Helper()
			time.Sleep(2 * endGrace)
			synctest.Wait()
			if s.active == nil {
				t.Fatal("premature turn completion")
			}
		}
		end := event{Type: "agent_end", WillRetry: sdk.BoolPtr(false)}
		start()
		s.event(nil, end)
		waitActive() // A modern Pi can be quiet before retry or compaction.
		emit("auto_retry_start")
		emit("compaction_start")
		waitActive()
		emit("compaction_end")
		emit("agent_start")
		s.event(nil, end)
		waitActive()
		emit("agent_settled")
		if s.active != nil {
			t.Fatal("missing settlement")
		}

		start()
		s.legacyEnd = true
		emit("agent_end") // no explicit retry decision
		waitActive()
		s.event(nil, event{Type: "agent_end", WillRetry: sdk.BoolPtr(true)})
		waitActive()
		s.event(nil, end)
		emit("compaction_start")
		waitActive()
		emit("compaction_end")
		emit("auto_retry_start")
		waitActive()
		emit("agent_start")
		s.event(nil, end)
		emit("agent_settled")
		start()
		s.event(nil, end)
		waitActive() // The first real settlement disabled inference for this runtime.
		emit("agent_settled")
		count := 0
		for len(events) > 0 {
			if <-events == "turn.completed" {
				count++
			}
		}
		if count != 3 {
			t.Fatalf("got %d completions", count)
		}
	})
}

func TestKilledPiThinkingLevelReturnsStale(t *testing.T) {
	f := setup(t)
	r := f.p.sessions["s"].client
	if err := r.process.Stop(time.Second); err != nil {
		t.Fatal(err)
	}
	args := f.turn("after-exit")
	args.Config = sdk.ConfigMap{"thinking": "high"}
	for method, params := range map[string]any{
		"catalog.resolve": sdk.CatalogResolveParams{SessionID: "s", StreamID: f.info.StreamID, TurnConfig: args.Config},
		"turn.start":      args,
	} {
		_, err := f.request(method, params)
		if domain, ok := err.(*sdk.DomainError); !ok || domain.Code != sdk.DomainSessionStale {
			t.Fatalf("%s: %v", method, err)
		}
	}
}
