package minimax

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	// Keep raw image payloads well under the 16 MiB ACP NDJSON frame limit
	// after base64 expansion (~1.33x overhead).
	maxImageBytes = 10 << 20
)

var allowedImageMimes = map[string]bool{
	"image/png":  true,
	"image/jpeg": true,
	"image/gif":  true,
	"image/webp": true,
}

type toolCall struct {
	title string
	input any
}

type sessionUpdatePayload struct {
	SessionUpdate, ToolCallID, Title, Status, CurrentModeID string
	Content, RawInput, RawOutput, Result                    json.RawMessage
	Used, Size                                              int64
	Entries                                                 []struct{ Content, Status string }
	AvailableCommands                                       []any `json:"availableCommands"`
}

type turn struct {
	scope           sdk.TurnScope
	cancelled, btw  bool
	steering        bool
	steerUpdates    []sessionUpdatePayload
	pendingFinish   *acp.CallOutcome
	pending         map[string]*interaction
	tools           map[string]toolCall
	diffs           map[string][]diffItem
	contentID, kind string
	text            strings.Builder
}

type replayCollector struct {
	conn           *connection
	sessionID      string
	replayStreamID string
	events         []sdk.ReplayEvent
	turnSeq        int
	curTurnID      string
	curUserText    string
	lastWasUser    bool
	curReasoning   string
	curText        string
	tools          map[string]toolCall
	diffs          map[string][]diffItem
}

func newReplayCollector(c *connection, sessionID, replayStreamID string) *replayCollector {
	return &replayCollector{
		conn:           c,
		sessionID:      sessionID,
		replayStreamID: replayStreamID,
		tools:          map[string]toolCall{},
		diffs:          map[string][]diffItem{},
	}
}

func (rc *replayCollector) appendEvent(method string, data any) {
	if rc.curTurnID == "" {
		rc.turnSeq++
		rc.curTurnID = fmt.Sprintf("history-turn-%d", rc.turnSeq)
	}
	rc.events = append(rc.events, sdk.ReplayEvent{
		Method:         method,
		EventID:        sdk.NewUUID(),
		SessionID:      rc.sessionID,
		ReplayStreamID: rc.replayStreamID,
		Sequence:       len(rc.events) + 1,
		SourceTurnID:   rc.curTurnID,
		EmittedAt:      now(),
		Data:           data,
	})
}

func (rc *replayCollector) flushUser() {
	if rc.curUserText != "" {
		if strings.TrimSpace(rc.curUserText) != "" {
			rc.appendEvent(sdk.NotifyInputRecorded, sdk.InputRecordedData{
				Input: []sdk.InputItem{{Type: "text", Text: rc.curUserText}},
			})
		}
		rc.curUserText = ""
	}
	rc.lastWasUser = false
}

func (rc *replayCollector) flushAssistant() {
	rc.flushUser()
	if rc.curReasoning != "" {
		rc.appendEvent(sdk.NotifyContentCompleted, sdk.ContentCompletedData{
			ContentID: sdk.NewUUID(),
			Kind:      "reasoning",
			Content:   rc.curReasoning,
		})
		rc.curReasoning = ""
	}
	if rc.curText != "" {
		rc.appendEvent(sdk.NotifyContentCompleted, sdk.ContentCompletedData{
			ContentID: sdk.NewUUID(),
			Kind:      "text",
			Format:    "markdown",
			Content:   rc.curText,
		})
		rc.curText = ""
	}
	rc.tools = map[string]toolCall{}
	rc.diffs = map[string][]diffItem{}
}

