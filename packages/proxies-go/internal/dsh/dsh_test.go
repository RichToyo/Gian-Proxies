package dsh

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/profiletest"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

// TestHelperProcess emulates `@deepseek-ai/dsh` (`--version` and the
// `gian.dsh.bridge/1.0` stdio JSON-RPC 2.0 server) for real subprocess tests.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_FAKE_DSH") != "1" {
		return
	}
	defer os.Exit(0)

	args := os.Args
	sep := -1
	for i, a := range args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 {
		os.Exit(2)
	}
	cliArgs := args[sep+1:]
	for _, a := range cliArgs {
		if a == "--version" {
			fmt.Println("@deepseek-ai/dsh 0.2.2-rc.5")
			return
		}
	}

	mode := os.Getenv("DSH_FAKE_MODE")
	if mode == "" {
		mode = "normal"
	}
	if mode == "unexpected_exit_with_grandchild" {
		gc := exec.Command("sleep", "30")
		gc.Stdout = os.Stdout
		gc.Stderr = os.Stderr
		if err := gc.Start(); err != nil {
			fmt.Fprintf(os.Stderr, "GRANDCHILD_ERR:%v\n", err)
			os.Exit(2)
		}
		fmt.Fprintf(os.Stderr, "GRANDCHILD_PID:%d\n", gc.Process.Pid)
		os.Exit(1)
	}

	var writeMu sync.Mutex
	writeMsg := func(v map[string]any) {
		v["jsonrpc"] = "2.0"
		b, _ := proxysdk.MarshalCompactJSON(v)
		writeMu.Lock()
		_, _ = os.Stdout.Write(append(b, '\n'))
		writeMu.Unlock()
	}
	reply := func(id string, res any) {
		writeMsg(map[string]any{"id": id, "result": res})
	}
	replyErr := func(id string, code int, msg, domainCode string, retryable bool) {
		writeMsg(map[string]any{
			"id": id,
			"error": map[string]any{
				"code":    code,
				"message": msg,
				"data": map[string]any{
					"domainCode": domainCode,
					"retryable":  retryable,
				},
			},
		})
	}
	notify := func(method string, params map[string]any) {
		writeMsg(map[string]any{"method": method, "params": params})
	}

	type fakeSess struct {
		nativeID     string
		cwd          string
		roots        []any
		turns        int
		events       []map[string]any
		pendingInter string
		pendingTurn  int
		hostServices []any
	}
	var (
		mu       sync.Mutex
		sessions = make(map[string]*fakeSess)
		byNative = make(map[string]*fakeSess)
		sessSeq  = 0
	)

	appendEv := func(sessionID string, st *fakeSess, evType string, data map[string]any) {
		rec := map[string]any{
			"type": evType,
			"seq":  len(st.events),
			"time": time.Now().UnixMilli(),
			"data": data,
		}
		st.events = append(st.events, rec)
		notify("session.event", map[string]any{
			"sessionId": sessionID,
			"nativeSeq": rec["seq"],
			"type":      evType,
			"data":      data,
		})
	}

	catalogPayload := func() map[string]any {
		return map[string]any{
			"catalogRevision": "fake-dsh-rev-1",
			"input":           []string{"text", "localFile", "localImage", "skill"},
			"providers": []map[string]any{
				{"id": "deepseek-official", "label": "DeepSeek"},
			},
			"models": []map[string]any{
				{
					"id":       "deepseek-flash",
					"provider": "deepseek-official",
					"label":    "DeepSeek-V4.1-Flash",
					"reasoning": map[string]any{
						"defaultEffort": "medium",
						"efforts": []map[string]any{
							{"id": "off", "label": "Off"},
							{"id": "low", "label": "Low"},
							{"id": "medium", "label": "Medium"},
							{"id": "high", "label": "High"},
						},
					},
				},
				{
					"id":       "deepseek-v4-pro",
					"provider": "deepseek-official",
					"label":    "DeepSeek-V4-Pro",
				},
			},
			"defaultSelection": map[string]any{
				"provider": "deepseek-official",
				"model":    "deepseek-flash",
			},
			"permissionPresets": []map[string]any{
				{"id": "read-only", "label": "Read only", "approvalPolicy": "ask"},
				{"id": "workspace-write", "label": "Workspace Write", "approvalPolicy": "ask"},
				{"id": "full-access", "label": "Full Access", "approvalPolicy": "never"},
			},
			"defaultPermissionPreset": "workspace-write",
			"agentPresets":            []string{"standard"},
			"defaultAgentPreset":      "standard",
		}
	}

	scanner := bufio.NewScanner(os.Stdin)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var req struct {
			ID     string         `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		if err := json.Unmarshal([]byte(line), &req); err != nil {
			continue
		}

		switch req.Method {
		case "initialize":
			reply(req.ID, map[string]any{
				"protocol": map[string]any{"name": "gian.dsh.bridge", "version": "1.0"},
				"plugin":   map[string]any{"id": PluginID, "bundle": "@gian/dsh-bridge", "version": "0.1.7"},
				"runtime": map[string]any{
					"id":                   RuntimeID,
					"package":              "@deepseek-ai/dsh",
					"version":              "0.2.2-rc.5",
					"sessionFormatVersion": 4,
				},
				"capabilities": map[string]any{
					"session.events.read":            1,
					"session.fork":                   1,
					"session.native.list":            1,
					"turn.interrupt":                 1,
					"turn.steer":                     1,
					"interaction":                    1,
					"input.attachments":              1,
					"input.skill":                    1,
					"integration.mcp.streamableHttp": 1,
					"account.quota.read":             1,
				},
			})
			if mode == "wedged_stdin" {
				// Stop reading stdin completely so parent encounters blocked pipe / timeout.
				time.Sleep(10 * time.Second)
				return
			}

		case "catalog.list", "catalog.resolve":
			reply(req.ID, catalogPayload())

		case "session.create":
			profiletest.Record("create", req.Params)
			mu.Lock()
			sid, _ := req.Params["sessionId"].(string)
			ws, _ := req.Params["workspace"].(map[string]any)
			cwd, _ := ws["cwd"].(string)
			roots, _ := ws["roots"].([]any)
			var nativeID string
			if ns, ok := req.Params["nativeSession"].(map[string]any); ok {
				nativeID, _ = ns["id"].(string)
			}
			if nativeID == "" {
				sessSeq++
				nativeID = fmt.Sprintf("dsh-native-%d", sessSeq)
			}
			hs, _ := req.Params["hostServices"].([]any)
			st := &fakeSess{nativeID: nativeID, cwd: cwd, roots: roots, hostServices: hs}
			sessions[sid] = st
			byNative[nativeID] = st
			mu.Unlock()
			reply(req.ID, map[string]any{
				"session": map[string]any{
					"sessionId": sid,
					"nativeId":  nativeID,
					"cwd":       cwd,
					"roots":     roots,
				},
			})

		case "session.get":
			sid, _ := req.Params["sessionId"].(string)
			mu.Lock()
			st := sessions[sid]
			mu.Unlock()
			if st == nil {
				replyErr(req.ID, -32000, "not found", "SESSION_NOT_FOUND", false)
				continue
			}
			reply(req.ID, map[string]any{"session": map[string]any{"nativeId": st.nativeID, "cwd": st.cwd}})

		case "turn.start":
			profiletest.Record("turn", req.Params)
			sid, _ := req.Params["sessionId"].(string)
			mu.Lock()
			st := sessions[sid]
			if st == nil {
				mu.Unlock()
				replyErr(req.ID, -32000, "missing session", "SESSION_NOT_FOUND", false)
				continue
			}
			turn := st.turns
			st.turns++
			mu.Unlock()

			if mode == "crash_after_turn_accept" {
				reply(req.ID, map[string]any{"ok": true})
				time.Sleep(25 * time.Millisecond)
				os.Exit(1)
			}

			appendEv(sid, st, "turn/start", map[string]any{"turn": turn})
			appendEv(sid, st, "step/start", map[string]any{"turn": turn, "step": 0})
			appendEv(sid, st, "request/header", map[string]any{
				"turn": turn, "step": 0, "reason": "initial",
				"header": map[string]any{
					"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
					"system": "fake system",
					"tools":  []map[string]any{{"name": "edit_file"}},
				},
			})
			appendEv(sid, st, "request/context", map[string]any{
				"turn": turn, "step": 0, "contextWindow": 128000,
			})

			switch mode {
			case "approval":
				mu.Lock()
				st.pendingInter = fmt.Sprintf("appr-%d", turn)
				st.pendingTurn = turn
				mu.Unlock()
				notify("interaction.requested", map[string]any{
					"sessionId":     sid,
					"interactionId": st.pendingInter,
					"kind":          "approval",
					"title":         fakeProfileTitle(turn),
					"description":   "Run unit tests",
					"turn":          turn,
					"inputs":        []any{},
					"actions": []map[string]any{
						{"id": "allow-once", "label": "Allow once", "style": "primary"},
						{"id": "reject", "label": "Reject", "style": "danger"},
					},
				})
				reply(req.ID, map[string]any{"accepted": true})

			case "fail_after_delta":
				notify("session.event", map[string]any{
					"sessionId": sid,
					"type":      "assistant/chunk",
					"data": map[string]any{
						"turn": turn, "step": 0,
						"liveAttemptId": "att-1", "liveChunkIndex": 0,
						"chunk": map[string]any{"type": "text-delta", "text": "partial answer"},
					},
				})
				appendEv(sid, st, "tool/call", map[string]any{
					"turn": turn, "step": 0, "callId": "call-open-1", "name": "bash", "arguments": `{"cmd":"echo hi"}`,
				})
				appendEv(sid, st, "turn/end", map[string]any{
					"turn": turn,
					"reason": map[string]any{
						"kind": "error",
						"error": map[string]any{
							"code":    "MISSING_CREDENTIAL",
							"message": "DEEPSEEK_API_KEY is missing",
						},
					},
				})
				reply(req.ID, map[string]any{"accepted": true})

			case "crash_mid_turn":
				notify("session.event", map[string]any{
					"sessionId": sid,
					"type":      "assistant/chunk",
					"data": map[string]any{
						"turn": turn, "step": 0,
						"chunk": map[string]any{"type": "text-delta", "text": "before crash"},
					},
				})
				reply(req.ID, map[string]any{"accepted": true})
				fmt.Fprintln(os.Stderr, "fatal simulated dsh crash")
				time.Sleep(30 * time.Millisecond)
				os.Exit(9)

			case "interrupt_fail":
				reply(req.ID, map[string]any{"accepted": true})

			default:
				notify("session.event", map[string]any{
					"sessionId": sid,
					"type":      "assistant/chunk",
					"data": map[string]any{
						"turn": turn, "step": 0,
						"liveAttemptId": "att-r", "liveChunkIndex": 0,
						"chunk": map[string]any{"type": "reasoning-delta", "text": "thinking..."},
					},
				})
				notify("session.event", map[string]any{
					"sessionId": sid,
					"type":      "assistant/chunk",
					"data": map[string]any{
						"turn": turn, "step": 0,
						"liveAttemptId": "att-t", "liveChunkIndex": 0,
						"chunk": map[string]any{"type": "text-delta", "text": "Hello from fake DSH"},
					},
				})
				appendEv(sid, st, "tool/call", map[string]any{
					"turn": turn, "step": 0, "callId": "call-1", "name": "edit_file", "arguments": `{"path":"a.go"}`,
				})
				appendEv(sid, st, "tool/result", map[string]any{
					"turn": turn, "step": 0,
					"message": map[string]any{"callId": "call-1", "content": "ok"},
					"meta": map[string]any{
						"diffs": []map[string]any{
							{"path": "a.go", "oldText": "old\n", "newText": "new\n"},
						},
					},
				})
				appendEv(sid, st, "todo/write", map[string]any{
					"turn": turn,
					"todos": []map[string]any{
						{"content": "Verify patch", "status": "completed"},
					},
				})
				appendEv(sid, st, "assistant/message", map[string]any{
					"turn": turn, "step": 0,
					"message": map[string]any{
						"role": "assistant",
						"content": []map[string]any{
							{"type": "reasoning", "text": "thinking..."},
							{"type": "text", "text": "Hello from fake DSH"},
						},
					},
					"usage": map[string]any{"inputTokens": 100, "cacheReadTokens": 20, "outputTokens": 30},
				})
				appendEv(sid, st, "step/end", map[string]any{"turn": turn, "step": 0})
				appendEv(sid, st, "turn/end", map[string]any{"turn": turn, "reason": map[string]any{"kind": "completed"}})
				reply(req.ID, map[string]any{"accepted": true})
			}

		case "interaction.respond":
			profiletest.Record("answer", req.Params)
			sid, _ := req.Params["sessionId"].(string)
			iid, _ := req.Params["interactionId"].(string)
			aid, _ := req.Params["actionId"].(string)
			mu.Lock()
			st := sessions[sid]
			mu.Unlock()
			if st == nil || st.pendingInter != iid {
				replyErr(req.ID, -32000, "not pending", "INTERACTION_NOT_FOUND", false)
				continue
			}
			turn := st.pendingTurn
			st.pendingInter = ""
			notify("interaction.resolved", map[string]any{
				"sessionId":      sid,
				"interactionId":  iid,
				"outcome":        "submitted",
				"actionId":       aid,
				"displaySummary": "Allowed",
			})
			appendEv(sid, st, "step/end", map[string]any{"turn": turn, "step": 0})
			appendEv(sid, st, "turn/end", map[string]any{"turn": turn, "reason": map[string]any{"kind": "completed"}})
			reply(req.ID, map[string]any{"accepted": true})

		case "turn.interrupt":
			if mode == "interrupt_fail" {
				replyErr(req.ID, -32000, "interrupt rejected by bridge", "RUNTIME_ERROR", true)
				continue
			}
			reply(req.ID, map[string]any{"accepted": true})

		case "turn.steer":
			reply(req.ID, map[string]any{"accepted": true})

		case "session.events.read":
			sid, _ := req.Params["sessionId"].(string)
			mu.Lock()
			st := sessions[sid]
			var evs []map[string]any
			if st != nil {
				evs = append(evs, st.events...)
			}
			mu.Unlock()
			reply(req.ID, map[string]any{
				"formatVersion": 4,
				"events":        evs,
				"cursor":        nil,
			})

		case "session.native.list":
			reply(req.ID, map[string]any{
				"sessions":   []map[string]any{{"id": "dsh-native-existing", "displayName": "Prior DSH", "cwd": "/tmp"}},
				"nextCursor": nil,
			})

		case "session.fork":
			srcID, _ := req.Params["sessionId"].(string)
			newID, _ := req.Params["newSessionId"].(string)
			mu.Lock()
			src := sessions[srcID]
			sessSeq++
			childNative := fmt.Sprintf("dsh-fork-%d", sessSeq)
			cwd := "/tmp"
			if src != nil {
				cwd = src.cwd
			}
			child := &fakeSess{nativeID: childNative, cwd: cwd}
			sessions[newID] = child
			byNative[childNative] = child
			mu.Unlock()
			reply(req.ID, map[string]any{
				"session": map[string]any{
					"sessionId": newID,
					"nativeId":  childNative,
					"cwd":       cwd,
					"createdAt": NowISO(),
				},
			})

		case "session.resume":
			sid, _ := req.Params["sessionId"].(string)
			nid, _ := req.Params["nativeSessionId"].(string)
			mu.Lock()
			orig := byNative[nid]
			if orig == nil {
				orig = &fakeSess{nativeID: nid, cwd: "/tmp"}
			}
			sessions[sid] = orig
			mu.Unlock()
			reply(req.ID, map[string]any{
				"session": map[string]any{
					"sessionId": sid,
					"nativeId":  nid,
					"cwd":       orig.cwd,
				},
			})

		case "session.close":
			sid, _ := req.Params["sessionId"].(string)
			mu.Lock()
			delete(sessions, sid)
			mu.Unlock()
			reply(req.ID, map[string]any{"ok": true})

		case "account.quota.read":
			reply(req.ID, map[string]any{
				"status":       "ready",
				"authRevision": strings.Repeat("a", 64),
				"error":        nil,
				"windows":      []any{},
				"balances": []map[string]any{
					{"currency": "CNY", "total": "42.50", "granted": "10.00", "toppedUp": "32.50"},
				},
			})

		case "customization.list":
			kind, _ := req.Params["kind"].(string)
			item := map[string]any{
				"id":         "ci1_" + strings.Repeat("7", 32),
				"kind":       kind,
				"name":       "dsh-helper",
				"activation": "enabled",
				"scope":      map[string]any{"level": "user"},
				"origin":     map[string]any{"kind": "user_file"},
				"discovery":  map[string]any{"method": "provider_api"},
			}
			switch kind {
			case "skill":
				item["skill"] = map[string]any{
					"format":         "agent-skill",
					"userInvocable":  true,
					"modelInvocable": true,
				}
			case "mcp":
				item["mcp"] = map[string]any{
					"transport": "http",
				}
			case "hook":
				item["hook"] = map[string]any{
					"nativeEvent": "pre-tool",
					"handler": map[string]any{
						"nativeType":    "command",
						"targetSummary": "check-hook",
					},
				}
			case "rule":
				item["rule"] = map[string]any{
					"truncated": false,
					"status":    "effective",
				}
			}
			reply(req.ID, map[string]any{
				"kind":         kind,
				"status":       "ok",
				"completeness": "effective",
				"observedAt":   NowISO(),
				"items":        []map[string]any{item},
				"truncated":    false,
				"diagnostics":  []any{},
			})

		case "customization.detail":
			reply(req.ID, map[string]any{
				"kind":        req.Params["kind"],
				"id":          req.Params["id"],
				"status":      "ok",
				"observedAt":  NowISO(),
				"text":        "# dsh-helper",
				"truncated":   false,
				"diagnostics": []any{},
			})

		case "shutdown":
			reply(req.ID, map[string]any{"ok": true})
			return
		}
	}
}

func startTestBridge(t *testing.T, mode string) *BridgeClient {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	bc := NewBridgeClient(BridgeClientOptions{
		Command: exe,
		Args:    []string{"-test.run=^TestHelperProcess$", "--"},
		Env: map[string]string{
			"GO_WANT_FAKE_DSH":    "1",
			"DSH_FAKE_MODE":       mode,
			profiletest.RecordEnv: os.Getenv(profiletest.RecordEnv),
		},
		RequestTimeout: 5 * time.Second,
		StartTimeout:   10 * time.Second,
		StderrSink:     func(string) {},
	})
	bc.StartAsync()
	t.Cleanup(func() { _ = bc.Stop() })
	return bc
}

type rpcHarness struct {
	t      *testing.T
	inW    *io.PipeWriter
	outR   *bufio.Reader
	done   chan int
	mu     sync.Mutex
	notifs []map[string]any
	nextID int
}

func startProxyServer(t *testing.T, mode string, hostBindingKey string, dataDir string) *rpcHarness {
	t.Helper()
	bc := startTestBridge(t, mode)
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	done := make(chan int, 1)

	getenv := func(k string) string {
		if k == proxysdk.RuntimeBinEnv {
			return "/fake/dsh/bin.js"
		}
		return os.Getenv(k)
	}

	go func() {
		code := proxysdk.RunServer(context.Background(), proxysdk.ServerOptions{
			Tag:              "dsh-proxy-test",
			ErrorMapper:      ErrorMapper,
			BarrierMethods:   BarrierMethods,
			PipelinedMethods: PipelinedMethods,
			OvertakeMethods:  OvertakeMethods,
			LaneKey:          LaneKey,
			Input:            inR,
			Output:           outW,
			Stderr:           io.Discard,
			CreateHandler: func(_ proxysdk.NotificationSink, emitImmediate proxysdk.NotificationSink) (proxysdk.Handler, error) {
				return NewProxy(ProxyOptions{
					Bridge:         bc,
					PluginVersion:  PluginVersion,
					HostBindingKey: hostBindingKey,
					DSHHome:        t.TempDir(),
					DataDir:        dataDir,
					Getenv:         getenv,
					Emit:           emitImmediate,
				})
			},
		})
		_ = outW.Close()
		done <- code
	}()

	h := &rpcHarness{
		t:    t,
		inW:  inW,
		outR: bufio.NewReader(outR),
		done: done,
	}
	t.Cleanup(func() {
		_ = inW.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	})
	return h
}

func (h *rpcHarness) callRaw(method string, params any, extensions map[string]any) (map[string]any, map[string]any) {
	h.t.Helper()
	h.nextID++
	id := fmt.Sprintf("req-%d", h.nextID)
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
	if extensions != nil {
		req["extensions"] = extensions
	}
	b, _ := proxysdk.MarshalCompactJSON(req)
	if _, err := h.inW.Write(append(b, '\n')); err != nil {
		h.t.Fatalf("write request %s: %v", method, err)
	}

	for {
		line, err := h.outR.ReadString('\n')
		if err != nil {
			h.t.Fatalf("read response for %s: %v", method, err)
		}
		var env map[string]any
		if err := json.Unmarshal([]byte(line), &env); err != nil {
			h.t.Fatalf("invalid json frame %q: %v", line, err)
		}
		if env["id"] == id {
			res, _ := env["result"].(map[string]any)
			errObj, _ := env["error"].(map[string]any)
			return res, errObj
		}
		h.mu.Lock()
		h.notifs = append(h.notifs, env)
		h.mu.Unlock()
	}
}

func (h *rpcHarness) call(method string, params any) (map[string]any, map[string]any) {
	return h.callRaw(method, params, nil)
}

func (h *rpcHarness) readNotifUntil(pred func(map[string]any) bool, timeout time.Duration) map[string]any {
	h.t.Helper()
	h.mu.Lock()
	for _, n := range h.notifs {
		if pred(n) {
			h.mu.Unlock()
			return n
		}
	}
	h.mu.Unlock()

	deadline := time.Now().Add(timeout)
	type readRes struct {
		line string
		err  error
	}
	for time.Now().Before(deadline) {
		ch := make(chan readRes, 1)
		go func() {
			l, e := h.outR.ReadString('\n')
			ch <- readRes{line: l, err: e}
		}()
		select {
		case r := <-ch:
			if r.err != nil {
				h.t.Fatalf("read notification failed: %v", r.err)
			}
			var env map[string]any
			if err := json.Unmarshal([]byte(r.line), &env); err != nil {
				continue
			}
			h.mu.Lock()
			h.notifs = append(h.notifs, env)
			h.mu.Unlock()
			if pred(env) {
				return env
			}
		case <-time.After(time.Until(deadline)):
			h.t.Fatalf("timed out waiting for expected notification")
		}
	}
	h.t.Fatalf("timed out waiting for expected notification")
	return nil
}

func TestResolveNodeBinary(t *testing.T) {
	tmp := t.TempDir()
	fakeNode := filepath.Join(tmp, "node")
	if err := os.WriteFile(fakeNode, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err := ResolveNodeBinary(func(k string) string {
		if k == NodeBinEnv {
			return fakeNode
		}
		return ""
	})
	if err != nil || got != fakeNode {
		t.Fatalf("expected %s, got %q err=%v", fakeNode, got, err)
	}

	_, err = ResolveNodeBinary(func(k string) string {
		if k == NodeBinEnv {
			return filepath.Join(tmp, "does-not-exist")
		}
		return ""
	})
	var domErr *proxysdk.DomainError
	if !errors.As(err, &domErr) || domErr.Code != proxysdk.DomainRuntimeUnavailable || domErr.Details["reason"] != ReasonRuntimeNotFound {
		t.Fatalf("expected RUNTIME_NOT_FOUND domain error, got %#v", err)
	}

	nonExec := filepath.Join(tmp, "not-exec")
	if err := os.WriteFile(nonExec, []byte("plain"), 0o644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		_, err = ResolveNodeBinary(func(k string) string {
			if k == NodeBinEnv {
				return nonExec
			}
			return ""
		})
		if !errors.As(err, &domErr) || domErr.Details["reason"] != ReasonRuntimeUnhealthy {
			t.Fatalf("expected RUNTIME_UNHEALTHY domain error, got %#v", err)
		}
	}
}

func TestProfileAndBridgeDiscovery(t *testing.T) {
	tmp := t.TempDir()
	agentHome := filepath.Join(tmp, "agent-home")
	bridgeDir := filepath.Join(tmp, "fake-bridge")
	if err := os.MkdirAll(bridgeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bridgeDir, "package.json"), []byte(`{"name":"@gian/dsh-bridge","version":"0.1.7"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create a stale profile whose bridge symlink is broken.
	staleDir := filepath.Join(agentHome, "profiles", "gian-0123456789abcdef")
	if err := os.MkdirAll(filepath.Join(staleDir, "node_modules", "@gian"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(staleDir, "package.json"), []byte(`{"name":"gian-dsh-profile","private":true}`), 0o644)
	_ = os.Symlink(filepath.Join(tmp, "gone-bridge"), filepath.Join(staleDir, "node_modules", "@gian", "dsh-bridge"))

	envMap := map[string]string{
		proxysdk.AgentHomeEnv:         agentHome,
		proxysdk.PluginDataDirEnv:     filepath.Join(tmp, "data"),
		proxysdk.RuntimeBinEnv:        filepath.Join(tmp, "dsh", "bin.js"),
		"GIAN_DSH_BRIDGE_PACKAGE_DIR": bridgeDir,
	}
	getenv := func(k string) string { return envMap[k] }

	res, err := EnsureGianProfile(getenv, filepath.Join(tmp, "bin", "dsh-proxy"))
	if err != nil {
		t.Fatalf("EnsureGianProfile failed: %v", err)
	}
	if len(res.Actions) < 3 {
		t.Fatalf("expected create + stale removal actions, got %v", res.Actions)
	}
	if _, err := os.Stat(staleDir); !os.IsNotExist(err) {
		t.Fatalf("expected stale profile %s to be pruned", staleDir)
	}
	// Second run is idempotent.
	res2, err := EnsureGianProfile(getenv, filepath.Join(tmp, "bin", "dsh-proxy"))
	if err != nil || len(res2.Actions) != 0 {
		t.Fatalf("expected idempotent profile ensure, got actions=%v err=%v", res2.Actions, err)
	}

	// Bundled <exeDir>/bridge takes precedence over env override.
	bundleExeDir := filepath.Join(tmp, "bundle")
	bundledBridge := filepath.Join(bundleExeDir, "bridge")
	_ = os.MkdirAll(bundledBridge, 0o755)
	_ = os.WriteFile(filepath.Join(bundledBridge, "package.json"), []byte(`{"name":"@gian/dsh-bridge"}`), 0o644)
	found, err := ResolveBridgePackageDir(getenv, filepath.Join(bundleExeDir, "dsh-proxy"))
	if err != nil || found != bundledBridge {
		t.Fatalf("expected bundled bridge %s, got %s err=%v", bundledBridge, found, err)
	}

	// ParseLaunchArgs wraps .js entry with node --expose-internals.
	fakeNode := filepath.Join(tmp, "node-bin")
	_ = os.WriteFile(fakeNode, []byte("#!/bin/sh\nexit 0\n"), 0o755)
	envMap[NodeBinEnv] = fakeNode
	launch, err := ParseLaunchArgs(nil, getenv, filepath.Join(tmp, "bin", "dsh-proxy"))
	if err != nil {
		t.Fatalf("ParseLaunchArgs failed: %v", err)
	}
	if launch.BridgeCommand != fakeNode || len(launch.Args) < 4 || launch.Args[0] != "--expose-internals" || !launch.ManagedProfile {
		t.Fatalf("unexpected launch plan: %#v", launch)
	}
}

func TestDiscoverProbeAndInstallPlan(t *testing.T) {
	tmp := t.TempDir()
	fakeBin := filepath.Join(tmp, "dsh")
	script := "#!/bin/sh\necho '@deepseek-ai/dsh 0.2.2-rc.5'\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	disc, err := Discover(context.Background(), func(k string) string {
		if k == "PATH" {
			return tmp
		}
		if k == "HOME" {
			return tmp
		}
		return ""
	})
	if err != nil || len(disc.Candidates) == 0 || disc.Candidates[0].Path != fakeBin {
		t.Fatalf("unexpected Discover result: %#v err=%v", disc, err)
	}

	probed, err := Probe(context.Background(), fakeBin, func(k string) string {
		if k == "HOME" {
			return tmp
		}
		return ""
	})
	if err != nil || probed.Version != "0.2.2-rc.5" || probed.RuntimeID != RuntimeID {
		t.Fatalf("unexpected Probe result: %#v err=%v", probed, err)
	}

	plan, err := PlanInstall(context.Background(), proxysdk.RuntimeInstallPlanParams{
		InstallerVersion: 1,
		RuntimeID:        RuntimeID,
		Version:          "0.2.2-rc.5",
		ArtifactSHA256:   strings.Repeat("a", 64),
		Platform:         "darwin-arm64",
		Distribution: proxysdk.RuntimeDistribution{
			Kind:              "managed",
			Format:            "tar.gz",
			EntryRelativePath: "node_modules/@deepseek-ai/dsh/lib/bin.js",
		},
	})
	if err != nil || plan.Operation.Kind != "managed" || len(plan.Operation.Candidates) != 1 {
		t.Fatalf("unexpected PlanInstall result: %#v err=%v", plan, err)
	}
}

