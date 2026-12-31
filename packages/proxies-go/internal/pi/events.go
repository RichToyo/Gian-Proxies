package pi

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

type message struct {
	Role, StopReason, ErrorMessage string
	Usage                          *piUsage `json:"usage"`
}
type event struct {
	WillRetry                                       *bool
	FinalError                                      string
	Type, ID, ToolCallID, ToolName                  string
	AssistantMessageEvent                           struct{ Type, Delta string }
	Usage                                           *piUsage `json:"usage"`
	Message                                         json.RawMessage
	Messages                                        []message
	Args, PartialResult, Result                     json.RawMessage
	IsError, Aborted                                bool
	Method, Title, Placeholder, Prefill, StatusText string
	Options, WidgetLines                            []string
	Timeout                                         int64
}

type toolCall struct {
	title   string
	rawName string
	input   any
	rawArgs json.RawMessage
}

type turn struct {
	endTimer                       *time.Timer
	resumeEnd                      bool
	scope                          sdk.TurnScope
	cancel                         context.CancelFunc
	contentID, kind, stop, failure string
	interrupted                    bool
	tools                          map[string]toolCall
	dialogs                        map[string]*dialog
	msgUsage                       piUsageTotals
	lastContextUsed                int64
}

func (s *session) event(r *rpc, e event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r != nil && s.client != nil && r != s.client {
		return
	}
	t := s.active
	if t == nil {
		idleEvent(r, e)
		return
	}
	switch e.Type {
	case "agent_start":
		t.cancelEnd()
		t.stop, t.failure = "", ""
	case "turn_start", "message_start":
		t.cancelEnd()
		t.msgUsage = piUsageTotals{}
	case "message_update":
		t.cancelEnd()
		if e.Usage != nil {
			s.observeUsage(e.Usage)
		}
		delta := e.AssistantMessageEvent
		kind := ""
		switch delta.Type {
		case "text_delta":
			kind = "text"
		case "thinking_delta":
			kind = "reasoning"
		}
		if kind == "" || delta.Delta == "" {
			return
		}
		if kind != t.kind {
			s.endContent()
			t.kind, t.contentID = kind, sdk.NewUUID()
		}
		s.notify.ContentDelta(t.scope, sdk.ContentDeltaData{ContentID: t.contentID, Kind: t.kind, Delta: delta.Delta})
	case "message_end", "turn_end":
		s.endContent()
		var m message
		if json.Unmarshal(e.Message, &m) == nil {
			t.observe(m)
			if m.Role == "assistant" && m.Usage != nil {
				s.observeUsage(m.Usage)
			}
		}
	case "tool_execution_start", "tool_execution_update", "tool_execution_end":
		t.cancelEnd()
		s.endContent()
		s.tool(e)
	case "agent_end", "agent_settled":
		s.endContent()
		for _, m := range e.Messages {
			t.observe(m)
		}
		t.cancelEnd()
		if e.Type == "agent_settled" {
			// Once the runtime demonstrates support, never infer settlement.
			s.legacyEnd = false
			s.settle(e.Aborted)
		} else if s.legacyEnd && e.WillRetry != nil && !*e.WillRetry {
			if e.Aborted {
				t.stop = "aborted"
			}
			s.deferEnd(t)
		}
	case "extension_ui_request":
		s.ui(e)
	case "auto_retry_start":
		t.cancelEnd()
		s.notice("Pi is retrying the request.")
	case "auto_retry_end":
		if e.FinalError != "" {
			t.failure = e.FinalError
		}
	case "compaction_start":
		if t.endTimer != nil {
			t.cancelEnd()
			t.resumeEnd = true
		}
		s.notice("Pi is compacting context.")
	case "compaction_end":
		if !e.Aborted && len(e.Result) > 0 {
			t.lastContextUsed = 0
			s.notify.TurnUsageUpdated(t.scope, sdk.UsageUpdatedData{HasContext: true, Context: nil})
		}
		if t.resumeEnd {
			t.resumeEnd = false
			s.deferEnd(t)
		}
	}
}

const endGrace = time.Second

func (t *turn) cancelEnd() {
	if t.endTimer != nil {
		t.endTimer.Stop()
		t.endTimer = nil
	}
	t.resumeEnd = false
}