func (rc *replayCollector) record(raw json.RawMessage) {
	var u struct {
		SessionUpdate, ToolCallID, Title, Status string
		Content, RawInput, RawOutput, Result     json.RawMessage
		Entries                                  []struct{ Content, Status string }
	}
	if json.Unmarshal(raw, &u) != nil {
		return
	}
	switch u.SessionUpdate {
	case "user_message_chunk":
		if !rc.lastWasUser {
			if rc.curTurnID != "" {
				rc.flushAssistant()
				rc.appendEvent(sdk.NotifyTurnCompleted, sdk.TurnCompletedData{StopReason: "completed"})
			}
			rc.turnSeq++
			rc.curTurnID = fmt.Sprintf("history-turn-%d", rc.turnSeq)
			rc.appendEvent(sdk.NotifyTurnStarted, object{})
		}
		var block struct{ Type, Text string }
		if json.Unmarshal(u.Content, &block) == nil && block.Type == "text" {
			rc.curUserText += block.Text
		}
		rc.lastWasUser = true
	case "agent_thought_chunk":
		rc.flushUser()
		var block struct{ Type, Text string }
		if json.Unmarshal(u.Content, &block) == nil && block.Type == "text" {
			rc.curReasoning += block.Text
		}
	case "agent_message_chunk":
		rc.flushUser()
		var block struct{ Type, Text string }
		if json.Unmarshal(u.Content, &block) == nil && block.Type == "text" {
			rc.curText += block.Text
		}
	case "tool_call", "tool_call_update":
		if u.ToolCallID == "" {
			return
		}
		rc.flushUser()
		call := rc.tools[u.ToolCallID]
		if u.Title != "" {
			call.title = sdk.TruncateUTF8Bytes(sdk.RedactSensitiveText(u.Title), 4096)
		}
		if call.title == "" {
			call.title = "Tool"
		}
		if input := sdk.ToolPreview(u.RawInput); input != nil {
			call.input = input
		}
		output := sdk.ToolPreview(u.RawOutput)
		if output == nil {
			output = sdk.ToolPreview(u.Result)
		}
		if output == nil {
			output = sdk.ToolPreview(u.Content)
		}
		if diffs := extractDiffItems(u.Content); len(diffs) > 0 {
			rc.diffs[u.ToolCallID] = append(rc.diffs[u.ToolCallID], diffs...)
		}
		status := "running"
		switch u.Status {
		case "completed":
			status = "succeeded"
		case "failed", "cancelled":
			status = u.Status
		}
		if status == "running" {
			rc.tools[u.ToolCallID] = call
		} else {
			delete(rc.tools, u.ToolCallID)
		}
		data := object{"name": call.title}
		if call.input != nil {
			data["input"] = call.input
		}
		if output != nil {
			data["output"] = output
		}
		rc.appendEvent(sdk.NotifyActivityUpdated, sdk.ActivityUpdatedData{
			ActivityID:   u.ToolCallID,
			Kind:         "tool",
			Title:        call.title,
			Status:       status,
			Presentation: sdk.ActivityPresentation{Type: "tool", Data: data},
		})
		if status == "succeeded" {
			if pending := rc.diffs[u.ToolCallID]; len(pending) > 0 {
				delete(rc.diffs, u.ToolCallID)
				if diffData, ok := buildDiffUpdated(u.ToolCallID, pending); ok {
					rc.appendEvent(sdk.NotifyDiffUpdated, diffData)
				}
			}
		} else if status == "failed" || status == "cancelled" {
			delete(rc.diffs, u.ToolCallID)
		}
	case "plan":
		rc.flushUser()
		steps := []sdk.PlanStep{}
		for i, e := range u.Entries {
			if i >= 256 {
				break
			}
			steps = append(steps, sdk.PlanStep{ID: strconv.Itoa(i + 1), Text: sdk.TruncateUTF8Bytes(e.Content, 4096), Status: e.Status})
		}
		rc.appendEvent(sdk.NotifyPlanUpdated, sdk.PlanUpdatedData{PlanID: rc.curTurnID, Title: "Plan", Steps: steps})
	}
}

func (rc *replayCollector) finish() []sdk.ReplayEvent {
	if rc.curTurnID != "" {
		rc.flushAssistant()
		rc.appendEvent(sdk.NotifyTurnCompleted, sdk.TurnCompletedData{StopReason: "completed"})
	}
	return rc.events
}

