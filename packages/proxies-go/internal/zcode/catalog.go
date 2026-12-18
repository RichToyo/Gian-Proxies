package zcode

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"

	"github.com/RichToyo/gian-proxies-go/pkg/proxysdk"
)

const (
	// ModelValuePrefix is the reversible scalar encoding prefix for ZCode models.
	ModelValuePrefix          = "zmodel:v1:"
	sidechatUnavailableReason = "ZCode selection side chats inherit hidden parent context and restrict fork/retry; not a semantic Gian Side Chat."
)

// InnerModelRef identifies a provider/model pair inside ZCode.
type InnerModelRef struct {
	ProviderID string `json:"providerId"`
	ModelID    string `json:"modelId"`
	Options    *struct {
		ReasoningLevel string `json:"reasoningLevel,omitempty"`
	} `json:"options,omitempty"`
}

// InnerReasoningLevel describes one reasoning level choice.
type InnerReasoningLevel struct {
	Value string `json:"value"`
	Label string `json:"label,omitempty"`
}

// InnerModelInfo describes an advertised model from gian/modelCatalog or snapshots.
type InnerModelInfo struct {
	Ref             *InnerModelRef `json:"ref,omitempty"`
	Label           string         `json:"label,omitempty"`
	ProviderLabel   string         `json:"providerLabel,omitempty"`
	ContextWindow   int64          `json:"contextWindow,omitempty"`
	MaxOutputTokens int64          `json:"maxOutputTokens,omitempty"`
	SupportsImages  bool           `json:"supportsImages,omitempty"`
	SupportsPdf     bool           `json:"supportsPdf,omitempty"`
	SupportsVideo   bool           `json:"supportsVideo,omitempty"`
	Reasoning       *struct {
		Enabled      *bool                 `json:"enabled,omitempty"`
		Levels       []InnerReasoningLevel `json:"levels,omitempty"`
		DefaultLevel string                `json:"defaultLevel,omitempty"`
	} `json:"reasoning,omitempty"`
}

// InnerSettings mirrors ZCode session/catalog settings.
type InnerSettings struct {
	Mode *struct {
		Current string `json:"current,omitempty"`
	} `json:"mode,omitempty"`
	Model *struct {
		Available []InnerModelInfo `json:"available,omitempty"`
		Current   *InnerModelRef   `json:"current,omitempty"`
		LastUsed  *InnerModelRef   `json:"lastUsed,omitempty"`
	} `json:"model,omitempty"`
	Permission *struct {
		Mode string `json:"mode,omitempty"`
	} `json:"permission,omitempty"`
	ThoughtLevel *struct {
		Available    []InnerReasoningLevel `json:"available,omitempty"`
		Current      string                `json:"current,omitempty"`
		DefaultLevel string                `json:"defaultLevel,omitempty"`
		Enabled      *bool                 `json:"enabled,omitempty"`
	} `json:"thoughtLevel,omitempty"`
}

// InnerSlashCommand mirrors workspace/readPresentation slash command entries.
type InnerSlashCommand struct {
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Source      string `json:"source,omitempty"`
	InputHint   string `json:"inputHint,omitempty"`
}

// InnerPresentation mirrors workspace/readPresentation result.
type InnerPresentation struct {
	Workspace *struct {
		WorkspacePath string `json:"workspacePath,omitempty"`
		WorkspaceKey  string `json:"workspaceKey,omitempty"`
	} `json:"workspace,omitempty"`
	Mode          string              `json:"mode,omitempty"`
	SlashCommands []InnerSlashCommand `json:"slashCommands,omitempty"`
}

