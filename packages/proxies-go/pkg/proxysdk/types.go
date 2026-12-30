package proxysdk

import "encoding/json"

// WireRequest represents a parsed gian.proxy JSON-RPC 2.0 request.
type WireRequest struct {
	ID         string          `json:"id"`
	Method     string          `json:"method"`
	Params     json.RawMessage `json:"params"`
	Extensions json.RawMessage `json:"extensions,omitempty"`
}

// ConfigMap represents a flat config key-value map (string | bool | number | null).
type ConfigMap map[string]any

// InitializeParams matches gian.proxy initialize request params.
type InitializeParams struct {
	Protocol struct {
		Name     string   `json:"name"`
		Versions []string `json:"versions"`
	} `json:"protocol"`
	Host struct {
		Name    string `json:"name"`
		Version string `json:"version"`
		Locale  string `json:"locale,omitempty"`
	} `json:"host"`
}

// InitializeResult matches gian.proxy initialize response result.
type InitializeResult struct {
	Protocol     ProtocolNegotiated `json:"protocol"`
	Plugin       PluginIdentity     `json:"plugin"`
	Process      ProcessDescriptor  `json:"process"`
	Capabilities map[string]int     `json:"capabilities"`
}

type ProtocolNegotiated struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type PluginIdentity struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Version string `json:"version"`
}

type ProcessDescriptor struct {
	Scope string `json:"scope"`
}

// Catalog types.
type ConfigCondition struct {
	OptionID string `json:"optionId"`
	OneOf    []any  `json:"oneOf"`
}

type InputDescriptor struct {
	Type        string            `json:"type"`
	EnabledWhen []ConfigCondition `json:"enabledWhen,omitempty"`
}

type ConfigChoice struct {
	Value       any    `json:"value"`
	DisplayName string `json:"displayName"`
	Description string `json:"description,omitempty"`
}

type ConfigPresentation struct {
	Group       string `json:"group,omitempty"`
	Order       *int   `json:"order,omitempty"`
	Placeholder string `json:"placeholder,omitempty"`
	Sensitive   *bool  `json:"sensitive,omitempty"`
}

type ConfigOption struct {
	ID           string              `json:"id"`
	DisplayName  string              `json:"displayName"`
	Description  string              `json:"description,omitempty"`
	Binding      string              `json:"binding"`
	Role         string              `json:"role,omitempty"`
	ModeKind     string              `json:"modeKind,omitempty"`
	Control      string              `json:"control"`
	Required     bool                `json:"required"`
	DefaultValue any                 `json:"defaultValue"`
	Choices      []ConfigChoice      `json:"choices,omitempty"`
	Constraints  map[string]any      `json:"constraints,omitempty"`
	VisibleWhen  []ConfigCondition   `json:"visibleWhen,omitempty"`
	EnabledWhen  []ConfigCondition   `json:"enabledWhen,omitempty"`
	Presentation *ConfigPresentation `json:"presentation,omitempty"`
}

type SpecialCatalogs struct {
	Model        string `json:"model,omitempty"`
	Thinking     string `json:"thinking,omitempty"`
	Fast         string `json:"fast,omitempty"`
	ApprovalMode string `json:"approvalMode,omitempty"`
}

type CatalogActionDescriptor struct {
	ID        string `json:"id"`
	Supported bool   `json:"supported"`
	Reason    string `json:"reason,omitempty"`
}

type SlashArgHint struct {
	Kind        string   `json:"kind"`
	Values      []string `json:"values,omitempty"`
	Placeholder string   `json:"placeholder,omitempty"`
}

type SlashCommand struct {
	Name            string         `json:"name"`
	Description     string         `json:"description"`
	Source          string         `json:"source"`
	ArgHints        []SlashArgHint `json:"argHints"`
	Disabled        bool           `json:"disabled,omitempty"`
	CustomizationID string         `json:"customizationId,omitempty"`
}

type CatalogResult struct {
	CatalogRevision string                    `json:"catalogRevision"`
	Input           []InputDescriptor         `json:"input"`
	ConfigOptions   []ConfigOption            `json:"configOptions"`
	SpecialCatalogs *SpecialCatalogs          `json:"specialCatalogs,omitempty"`
	Actions         []CatalogActionDescriptor `json:"actions,omitempty"`
	SlashCommands   []SlashCommand            `json:"slashCommands"`
}

type CatalogResolveParams struct {
	CatalogRevision string    `json:"catalogRevision"`
	SessionID       string    `json:"sessionId,omitempty"`
	StreamID        string    `json:"streamId,omitempty"`
	SessionConfig   ConfigMap `json:"sessionConfig"`
	TurnConfig      ConfigMap `json:"turnConfig"`
}