func (p *Proxy) appendReplayLocked(s *session, sourceTurnID, method string, data any) {
	if s == nil {
		return
	}
	if s.replayStreamID == "" {
		s.replayStreamID = sdk.NewUUID()
	}
	s.replayLog = append(s.replayLog, sdk.ReplayEvent{
		Method:         method,
		EventID:        sdk.NewUUID(),
		SessionID:      s.id,
		ReplayStreamID: s.replayStreamID,
		Sequence:       len(s.replayLog) + 1,
		SourceTurnID:   sourceTurnID,
		EmittedAt:      now(),
		Data:           data,
	})
}

func inputText(items []sdk.InputItem) (string, error) {
	var parts []string
	for _, item := range items {
		if item.Type != "text" {
			return "", sdk.ErrCapabilityNotSupported("MiniMax Code accepts text input.")
		}
		parts = append(parts, item.Text)
	}
	text := strings.Join(parts, "\n")
	if strings.TrimSpace(text) == "" {
		return "", invalid("Empty text input.")
	}
	return text, nil
}

func normalizeImageMime(explicit, path string, data []byte) (string, error) {
	if m := strings.TrimSpace(explicit); m != "" {
		if semi := strings.IndexByte(m, ';'); semi >= 0 {
			m = m[:semi]
		}
		m = strings.ToLower(strings.TrimSpace(m))
		if m == "image/jpg" {
			m = "image/jpeg"
		}
		if !allowedImageMimes[m] {
			return "", sdk.ErrConfigValueInvalid("Unsupported image MIME type.")
		}
		return m, nil
	}
	switch strings.ToLower(filepath.Ext(path)) {
	case ".png":
		return "image/png", nil
	case ".jpg", ".jpeg":
		return "image/jpeg", nil
	case ".gif":
		return "image/gif", nil
	case ".webp":
		return "image/webp", nil
	}
	detected := strings.ToLower(http.DetectContentType(data))
	if semi := strings.IndexByte(detected, ';'); semi >= 0 {
		detected = strings.TrimSpace(detected[:semi])
	}
	if allowedImageMimes[detected] {
		return detected, nil
	}
	return "", sdk.ErrConfigValueInvalid("Unsupported image MIME type.")
}

func buildPromptBlocks(items []sdk.InputItem, supportsImage bool) ([]object, string, bool, error) {
	blocks := make([]object, 0, len(items))
	var texts []string
	hasNonText := false
	remaining := int64(maxImageBytes)

	for _, item := range items {
		switch item.Type {
		case "text":
			texts = append(texts, item.Text)
		case "localImage":
			hasNonText = true
			if !supportsImage {
				return nil, "", false, sdk.ErrCapabilityNotSupported("MiniMax Code runtime does not advertise image input.")
			}
			if item.Path == "" || !filepath.IsAbs(item.Path) || strings.ContainsRune(item.Path, 0) {
				return nil, "", false, sdk.ErrConfigValueInvalid("localImage path must be an absolute file path.")
			}
			info, err := os.Stat(item.Path)
			if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > remaining {
				return nil, "", false, sdk.ErrConfigValueInvalid("localImage must be a readable non-empty image within the size limit.")
			}
			f, err := os.Open(item.Path)
			if err != nil {
				return nil, "", false, sdk.ErrConfigValueInvalid("Failed to open localImage.")
			}
			rawBytes, rerr := io.ReadAll(io.LimitReader(f, remaining+1))
			_ = f.Close()
			if rerr != nil || len(rawBytes) == 0 || int64(len(rawBytes)) > remaining {
				return nil, "", false, sdk.ErrConfigValueInvalid("localImage exceeds the allowed size limit.")
			}
			mime, merr := normalizeImageMime(item.Mime, item.Path, rawBytes)
			if merr != nil {
				return nil, "", false, merr
			}
			remaining -= int64(len(rawBytes))
			blocks = append(blocks, object{
				"type":     "image",
				"data":     base64.StdEncoding.EncodeToString(rawBytes),
				"mimeType": mime,
			})
		default:
			return nil, "", false, sdk.ErrCapabilityNotSupported("Unsupported MiniMax Code input type.")
		}
	}

	joined := strings.Join(texts, "\n")
	if strings.TrimSpace(joined) != "" {
		blocks = append([]object{{"type": "text", "text": joined}}, blocks...)
	}
	if len(blocks) == 0 {
		return nil, "", false, invalid("Empty turn input.")
	}
	return blocks, joined, !hasNonText, nil
}

