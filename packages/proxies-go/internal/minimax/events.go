package minimax

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

type toolCall struct {
	title string
	input any
}

type turn struct {
	scope           sdk.TurnScope
	cancelled, btw  bool
	pending         map[string]*interaction
	tools           map[string]toolCall
	contentID, kind string
	text            strings.Builder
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

func (p *Proxy) start(ctx context.Context, in sdk.TurnStartParams) (any, error) {
	s, err := p.lookup(in.SessionID, in.StreamID)
	if err != nil {
		return nil, err
	}
	if in.TurnID == "" {
		return nil, invalid("Missing turn ID.")
	}
	text, err := inputText(in.Input)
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
	t := &turn{scope: sdk.TurnScope{SessionID: s.id, StreamID: s.stream, TurnID: in.TurnID}, pending: map[string]*interaction{}, tools: map[string]toolCall{}}
	method := "session/prompt"
	params := object{"sessionId": s.native, "prompt": []object{{"type": "text", "text": text}}}
	if question, ok := strings.CutPrefix(text, "/btw "); ok && s.conn.extension(btwMethod) {
		if strings.TrimSpace(question) == "" {
			return nil, invalid("Missing side question.")
		}
		t.btw = true
		method = btwMethod
		params = object{"sessionId": s.native, "question": question}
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
	p.notify.TurnStarted(t.scope)
	p.publishLocked(s)
	go func() {
		out := <-result
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.session == s && s.turn == t {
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
			active := p.session == s && s.turn == t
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
	p.mu.Unlock()
	if !ok {
		return nil, sdk.ErrTurnNotFound("")
	}
	raw, err := s.conn.call(ctx, steerMethod, object{"sessionId": s.native, "text": text, "clientRequestId": sdk.NewUUID()})
	if isRPC(err, -32602) {
		return nil, sdk.ErrSessionBusy("MiniMax Code is not ready for steering.", true)
	}
	if err != nil {
		return nil, runtimeError(err)
	}
	var ack struct{ Mode string }
	if json.Unmarshal(raw, &ack) != nil || ack.Mode != "steered" {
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
	var u struct {
		SessionUpdate, ToolCallID, Title, Status, CurrentModeID string
		Content, RawInput, RawOutput, Result                    json.RawMessage
		Used, Size                                              int64
		Entries                                                 []struct{ Content, Status string }
	}
	if json.Unmarshal(n.Update, &u) != nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	s := p.session
	if s == nil || s.conn != c || s.native != n.SessionID {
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
		p.deltaLocked(t, kind, block.Text)
	case "tool_call", "tool_call_update":
		if u.ToolCallID == "" {
			return
		}
		p.flushLocked(t)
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
		status := "running"
		switch u.Status {
		case "completed":
			status = "succeeded"
		case "failed", "cancelled":
			status = u.Status
		}
		p.toolLocked(t, u.ToolCallID, call, status, output)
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
		p.notify.PlanUpdated(t.scope, sdk.PlanUpdatedData{PlanID: t.scope.TurnID, Title: "Plan", Steps: steps})
	}
}

func (p *Proxy) toolLocked(t *turn, id string, call toolCall, status string, output any) {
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
	p.notify.ActivityUpdated(t.scope, sdk.ActivityUpdatedData{ActivityID: id, Kind: "tool", Title: call.title, Status: status,
		Presentation: sdk.ActivityPresentation{Type: "tool", Data: data}})
}

func contentFormat(kind string) string {
	if kind == "text" {
		return "markdown"
	}
	return ""
}

func (p *Proxy) deltaLocked(t *turn, kind, text string) {
	for text != "" {
		if t.kind != kind || t.text.Len() >= 1<<20 {
			p.flushLocked(t)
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
func (p *Proxy) flushLocked(t *turn) {
	if t.contentID == "" {
		return
	}
	p.notify.ContentCompleted(t.scope, sdk.ContentCompletedData{ContentID: t.contentID, Kind: t.kind, Format: contentFormat(t.kind), Content: t.text.String()})
	t.text.Reset()
	t.contentID = ""
}

func (p *Proxy) finishLocked(s *session, out acp.CallOutcome) {
	t := s.turn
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
		p.deltaLocked(t, "text", res.Answer)
	}
	p.flushLocked(t)
	for id, title := range t.tools {
		p.toolLocked(t, id, title, "cancelled", nil)
	}
	s.turn = nil
	s.state = "idle"
	if failed {
		e := runtimeError(out.Err)
		p.notify.TurnFailed(t.scope, sdk.RuntimeErrorData{DomainCode: e.Code, Message: e.Message, Retryable: e.Retryable, Details: object{}})
	} else {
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
	s := p.session
	if s == nil || s.conn != c {
		return
	}
	if s.turn != nil {
		p.finishLocked(s, acp.CallOutcome{Err: acp.ErrGenerationRetired})
		return
	}
	s.state = "stale"
	p.publishLocked(s)
}
