package minimax

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func fakeCatalog(id, model string) object {
	options := []object{}
	add := func(id, current string, values ...string) {
		choices := []object{}
		for _, v := range values {
			choices = append(choices, object{"value": v, "name": v})
		}
		options = append(options, object{"id": id, "type": "select", "name": id, "currentValue": current, "options": choices})
	}
	add("model", model, "base", "pro")
	if model == "pro" {
		add("thinkingEffort", "low", "low", "high")
		add("contextWindow", "100", "100", "200")
	}
	add("permissionMode", "default", "default", "auto", "bypassPermissions")
	return object{"sessionId": id, "configOptions": options, "modes": object{"currentModeId": "default", "availableModes": []object{{"id": "default", "name": "Default"}, {"id": "plan", "name": "Plan"}}}}
}

// This subprocess speaks only ACP. Fail the test by closing the pipe if
// the proxy sends a different method, option, credential or workspace.
func TestMCodeProcess(t *testing.T) {
	if os.Getenv("FAKE_MCODE") != "1" {
		return
	}
	defer os.Exit(0)
	must := func(v bool) {
		if !v {
			os.Exit(2)
		}
	}
	must(os.Args[len(os.Args)-1] == "acp" && os.Getenv(sdk.HostBindingKeyEnv) == "" && os.Getenv("MINIMAX_DATA_DIR") == os.Getenv("HOME"))
	enc, dec := json.NewEncoder(os.Stdout), json.NewDecoder(os.Stdin)
	send := func(o object) { o["jsonrpc"] = "2.0"; must(enc.Encode(o) == nil) }
	var prompt any
	const sid = "native"
	model := "base"
	current := map[string]string{}
	update := func(data object) {
		send(object{"method": "session/update", "params": object{"sessionId": sid, "update": data}})
	}
	permission := func(command string) {
		send(object{"id": "permit", "method": "session/request_permission", "params": object{
			"sessionId": sid, "toolCall": object{"title": "Run command", "toolCallId": "cmd", "rawInput": object{"command": command}},
			"options": []object{{"optionId": "allow-once", "name": "Once", "kind": "allow_once"}, {"optionId": "deny", "name": "Deny", "kind": "reject_once"}},
		}})
	}
	form := func(typ string) {
		send(object{"id": "form", "method": "elicitation/create", "params": object{
			"sessionId": sid, "mode": "form", "message": "Your choice", "requestedSchema": object{"type": "object", "required": []string{"target"},
				"properties": object{"target": object{"type": typ, "title": "Target", "oneOf": []object{{"const": "dev", "title": "Development"}}}}}}})
	}
	for {
		var f object
		if dec.Decode(&f) != nil {
			return
		}
		id := f["id"]
		params, _ := f["params"].(map[string]any)
		reply := func(v any) { send(object{"id": id, "result": v}) }
		reject := func(code int) {
			send(object{"id": id, "error": object{"code": code, "message": "private-diagnostic", "data": object{"value": "private-diagnostic"}}})
		}
		switch f["method"] {
		case "initialize":
			caps := params["clientCapabilities"].(object)
			must(params["protocolVersion"] == float64(1) && caps["auth"].(object)["terminal"] == true && caps["elicitation"].(object)["form"] != nil)
			methods := []object{}
			for _, m := range []string{"login", "login-global", "api-key", "api-key-global"} {
				methods = append(methods, object{"id": "minimax-code-" + m})
			}
			reply(object{"protocolVersion": 1, "agentInfo": object{"name": "minimax-code", "version": runtimeVersion},
				"authMethods": methods, "agentCapabilities": object{"mcpCapabilities": object{"http": os.Getenv("NO_HTTP") == ""}, "loadSession": true, "sessionCapabilities": object{"list": object{}, "resume": object{}}},
				"_meta": object{"minimax-code/extensions": object{"methods": []string{steerMethod, btwMethod}}}})
		case "authenticate":
			must(len(params) == 1 && params["methodId"] == os.Getenv("EXPECT_METHOD"))
			reply(object{})
		case "session/list":
			if os.Getenv("NO_AUTH") != "" {
				reject(-32000)
				continue
			}
			reply(object{"sessions": []object{{"sessionId": sid, "cwd": os.Getenv("HOME"), "title": "Test"}}, "nextCursor": "page-2"})
		case "session/new", "session/resume", "session/load":
			must(filepath.IsAbs(params["cwd"].(string)))
			servers := params["mcpServers"].([]any)
			if os.Getenv("NO_AUTH") != "" {
				reject(-32000)
				continue
			}
			if os.Getenv("EXPECT_MCP") != "" {
				must(len(servers) == 1 && params["cwd"] == os.Getenv("HOME"))
				server := servers[0].(object)
				must(server["name"] == "gian" && server["type"] == "http" && server["url"] == "http://127.0.0.1:1/mcp")
				h := server["headers"].([]any)
				must(len(h) == 2 && h[0].(object)["name"] == "Authorization" && h[0].(object)["value"] == "Bearer fixture" && h[1].(object)["name"] == "X-Session" && h[1].(object)["value"] == "scope")
			} else {
				must(len(servers) == 0)
			}
			if f["method"] != "session/new" {
				must(params["sessionId"] == sid)
				if os.Getenv("MISSING") != "" {
					reject(-32002)
					continue
				}
				if os.Getenv("LOAD_ONLY") != "" && f["method"] == "session/resume" {
					reject(-32601)
					continue
				}
			}
			reply(fakeCatalog(sid, model))
		case "session/set_model":
			must(params["modelId"] == "pro" && os.Getenv("OLD_MODEL") != "")
			model = "pro"
			reply(fakeCatalog(sid, model))
		case "session/set_config_option":
			key, v := params["configId"].(string), params["value"].(string)
			if key == "model" {
				if os.Getenv("OLD_MODEL") != "" {
					reject(-32601)
					continue
				}
				model = v
				reply(fakeCatalog(sid, model))
			} else {
				current[key] = v
				reply(object{})
			}
		case "session/set_mode":
			current["mode"] = params["modeId"].(string)
			reply(object{})
		case "session/prompt":
			must(params["sessionId"] == sid)
			prompt = id
			input := params["prompt"].([]any)[0].(object)["text"]
			switch input {
			case "tool-first":
				update(object{"sessionUpdate": "tool_call", "toolCallId": "early", "title": "Read", "status": "completed"})
				reply(object{"stopReason": "end_turn"})
			case "long-command":
				permission("echo " + strings.Repeat("x", 4096) + " --password hidden")
			case "approval":
				permission("pwd")
			case "question":
				form("string")
			case "fallback":
				form("integer")
			case "hold":
				update(object{"sessionUpdate": "agent_message_chunk", "content": object{"type": "text", "text": "working"}})
			case "auth-failure":
				reject(-32000)
			default:
				if input == "configured" {
					must(model == "pro" && current["mode"] == "plan" && current["permissionMode"] == "auto" && current["thinkingEffort"] == "high" && current["contextWindow"] == "200")
				}
				for _, kind := range []string{"agent_thought_chunk", "agent_message_chunk"} {
					update(object{"sessionUpdate": kind, "content": object{"type": "text", "text": kind}})
				}
				update(object{"sessionUpdate": "tool_call", "toolCallId": "cmd", "title": "Bash", "rawInput": object{"command": "echo hello", "token": "secret-value"}})
				update(object{"sessionUpdate": "tool_call_update", "toolCallId": "cmd", "status": "completed", "content": []any{object{"text": "hello", "password": "secret-value"}}})
				update(object{"sessionUpdate": "usage_update", "used": 4, "size": 100})
				reply(object{"stopReason": "end_turn"})
			}
		case nil:
			if id == "form" && f["error"] != nil {
				permission("pwd")
				continue
			}
			res := f["result"].(object)
			if id == "permit" {
				outcome := res["outcome"].(object)
				if outcome["outcome"] == "cancelled" {
					continue
				}
				must(outcome["outcome"] == "selected" && outcome["optionId"] == "allow-once")
			} else {
				must(id == "form" && res["action"] == "accept" && res["content"].(object)["target"] == "dev")
			}
			send(object{"id": prompt, "result": object{"stopReason": "end_turn"}})
		case steerMethod:
			must(params["sessionId"] == sid && params["text"] == "next" && params["clientRequestId"] != "")
			reply(object{"mode": "steered", "turnId": "acp-turn"})
		case btwMethod:
			must(current["permissionMode"] == "default")
			must(params["sessionId"] == sid && params["question"] == "why")
			reply(object{"answer": "because"})
		case "session/cancel":
			must(id == nil && params["sessionId"] == sid)
			send(object{"id": prompt, "result": object{"stopReason": "cancelled"}})
		case "session/close":
			reply(object{})
		default:
			reject(-32601)
		}
	}
}