type ResolvedDefaults struct {
	SessionConfig ConfigMap `json:"sessionConfig"`
	TurnConfig    ConfigMap `json:"turnConfig"`
}

type CatalogResolveResult struct {
	CatalogResult
	ResolvedDefaults ResolvedDefaults `json:"resolvedDefaults"`
}

// HostServiceDescriptor injects Gian MCP streamable-http into proxy sessions.
type HostServiceDescriptor struct {
	ID        string               `json:"id"`
	Protocol  string               `json:"protocol"`
	Transport HostServiceTransport `json:"transport"`
}

type HostServiceTransport struct {
	Type    string            `json:"type"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
}

// Session types.
type NativeSessionRef struct {
	ID               string `json:"id"`
	History          string `json:"history,omitempty"`
	HostBindingProof string `json:"hostBindingProof,omitempty"`
}

type NativeSessionID struct {
	ID string `json:"id"`
}

type ForkBoundary struct {
	TurnID       string `json:"turnId"`
	SourceTurnID string `json:"sourceTurnId"`
}

type WorkspaceDescriptor struct {
	CWD   string   `json:"cwd"`
	Roots []string `json:"roots"`
}

type AvailableAction struct {
	Enabled bool   `json:"enabled"`
	Reason  string `json:"reason,omitempty"`
}

type Session struct {
	ToolProfile        ToolProfile                `json:"toolProfile,omitempty"`
	ReportedTools      *[]string                  `json:"reportedTools,omitempty"`
	ID                 string                     `json:"id"`
	NativeSession      *NativeSessionID           `json:"nativeSession,omitempty"`
	StreamID           string                     `json:"streamId"`
	State              string                     `json:"state"`
	SessionConfig      ConfigMap                  `json:"sessionConfig"`
	LastError          *string                    `json:"lastError,omitempty"`
	AvailableActions   map[string]AvailableAction `json:"availableActions,omitempty"`
	TurnConfigOptions  []ConfigOption             `json:"turnConfigOptions,omitempty"`
	TurnConfigRevision string                     `json:"turnConfigRevision,omitempty"`
	CreatedAt          string                     `json:"createdAt"`
	UpdatedAt          string                     `json:"updatedAt"`
}

type SessionCreateParams struct {
	ToolProfile    ToolProfile             `json:"toolProfile,omitempty"`
	SessionID      string                  `json:"sessionId"`
	Workspace      WorkspaceDescriptor     `json:"workspace"`
	NativeSession  *NativeSessionRef       `json:"nativeSession,omitempty"`
	ForkBoundaries []ForkBoundary          `json:"forkBoundaries,omitempty"`
	Config         ConfigMap               `json:"config"`
	HostServices   []HostServiceDescriptor `json:"hostServices,omitempty"`
}

type SessionResult struct {
	Session Session `json:"session"`
}

type SessionGetParams struct {
	SessionID string `json:"sessionId"`
}

type SessionCloseParams struct {
	SessionID string `json:"sessionId"`
	StreamID  string `json:"streamId"`
}

type SessionRenameParams struct {
	SessionID string `json:"sessionId"`
	StreamID  string `json:"streamId"`
	Name      string `json:"name"`
}

type SessionNativeListParams struct {
	CWD    string  `json:"cwd,omitempty"`
	Cursor *string `json:"cursor,omitempty"`
	Limit  int     `json:"limit,omitempty"`
}

type NativeSessionSummary struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName,omitempty"`
	CWD         string `json:"cwd,omitempty"`
	UpdatedAt   string `json:"updatedAt,omitempty"`
}

type SessionNativeListResult struct {
	Sessions   []NativeSessionSummary `json:"sessions"`
	NextCursor *string                `json:"nextCursor"`
}

type SessionNativeDeleteParams struct {
	NativeSessionID string `json:"nativeSessionId"`
}

type OKResult struct {
	OK bool `json:"ok"`
}

// Input & Turn types.
type InputItem struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
	Path string `json:"path,omitempty"`
	Name string `json:"name,omitempty"`
	Mime string `json:"mime,omitempty"`
	Size *int64 `json:"size,omitempty"`
}

type TurnStartParams struct {
	SessionID string      `json:"sessionId"`
	StreamID  string      `json:"streamId"`
	TurnID    string      `json:"turnId"`
	Input     []InputItem `json:"input"`
	Config    ConfigMap   `json:"config"`
}

type TurnInterruptParams struct {
	SessionID string `json:"sessionId"`
	StreamID  string `json:"streamId"`
	TurnID    string `json:"turnId"`
}