func TestNativeTurnErrorAndQuotaAndSelfTest(t *testing.T) {
	authErr := NativeTurnError(map[string]any{"code": "MISSING_CREDENTIAL", "message": "no key"}, "/agent/home")
	if authErr["domainCode"] != string(proxysdk.DomainRuntimeAuthRequired) || authErr["retryable"] != false {
		t.Fatalf("unexpected auth error: %#v", authErr)
	}
	rateErr := NativeTurnError(map[string]any{"code": "RATE_LIMIT", "message": "429", "status": float64(429)}, "")
	if rateErr["domainCode"] != string(proxysdk.DomainRuntimeError) || rateErr["retryable"] != true {
		t.Fatalf("unexpected rate error: %#v", rateErr)
	}

	balances, err := NormalizeDeepSeekOfficialBalance(map[string]any{
		"is_available": true,
		"balance_infos": []any{
			map[string]any{"currency": "CNY", "total_balance": "15.00", "granted_balance": "5.00", "topped_up_balance": "10.00"},
		},
	})
	if err != nil || len(balances) != 1 || balances[0].Total != "15.00" {
		t.Fatalf("unexpected balance normalization: %#v err=%v", balances, err)
	}

	var buf bytes.Buffer
	if !proxysdk.RunSelfTest([]string{"--self-test"}, PluginID, PluginVersion, &buf) {
		t.Fatal("expected RunSelfTest to handle --self-test")
	}
	var st map[string]any
	if err := json.Unmarshal(buf.Bytes(), &st); err != nil {
		t.Fatalf("invalid self-test JSON: %v", err)
	}
	if st["schemaVersion"] != float64(4) || st["id"] != PluginID || st["pluginVersion"] != PluginVersion || st["ok"] != true {
		t.Fatalf("unexpected self-test output: %#v", st)
	}
}

