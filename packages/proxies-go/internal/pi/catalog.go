package pi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	sdk "github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

func configure(ctx context.Context, r *rpc, cfg sdk.ConfigMap) (int64, error) {
	var contextWindow int64
	if value := cfg["model"]; value != nil && value != "" {
		name, _ := value.(string)
		provider, id, ok := strings.Cut(name, "/")
		if !ok || provider == "" || id == "" {
			return 0, sdk.ErrConfigValueInvalid("Expected provider/modelId.")
		}
		var updated model
		if err := r.call(ctx, "set_model", object{"provider": provider, "modelId": id}, &updated); err != nil {
			return 0, err
		}
		if updated.ContextWindow > 0 {
			contextWindow = updated.ContextWindow
		}
	}
	if value := cfg["thinking"]; value != nil && value != "" {
		level, ok := value.(string)
		var supported struct{ Levels []string }
		if err := r.call(ctx, "get_available_thinking_levels", nil, &supported); err != nil {
			return contextWindow, err
		}
		if !ok || !slices.Contains(supported.Levels, level) {
			return contextWindow, sdk.ErrConfigValueInvalid("Unsupported Pi thinking level.")
		}
		return contextWindow, r.call(ctx, "set_thinking_level", object{"level": level}, nil)
	}
	return contextWindow, nil
}

func readCatalog(ctx context.Context, r *rpc, current state) (sdk.CatalogResult, error) {
	cat := sdk.CatalogResult{
		Input:         []sdk.InputDescriptor{{Type: "text"}, {Type: "localImage"}},
		ConfigOptions: []sdk.ConfigOption{}, SpecialCatalogs: &sdk.SpecialCatalogs{},
		SlashCommands: []sdk.SlashCommand{},
		Actions: []sdk.CatalogActionDescriptor{
			{ID: "session.fork", Supported: true},
			{ID: "session.fork.atTurn", Supported: true},
		},
	}
	var models struct{ Models []model }
	var thinking struct{ Levels []string }
	var commands struct {
		Commands []struct {
			Name, Description string
			SourceInfo        struct{ Scope string }
		}
	}
	if err := r.call(ctx, "get_available_models", nil, &models); err != nil {
		return cat, err
	}
	if err := r.call(ctx, "get_available_thinking_levels", nil, &thinking); err != nil {
		return cat, err
	}
	if err := r.call(ctx, "get_commands", nil, &commands); err != nil {
		return cat, err
	}
	add := func(id, label, value string, choices []sdk.ConfigChoice) {
		option := sdk.ConfigOption{ID: id, DisplayName: label, Binding: "turn", Control: "select", Choices: choices}
		for _, c := range choices {
			if c.Value == value {
				option.DefaultValue = value
			}
		}
		cat.ConfigOptions = append(cat.ConfigOptions, option)
	}
	var choices []sdk.ConfigChoice
	seen := map[string]bool{}
	for _, m := range models.Models {
		value := m.Provider + "/" + m.ID
		if m.Provider == "" || m.ID == "" || seen[value] {
			continue
		}
		seen[value] = true
		choices = append(choices, sdk.ConfigChoice{Value: value, DisplayName: value, Description: m.Name})
	}
	if len(choices) > 0 {
		add("model", "Model", current.Model.Provider+"/"+current.Model.ID, choices)
		cat.SpecialCatalogs.Model = "model"
	}
	choices = nil
	for _, level := range thinking.Levels {
		if level != "" {
			choices = append(choices, sdk.ConfigChoice{Value: level, DisplayName: level})
		}
	}
	if len(choices) > 0 {
		add("thinking", "Thinking", current.ThinkingLevel, choices)
		cat.SpecialCatalogs.Thinking = "thinking"
	}
	for _, command := range commands.Commands {
		if command.Name == "" {
			continue
		}
		source := "user"
		if command.SourceInfo.Scope == "project" {
			source = "project"
		}
		cat.SlashCommands = append(cat.SlashCommands, sdk.SlashCommand{Name: "/" + strings.TrimPrefix(command.Name, "/"), Source: source, Description: command.Description, ArgHints: []sdk.SlashArgHint{}})
	}
	raw, _ := json.Marshal(cat)
	cat.CatalogRevision = fmt.Sprintf("%x", sha256.Sum256(raw))
	return cat, nil
}

func (p *Proxy) catalog(ctx context.Context, args sdk.CatalogResolveParams, resolve bool) (any, error) {
	var s *session
	if args.SessionID != "" {
		s = p.sessions[args.SessionID]
		if s == nil {
			return nil, sdk.ErrSessionNotFound("Unknown Pi session.")
		}
		if s.client.exited() {
			return nil, sdk.ErrSessionStale("Pi RPC exited.")
		}
		if args.StreamID != s.info.StreamID {
			return nil, sdk.ErrSessionStale("Stale Pi catalog stream.")
		}
	} else if len(p.sessions) == 1 {
		for _, sole := range p.sessions {
			s = sole
		}
	}
	var r *rpc
	// Model-specific thinking levels come from Pi, never from a hardcoded
	// mapping. Draft selection must not change an active conversation, and a
	// session opened without a confirmed model may hold stale pre-login state.
	if s == nil || !s.hasConfirmedModel() || resolve && len(args.TurnConfig) > 0 {
		cwd := ""
		if s != nil {
			cwd = s.cwd
		}
		var err error
		r, err = launch(p.bin, cwd, idleEvent, func() {})
		if err != nil {
			return nil, err
		}
		defer r.close()
		if _, err := configure(ctx, r, args.TurnConfig); err != nil {
			return nil, err
		}
	} else {
		r = s.client
	}
	var current state
	if err := r.call(ctx, "get_state", nil, &current); err != nil {
		return nil, err
	}
	cat, err := readCatalog(ctx, r, current)
	if err != nil || !resolve {
		return cat, err
	}
	defaults := sdk.ResolvedDefaults{SessionConfig: sdk.ConfigMap{}, TurnConfig: sdk.ConfigMap{}}
	for _, opt := range cat.ConfigOptions {
		if opt.DefaultValue != nil {
			defaults.TurnConfig[opt.ID] = opt.DefaultValue
		}
	}
	return sdk.CatalogResolveResult{CatalogResult: cat, ResolvedDefaults: defaults}, nil
}
