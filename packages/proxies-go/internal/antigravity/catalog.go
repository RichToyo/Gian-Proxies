package antigravity

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	productionCLIModelsTimeout = 22 * time.Second
	coldCatalogTTL             = 30 * time.Second
	projectedThinkingID        = "thinking"
)

var (
	effortLevelsOrder = []string{"low", "medium", "high", "xhigh", "max"}
	variantSuffixRe   = regexp.MustCompile(`-(low|medium|high|xhigh|max)$`)
	variantLabelRe    = regexp.MustCompile(`(?i)^(.*?)\s*\((Low|Medium|High|XHigh|Max)\)$`)
	effortOptionIDs   = map[string]bool{
		"thought_level":  true,
		"thinking_level": true,
		"thinking":       true,
	}
	agyOptionIDs = map[string]bool{
		"agy_terminal_sandbox": true,
		"agy_tool_permission":  true,
		"agy_outside_files":    true,
	}
	knownAgyModes = map[string]bool{
		"default":      true,
		"accept-edits": true,
		"auto":         true,
		"plan":         true,
	}
)

// AgyLaunchProfile captures process-level launch settings for one agy lane.
type AgyLaunchProfile struct {
	HostOnly         bool     `json:",omitempty"`
	ExternalMCPNames []string `json:",omitempty"`
	NeverAsk         bool
	Settings         map[string]any
}

// Key returns a deterministic lane cache key.
func (p AgyLaunchProfile) Key() string {
	b, _ := proxysdk.MarshalCompactJSON(p)
	return string(b)
}

// ValidatePermissionOptions rejects unknown or non-string values for the 3 agy
// launch permission options before any lane process is started.
func ValidatePermissionOptions(cfg proxysdk.ConfigMap) error {
	if raw, ok := cfg["agy_terminal_sandbox"]; ok && raw != nil {
		v, ok := raw.(string)
		if !ok || (v != "agy-settings" && v != "on" && v != "off") {
			return proxysdk.ErrConfigValueInvalid("Invalid agy_terminal_sandbox value.")
		}
	}
	if raw, ok := cfg["agy_tool_permission"]; ok && raw != nil {
		v, ok := raw.(string)
		if !ok || (v != "agy-settings" && v != "request-review" && v != "proceed-in-sandbox" && v != "always-proceed") {
			return proxysdk.ErrConfigValueInvalid("Invalid agy_tool_permission value.")
		}
	}
	if raw, ok := cfg["agy_outside_files"]; ok && raw != nil {
		v, ok := raw.(string)
		if !ok || (v != "agy-settings" && v != "ask" && v != "allow") {
			return proxysdk.ErrConfigValueInvalid("Invalid agy_outside_files value.")
		}
	}
	return nil
}

// BuildLaunchProfile resolves the agy lane launch profile from session config. A bot or
// one of its Workers (see hostWantsNoQuestions) runs with --dangerously-skip-permissions.
func BuildLaunchProfile(cfg proxysdk.ConfigMap, neverAsks bool) AgyLaunchProfile {
	if neverAsks {
		return AgyLaunchProfile{NeverAsk: true}
	}
	settings := map[string]any{}
	if v, ok := cfg["agy_terminal_sandbox"].(string); ok {
		switch v {
		case "on":
			settings["enableTerminalSandbox"] = true
		case "off":
			settings["enableTerminalSandbox"] = false
		}
	}
	if v, ok := cfg["agy_tool_permission"].(string); ok && v != "" && v != "agy-settings" {
		settings["toolPermission"] = v
	}
	if v, ok := cfg["agy_outside_files"].(string); ok {
		switch v {
		case "ask":
			settings["allowNonWorkspaceAccess"] = false
		case "allow":
			settings["allowNonWorkspaceAccess"] = true
		}
	}
	if len(settings) == 0 {
		return AgyLaunchProfile{}
	}
	return AgyLaunchProfile{Settings: settings}
}

// ColdModeOption returns the default agy mode selector (or liveMode when observed).
func ColdModeOption(liveMode *ACPConfigOption) ACPConfigOption {
	if liveMode != nil && liveMode.Type == "select" && len(liveMode.Options) > 0 {
		cloned := *liveMode
		choices := flattenACPChoices(liveMode.Options)
		for _, c := range choices {
			if c.Value == "default" {
				cloned.CurrentValue = "default"
				break
			}
		}
		return cloned
	}
	optsRaw, _ := proxysdk.MarshalCompactJSON([]map[string]any{
		{"value": "default", "name": "Default", "description": "Ask before edits and commands, per your permission settings."},
		{"value": "accept-edits", "name": "Accept edits", "description": "Approve file edits in the workspace without asking."},
		{"value": "auto", "name": "Auto", "description": "Approve edits and safe commands; ask before irreversible actions."},
		{"value": "plan", "name": "Plan", "description": "Plan carefully before executing a task."},
	})
	return ACPConfigOption{
		ID:           "mode",
		Name:         "Mode",
		Category:     "mode",
		Type:         "select",
		CurrentValue: "default",
		Options:      optsRaw,
	}
}