func TestE2EFullLifecycleAndSidechatAndFork(t *testing.T) {
	dataDir := t.TempDir()
	h := startProxyServer(t, "normal", "secret-host-key", dataDir)

	// 1. initialize (2.3)
	initRes, errObj := h.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3", "2.2", "2.1"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	if errObj != nil {
		t.Fatalf("initialize failed: %#v", errObj)
	}
	caps := initRes["capabilities"].(map[string]any)
	for _, want := range []string{
		proxysdk.CapEventPlan, proxysdk.CapEventDiff, proxysdk.CapInteraction,
		proxysdk.CapSessionFork, proxysdk.CapSidechat, proxysdk.CapIntegrationMCPStreamable,
		proxysdk.CapAccountQuotaRead, proxysdk.CapCustomizationList,
	} {
		if caps[want] != float64(1) {
			t.Fatalf("expected capability %s=1, got %#v", want, caps)
		}
	}

	// 2. catalog.list & catalog.resolve
	catRes, errObj := h.call(proxysdk.MethodCatalogList, map[string]any{})
	if errObj != nil || catRes["catalogRevision"] == "" {
		t.Fatalf("catalog.list failed: res=%#v err=%#v", catRes, errObj)
	}
	resCat, errObj := h.call(proxysdk.MethodCatalogResolve, map[string]any{
		"catalogRevision": catRes["catalogRevision"],
		"sessionConfig":   map[string]any{},
		"turnConfig":      map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	})
	if errObj != nil || resCat["resolvedDefaults"] == nil {
		t.Fatalf("catalog.resolve failed: res=%#v err=%#v", resCat, errObj)
	}

	// 3. session.create with hostServices MCP + idempotent retry + CONFLICT
	ws := map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}
	hs := []map[string]any{{
		"id":       "gian",
		"protocol": "mcp",
		"transport": map[string]any{
			"type":    "streamable-http",
			"url":     "http://127.0.0.1:19999/mcp",
			"headers": map[string]string{"Authorization": "Bearer tok"},
		},
	}}
	sessRes, errObj := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":    "s-1",
		"workspace":    ws,
		"config":       map[string]any{},
		"hostServices": hs,
	})
	if errObj != nil {
		t.Fatalf("session.create failed: %#v", errObj)
	}
	sess := sessRes["session"].(map[string]any)
	streamID := sess["streamId"].(string)

	// Idempotent retry returns same streamId
	sessRetry, errObj := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":    "s-1",
		"workspace":    ws,
		"config":       map[string]any{},
		"hostServices": hs,
	})
	if errObj != nil || sessRetry["session"].(map[string]any)["streamId"] != streamID {
		t.Fatalf("session.create idempotent retry mismatch: %#v err=%#v", sessRetry, errObj)
	}
	// Conflict with different cwd
	_, conflictErr := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-1",
		"workspace": map[string]any{"cwd": "/var/tmp", "roots": []string{"/var/tmp"}},
		"config":    map[string]any{},
	})
	if conflictErr == nil || conflictErr["data"].(map[string]any)["domainCode"] != "CONFLICT" {
		t.Fatalf("expected CONFLICT on reused sessionId, got %#v", conflictErr)
	}

	// 4. turn.start + streaming reasoning/text/tool/diff/plan/usage/turn.completed
	turnRes, errObj := h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-1",
		"streamId":  streamID,
		"turnId":    "turn-1",
		"input":     []map[string]any{{"type": "text", "text": "hello"}},
		"config":    map[string]any{"provider": "deepseek-official", "model": "deepseek-flash", "effort": "medium"},
	})
	if errObj != nil || turnRes["accepted"] != true {
		t.Fatalf("turn.start failed: %#v err=%#v", turnRes, errObj)
	}
	completed := h.readNotifUntil(func(n map[string]any) bool {
		return n["method"] == proxysdk.NotifyTurnCompleted
	}, 5*time.Second)
	sourceTurnID := completed["params"].(map[string]any)["sourceTurnId"].(string)

	// Verify idempotent retry of completed turn.start AND CONFLICT on different params
	retryTurn, errObj := h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-1",
		"streamId":  streamID,
		"turnId":    "turn-1",
		"input":     []map[string]any{{"type": "text", "text": "hello"}},
		"config":    map[string]any{"provider": "deepseek-official", "model": "deepseek-flash", "effort": "medium"},
	})
	if errObj != nil || retryTurn["accepted"] != true {
		t.Fatalf("completed turn.start idempotent retry failed: %#v err=%#v", retryTurn, errObj)
	}
	_, turnConflict := h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-1",
		"streamId":  streamID,
		"turnId":    "turn-1",
		"input":     []map[string]any{{"type": "text", "text": "different"}},
		"config":    map[string]any{"provider": "deepseek-official", "model": "deepseek-flash", "effort": "medium"},
	})
	if turnConflict == nil || turnConflict["data"].(map[string]any)["domainCode"] != "CONFLICT" {
		t.Fatalf("expected CONFLICT on reused turnId, got %#v", turnConflict)
	}

	// Verify notifications included reasoning, text, diff, plan, usage
	h.mu.Lock()
	methodsSeen := map[string]bool{}
	for _, n := range h.notifs {
		if m, ok := n["method"].(string); ok {
			methodsSeen[m] = true
		}
	}
	h.mu.Unlock()
	for _, wantMethod := range []string{
		proxysdk.NotifyTurnStarted, proxysdk.NotifyContentDelta, proxysdk.NotifyContentCompleted,
		proxysdk.NotifyActivityUpdated, proxysdk.NotifyDiffUpdated, proxysdk.NotifyPlanUpdated,
		proxysdk.NotifyUsageUpdated, proxysdk.NotifyTurnCompleted,
	} {
		if !methodsSeen[wantMethod] {
			t.Fatalf("expected notification %s, saw %v", wantMethod, methodsSeen)
		}
	}

	// 5. session.replay
	replayRes, errObj := h.call(proxysdk.MethodSessionReplay, map[string]any{
		"sessionId": "s-1", "streamId": streamID, "cursor": nil, "limit": 100,
	})
	if errObj != nil {
		t.Fatalf("session.replay failed: %#v", errObj)
	}
	if len(replayRes["events"].([]any)) < 5 {
		t.Fatalf("expected >=5 replay events, got %d", len(replayRes["events"].([]any)))
	}

	// 6. session.fork (turn anchor) + idempotent retry + CONFLICT
	forkRes, errObj := h.call(proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "s-1",
		"sourceStreamId":  streamID,
		"sessionId":       "s-fork-1",
		"anchor":          map[string]any{"type": "turn", "turnId": "turn-1", "sourceTurnId": sourceTurnID},
	})
	if errObj != nil || forkRes["origin"].(map[string]any)["sourceTurnId"] != sourceTurnID {
		t.Fatalf("session.fork failed: %#v err=%#v", forkRes, errObj)
	}
	forkRetry, errObj := h.call(proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "s-1",
		"sourceStreamId":  streamID,
		"sessionId":       "s-fork-1",
		"anchor":          map[string]any{"type": "turn", "turnId": "turn-1", "sourceTurnId": sourceTurnID},
	})
	if errObj != nil || forkRetry["session"].(map[string]any)["id"] != "s-fork-1" {
		t.Fatalf("session.fork idempotent retry failed: %#v err=%#v", forkRetry, errObj)
	}
	_, forkConflict := h.call(proxysdk.MethodSessionFork, map[string]any{
		"sourceSessionId": "s-1",
		"sourceStreamId":  streamID,
		"sessionId":       "s-fork-1",
		"anchor":          map[string]any{"type": "head"},
	})
	if forkConflict == nil || forkConflict["data"].(map[string]any)["domainCode"] != "CONFLICT" {
		t.Fatalf("expected CONFLICT on fork target reuse with different anchor, got %#v", forkConflict)
	}

	// 7. Side Chat create -> ordinary session isolation -> close -> resume rejected
	scRes, errObj := h.call(proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": "s-1",
		"parentStreamId":  streamID,
		"sidechatId":      "sc-1",
	})
	if errObj != nil {
		t.Fatalf("sidechat.create failed: %#v", errObj)
	}
	scSnap := scRes["sidechat"].(map[string]any)
	resumeRef := scSnap["resumeRef"].(map[string]any)
	_, isoErr := h.call(proxysdk.MethodSessionGet, map[string]any{"sessionId": "sc-1"})
	if isoErr == nil || isoErr["data"].(map[string]any)["domainCode"] != "SESSION_NOT_FOUND" {
		t.Fatalf("expected SESSION_NOT_FOUND for sidechatId on session.get, got %#v", isoErr)
	}
	// Run a turn on Side Chat with a retired model -> triggers retired model fallback notice.
	scTurnRes, errObj := h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "sc-1",
		"streamId":  scSnap["streamId"],
		"turnId":    "sc-turn-1",
		"input":     []map[string]any{{"type": "text", "text": "sidechat hello"}},
		"config":    map[string]any{"provider": "deepseek-official", "model": "retired-old-model"},
	})
	if errObj != nil || scTurnRes["accepted"] != true {
		t.Fatalf("sidechat turn.start with retired model failed: %#v err=%#v", scTurnRes, errObj)
	}
	h.readNotifUntil(func(n map[string]any) bool {
		return n["method"] == proxysdk.NotifyActivityUpdated &&
			n["params"].(map[string]any)["data"].(map[string]any)["kind"] == "model-reselect"
	}, 5*time.Second)
	h.readNotifUntil(func(n map[string]any) bool {
		return n["method"] == proxysdk.NotifyTurnCompleted &&
			n["params"].(map[string]any)["sessionId"] == "sc-1"
	}, 5*time.Second)

	closeSC, errObj := h.call(proxysdk.MethodSidechatClose, map[string]any{
		"sidechatId": "sc-1",
		"streamId":   scSnap["streamId"],
		"resumeRef":  resumeRef,
	})
	if errObj != nil || closeSC["ok"] != true {
		t.Fatalf("sidechat.close failed: %#v err=%#v", closeSC, errObj)
	}
	// Resuming a closed Side Chat must fail with SIDECHAT_UNAVAILABLE.
	_, resumeClosedErr := h.call(proxysdk.MethodSidechatResume, map[string]any{
		"sidechatId":      "sc-1",
		"parentSessionId": "s-1",
		"resumeRef":       resumeRef,
	})
	if resumeClosedErr == nil || resumeClosedErr["data"].(map[string]any)["domainCode"] != "SIDECHAT_UNAVAILABLE" {
		t.Fatalf("expected SIDECHAT_UNAVAILABLE resuming closed sidechat, got %#v", resumeClosedErr)
	}

	// Verify fresh Side Chat resume across a second proxy instance sharing dataDir.
	sc2Res, errObj := h.call(proxysdk.MethodSidechatCreate, map[string]any{
		"parentSessionId": "s-1",
		"parentStreamId":  streamID,
		"sidechatId":      "sc-2",
	})
	if errObj != nil {
		t.Fatalf("sidechat.create sc-2 failed: %#v", errObj)
	}
	sc2Ref := sc2Res["sidechat"].(map[string]any)["resumeRef"].(map[string]any)
	// Start a second proxy sharing the same dataDir (persistent sidechat key) and resume sc-2.
	hResume := startProxyServer(t, "normal", "secret-host-key", dataDir)
	_, _ = hResume.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	_, _ = hResume.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-1", "workspace": ws, "config": map[string]any{},
	})
	resumedSC2, errObj := hResume.call(proxysdk.MethodSidechatResume, map[string]any{
		"sidechatId":      "sc-2",
		"parentSessionId": "s-1",
		"resumeRef":       sc2Ref,
	})
	if errObj != nil || resumedSC2["sidechat"].(map[string]any)["id"] != "sc-2" {
		t.Fatalf("sidechat.resume across proxy restart failed: %#v err=%#v", resumedSC2, errObj)
	}
	_, _ = hResume.call(proxysdk.MethodShutdown, map[string]any{})

	// 8. Quota + Customization + Native List + Shutdown
	quotaRes, errObj := h.call(proxysdk.MethodAccountQuotaRead, map[string]any{
		"model":         "deepseek-flash",
		"provider":      "deepseek-official",
		"identityNonce": strings.Repeat("b", 64),
	})
	if errObj != nil || quotaRes["status"] != "ready" {
		t.Fatalf("account.quota.read failed: %#v err=%#v", quotaRes, errObj)
	}
	custList, errObj := h.call(proxysdk.MethodCustomizationList, map[string]any{"kind": "skill"})
	if errObj != nil || custList["status"] != "ok" {
		t.Fatalf("customization.list failed: %#v err=%#v", custList, errObj)
	}
	natList, errObj := h.call(proxysdk.MethodSessionNativeList, map[string]any{"limit": 10})
	if errObj != nil || len(natList["sessions"].([]any)) != 1 {
		t.Fatalf("session.native.list failed: %#v err=%#v", natList, errObj)
	}
	if _, errObj := h.call(proxysdk.MethodSessionClose, map[string]any{"sessionId": "s-1", "streamId": streamID}); errObj != nil {
		t.Fatalf("session.close failed: %#v", errObj)
	}
	if _, errObj := h.call(proxysdk.MethodShutdown, map[string]any{}); errObj != nil {
		t.Fatalf("shutdown failed: %#v", errObj)
	}
}