// InnerReadState mirrors session/read and synthetic model catalog state.
type InnerReadState struct {
	Session *struct {
		SessionID       string         `json:"sessionId,omitempty"`
		Mode            string         `json:"mode,omitempty"`
		Status          string         `json:"status,omitempty"`
		Model           *InnerModelRef `json:"model,omitempty"`
		Title           string         `json:"title,omitempty"`
		SessionKind     string         `json:"sessionKind,omitempty"`
		ParentSessionID string         `json:"parentSessionId,omitempty"`
	} `json:"session,omitempty"`
	Settings      *InnerSettings      `json:"settings,omitempty"`
	SlashCommands []InnerSlashCommand `json:"slashCommands,omitempty"`
	Protocol      *struct {
		Name    string `json:"name,omitempty"`
		Version int    `json:"version,omitempty"`
	} `json:"protocol,omitempty"`
}

// ModelFactStore merges live session snapshot settings across workspace adapters.
type ModelFactStore struct {
	mu       sync.Mutex
	settings *InnerSettings
}

// NewModelFactStore creates an empty ModelFactStore.
func NewModelFactStore() *ModelFactStore {
	return &ModelFactStore{}
}

// Update merges incoming settings into the shared store.
func (s *ModelFactStore) Update(incoming *InnerSettings) {
	if incoming == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settings == nil {
		cp := cloneSettings(incoming)
		s.settings = cp
		return
	}
	prev := s.settings
	mergedMap := make(map[string]InnerModelInfo)
	var order []string
	addModel := func(m InnerModelInfo) {
		if m.Ref == nil || (m.Ref.ProviderID == "" && m.Ref.ModelID == "") {
			return
		}
		key := m.Ref.ProviderID + "\x00" + m.Ref.ModelID
		if _, exists := mergedMap[key]; !exists {
			order = append(order, key)
		}
		mergedMap[key] = m
	}
	if prev.Model != nil {
		for _, m := range prev.Model.Available {
			addModel(m)
		}
	}
	if incoming.Model != nil {
		for _, m := range incoming.Model.Available {
			addModel(m)
		}
	}
	avail := make([]InnerModelInfo, 0, len(order))
	for _, k := range order {
		avail = append(avail, mergedMap[k])
	}
	next := cloneSettings(prev)
	if next.Model == nil {
		next.Model = &struct {
			Available []InnerModelInfo `json:"available,omitempty"`
			Current   *InnerModelRef   `json:"current,omitempty"`
			LastUsed  *InnerModelRef   `json:"lastUsed,omitempty"`
		}{}
	}
	next.Model.Available = avail
	if incoming.Model != nil {
		if incoming.Model.Current != nil {
			c := *incoming.Model.Current
			next.Model.Current = &c
		}
		if incoming.Model.LastUsed != nil {
			l := *incoming.Model.LastUsed
			next.Model.LastUsed = &l
		}
	}
	if incoming.ThoughtLevel != nil {
		tl := *incoming.ThoughtLevel
		tl.Available = append([]InnerReasoningLevel(nil), incoming.ThoughtLevel.Available...)
		next.ThoughtLevel = &tl
	}
	if incoming.Permission != nil {
		p := *incoming.Permission
		next.Permission = &p
	}
	if incoming.Mode != nil {
		m := *incoming.Mode
		next.Mode = &m
	}
	s.settings = next
}

// Current returns a snapshot InnerReadState or nil.
func (s *ModelFactStore) Current() *InnerReadState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.settings == nil {
		return nil
	}
	return &InnerReadState{Settings: cloneSettings(s.settings)}
}

func cloneSettings(src *InnerSettings) *InnerSettings {
	if src == nil {
		return nil
	}
	raw, _ := json.Marshal(src)
	var dst InnerSettings
	_ = json.Unmarshal(raw, &dst)
	// Preserve explicit non-nil empty reasoning.levels slices across JSON round-trip.
	if src.Model != nil && dst.Model != nil {
		for i := 0; i < len(src.Model.Available) && i < len(dst.Model.Available); i++ {
			sr := src.Model.Available[i].Reasoning
			dr := dst.Model.Available[i].Reasoning
			if sr != nil && sr.Levels != nil && dr != nil && dr.Levels == nil {
				dr.Levels = []InnerReasoningLevel{}
			}
		}
	}
	return &dst
}