func (p *Proxy) start(ctx context.Context, in sdk.TurnStartParams) (any, error) {
	s, err := p.lookup(in.SessionID, in.StreamID)
	if err != nil {
		return nil, err
	}
	if in.TurnID == "" {
		return nil, invalid("Missing turn ID.")
	}
	promptBlocks, text, textOnly, err := buildPromptBlocks(in.Input, s.conn.supportsImage())
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	busy := s.turn != nil
	stale := s.state == "stale"
	p.mu.Unlock()
	if stale {
		return nil, sdk.ErrSessionStale("")
	}
	if busy {
		return nil, sdk.ErrSessionBusy("", true)
	}
	t := &turn{
		scope:   sdk.TurnScope{SessionID: s.id, StreamID: s.stream, TurnID: in.TurnID, SourceTurnID: in.TurnID},
		pending: map[string]*interaction{},
		tools:   map[string]toolCall{},
		diffs:   map[string][]diffItem{},
	}
	method := "session/prompt"
	params := object{"sessionId": s.native, "prompt": promptBlocks}
	if textOnly {
		if question, ok := strings.CutPrefix(text, "/btw "); ok && s.conn.extension(btwMethod) {
			if strings.TrimSpace(question) == "" {
				return nil, invalid("Missing side question.")
			}
			t.btw = true
			method = btwMethod
			params = object{"sessionId": s.native, "question": question}
		}
	}
	if err := p.apply(ctx, s, in.Config); err != nil {
		return nil, err
	}

	// Dispatch only enqueues. Holding the same lock as the reader and reverse
	// callbacks through publication prevents even a synchronous first chunk or
	// permission request from overtaking turn.started.
	p.mu.Lock()
	defer p.mu.Unlock()
	result, err := s.conn.client.DispatchLongOnGeneration(ctx, s.conn.gen, method, params)
	if err != nil {
		return nil, runtimeError(err)
	}
	s.turn = t
	s.state = "running"
	p.appendReplayLocked(s, t.scope.SourceTurnID, sdk.NotifyTurnStarted, object{})
	if len(in.Input) > 0 {
		p.appendReplayLocked(s, t.scope.SourceTurnID, sdk.NotifyInputRecorded, sdk.InputRecordedData{Input: slices.Clone(in.Input)})
	}
	p.notify.TurnStarted(t.scope)
	p.publishLocked(s)
	go func() {
		out := <-result
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.sessions[s.id] == s && s.turn == t {
			if t.steering {
				// Defer turn completion until the in-flight steer RPC resolves
				// so accepted steers always flush the pre-steer content item
				// before replaying buffered post-steer updates and completing.
				outcome := out
				t.pendingFinish = &outcome
				return
			}
			p.finishLocked(s, out)
		}
	}()
	return sdk.AcceptedTurnResult{Accepted: true, TurnID: in.TurnID}, nil
}

func (p *Proxy) interrupt(in sdk.TurnInterruptParams) (any, error) {
	s, err := p.lookup(in.SessionID, in.StreamID)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	t := s.turn
	if t == nil || t.scope.TurnID != in.TurnID {
		return nil, sdk.ErrTurnNotFound("")
	}
	if !t.cancelled {
		if err := s.conn.client.NotifyOnGeneration(s.conn.gen, "session/cancel", object{"sessionId": s.native}); err != nil {
			return nil, runtimeError(err)
		}
		t.cancelled = true
		p.cancelPendingLocked(t)
		// A wedged runtime must not leave a PA worker permanently busy.
		time.AfterFunc(10*time.Second, func() {
			p.mu.Lock()
			active := p.sessions[s.id] == s && s.turn == t
			if active {
				p.finishLocked(s, acp.CallOutcome{Err: context.Canceled})
			}
			p.mu.Unlock()
			if active {
				s.conn.client.Stop()
			}
		})
	}
	return sdk.AcceptedTurnResult{Accepted: true, TurnID: in.TurnID}, nil
}