// Only legacy or unrecognized runtimes get a quiet period. The identity
// checks fence a callback that was already runnable when activity resumed.
func (s *session) deferEnd(t *turn) {
	var timer *time.Timer
	timer = time.AfterFunc(endGrace, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.active == t && t.endTimer == timer {
			s.settle(false)
		}
	})
	t.endTimer = timer
}

func (s *session) settle(aborted bool) {
	t := s.active
	switch {
	case aborted || t.interrupted || t.stop == "aborted":
		s.finish("interrupted", "")
	case t.failure != "":
		s.finish("", t.failure)
	case t.stop == "length":
		s.finish("limit_reached", "")
	default:
		s.finish("completed", "")
	}
}

func (t *turn) observe(m message) {
	if m.Role != "assistant" {
		return
	}
	t.stop, t.failure = m.StopReason, ""
	if m.StopReason == "error" || m.ErrorMessage != "" {
		t.failure = m.ErrorMessage
		if t.failure == "" {
			t.failure = "Pi reported a model error."
		}
	}
}

func (s *session) endContent() {
	t := s.active
	if t.contentID != "" {
		s.notify.ContentCompleted(t.scope, sdk.ContentCompletedData{ContentID: t.contentID, Kind: t.kind})
		t.contentID, t.kind = "", ""
	}
}

func (s *session) observeUsage(u *piUsage) {
	t := s.active
	if t == nil || u == nil {
		return
	}
	rawIn := nonNegValue(u.Input)
	out := nonNegValue(u.Output)
	cacheRead := nonNegValue(u.CacheRead)
	cacheWrite := nonNegValue(u.CacheWrite)
	reasoning := nonNegValue(u.Reasoning)
	total := nonNegValue(u.TotalTokens)
	if u.TotalTokens == nil {
		total = rawIn + cacheRead + cacheWrite + out
	}

	var dRawIn, dOut, dCacheRead, dCacheWrite, dReasoning, dTotal int64
	if rawIn > t.msgUsage.input {
		dRawIn = rawIn - t.msgUsage.input
		t.msgUsage.input = rawIn
	}
	if out > t.msgUsage.output {
		dOut = out - t.msgUsage.output
		t.msgUsage.output = out
	}
	if cacheRead > t.msgUsage.cacheRead {
		dCacheRead = cacheRead - t.msgUsage.cacheRead
		t.msgUsage.cacheRead = cacheRead
	}
	if cacheWrite > t.msgUsage.cacheWrite {
		dCacheWrite = cacheWrite - t.msgUsage.cacheWrite
		t.msgUsage.cacheWrite = cacheWrite
	}
	if reasoning > t.msgUsage.reasoning {
		dReasoning = reasoning - t.msgUsage.reasoning
		t.msgUsage.reasoning = reasoning
	}
	dIn := dRawIn + dCacheRead + dCacheWrite
	if total > t.msgUsage.total {
		dTotal = total - t.msgUsage.total
		t.msgUsage.total = total
	}
	if dTotal < dIn+dOut {
		dTotal = dIn + dOut
	}

	ctxUsed := rawIn + cacheRead + cacheWrite
	emitContext := ctxUsed > 0 && ctxUsed != t.lastContextUsed
	emitDelta := dIn > 0 || dOut > 0 || dCacheRead > 0 || dCacheWrite > 0 || dReasoning > 0 || dTotal > 0
	if !emitContext && !emitDelta {
		return
	}

	var data sdk.UsageUpdatedData
	if emitContext {
		t.lastContextUsed = ctxUsed
		data.HasContext = true
		data.Context = &sdk.ContextUsage{
			Used:   ctxUsed,
			Window: positiveWindowPtr(s.contextWindow),
		}
	}
	if emitDelta {
		conv := &sdk.ConversationUsage{
			Mode:              "delta",
			InputTokens:       sdk.Int64Ptr(dIn),
			OutputTokens:      sdk.Int64Ptr(dOut),
			CachedInputTokens: sdk.Int64Ptr(dCacheRead),
			TotalTokens:       sdk.Int64Ptr(dTotal),
		}
		if dCacheWrite > 0 {
			conv.CacheWriteTokens = sdk.Int64Ptr(dCacheWrite)
		}
		if dReasoning > 0 {
			conv.ReasoningTokens = sdk.Int64Ptr(dReasoning)
		}
		data.Conversation = conv
	}
	s.notify.TurnUsageUpdated(t.scope, data)
}