// EncodeModelValue encodes [providerId, modelId] as `zmodel:v1:<base64url>`.
func EncodeModelValue(providerID, modelID string) string {
	raw, _ := proxysdk.MarshalCompactJSON([]string{providerID, modelID})
	return ModelValuePrefix + base64.RawURLEncoding.EncodeToString(raw)
}

// DecodeModelValue decodes a `zmodel:v1:` scalar model value.
func DecodeModelValue(value string) (string, string, error) {
	if !strings.HasPrefix(value, ModelValuePrefix) {
		return "", "", &ServiceError{
			DomainCode: string(proxysdk.DomainConfigValueInvalid),
			Message:    "Model config value must use the zmodel:v1 encoding.",
		}
	}
	encoded := strings.TrimPrefix(value, ModelValuePrefix)
	decoded, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return "", "", &ServiceError{
			DomainCode: string(proxysdk.DomainConfigValueInvalid),
			Message:    "Model config value payload is not valid base64url JSON.",
		}
	}
	var parts []any
	if err := json.Unmarshal(decoded, &parts); err != nil {
		return "", "", &ServiceError{
			DomainCode: string(proxysdk.DomainConfigValueInvalid),
			Message:    "Model config value payload is not valid base64url JSON.",
		}
	}
	if len(parts) != 2 {
		return "", "", &ServiceError{
			DomainCode: string(proxysdk.DomainConfigValueInvalid),
			Message:    "Model config value payload must be [providerId, modelId].",
		}
	}
	pid, ok1 := parts[0].(string)
	mid, ok2 := parts[1].(string)
	if !ok1 || !ok2 || pid == "" || mid == "" {
		return "", "", &ServiceError{
			DomainCode: string(proxysdk.DomainConfigValueInvalid),
			Message:    "Model config value payload must be [providerId, modelId].",
		}
	}
	return pid, mid, nil
}

// BootstrapCatalog returns the unconfigured/bootstrap catalog result.
func BootstrapCatalog(runtimeFingerprint string) proxysdk.CatalogResult {
	return proxysdk.CatalogResult{
		CatalogRevision: "zcode-bootstrap:" + runtimeFingerprint,
		Input:           []proxysdk.InputDescriptor{{Type: "text"}},
		ConfigOptions:   []proxysdk.ConfigOption{},
		SpecialCatalogs: &proxysdk.SpecialCatalogs{},
		Actions: []proxysdk.CatalogActionDescriptor{
			{ID: "session.fork", Supported: false, Reason: "catalog.list has not run yet."},
			{ID: "session.fork.atTurn", Supported: false, Reason: "catalog.list has not run yet."},
			{ID: "sidechat.create", Supported: false, Reason: sidechatUnavailableReason},
			{ID: "session.native.delete", Supported: false, Reason: "This Proxy does not expose ZCode soft deletion; session.close only detaches."},
		},
		SlashCommands: []proxysdk.SlashCommand{},
	}
}

func catalogActionsList() []proxysdk.CatalogActionDescriptor {
	return []proxysdk.CatalogActionDescriptor{
		{ID: "session.fork", Supported: true},
		{ID: "session.fork.atTurn", Supported: true},
		{ID: "sidechat.create", Supported: false, Reason: sidechatUnavailableReason},
		{ID: "session.native.delete", Supported: false, Reason: "This Proxy does not expose ZCode soft deletion; session.close only detaches."},
	}
}

var catalogInputs = []proxysdk.InputDescriptor{
	{Type: "text"},
	{Type: "localImage"},
	{Type: "localFile"},
	{Type: "skill"},
}