func (p *Proxy) steer(ctx context.Context, in sdk.TurnSteerParams) (any, error) {
	s, err := p.lookup(in.SessionID, in.StreamID)
	if err != nil {
		return nil, err
	}
	if !s.conn.extension(steerMethod) {
		return nil, sdk.ErrCapabilityNotSupported("")
	}
	text, err := inputText(in.Input)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	t := s.turn
	ok := t != nil && t.scope.TurnID == in.TurnID && !t.cancelled && !t.btw
	if ok {
		// Hold any chunks arriving during the steer RPC so an accepted steer
		// always completes the pre-steer content item before post-steer text
		// opens a fresh content ID (never racing with the ACP reader).
		t.steering = true
	}
	p.mu.Unlock()
	if !ok {
		return nil, sdk.ErrTurnNotFound("")
	}
	raw, err := s.conn.call(ctx, steerMethod, object{"sessionId": s.native, "text": text, "clientRequestId": sdk.NewUUID()})
	var ack struct{ Mode string }
	accepted := err == nil && json.Unmarshal(raw, &ack) == nil && ack.Mode == "steered"

	p.mu.Lock()
	if p.sessions[s.id] == s && s.turn == t {
		t.steering = false
		updates := t.steerUpdates
		t.steerUpdates = nil
		pendingFinish := t.pendingFinish
		t.pendingFinish = nil
		if accepted && !t.cancelled {
			// Complete/close the currently open assistant content item so all
			// post-steer assistant text allocates a fresh content ID and renders
			// below the user's steer message.
			p.flushLocked(s, t)
		}
		if !t.cancelled {
			for _, u := range updates {
				p.applyTurnUpdateLocked(s, t, u)
			}
		}
		if pendingFinish != nil {
			p.finishLocked(s, *pendingFinish)
		}
	}
	p.mu.Unlock()

	if isRPC(err, -32602) {
		return nil, sdk.ErrSessionBusy("MiniMax Code is not ready for steering.", true)
	}
	if err != nil {
		return nil, runtimeError(err)
	}
	if !accepted {
		return nil, sdk.ErrRuntimeError("Steering was not confirmed.", false)
	}
	return sdk.AcceptedTurnResult{Accepted: true, TurnID: in.TurnID}, nil
}

func (p *Proxy) publishLocked(s *session) {
	s.updated = now()
	p.notify.SessionUpdated(sdk.SessionScope{SessionID: s.id, StreamID: s.stream}, sdk.SessionUpdatedData{
		State: s.state, UpdatedAt: s.updated, TurnConfigOptions: s.catalog.ConfigOptions, TurnConfigRevision: s.configRevision()})
}

func (p *Proxy) update(c *connection, n acp.SessionNotification) {
	var u sessionUpdatePayload
	if json.Unmarshal(n.Update, &u) != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()

	if u.SessionUpdate == "available_commands_update" {
		cmds := parseAvailableCommands(u.AvailableCommands)
		p.commands = cmds
		if s := p.byNative[n.SessionID]; s != nil && s.conn == c {
			s.commands = slices.Clone(cmds)
			p.refreshLocked(s, nil, "", "")
		}
		return
	}

	if rc := p.loading[n.SessionID]; rc != nil && rc.conn == c {
		rc.record(n.Update)
		return
	}

	s := p.byNative[n.SessionID]
	if s == nil || s.conn != c {
		return
	}
	switch u.SessionUpdate {
	case "config_option_update":
		p.refreshLocked(s, n.Update, "", "")
		return
	case "current_mode_update":
		p.refreshLocked(s, nil, "mode", u.CurrentModeID)
		return
	}
	t := s.turn
	if t == nil || t.cancelled || t.btw {
		return
	}
	if t.steering {
		t.steerUpdates = append(t.steerUpdates, u)
		return
	}
	p.applyTurnUpdateLocked(s, t, u)
}