type event struct {
	method string
	params sdk.TurnNotificationParams
}
type harness struct {
	*testing.T
	p      *Proxy
	events chan event
	stream string
	seq    int
}

func fake(t *testing.T) string {
	dir := t.TempDir()
	for _, k := range []string{"HOME", sdk.AgentHomeEnv} {
		t.Setenv(k, dir)
	}
	for _, k := range []string{"MCODE_REGION", "MCODE_PROVIDER_API_KEY", "GIAN_AGENT_CUSTOM_ARGS"} {
		t.Setenv(k, "")
	}
	t.Setenv("FAKE_MCODE", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	t.Setenv(sdk.HostBindingKeyEnv, "must-not-reach-the-cli")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "mcode")
	if err := os.WriteFile(bin, []byte(fmt.Sprintf("#!/bin/sh\nexec '%s' -test.run=^TestMCodeProcess$ -- \"$@\"\n", strings.ReplaceAll(exe, "'", "'\\''"))), 0700); err != nil {
		t.Fatal(err)
	}
	return bin
}
func setup(t *testing.T, bin string) *harness {
	h := &harness{T: t, events: make(chan event, 512)}
	h.p = NewProxy(bin, func(method string, v any) {
		if data, ok := v.(sdk.TurnNotificationParams); ok {
			h.events <- event{method, data}
		}
	})
	t.Cleanup(func() { h.p.Close() })
	res := h.call("initialize", object{"protocol": object{"name": "gian.proxy", "versions": []string{"2.3", "2.2"}}}).(sdk.InitializeResult)
	if res.Process.Scope != "session" || res.Plugin.ID != PluginID || res.Capabilities[sdk.CapTurnSteer] != 1 || (res.Capabilities[sdk.CapIntegrationMCPStreamable] == 1) != (os.Getenv("NO_HTTP") == "") {
		t.Fatal(res)
	}
	return h
}
func (h *harness) request(method string, in any) (any, error) {
	h.Helper()
	params, err := json.Marshal(in)
	if err != nil {
		h.Fatal(err)
	}
	var out any
	h.p.Dispatch(h.Context(), sdk.WireRequest{Method: method, Params: params}, func(v any, e error) { out, err = v, e })
	return out, err
}
func (h *harness) call(method string, in any) any {
	h.Helper()
	v, err := h.request(method, in)
	if err != nil {
		h.Fatalf("%s: %v", method, err)
	}
	return v
}
func createParams(native string, mcp bool) sdk.SessionCreateParams {
	in := sdk.SessionCreateParams{SessionID: "s", Workspace: sdk.WorkspaceDescriptor{CWD: os.Getenv("HOME")}}
	if native != "" {
		in.NativeSession = &sdk.NativeSessionRef{ID: native, History: "none"}
	}
	if mcp {
		in.HostServices = []sdk.HostServiceDescriptor{{ID: "gian", Protocol: "mcp", Transport: sdk.HostServiceTransport{Type: "streamable-http", URL: "http://127.0.0.1:1/mcp", Headers: map[string]string{"X-Session": "scope", "Authorization": "Bearer fixture"}}}}
	}
	return in
}
func (h *harness) create(native string, mcp bool) sdk.Session {
	h.Helper()
	s := h.call("session.create", createParams(native, mcp)).(sdk.SessionResult).Session
	if s.NativeSession.ID != "native" || s.State != "idle" {
		h.Fatal(s)
	}
	h.stream = s.StreamID
	return s
}
func (h *harness) next(method string) event {
	h.Helper()
	select {
	case e := <-h.events:
		if e.method != method || e.params.SessionID != "s" || e.params.StreamID != h.stream || e.params.Sequence <= h.seq {
			h.Fatalf("expected %s after %d; got %+v", method, h.seq, e)
		}
		h.seq = e.params.Sequence
		return e
	case <-time.After(4 * time.Second):
		h.Fatalf("missing %s", method)
	}
	return event{}
}
func (h *harness) start(text string, cfg sdk.ConfigMap) {
	h.Helper()
	h.call("turn.start", sdk.TurnStartParams{SessionID: "s", StreamID: h.stream, TurnID: "t", Config: cfg, Input: []sdk.InputItem{{Type: "text", Text: text}}})
	h.next("turn.started")
}