// RevisionFor computes the deterministic catalogRevision for presentation + observed state.
func RevisionFor(runtimeFingerprint string, presentation InnerPresentation, observed *InnerReadState) string {
	slashNames := make([]string, 0, len(presentation.SlashCommands))
	for _, cmd := range presentation.SlashCommands {
		slashNames = append(slashNames, cmd.Name)
	}
	var currentModel any
	var availModels any = []InnerModelInfo{}
	var thought any
	if observed != nil && observed.Settings != nil {
		if observed.Settings.Model != nil {
			if observed.Settings.Model.Current != nil {
				currentModel = observed.Settings.Model.Current
			}
			if observed.Settings.Model.Available != nil {
				availModels = observed.Settings.Model.Available
			}
		}
		if observed.Settings.ThoughtLevel != nil && observed.Settings.ThoughtLevel.Current != "" {
			thought = observed.Settings.ThoughtLevel.Current
		}
	}
	raw, _ := proxysdk.MarshalCompactJSON(map[string]any{
		"mode":      presentation.Mode,
		"slash":     slashNames,
		"model":     currentModel,
		"available": availModels,
		"thought":   thought,
	})
	sum := sha256.Sum256(raw)
	fp := hex.EncodeToString(sum[:])[:24]
	rfPrefix := base64.RawURLEncoding.EncodeToString([]byte(runtimeFingerprint))
	if len(rfPrefix) > 12 {
		rfPrefix = rfPrefix[:12]
	}
	return fmt.Sprintf("zcode:%s:%s", rfPrefix, fp)
}

func availableModelsFrom(settings *InnerSettings) []InnerModelInfo {
	if settings == nil || settings.Model == nil {
		return nil
	}
	out := make([]InnerModelInfo, 0, len(settings.Model.Available))
	for _, m := range settings.Model.Available {
		if m.Ref != nil && m.Ref.ProviderID != "" && m.Ref.ModelID != "" {
			out = append(out, m)
		}
	}
	return out
}

func isUnconfigured(settings *InnerSettings, presentation InnerPresentation) bool {
	var providerID string
	if settings != nil && settings.Model != nil && settings.Model.Current != nil {
		providerID = settings.Model.Current.ProviderID
	}
	return len(availableModelsFrom(settings)) == 0 &&
		presentation.Mode == "" &&
		(providerID == "" || providerID == "zcode-unconfigured")
}

// CatalogSelection specifies optional user-chosen provider/model for catalog projection.
type CatalogSelection struct {
	ProviderID string
	ModelValue string
}

func selectCatalogModel(settings *InnerSettings, sel CatalogSelection) (string, InnerModelInfo, error) {
	models := availableModelsFrom(settings)
	if len(models) == 0 {
		return "", InnerModelInfo{}, &ServiceError{
			DomainCode: string(proxysdk.DomainConfigValueInvalid),
			Message:    "ZCode has no configured model provider in the selected HOME.",
		}
	}
	var reqProv, reqMod string
	var requestedModel *InnerModelInfo
	if sel.ModelValue != "" {
		p, m, err := DecodeModelValue(sel.ModelValue)
		if err != nil {
			return "", InnerModelInfo{}, err
		}
		reqProv, reqMod = p, m
		for i := range models {
			if models[i].Ref.ProviderID == reqProv && models[i].Ref.ModelID == reqMod {
				requestedModel = &models[i]
				break
			}
		}
		if requestedModel == nil {
			return "", InnerModelInfo{}, &ServiceError{
				DomainCode: string(proxysdk.DomainConfigValueInvalid),
				Message:    "Model config value was not advertised.",
			}
		}
	}

	var current *InnerModelRef
	if settings != nil && settings.Model != nil {
		if settings.Model.Current != nil {
			current = settings.Model.Current
		} else {
			current = settings.Model.LastUsed
		}
	}

	providerID := sel.ProviderID
	if providerID == "" {
		providerID = reqProv
	}
	if providerID == "" && current != nil {
		providerID = current.ProviderID
	}
	if providerID == "" {
		providerID = models[0].Ref.ProviderID
	}
	hasProvider := false
	for _, m := range models {
		if m.Ref.ProviderID == providerID {
			hasProvider = true
			break
		}
	}
	if !hasProvider {
		return "", InnerModelInfo{}, &ServiceError{
			DomainCode: string(proxysdk.DomainConfigValueInvalid),
			Message:    "Provider config value was not advertised.",
		}
	}

	var chosen *InnerModelInfo
	if requestedModel != nil && requestedModel.Ref.ProviderID == providerID {
		chosen = requestedModel
	}
	if chosen == nil && current != nil {
		for i := range models {
			if models[i].Ref.ProviderID == providerID && models[i].Ref.ModelID == current.ModelID {
				chosen = &models[i]
				break
			}
		}
	}
	if chosen == nil {
		for i := range models {
			if models[i].Ref.ProviderID == providerID {
				chosen = &models[i]
				break
			}
		}
	}
	if chosen == nil {
		return "", InnerModelInfo{}, &ServiceError{
			DomainCode: string(proxysdk.DomainConfigValueInvalid),
			Message:    fmt.Sprintf("Provider %s exposes no selectable model.", providerID),
		}
	}
	return providerID, *chosen, nil
}

