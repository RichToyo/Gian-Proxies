// The fake runtime speaks only the inner wire formats needed by conformance.
// It never imports the proxies, opens a socket or contacts a provider.
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"syscall"
)

type obj = map[string]any

var out = json.NewEncoder(os.Stdout)

func send(v obj) {
	if err := out.Encode(v); err != nil {
		panic(err)
	}
}

func reply(id any, result obj) {
	if id != nil {
		send(obj{"jsonrpc": "2.0", "id": id, "result": result})
	}
}

func notify(method string, params obj) {
	send(obj{"jsonrpc": "2.0", "method": method, "params": params})
}

func main() {
	dir, kind := os.Args[1], os.Args[2]
	if slices.Contains(os.Args[3:], "--help") {
		fmt.Println("Usage: fake runtime")
		return
	}
	if slices.Contains(os.Args, "models") {
		fmt.Println(`{"status":"SUCCESS","command":{"name":"models","data":{"models":[{"id":"gemini-3-pro-low","label":"Gemini 3 Pro (Low)"}]}}}`)
		return
	}
	if slices.Contains(os.Args[3:], "--version") {
		fmt.Println(map[string]string{"agy": "1.5.29", "codex": "codex-cli 0.178.0", "claude": "2.1.100 (Claude Code)", "grok": "grok 1.0.122", "kimi": "kimi, version 2.10.1", "pi": "1.12.0", "mcode": "0.9.4", "zcode": "zcode 0.18.4"}[kind])
		return
	}
	// Reap the grandchild ourselves even under a non-reaping container init.
	// Only the proxy can terminate it by signalling the runtime group.
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	child := exec.Command("/bin/sleep", "60")
	if err := child.Start(); err != nil {
		panic(err)
	}
	defer child.Wait()
	pid := os.Getpid()
	line := fmt.Sprintf("%d %d %d", pid, child.Process.Pid, syscall.Getpgrp())
	if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("tree-%d", pid)), []byte(line), 0600); err != nil {
		panic(err)
	}

	in := json.NewDecoder(os.Stdin)
	prompts := map[string]any{}
	seq := 0
	for {
		var frame obj
		if err := in.Decode(&frame); err != nil {
			return
		}
		seq++
		native := fmt.Sprintf("native-%d-%d", pid, seq)
		id := frame["id"]
		method, _ := frame["method"].(string)
		p, _ := frame["params"].(obj)
		sid, _ := p["sessionId"].(string)
		switch kind {
		case "pi":
			pi(frame, dir, pid)
		case "claude":
			claude(frame)
		case "dsh":
			bridge(method, id, p, native)
		case "zcode":
			zcode(method, id, p, native)
		case "codex":
			codex(method, id, p, native)
		case "agy", "grok", "kimi", "mcode":
			switch method {
			case "initialize":
				info := obj{"name": "kimi-acp", "version": "2.10.1"}
				if kind == "agy" {
					info = obj{"name": "Antigravity ACP Server", "version": "1.5.29"}
				} else if kind == "mcode" {
					if os.Args[3] != "acp" || p["clientCapabilities"].(obj)["auth"].(obj)["terminal"] != true {
						panic("invalid MiniMax ACP handshake")
					}
					info = obj{"name": "minimax-code", "version": "0.9.4"}
				} else if kind == "grok" {
					info = obj{"name": "grok", "version": "1.0.122"}
				}
				reply(id, obj{"protocolVersion": 1, "agentInfo": info, "agentCapabilities": obj{
					"loadSession": true, "mcpCapabilities": obj{"http": true}, "sessionCapabilities": obj{"resume": obj{}, "close": obj{}, "list": obj{}},
				}})
			case "session/new":
				res := obj{"sessionId": native}
				if kind == "agy" {
					res["configOptions"] = []obj{
						{"id": "model", "name": "Model", "category": "model", "type": "select", "currentValue": "gemini-3-pro-low", "options": []obj{{"value": "gemini-3-pro-low", "name": "Gemini 3 Pro (Low)"}}},
						{"id": "mode", "name": "Mode", "category": "mode", "type": "select", "currentValue": "default", "options": []obj{{"value": "default", "name": "Default"}, {"value": "auto", "name": "Auto"}, {"value": "plan", "name": "Plan"}, {"value": "accept-edits", "name": "Accept edits"}}},
					}
				}
				reply(id, res)
			case "session/prompt":
				if p["prompt"].([]any)[0].(obj)["text"] == "/mcp" {
					notify("session/update", obj{"sessionId": sid, "update": obj{"sessionUpdate": "agent_message_chunk", "content": obj{"type": "text", "text": "- gian (http): connected, 3 tools"}}})
					reply(id, obj{"stopReason": "end_turn"})
					continue
				}
				prompts[sid] = id
				notify("session/update", obj{"sessionId": sid, "update": obj{"sessionUpdate": "agent_message_chunk", "content": obj{"type": "text", "text": "streaming"}}})
			case "session/cancel":
				reply(prompts[sid], obj{"stopReason": "cancelled"})
				delete(prompts, sid)
			default:
				reply(id, obj{})
			}
		}
	}
}

