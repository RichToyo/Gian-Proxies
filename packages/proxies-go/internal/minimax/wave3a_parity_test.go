package minimax

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func TestWave3aMCodeProcess(t *testing.T) {
	if os.Getenv("FAKE_MCODE_W3A") != "1" {
		return
	}
	defer os.Exit(0)
	must := func(v bool) {
		if !v {
			os.Exit(2)
		}
	}
	enc, dec := json.NewEncoder(os.Stdout), json.NewDecoder(os.Stdin)
	send := func(o object) { o["jsonrpc"] = "2.0"; must(enc.Encode(o) == nil) }
	const sid = "native-w3a"
	const forkedSID = "native-w3a-fork-1"
	var activePromptID any
	var activeSID string
	updateFor := func(sessionID string, data object) {
		send(object{"method": "session/update", "params": object{"sessionId": sessionID, "update": data}})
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
			send(object{"id": id, "error": object{"code": code, "message": "err"}})
		}
		switch f["method"] {
		case "initialize":
			sessionCaps := object{"list": object{}, "resume": object{}}
			if os.Getenv("ENABLE_FORK") == "1" {
				sessionCaps["fork"] = object{}
			}
			agentCaps := object{
				"mcpCapabilities":     object{"http": true},
				"loadSession":         true,
				"sessionCapabilities": sessionCaps,
				"promptCapabilities":  object{"image": os.Getenv("ENABLE_IMAGE") == "1"},
			}
			reply(object{
				"protocolVersion":   1,
				"agentInfo":         object{"name": "minimax-code", "version": runtimeVersion},
				"authMethods":       []object{{"id": "minimax-code-login"}},
				"agentCapabilities": agentCaps,
				"_meta":             object{"minimax-code/extensions": object{"methods": []string{steerMethod, btwMethod}}},
			})
		case "session/new":
			updateFor(sid, object{
				"sessionUpdate": "available_commands_update",
				"availableCommands": []object{
					{"name": "compact", "description": "Compact context", "input": object{"hint": "focus"}},
					{"name": "/btw", "description": "Duplicate btw ignored"},
					{"name": "/review", "description": "Review code with Bearer sk-secret12345678901234"},
				},
			})
			reply(fakeCatalog(sid, "base"))
		case "session/load":
			must(params["sessionId"] == sid)
			// Emit load-time history notifications BEFORE replying to session/load (while s.turn == nil!).
			updateFor(sid, object{"sessionUpdate": "user_message_chunk", "content": object{"type": "text", "text": "loaded user prompt"}})
			updateFor(sid, object{"sessionUpdate": "agent_thought_chunk", "content": object{"type": "text", "text": "loaded thought"}})
			updateFor(sid, object{"sessionUpdate": "agent_message_chunk", "content": object{"type": "text", "text": "loaded answer"}})
			updateFor(sid, object{
				"sessionUpdate": "tool_call",
				"toolCallId":    "hist-edit-1",
				"title":         "Edit file",
				"status":        "completed",
				"content": []object{{
					"type":    "diff",
					"path":    "config.txt",
					"oldText": "line1\n",
					"newText": "line1\nAPI_KEY=sk-histsecret12345678901234\n",
				}},
			})
			reply(fakeCatalog(sid, "base"))
		case "session/fork":
			must(params["sessionId"] == sid && os.Getenv("ENABLE_FORK") == "1")
			reply(fakeCatalog(forkedSID, "base"))
		case "session/prompt":
			targetSID, _ := params["sessionId"].(string)
			activePromptID = id
			activeSID = targetSID
			blocks, _ := params["prompt"].([]any)
			firstBlock, _ := blocks[0].(map[string]any)
			txt, _ := firstBlock["text"].(string)
			switch {
			case txt == "steer-flow":
				updateFor(targetSID, object{"sessionUpdate": "agent_message_chunk", "content": object{"type": "text", "text": "before steer"}})
			case txt == "steer-reject":
				updateFor(targetSID, object{"sessionUpdate": "agent_message_chunk", "content": object{"type": "text", "text": "part-1"}})
			case txt == "diff-flow":
				updateFor(targetSID, object{
					"sessionUpdate": "tool_call",
					"toolCallId":    "edit-1",
					"title":         "Edit main.go",
					"status":        "in_progress",
				})
				updateFor(targetSID, object{
					"sessionUpdate": "tool_call_update",
					"toolCallId":    "edit-1",
					"status":        "completed",
					"content": []object{{
						"type":    "diff",
						"path":    "main.go",
						"oldText": "const token = \"old\"\n",
						"newText": "const token = \"Bearer super-secret-diff-token-999\"\n",
					}},
				})
				reply(object{"stopReason": "end_turn"})
			case txt == "image-check":
				must(len(blocks) == 2)
				imgBlk, _ := blocks[1].(map[string]any)
				must(imgBlk["type"] == "image" && imgBlk["mimeType"] == "image/png" && imgBlk["data"] != "")
				updateFor(targetSID, object{"sessionUpdate": "agent_message_chunk", "content": object{"type": "text", "text": "saw png"}})
				reply(object{"stopReason": "end_turn"})
			default:
				updateFor(targetSID, object{"sessionUpdate": "agent_message_chunk", "content": object{"type": "text", "text": "reply:" + targetSID + ":" + txt}})
				reply(object{"stopReason": "end_turn"})
			}
		case steerMethod:
			if params["text"] == "reject-me" {
				reject(-32602)
				updateFor(activeSID, object{"sessionUpdate": "agent_message_chunk", "content": object{"type": "text", "text": "-still-part-1"}})
				send(object{"id": activePromptID, "result": object{"stopReason": "end_turn"}})
				continue
			}
			reply(object{"mode": "steered", "turnId": "acp-turn-steered"})
			// Immediately emit post-steer text right after steer reply to exercise reader race safety.
			updateFor(activeSID, object{"sessionUpdate": "agent_message_chunk", "content": object{"type": "text", "text": "after steer"}})
			send(object{"id": activePromptID, "result": object{"stopReason": "end_turn"}})
		case "session/set_config_option", "session/set_mode", "session/close":
			reply(object{})
		default:
			reject(-32601)
		}
	}
}