// ProjectCatalog projects ZCode presentation + observed model catalog into a CatalogResult.
func ProjectCatalog(
	runtimeFingerprint string,
	presentation InnerPresentation,
	observed *InnerReadState,
	sel CatalogSelection,
) (proxysdk.CatalogResult, error) {
	var settings *InnerSettings
	if observed != nil {
		settings = observed.Settings
	}
	if isUnconfigured(settings, presentation) {
		return BootstrapCatalog(runtimeFingerprint), nil
	}
	rev := RevisionFor(runtimeFingerprint, presentation, observed)
	models := availableModelsFrom(settings)
	if len(models) == 0 && (sel.ModelValue != "" || sel.ProviderID != "") {
		return proxysdk.CatalogResult{}, &ServiceError{
			DomainCode: string(proxysdk.DomainConfigValueInvalid),
			Message:    "Model config value was not advertised.",
		}
	}

	opts := make([]proxysdk.ConfigOption, 0, 4)
	spec := &proxysdk.SpecialCatalogs{ApprovalMode: "approval_mode"}

	if len(models) > 0 {
		selectedProvider, selectedModel, err := selectCatalogModel(settings, sel)
		if err != nil {
			return proxysdk.CatalogResult{}, err
		}

		provSeen := make(map[string]bool)
		provChoices := make([]proxysdk.ConfigChoice, 0)
		for _, m := range models {
			pid := m.Ref.ProviderID
			if provSeen[pid] {
				continue
			}
			provSeen[pid] = true
			label := m.ProviderLabel
			if label == "" {
				label = pid
			}
			provChoices = append(provChoices, proxysdk.ConfigChoice{Value: pid, DisplayName: label})
		}
		opts = append(opts, proxysdk.ConfigOption{
			ID:           "provider",
			DisplayName:  "Provider",
			Description:  "ZCode model provider for the next turn.",
			Binding:      "turn",
			Control:      "select",
			Required:     true,
			DefaultValue: selectedProvider,
			Choices:      provChoices,
		})

		modelChoices := make([]proxysdk.ConfigChoice, 0)
		for _, m := range models {
			if m.Ref.ProviderID != selectedProvider {
				continue
			}
			label := m.Label
			if label == "" {
				label = m.Ref.ModelID
			}
			modelChoices = append(modelChoices, proxysdk.ConfigChoice{
				Value:       EncodeModelValue(m.Ref.ProviderID, m.Ref.ModelID),
				DisplayName: label,
				Description: m.ProviderLabel,
			})
		}
		opts = append(opts, proxysdk.ConfigOption{
			ID:           "model",
			DisplayName:  "Model",
			Description:  "ZCode model for the next turn.",
			Binding:      "turn",
			Control:      "select",
			Required:     true,
			DefaultValue: EncodeModelValue(selectedModel.Ref.ProviderID, selectedModel.Ref.ModelID),
			Choices:      modelChoices,
		})
		spec.Model = "model"

		// Thinking/Reasoning choices
		var levels []InnerReasoningLevel
		reasoningDisabled := false
		var reasoningDefault string
		if selectedModel.Reasoning != nil {
			if selectedModel.Reasoning.Enabled != nil && !*selectedModel.Reasoning.Enabled {
				reasoningDisabled = true
			}
			for _, lvl := range selectedModel.Reasoning.Levels {
				if lvl.Value != "" {
					levels = append(levels, lvl)
				}
			}
			reasoningDefault = selectedModel.Reasoning.DefaultLevel
		}
		if len(levels) == 0 && settings != nil && settings.ThoughtLevel != nil {
			for _, lvl := range settings.ThoughtLevel.Available {
				if lvl.Value != "" {
					levels = append(levels, lvl)
				}
			}
		}
		if !reasoningDisabled && len(levels) > 0 {
			var current *InnerModelRef
			if settings != nil && settings.Model != nil {
				if settings.Model.Current != nil {
					current = settings.Model.Current
				} else {
					current = settings.Model.LastUsed
				}
			}
			selectedIsCurrent := current != nil &&
				current.ProviderID == selectedModel.Ref.ProviderID &&
				current.ModelID == selectedModel.Ref.ModelID
			defVal := ""
			if selectedIsCurrent && settings != nil && settings.ThoughtLevel != nil && settings.ThoughtLevel.Current != "" {
				defVal = settings.ThoughtLevel.Current
			}
			if defVal == "" {
				defVal = reasoningDefault
			}
			if defVal == "" {
				defVal = levels[0].Value
			}
			thoughtChoices := make([]proxysdk.ConfigChoice, 0, len(levels))
			for _, lvl := range levels {
				label := lvl.Label
				if label == "" {
					label = lvl.Value
				}
				thoughtChoices = append(thoughtChoices, proxysdk.ConfigChoice{
					Value:       lvl.Value,
					DisplayName: label,
				})
			}
			opts = append(opts, proxysdk.ConfigOption{
				ID:           "thinking",
				DisplayName:  "Thinking",
				Description:  "Reasoning effort for the selected model.",
				Binding:      "turn",
				Control:      "select",
				Required:     true,
				DefaultValue: defVal,
				Choices:      thoughtChoices,
			})
			spec.Thinking = "thinking"
		}
	}

	currentMode := presentation.Mode
	if currentMode == "" && settings != nil && settings.Permission != nil {
		currentMode = settings.Permission.Mode
	}
	if currentMode == "" {
		currentMode = "build"
	}
	opts = append(opts, proxysdk.ConfigOption{
		ID:           "approval_mode",
		DisplayName:  "Approval mode",
		Description:  "How ZCode asks for permission before acting.",
		Binding:      "turn",
		Control:      "select",
		Required:     true,
		DefaultValue: currentMode,
		Choices: []proxysdk.ConfigChoice{
			{Value: "plan", DisplayName: "Plan"},
			{Value: "build", DisplayName: "Build"},
			{Value: "edit", DisplayName: "Edit"},
			{Value: "yolo", DisplayName: "Yolo"},
		},
	})

	return proxysdk.CatalogResult{
		CatalogRevision: rev,
		Input:           catalogInputs,
		ConfigOptions:   opts,
		SpecialCatalogs: spec,
		Actions:         catalogActionsList(),
		SlashCommands:   ProjectSlashCommands(presentation.SlashCommands),
	}, nil
}