func pi(frame obj, dir string, pid int) {
	if !slices.Equal(os.Args[3:], []string{"--mode", "rpc"}) || frame["jsonrpc"] != nil {
		panic("expected raw Pi RPC")
	}
	id := frame["id"].(string)
	kind := frame["type"].(string)
	data := obj{}
	switch kind {
	case "get_state":
		data = obj{"sessionFile": filepath.Join(dir, fmt.Sprintf("%d.jsonl", pid)), "sessionId": fmt.Sprint(pid)}
	case "new_session", "get_available_models", "get_commands", "get_available_thinking_levels", "clear_queue":
	case "prompt":
		send(obj{"type": "agent_start"})
		send(obj{"type": "message_update", "assistantMessageEvent": obj{"type": "text_delta", "delta": "streaming"}})
		data = obj{"disposition": "started"}
	case "abort":
		send(obj{"type": "agent_end"})
		send(obj{"type": "agent_settled", "aborted": true})
	default:
		panic("unexpected Pi command " + kind)
	}
	send(obj{"type": "response", "id": id, "command": kind, "success": true, "data": data})
}

func claude(f obj) {
	switch f["type"] {
	case "control_request":
		req := f["request"].(obj)
		res := obj{"ok": true}
		if req["subtype"] == "initialize" {
			res = obj{"models": []obj{{"value": "default", "displayName": "Claude Sonnet 4.6"}}}
		}
		send(obj{"type": "control_response", "response": obj{"subtype": "success", "request_id": f["request_id"], "response": res}})
		if req["subtype"] == "interrupt" {
			send(obj{"type": "result", "subtype": "success", "result": ""})
		}
	case "user":
		send(obj{"type": "system", "subtype": "init", "model": "claude-sonnet-4-6"})
		send(obj{"type": "user", "isReplay": true, "uuid": f["uuid"], "message": f["message"]})
		send(obj{"type": "stream_event", "event": obj{"type": "message_start", "message": obj{"id": "msg"}}})
		send(obj{"type": "stream_event", "event": obj{"type": "content_block_delta", "index": 0, "delta": obj{"type": "text_delta", "text": "streaming"}}})
	}
}

func codex(method string, id any, p obj, native string) {
	switch method {
	case "initialize":
		reply(id, obj{"serverInfo": obj{"name": "codex-app-server", "version": "0.178.0"}})
	case "thread/start":
		reply(id, obj{"thread": obj{"id": native}, "sandbox": obj{"type": "workspaceWrite"}, "approvalPolicy": "on-request", "approvalsReviewer": "user"})
	case "turn/start":
		reply(id, obj{"turn": obj{"id": native, "status": "inProgress"}})
		notify("item/agentMessage/delta", obj{"threadId": p["threadId"], "turnId": native, "itemId": "msg", "delta": "streaming"})
	case "turn/interrupt":
		reply(id, obj{})
		notify("turn/completed", obj{"threadId": p["threadId"], "turn": obj{"id": p["turnId"], "status": "interrupted", "stopReason": "interrupted"}})
	default:
		reply(id, obj{})
	}
}