type TurnSteerParams struct {
	SessionID string      `json:"sessionId"`
	StreamID  string      `json:"streamId"`
	TurnID    string      `json:"turnId"`
	Input     []InputItem `json:"input"`
}

type AcceptedTurnResult struct {
	Accepted bool   `json:"accepted"`
	TurnID   string `json:"turnId"`
}

// Interaction types.
type InteractionChoice struct {
	Value       string `json:"value"`
	DisplayName string `json:"displayName"`
}

type InteractionInput struct {
	ID            string              `json:"id"`
	Type          string              `json:"type"`
	Label         string              `json:"label"`
	Required      bool                `json:"required"`
	Description   string              `json:"description,omitempty"`
	Choices       []InteractionChoice `json:"choices,omitempty"`
	Sensitive     *bool               `json:"sensitive,omitempty"`
	MinimumLength *int                `json:"minimumLength,omitempty"`
	MaximumLength *int                `json:"maximumLength,omitempty"`
	Multiline     *bool               `json:"multiline,omitempty"`
	Placeholder   string              `json:"placeholder,omitempty"`
}

type InteractionAction struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	Style string `json:"style"`
}

type InteractionRespondParams struct {
	SessionID     string         `json:"sessionId"`
	StreamID      string         `json:"streamId"`
	TurnID        string         `json:"turnId"`
	ResponseID    string         `json:"responseId"`
	InteractionID string         `json:"interactionId"`
	ActionID      string         `json:"actionId"`
	Values        map[string]any `json:"values"`
}

type InteractionRespondResult struct {
	Accepted      bool   `json:"accepted"`
	InteractionID string `json:"interactionId"`
	ResponseID    string `json:"responseId"`
}

// Sidechat & Fork types.
type ResumeRef struct {
	ID string `json:"id"`
}

type SidechatAnchor struct {
	Type         string `json:"type"`
	TurnID       string `json:"turnId,omitempty"`
	SourceTurnID string `json:"sourceTurnId,omitempty"`
}

type SideChatSnapshot struct {
	ID                 string         `json:"id"`
	ParentSessionID    string         `json:"parentSessionId"`
	StreamID           string         `json:"streamId"`
	State              string         `json:"state"`
	ResumeRef          ResumeRef      `json:"resumeRef"`
	Anchor             SidechatAnchor `json:"anchor"`
	SessionConfig      ConfigMap      `json:"sessionConfig"`
	LastError          *string        `json:"lastError,omitempty"`
	TurnConfigOptions  []ConfigOption `json:"turnConfigOptions,omitempty"`
	TurnConfigRevision string         `json:"turnConfigRevision,omitempty"`
	CreatedAt          string         `json:"createdAt"`
	UpdatedAt          string         `json:"updatedAt"`
}

type SidechatCreateParams struct {
	ParentSessionID string `json:"parentSessionId"`
	ParentStreamID  string `json:"parentStreamId"`
	SidechatID      string `json:"sidechatId"`
}

type SidechatResumeParams struct {
	SidechatID      string    `json:"sidechatId"`
	ParentSessionID string    `json:"parentSessionId"`
	ResumeRef       ResumeRef `json:"resumeRef"`
}

type SidechatCloseParams struct {
	SidechatID string    `json:"sidechatId"`
	StreamID   string    `json:"streamId,omitempty"`
	ResumeRef  ResumeRef `json:"resumeRef"`
}

type SidechatResult struct {
	Sidechat SideChatSnapshot `json:"sidechat"`
}

type SidechatCloseResult struct {
	OK                  bool   `json:"ok"`
	SidechatID          string `json:"sidechatId"`
	ProviderDataDeleted bool   `json:"providerDataDeleted"`
}

type ForkAnchor struct {
	Type         string `json:"type"`
	TurnID       string `json:"turnId,omitempty"`
	SourceTurnID string `json:"sourceTurnId,omitempty"`
}

type ForkOrigin struct {
	Kind         string `json:"kind"`
	SessionID    string `json:"sessionId"`
	TurnID       string `json:"turnId"`
	SourceTurnID string `json:"sourceTurnId"`
}

type SessionForkParams struct {
	SourceSessionID string                  `json:"sourceSessionId"`
	SourceStreamID  string                  `json:"sourceStreamId"`
	SessionID       string                  `json:"sessionId"`
	Anchor          ForkAnchor              `json:"anchor"`
	HostServices    []HostServiceDescriptor `json:"hostServices,omitempty"`
}

type SessionForkResult struct {
	Session Session    `json:"session"`
	Origin  ForkOrigin `json:"origin"`
}