func (p *Proxy) applyTurnUpdateLocked(s *session, t *turn, u sessionUpdatePayload) {
	switch u.SessionUpdate {
	case "agent_message_chunk", "agent_thought_chunk":
		var block struct{ Type, Text string }
		if json.Unmarshal(u.Content, &block) != nil || block.Type != "text" {
			return
		}
		kind := "text"
		if u.SessionUpdate == "agent_thought_chunk" {
			kind = "reasoning"
		}
		p.deltaLocked(s, t, kind, block.Text)
	case "tool_call", "tool_call_update":
		if u.ToolCallID == "" {
			return
		}
		p.flushLocked(s, t)
		call := t.tools[u.ToolCallID]
		if u.Title != "" {
			call.title = sdk.TruncateUTF8Bytes(sdk.RedactSensitiveText(u.Title), 4096)
		}
		if call.title == "" {
			call.title = "Tool"
		}
		if input := sdk.ToolPreview(u.RawInput); input != nil {
			call.input = input
		}
		output := sdk.ToolPreview(u.RawOutput)
		if output == nil {
			output = sdk.ToolPreview(u.Result)
		}
		if output == nil {
			output = sdk.ToolPreview(u.Content)
		}
		if diffs := extractDiffItems(u.Content); len(diffs) > 0 {
			t.diffs[u.ToolCallID] = append(t.diffs[u.ToolCallID], diffs...)
		}
		status := "running"
		switch u.Status {
		case "completed":
			status = "succeeded"
		case "failed", "cancelled":
			status = u.Status
		}
		p.toolLocked(s, t, u.ToolCallID, call, status, output)
		if status == "succeeded" {
			if pending := t.diffs[u.ToolCallID]; len(pending) > 0 {
				delete(t.diffs, u.ToolCallID)
				if diffData, ok := buildDiffUpdated(u.ToolCallID, pending); ok {
					p.appendReplayLocked(s, t.scope.SourceTurnID, sdk.NotifyDiffUpdated, diffData)
					p.notify.DiffUpdated(t.scope, diffData)
				}
			}
		} else if status == "failed" || status == "cancelled" {
			delete(t.diffs, u.ToolCallID)
		}
	case "usage_update":
		if u.Used >= 0 && u.Size > 0 {
			p.notify.TurnUsageUpdated(t.scope, sdk.UsageUpdatedData{Context: &sdk.ContextUsage{Used: u.Used, Window: &u.Size}})
		}
	case "plan":
		steps := []sdk.PlanStep{}
		for i, e := range u.Entries {
			if i >= 256 {
				break
			}
			steps = append(steps, sdk.PlanStep{ID: strconv.Itoa(i + 1), Text: sdk.TruncateUTF8Bytes(e.Content, 4096), Status: e.Status})
		}
		planData := sdk.PlanUpdatedData{PlanID: t.scope.TurnID, Title: "Plan", Steps: steps}
		p.appendReplayLocked(s, t.scope.SourceTurnID, sdk.NotifyPlanUpdated, planData)
		p.notify.PlanUpdated(t.scope, planData)
	}
}

func (p *Proxy) toolLocked(s *session, t *turn, id string, call toolCall, status string, output any) {
	if status == "running" {
		t.tools[id] = call
	} else {
		delete(t.tools, id)
	}
	data := object{"name": call.title}
	if call.input != nil {
		data["input"] = call.input
	}
	if output != nil {
		data["output"] = output
	}
	act := sdk.ActivityUpdatedData{ActivityID: id, Kind: "tool", Title: call.title, Status: status,
		Presentation: sdk.ActivityPresentation{Type: "tool", Data: data}}
	if status != "running" {
		p.appendReplayLocked(s, t.scope.SourceTurnID, sdk.NotifyActivityUpdated, act)
	}
	p.notify.ActivityUpdated(t.scope, act)
}

