package codex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

type codexModel struct {
	ID                       string            `json:"id"`
	Model                    string            `json:"model"`
	DisplayName              string            `json:"displayName"`
	Description              string            `json:"description"`
	Hidden                   bool              `json:"hidden"`
	IsDefault                bool              `json:"isDefault"`
	DefaultReasoningEffort   string            `json:"defaultReasoningEffort"`
	SupportedReasoningEffort []json.RawMessage `json:"supportedReasoningEfforts"`
	ServiceTiers             []json.RawMessage `json:"serviceTiers"`
	AdditionalSpeedTiers     []json.RawMessage `json:"additionalSpeedTiers"`
}

func (m codexModel) effectiveID() string {
	if m.ID != "" {
		return m.ID
	}
	return m.Model
}

func (m codexModel) efforts() []string {
	var out []string
	seen := make(map[string]struct{})
	for _, raw := range m.SupportedReasoningEffort {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil && s != "" {
			if _, dup := seen[s]; !dup {
				seen[s] = struct{}{}
				out = append(out, s)
			}
			continue
		}
		var obj struct {
			ReasoningEffort string `json:"reasoningEffort"`
		}
		if err := json.Unmarshal(raw, &obj); err == nil && obj.ReasoningEffort != "" {
			if _, dup := seen[obj.ReasoningEffort]; !dup {
				seen[obj.ReasoningEffort] = struct{}{}
				out = append(out, obj.ReasoningEffort)
			}
		}
	}
	return out
}

func (m codexModel) fastTierInfo() (bool, string, string) {
	all := append(append([]json.RawMessage(nil), m.ServiceTiers...), m.AdditionalSpeedTiers...)
	for _, raw := range all {
		var s string
		if err := json.Unmarshal(raw, &s); err == nil && s == "fast" {
			return true, "Fast", "Use the Codex Fast service tier for this turn."
		}
		var obj struct {
			ID          string `json:"id"`
			DisplayName string `json:"displayName"`
			Description string `json:"description"`
		}
		if err := json.Unmarshal(raw, &obj); err == nil && obj.ID == "fast" {
			name := obj.DisplayName
			if name == "" {
				name = "Fast"
			}
			desc := obj.Description
			if desc == "" {
				desc = "Use the Codex Fast service tier for this turn."
			}
			return true, name, desc
		}
	}
	return false, "", ""
}