// Replay types.
type SessionReplayParams struct {
	SessionID string  `json:"sessionId"`
	StreamID  string  `json:"streamId"`
	Cursor    *string `json:"cursor"`
	Limit     int     `json:"limit"`
}

type ReplayEvent struct {
	Method         string          `json:"method"`
	EventID        string          `json:"eventId"`
	SessionID      string          `json:"sessionId"`
	ReplayStreamID string          `json:"replayStreamId"`
	Sequence       int             `json:"sequence"`
	SourceTurnID   string          `json:"sourceTurnId"`
	EmittedAt      string          `json:"emittedAt"`
	Data           any             `json:"data"`
	Extensions     json.RawMessage `json:"extensions,omitempty"`
}

type SessionReplayResult struct {
	ReplayStreamID string        `json:"replayStreamId"`
	Events         []ReplayEvent `json:"events"`
	NextCursor     *string       `json:"nextCursor"`
}

// Runtime control types (gian.proxy/2.2+).
type RuntimeCandidate struct {
	Path   string `json:"path"`
	Source string `json:"source"`
	Label  string `json:"label,omitempty"`
}

type RuntimeSetupAction struct {
	ID    string `json:"id"`
	Kind  string `json:"kind"`
	Label string `json:"label"`
	URL   string `json:"url,omitempty"`
}

type RuntimeDiscoverResult struct {
	Candidates   []RuntimeCandidate   `json:"candidates"`
	SetupActions []RuntimeSetupAction `json:"setupActions"`
}

type RuntimeProbeParams struct {
	Path string `json:"path"`
}

type RuntimeContentRoot struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
}

type RuntimeReadinessIssue struct {
	Code       string `json:"code"`
	Message    string `json:"message"`
	Repairable bool   `json:"repairable"`
}

type RuntimeProbeResult struct {
	RuntimeID      string                 `json:"runtimeId"`
	DisplayName    string                 `json:"displayName"`
	Path           string                 `json:"path"`
	Version        string                 `json:"version"`
	ConfigHome     *string                `json:"configHome"`
	ContentRoots   []RuntimeContentRoot   `json:"contentRoots"`
	ReadinessIssue *RuntimeReadinessIssue `json:"readinessIssue,omitempty"`
}

type RuntimeDistribution struct {
	Kind              string `json:"kind"`
	Format            string `json:"format,omitempty"`
	EntryRelativePath string `json:"entryRelativePath,omitempty"`
	EntryPath         string `json:"entryPath,omitempty"`
}

type RuntimeInstallPlanParams struct {
	InstallerVersion int                 `json:"installerVersion"`
	RuntimeID        string              `json:"runtimeId"`
	Version          string              `json:"version"`
	ArtifactSHA256   string              `json:"artifactSha256"`
	Platform         string              `json:"platform"`
	Distribution     RuntimeDistribution `json:"distribution"`
}

type RuntimeInstallOperation struct {
	Kind              string   `json:"kind"`
	Directory         string   `json:"directory,omitempty"`
	Candidates        []string `json:"candidates,omitempty"`
	Format            string   `json:"format,omitempty"`
	EntryRelativePath string   `json:"entryRelativePath,omitempty"`
	EntryPath         string   `json:"entryPath,omitempty"`
}

// MarshalJSON ensures managed recipes always serialize `"candidates":[]` even
// when empty, while external-app recipes omit managed-only fields (matching
// packages/proxy-protocol/src/runtime-install.ts).
func (op RuntimeInstallOperation) MarshalJSON() ([]byte, error) {
	if op.Kind == "external-app" {
		return MarshalCompactJSON(struct {
			Kind      string `json:"kind"`
			EntryPath string `json:"entryPath"`
		}{
			Kind:      op.Kind,
			EntryPath: op.EntryPath,
		})
	}
	cands := op.Candidates
	if cands == nil {
		cands = []string{}
	}
	return MarshalCompactJSON(struct {
		Kind              string   `json:"kind"`
		Directory         string   `json:"directory"`
		Candidates        []string `json:"candidates"`
		Format            string   `json:"format"`
		EntryRelativePath string   `json:"entryRelativePath"`
	}{
		Kind:              op.Kind,
		Directory:         op.Directory,
		Candidates:        cands,
		Format:            op.Format,
		EntryRelativePath: op.EntryRelativePath,
	})
}

type RuntimeInstallPlanResult struct {
	InstallerVersion int                     `json:"installerVersion"`
	RuntimeID        string                  `json:"runtimeId"`
	Version          string                  `json:"version"`
	ArtifactSHA256   string                  `json:"artifactSha256"`
	Operation        RuntimeInstallOperation `json:"operation"`
}

