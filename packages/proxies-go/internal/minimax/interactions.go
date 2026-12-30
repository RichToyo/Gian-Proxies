package minimax

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"

	"github.com/RichToyo/gian-proxies-go/internal/acp"
	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

type interaction struct {
	data  sdk.InteractionRequestedData
	form  bool
	reply chan sdk.InteractionRespondParams
}

func (p *Proxy) ask(c *connection, native string, data sdk.InteractionRequestedData, form bool) sdk.InteractionRespondParams {
	data.InteractionID = sdk.NewUUID()
	p.mu.Lock()
	s := p.session
	if s == nil || s.conn != c || s.native != native || s.turn == nil || s.turn.cancelled || s.turn.btw {
		p.mu.Unlock()
		return sdk.InteractionRespondParams{}
	}
	t := s.turn
	a := &interaction{data: data, form: form, reply: make(chan sdk.InteractionRespondParams, 1)}
	t.pending[data.InteractionID] = a
	s.state = "waiting_interaction"
	p.notify.InteractionRequested(t.scope, data)
	p.publishLocked(s)
	p.mu.Unlock()
	return <-a.reply
}

func (p *Proxy) permission(c *connection, req acp.PermissionRequest) acp.PermissionResponse {
	cancel := acp.PermissionResponse{Outcome: object{"outcome": "cancelled"}}
	title, _ := req.ToolCall["title"].(string)
	if title == "" {
		title = "MiniMax Code permission request"
	}
	data := sdk.InteractionRequestedData{Title: sdk.RedactSensitiveText(title), Presentation: sdk.InteractionPresentation{Kind: "permission", Tone: "warning"}}
	kinds := object{}
	data.Context = object{"permissionOptionKinds": kinds}
	if input, ok := req.ToolCall["rawInput"].(map[string]any); ok {
		if command, ok := input["command"].(string); ok {
			data.Context["command"] = sdk.RedactToolText(command)
		}
	}
	seen := map[string]bool{}
	for _, opt := range req.Options {
		if opt.OptionID == "" || seen[opt.OptionID] || opt.Name == "" {
			return cancel
		}
		seen[opt.OptionID] = true
		kinds[opt.OptionID] = opt.Kind
		style := "secondary"
		switch opt.Kind {
		case "allow_once":
			style = "primary"
		case "allow_always":
			style = "danger"
		}
		data.Actions = append(data.Actions, sdk.InteractionAction{ID: opt.OptionID, Label: sdk.RedactSensitiveText(opt.Name), Style: style})
	}
	if len(data.Actions) == 0 {
		return cancel
	}
	res := p.ask(c, req.SessionID, data, false)
	if res.ActionID == "" {
		return cancel
	}
	return acp.PermissionResponse{Outcome: object{"outcome": "selected", "optionId": res.ActionID}}
}

type formChoice struct{ Const, Title string }
type property struct {
	Type, Title, Description string
	OneOf                    []formChoice
	Enum                     []string
	Items                    struct{ AnyOf []formChoice }
}