func contentFormat(kind string) string {
	if kind == "text" {
		return "markdown"
	}
	return ""
}

func (p *Proxy) deltaLocked(s *session, t *turn, kind, text string) {
	for text != "" {
		if t.kind != kind || t.text.Len() >= 1<<20 {
			p.flushLocked(s, t)
		}
		if t.contentID == "" {
			t.contentID = sdk.NewUUID()
			t.kind = kind
		}
		part := sdk.TruncateUTF8Bytes(text, 1<<20)
		text = text[len(part):]
		t.text.WriteString(part)
		p.notify.ContentDelta(t.scope, sdk.ContentDeltaData{ContentID: t.contentID, Kind: kind, Format: contentFormat(kind), Delta: part})
	}
}
func (p *Proxy) flushLocked(s *session, t *turn) {
	if t.contentID == "" {
		return
	}
	completed := sdk.ContentCompletedData{ContentID: t.contentID, Kind: t.kind, Format: contentFormat(t.kind), Content: t.text.String()}
	p.appendReplayLocked(s, t.scope.SourceTurnID, sdk.NotifyContentCompleted, completed)
	p.notify.ContentCompleted(t.scope, completed)
	t.text.Reset()
	t.contentID = ""
}

func (p *Proxy) finishLocked(s *session, out acp.CallOutcome) {
	t := s.turn
	t.steering = false
	t.pendingFinish = nil
	if len(t.steerUpdates) > 0 {
		updates := t.steerUpdates
		t.steerUpdates = nil
		if !t.cancelled {
			for _, u := range updates {
				p.applyTurnUpdateLocked(s, t, u)
			}
		}
	}
	p.cancelPendingLocked(t)
	var res struct{ StopReason, Answer string }
	err := json.Unmarshal(out.Result, &res)
	reason := "completed"
	switch res.StopReason {
	case "cancelled", "interrupted":
		reason = "interrupted"
	case "max_tokens", "max_turn_requests":
		reason = "limit_reached"
	case "refusal":
		reason = "refused"
	case "end_turn", "":
	default:
		reason = "other"
	}
	failed := out.Err != nil || err != nil || (!t.btw && res.StopReason == "") || (t.btw && res.Answer == "")
	if t.cancelled {
		reason = "interrupted"
		failed = false
	} else if t.btw && !failed {
		p.deltaLocked(s, t, "text", res.Answer)
	}
	p.flushLocked(s, t)
	for id, title := range t.tools {
		p.toolLocked(s, t, id, title, "cancelled", nil)
	}
	s.turn = nil
	s.state = "idle"
	if failed {
		e := runtimeError(out.Err)
		errData := sdk.RuntimeErrorData{DomainCode: e.Code, Message: e.Message, Retryable: e.Retryable, Details: object{}}
		p.appendReplayLocked(s, t.scope.SourceTurnID, sdk.NotifyTurnFailed, sdk.TurnFailedData{Error: errData})
		p.notify.TurnFailed(t.scope, errData)
	} else {
		if !t.btw {
			s.lastTurnID = t.scope.TurnID
		}
		p.appendReplayLocked(s, t.scope.SourceTurnID, sdk.NotifyTurnCompleted, sdk.TurnCompletedData{StopReason: reason})
		p.notify.TurnCompleted(t.scope, reason)
	}
	if !s.conn.client.Running() || out.Err == context.Canceled {
		s.state = "stale"
	}
	p.publishLocked(s)
}

func (p *Proxy) stopped(c *connection) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range p.sessions {
		if s.conn != c {
			continue
		}
		if s.turn != nil {
			p.finishLocked(s, acp.CallOutcome{Err: acp.ErrGenerationRetired})
			continue
		}
		s.state = "stale"
		p.publishLocked(s)
	}
}
