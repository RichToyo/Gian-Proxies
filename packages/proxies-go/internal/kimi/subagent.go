package kimi

import (
	"strings"

	"github.com/RichToyo/gian-proxies-go/internal/eventorder"
	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const maxSubagentOutputBytes = 8192

func mapSubagentOutcome(raw string) (status string, agentState string) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "failed", "error", "errored":
		return "failed", "failed"
	case "interrupted", "cancelled", "canceled":
		return "cancelled", "cancelled"
	case "completed", "done", "idle", "ended", "succeeded":
		return "succeeded", "completed"
	default:
		return "running", "running"
	}
}

// processSubagentWebFrame projects non-"main" Kimi Web subagent frames as
// redacted Kind:"agent" activity updates without touching main-turn assistant
// content, native turn ownership, or turn-completion state.
func (p *Proxy) processSubagentWebFrame(frame map[string]any, nativeID, agentID, ft string) {
	p.mu.Lock()
	s := p.byNative[nativeID]
	if s == nil || s.muted || s.activeTurn == nil || s.activeTurn.finished {
		p.mu.Unlock()
		return
	}
	turn := s.activeTurn
	scope := proxysdk.TurnScope{SessionID: s.id, StreamID: s.streamID, TurnID: turn.turnID, SourceTurnID: turn.promptID}
	if turn.subagents == nil {
		turn.subagents = make(map[string]*kimiSubagentState)
	}
	if turn.subagentOpen == nil {
		turn.subagentOpen = make(map[string]string)
	}
	st := turn.subagents[agentID]
	if st == nil {
		safeAgent := eventorder.BoundWireStringJSON(proxysdk.RedactToolText(agentID), 128)
		title := "Subagent"
		if safeAgent != "" {
			title = "Subagent " + safeAgent
		}
		st = &kimiSubagentState{
			actID:  eventorder.EncodeDisjointWireID("kimi-agent", kimiWebActivityID("agent", turn.promptID, agentID)),
			title:  title,
			status: "running",
		}
		turn.subagents[agentID] = st
	}
	if name := firstNonEmptyString(frame, "agent_name", "name", "title"); name != "" {
		safeName := eventorder.BoundWireStringJSON(proxysdk.RedactToolText(name), eventorder.MaxWireLabelBytes)
		if strings.TrimSpace(safeName) != "" {
			st.title = safeName
		}
	}

	var (
		emit       bool
		agentState = "running"
		toolName   string
	)
	switch ft {
	case "turn.started":
		st.status = "running"
		agentState = "running"
		emit = true
	case "agent":
		rawSt, _ := frame["status"].(string)
		st.status, agentState = mapSubagentOutcome(rawSt)
		emit = true
	case "turn.ended":
		rawOut := firstNonEmptyString(frame, "outcome", "status")
		if tm, ok := frame["turn"].(map[string]any); ok {
			if o := firstNonEmptyString(tm, "outcome", "status"); o != "" {
				rawOut = o
			}
		}
		if rawOut == "" {
			rawOut = "completed"
		}
		st.status, agentState = mapSubagentOutcome(rawOut)
		emit = true
	case "item.started", "item.updated", "item.ended":
		im, _ := frame["item"].(map[string]any)
		if im == nil {
			im, _ = frame["patch"].(map[string]any)
		}
		if im != nil {
			itype, _ := im["type"].(string)
			switch itype {
			case "tool_call":
				tn, _ := im["name"].(string)
				if tn != "" {
					toolName = eventorder.BoundWireStringJSON(proxysdk.RedactToolText(tn), eventorder.MaxWireLabelBytes)
					st.summary = "Tool: " + toolName
				}
				st.status = "running"
				agentState = "running"
				emit = true
			case "assistant_message":
				if txt, ok := im["text"].(string); ok && txt != "" {
					safe := proxysdk.RedactToolText(txt)
					if len(safe) > maxSubagentOutputBytes {
						safe = proxysdk.TruncateUTF8TailBytes(safe, maxSubagentOutputBytes)
					}
					st.output = safe
					st.summary = eventorder.BoundWireStringJSON(safe, 512)
				}
				st.status = "running"
				agentState = "running"
				emit = true
			}
		}
	case "item.delta":
		field, _ := frame["field"].(string)
		delta, _ := frame["delta"].(string)
		if (field == "" || field == "text") && delta != "" {
			combined := st.output + delta
			safe := proxysdk.RedactToolText(combined)
			if len(safe) > maxSubagentOutputBytes {
				safe = proxysdk.TruncateUTF8TailBytes(safe, maxSubagentOutputBytes)
			}
			st.output = safe
			st.summary = eventorder.BoundWireStringJSON(safe, 512)
			st.status = "running"
			agentState = "running"
			emit = true
		}
	}

	if !emit {
		p.mu.Unlock()
		return
	}

	if st.status == "running" {
		turn.subagentOpen[st.actID] = st.title
	} else {
		delete(turn.subagentOpen, st.actID)
	}
	actID := st.actID
	title := st.title
	status := st.status
	summary := st.summary
	output := st.output
	p.mu.Unlock()

	presData := map[string]any{
		"agentId": proxysdk.RedactToolText(agentID),
		"state":   agentState,
	}
	if toolName != "" {
		presData["tool"] = toolName
	}
	if output != "" {
		presData["output"] = output
	}
	p.notifier.ActivityUpdated(scope, proxysdk.ActivityUpdatedData{
		ActivityID: actID,
		Kind:       "agent",
		Title:      title,
		Status:     status,
		Summary:    summary,
		Presentation: proxysdk.ActivityPresentation{
			Type: "agent",
			Data: proxysdk.BoundPresentationData("agent", presData, proxysdk.MaxActivityJSONBytes),
		},
	})
}