// BuildCatalog queries codex app-server's model/list and skills/list to build
// the canonical gian.proxy CatalogResult.
func BuildCatalog(ctx context.Context, client *AppServerClient, firstCWD string) (proxysdk.CatalogResult, error) {
	models, err := listAllModels(ctx, client)
	if err != nil {
		return proxysdk.CatalogResult{}, err
	}

	var visible []codexModel
	for _, m := range models {
		if !m.Hidden && m.effectiveID() != "" {
			visible = append(visible, m)
		}
	}

	input := []proxysdk.InputDescriptor{
		{Type: "text"},
		{Type: "localFile"},
		{Type: "localImage"},
		{Type: "skill"},
	}

	configOptions := []proxysdk.ConfigOption{
		{
			ID:           "gian.translation",
			DisplayName:  "Text-only translation",
			Binding:      "session",
			Control:      "boolean",
			Required:     false,
			DefaultValue: false,
		},
	}

	special := &proxysdk.SpecialCatalogs{}

	var (
		defaultModel    *codexModel
		effortList      []string
		effortSeen      = make(map[string]struct{})
		firstDefEffort  string
		fastModels      []any
		fastName        string
		fastDescription string
	)

	if len(visible) > 0 {
		modelChoices := make([]proxysdk.ConfigChoice, 0, len(visible))
		for i := range visible {
			m := &visible[i]
			id := m.effectiveID()
			if m.IsDefault && defaultModel == nil {
				defaultModel = m
			}
			name := m.DisplayName
			if name == "" {
				name = id
			}
			modelChoices = append(modelChoices, proxysdk.ConfigChoice{
				Value:       id,
				DisplayName: name,
				Description: m.Description,
			})
			for _, eff := range m.efforts() {
				if _, ok := effortSeen[eff]; !ok {
					effortSeen[eff] = struct{}{}
					effortList = append(effortList, eff)
				}
			}
			if firstDefEffort == "" && m.DefaultReasoningEffort != "" {
				firstDefEffort = m.DefaultReasoningEffort
			}
			if hasFast, fn, fd := m.fastTierInfo(); hasFast {
				fastModels = append(fastModels, id)
				if fastName == "" {
					fastName = fn
					fastDescription = fd
				}
			}
		}
		if defaultModel == nil {
			defaultModel = &visible[0]
		}
		configOptions = append(configOptions, proxysdk.ConfigOption{
			ID:           "model",
			DisplayName:  "Model",
			Binding:      "turn",
			Control:      "select",
			Required:     false,
			DefaultValue: defaultModel.effectiveID(),
			Choices:      modelChoices,
		})
		special.Model = "model"
	}

	if len(effortList) > 0 {
		effChoices := make([]proxysdk.ConfigChoice, 0, len(effortList))
		for _, eff := range effortList {
			effChoices = append(effChoices, proxysdk.ConfigChoice{
				Value:       eff,
				DisplayName: eff,
			})
		}
		var defEff any = effortList[0]
		if defaultModel != nil && defaultModel.DefaultReasoningEffort != "" {
			if _, ok := effortSeen[defaultModel.DefaultReasoningEffort]; ok {
				defEff = defaultModel.DefaultReasoningEffort
			}
		} else if firstDefEffort != "" {
			if _, ok := effortSeen[firstDefEffort]; ok {
				defEff = firstDefEffort
			}
		}
		configOptions = append(configOptions, proxysdk.ConfigOption{
			ID:           "effort",
			DisplayName:  "Effort",
			Binding:      "turn",
			Control:      "select",
			Required:     false,
			DefaultValue: defEff,
			Choices:      effChoices,
		})
		special.Thinking = "effort"
	}

	configOptions = append(configOptions, proxysdk.ConfigOption{
		ID:           "approval_mode",
		DisplayName:  "Approval",
		Description:  "Choose how Codex actions are approved for this turn.",
		Binding:      "turn",
		Control:      "select",
		Required:     false,
		DefaultValue: "ask",
		Choices: []proxysdk.ConfigChoice{
			{Value: "ask", DisplayName: "Ask for approval", Description: "Always ask to edit external files and use the internet."},
			{Value: "auto", DisplayName: "Approve for me", Description: "Let Codex review approval requests automatically."},
			{Value: "plan", DisplayName: "Plan (read-only)", Description: "Inspect the workspace in read-only sandbox mode without editing files."},
			{Value: "read-only", DisplayName: "Read-only", Description: "Run in Codex's read-only sandbox policy."},
			{Value: "full-access", DisplayName: "Full access", Description: "Run without sandbox restrictions or approval prompts."},
			{Value: "custom", DisplayName: "Custom (config.toml)", Description: "Use the permission configuration loaded from config.toml."},
		},
	})
	special.ApprovalMode = "approval_mode"

	if len(fastModels) > 0 {
		opt := proxysdk.ConfigOption{
			ID:           "service_tier",
			DisplayName:  fastName,
			Description:  fastDescription,
			Binding:      "turn",
			Control:      "boolean",
			Required:     false,
			DefaultValue: false,
		}
		if len(fastModels) < len(visible) {
			opt.EnabledWhen = []proxysdk.ConfigCondition{
				{OptionID: "model", OneOf: fastModels},
			}
		}
		configOptions = append(configOptions, opt)
		special.Fast = "service_tier"
	}

	actions := []proxysdk.CatalogActionDescriptor{
		{ID: "sidechat.create", Supported: true},
		{ID: "session.fork", Supported: true},
		{ID: "session.fork.atTurn", Supported: true},
	}

	slashCommands := buildSlashCommands(ctx, client, firstCWD)

	revPayload, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"input":           input,
		"configOptions":   configOptions,
		"specialCatalogs": special,
		"actions":         actions,
	})
	sum := sha256.Sum256(revPayload)
	revision := "catalog-" + hex.EncodeToString(sum[:])[:24]

	return proxysdk.CatalogResult{
		CatalogRevision: revision,
		Input:           input,
		ConfigOptions:   configOptions,
		SpecialCatalogs: special,
		Actions:         actions,
		SlashCommands:   slashCommands,
	}, nil
}