func (p *Proxy) elicit(c *connection, method string, params json.RawMessage) (any, error) {
	// An RPC rejection, not a fabricated answer, lets mcode retry a
	// questionnaire through session/request_permission when possible.
	unsupported := &acp.RPCError{Code: sdk.CodeMethodNotFound, Message: "Unsupported MiniMax Code callback or form."}
	var req struct {
		SessionID, Message, Mode string
		RequestedSchema          struct {
			Type       string
			Required   []string
			Properties map[string]property
		}
	}
	if method != "elicitation/create" || json.Unmarshal(params, &req) != nil || req.Mode != "form" || req.RequestedSchema.Type != "object" {
		return nil, unsupported
	}
	schema := req.RequestedSchema
	data := sdk.InteractionRequestedData{Title: "MiniMax Code", Description: sdk.RedactSensitiveText(req.Message),
		Presentation: sdk.InteractionPresentation{Kind: "question"}, Actions: []sdk.InteractionAction{
			{ID: "accept", Label: "Submit", Style: "primary"}, {ID: "decline", Label: "Decline", Style: "secondary"},
		}}
	for _, id := range schema.Required {
		if _, ok := schema.Properties[id]; !ok {
			return nil, unsupported
		}
	}
	for _, id := range slices.Sorted(maps.Keys(schema.Properties)) {
		v := schema.Properties[id]
		if id == "" {
			return nil, unsupported
		}
		label := v.Title
		if label == "" {
			label = id
		}
		input := sdk.InteractionInput{ID: id, Label: label, Description: v.Description, Required: slices.Contains(schema.Required, id)}
		options := v.OneOf
		switch v.Type {
		case "string":
			input.Type = "text"
			for _, e := range v.Enum {
				options = append(options, formChoice{e, e})
			}
			if len(options) > 0 {
				input.Type = "single_select"
			}
		case "boolean":
			input.Type = "boolean"
		case "array":
			input.Type = "multi_select"
			options = v.Items.AnyOf
			if len(options) == 0 {
				return nil, unsupported
			}
		default:
			return nil, unsupported
		}
		for _, o := range options {
			if o.Const == "" {
				return nil, unsupported
			}
			if o.Title == "" {
				o.Title = o.Const
			}
			input.Choices = append(input.Choices, sdk.InteractionChoice{Value: o.Const, DisplayName: o.Title})
		}
		data.Inputs = append(data.Inputs, input)
	}
	res := p.ask(c, req.SessionID, data, true)
	switch res.ActionID {
	case "accept":
		return object{"action": "accept", "content": res.Values}, nil
	case "decline":
		return object{"action": "decline"}, nil
	default:
		return object{"action": "cancel"}, nil
	}
}

func validAnswers(inputs []sdk.InteractionInput, values object) bool {
	for key := range values {
		if !slices.ContainsFunc(inputs, func(i sdk.InteractionInput) bool { return i.ID == key }) {
			return false
		}
	}
	for _, i := range inputs {
		v, ok := values[i.ID]
		if !ok {
			if i.Required {
				return false
			}
			continue
		}
		choice := func(val any) bool {
			return slices.ContainsFunc(i.Choices, func(o sdk.InteractionChoice) bool { return o.Value == val })
		}
		switch i.Type {
		case "text":
			if s, ok := v.(string); !ok || i.Required && strings.TrimSpace(s) == "" {
				return false
			}
		case "single_select":
			if !choice(v) {
				return false
			}
		case "multi_select":
			vs, ok := v.([]any)
			if !ok || i.Required && len(vs) == 0 {
				return false
			}
			for _, val := range vs {
				if !choice(val) {
					return false
				}
			}
		case "boolean":
			if _, ok := v.(bool); !ok {
				return false
			}
		}
	}
	return true
}

func (p *Proxy) respond(in sdk.InteractionRespondParams) (any, error) {
	s, err := p.lookup(in.SessionID, in.StreamID)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	t := s.turn
	if t == nil || t.scope.TurnID != in.TurnID || t.pending[in.InteractionID] == nil {
		return nil, sdk.ErrInteractionNotFound("")
	}
	a := t.pending[in.InteractionID]
	if !slices.ContainsFunc(a.data.Actions, func(v sdk.InteractionAction) bool { return v.ID == in.ActionID }) {
		return nil, sdk.ErrInteractionActionNotFound("")
	}
	if in.ResponseID == "" || a.form && in.ActionID == "accept" && !validAnswers(a.data.Inputs, in.Values) {
		return nil, invalid("Invalid interaction response.")
	}
	delete(t.pending, in.InteractionID)
	p.notify.InteractionResolved(t.scope, sdk.InteractionResolvedData{InteractionID: in.InteractionID, Outcome: "submitted", ActionID: in.ActionID})
	if len(t.pending) == 0 {
		s.state = "running"
		p.publishLocked(s)
	}
	a.reply <- in
	return sdk.InteractionRespondResult{Accepted: true, ResponseID: in.ResponseID, InteractionID: in.InteractionID}, nil
}

func (p *Proxy) cancelPendingLocked(t *turn) {
	for id, a := range t.pending {
		delete(t.pending, id)
		p.notify.InteractionResolved(t.scope, sdk.InteractionResolvedData{InteractionID: id, Outcome: "turn_ended"})
		close(a.reply)
	}
}