func TestE2EHostBindingAndTranslationIsolation(t *testing.T) {
	const key = "unit-test-binding-key"
	h := startProxyServer(t, "normal", key, t.TempDir())
	if _, errObj := h.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}); errObj != nil {
		t.Fatalf("initialize failed: %#v", errObj)
	}

	// Missing/invalid proof rejected fail-closed.
	_, errObj := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "s-bad-proof",
		"workspace":     map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}},
		"config":        map[string]any{},
		"nativeSession": map[string]any{"id": "nat-1", "history": "none", "hostBindingProof": "invalid"},
	})
	if errObj == nil || errObj["data"].(map[string]any)["domainCode"] != "RUNTIME_UNAVAILABLE" {
		t.Fatalf("expected RUNTIME_UNAVAILABLE for invalid proof, got %#v", errObj)
	}

	// Valid HMAC proof succeeds.
	proof := proxysdk.SignHostBinding(key, proxysdk.NativeSessionHostBinding{
		PluginID:        PluginID,
		SessionID:       "s-good-proof",
		NativeSessionID: "nat-1",
		CWD:             "/tmp",
	})
	res, errObj := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "s-good-proof",
		"workspace":     map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}},
		"config":        map[string]any{},
		"nativeSession": map[string]any{"id": "nat-1", "history": "none", "hostBindingProof": proof},
	})
	if errObj != nil || res["session"].(map[string]any)["nativeSession"].(map[string]any)["id"] != "nat-1" {
		t.Fatalf("expected valid proof attach to succeed, got %#v err=%#v", res, errObj)
	}

	// gian.translation=true rejects nativeSession and hostServices fail-closed.
	_, trErr1 := h.callRaw(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId":     "s-tr-1",
		"workspace":     map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}},
		"config":        map[string]any{},
		"nativeSession": map[string]any{"id": "nat-1", "history": "none", "hostBindingProof": proof},
	}, map[string]any{"gian": map[string]any{"translation": true}})
	if trErr1 == nil || trErr1["data"].(map[string]any)["domainCode"] != "CONFIG_VALUE_INVALID" {
		t.Fatalf("expected CONFIG_VALUE_INVALID for translation + nativeSession, got %#v", trErr1)
	}

	_, trErr2 := h.callRaw(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-tr-2",
		"workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}},
		"config":    map[string]any{"gian.translation": true},
		"hostServices": []map[string]any{{
			"id":        "gian",
			"protocol":  "mcp",
			"transport": map[string]any{"type": "streamable-http", "url": "http://127.0.0.1:19999/mcp"},
		}},
	}, nil)
	if trErr2 == nil || trErr2["data"].(map[string]any)["domainCode"] != "CONFIG_VALUE_INVALID" {
		t.Fatalf("expected CONFIG_VALUE_INVALID for translation + hostServices, got %#v", trErr2)
	}
}