func listAllModels(ctx context.Context, client *AppServerClient) ([]codexModel, error) {
	var all []codexModel
	var cursor *string
	seen := make(map[string]bool)
	for page := 0; page < 20; page++ {
		params := map[string]any{
			"limit":         100,
			"includeHidden": true,
		}
		if cursor != nil && *cursor != "" {
			params["cursor"] = *cursor
		}
		raw, err := client.Call(ctx, "model/list", params, defaultRPCTimeout)
		if err != nil {
			return nil, err
		}
		var resp struct {
			Data       []codexModel `json:"data"`
			Models     []codexModel `json:"models"`
			NextCursor *string      `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &resp); err != nil {
			return nil, proxysdk.ErrRuntimeError("Failed to parse Codex model/list response.", false)
		}
		batch := resp.Data
		if len(batch) == 0 && resp.Models != nil {
			batch = resp.Models
		}
		if batch == nil {
			return nil, proxysdk.ErrRuntimeError("Codex model/list response has no model array.", false)
		}
		all = append(all, batch...)
		if resp.NextCursor == nil || *resp.NextCursor == "" {
			return all, nil
		}
		cursor = resp.NextCursor
		if seen[*cursor] {
			return nil, proxysdk.ErrRuntimeError("Codex model/list repeated a page cursor.", false)
		}
		seen[*cursor] = true
	}
	return nil, proxysdk.ErrRuntimeError("Codex model/list exceeded the page limit.", false)
}

type codexSkill struct {
	Name             string `json:"name"`
	Description      string `json:"description"`
	ShortDescription string `json:"shortDescription"`
	Scope            string `json:"scope"`
	Path             string `json:"path"`
	Enabled          *bool  `json:"enabled"`
	Interface        *struct {
		ShortDescription string `json:"shortDescription"`
	} `json:"interface"`
}

func buildSlashCommands(ctx context.Context, client *AppServerClient, firstCWD string) []proxysdk.SlashCommand {
	ordered := []string{"/clear", "/compact", "/new"}
	byName := map[string]proxysdk.SlashCommand{
		"/clear": {
			Name:        "/clear",
			Description: "Clear the current Codex conversation and start a fresh native thread.",
			Source:      "builtin",
			ArgHints:    []proxysdk.SlashArgHint{},
		},
		"/compact": {
			Name:        "/compact",
			Description: "Summarize the conversation to free tokens.",
			Source:      "builtin",
			ArgHints:    []proxysdk.SlashArgHint{},
		},
		"/new": {
			Name:        "/new",
			Description: "Start a new conversation inside the same CLI session.",
			Source:      "builtin",
			ArgHints:    []proxysdk.SlashArgHint{},
		},
	}

	params := map[string]any{}
	if firstCWD != "" {
		params["cwds"] = []string{firstCWD}
	}
	raw, err := client.Call(ctx, "skills/list", params, 10*time.Second)
	if err == nil {
		skills := extractCodexSkills(raw)
		for _, sk := range skills {
			if sk.Name == "" {
				continue
			}
			cmdName := "/" + strings.TrimPrefix(sk.Name, "/")
			desc := sk.Name
			if sk.Interface != nil && sk.Interface.ShortDescription != "" {
				desc = sk.Interface.ShortDescription
			} else if sk.ShortDescription != "" {
				desc = sk.ShortDescription
			} else if sk.Description != "" {
				desc = sk.Description
			}
			src := "user"
			scopeKey := "user"
			switch sk.Scope {
			case "repo", "project":
				src = "project"
				scopeKey = "workspace:" + firstCWD
			case "system", "admin":
				src = "builtin"
				scopeKey = "system"
			}
			disabled := sk.Enabled != nil && !*sk.Enabled
			cid := proxysdk.StableCustomizationID(PluginID, "skill", scopeKey, sk.Path, sk.Name)
			if _, exists := byName[cmdName]; !exists {
				ordered = append(ordered, cmdName)
			}
			byName[cmdName] = proxysdk.SlashCommand{
				Name:            cmdName,
				Description:     desc,
				Source:          src,
				ArgHints:        []proxysdk.SlashArgHint{},
				Disabled:        disabled,
				CustomizationID: cid,
			}
		}
	}

	result := make([]proxysdk.SlashCommand, 0, len(ordered))
	for _, name := range ordered {
		result = append(result, byName[name])
	}
	return result
}

func extractCodexSkills(raw json.RawMessage) []codexSkill {
	var resp struct {
		Data []struct {
			Skills []codexSkill `json:"skills"`
		} `json:"data"`
		Skills []codexSkill `json:"skills"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		return nil
	}
	var out []codexSkill
	out = append(out, resp.Skills...)
	for _, entry := range resp.Data {
		out = append(out, entry.Skills...)
	}
	return out
}

// defaultCatalogOptions returns the baseline Codex config options advertised
// even before catalog.list has fetched dynamic models from the app-server.
func defaultCatalogOptions() []proxysdk.ConfigOption {
	return []proxysdk.ConfigOption{
		{
			ID:           "gian.translation",
			DisplayName:  "Text-only translation",
			Binding:      "session",
			Control:      "boolean",
			Required:     false,
			DefaultValue: false,
		},
		{
			ID:           "approval_mode",
			DisplayName:  "Approval",
			Description:  "Choose how Codex actions are approved for this turn.",
			Binding:      "turn",
			Control:      "select",
			Required:     false,
			DefaultValue: "ask",
			Choices: []proxysdk.ConfigChoice{
				{Value: "ask", DisplayName: "Ask for approval", Description: "Always ask to edit external files and use the internet."},
				{Value: "auto", DisplayName: "Approve for me", Description: "Let Codex review approval requests automatically."},
				{Value: "plan", DisplayName: "Plan (read-only)", Description: "Inspect the workspace in read-only sandbox mode without editing files."},
				{Value: "read-only", DisplayName: "Read-only", Description: "Run in Codex's read-only sandbox policy."},
				{Value: "full-access", DisplayName: "Full access", Description: "Run without sandbox restrictions or approval prompts."},
				{Value: "custom", DisplayName: "Custom (config.toml)", Description: "Use the permission configuration loaded from config.toml."},
			},
		},
	}
}

func asFiniteNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return 0, false
		}
		return n, true
	case float32:
		f := float64(n)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case json.Number:
		f, err := n.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return f, true
	default:
		return 0, false
	}
}