// ProjectSlashCommands filters and normalizes builtin slash commands.
func ProjectSlashCommands(commands []InnerSlashCommand) []proxysdk.SlashCommand {
	out := make([]proxysdk.SlashCommand, 0)
	for _, cmd := range commands {
		name := strings.TrimSpace(cmd.Name)
		if name == "" || strings.Contains(name, " ") {
			continue
		}
		if cmd.Source != "builtin" {
			continue
		}
		if !strings.HasPrefix(name, "/") {
			name = "/" + name
		}
		out = append(out, proxysdk.SlashCommand{
			Name:        name,
			Description: cmd.Description,
			Source:      "builtin",
			ArgHints: []proxysdk.SlashArgHint{
				{Kind: "free", Placeholder: cmd.InputHint},
			},
		})
	}
	return out
}

// ResolveCatalog validates and resolves turn/session config against the live catalog.
func ResolveCatalog(
	runtimeFingerprint string,
	presentation InnerPresentation,
	observed *InnerReadState,
	sessionConfig map[string]any,
	turnConfig map[string]any,
) (proxysdk.CatalogResolveResult, error) {
	if len(sessionConfig) > 0 {
		return proxysdk.CatalogResolveResult{}, &ServiceError{
			DomainCode: string(proxysdk.DomainConfigValueInvalid),
			Message:    "ZCode v1 has no session-bound config options.",
		}
	}
	allowed := map[string]bool{
		"provider":      true,
		"model":         true,
		"thinking":      true,
		"approval_mode": true,
	}
	for k := range turnConfig {
		if !allowed[k] {
			return proxysdk.CatalogResolveResult{}, &ServiceError{
				DomainCode: string(proxysdk.DomainConfigValueInvalid),
				Message:    fmt.Sprintf("Unknown turn config option %s.", k),
			}
		}
	}
	providerID, _ := turnConfig["provider"].(string)
	modelValue, _ := turnConfig["model"].(string)

	cat, err := ProjectCatalog(runtimeFingerprint, presentation, observed, CatalogSelection{
		ProviderID: providerID,
		ModelValue: modelValue,
	})
	if err != nil {
		return proxysdk.CatalogResolveResult{}, err
	}
	baseline, err := ProjectCatalog(runtimeFingerprint, presentation, observed, CatalogSelection{})
	if err != nil {
		return proxysdk.CatalogResolveResult{}, err
	}

	var baseProvider, baseModel any
	for _, opt := range baseline.ConfigOptions {
		if opt.ID == "provider" {
			baseProvider = opt.DefaultValue
		}
		if opt.ID == "model" {
			baseModel = opt.DefaultValue
		}
	}
	dependencyChanged := (providerID != "" && providerID != baseProvider) ||
		(modelValue != "" && modelValue != baseModel)
	providerChangedModel := false
	if providerID != "" && modelValue != "" {
		if mp, _, derr := DecodeModelValue(modelValue); derr == nil && mp != providerID {
			providerChangedModel = true
		}
	}

	resolvedTurn := proxysdk.ConfigMap{}
	for _, opt := range cat.ConfigOptions {
		provided, has := turnConfig[opt.ID]
		valid := false
		if has {
			for _, c := range opt.Choices {
				if c.Value == provided {
					valid = true
					break
				}
			}
		}
		depStale := (dependencyChanged && opt.ID == "thinking") || (providerChangedModel && opt.ID == "model")
		if has && !valid && !depStale {
			return proxysdk.CatalogResolveResult{}, &ServiceError{
				DomainCode: string(proxysdk.DomainConfigValueInvalid),
				Message:    fmt.Sprintf("Config option %s value was not advertised.", opt.ID),
			}
		}
		val := opt.DefaultValue
		if valid {
			val = provided
		}
		if val != nil {
			resolvedTurn[opt.ID] = val
		}
	}

	return proxysdk.CatalogResolveResult{
		CatalogResult: cat,
		ResolvedDefaults: proxysdk.ResolvedDefaults{
			SessionConfig: proxysdk.ConfigMap{},
			TurnConfig:    resolvedTurn,
		},
	}, nil
}
