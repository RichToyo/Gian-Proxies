package pi

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

type dialog struct {
	method  string
	choices []string
	timer   *time.Timer
}

func (d *dialog) stopTimer() {
	if d.timer != nil {
		d.timer.Stop()
	}
}

func uiResponse(id string) object { return object{"type": "extension_ui_response", "id": id} }

// No Host interaction can be attached outside a turn. Decline rather than
// approve a startup dialog or block the extension loader indefinitely.
func idleEvent(r *rpc, e event) {
	if e.Type != "extension_ui_request" {
		return
	}
	switch e.Method {
	case "confirm", "select", "input", "editor":
		reply := uiResponse(e.ID)
		reply["cancelled"] = true
		_ = r.write(reply)
	}
}

func (s *session) ui(e event) {
	var message string
	_ = json.Unmarshal(e.Message, &message)
	switch e.Method {
	case "notify":
		s.notice(message)
		return
	case "setStatus":
		s.notice(e.StatusText)
		return
	case "setWidget":
		s.notice(strings.Join(e.WidgetLines, "\n"))
		return
	case "confirm", "select", "input", "editor":
	default:
		return
	}
	t := s.active
	if e.ID == "" || t.interrupted || e.Method == "select" && (len(e.Options) == 0 || slices.Contains(e.Options, "")) {
		idleEvent(s.client, e)
		return
	}
	if t.dialogs[e.ID] != nil {
		return
	}
	d := &dialog{method: e.Method, choices: e.Options}
	t.dialogs[e.ID] = d
	label := e.Title
	if label == "" {
		label = "Pi extension"
	}
	req := sdk.InteractionRequestedData{
		InteractionID: e.ID, Title: label, Description: message,
		Presentation: sdk.InteractionPresentation{Kind: "question"},
		Context:      object{"gian.cancelInputOptionalActions": []string{"cancel"}},
		Actions:      []sdk.InteractionAction{{ID: "submit", Label: "Submit", Style: "primary"}, {ID: "cancel", Label: "Cancel", Style: "secondary"}},
	}
	if e.Method == "confirm" {
		req.Presentation.Kind = "confirmation"
		req.Actions = []sdk.InteractionAction{{ID: "confirm", Label: "Confirm", Style: "primary"}, {ID: "decline", Label: "Decline", Style: "secondary"}, {ID: "cancel", Label: "Cancel", Style: "secondary"}}
	} else {
		input := sdk.InteractionInput{ID: "value", Label: label, Required: true, Type: "text", Placeholder: e.Placeholder}
		switch e.Method {
		case "select":
			req.Presentation.Kind = "choice"
			input.Type = "single_select"
			for _, v := range e.Options {
				input.Choices = append(input.Choices, sdk.InteractionChoice{Value: v, DisplayName: v})
			}
		case "editor":
			input.Type = "multiline_text"
			input.Description = e.Prefill
		}
		req.Inputs = []sdk.InteractionInput{input}
	}
	s.info.State = "waiting_interaction"
	s.notify.InteractionRequested(t.scope, req)
	if e.Timeout > 0 {
		d.timer = time.AfterFunc(time.Duration(e.Timeout)*time.Millisecond, func() {
			s.mu.Lock()
			defer s.mu.Unlock()
			if s.active == t && t.dialogs[e.ID] == d {
				s.cancelDialog(e.ID, "expired")
			}
		})
	}
}

func (s *session) cancelDialog(id, outcome string) {
	reply := uiResponse(id)
	reply["cancelled"] = true
	_ = s.client.write(reply)
	s.resolve(id, outcome, "")
}

func (s *session) resolve(id, outcome, action string) {
	t := s.active
	t.dialogs[id].stopTimer()
	delete(t.dialogs, id)
	if len(t.dialogs) == 0 {
		s.info.State = "running"
	}
	s.notify.InteractionResolved(t.scope, sdk.InteractionResolvedData{InteractionID: id, Outcome: outcome, ActionID: action})
}

func (s *session) respond(args sdk.InteractionRespondParams) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.active
	if t == nil || args.TurnID != t.scope.TurnID {
		return nil, sdk.ErrTurnNotFound("No matching Pi turn.")
	}
	d := t.dialogs[args.InteractionID]
	if d == nil {
		return nil, sdk.ErrInteractionNotFound("No pending Pi dialog.")
	}
	reply := uiResponse(args.InteractionID)
	switch {
	case args.ActionID == "cancel":
		reply["cancelled"] = true
	case d.method == "confirm" && (args.ActionID == "confirm" || args.ActionID == "decline"):
		reply["confirmed"] = args.ActionID == "confirm"
	case d.method != "confirm" && args.ActionID == "submit":
		value, ok := args.Values["value"].(string)
		if !ok || d.method == "select" && !slices.Contains(d.choices, value) {
			return nil, invalid()
		}
		reply["value"] = value
	default:
		return nil, sdk.ErrInteractionActionNotFound("Unknown Pi dialog action.")
	}
	if err := s.client.write(reply); err != nil {
		return nil, err
	}
	s.resolve(args.InteractionID, "submitted", args.ActionID)
	return sdk.InteractionRespondResult{Accepted: true, InteractionID: args.InteractionID, ResponseID: args.ResponseID}, nil
}