func fakeW3A(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, k := range []string{"HOME", sdk.AgentHomeEnv} {
		t.Setenv(k, dir)
	}
	for _, k := range []string{"MCODE_REGION", "MCODE_PROVIDER_API_KEY", "GIAN_AGENT_CUSTOM_ARGS"} {
		t.Setenv(k, "")
	}
	t.Setenv("FAKE_MCODE_W3A", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "mcode")
	if err := os.WriteFile(bin, []byte(fmt.Sprintf("#!/bin/sh\nexec '%s' -test.run=^TestWave3aMCodeProcess$ -- \"$@\"\n", strings.ReplaceAll(exe, "'", "'\\''"))), 0700); err != nil {
		t.Fatal(err)
	}
	return bin
}

func setupW3A(t *testing.T, bin string) (*harness, sdk.InitializeResult) {
	t.Helper()
	h := &harness{T: t, events: make(chan event, 512)}
	h.p = NewProxy(bin, func(method string, v any) {
		if data, ok := v.(sdk.TurnNotificationParams); ok {
			h.events <- event{method, data}
		}
	})
	t.Cleanup(func() { h.p.Close() })
	res := h.call("initialize", object{"protocol": object{"name": "gian.proxy", "versions": []string{"2.3", "2.2"}}}).(sdk.InitializeResult)
	return h, res
}

