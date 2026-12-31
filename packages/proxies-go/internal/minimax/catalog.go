package minimax

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

var optionOrder = []string{"model", "thinkingEffort", "contextWindow", "mode", "permissionMode"}

type choice struct{ Value, Name, Description string }
type option struct {
	ID, Name, Description, CurrentValue string
	Options                             []choice
}
type selection struct {
	ConfigOptions []option
	Modes         struct {
		CurrentModeID  string
		AvailableModes []struct{ ID, Name, Description string }
	}
	Models struct {
		CurrentModelID  string
		AvailableModels []struct{ ModelID, Name, Description string }
	}
}

func parseAvailableCommands(raw []any) []sdk.SlashCommand {
	const maxCommands = 256
	out := make([]sdk.SlashCommand, 0, len(raw))
	seen := make(map[string]bool, len(raw))
	for _, entry := range raw {
		if len(out) >= maxCommands {
			break
		}
		m, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		name, _ := m["name"].(string)
		name = strings.TrimSpace(name)
		if name == "" || strings.ContainsAny(name, " \t\r\n") {
			continue
		}
		if !strings.HasPrefix(name, "/") {
			name = "/" + name
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		desc, _ := m["description"].(string)
		desc = sdk.TruncateUTF8Bytes(sdk.RedactSensitiveText(strings.TrimSpace(desc)), 1024)
		hint := ""
		if inp, ok := m["input"].(map[string]any); ok {
			if h, ok := inp["hint"].(string); ok {
				hint = strings.TrimSpace(h)
			}
		}
		if hint == "" {
			if h, ok := m["inputHint"].(string); ok {
				hint = strings.TrimSpace(h)
			}
		}
		cmd := sdk.SlashCommand{
			Name:        sdk.TruncateUTF8Bytes(name, 128),
			Description: desc,
			Source:      "runtime",
		}
		if hint != "" {
			cmd.ArgHints = []sdk.SlashArgHint{{
				Kind:        "free",
				Placeholder: sdk.TruncateUTF8Bytes(sdk.RedactSensitiveText(hint), 256),
			}}
		}
		out = append(out, cmd)
	}
	return out
}

func mergeSlashCommands(c *connection, dynamic []sdk.SlashCommand) []sdk.SlashCommand {
	cmds := []sdk.SlashCommand{}
	seen := map[string]bool{}
	if c != nil && c.extension(btwMethod) {
		// BTW answers one question against the latest settled parent reply. It
		// has no independent transcript or durable sidechat.resume reference.
		cmds = append(cmds, sdk.SlashCommand{Name: "/btw", Description: "Ask a side question about the last settled reply", Source: "builtin", ArgHints: []sdk.SlashArgHint{{Kind: "free"}}})
		seen["/btw"] = true
	}
	for _, cmd := range dynamic {
		if cmd.Name == "" || seen[cmd.Name] {
			continue
		}
		seen[cmd.Name] = true
		cmds = append(cmds, cmd)
	}
	return cmds
}

func project(raw json.RawMessage, c *connection, dynamicCommands ...[]sdk.SlashCommand) sdk.CatalogResult {
	var sel selection
	_ = json.Unmarshal(raw, &sel)
	special := &sdk.SpecialCatalogs{}
	inputs := []sdk.InputDescriptor{{Type: "text"}}
	if c != nil && c.supportsImage() {
		inputs = append(inputs, sdk.InputDescriptor{Type: "localImage"})
	}
	var dyn []sdk.SlashCommand
	if len(dynamicCommands) > 0 {
		dyn = dynamicCommands[0]
	}
	actions := []sdk.CatalogActionDescriptor{
		{ID: "session.fork", Supported: c != nil && c.supportsFork()},
		{ID: "session.fork.atTurn", Supported: false},
	}
	cat := sdk.CatalogResult{
		Input:           inputs,
		ConfigOptions:   []sdk.ConfigOption{},
		SpecialCatalogs: special,
		Actions:         actions,
		SlashCommands:   mergeSlashCommands(c, dyn),
	}
	if len(sel.Models.AvailableModels) > 0 {
		model := option{ID: "model", Name: "Model", CurrentValue: sel.Models.CurrentModelID}
		for _, m := range sel.Models.AvailableModels {
			model.Options = append(model.Options, choice{m.ModelID, m.Name, m.Description})
		}
		sel.ConfigOptions = append(sel.ConfigOptions, model)
	}
	if len(sel.Modes.AvailableModes) > 0 {
		mode := option{ID: "mode", Name: "Mode", CurrentValue: sel.Modes.CurrentModeID}
		for _, m := range sel.Modes.AvailableModes {
			mode.Options = append(mode.Options, choice{m.ID, m.Name, m.Description})
		}
		sel.ConfigOptions = append(sel.ConfigOptions, mode)
	}
	for _, id := range optionOrder {
		for _, v := range sel.ConfigOptions {
			if v.ID != id || len(v.Options) == 0 {
				continue
			}
			o := sdk.ConfigOption{ID: id, DisplayName: v.Name, Description: v.Description, Binding: "turn", Control: "select"}
			if o.DisplayName == "" {
				o.DisplayName = id
			}
			for _, ch := range v.Options {
				if ch.Value == "" {
					continue
				}
				if ch.Name == "" {
					ch.Name = ch.Value
				}
				o.Choices = append(o.Choices, sdk.ConfigChoice{Value: ch.Value, DisplayName: ch.Name, Description: ch.Description})
				if ch.Value == v.CurrentValue {
					o.DefaultValue = ch.Value
				}
			}
			if len(o.Choices) == 0 {
				continue
			}
			switch id {
			case "model":
				o.Role = "model"
				special.Model = id
			case "thinkingEffort":
				o.Role = "effort"
				special.Thinking = id
			case "permissionMode":
				o.Role = "approval_mode"
				o.ModeKind = "provider-native"
				special.ApprovalMode = id
			}
			cat.ConfigOptions = append(cat.ConfigOptions, o)
			break
		}
	}
	return revision(cat)
}

func revision(cat sdk.CatalogResult) sdk.CatalogResult {
	cat.CatalogRevision = ""
	b, _ := json.Marshal(cat)
	cat.CatalogRevision = fmt.Sprintf("minimax-%x", sha256.Sum256(b))
	return cat
}

func (p *Proxy) catalog(ctx context.Context) (sdk.CatalogResult, error) {
	p.mu.Lock()
	if p.session != nil {
		cat := p.session.catalog
		p.mu.Unlock()
		return cat, nil
	}
	p.mu.Unlock()
	return p.preview(ctx, nil)
}

// Before attachment, obtain real native choices from a disposable ACP
// reservation. No prompt is sent, so the runtime creates no conversation.
func (p *Proxy) preview(ctx context.Context, model any) (sdk.CatalogResult, error) {
	var empty sdk.CatalogResult
	c, err := p.connect(ctx)
	if err != nil {
		return empty, err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return empty, sdk.ErrRuntimeUnavailable("Missing working directory.", false)
	}
	raw, err := c.call(ctx, "session/new", object{"cwd": cwd, "mcpServers": []object{}})
	if err != nil {
		return empty, runtimeError(err)
	}
	var res struct{ SessionID string }
	if json.Unmarshal(raw, &res) != nil || res.SessionID == "" {
		return empty, sdk.ErrRuntimeError("Invalid catalog session.", false)
	}
	defer c.call(ctx, "session/close", object{"sessionId": res.SessionID})
	p.mu.Lock()
	cmds := slices.Clone(p.commands)
	p.mu.Unlock()
	s := &session{native: res.SessionID, conn: c, commands: cmds, catalog: project(raw, c, cmds)}
	if model != nil {
		if err := p.apply(ctx, s, sdk.ConfigMap{"model": model}); err != nil {
			return empty, err
		}
	}
	return s.catalog, nil
}

func (p *Proxy) resolve(ctx context.Context, in sdk.CatalogResolveParams) (any, error) {
	if in.SessionID != "" {
		if _, err := p.lookup(in.SessionID, in.StreamID); err != nil {
			return nil, err
		}
	}
	cat, err := p.catalog(ctx)
	if err != nil {
		return nil, err
	}
	if model := in.TurnConfig["model"]; model != nil && model != current(cat, "model") {
		cat, err = p.preview(ctx, model)
		if err != nil {
			return nil, err
		}
	}
	defaults := sdk.ConfigMap{}
	for _, o := range cat.ConfigOptions {
		if v := in.TurnConfig[o.ID]; allows(o, v) {
			defaults[o.ID] = v
		} else if o.DefaultValue != nil {
			defaults[o.ID] = o.DefaultValue
		}
	}
	return sdk.CatalogResolveResult{CatalogResult: cat, ResolvedDefaults: sdk.ResolvedDefaults{SessionConfig: sdk.ConfigMap{}, TurnConfig: defaults}}, nil
}

func current(cat sdk.CatalogResult, id string) any {
	for _, o := range cat.ConfigOptions {
		if o.ID == id {
			return o.DefaultValue
		}
	}
	return nil
}
func allows(o sdk.ConfigOption, v any) bool {
	return slices.ContainsFunc(o.Choices, func(c sdk.ConfigChoice) bool { return c.Value == v })
}

func (p *Proxy) apply(ctx context.Context, s *session, cfg sdk.ConfigMap) error {
	for id := range cfg {
		if !slices.Contains(optionOrder, id) && id != "gian.translation" {
			return sdk.ErrConfigValueInvalid("Unknown MiniMax Code option.")
		}
	}
	// Model changes can replace both effort and context window choices.
	for _, id := range optionOrder {
		requested := cfg[id]
		// ACP scopes permissions to the process. Never carry a per-turn
		// elevation into a later turn that did not request it.
		if id == "permissionMode" && requested == nil && s.initialPermission != "" {
			requested = s.initialPermission
		}
		if requested == nil {
			continue
		}
		value, ok := requested.(string)
		if !ok || value == "" {
			return sdk.ErrConfigValueInvalid("Invalid " + id + ".")
		}
		p.mu.Lock()
		cat := s.catalog
		p.mu.Unlock()
		if value == current(cat, id) {
			continue
		}
		if !slices.ContainsFunc(cat.ConfigOptions, func(o sdk.ConfigOption) bool { return o.ID == id && allows(o, value) }) {
			return sdk.ErrConfigValueInvalid("Unavailable MiniMax Code " + id + ".")
		}
		method := "session/set_config_option"
		params := object{"sessionId": s.native, "configId": id, "value": value}
		if id == "mode" {
			method = "session/set_mode"
			params = object{"sessionId": s.native, "modeId": value}
		}
		raw, err := s.conn.call(ctx, method, params)
		if id == "model" && isRPC(err, -32601) {
			raw, err = s.conn.call(ctx, "session/set_model", object{"sessionId": s.native, "modelId": value})
		}
		if isRPC(err, -32602) {
			return sdk.ErrConfigValueInvalid("MiniMax Code rejected " + id + ".")
		}
		if err != nil {
			return runtimeError(err)
		}
		p.mu.Lock()
		p.refreshLocked(s, raw, id, value)
		p.mu.Unlock()
	}
	return nil
}

func (p *Proxy) refreshLocked(s *session, raw json.RawMessage, id, value string) {
	old := s.catalog
	next := project(raw, s.conn, s.commands)
	if len(next.ConfigOptions) == 0 {
		next = old
		next.ConfigOptions = slices.Clone(old.ConfigOptions)
		next.SlashCommands = mergeSlashCommands(s.conn, s.commands)
	} else if current(next, "mode") == nil {
		for _, o := range old.ConfigOptions {
			if o.ID == "mode" {
				next.ConfigOptions = append(next.ConfigOptions, o)
			}
		}
	}
	for i, o := range next.ConfigOptions {
		if o.ID == id && allows(o, value) {
			next.ConfigOptions[i].DefaultValue = value
		}
	}
	s.catalog = revision(next)
	if p.sessions[s.id] == s && s.catalog.CatalogRevision != old.CatalogRevision {
		p.publishLocked(s)
	}
}