func TestImmediateToolCannotOvertakeStart(t *testing.T) {
	h := setup(t, fake(t))
	h.create("", false)
	for i := range 50 {
		id := fmt.Sprintf("tool-%d", i)
		h.call("turn.start", sdk.TurnStartParams{SessionID: "s", StreamID: h.stream, TurnID: id, Input: []sdk.InputItem{{Type: "text", Text: "tool-first"}}})
		for _, method := range []string{"turn.started", "activity.updated", "turn.completed"} {
			if h.next(method).params.TurnID != id {
				t.Fatal("cross-turn event")
			}
		}
	}
}

func TestCatalogBeforeSession(t *testing.T) {
	h := setup(t, fake(t))
	base := h.call("catalog.list", object{}).(sdk.CatalogResult)
	result := h.call("catalog.resolve", sdk.CatalogResolveParams{CatalogRevision: base.CatalogRevision, TurnConfig: sdk.ConfigMap{"model": "pro", "thinkingEffort": "high"}}).(sdk.CatalogResolveResult)
	if result.CatalogRevision == base.CatalogRevision || result.ResolvedDefaults.TurnConfig["thinkingEffort"] != "high" || result.SpecialCatalogs.Thinking != "thinkingEffort" {
		t.Fatal("model-dependent choices were not resolved")
	}
}