func TestWave3a_AvailableCommandsAndMultimodalImage(t *testing.T) {
	// 1x1 valid PNG bytes.
	pngBytes, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mNk+A8AAQUBAScY42YAAAAASUVORK5CYII=")

	t.Run("image_supported_and_available_commands_retain_btw", func(t *testing.T) {
		t.Setenv("ENABLE_IMAGE", "1")
		h, initRes := setupW3A(t, fakeW3A(t))
		if initRes.Capabilities[sdk.CapInputLocalImage] != 1 || initRes.Capabilities[sdk.CapEventDiff] != 1 || initRes.Capabilities[sdk.CapSessionReplay] != 1 {
			t.Fatalf("unexpected capabilities: %+v", initRes.Capabilities)
		}
		if initRes.Capabilities[sdk.CapSessionFork] != 0 {
			t.Fatalf("fork must not be advertised when sessionCapabilities.fork is absent")
		}
		sess := h.call("session.create", createParams("", false)).(sdk.SessionResult).Session
		h.stream = sess.StreamID

		cat := h.call("catalog.list", object{}).(sdk.CatalogResult)
		if len(cat.SlashCommands) != 3 {
			t.Fatalf("expected /btw + 2 dynamic commands, got %+v", cat.SlashCommands)
		}
		if cat.SlashCommands[0].Name != "/btw" || cat.SlashCommands[0].Source != "builtin" {
			t.Fatalf("expected builtin /btw first, got %+v", cat.SlashCommands[0])
		}
		if cat.SlashCommands[1].Name != "/compact" || cat.SlashCommands[1].ArgHints[0].Placeholder != "focus" {
			t.Fatalf("unexpected /compact: %+v", cat.SlashCommands[1])
		}
		if cat.SlashCommands[2].Name != "/review" || strings.Contains(cat.SlashCommands[2].Description, "sk-secret") {
			t.Fatalf("unexpected or unredacted /review: %+v", cat.SlashCommands[2])
		}
		hasLocalImg := false
		for _, inp := range cat.Input {
			if inp.Type == "localImage" {
				hasLocalImg = true
			}
		}
		if !hasLocalImg {
			t.Fatalf("expected localImage input descriptor in catalog: %+v", cat.Input)
		}

		// Valid PNG image turn succeeds.
		imgPath := filepath.Join(t.TempDir(), "sample.png")
		if err := os.WriteFile(imgPath, pngBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		h.call("turn.start", sdk.TurnStartParams{
			SessionID: "s", StreamID: h.stream, TurnID: "t-img",
			Input: []sdk.InputItem{
				{Type: "text", Text: "image-check"},
				{Type: "localImage", Path: imgPath},
			},
		})
		h.next("turn.started")
		if d := h.next("content.delta").params.Data.(sdk.ContentDeltaData); d.Delta != "saw png" {
			t.Fatalf("unexpected image reply: %+v", d)
		}
		h.next("content.completed")
		h.next("turn.completed")

		// Invalid MIME rejected cleanly.
		_, err := h.request("turn.start", sdk.TurnStartParams{
			SessionID: "s", StreamID: h.stream, TurnID: "t-bad-mime",
			Input: []sdk.InputItem{{Type: "localImage", Path: imgPath, Mime: "text/html"}},
		})
		if e, ok := err.(*sdk.DomainError); !ok || e.Code != sdk.DomainConfigValueInvalid {
			t.Fatalf("expected CONFIG_VALUE_INVALID for text/html MIME, got %v", err)
		}

		// Calling session.fork when unadvertised returns CAPABILITY_NOT_SUPPORTED.
		_, err = h.request("session.fork", sdk.SessionForkParams{
			SourceSessionID: "s", SourceStreamID: h.stream, SessionID: "s-fork",
			Anchor: sdk.ForkAnchor{Type: "head"},
		})
		if e, ok := err.(*sdk.DomainError); !ok || e.Code != sdk.DomainCapabilityNotSupported {
			t.Fatalf("expected CAPABILITY_NOT_SUPPORTED for fork, got %v", err)
		}
	})

	t.Run("image_unsupported_returns_capability_not_supported", func(t *testing.T) {
		t.Setenv("ENABLE_IMAGE", "0")
		h, initRes := setupW3A(t, fakeW3A(t))
		if initRes.Capabilities[sdk.CapInputLocalImage] != 0 {
			t.Fatalf("unexpected CapInputLocalImage when promptCapabilities.image is false")
		}
		sess := h.call("session.create", createParams("", false)).(sdk.SessionResult).Session
		h.stream = sess.StreamID

		imgPath := filepath.Join(t.TempDir(), "sample.png")
		_ = os.WriteFile(imgPath, pngBytes, 0o600)
		_, err := h.request("turn.start", sdk.TurnStartParams{
			SessionID: "s", StreamID: h.stream, TurnID: "t-no-img",
			Input: []sdk.InputItem{{Type: "localImage", Path: imgPath}},
		})
		if e, ok := err.(*sdk.DomainError); !ok || e.Code != sdk.DomainCapabilityNotSupported {
			t.Fatalf("expected CAPABILITY_NOT_SUPPORTED when image unsupported, got %v", err)
		}
	})
}

func TestWave3a_DiffReplayAndFork(t *testing.T) {
	t.Setenv("ENABLE_FORK", "1")
	h, initRes := setupW3A(t, fakeW3A(t))
	if initRes.Capabilities[sdk.CapSessionFork] != 1 || initRes.Capabilities[sdk.CapSessionReplay] != 1 || initRes.Capabilities[sdk.CapEventDiff] != 1 {
		t.Fatalf("expected fork/replay/diff caps, got %+v", initRes.Capabilities)
	}

	// 1. Load session via session/load (History: "replay") -> collects notifications while s.turn == nil!
	createIn := sdk.SessionCreateParams{
		SessionID:     "s",
		Workspace:     sdk.WorkspaceDescriptor{CWD: os.Getenv("HOME")},
		NativeSession: &sdk.NativeSessionRef{ID: "native-w3a", History: "replay"},
	}
	sess := h.call("session.create", createIn).(sdk.SessionResult).Session
	h.stream = sess.StreamID

	// Verify paginated session.replay returns all loaded events with redacted diff.
	var allEvents []sdk.ReplayEvent
	var cursor *string
	for {
		page := h.call("session.replay", sdk.SessionReplayParams{
			SessionID: "s", StreamID: h.stream, Cursor: cursor, Limit: 2,
		}).(sdk.SessionReplayResult)
		allEvents = append(allEvents, page.Events...)
		if page.NextCursor == nil {
			break
		}
		cursor = page.NextCursor
	}
	if len(allEvents) < 6 {
		t.Fatalf("expected loaded history events collected during session/load, got %d: %+v", len(allEvents), allEvents)
	}
	rawReplay, _ := json.Marshal(allEvents)
	if !strings.Contains(string(rawReplay), "loaded user prompt") ||
		!strings.Contains(string(rawReplay), "loaded answer") ||
		!strings.Contains(string(rawReplay), sdk.NotifyDiffUpdated) {
		t.Fatalf("missing expected replayed events: %s", string(rawReplay))
	}
	if strings.Contains(string(rawReplay), "sk-histsecret") {
		t.Fatalf("replayed diff leaked secret: %s", string(rawReplay))
	}

	// 2. Live turn emits redacted diff.updated.
	h.start("diff-flow", nil)
	h.next("activity.updated") // running
	h.next("activity.updated") // succeeded
	diffEv := h.next("diff.updated").params.Data.(sdk.DiffUpdatedData)
	if diffEv.DiffID != "diff:edit-1" || len(diffEv.Files) != 1 || diffEv.Files[0].Path != "main.go" {
		t.Fatalf("unexpected diff event: %+v", diffEv)
	}
	if strings.Contains(diffEv.Diff, "super-secret-diff-token-999") || !strings.Contains(diffEv.Diff, sdk.RedactedPlaceholder) {
		t.Fatalf("diff was not properly redacted: %q", diffEv.Diff)
	}
	h.next("turn.completed")

	// 3. session.fork creates child session, clones/rebinds replay, and supports idempotency.
	forkParams := sdk.SessionForkParams{
		SourceSessionID: "s",
		SourceStreamID:  h.stream,
		SessionID:       "s-child",
		Anchor:          sdk.ForkAnchor{Type: "head"},
	}
	forkRes := h.call("session.fork", forkParams).(sdk.SessionForkResult)
	if forkRes.Session.ID != "s-child" || forkRes.Session.NativeSession.ID != "native-w3a-fork-1" || forkRes.Origin.SessionID != "s" {
		t.Fatalf("unexpected fork result: %+v", forkRes)
	}
	// Idempotent retry returns same result.
	forkAgain := h.call("session.fork", forkParams).(sdk.SessionForkResult)
	if forkAgain.Session.StreamID != forkRes.Session.StreamID {
		t.Fatalf("fork idempotency failed: %+v vs %+v", forkAgain, forkRes)
	}
	// Child session has rebound replay log.
	childRep := h.call("session.replay", sdk.SessionReplayParams{
		SessionID: "s-child", StreamID: forkRes.Session.StreamID,
	}).(sdk.SessionReplayResult)
	if len(childRep.Events) == 0 || childRep.Events[0].SessionID != "s-child" {
		t.Fatalf("expected rebound child replay events, got %+v", childRep)
	}
}

func TestWave3a_SteerSplitsAssistantContentID(t *testing.T) {
	h, _ := setupW3A(t, fakeW3A(t))
	sess := h.call("session.create", createParams("", false)).(sdk.SessionResult).Session
	h.stream = sess.StreamID

	// 1. Accepted steer MUST close the open assistant content item and allocate a fresh contentID for post-steer text.
	h.start("steer-flow", nil)
	preDelta := h.next("content.delta").params.Data.(sdk.ContentDeltaData)
	if preDelta.Delta != "before steer" || preDelta.ContentID == "" {
		t.Fatalf("unexpected pre-steer delta: %+v", preDelta)
	}
	h.call("turn.steer", sdk.TurnSteerParams{
		SessionID: "s", StreamID: h.stream, TurnID: "t",
		Input: []sdk.InputItem{{Type: "text", Text: "pivot now"}},
	})
	preDone := h.next("content.completed").params.Data.(sdk.ContentCompletedData)
	if preDone.ContentID != preDelta.ContentID || preDone.Content != "before steer" {
		t.Fatalf("expected pre-steer content.completed with same ID %q, got %+v", preDelta.ContentID, preDone)
	}
	postDelta := h.next("content.delta").params.Data.(sdk.ContentDeltaData)
	if postDelta.ContentID == "" || postDelta.ContentID == preDelta.ContentID || postDelta.Delta != "after steer" {
		t.Fatalf("expected post-steer delta with FRESH contentID != %q, got %+v", preDelta.ContentID, postDelta)
	}
	postDone := h.next("content.completed").params.Data.(sdk.ContentCompletedData)
	if postDone.ContentID != postDelta.ContentID || postDone.Content != "after steer" {
		t.Fatalf("unexpected post-steer completion: %+v", postDone)
	}
	h.next("turn.completed")

	// 2. Rejected steer (-32602) MUST NOT split the open content item.
	h.call("turn.start", sdk.TurnStartParams{
		SessionID: "s", StreamID: h.stream, TurnID: "t2",
		Input: []sdk.InputItem{{Type: "text", Text: "steer-reject"}},
	})
	h.next("turn.started")
	d1 := h.next("content.delta").params.Data.(sdk.ContentDeltaData)
	_, err := h.request("turn.steer", sdk.TurnSteerParams{
		SessionID: "s", StreamID: h.stream, TurnID: "t2",
		Input: []sdk.InputItem{{Type: "text", Text: "reject-me"}},
	})
	if err == nil {
		t.Fatalf("expected steer rejection")
	}
	d2 := h.next("content.delta").params.Data.(sdk.ContentDeltaData)
	if d2.ContentID != d1.ContentID {
		t.Fatalf("rejected steer must keep same contentID %q, got %q", d1.ContentID, d2.ContentID)
	}
	done := h.next("content.completed").params.Data.(sdk.ContentCompletedData)
	if done.ContentID != d1.ContentID || done.Content != "part-1-still-part-1" {
		t.Fatalf("unexpected merged completion after rejected steer: %+v", done)
	}
	h.next("turn.completed")
}