func isValidConfigValue(v any) bool {
	if v == nil {
		return true
	}
	switch v.(type) {
	case string, bool:
		return true
	default:
		_, ok := asFiniteNumber(v)
		return ok
	}
}

func configValuesEqual(a, b any) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	switch av := a.(type) {
	case string:
		bv, ok := b.(string)
		return ok && av == bv
	case bool:
		bv, ok := b.(bool)
		return ok && av == bv
	default:
		an, okA := asFiniteNumber(a)
		bn, okB := asFiniteNumber(b)
		return okA && okB && an == bn
	}
}

func resolveCatalogConfigDefaults(options []proxysdk.ConfigOption, binding string, requested proxysdk.ConfigMap) proxysdk.ConfigMap {
	resolved := make(proxysdk.ConfigMap)
	for _, opt := range options {
		if opt.Binding != binding {
			continue
		}
		if val, ok := requested[opt.ID]; ok {
			if isValidConfigValue(val) {
				resolved[opt.ID] = val
			}
			continue
		}
		if isValidConfigValue(opt.DefaultValue) {
			resolved[opt.ID] = opt.DefaultValue
		}
	}
	return resolved
}

func catalogConditionsMatch(conditions []proxysdk.ConfigCondition, resolved proxysdk.ConfigMap) bool {
	for _, cond := range conditions {
		val, exists := resolved[cond.OptionID]
		if !exists {
			return false
		}
		matched := false
		for _, candidate := range cond.OneOf {
			if configValuesEqual(candidate, val) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// validateCatalogConfig enforces catalog schema, binding, control type,
// choices, constraints, visibleWhen, enabledWhen, and required rules matching
// legacy codex-proxy validateCatalogConfig (CX-P1-10).
func validateCatalogConfig(options []proxysdk.ConfigOption, config proxysdk.ConfigMap, binding string) (proxysdk.ConfigMap, error) {
	advertised := make(map[string]proxysdk.ConfigOption, len(options))
	for _, opt := range options {
		advertised[opt.ID] = opt
	}

	next := make(proxysdk.ConfigMap, len(config))
	for configID, val := range config {
		opt, ok := advertised[configID]
		if !ok {
			return nil, proxysdk.ErrConfigValueInvalid(fmt.Sprintf("Unknown config option %s.", configID))
		}
		if opt.Binding != binding {
			return nil, proxysdk.ErrConfigBindingInvalid(fmt.Sprintf("Codex config %s is %s-bound, not %s-bound.", configID, opt.Binding, binding))
		}
		if !isValidConfigValue(val) {
			return nil, proxysdk.ErrConfigValueInvalid(fmt.Sprintf("Codex config %s must be a config value.", configID))
		}
		switch opt.Control {
		case "select":
			if val != nil {
				matched := false
				for _, ch := range opt.Choices {
					if configValuesEqual(ch.Value, val) {
						matched = true
						break
					}
				}
				if !matched {
					return nil, proxysdk.ErrConfigValueInvalid(fmt.Sprintf("Unknown choice for %s.", configID))
				}
			}
		case "boolean":
			if val != nil {
				if _, ok := val.(bool); !ok {
					return nil, proxysdk.ErrConfigValueInvalid(fmt.Sprintf("%s must be a boolean.", configID))
				}
			}
		case "number":
			if val != nil {
				num, ok := asFiniteNumber(val)
				if !ok {
					return nil, proxysdk.ErrConfigValueInvalid(fmt.Sprintf("%s must be a number.", configID))
				}
				if minV, hasMin := asFiniteNumber(opt.Constraints["minimum"]); hasMin && num < minV {
					return nil, proxysdk.ErrConfigValueInvalid(fmt.Sprintf("%s is below its minimum.", configID))
				}
				if maxV, hasMax := asFiniteNumber(opt.Constraints["maximum"]); hasMax && num > maxV {
					return nil, proxysdk.ErrConfigValueInvalid(fmt.Sprintf("%s exceeds its maximum.", configID))
				}
				if stepV, hasStep := asFiniteNumber(opt.Constraints["step"]); hasStep && stepV > 0 {
					origin := 0.0
					if minV, hasMin := asFiniteNumber(opt.Constraints["minimum"]); hasMin {
						origin = minV
					}
					units := (num - origin) / stepV
					if math.Abs(units-math.Round(units)) > 1e-9 {
						return nil, proxysdk.ErrConfigValueInvalid(fmt.Sprintf("%s does not match its step.", configID))
					}
				}
			}
		case "text":
			if val != nil {
				str, ok := val.(string)
				if !ok {
					return nil, proxysdk.ErrConfigValueInvalid(fmt.Sprintf("%s must be text.", configID))
				}
				length := float64(utf8.RuneCountInString(str))
				if minL, hasMin := asFiniteNumber(opt.Constraints["minimumLength"]); hasMin && length < minL {
					return nil, proxysdk.ErrConfigValueInvalid(fmt.Sprintf("%s is shorter than its minimum length.", configID))
				}
				if maxL, hasMax := asFiniteNumber(opt.Constraints["maximumLength"]); hasMax && length > maxL {
					return nil, proxysdk.ErrConfigValueInvalid(fmt.Sprintf("%s exceeds its maximum length.", configID))
				}
			}
		}
		next[configID] = val
	}

	resolved := resolveCatalogConfigDefaults(options, binding, next)
	for _, opt := range options {
		if opt.Binding != binding {
			continue
		}
		visible := catalogConditionsMatch(opt.VisibleWhen, resolved)
		enabled := catalogConditionsMatch(opt.EnabledWhen, resolved)
		if _, explicit := next[opt.ID]; explicit && (!visible || !enabled) {
			return nil, proxysdk.ErrConfigValueInvalid(fmt.Sprintf("%s is not currently enabled.", opt.ID))
		}
		if opt.Required && visible && enabled {
			if val, ok := resolved[opt.ID]; !ok || val == nil {
				return nil, proxysdk.ErrConfigRequired(fmt.Sprintf("%s is required.", opt.ID))
			}
		}
	}
	return next, nil
}