func TestE2EApprovalRoundtripAndFailureAfterDelta(t *testing.T) {
	// Part A: Approval roundtrip + idempotency + conflict
	h := startProxyServer(t, "approval", "", t.TempDir())
	if _, errObj := h.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	}); errObj != nil {
		t.Fatalf("initialize failed: %#v", errObj)
	}
	sessRes, _ := h.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-appr", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	})
	streamID := sessRes["session"].(map[string]any)["streamId"].(string)
	_, errObj := h.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-appr", "streamId": streamID, "turnId": "t-appr",
		"input":  []map[string]any{{"type": "text", "text": "run bash"}},
		"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	})
	if errObj != nil {
		t.Fatalf("turn.start failed: %#v", errObj)
	}
	reqNotif := h.readNotifUntil(func(n map[string]any) bool {
		return n["method"] == proxysdk.NotifyInteractionRequested
	}, 5*time.Second)
	interID := reqNotif["params"].(map[string]any)["data"].(map[string]any)["interactionId"].(string)

	resp, errObj := h.call(proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": "s-appr", "streamId": streamID, "turnId": "t-appr",
		"responseId": "resp-1", "interactionId": interID, "actionId": "allow-once", "values": map[string]any{},
	})
	if errObj != nil || resp["accepted"] != true {
		t.Fatalf("interaction.respond failed: %#v err=%#v", resp, errObj)
	}
	// Idempotent retry
	resp2, errObj := h.call(proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": "s-appr", "streamId": streamID, "turnId": "t-appr",
		"responseId": "resp-1", "interactionId": interID, "actionId": "allow-once", "values": map[string]any{},
	})
	if errObj != nil || resp2["accepted"] != true {
		t.Fatalf("idempotent interaction.respond failed: %#v err=%#v", resp2, errObj)
	}
	// Conflict with different action
	_, conflictErr := h.call(proxysdk.MethodInteractionRespond, map[string]any{
		"sessionId": "s-appr", "streamId": streamID, "turnId": "t-appr",
		"responseId": "resp-1", "interactionId": interID, "actionId": "reject", "values": map[string]any{},
	})
	if conflictErr == nil || conflictErr["data"].(map[string]any)["domainCode"] != "CONFLICT" {
		t.Fatalf("expected CONFLICT on reused responseId, got %#v", conflictErr)
	}
	h.readNotifUntil(func(n map[string]any) bool {
		return n["method"] == proxysdk.NotifyTurnCompleted
	}, 5*time.Second)

	// Part B: Failure-after-delta closes open content/activity/step BEFORE turn.failed
	h2 := startProxyServer(t, "fail_after_delta", "", t.TempDir())
	_, _ = h2.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	s2, _ := h2.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-fail", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	})
	st2 := s2["session"].(map[string]any)["streamId"].(string)
	_, _ = h2.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-fail", "streamId": st2, "turnId": "t-fail",
		"input":  []map[string]any{{"type": "text", "text": "go"}},
		"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	})
	failNotif := h2.readNotifUntil(func(n map[string]any) bool {
		return n["method"] == proxysdk.NotifyTurnFailed
	}, 5*time.Second)
	errData := failNotif["params"].(map[string]any)["data"].(map[string]any)["error"].(map[string]any)
	if errData["domainCode"] != string(proxysdk.DomainRuntimeAuthRequired) {
		t.Fatalf("expected RUNTIME_AUTH_REQUIRED, got %#v", errData)
	}

	h2.mu.Lock()
	var contentClosedIdx, actCancelledIdx, stepFailedIdx, turnFailedIdx = -1, -1, -1, -1
	for i, n := range h2.notifs {
		m, _ := n["method"].(string)
		switch m {
		case proxysdk.NotifyContentCompleted:
			contentClosedIdx = i
		case proxysdk.NotifyActivityUpdated:
			if n["params"].(map[string]any)["data"].(map[string]any)["status"] == "cancelled" {
				actCancelledIdx = i
			}
		case proxysdk.NotifyStepUpdated:
			if n["params"].(map[string]any)["data"].(map[string]any)["status"] == "failed" {
				stepFailedIdx = i
			}
		case proxysdk.NotifyTurnFailed:
			turnFailedIdx = i
		}
	}
	h2.mu.Unlock()
	if contentClosedIdx < 0 || actCancelledIdx < 0 || stepFailedIdx < 0 ||
		!(contentClosedIdx < turnFailedIdx && actCancelledIdx < turnFailedIdx && stepFailedIdx < turnFailedIdx) {
		t.Fatalf("expected content/activity/step closed before turn.failed: content=%d act=%d step=%d fail=%d",
			contentClosedIdx, actCancelledIdx, stepFailedIdx, turnFailedIdx)
	}
}