// IsSupportedAgyModel reports whether id matches the Antigravity model
// allowlist (`gemini*` or `claude-*`), matching legacy TS catalog.ts.
func IsSupportedAgyModel(id string) bool {
	return strings.HasPrefix(id, "gemini") || strings.HasPrefix(id, "claude-")
}

func filterSupportedModelChoices(choices []flatChoice) []flatChoice {
	out := make([]flatChoice, 0, len(choices))
	for _, c := range choices {
		if IsSupportedAgyModel(c.Value) {
			out = append(out, c)
		}
	}
	return out
}

// CLIModelsOptions configures QueryCLIModelsWithOptions.
type CLIModelsOptions struct {
	BinaryPath string
	Timeout    time.Duration
	Env        []string
	Getenv     func(string) string
	OSUserHome string
}

func effectiveGetenvFromOptions(getenv func(string) string, envSlice []string) func(string) string {
	if getenv != nil {
		return getenv
	}
	if len(envSlice) > 0 {
		m := make(map[string]string, len(envSlice))
		for _, kv := range envSlice {
			if k, v, ok := strings.Cut(kv, "="); ok {
				m[k] = v
			}
		}
		return func(k string) string {
			return m[k]
		}
	}
	return os.Getenv
}

// QueryCLIModelsWithOptions runs `<agy> --output-format json models` in a
// private temp dir, enforcing AssertDefaultCLIHome, stripping GEMINI_HOME,
// honoring opts.Env, and filtering models by IsSupportedAgyModel.
func QueryCLIModelsWithOptions(ctx context.Context, opts CLIModelsOptions) (ACPConfigOption, bool, error) {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = productionCLIModelsTimeout
	}
	effGetenv := effectiveGetenvFromOptions(opts.Getenv, opts.Env)
	if err := AssertDefaultCLIHome(effGetenv, opts.OSUserHome); err != nil {
		return ACPConfigOption{}, false, proxysdk.ErrRuntimeUnavailable("Antigravity CLI model query requires the default Gemini home.", false)
	}
	tmpDir, err := os.MkdirTemp("", "agy-models-")
	if err != nil {
		return ACPConfigOption{}, false, proxysdk.ErrRuntimeError("Unable to create isolated temp directory.", true)
	}
	defer os.RemoveAll(tmpDir)

	baseEnv := opts.Env
	if len(baseEnv) == 0 {
		baseEnv = os.Environ()
	}
	env := proxysdk.EnvSlice(baseEnv, map[string]*string{
		DisableAutoUpdateEnv: proxysdk.StrPtr("true"),
		"PWD":                proxysdk.StrPtr(tmpDir),
		"GEMINI_HOME":        nil,
	})

	res, err := proxysdk.RunBoundedCommand(ctx, opts.BinaryPath, []string{"--output-format", "json", "models"}, tmpDir, env, timeout, 256*1024)
	if err != nil {
		if authErrRe.MatchString(res.Stderr) {
			return ACPConfigOption{}, false, proxysdk.ErrRuntimeAuthRequired("Antigravity is not signed in. Run `agy` once in a terminal, then retry.")
		}
		var bErr *proxysdk.BoundedCommandError
		if errors.As(err, &bErr) {
			if authErrRe.MatchString(bErr.Stderr) {
				return ACPConfigOption{}, false, proxysdk.ErrRuntimeAuthRequired("Antigravity is not signed in. Run `agy` once in a terminal, then retry.")
			}
			if bErr.TimedOut {
				return ACPConfigOption{}, true, proxysdk.ErrRuntimeUnavailable("Antigravity model catalog query timed out.", true)
			}
		}
		if errors.Is(err, context.Canceled) || ctx.Err() == context.Canceled {
			return ACPConfigOption{}, false, proxysdk.ErrCancelled("Antigravity model catalog query was cancelled.")
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return ACPConfigOption{}, true, proxysdk.ErrRuntimeUnavailable("Antigravity model catalog query timed out.", true)
		}
		return ACPConfigOption{}, false, proxysdk.ErrRuntimeUnavailable("Antigravity model catalog query failed.", true)
	}

	var doc struct {
		Status  string `json:"status"`
		Command struct {
			Name string `json:"name"`
			Data struct {
				Models []struct {
					ID    string `json:"id"`
					Label string `json:"label"`
				} `json:"models"`
			} `json:"data"`
		} `json:"command"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &doc); err != nil || doc.Status != "SUCCESS" || doc.Command.Name != "models" {
		return ACPConfigOption{}, false, proxysdk.ErrRuntimeError("Invalid agy models JSON response.", false)
	}

	var choices []map[string]any
	seen := make(map[string]bool)
	for _, m := range doc.Command.Data.Models {
		if m.ID == "" || m.Label == "" || !IsSupportedAgyModel(m.ID) || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		choices = append(choices, map[string]any{
			"value": m.ID,
			"name":  m.Label,
		})
	}
	if len(choices) == 0 {
		return ACPConfigOption{}, false, proxysdk.ErrRuntimeUnavailable("Antigravity CLI returned no supported Antigravity models.", true)
	}
	optsRaw, _ := proxysdk.MarshalCompactJSON(choices)
	return ACPConfigOption{
		ID:           "model",
		Name:         "Model",
		Category:     "model",
		Type:         "select",
		CurrentValue: choices[0]["value"],
		Options:      optsRaw,
	}, false, nil
}

type flatChoice struct {
	Value       string
	Name        string
	Description string
}

func flattenACPChoices(raw json.RawMessage) []flatChoice {
	if len(raw) == 0 {
		return nil
	}
	var entries []map[string]any
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil
	}
	var out []flatChoice
	seen := make(map[string]bool)
	push := func(m map[string]any) {
		val, _ := m["value"].(string)
		name, _ := m["name"].(string)
		if val == "" || name == "" || seen[val] {
			return
		}
		seen[val] = true
		desc, _ := m["description"].(string)
		out = append(out, flatChoice{Value: val, Name: name, Description: desc})
	}
	for _, e := range entries {
		if nested, ok := e["options"].([]any); ok {
			for _, item := range nested {
				if nm, ok := item.(map[string]any); ok {
					push(nm)
				}
			}
			continue
		}
		push(e)
	}
	return out
}

type modelFamilyProjection struct {
	modelID  string
	families map[string]struct {
		choice   flatChoice
		variants map[string]string // effort -> nativeID
	}
	variants map[string]struct {
		family string
		effort string
	}
}

func computeModelProjection(native []ACPConfigOption) *modelFamilyProjection {
	var modelOpt *ACPConfigOption
	for i := range native {
		opt := &native[i]
		if opt.Category == "thought_level" || effortOptionIDs[opt.ID] || opt.ID == projectedThinkingID {
			return nil
		}
		if opt.Category == "model" || (opt.Category == "" && opt.ID == "model") {
			if modelOpt != nil {
				return nil
			}
			modelOpt = opt
		}
	}
	if modelOpt == nil || modelOpt.Type != "select" {
		return nil
	}
	choices := filterSupportedModelChoices(flattenACPChoices(modelOpt.Options))
	existingIDs := make(map[string]bool, len(choices))
	for _, c := range choices {
		existingIDs[c.Value] = true
	}

	proj := &modelFamilyProjection{
		modelID: modelOpt.ID,
		families: make(map[string]struct {
			choice   flatChoice
			variants map[string]string
		}),
		variants: make(map[string]struct {
			family string
			effort string
		}),
	}
	for _, c := range choices {
		sm := variantSuffixRe.FindStringSubmatch(c.Value)
		lm := variantLabelRe.FindStringSubmatch(c.Name)
		if len(sm) < 2 || len(lm) < 3 || sm[1] != strings.ToLower(lm[2]) || strings.TrimSpace(lm[1]) == "" {
			continue
		}
		family := strings.TrimSuffix(c.Value, sm[0])
		if existingIDs[family] {
			continue
		}
		grp, ok := proj.families[family]
		if !ok {
			grp = struct {
				choice   flatChoice
				variants map[string]string
			}{
				choice:   flatChoice{Value: family, Name: strings.TrimSpace(lm[1]), Description: c.Description},
				variants: make(map[string]string),
			}
		}
		grp.variants[sm[1]] = c.Value
		proj.families[family] = grp
		proj.variants[c.Value] = struct {
			family string
			effort string
		}{family: family, effort: sm[1]}
	}
	if len(proj.families) == 0 {
		return nil
	}
	return proj
}

// ProjectCatalog transforms native ACP config options into a canonical
// gian.proxy CatalogResult with family+thinking projection, modeKind semantics,
// and optional proxy-owned agy_* permission options.
func ProjectCatalog(
	native []ACPConfigOption,
	values proxysdk.ConfigMap,
	includeAgyPermissions bool,
	supportsImage bool,
	supportsFork bool,
) proxysdk.CatalogResult {
	proj := computeModelProjection(native)
	var options []proxysdk.ConfigOption
	special := &proxysdk.SpecialCatalogs{}

	for _, opt := range native {
		if opt.Type != "select" {
			continue
		}
		choices := flattenACPChoices(opt.Options)
		if len(choices) == 0 {
			continue
		}
		isModel := opt.Category == "model" || (opt.Category == "" && opt.ID == "model")
		if isModel {
			choices = filterSupportedModelChoices(choices)
			if len(choices) == 0 {
				continue
			}
		}
		isMode := !isModel && (opt.Category == "mode" || (opt.Category == "" && opt.ID == "mode"))
		isEffort := !isModel && !isMode && (effortOptionIDs[opt.Category] || effortOptionIDs[opt.ID])

		if isModel && proj != nil {
			selectedVal, _ := values[opt.ID].(string)
			if selectedVal == "" {
				selectedVal, _ = opt.CurrentValue.(string)
			}
			selectedFamily := selectedVal
			selectedEffort, _ := values[projectedThinkingID].(string)
			if v, ok := proj.variants[selectedVal]; ok {
				selectedFamily = v.family
				if selectedEffort == "" {
					selectedEffort = v.effort
				}
			}

			var modelChoices []proxysdk.ConfigChoice
			seenChoice := make(map[string]bool)
			for _, c := range choices {
				if v, ok := proj.variants[c.Value]; ok {
					fc := proj.families[v.family].choice
					if !seenChoice[fc.Value] {
						seenChoice[fc.Value] = true
						modelChoices = append(modelChoices, proxysdk.ConfigChoice{
							Value:       fc.Value,
							DisplayName: fc.Name,
							Description: fc.Description,
						})
					}
				} else if !seenChoice[c.Value] {
					seenChoice[c.Value] = true
					modelChoices = append(modelChoices, proxysdk.ConfigChoice{
						Value:       c.Value,
						DisplayName: c.Name,
						Description: c.Description,
					})
				}
			}
			var defModel any
			if selectedFamily != "" && seenChoice[selectedFamily] {
				defModel = selectedFamily
			}
			options = append(options, proxysdk.ConfigOption{
				ID:           opt.ID,
				DisplayName:  opt.Name,
				Description:  opt.Description,
				Binding:      "turn",
				Control:      "select",
				Required:     false,
				DefaultValue: defModel,
				Choices:      modelChoices,
			})
			special.Model = opt.ID

			// Emit synthetic thinking option for supported levels of selected family.
			availLevels := make(map[string]bool)
			if grp, ok := proj.families[selectedFamily]; ok {
				for lvl := range grp.variants {
					availLevels[lvl] = true
				}
			} else {
				for _, grp := range proj.families {
					for lvl := range grp.variants {
						availLevels[lvl] = true
					}
				}
			}
			var thinkChoices []proxysdk.ConfigChoice
			for _, lvl := range effortLevelsOrder {
				if availLevels[lvl] {
					thinkChoices = append(thinkChoices, proxysdk.ConfigChoice{
						Value:       lvl,
						DisplayName: lvl,
					})
				}
			}
			if len(thinkChoices) > 0 {
				var defThink any
				if selectedEffort != "" && availLevels[selectedEffort] {
					defThink = selectedEffort
				} else {
					var orderedLevels []string
					for _, tc := range thinkChoices {
						if s, ok := tc.Value.(string); ok {
							orderedLevels = append(orderedLevels, s)
						}
					}
					if pref := PreferredThinking(orderedLevels); pref != "" {
						defThink = pref
					}
				}
				options = append(options, proxysdk.ConfigOption{
					ID:           projectedThinkingID,
					DisplayName:  "Thinking",
					Binding:      "turn",
					Control:      "select",
					Required:     false,
					DefaultValue: defThink,
					Choices:      thinkChoices,
				})
				special.Thinking = projectedThinkingID
			}
			continue
		}

		outChoices := make([]proxysdk.ConfigChoice, 0, len(choices))
		validVal := make(map[string]bool, len(choices))
		for _, c := range choices {
			validVal[c.Value] = true
			outChoices = append(outChoices, proxysdk.ConfigChoice{
				Value:       c.Value,
				DisplayName: c.Name,
				Description: c.Description,
			})
		}
		var defVal any
		if cur, ok := opt.CurrentValue.(string); ok && validVal[cur] {
			defVal = cur
		}
		outID := opt.ID
		binding := "session"
		modeKind := ""
		if isModel {
			binding = "turn"
			special.Model = outID
		} else if isMode {
			binding = "turn"
			modeKind = "provider-native"
			special.ApprovalMode = outID
		} else if isEffort {
			binding = "turn"
			outID = projectedThinkingID
			special.Thinking = outID
		}
		options = append(options, proxysdk.ConfigOption{
			ID:           outID,
			DisplayName:  opt.Name,
			Description:  opt.Description,
			Binding:      binding,
			ModeKind:     modeKind,
			Control:      "select",
			Required:     false,
			DefaultValue: defVal,
			Choices:      outChoices,
		})
	}

	if includeAgyPermissions {
		options = append(options, AgyPermissionOptions()...)
	}

	inputs := []proxysdk.InputDescriptor{
		{Type: "text"},
		{Type: "localFile"},
	}
	if supportsImage {
		inputs = append(inputs, proxysdk.InputDescriptor{Type: "localImage"})
	}

	actions := []proxysdk.CatalogActionDescriptor{
		{ID: "session.fork", Supported: supportsFork},
		{ID: "session.fork.atTurn", Supported: false},
		{ID: "sidechat.create", Supported: supportsFork},
	}

	structuralNative := make([]ACPConfigOption, len(native))
	for i, opt := range native {
		opt.CurrentValue = nil
		structuralNative[i] = opt
	}
	revObj := map[string]any{
		"native":     structuralNative,
		"projection": "family-thinking-v2",
	}
	if includeAgyPermissions {
		revObj["agy"] = "permissions-v1"
	}
	revBytes, _ := proxysdk.MarshalCompactJSON(revObj)
	sum := sha256.Sum256(revBytes)

	return proxysdk.CatalogResult{
		CatalogRevision: hex.EncodeToString(sum[:]),
		Input:           inputs,
		ConfigOptions:   options,
		SpecialCatalogs: special,
		Actions:         actions,
		SlashCommands:   []proxysdk.SlashCommand{},
	}
}

// ParseAvailableCommands normalizes ACP `available_commands_update` command
// entries into Gian SlashCommands, redacting sensitive text and deduplicating.
func ParseAvailableCommands(raw []any) []proxysdk.SlashCommand {
	const maxCommands = 256
	out := make([]proxysdk.SlashCommand, 0, len(raw))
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
		desc = proxysdk.TruncateUTF8Bytes(proxysdk.RedactSensitiveText(strings.TrimSpace(desc)), 1024)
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
		cmd := proxysdk.SlashCommand{
			Name:        proxysdk.TruncateUTF8Bytes(name, 128),
			Description: desc,
			Source:      "runtime",
		}
		if hint != "" {
			cmd.ArgHints = []proxysdk.SlashArgHint{{
				Kind:        "free",
				Placeholder: proxysdk.TruncateUTF8Bytes(proxysdk.RedactSensitiveText(hint), 256),
			}}
		}
		out = append(out, cmd)
	}
	return out
}

// WithSlashCommands returns a copy of cat with cmds attached. When cmds is
// empty, CatalogRevision is preserved identically; when non-empty, the command
// list is folded into CatalogRevision deterministically.
func WithSlashCommands(cat proxysdk.CatalogResult, cmds []proxysdk.SlashCommand) proxysdk.CatalogResult {
	if len(cmds) == 0 {
		if cat.SlashCommands == nil {
			cat.SlashCommands = []proxysdk.SlashCommand{}
		}
		return cat
	}
	cloned := make([]proxysdk.SlashCommand, len(cmds))
	copy(cloned, cmds)
	cat.SlashCommands = cloned
	revBytes, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"base":          cat.CatalogRevision,
		"slashCommands": cloned,
	})
	sum := sha256.Sum256(revBytes)
	cat.CatalogRevision = hex.EncodeToString(sum[:])
	return cat
}

// AgyPermissionOptions returns the 3 session-bound agy CLI permission selectors.
func AgyPermissionOptions() []proxysdk.ConfigOption {
	return []proxysdk.ConfigOption{
		{
			ID:           "agy_terminal_sandbox",
			DisplayName:  "Terminal sandbox",
			Binding:      "session",
			Control:      "select",
			Required:     false,
			DefaultValue: "agy-settings",
			Choices: []proxysdk.ConfigChoice{
				{Value: "agy-settings", DisplayName: "Use my agy settings"},
				{Value: "on", DisplayName: "On"},
				{Value: "off", DisplayName: "Off"},
			},
		},
		{
			ID:           "agy_tool_permission",
			DisplayName:  "Tool permission",
			Binding:      "session",
			Control:      "select",
			Required:     false,
			DefaultValue: "agy-settings",
			Choices: []proxysdk.ConfigChoice{
				{Value: "agy-settings", DisplayName: "Use my agy settings"},
				{Value: "request-review", DisplayName: "Ask"},
				{Value: "proceed-in-sandbox", DisplayName: "Run sandboxed without asking"},
				{Value: "always-proceed", DisplayName: "Never ask"},
			},
		},
		{
			ID:           "agy_outside_files",
			DisplayName:  "Files outside the project",
			Binding:      "session",
			Control:      "select",
			Required:     false,
			DefaultValue: "agy-settings",
			Choices: []proxysdk.ConfigChoice{
				{Value: "agy-settings", DisplayName: "Use my agy settings"},
				{Value: "ask", DisplayName: "Ask"},
				{Value: "allow", DisplayName: "Allow"},
			},
		},
	}
}

// PreferredThinking chooses "medium" when advertised, otherwise the first
// supported level (matching a6d3a11:catalog.ts:313-315).
func PreferredThinking(levels []string) string {
	for _, lvl := range levels {
		if lvl == "medium" {
			return "medium"
		}
	}
	if len(levels) > 0 {
		return levels[0]
	}
	return ""
}

// WithTargetThinking projects target-model effort choices from cold CLI variants
// when switching a live session's model, preferring "medium" rather than
// carrying the previous model's current level (matching a6d3a11:catalog.ts:293-311).
func WithTargetThinking(live, cold []ACPConfigOption, values proxysdk.ConfigMap) []ACPConfigOption {
	if len(live) == 0 || len(cold) == 0 || computeModelProjection(live) != nil {
		return live
	}
	var liveModel *ACPConfigOption
	var liveEffort *ACPConfigOption
	for i := range live {
		o := &live[i]
		if o.Category == "model" || (o.Category == "" && o.ID == "model") {
			liveModel = o
		} else if effortOptionIDs[o.Category] || effortOptionIDs[o.ID] {
			liveEffort = o
		}
	}
	if liveModel == nil {
		return live
	}
	targetModel, _ := values[liveModel.ID].(string)
	curModel, _ := liveModel.CurrentValue.(string)
	if targetModel == "" || targetModel == curModel {
		return live
	}
	coldProj := computeModelProjection(cold)
	if coldProj == nil {
		return live
	}
	grp, ok := coldProj.families[targetModel]
	if !ok {
		return live
	}
	var levels []string
	for _, lvl := range effortLevelsOrder {
		if _, exists := grp.variants[lvl]; exists {
			levels = append(levels, lvl)
		}
	}
	if len(levels) == 0 {
		return live
	}
	pref := PreferredThinking(levels)
	optsArr := make([]map[string]any, 0, len(levels))
	for _, lvl := range levels {
		optsArr = append(optsArr, map[string]any{"value": lvl, "name": lvl})
	}
	optsRaw, _ := proxysdk.MarshalCompactJSON(optsArr)

	if liveEffort != nil {
		out := make([]ACPConfigOption, len(live))
		copy(out, live)
		for i := range out {
			if out[i].ID == liveEffort.ID {
				out[i].CurrentValue = pref
				out[i].Options = optsRaw
			}
		}
		return out
	}
	out := append([]ACPConfigOption(nil), live...)
	out = append(out, ACPConfigOption{
		ID:           projectedThinkingID,
		Name:         "Thinking",
		Category:     "thinking",
		Type:         "select",
		CurrentValue: pref,
		Options:      optsRaw,
	})
	return out
}

// ConfigAssignment pairs a native ACP configId with its string value.
type ConfigAssignment struct {
	ConfigID string
	Value    string
}

// TranslateNativeConfig maps Gian product config values (including family+thinking)
// to validated native ACP `session/set_config_option` assignments.
func TranslateNativeConfig(native []ACPConfigOption, values proxysdk.ConfigMap) ([]ConfigAssignment, error) {
	if len(values) == 0 {
		return nil, nil
	}
	proj := computeModelProjection(native)
	byID := make(map[string]ACPConfigOption, len(native))
	var nativeEffortID string
	for _, opt := range native {
		byID[opt.ID] = opt
		if effortOptionIDs[opt.Category] || effortOptionIDs[opt.ID] {
			nativeEffortID = opt.ID
		}
	}

	resolved := make(map[string]string)
	for k, rawVal := range values {
		if agyOptionIDs[k] || rawVal == nil {
			continue
		}
		strVal, ok := rawVal.(string)
		if !ok {
			return nil, proxysdk.ErrConfigValueInvalid(fmt.Sprintf("Config %q must be a string.", k))
		}
		resolved[k] = strVal
	}

	if proj != nil {
		mVal := resolved[proj.modelID]
		tVal := resolved[projectedThinkingID]
		explicitModel := mVal != ""
		if explicitModel || tVal != "" {
			if !explicitModel {
				if opt, ok := byID[proj.modelID]; ok {
					mVal, _ = opt.CurrentValue.(string)
				}
				// Resolve the current native variant back to its model family so
				// a thinking-only update selects the requested sibling variant.
				if v, ok := proj.variants[mVal]; ok {
					mVal = v.family
				}
			}
			if v, ok := proj.variants[mVal]; ok {
				if tVal != "" && tVal != v.effort {
					return nil, proxysdk.ErrConfigValueInvalid("Model variant conflicts with Thinking level.")
				}
				resolved[proj.modelID] = mVal
			} else if grp, ok := proj.families[mVal]; ok {
				if tVal == "" {
					var avail []string
					for _, lvl := range effortLevelsOrder {
						if _, exists := grp.variants[lvl]; exists {
							avail = append(avail, lvl)
						}
					}
					if pref := PreferredThinking(avail); pref != "" {
						resolved[proj.modelID] = grp.variants[pref]
					}
				} else if nid, exists := grp.variants[tVal]; exists {
					resolved[proj.modelID] = nid
				} else {
					return nil, proxysdk.ErrConfigValueInvalid("Thinking level is not advertised for selected model family.")
				}
			}
			delete(resolved, projectedThinkingID)
		}
	} else if nativeEffortID != "" && nativeEffortID != projectedThinkingID {
		if tVal, ok := resolved[projectedThinkingID]; ok {
			resolved[nativeEffortID] = tVal
			delete(resolved, projectedThinkingID)
		}
	}

	var assignments []ConfigAssignment
	// Apply model first (changing model can update mode/effort options).
	if mVal, ok := resolved["model"]; ok {
		if err := validateChoice(byID, "model", mVal); err != nil {
			return nil, err
		}
		assignments = append(assignments, ConfigAssignment{ConfigID: "model", Value: mVal})
		delete(resolved, "model")
	}
	for k, v := range resolved {
		if err := validateChoice(byID, k, v); err != nil {
			return nil, err
		}
		assignments = append(assignments, ConfigAssignment{ConfigID: k, Value: v})
	}
	return assignments, nil
}

func validateChoice(byID map[string]ACPConfigOption, id, val string) error {
	opt, ok := byID[id]
	if !ok {
		return proxysdk.ErrConfigValueInvalid(fmt.Sprintf("Unknown config id %q.", id))
	}
	choices := flattenACPChoices(opt.Options)
	if isModelConfigOption(opt) {
		choices = filterSupportedModelChoices(choices)
	}
	for _, c := range choices {
		if c.Value == val {
			return nil
		}
	}
	return proxysdk.ErrConfigValueInvalid(fmt.Sprintf("Config %q does not accept value %q.", id, val))
}

func isModelConfigOption(opt ACPConfigOption) bool {
	return opt.Category == "model" || (opt.Category == "" && opt.ID == "model")
}

func advertisedModeValues(opts []ACPConfigOption) []string {
	for _, o := range opts {
		if (o.Category == "mode" || (o.Category == "" && o.ID == "mode")) && o.Type == "select" {
			choices := flattenACPChoices(o.Options)
			out := make([]string, 0, len(choices))
			for _, c := range choices {
				out = append(out, c.Value)
			}
			return out
		}
	}
	return nil
}

// mergeConfigOptionsPreservingModel merges a partial or degraded configOptions
// update without dropping already-hydrated model choices (matching TS c895dd23).
func mergeConfigOptionsPreservingModel(prev, incoming []ACPConfigOption) []ACPConfigOption {
	if len(incoming) == 0 {
		return append([]ACPConfigOption(nil), prev...)
	}
	if hasHydratedModelOption(prev) && !hasHydratedModelOption(incoming) {
		incomingByID := make(map[string]ACPConfigOption, len(incoming))
		for _, opt := range incoming {
			incomingByID[opt.ID] = opt
		}
		merged := make([]ACPConfigOption, 0, len(prev)+len(incoming))
		seen := make(map[string]bool, len(prev)+len(incoming))
		for _, opt := range prev {
			if repl, ok := incomingByID[opt.ID]; ok {
				if isModelConfigOption(opt) && !hasHydratedModelOption([]ACPConfigOption{repl}) {
					merged = append(merged, opt)
				} else {
					merged = append(merged, repl)
				}
			} else {
				merged = append(merged, opt)
			}
			seen[opt.ID] = true
		}
		for _, opt := range incoming {
			if !seen[opt.ID] {
				merged = append(merged, opt)
			}
		}
		return merged
	}
	return append([]ACPConfigOption(nil), incoming...)
}

// selectConfigProbe picks a no-op select option to re-query current configOptions
// from a cold-started worker (preferring `mode`, matching TS c895dd23).
func selectConfigProbe(opts []ACPConfigOption) (string, string, bool) {
	for _, o := range opts {
		if o.ID == "mode" && o.Type == "select" {
			if cur, ok := o.CurrentValue.(string); ok && cur != "" {
				return o.ID, cur, true
			}
		}
	}
	for _, o := range opts {
		if o.Type == "select" {
			if cur, ok := o.CurrentValue.(string); ok && cur != "" {
				return o.ID, cur, true
			}
		}
	}
	return "", "", false
}

// needsModeHydration reports whether a cold-started worker's advertised modes
// look incomplete (e.g. ListExperiments timeout omitting `auto`).
func needsModeHydration(opts []ACPConfigOption, requested proxysdk.ConfigMap) bool {
	vals := advertisedModeValues(opts)
	if len(vals) == 0 {
		return false
	}
	has := make(map[string]bool, len(vals))
	for _, v := range vals {
		has[v] = true
	}
	if requested != nil {
		if reqMode, ok := requested["mode"].(string); ok && knownAgyModes[reqMode] && !has[reqMode] {
			return true
		}
	}
	return has["default"] && has["accept-edits"] && has["plan"] && !has["auto"]
}

// SwitchesLiveModel reports whether values selects a different live model than
// the current one (matching TS catalog.ts:switchesLiveModel).
func SwitchesLiveModel(opts []ACPConfigOption, values proxysdk.ConfigMap) bool {
	if len(opts) == 0 || len(values) == 0 || computeModelProjection(opts) != nil {
		return false
	}
	for _, o := range opts {
		if isModelConfigOption(o) && o.Type == "select" {
			target, ok := values[o.ID].(string)
			if !ok || target == "" {
				return false
			}
			cur, _ := o.CurrentValue.(string)
			if target == cur {
				return false
			}
			for _, c := range flattenACPChoices(o.Options) {
				if c.Value == target {
					return true
				}
			}
			return false
		}
	}
	return false
}

// DefaultTargetThinking injects the target model's preferred thinking level
// when switching models without an explicit thinking value (matching TS
// catalog.ts:defaultTargetThinking).
func DefaultTargetThinking(opts []ACPConfigOption, values proxysdk.ConfigMap) proxysdk.ConfigMap {
	if len(opts) == 0 {
		return values
	}
	if values != nil {
		if _, has := values[projectedThinkingID]; has {
			return values
		}
		for _, o := range opts {
			if effortOptionIDs[o.Category] || effortOptionIDs[o.ID] {
				if _, has := values[o.ID]; has {
					return values
				}
			}
		}
	}
	for _, o := range opts {
		if (effortOptionIDs[o.Category] || effortOptionIDs[o.ID]) && o.Type == "select" {
			choices := flattenACPChoices(o.Options)
			if len(choices) == 0 {
				return values
			}
			defVal, _ := o.CurrentValue.(string)
			if defVal == "" {
				levels := make([]string, 0, len(choices))
				for _, c := range choices {
					levels = append(levels, c.Value)
				}
				defVal = PreferredThinking(levels)
			}
			if defVal == "" {
				return values
			}
			out := make(proxysdk.ConfigMap, len(values)+1)
			for k, v := range values {
				out[k] = v
			}
			out[projectedThinkingID] = defVal
			return out
		}
	}
	return values
}