func bridge(method string, id any, p obj, native string) {
	sid := p["sessionId"]
	event := func(kind string, seq int, data obj) {
		notify("session.event", obj{"sessionId": sid, "nativeSeq": seq, "type": kind, "data": data})
	}
	switch method {
	case "initialize":
		reply(id, obj{
			"protocol":     obj{"name": "gian.dsh.bridge", "version": "1.0"},
			"plugin":       obj{"id": "ai.deepseek.harness", "bundle": "@gian/dsh-bridge", "version": "0.1.7"},
			"runtime":      obj{"id": "deepseek-harness", "package": "@deepseek-ai/dsh", "version": "0.2.2-rc.5", "sessionFormatVersion": 4},
			"capabilities": obj{"session.events.read": 1, "session.fork": 1, "session.native.list": 1, "turn.interrupt": 1, "turn.steer": 1, "interaction": 1, "input.attachments": 1, "input.skill": 1, "integration.mcp.streamableHttp": 1, "account.quota.read": 1}})
	case "catalog.list", "catalog.resolve":
		reply(id, obj{
			"catalogRevision": "fake",
			"input":           []string{"text"},
			"providers":       []obj{{"id": "deepseek-official", "label": "DeepSeek"}},
			"models": []obj{{
				"id": "deepseek-flash", "provider": "deepseek-official", "label": "Flash",
				"reasoning": obj{"defaultEffort": "medium", "efforts": []obj{{"id": "medium", "label": "Medium"}}},
			}},
			"defaultSelection":        obj{"provider": "deepseek-official", "model": "deepseek-flash"},
			"permissionPresets":       []obj{{"id": "workspace-write", "label": "Workspace Write", "approvalPolicy": "ask"}},
			"defaultPermissionPreset": "workspace-write",
			"agentPresets":            []string{"standard"},
			"defaultAgentPreset":      "standard",
		})
	case "session.create":
		ws := p["workspace"].(obj)
		reply(id, obj{"session": obj{"sessionId": sid, "nativeId": native, "cwd": ws["cwd"], "roots": ws["roots"]}})
	case "turn.start":
		reply(id, obj{"accepted": true})
		event("turn/start", 0, obj{"turn": 0})
		event("step/start", 1, obj{"turn": 0, "step": 0})
		event("assistant/chunk", 2, obj{"turn": 0, "step": 0, "liveAttemptId": "a", "liveChunkIndex": 0, "chunk": obj{"type": "text-delta", "text": "streaming"}})
	case "turn.interrupt":
		reply(id, obj{"accepted": true})
		event("turn/end", 3, obj{"turn": 0, "reason": obj{"kind": "aborted", "reason": obj{"kind": "user"}}})
	default:
		reply(id, obj{"ok": true})
	}
}

func zcode(method string, id any, p obj, native string) {
	sid := p["sessionId"]
	ref := obj{"providerId": "bigmodel", "modelId": "GLM-5.3-Flash"}
	models := []obj{{"ref": ref, "label": "GLM-5.3-Flash", "providerLabel": "BigModel"}}
	switch method {
	case "gian/modelCatalog":
		reply(id, obj{"schemaVersion": 1, "models": models, "selection": ref})
	case "workspace/readPresentation":
		reply(id, obj{"workspace": p["workspace"], "mode": "build"})
	case "session/read", "session/resume":
		reply(id, obj{"session": obj{"sessionId": sid, "status": "idle", "mode": "build"}, "settings": obj{"mode": obj{"current": "build"}, "model": obj{"current": ref, "available": models}}})
	case "v4/command":
		ack := obj{"status": "accepted"}
		if p["type"] == "createSession" {
			ack["result"] = obj{"sessionId": native}
		}
		reply(id, obj{"ack": ack})
		if p["type"] == "sendText" {
			notify("computer-use/operation-event", obj{"eventId": "start", "sessionId": sid, "kind": "turn-started", "turnId": "turn"})
			notify("session/event", obj{"sessionId": sid, "seq": 2, "eventId": "delta", "turnId": "turn", "payload": obj{"kind": "text_delta", "assistantMessageId": "msg", "delta": "streaming"}})
		}
		if p["type"] == "stop" {
			notify("session/event", obj{"sessionId": sid, "seq": 3, "eventId": "stop", "turnId": "turn", "payload": obj{"resultType": "cancelled", "response": ""}})
		}
	default:
		reply(id, obj{})
	}
}