func TestE2ERuntimeCrashInterruptErrorAndWedgedTimeout(t *testing.T) {
	// 1. Mid-turn crash terminalizes turn cleanly.
	hCrash := startProxyServer(t, "crash_mid_turn", "", t.TempDir())
	_, _ = hCrash.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	sc, _ := hCrash.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-crash", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	})
	stc := sc["session"].(map[string]any)["streamId"].(string)
	_, _ = hCrash.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-crash", "streamId": stc, "turnId": "t-crash",
		"input":  []map[string]any{{"type": "text", "text": "boom"}},
		"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	})
	hCrash.readNotifUntil(func(n map[string]any) bool {
		return n["method"] == proxysdk.NotifyTurnFailed
	}, 5*time.Second)

	// 2. turn.interrupt error is propagated (never falsely reported accepted).
	hInt := startProxyServer(t, "interrupt_fail", "", t.TempDir())
	_, _ = hInt.call(proxysdk.MethodInitialize, map[string]any{
		"protocol": map[string]any{"name": "gian.proxy", "versions": []string{"2.3"}},
		"host":     map[string]any{"name": "test-host", "version": "0.8.0"},
	})
	si, _ := hInt.call(proxysdk.MethodSessionCreate, map[string]any{
		"sessionId": "s-int", "workspace": map[string]any{"cwd": "/tmp", "roots": []string{"/tmp"}}, "config": map[string]any{},
	})
	sti := si["session"].(map[string]any)["streamId"].(string)
	_, _ = hInt.call(proxysdk.MethodTurnStart, map[string]any{
		"sessionId": "s-int", "streamId": sti, "turnId": "t-int",
		"input":  []map[string]any{{"type": "text", "text": "hold"}},
		"config": map[string]any{"provider": "deepseek-official", "model": "deepseek-flash"},
	})
	_, intErr := hInt.call(proxysdk.MethodTurnInterrupt, map[string]any{
		"sessionId": "s-int", "streamId": sti, "turnId": "t-int",
	})
	if intErr == nil {
		t.Fatal("expected turn.interrupt to fail when bridge rejects stop")
	}

	// 3. Wedged child respects RPC timeout & Stop cleans up PGID without hanging.
	bc := startTestBridge(t, "wedged_stdin")
	if _, err := bc.Ready(context.Background()); err != nil {
		t.Fatalf("wedged bridge Ready failed: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	_, err := bc.Request(ctx, "catalog.list", map[string]any{}, 200*time.Millisecond)
	if err == nil {
		t.Fatal("expected timeout/cancel error against wedged bridge")
	}
	if err := bc.Stop(); err != nil {
		t.Fatalf("Stop on wedged bridge failed: %v", err)
	}
}

func TestBootstrapServerE2E(t *testing.T) {
	var out bytes.Buffer
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":"1","method":"initialize","params":{"protocol":{"name":"gian.proxy","versions":["2.2"]},"host":{"name":"test","version":"1"}}}`,
		`{"jsonrpc":"2.0","id":"2","method":"runtime.discover","params":{}}`,
		`{"jsonrpc":"2.0","id":"3","method":"shutdown","params":{}}`,
	}, "\n") + "\n"
	err := proxysdk.ServeRuntimeBootstrap(context.Background(), proxysdk.RuntimeBootstrapConfig{
		PluginID:      PluginID,
		PluginName:    PluginName,
		PluginVersion: PluginVersion,
		ProcessScope:  proxysdk.ProcessScopeShared,
		Discover:      func(ctx context.Context) (proxysdk.RuntimeDiscoverResult, error) { return Discover(ctx, os.Getenv) },
		Probe: func(ctx context.Context, path string) (proxysdk.RuntimeProbeResult, error) {
			return Probe(ctx, path, os.Getenv)
		},
		InstallPlan: PlanInstall,
		Input:       strings.NewReader(in),
		Output:      &out,
	})
	if err != nil {
		t.Fatalf("bootstrap failed: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected 3 bootstrap responses, got %d: %s", len(lines), out.String())
	}
	var _ = exec.ErrNotFound
}