func (s *session) refreshSessionStats() {
	client := s.client
	if client == nil || s.closeCtx == nil {
		return
	}
	s.statsWg.Add(1)
	go func() {
		defer s.statsWg.Done()
		ctx, cancel := context.WithTimeout(s.closeCtx, 3*time.Second)
		defer cancel()
		var stats piSessionStats
		if err := client.call(ctx, "get_session_stats", nil, &stats); err != nil {
			return
		}
		usageData, ok := buildPiSessionStatsUsage(stats)
		if !ok {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.info.State == "closed" {
			return
		}
		if usageData.Context != nil && usageData.Context.Window != nil && *usageData.Context.Window > 0 {
			s.contextWindow = *usageData.Context.Window
		}
		s.notify.SessionUsageUpdated(sdk.SessionScope{SessionID: s.info.ID, StreamID: s.info.StreamID}, usageData)
	}()
}

func (s *session) tool(e event) {
	t := s.active
	if e.ToolCallID == "" {
		return
	}
	call := t.tools[e.ToolCallID]
	if e.ToolName != "" {
		call.rawName = e.ToolName
		call.title = sdk.TruncateUTF8Bytes(sdk.RedactSensitiveText(e.ToolName), 4096)
	}
	if call.title == "" {
		call.title = "Pi tool"
	}
	if len(e.Args) > 0 {
		call.rawArgs = append(json.RawMessage(nil), e.Args...)
	}
	if input := sdk.ToolPreview(e.Args); input != nil {
		call.input = input
	}
	status := "running"
	var output any
	switch e.Type {
	case "tool_execution_update":
		output = sdk.ToolPreview(e.PartialResult)
	case "tool_execution_end":
		status, output = "succeeded", sdk.ToolPreview(e.Result)
		if e.IsError {
			status = "failed"
		}
	}
	s.activity(e.ToolCallID, call, status, output)
	if e.Type == "tool_execution_end" && !e.IsError {
		if diffData, ok := buildPiDiffUpdate(e.ToolCallID, call.rawName, call.rawArgs, e.Result); ok {
			s.notify.DiffUpdated(t.scope, diffData)
		}
	}
}

func (s *session) activity(id string, call toolCall, status string, output any) {
	if status == "running" {
		s.active.tools[id] = call
	} else {
		delete(s.active.tools, id)
	}
	data := object{"name": call.title}
	details := call.input
	if call.input != nil {
		data["input"] = call.input
	}
	if output != nil {
		data["output"] = output
		details = output
	}
	s.notify.ActivityUpdated(s.active.scope, sdk.ActivityUpdatedData{ActivityID: id, Kind: "tool", Title: call.title, Status: status,
		Details: details, Presentation: sdk.ActivityPresentation{Type: "tool", Data: data}})
}

func (s *session) notice(text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	text = sdk.TruncateUTF8Bytes(sdk.RedactSensitiveText(text), 8192)
	s.notify.ActivityUpdated(s.active.scope, sdk.ActivityUpdatedData{
		ActivityID: sdk.NewUUID(), Kind: "notice", Title: "Pi", Status: "succeeded", Summary: text,
		Presentation: sdk.ActivityPresentation{Type: "notice", Data: object{"message": text}},
	})
}

// Caller holds mu from the active-turn check through terminal publication.
func (s *session) finish(reason, failure string) {
	t := s.active
	t.cancelEnd()
	t.cancel()
	s.endContent()
	for id, name := range t.tools {
		s.activity(id, name, "cancelled", nil)
	}
	for id, d := range t.dialogs {
		d.stopTimer()
		s.notify.InteractionResolved(t.scope, sdk.InteractionResolvedData{InteractionID: id, Outcome: "turn_ended"})
	}
	s.active = nil
	s.head = t.scope.TurnID
	s.info.State = "idle"
	s.info.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if s.info.NativeSession == nil {
		if id := s.native(s.initial); id != nil {
			s.info.NativeSession = id
			s.notify.SessionUpdated(sdk.SessionScope{SessionID: s.info.ID, StreamID: s.info.StreamID}, sdk.SessionUpdatedData{NativeSession: id})
		}
	}
	if failure != "" {
		s.notify.TurnFailed(t.scope, sdk.RuntimeErrorData{DomainCode: sdk.DomainRuntimeError, Message: failure})
	} else {
		s.notify.TurnCompleted(t.scope, reason)
		if reason == "completed" {
			s.refreshSessionStats()
		}
	}
}