// Official quota types (gian.proxy/2.3).
type QuotaReadParams struct {
	Model         *string `json:"model"`
	Provider      *string `json:"provider"`
	IdentityNonce string  `json:"identityNonce"`
}

type QuotaWindow struct {
	ID                    string   `json:"id"`
	Label                 string   `json:"label"`
	UsedRatio             *float64 `json:"usedRatio"`
	ResetAt               *int64   `json:"resetAt"`
	WindowDurationMinutes *int     `json:"windowDurationMinutes"`
}

type QuotaBalance struct {
	Currency string  `json:"currency"`
	Total    string  `json:"total"`
	Granted  *string `json:"granted"`
	ToppedUp *string `json:"toppedUp"`
}

type QuotaReadResult struct {
	Source       string         `json:"source,omitempty"`
	Status       string         `json:"status"`
	AuthRevision *string        `json:"authRevision"`
	Error        *string        `json:"error"`
	Windows      []QuotaWindow  `json:"windows"`
	Balances     []QuotaBalance `json:"balances"`
}

// Customization inventory types (gian.proxy/2.3).
type CustomizationListParams struct {
	Kind string `json:"kind"`
	CWD  string `json:"cwd,omitempty"`
}

type CustomizationDetailParams struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
	CWD  string `json:"cwd,omitempty"`
}

type CustomizationDiagnostic struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

type CustomizationScope struct {
	Level  string `json:"level"`
	Root   string `json:"root,omitempty"`
	Native string `json:"native,omitempty"`
}

type CustomizationOrigin struct {
	Kind  string `json:"kind"`
	Path  string `json:"path,omitempty"`
	Label string `json:"label,omitempty"`
}

type CustomizationDiscovery struct {
	Method string `json:"method"`
}

type SkillCustomization struct {
	Format         string `json:"format"`
	EntryPath      string `json:"entryPath,omitempty"`
	Invocation     string `json:"invocation,omitempty"`
	UserInvocable  *bool  `json:"userInvocable"`
	ModelInvocable *bool  `json:"modelInvocable"`
}

type MCPCustomization struct {
	Transport     string `json:"transport"`
	TargetSummary string `json:"targetSummary,omitempty"`
	ToolCount     *int   `json:"toolCount,omitempty"`
}

type HookHandler struct {
	NativeType    string `json:"nativeType"`
	TargetSummary string `json:"targetSummary"`
}

type HookCustomization struct {
	NativeEvent string      `json:"nativeEvent"`
	Matcher     string      `json:"matcher,omitempty"`
	Handler     HookHandler `json:"handler"`
	TimeoutMS   *int        `json:"timeoutMs,omitempty"`
}

type RuleCustomization struct {
	AppliesTo string `json:"appliesTo,omitempty"`
	LineCount *int   `json:"lineCount,omitempty"`
	Truncated bool   `json:"truncated"`
	Status    string `json:"status"`
}

type CustomizationItem struct {
	ID           string                    `json:"id"`
	Kind         string                    `json:"kind"`
	Name         string                    `json:"name"`
	Description  string                    `json:"description,omitempty"`
	NativeType   string                    `json:"nativeType,omitempty"`
	NativeStatus string                    `json:"nativeStatus,omitempty"`
	Activation   string                    `json:"activation"`
	Scope        CustomizationScope        `json:"scope"`
	Origin       CustomizationOrigin       `json:"origin"`
	Discovery    CustomizationDiscovery    `json:"discovery"`
	Warnings     []CustomizationDiagnostic `json:"warnings,omitempty"`
	Skill        *SkillCustomization       `json:"skill,omitempty"`
	MCP          *MCPCustomization         `json:"mcp,omitempty"`
	Hook         *HookCustomization        `json:"hook,omitempty"`
	Rule         *RuleCustomization        `json:"rule,omitempty"`
}

type CustomizationListResult struct {
	Kind         string                    `json:"kind"`
	Status       string                    `json:"status"`
	Completeness string                    `json:"completeness"`
	ObservedAt   string                    `json:"observedAt"`
	Items        []CustomizationItem       `json:"items"`
	Truncated    bool                      `json:"truncated"`
	Diagnostics  []CustomizationDiagnostic `json:"diagnostics"`
}

type CustomizationDetailResult struct {
	Kind        string                    `json:"kind"`
	ID          string                    `json:"id"`
	Status      string                    `json:"status"`
	ObservedAt  string                    `json:"observedAt"`
	Text        string                    `json:"text"`
	Truncated   bool                      `json:"truncated"`
	Diagnostics []CustomizationDiagnostic `json:"diagnostics,omitempty"`
}