func TestLifecycle(t *testing.T) {
	for _, tc := range []struct{ name, native, flag string }{{"new", "", ""}, {"resume", "native", ""}, {"load", "native", "LOAD_ONLY"}, {"set-model", "", "OLD_MODEL"}} {
		t.Run(tc.name, func(t *testing.T) {
			bin := fake(t)
			t.Setenv("EXPECT_MCP", "yes")
			if tc.flag != "" {
				t.Setenv(tc.flag, "1")
			}
			h := setup(t, bin)
			h.create(tc.native, true)
			cat := h.call("catalog.list", object{}).(sdk.CatalogResult)
			if cat.SpecialCatalogs.ApprovalMode != "permissionMode" || cat.SpecialCatalogs.Model != "model" {
				t.Fatal(cat)
			}
			h.start("configured", sdk.ConfigMap{"model": "pro", "thinkingEffort": "high", "contextWindow": "200", "mode": "plan", "permissionMode": "auto"})
			for _, kind := range []string{"reasoning", "text"} {
				delta := h.next("content.delta").params.Data.(sdk.ContentDeltaData)
				done := h.next("content.completed").params.Data.(sdk.ContentCompletedData)
				format := map[string]string{"text": "markdown", "reasoning": ""}[kind]
				if delta.Kind != kind || done.Kind != kind || delta.Format != format || done.Format != format ||
					delta.ContentID != done.ContentID || delta.Delta != done.Content {
					t.Fatal("invalid content framing for " + kind)
				}
			}
			for _, status := range []string{"running", "succeeded"} {
				activity := h.next("activity.updated").params.Data.(sdk.ActivityUpdatedData)
				data := activity.Presentation.Data.(object)
				raw, _ := json.Marshal(data)
				if data["input"].(object)["command"] != "echo hello" || strings.Contains(string(raw), "secret-value") || (status == "succeeded" && data["output"].([]any)[0].(object)["text"] != "hello") {
					t.Fatalf("bad tool presentation: %s", raw)
				}
				if activity.Status != status {
					t.Fatal(status)
				}
			}
			h.next("usage.updated")
			h.next("turn.completed")
			if h.call("session.get", sdk.SessionGetParams{SessionID: "s"}).(sdk.SessionResult).Session.State != "idle" {
				t.Fatal("not idle")
			}
			h.start("/btw why", nil)
			if h.next("content.delta").params.Data.(sdk.ContentDeltaData).Delta != "because" {
				t.Fatal("wrong side answer")
			}
			h.next("content.completed")
			h.next("turn.completed")
			h.call("session.close", sdk.SessionCloseParams{SessionID: "s", StreamID: h.stream})
		})
	}
}
func TestApprovalAndElicitation(t *testing.T) {
	for _, kind := range []string{"approval", "long-command", "question", "fallback"} {
		t.Run(kind, func(t *testing.T) {
			h := setup(t, fake(t))
			h.create("", false)
			h.start(kind, nil)
			req := h.next("interaction.requested").params.Data.(sdk.InteractionRequestedData)
			if kind == "long-command" {
				want := "echo " + strings.Repeat("x", 4096) + " --password [REDACTED]"
				if req.Context["command"] != want {
					t.Fatal("expected the full redacted command for Host truncation")
				}
			}
			in := sdk.InteractionRespondParams{SessionID: "s", StreamID: h.stream, TurnID: "t", ResponseID: "r", InteractionID: req.InteractionID, ActionID: "not-offered"}
			if _, err := h.request("interaction.respond", in); err == nil {
				t.Fatal("accepted unadvertised action")
			}
			in.ActionID = "allow-once"
			if kind == "question" {
				in.ActionID = "accept"
				if _, err := h.request("interaction.respond", in); err == nil {
					t.Fatal("missing required answer")
				}
				in.Values = object{"target": "dev"}
			} else if req.Context["permissionOptionKinds"].(object)["allow-once"] != "allow_once" {
				t.Fatal("missing permission scope")
			}
			h.call("interaction.respond", in)
			h.next("interaction.resolved")
			h.next("turn.completed")
		})
	}
}
func TestSteerCancelAndStaleStream(t *testing.T) {
	h := setup(t, fake(t))
	h.create("", false)
	h.start("hold", nil)
	h.next("content.delta")
	in := sdk.TurnSteerParams{SessionID: "s", StreamID: h.stream, TurnID: "t", Input: []sdk.InputItem{{Type: "text", Text: "next"}}}
	h.call("turn.steer", in)
	in.StreamID = "wrong"
	if _, err := h.request("turn.interrupt", in); err == nil {
		t.Fatal("cancelled stale stream")
	}
	in.StreamID = h.stream
	h.call("turn.interrupt", in)
	h.next("content.completed")
	if h.next("turn.completed").params.Data.(sdk.TurnCompletedData).StopReason != "interrupted" {
		t.Fatal("wrong terminal")
	}
	h.start("approval", nil)
	h.next("interaction.requested")
	h.call("turn.interrupt", in)
	h.next("interaction.resolved")
	h.next("turn.completed")
}
func TestRestartBeforeFirstPrompt(t *testing.T) {
	bin := fake(t)
	first := setup(t, bin)
	native := first.create("", false).NativeSession.ID
	first.p.Close()
	t.Setenv("MISSING", "yes")
	second := setup(t, bin)
	_, err := second.request("session.create", createParams(native, false))
	if e, ok := err.(*sdk.DomainError); !ok || e.Code != sdk.DomainNativeSessionNotFound {
		t.Fatalf("unsafe replacement: %v", err)
	}
	// The Host retries only after checking its durable history.
	second.create("", false)
	second.start("auth-failure", nil)
	failure := second.next("turn.failed").params.Data.(sdk.TurnFailedData).Error
	if failure.DomainCode != sdk.DomainRuntimeAuthRequired || strings.Contains(failure.Message, "private-diagnostic") {
		t.Fatal("unsafe error")
	}
}
func TestAuthAndDiscovery(t *testing.T) {
	for _, id := range []string{"login", "login-global", "api-key", "api-key-global"} {
		t.Run(id, func(t *testing.T) {
			bin := fake(t)
			t.Setenv("MCODE_REGION", "cn")
			if strings.HasSuffix(id, "global") {
				t.Setenv("MCODE_REGION", "global")
			}
			if strings.HasPrefix(id, "api-key") {
				t.Setenv("MCODE_PROVIDER_API_KEY", "offline-fixture")
			}
			t.Setenv("EXPECT_METHOD", "minimax-code-"+id)
			h := setup(t, bin)
			page := h.call("session.native.list", object{}).(sdk.SessionNativeListResult)
			if len(page.Sessions) != 1 || *page.NextCursor != "page-2" {
				t.Fatal(page)
			}
		})
	}
	bin := fake(t)
	t.Setenv("NO_AUTH", "1")
	t.Setenv("MCODE_BIN", bin)
	found, err := Discover(t.Context(), os.Getenv)
	if err != nil || !slices.ContainsFunc(found.Candidates, func(c sdk.RuntimeCandidate) bool { return c.Path == bin }) {
		t.Fatal(found, err)
	}
	probe, err := Probe(t.Context(), bin, os.Getenv)
	if err != nil || probe.ReadinessIssue == nil || probe.ReadinessIssue.Code != "RUNTIME_AUTH_REQUIRED" {
		t.Fatal(probe, err)
	}
	h := setup(t, bin)
	_, err = h.request("session.create", createParams("", false))
	if err == nil || !strings.Contains(err.Error(), "mcode login") || strings.Contains(err.Error(), "private-diagnostic") {
		t.Fatal("unsafe auth error")
	}
}
func TestInvalidServices(t *testing.T) {
	bin := fake(t)
	t.Setenv("NO_HTTP", "1")
	h := setup(t, bin)
	in := createParams("", true)
	if _, err := h.request("session.create", in); err == nil {
		t.Fatal("missing HTTP support")
	}
	svc := in.HostServices[0]
	if _, err := mcpServers([]sdk.HostServiceDescriptor{svc, svc}); err == nil {
		t.Fatal("duplicate")
	}
	for _, bad := range []string{"stdio://local", "http://user@host:1", "/mcp"} {
		svc.Transport.URL = bad
		if _, err := mcpServers([]sdk.HostServiceDescriptor{svc}); err == nil {
			t.Fatal("bad URL")
		}
	}
	svc = in.HostServices[0]
	svc.Transport.Headers["X-Session"] = "one\ntwo"
	if _, err := mcpServers([]sdk.HostServiceDescriptor{svc}); err == nil {
		t.Fatal("bad header")
	}
}
func TestManagedInstallPlan(t *testing.T) {
	in := sdk.RuntimeInstallPlanParams{InstallerVersion: 1, RuntimeID: RuntimeID, Version: runtimeVersion, ArtifactSHA256: strings.Repeat("a", 64), Platform: "darwin-arm64", Distribution: sdk.RuntimeDistribution{Kind: "managed", Format: "tar.gz", EntryRelativePath: "bin/mcode"}}
	if _, err := PlanInstall(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	in.Distribution.EntryRelativePath = "wrong"
	if _, err := PlanInstall(context.Background(), in); err == nil {
		t.Fatal("unexpected install plan")
	}
}

func TestRuntimeErrorSafeCauses(t *testing.T) {
	const private = "Bearer private-token-value"
	for _, tc := range []struct {
		err  error
		want string
	}{
		{&acp.RPCError{Code: 401, Message: private}, "authentication failed"},
		{&acp.RPCError{Code: -32603, Message: private, Data: json.RawMessage(`{"statusCode":429,"apiKey":"private-token-value"}`)}, "rate limit"},
		{&acp.RPCError{Code: -32603, Message: "HTTP 500 " + private}, "server error"},
		{fmt.Errorf("disconnected: %s", private), "lost its connection"},
		{sdk.ErrRuntimeUnavailable(private, true), "connection closed"},
		{fmt.Errorf("unexpected %s", private), "ACP request failed"},
	} {
		got := runtimeError(tc.err)
		if !strings.Contains(got.Message, tc.want) || strings.Contains(fmt.Sprint(got), "private-token-value") {
			t.Errorf("expected safe %s diagnostic, got %v", tc.want, got)
		}
	}
}

func TestTerminatedUpstreamIsSafeDisconnect(t *testing.T) {
	got := runtimeError(&acp.RPCError{Code: -32603, Message: "Upstream error: terminated (Bearer private-value)", Data: json.RawMessage(`{"token":"private-value"}`)})
	if got.Message != "MiniMax Code lost its connection. Try again." || !got.Retryable || strings.Contains(fmt.Sprint(got), "private-value") {
		t.Fatalf("unexpected disconnect: %+v", got)
	}
}

func TestRunCodePreviewRedactsNestedCredentials(t *testing.T) {
	raw := json.RawMessage(`{"run_code":"cli --password private-one","steps":[{"script":"tool --password 'private two'"},"tool --token=private-three",{"value":"SECRET=private-four run"}],"safe":"echo ok"}`)
	preview, err := json.Marshal(sdk.ToolPreview(raw))
	if err != nil || strings.Contains(string(preview), "private") || strings.Count(string(preview), sdk.RedactedPlaceholder) != 4 || !strings.Contains(string(preview), "echo ok") {
		t.Fatalf("unsafe preview: %s (%v)", preview, err)
	}
}
